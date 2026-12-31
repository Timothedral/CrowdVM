package server

// Spare sandboxes run on CPU time that booked ones leave idle: the node gives
// their machine the lowest CPU priority (VMSpec.Spare), so their vCPUs book
// nothing. RAM cannot be lent twice: it counts in full, and when another
// sandbox waits for it, spare ones end. They keep no snapshots and whoever
// starts one must be able to start it again.

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

// spareMaxCPU: with less idle CPU than this leaves, a spare sandbox gets too
// little to boot in time. What spare sandboxes use themselves does not count.
const spareMaxCPU = 0.8

const (
	spareEndedReason = "spare_ended"
	spareEndedMsg    = "The machine was needed for another sandbox, so this spare sandbox ended. Its disk is gone; the job can be started again."
)

// spareEnded: the server took sb's room for another sandbox.
func spareEnded(sb *Sandbox) bool {
	return sb.Extra["stopReason"] == spareEndedReason && (sb.State == api.StateArchiving || sb.State == api.StateArchived)
}

// spareRoomWait is how long a failFast request waits for the room of a spare
// sandbox that ends for it (it takes well under a second).
const spareRoomWait = 30 * time.Second

// waitFor is the pendingBoot.Deadline of a request that waits (0: the default).
func waitFor(failFast bool) int64 {
	if failFast {
		return store.Now() + spareRoomWait.Milliseconds()
	}
	return 0
}

func (s *Server) sparesOn(nodeID string) []*Sandbox {
	return s.sandboxesOn(nodeID, liveStates+` AND json_extract(placement,'$.spare')`)
}

// spareRoom is how many vCPUs of n its spare sandboxes have, and why another
// one gets no CPU time there ("": it does). Together they have at most the vCPUs
// that n lends, and more of them do not help once they use all that is idle.
func (s *Server) spareRoom(n *Node, req schedReq, ll *liveLoad) (vcpu int, why string) {
	busy, running := 0.0, 0
	if ll != nil {
		busy = ll.CPU
	}
	for _, sb := range s.sparesOn(n.ID) {
		if slices.ContainsFunc(req.Without, func(w *Sandbox) bool { return w.ID == sb.ID }) {
			continue
		}
		spec, _ := api.SizeByName(sb.Size)
		vcpu += spec.VCPU
		running++
	}
	if running > 0 && ll != nil {
		busy = max(busy, ll.CPUAll)
	}
	switch c := n.capacity(true); {
	case running > 0 && !n.Info.ManySpares:
		why = "already runs a spare sandbox (more need crowdvm-node 0.1.12)"
	case busy > spareMaxCPU:
		why = "no idle CPU for a spare sandbox"
	case vcpu+req.Size.VCPU > c.VCPU:
		why = fmt.Sprintf("its spare sandboxes have %d of at most %d vCPUs, %d more needed", vcpu, c.VCPU, req.Size.VCPU)
	}
	return vcpu, why
}

// spareHint goes with an answer that a request has no room.
const spareHint = " If you can start over, retry now with --spare (API: \"spare\": true) to use idle CPU time. CrowdVM erases a spare sandbox when an ordinary one needs room."

// sharedGPUHint: a request for a GPU of its own has no room, a shared one is free.
const sharedGPUHint = " To render only (Vulkan or OpenGL, no CUDA), retry now with --gpu and without --node (API: \"placement\": {\"sharedGpu\": \"vulkan\"})."

// fitsSharedGPU: req asks for a GPU of its own, has no room and would start now
// on a shared one, on any node.
func (s *Server) fitsSharedGPU(sbID string, req schedReq) bool {
	if !req.Placement.GPU {
		return false
	}
	req.Placement.GPU, req.Placement.SharedGPU, req.Placement.Node = false, "vulkan", ""
	req.Rekey = s.needsRekey(sbID)
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	_, err := s.pickNode(req)
	return err == nil
}

// fitsSpare: req, of sandbox sbID, has no room and would start now as a spare one.
// Who asks cannot know: booked vCPUs say nothing about how busy they are.
func (s *Server) fitsSpare(sbID string, req schedReq) bool {
	if p := req.Placement; p.Spare || p.GPU || p.SharedGPU != "" || p.Nested {
		return false
	}
	req.Placement.Spare, req.Rekey = true, s.needsRekey(sbID)
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	_, err := s.pickNode(req)
	return err == nil
}

