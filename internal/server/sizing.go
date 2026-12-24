package server

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

// Size hints: what a sandbox really used of its RAM, told at its end and to
// the next sandbox of the same project. Booked RAM cannot be shared, so what
// nobody uses only keeps others waiting. Hints never change a size.
//
// A sandbox keeps in extra: project (a hash the client made), memPeak (bytes)
// and oomMiB (its RAM when the kernel killed processes for lack of it). They
// stay with the row of a deleted sandbox.

const (
	sizingKeep    = 30 * 24 * time.Hour
	sizingMinSecs = 180 // a shorter run says little
	sizingRuns    = 5   // the last ones of a project
	sizingMinGiB  = 4   // being too small costs more than the last GB
)

var projectRe = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// storeMemory keeps what the guest reports; a later boot never lowers it.
func (s *Server) storeMemory(sb *Sandbox, ex *proto.HistoryExport) {
	if sb == nil || ex.MemoryPeakBytes <= 0 {
		return
	}
	spec, _ := api.SizeByName(sb.Size)
	peak, oom := min(ex.MemoryPeakBytes, int64(spec.MemoryMiB)<<20), 0
	if ex.OOMKills > 0 && peak > int64(spec.MemoryMiB)<<20*3/4 { // else a container hit its own limit
		oom = spec.MemoryMiB
	}
	_, _ = s.DB.Exec(`UPDATE sandboxes SET extra=json_set(extra,'$.memPeak',MAX(?1,COALESCE(json_extract(extra,'$.memPeak'),0)),'$.oomMiB',MAX(?2,COALESCE(json_extract(extra,'$.oomMiB'),0)))
		WHERE id=?3 AND (COALESCE(json_extract(extra,'$.memPeak'),0)<?1 OR COALESCE(json_extract(extra,'$.oomMiB'),0)<?2)`, peak, oom, sb.ID)
}

// suggestSize is the size with less RAM that a peak leaves room for, "" when
// it saves too little.
func suggestSize(spec api.SizeSpec, peak int64, oomMiB int) string {
	gib := max(sizingMinGiB, int(math.Ceil(float64(peak)/(1<<30)*1.25+0.5)))
	booked := spec.MemoryMiB / 1024
	if peak <= 0 || gib*1024 <= oomMiB || booked-gib < 2 || gib*4 > booked*3 {
		return ""
	}
	t, _ := api.SizeByName(fmt.Sprintf("%dc%dg", spec.VCPU, gib))
	return t.Name
}

// memoryUsage is the "memory" of GET /sandboxes/{id}/usage (nil: not measured).
func (s *Server) memoryUsage(ctx context.Context, sb *Sandbox) map[string]any {
	if sb.Monitoring && sb.Usable() && s.hist != nil {
		if _, busy := s.hist.busy.LoadOrStore(sb.ID, struct{}{}); !busy { // the peak is often at the end
			ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
			_ = s.hist.pull(ctx, sb, false)
			cancel()
			s.hist.busy.Delete(sb.ID)
		}
		if fresh, err := s.SandboxByID(sb.ID); err == nil {
			sb = fresh
		}
	}
	peak, _ := sb.Extra["memPeak"].(float64)
	if peak <= 0 {
		return nil
	}
	oomMiB, _ := sb.Extra["oomMiB"].(float64)
	spec, _ := api.SizeByName(sb.Size)
	out := map[string]any{"peakGB": gb1(int64(peak)), "bookedGB": spec.MemoryMiB / 1024}
	if int(oomMiB) >= spec.MemoryMiB {
		out["outOfMemory"] = true
		if t, ok := api.SizeByName(fmt.Sprintf("%dc%dg", spec.VCPU, min(2*spec.MemoryMiB/1024, api.MaxMemGiB))); ok && t.MemoryMiB > spec.MemoryMiB {
			out["suggestedType"] = t.Name
		}
	} else if secs, _ := s.usageSeconds(sb.ID, 0, store.Now()); secs >= sizingMinSecs*spec.Multiplier {
		if t := suggestSize(spec, int64(peak), int(oomMiB)); t != "" {
			out["suggestedType"] = t
		}
	}
	return out
}

// projectSizeHint is what earlier sandboxes of owner's project needed, when
// that is much less than spec (nil: nothing to say).
func (s *Server) projectSizeHint(owner, project string, spec api.SizeSpec) map[string]any {
	if !projectRe.MatchString(project) {
		return nil
	}
	rows, err := s.DB.Query(`SELECT id, size, json_extract(extra,'$.memPeak'), COALESCE(json_extract(extra,'$.oomMiB'),0) FROM sandboxes
		WHERE owner_id=? AND created_at>? AND json_extract(extra,'$.project')=? AND json_extract(extra,'$.memPeak')>0 ORDER BY created_at DESC LIMIT 50`,
		owner, store.Now()-sizingKeep.Milliseconds(), project)
	if err != nil {
		return nil
	}
	type run struct {
		id, size string
		peak     int64
		oomMiB   int
	}
	var runs []run
	for rows.Next() {
		var r run
		if rows.Scan(&r.id, &r.size, &r.peak, &r.oomMiB) == nil {
			runs = append(runs, r)
		}
	}
	rows.Close()
	n, peak, oomMiB := 0, int64(0), 0
	for _, r := range runs {
		was, _ := api.SizeByName(r.size)
		if secs, _ := s.usageSeconds(r.id, 0, store.Now()); secs < sizingMinSecs*was.Multiplier {
			continue
		}
		peak, oomMiB = max(peak, r.peak), max(oomMiB, r.oomMiB)
		if n++; n == sizingRuns {
			break
		}
	}
	t := suggestSize(spec, peak, oomMiB)
	if n < 2 || t == "" {
		return nil
	}
	return map[string]any{"sandboxes": n, "peakGB": gb1(peak), "bookedGB": spec.MemoryMiB / 1024, "suggestedType": t}
}

func gb1(b int64) float64 { return math.Round(float64(b)/(1<<30)*10) / 10 }
