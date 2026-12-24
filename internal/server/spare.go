package server

// Spare sandboxes run on CPU time that booked ones leave idle: the node gives
// their machine the lowest CPU priority (VMSpec.Spare), so their vCPUs book
// nothing. RAM cannot be lent twice: it counts in full, and when another
// sandbox waits for it, the spare one ends. It keeps no snapshots and whoever
// starts one must be able to start it again. One per node.

import (
	"slices"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
)

const (
	spareEndedReason = "spare_ended"
	spareEndedMsg    = "The machine was needed for another sandbox, so this spare sandbox ended. Its disk is gone; the job can be started again."
)

// spareEnded: the server took sb's room for another sandbox.
func spareEnded(sb *Sandbox) bool {
	return sb.Extra["stopReason"] == spareEndedReason && (sb.State == api.StateArchiving || sb.State == api.StateArchived)
}

func (s *Server) sparesOn(nodeID string) []*Sandbox {
	return s.sandboxesOn(nodeID, liveStates+` AND json_extract(placement,'$.spare')`)
}

// endSpareFor ends the spare sandbox that keeps req from starting, if there is
// one. The one that ends already comes first, else the newest: it loses least.
func (s *Server) endSpareFor(req schedReq) {
	if req.Placement.Spare {
		return
	}
	var spares []*Sandbox
	for id := range s.nodes.online() {
		spares = append(spares, s.sparesOn(id)...)
	}
	slices.SortFunc(spares, func(a, b *Sandbox) int {
		if x, y := a.State == api.StateArchiving, b.State == api.StateArchiving; x != y {
			return map[bool]int{true: -1, false: 1}[x]
		}
		return b.CreatedAt.Compare(a.CreatedAt)
	})
	for _, sb := range spares {
		req.Without, req.Only = sb, sb.NodeID
		s.schedMu.Lock()
		_, err := s.pickNode(req)
		s.schedMu.Unlock()
		if err != nil {
			continue
		}
		if sb.State != api.StateArchiving {
			if _, err := s.requestStop(sb, true, spareEndedReason); err != nil {
				s.Log.Warn("end spare sandbox", "sandbox", sb.ID, "err", err)
				return
			}
			s.notifySandbox(sb, "spare_ended", "info", 0, "Spare sandbox ended", spareEndedMsg)
		}
		return
	}
}

// without is what used and ll of w's node will be once w has left it. How much
// of its RAM w really holds is not known: all of it, at most.
func without(w *Sandbox, used proto.Usage, ll *liveLoad) (proto.Usage, *liveLoad) {
	spec, _ := api.SizeByName(w.Size)
	spec = diskSpec(w, spec)
	used.MemoryMiB, used.DiskGiB, used.VMs = used.MemoryMiB-spec.MemoryMiB, used.DiskGiB-spec.DiskGiB, used.VMs-1
	if ll != nil {
		l := *ll
		l.MemAvailMiB = min(l.MemAvailMiB+spec.MemoryMiB, l.MemTotalMiB)
		ll = &l
	}
	return used, ll
}
