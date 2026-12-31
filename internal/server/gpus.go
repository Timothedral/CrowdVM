package server

// Shared and whole GPUs. Sandboxes with placement.sharedGpu use one GPU
// together, one with placement.gpu has it to itself, and a node that can move its
// GPUs between the two (PassthroughGPU.Shared) does so as the server asks.
//
// Whoever wants a whole GPU waits in line, first come first served. Each one in
// line holds the GPU that will be free soonest: nobody else gets on it, so new
// shared sandboxes cannot keep the line waiting. Those already on it may go on
// for GPUShareFor; then they are told and move to another GPU.

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/compat"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

// Vars so tests can shorten them.
var (
	// GPUWait: how long a sandbox stays in line for a whole GPU.
	GPUWait = 12 * time.Hour
	// GPUShareFor: how long one in line waits before those that share its GPU move,
	// GPUMoveNotice after they are told.
	GPUShareFor   = time.Hour
	GPUMoveNotice = 10 * time.Minute
)

// gpuPack: this many sandboxes go on one GPU before a free one is used, so that
// one stays free for whoever needs it whole.
const gpuPack = 4

type gpuCard struct {
	proto.PassthroughGPU
	node    *Node
	whole   string      // the sandbox that has it to itself
	sharers []string    // the sandboxes that share it
	stuck   int         // how many of all these do not make way (reapGPUs)
	told    bool        // some know that they have to, or do so now
	used    proto.Usage // their sizes
	held    *gpuWaiter  // the one in line that gets it next
}

type gpuWaiter struct {
	id    string
	since int64
	req   schedReq
}

// gpuQueue: the sandboxes in line for a whole GPU, in the order they came.
func (s *Server) gpuQueue() (out []*gpuWaiter) {
	rows, err := s.DB.Query(`SELECT id, COALESCE(json_extract(extra,'$.pendingBoot.since'),0) AS since, size, owner_id, COALESCE(org_id,''), placement, COALESCE(disk,'')='luks', COALESCE(json_extract(extra,'$.pendingBoot.parent'),'') FROM sandboxes
		WHERE deleted_at IS NULL AND node_id IS NULL AND state IN ('provisioning','cloning') AND json_extract(extra,'$.pendingBoot.kind') IS NOT NULL
		AND json_extract(placement,'$.gpu')=1 AND COALESCE(json_extract(extra,'$.pendingBoot.deadline'),0)>=? ORDER BY since, id`, store.Now())
	if err != nil {
		return nil
	}
	type owner struct{ user, org string }
	var owners []owner
	for rows.Next() {
		w, o := &gpuWaiter{}, owner{}
		var size, placement, parent string
		if rows.Scan(&w.id, &w.since, &size, &o.user, &o.org, &placement, &w.req.Encrypted, &parent) == nil && json.Unmarshal([]byte(placement), &w.req.Placement) == nil {
			w.req.Size, _ = api.SizeByName(size)
			if parent != "" {
				w.req.Chain = []string{parent}
			}
			out, owners = append(out, w), append(owners, o)
		}
	}
	rows.Close()
	for i, w := range out {
		w.req.Owners = s.ownersFor(owners[i].user, owners[i].org)
	}
	return out
}

