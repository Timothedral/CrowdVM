package server

// Statistics: what the machines did and do. Once a minute each online node's
// load and bookings become a row of node_samples, kept for a week.

import (
	"math"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/crowdvm/crowdvm/internal/server/store"
)

const (
	statsStep   = time.Minute
	statsKeep   = 7 * 24 * time.Hour
	statsPoints = 240 // at most, per answer
)

func init() {
	store.Register("stats", store.Migration{Version: 1, SQL: `
CREATE TABLE node_samples (
  at INTEGER NOT NULL,            -- ms, a full minute
  node_id TEXT NOT NULL,
  cpu REAL NOT NULL,              -- hardware threads in use, by sandboxes and all else
  cpu_spare REAL NOT NULL,        -- the part of it that spare sandboxes use
  vcpu INTEGER NOT NULL,          -- booked
  mem_mib INTEGER NOT NULL,       -- in use
  mem_booked_mib INTEGER NOT NULL,
  sandboxes INTEGER NOT NULL,
  tasks INTEGER NOT NULL,         -- running
  tasks_started INTEGER NOT NULL, -- since the row before
  PRIMARY KEY (at, node_id)
) WITHOUT ROWID;`})
	RegisterFeature("stats", func(s *Server) error {
		s.API("GET /stats", ActionAny, s.handleStats)
		return nil
	})
}

// statSampler is when node_samples got its latest rows.
type statSampler struct {
	mu sync.Mutex
	at int64
}

// nodeStats is an online node right now. Without a load report (Known false)
// only its bookings count.
type nodeStats struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Known        bool    `json:"known"`
	Threads      int     `json:"threads"` // hardware threads
	CPU          float64 `json:"cpu"`     // of them in use
	CPUSpare     float64 `json:"cpuSpare"`
	VCPU         int     `json:"vcpuBooked"`
	VCPULent     int     `json:"vcpuLent"`
	MemMiB       int     `json:"memoryMiB"`
	MemTotalMiB  int     `json:"memoryTotalMiB"`
	MemBookedMiB int     `json:"memoryBookedMiB"`
	MemLentMiB   int     `json:"memoryLentMiB"`
	Sandboxes    int     `json:"sandboxes"`
	Tasks        int     `json:"tasks"`
}

func (s *Server) nodeStatsNow() ([]nodeStats, error) {
	nodes, err := s.Nodes()
	if err != nil {
		return nil, err
	}
	online, booked, tasks, now := s.nodes.online(), s.reservations(""), s.tasksByNode(), time.Now()
	out := []nodeStats{}
	for _, n := range nodes {
		conn := online[n.ID]
		if conn == nil {
			continue
		}
		lent, used := n.capacity(true), booked[n.ID]
		x := nodeStats{ID: n.ID, Name: n.Name, Threads: n.Info.Bench.CPU.Threads, VCPU: used.VCPU, VCPULent: lent.VCPU,
			MemBookedMiB: used.MemoryMiB, MemLentMiB: lent.MemoryMiB, MemTotalMiB: lent.MemoryMiB, Sandboxes: used.VMs, Tasks: tasks[n.ID]}
		if x.Threads == 0 { // no benchmark yet
			x.Threads = lent.VCPU
		}
		conn.mu.Lock()
		h, at := conn.load.last, conn.load.at
		conn.mu.Unlock()
		if x.Known = !at.IsZero() && now.Sub(at) <= loadStale; x.Known {
			x.CPUSpare = round2(h.CPUSpare * float64(x.Threads))
			x.CPU = round2(min(h.CPUBusy+h.CPUSpare, 1) * float64(x.Threads))
			if h.MemTotalMiB > 0 && h.MemAvailMiB > 0 {
				x.MemTotalMiB, x.MemMiB = h.MemTotalMiB, h.MemTotalMiB-h.MemAvailMiB
			}
		}
		out = append(out, x)
	}
	return out, nil
}

// sampleStats adds a minute's rows, once per minute.
func (s *Server) sampleStats(now time.Time) {
	at := now.Truncate(statsStep).UnixMilli()
	s.stats.mu.Lock()
	defer s.stats.mu.Unlock()
	if at <= s.stats.at {
		return
	}
	nodes, err := s.nodeStatsNow()
	if err != nil {
		return
	}
	s.stats.at = at
	for _, n := range nodes {
		if !n.Known {
			continue
		}
		s.places.mu.Lock()
		started := s.places.started[n.ID]
		s.places.mu.Unlock()
		if _, err := s.DB.Exec(`INSERT OR REPLACE INTO node_samples VALUES(?,?,?,?,?,?,?,?,?,?)`, at, n.ID, n.CPU, n.CPUSpare, n.VCPU,
			n.MemMiB, n.MemBookedMiB, n.Sandboxes, n.Tasks, started); err != nil {
			s.Log.Warn("node_samples", "err", err)
			continue
		}
		s.places.mu.Lock()
		s.places.started[n.ID] -= started // others may have started meanwhile
		s.places.mu.Unlock()
	}
	_, _ = s.DB.Exec(`DELETE FROM node_samples WHERE at<?`, at-statsKeep.Milliseconds())
}

// statsPoint is one step of the pool or of one node.
type statsPoint struct {
	At           any     `json:"at"`
	CPU          float64 `json:"cpu"`
	CPUSpare     float64 `json:"cpuSpare"`
	VCPU         float64 `json:"vcpuBooked"`
	MemMiB       int     `json:"memoryMiB"`
	MemBookedMiB int     `json:"memoryBookedMiB"`
	Sandboxes    float64 `json:"sandboxes"`
	Tasks        float64 `json:"tasks"`
}