// sparesFit is how many spare sandboxes of size sz n could start now: as many as
// have idle threads of their own, at least one where spareRoom sees room.
func (s *Server) sparesFit(n *Node, used proto.Usage, sz api.SizeSpec, ll *liveLoad) int {
	vcpu, why := s.spareRoom(n, schedReq{Size: sz}, ll)
	if why != "" {
		return 0
	}
	room := n.capacity(true).VCPU - vcpu
	if ll != nil {
		idle := int((1 - max(ll.CPU, ll.CPUAll)) * float64(n.threads()))
		if ll.CPUAll > spareMaxCPU { // the first one still starts, see spareRoom
			idle = 0
		}
		room = min(room, max(idle, sz.VCPU))
	}
	fit := 0
	for used.VCPU = 0; (fit+1)*sz.VCPU <= room && (fit == 0 || n.Info.ManySpares); fit++ {
		if _, hot, why := assess(n.capacity(true), used, sz, ll); why != "" || hot {
			break
		}
		used.MemoryMiB, used.DiskGiB, used.VMs = used.MemoryMiB+sz.MemoryMiB, used.DiskGiB+sz.DiskGiB, used.VMs+1
	}
	return fit
}

// endSpareFor ends the spare sandboxes that keep req (of sandbox sbID, "": not
// made yet) from starting, if that is
// what does, and reports whether that makes room. Those that end already come
// first, then those that wait for tasks, else the newest: they lose least. For
// another spare sandbox only those that wait for tasks end.
func (s *Server) endSpareFor(sbID string, req schedReq) bool {
	req.ID, req.Rekey = sbID, s.needsRekey(sbID)
	const (
		ending = iota
		unused
		atWork
	)
	rank := map[string]int{}
	order := func(a, b *Sandbox) int {
		return cmp.Or(rank[a.ID]-rank[b.ID], b.CreatedAt.Compare(a.CreatedAt))
	}
	var best []*Sandbox // in this order
	for id := range s.nodes.online() {
		if req.Only != "" && req.Only != id {
			continue
		}
		var spares []*Sandbox
		for _, sb := range s.sparesOn(id) {
			switch {
			case s.withoutTasks(sb):
				rank[sb.ID] = unused
			case req.Placement.Spare:
				continue
			default:
				rank[sb.ID] = atWork
			}
			if sb.State == api.StateArchiving {
				rank[sb.ID] = ending
			}
			spares = append(spares, sb)
		}
		slices.SortFunc(spares, order)
		fits := func(without []*Sandbox) bool {
			r := req
			r.Without, r.Only = without, id
			s.schedMu.Lock()
			defer s.schedMu.Unlock()
			_, err := s.pickNode(r)
			return err == nil
		}
		end := spares
		if !fits(end) {
			continue
		}
		for _, sb := range slices.Backward(spares) { // is it enough without this one?
			if fewer := slices.DeleteFunc(slices.Clone(end), func(e *Sandbox) bool { return e == sb }); fits(fewer) {
				end = fewer
			}
		}
		if len(end) == 0 {
			return true // room came free meanwhile
		}
		last := end[len(end)-1]
		if len(end) > 1 { // one that is as good to end may do
			for _, sb := range spares {
				if rank[sb.ID] <= rank[last.ID] && fits([]*Sandbox{sb}) {
					end, last = []*Sandbox{sb}, sb
					break
				}
			}
		}
		if best == nil {
			best = end
		} else if b := best[len(best)-1]; cmp.Or(rank[last.ID]-rank[b.ID], len(end)-len(best), order(last, b)) < 0 {
			best = end
		}
	}
	for _, sb := range best {
		if sb.State == api.StateArchiving {
			continue
		}
		if _, err := s.requestStop(sb, true, spareEndedReason); err != nil {
			s.Log.Warn("end spare sandbox", "sandbox", sb.ID, "err", err)
			return false
		}
		if !isTaskSandbox(sb) { // tasks start again by themselves
			s.notifySandbox(sb, "spare_ended", "info", 0, "Spare sandbox ended", spareEndedMsg)
		}
	}
	return best != nil
}

// without is what used and ll of w's node will be once w has left it. How much
// of its RAM w really holds is not known: all of it, at most.
func without(w *Sandbox, used proto.Usage, ll *liveLoad) (proto.Usage, *liveLoad) {
	spec, _ := api.SizeByName(w.Size)
	spec = diskSpec(w, spec)
	return less(used, proto.Usage{MemoryMiB: spec.MemoryMiB, DiskGiB: spec.DiskGiB, VMs: 1}, ll)
}

func less(used, gone proto.Usage, ll *liveLoad) (proto.Usage, *liveLoad) {
	used.MemoryMiB, used.DiskGiB, used.VMs = used.MemoryMiB-gone.MemoryMiB, used.DiskGiB-gone.DiskGiB, used.VMs-gone.VMs
	if ll != nil {
		l := *ll
		l.MemAvailMiB = min(l.MemAvailMiB+gone.MemoryMiB, l.MemTotalMiB)
		ll = &l
	}
	return used, ll
}