// gpuCards lists the GPUs of nodes (by node id) with who uses them, and lets each
// one of queue hold one.
func (s *Server) gpuCards(nodes []*Node, queue []*gpuWaiter) map[string][]*gpuCard {
	cards := map[string][]*gpuCard{}
	for _, n := range nodes {
		for _, g := range n.Info.GPUs {
			cards[n.ID] = append(cards[n.ID], &gpuCard{PassthroughGPU: g, node: n})
		}
	}
	if len(cards) == 0 {
		return cards
	}
	rows, err := s.DB.Query(`SELECT id, node_id, size, snapshots_enabled, COALESCE(json_extract(extra,'$.sharedCpu'),0), COALESCE(json_extract(placement,'$.gpu'),0), COALESCE(json_extract(extra,'$.gpuCard'),'') AS card,
		json_extract(extra,'$.gpuMoveAt') IS NOT NULL OR state='archiving' AND COALESCE(json_extract(extra,'$.stopReason'),'')='gpu_needed' FROM sandboxes
		WHERE node_id IS NOT NULL AND deleted_at IS NULL AND ` + liveStates + ` AND (json_extract(placement,'$.gpu')=1 OR card<>'') ORDER BY card='', id`)
	if err != nil {
		return cards
	}
	for rows.Next() {
		var id, node, size, addr string
		var whole, saved, sharedCPU, told bool
		if rows.Scan(&id, &node, &size, &saved, &sharedCPU, &whole, &addr, &told) != nil {
			continue
		}
		// A node that does not switch GPUs may be too old to take the one it is
		// told, and a server before 0.1.18 told none: the node knows, or it is any.
		i := slices.IndexFunc(cards[node], func(c *gpuCard) bool { return c.InUse == id && (addr == "" || c.Shared == nil) })
		if i < 0 {
			i = slices.IndexFunc(cards[node], func(c *gpuCard) bool { return c.Address == addr })
		}
		if i < 0 && whole {
			i = slices.IndexFunc(cards[node], func(c *gpuCard) bool { return c.whole == "" && len(c.sharers) == 0 })
		}
		if i < 0 {
			continue
		}
		c := cards[node][i]
		if whole {
			c.whole = id
		} else {
			c.sharers = append(c.sharers, id)
		}
		if whole || !saved {
			c.stuck++
		}
		c.told = c.told || told
		spec, _ := api.SizeByName(size)
		if !sharedCPU {
			c.used.VCPU += spec.VCPU
		}
		c.used.MemoryMiB, c.used.DiskGiB, c.used.VMs = c.used.MemoryMiB+spec.MemoryMiB, c.used.DiskGiB+spec.DiskGiB, c.used.VMs+1
	}
	rows.Close()
	if len(queue) == 0 {
		return cards
	}
	online, haveCurrent, now, reserved := s.nodes.online(), s.currentNodeOnline(), time.Now(), s.reservations("")
	for _, w := range queue {
		var best *gpuCard
		least, encrypted := 0, w.req.encrypted(s)
		for _, n := range nodes { // as in pick
			if online[n.ID] == nil || n.Disabled || n.Info.Paused || nodeOutdated(n) && haveCurrent || encrypted && !n.Info.GuestChannel ||
				matchReason(n, w.req.Placement, w.req.Owners) != "" || !n.everFits(n.capacity(false), w.req.Size) {
				continue
			}
			ll, ahead := online[n.ID].liveLoad(now), kept(cards[n.ID], schedReq{ID: w.id, Since: w.since})
			for _, c := range cards[n.ID] {
				if c.held != nil {
					continue
				}
				// The one that is free soonest, on a node with room once it is.
				// One whose sandboxes were told stays the one, unless another is
				// free now: else a node that is short now and then has them all told
				// over and over, and nobody moves.
				t, u, l := c.stuck<<10+2*c.users(), reserved[n.ID], ll
				u.Usage, l = less(u.Usage, c.used, l)
				u.VCPU += ahead.VCPU - c.used.VCPU
				u.MemoryMiB, u.VMs = u.MemoryMiB+ahead.MemoryMiB, u.VMs+ahead.VMs
				if _, _, _, why := n.fit(n.capacity(true), u, w.req.Size, l); why != "" {
					t += 1 << 20
				}
				if c.told {
					t = 1
				}
				if best == nil || t < least {
					best, least = c, t
				}
			}
		}
		if best != nil {
			best.held = w
		}
	}
	return cards
}

// users: how many sandboxes have this GPU.
func (c *gpuCard) users() int { return c.used.VMs }

// ahead reports whether w comes before req, which is not in line yet without Since.
func (w *gpuWaiter) ahead(req schedReq) bool {
	return req.Since == 0 || w.since < req.Since || w.since == req.Since && w.id < req.ID
}