// statsSplit is one node's part of each point, in their order.
type statsSplit struct {
	CPU       []float64 `json:"cpu"`
	MemMiB    []float64 `json:"memoryMiB"`
	Sandboxes []float64 `json:"sandboxes"`
}

// handleStats: GET /stats?minutes=60&node=ID. The numbers cover the whole pool
// or one node, like GET /nodes, and name no sandbox.
func (s *Server) handleStats(c *Ctx) error {
	q := c.R.URL.Query()
	minutes, err := statsMinutes(q)
	if err != nil {
		return err
	}
	all, err := s.nodeStatsNow()
	if err != nil {
		return err
	}
	node := q.Get("node")
	if node != "" {
		n, err := s.nodeByRef(node)
		if err != nil {
			return errNotFound("Node")
		}
		node = n.ID
	}
	now := time.Now()
	from := now.Add(-time.Duration(minutes) * time.Minute)
	step := max((time.Duration(minutes)*time.Minute/statsPoints + statsStep - 1).Truncate(statsStep), statsStep)

	points, index, minutesOf := []statsPoint{}, map[int64]int{}, []float64{}
	// The nodes of a minute together, then the mean of the step's minutes: a
	// node that was there for a part of it counts for that part.
	rows, err := s.DB.Query(`SELECT at/?1*?1 AS b, AVG(cpu), AVG(spare), AVG(vcpu), AVG(mem), AVG(booked), AVG(vms), AVG(tasks), COUNT(*) FROM (
		SELECT at, SUM(cpu) AS cpu, SUM(cpu_spare) AS spare, SUM(vcpu) AS vcpu, SUM(mem_mib) AS mem, SUM(mem_booked_mib) AS booked, SUM(sandboxes) AS vms, SUM(tasks) AS tasks
		FROM node_samples WHERE at>=?2 AND (?3='' OR node_id=?3) GROUP BY at) GROUP BY b ORDER BY b`, step.Milliseconds(), from.UnixMilli(), node)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var at int64
		var p statsPoint
		var mem, booked, n float64
		if err := rows.Scan(&at, &p.CPU, &p.CPUSpare, &p.VCPU, &mem, &booked, &p.Sandboxes, &p.Tasks, &n); err != nil {
			return err
		}
		p.At, p.MemMiB, p.MemBookedMiB = ts(time.UnixMilli(at)), int(math.Round(mem)), int(math.Round(booked))
		p.CPU, p.CPUSpare, p.VCPU, p.Sandboxes, p.Tasks = round2(p.CPU), round2(p.CPUSpare), round2(p.VCPU), round2(p.Sandboxes), round2(p.Tasks)
		index[at], minutesOf = len(points), append(minutesOf, n)
		points = append(points, p)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	split, err := s.statsByNode(step, from, node, index, minutesOf)
	if err != nil {
		return err
	}
	nodes, err := s.Nodes()
	if err != nil {
		return err
	}
	machines := []map[string]any{} // offline ones too: they have a past
	for _, n := range nodes {
		machines = append(machines, map[string]any{"id": n.ID, "name": n.Name})
	}

	var started, tasks, waiting int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM sandbox_runs WHERE started_at>=?1 AND (?2='' OR node_id=?2)`, from.UnixMilli(), node).Scan(&started)
	_ = s.DB.QueryRow(`SELECT COALESCE(SUM(tasks_started),0) FROM node_samples WHERE at>=?1 AND (?2='' OR node_id=?2)`, from.UnixMilli(), node).Scan(&tasks)
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM sandboxes WHERE deleted_at IS NULL AND json_extract(extra,'$.pendingBoot') IS NOT NULL`).Scan(&waiting)
	s.places.mu.Lock()
	for id, n := range s.places.started { // since the latest sample
		if node == "" || id == node {
			tasks += n
		}
	}
	s.places.mu.Unlock()
	return c.OK(200, "stats", map[string]any{"at": ts(now), "from": ts(from), "stepSeconds": int(step.Seconds()), "nodes": all, "points": points,
		"machines": machines, "byNode": split, "started": started, "tasksStarted": tasks, "waiting": waiting})
}

func statsMinutes(q url.Values) (int, error) {
	v := q.Get("minutes")
	if v == "" {
		return 60, nil
	}
	n, err := strconv.Atoi(v)
	if most := int(statsKeep.Minutes()); err != nil || n < 5 || n > most {
		return 0, Err(400, "invalid_range", "minutes must be 5 to "+strconv.Itoa(most)+".")
	}
	return n, nil
}

// statsByNode divides the points among the nodes. The parts add up to the
// point: each is a sum over the minutes that the point has samples of.
func (s *Server) statsByNode(step time.Duration, from time.Time, node string, index map[int64]int, minutes []float64) (map[string]*statsSplit, error) {
	rows, err := s.DB.Query(`SELECT at/?1*?1 AS b, node_id, SUM(cpu), SUM(mem_mib), SUM(sandboxes)
		FROM node_samples WHERE at>=?2 AND (?3='' OR node_id=?3) GROUP BY b, node_id`, step.Milliseconds(), from.UnixMilli(), node)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*statsSplit{}
	for rows.Next() {
		var at int64
		var id string
		var cpu, mem, vms float64
		if err := rows.Scan(&at, &id, &cpu, &mem, &vms); err != nil {
			return nil, err
		}
		i, ok := index[at]
		if !ok { // sampled since the points were read
			continue
		}
		x := out[id]
		if x == nil {
			x = &statsSplit{make([]float64, len(minutes)), make([]float64, len(minutes)), make([]float64, len(minutes))}
			out[id] = x
		}
		x.CPU[i], x.MemMiB[i], x.Sandboxes[i] = round2(cpu/minutes[i]), math.Round(mem/minutes[i]), round2(vms/minutes[i])
	}
	return out, rows.Err()
}