// kept is the room on a node that those in line ahead of req need besides
// their GPU there, less what comes free with that GPU.
func kept(cards []*gpuCard, req schedReq) (u proto.Usage) {
	for _, c := range cards {
		if c.held != nil && c.held.ahead(req) {
			u.VCPU += max(0, c.held.req.Size.VCPU-c.used.VCPU)
			u.MemoryMiB += max(0, c.held.req.Size.MemoryMiB-c.used.MemoryMiB)
			u.VMs += max(0, 1-c.used.VMs)
		}
	}
	return u
}

// sharesGPU: what sandboxes get from g when they share it is enough for want
// ("vulkan" or "opengl").
func sharesGPU(g *proto.SharedGPU, want string) bool {
	return g != nil && (g.Vulkan || want != "vulkan")
}

// pickCard chooses the GPU of n for req ("": none, or the one n shares anyway).
func pickCard(n *Node, cards []*gpuCard, req schedReq) (addr, why string) {
	var best *gpuCard
	p := req.Placement
	switch {
	case p.GPU:
		for _, c := range cards {
			if c.users() == 0 && (c.held == nil || !c.held.ahead(req)) && (best == nil || best.Shared != nil && c.Shared == nil) {
				best = c
			}
		}
		if best == nil {
			if slices.ContainsFunc(cards, func(c *gpuCard) bool { return c.held != nil && c.held.ahead(req) }) {
				return "", "others wait in line for its GPUs"
			}
			return "", "all GPUs in use"
		}
	case p.SharedGPU != "" && !sharesGPU(n.Info.SharedGPU, p.SharedGPU):
		for _, c := range cards {
			if c.whole != "" || c.held != nil || !sharesGPU(c.Shared, p.SharedGPU) {
				continue
			}
			a, b := len(c.sharers), 0
			if best != nil {
				b = len(best.sharers)
			}
			// The fullest below gpuPack, else the emptiest.
			if best == nil || a < gpuPack && (b >= gpuPack || a > b) || a >= gpuPack && a < b {
				best = c
			}
		}
		if best == nil {
			return "", "its GPUs are in use by sandboxes that need a whole one, or kept for the next in line"
		}
	default:
		return "", ""
	}
	return best.Address, ""
}

// gpuPlace is sb's place in line for a whole GPU, from 1 (0: not in line).
func (s *Server) gpuPlace(sb *Sandbox) int {
	if !sb.Placement.GPU || sb.NodeID != "" {
		return 0
	}
	return 1 + slices.IndexFunc(s.gpuQueue(), func(w *gpuWaiter) bool { return w.id == sb.ID })
}

// gpuWanted: since when somebody waits in line for the whole GPU that sb has.
func (s *Server) gpuWanted(sb *Sandbox) *time.Time {
	if !sb.Placement.GPU || !sb.Usable() {
		return nil
	}
	queue := s.gpuQueue()
	if len(queue) == 0 {
		return nil
	}
	n, err := s.NodeByID(sb.NodeID)
	if err != nil {
		return nil
	}
	for _, w := range queue {
		if matchReason(n, w.req.Placement, w.req.Owners) == "" {
			t := store.Time(w.since)
			return &t
		}
	}
	return nil
}

func gpuCardOf(sb *Sandbox) string { a, _ := sb.Extra["gpuCard"].(string); return a }

func gpuMoveAt(sb *Sandbox) *time.Time {
	ms, _ := sb.Extra["gpuMoveAt"].(float64)
	if ms == 0 {
		return nil
	}
	t := store.Time(int64(ms))
	return &t
}

// reapGPUs (reaper pass) moves the sandboxes off a shared GPU that one in line
// has held for GPUShareFor. Not those without snapshots: they would lose their
// work, and end with their TTL.
func (s *Server) reapGPUs() {
	told := map[string]bool{}
	for _, id := range s.walletIDs(`SELECT id FROM sandboxes WHERE deleted_at IS NULL AND json_extract(extra,'$.gpuMoveAt') IS NOT NULL`) {
		told[id] = true
	}
	queue := s.gpuQueue()
	if len(queue) == 0 && len(told) == 0 {
		return
	}
	nodes, err := s.Nodes()
	if err != nil {
		return
	}
	s.schedMu.Lock()
	cards := s.gpuCards(nodes, queue)
	s.schedMu.Unlock()
	now := time.Now()
	for _, list := range cards {
		for _, c := range list {
			if c.held == nil || now.Sub(store.Time(c.held.since)) < GPUShareFor {
				continue
			}
			for _, id := range c.sharers {
				sb, err := s.SandboxByID(id)
				if err != nil || !sb.Usable() || !sb.SnapshotsEnabled {
					continue
				}
				delete(told, id)
				switch at := gpuMoveAt(sb); {
				case at == nil:
					t := now.Add(GPUMoveNotice)
					_ = s.SetSandboxExtra(id, "gpuMoveAt", t.UnixMilli())
					s.notifySandbox(sb, "gpu_move", "warning", 0, "Sandbox will move to another GPU",
						fmt.Sprintf("Another sandbox has waited for a whole GPU for %s. At %s, %s is stopped with its disk saved and starts again on another shared GPU as soon as there is room. Its processes end.",
							now.Sub(store.Time(c.held.since)).Round(time.Minute), clockUTC(t), sb.Name))
				case !now.Before(*at):
					s.moveOffGPU(sb)
				}
			}
		}
	}
	for id := range told { // the one in line got a GPU elsewhere, or gave up
		_ = s.SetSandboxExtra(id, "gpuMoveAt", nil)
	}
}

// movesOffGPU: a stop that moveOffGPU began is still its own, not the user's too.
func movesOffGPU(sb *Sandbox) bool {
	again, _ := sb.Extra["resumeAfterStop"].(bool)
	return again && sb.Extra["stopReason"] == "gpu_needed"
}

func (s *Server) moveOffGPU(sb *Sandbox) {
	if sb.StopID != "" {
		if o, err := s.stopByID(sb.StopID); err == nil && o.Status == "failing" {
			return // the reaper retries that stop
		}
	}
	if _, err := s.requestStop(sb, false, "gpu_needed"); err != nil {
		if err != errStays {
			s.Log.Warn("move off a GPU", "sandbox", sb.ID, "err", err)
		}
		return
	}
	s.Log.Info("moving a sandbox off a GPU that is needed whole", "sandbox", sb.ID, "node", sb.NodeID)
}

// gpusJSON is the use of n's GPUs for the node page.
func (s *Server) gpusJSON(n *Node) []map[string]any {
	out := []map[string]any{}
	if len(n.Info.GPUs) == 0 {
		return out
	}
	nodes, queue := []*Node{n}, s.gpuQueue()
	if len(queue) > 0 { // who holds which is a matter of all nodes
		var err error
		if nodes, err = s.Nodes(); err != nil {
			return out
		}
	}
	for _, c := range s.gpuCards(nodes, queue)[n.ID] {
		use, k := "free", len(c.sharers)
		if c.whole != "" {
			use, k = "whole", 1
		} else if k > 0 {
			use = "shared"
		}
		out = append(out, map[string]any{"address": c.Address, "model": c.Model, "use": use, "sandboxes": k, "shareable": c.Shared != nil, "kept": c.held != nil})
	}
	return out
}

// gpuNotice is the notice about sb's GPU, if there is one.
func (s *Server) gpuNotice(sb *Sandbox) *compat.Notice {
	if at := gpuMoveAt(sb); at != nil && sb.Usable() {
		return &compat.Notice{Kind: compat.NoticeMoving, ID: sb.ID, At: *at, GPU: true}
	}
	if since := s.gpuWanted(sb); since != nil {
		return &compat.Notice{Kind: compat.NoticeWanted, ID: sb.ID, At: *since}
	}
	return nil
}
