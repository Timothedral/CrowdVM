package server

// Boots waiting for a node:
//
//   - SIZE-011: without failFast, create/resume/fork do not fail when the
//     pool is full right now; the sandbox stays "provisioning" (fork:
//     "cloning") with no node and the reaper retries placement until
//     capacityWait has passed (then error out_of_capacity). Requests that no
//     registered node could ever satisfy still fail at once.
//   - LIFE-014: a resume while the sandbox is stopping boots again on the
//     same node (its disk is there) as soon as the stop has finished.
//   - LIFE-041: a sandbox whose node was lost is rebuilt on another node
//     from its latest uploaded snapshot.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

// pendingBoot is a boot waiting for placement (extra.pendingBoot).
type pendingBoot struct {
	Kind      proto.BootKind `json:"kind"`
	FirstBoot bool           `json:"firstBoot,omitempty"`
	Parent    string         `json:"parent,omitempty"`
	LiveFrom  string         `json:"liveFrom,omitempty"`
	Cleanup   string         `json:"cleanup,omitempty"`
	Prefer    string         `json:"prefer,omitempty"`  // try this node first
	Exclude   string         `json:"exclude,omitempty"` // never this node
	Since     int64          `json:"since"`
	Deadline  int64          `json:"deadline"`
	State     string         `json:"state"` // provisioning | cloning
	Reason    string         `json:"reason,omitempty"`
	NoRoom    string         `json:"noRoom,omitempty"`    // why no node takes its disk (pickNode)
	MaySpare  bool           `json:"maySpare,omitempty"`  // nothing in the request rules a spare sandbox out
	FitsSpare bool           `json:"fitsSpare,omitempty"` // and it would start as one now
	NotBefore int64          `json:"notBefore,omitempty"` // a node refused it: wait for fresh capacity data
	Refused   string         `json:"refused,omitempty"`   // schedReq.Refused, for one try
	Tried     []string       `json:"tried,omitempty"`     // schedReq.Tried, until no other node has room
	Run       int64          `json:"run,omitempty"`       // extra.boot: startedAt of the server that boots it
}

func pendingBootOf(sb *Sandbox) *pendingBoot { return bootIn(sb, "pendingBoot") }

func bootIn(sb *Sandbox, key string) *pendingBoot {
	v, ok := sb.Extra[key]
	if !ok || v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	var pb pendingBoot
	if json.Unmarshal(b, &pb) != nil || pb.Kind == "" {
		return nil
	}
	return &pb
}

// couldEverPlace reports whether some registered, enabled node (online or
// not) matches req's placement and is big enough for its size.
func (s *Server) couldEverPlace(req schedReq) bool {
	nodes, err := s.Nodes()
	if err != nil {
		return false
	}
	for _, n := range nodes {
		// A paused node counts: its owner can resume it, so a request waits
		// for it (only the scheduler and failFast skip it).
		if n.Disabled || n.ID == req.Exclude || (req.Only != "" && n.ID != req.Only) {
			continue
		}
		if matchReason(n, req.Placement, req.Owners) != "" {
			continue
		}
		if !n.Info.GuestChannel && req.encrypted(s) {
			continue
		}
		c := n.capacity(false)
		if len(req.Chain) > 0 && s.hasLocation(req.Chain[0], n.ID) {
			c = req.onHolder(n, c)
		}
		if n.everFits(c, req.Size) {
			return true
		}
	}
	return false
}

// neverFitsErr: no node of the pool (that the request may use) can ever
// host this size, so waiting is pointless: a final error naming the sizes
// that are available instead of a retryable out_of_capacity.
func (s *Server) neverFitsErr(req schedReq, orig error) error {
	small := req
	small.Size, _ = api.SizeByName(fmt.Sprintf("%dc%dg", api.MinVCPU, api.MinMemGiB))
	if !s.couldEverPlace(small) {
		return orig // not about the size: no usable node at all (its own error says why)
	}
	var ok []string
	for _, sz := range api.Sizes {
		r := req
		r.Size = sz
		if s.couldEverPlace(r) {
			ok = append(ok, sz.Name)
		}
	}
	where := "No node in this pool"
	if !req.Placement.empty() || req.Only != "" {
		where = "No node that matches the placement" // --node, --gpu, ...: not the whole pool
	}
	msg := fmt.Sprintf("%s can host a %s sandbox (%d vCPU, %d GiB memory).", where, req.Size.Name, req.Size.VCPU, req.Size.MemoryMiB/1024)
	if len(ok) > 0 {
		msg += " Sizes that fit: " + strings.Join(ok, ", ") + " (--type " + ok[len(ok)-1] + "). See `crowdvm limits`."
	} else {
		msg += " No node is online that this sandbox may use."
	}
	return ErrD(409, "size_unavailable", msg, map[string]any{"type": req.Size.Name, "availableTypes": ok, "retryable": false})
}

// queueBoot parks sb (no node) until a node has room, then boots it.
func (s *Server) queueBoot(id string, pb pendingBoot) bool { return s.queueBootFrom(id, "", pb) }

// queueBootFrom is queueBoot for a boot that node did not take ("" = always).
// It does nothing when the sandbox came up or left that node meanwhile: a node
// that returns may report the machine of the boot at this moment. Nor does it
// resume_after_stop when a stop called that off (requestStopLocked), or a user
// resumed it already.
func (s *Server) queueBootFrom(id, node string, pb pendingBoot) bool {
	now := store.Now()
	if pb.Since == 0 {
		pb.Since = now
	}
	if pb.Deadline == 0 {
		wait := s.Cfg.CapacityWait
		if whole := false; s.DB.QueryRow(`SELECT COALESCE(json_extract(placement,'$.gpu'),0) FROM sandboxes WHERE id=?`, id).Scan(&whole) == nil && whole {
			wait = max(wait, GPUWait)
		}
		pb.Deadline = now + wait.Milliseconds()
	}
	if pb.State == "" || pb.State == api.StateProvisioned { // only a machine makes it provisioned, and nothing places it then
		pb.State = api.StateProvisioning
	}
	more := ""
	if pb.Reason == "resume_after_stop" { // its time starts again
		more = fmt.Sprintf(", stopped_at=NULL, archive_after=%d+ttl_seconds*1000", now)
	}
	res, err := s.DB.Exec(`UPDATE sandboxes SET extra=json_set(extra, '$.pendingBoot', json(?)), node_id=NULL, state=?, error=NULL, updated_at=?`+more+` WHERE id=?
		AND (?='' OR node_id=? AND state IN ('provisioning','provisioned','cloning','error'))
		AND (?<>'resume_after_stop' OR json_extract(extra,'$.resumeAfterStop') AND state='archived' AND deleted_at IS NULL)`, mustJSON(pb), pb.State, now, id, node, node, pb.Reason)
	if err != nil {
		return false
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false
	}
	if node != "" {
		s.closeRun(id) // provisioned: it was metered, and has no machine while it waits
	}
	s.Go(func(ctx context.Context) { s.tryPlace(id) })
	return true
}

// tryPlace places a waiting sandbox and starts its boot. It reports
// whether the boot started.
func (s *Server) tryPlace(id string) bool {
	unlock := s.sbLocks.Lock("place:" + id)
	defer unlock()
	sb, err := s.SandboxByID(id)
	if err != nil || sb.DeletedAt != nil || !sb.starting() || sb.NodeID != "" {
		return false
	}
	pb := pendingBootOf(sb)
	if pb == nil || pb.NotBefore > store.Now() {
		return false
	}
	spec, _ := api.SizeByName(sb.Size)
	spec = diskSpec(sb, spec) // bugs-r17-opus 9
	chainFrom := pb.Parent
	if pb.LiveFrom != "" && chainFrom == "" {
		if src, err := s.SandboxByID(pb.LiveFrom); err == nil {
			chainFrom = src.HeadSnapshotID
		}
	}
	exclude := pb.Exclude
	if pb.Reason == "evacuated" && s.evacuation(exclude) == nil {
		exclude = "" // the evacuation is over: its node may take it again (bugs-r13-opus 10)
	}
	req := schedReq{Since: pb.Since, Size: spec, Placement: sb.Placement, Chain: s.snapshotChain(chainFrom), ImageID: sb.ImageID, Exclude: exclude, Owners: s.ownersFor(sb.OwnerID, sb.OrgID), Encrypted: sb.Disk == "luks"}
	req.Resume, req.Refused, req.Tried, req.Waiting = pb.Kind == proto.BootResume, pb.Refused, pb.Tried, true
	var placeErr error
	over := sb.Placement.GPU && store.Now() > pb.Deadline // a GPU that comes free now is for the next in line
	if over {
		placeErr = errors.New("its wait is over")
	} else if pb.Prefer != "" {
		req.Only = pb.Prefer
		_, placeErr = s.placeSandbox(id, pb.State, req)
		req.Only = ""
	}
	if !over && (pb.Prefer == "" || placeErr != nil) {
		_, placeErr = s.placeSandbox(id, pb.State, req)
	}
	if errors.Is(placeErr, errInUse) {
		return false
	}
	if placeErr != nil {
		noRoom := ""
		if e := (*api.Error)(nil); errors.As(placeErr, &e) {
			noRoom, _ = e.Err.Details["noRoom"].(string)
		}
		fits := false
		if pb.MaySpare {
			r := req
			r.Tried = nil
			fits = s.fitsSpare(id, r)
		}
		changed := fits != pb.FitsSpare
		pb.FitsSpare = fits
		if store.Now() > pb.Deadline {
			_ = s.SetSandboxExtra(id, "pendingBoot", nil)
			s.auditWaited(id, pb)
			s.waitOver(sb, pb.Kind, pb.Parent, pb.Reason)
		} else if len(pb.Tried) > 0 { // all refused, or the rest is full: ask them again once their next heartbeat is in
			pb.Tried, pb.NoRoom, pb.NotBefore = nil, noRoom, store.Now()+NodeFullBackoff.Milliseconds()
			_ = s.SetSandboxExtra(id, "pendingBoot", pb)
		} else if pb.Refused != "" || pb.NoRoom != noRoom || changed {
			pb.Refused, pb.NoRoom = "", noRoom // refused, and nowhere else either: ask that node again
			_ = s.SetSandboxExtra(id, "pendingBoot", pb)
		}
		if store.Now() <= pb.Deadline {
			s.endSpareFor(id, req)
		}
		return false
	}
	if sb.ArchiveAfter != nil { // its time starts with it, not with the wait
		_ = s.updateSandbox(id, map[string]any{"archive_after": ttlDeadline(sb)})
	}
	_ = s.SetSandboxExtra(id, "bootParent", pb.Parent) // keeps the layer from the GC until boot does
	_ = s.SetSandboxExtra(id, "pendingBoot", nil)
	s.auditWaited(id, pb)
	sb, err = s.SandboxByID(id)
	if err != nil {
		return false
	}
	o := bootOpts{Kind: pb.Kind, FirstBoot: pb.FirstBoot, Parent: pb.Parent, LiveFrom: pb.LiveFrom, Cleanup: pb.Cleanup, Tried: pb.Tried, Evacuated: pb.Reason == "evacuated", Since: pb.Since}
	if sb.Placement.GPU || s.hasLocation(pb.Parent, sb.NodeID) { // boots at once: a node that keeps refusing does not extend the wait
		o.Deadline = pb.Deadline
	}
	s.startBoot(sb, o)
	return true
}

// waitOver ends a capacity wait at its deadline (reason: pendingBoot.Reason).
func (s *Server) waitOver(sb *Sandbox, kind proto.BootKind, parent, reason string) {
	if reason == "evacuated" {
		s.evacuationStranded(sb) // its disk is saved: stopped, not failed
		return
	}
	pb, waited := pendingBootOf(sb), s.Cfg.CapacityWait
	if pb != nil && pb.Deadline > pb.Since {
		waited = time.Duration(pb.Deadline-pb.Since) * time.Millisecond
	}
	msg := "out_of_capacity: no node had room for this sandbox within " + waited.Round(time.Second).String()
	if pb != nil && pb.NoRoom != "" {
		msg += ": " + pb.NoRoom
	}
	s.abortBoot(sb, kind, parent, msg)
}

// continueBoot places sb's boot again, on its node first, when the server that
// ran it is gone and the node says that it has no machine of it.
func (s *Server) continueBoot(sb *Sandbox, nodeID string) {
	res, err := s.DB.Exec(`UPDATE sandboxes SET extra=json_patch(extra, json_object('boot', json_object('run',?))) WHERE id=? AND node_id=? AND deleted_at IS NULL AND `+cutBoot,
		s.startedAt, sb.ID, nodeID, s.startedAt)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	pb := bootIn(sb, "boot") // missing: an older server, or one killed right after the placement
	switch {
	// Also when it is about an older boot (0.1.4 ran in between and does not
	// write it): never start below the last save.
	case sb.FirstBootDone && sb.HeadSnapshotID != "" && (pb == nil || workOnNode(sb) || !slices.Contains(s.snapshotChain(pb.Parent), sb.HeadSnapshotID)):
		pb = &pendingBoot{Kind: proto.BootResume, Parent: s.chainTip(sb)}
		s.wentBack(sb, pb.Parent)
	case pb == nil:
		s.failSandbox(sb.ID, "machine_lost: the server restarted before this sandbox started; resume it to start it again")
		return
	}
	pb.Prefer, pb.Cleanup, pb.Reason = nodeID, nodeID, firstNonEmpty(pb.Reason, "server_restarted")
	s.closeRun(sb.ID) // it has no machine while it waits
	s.queueBoot(sb.ID, *pb)
	s.Log.Info("continuing a boot that a server restart cut off", "sandbox", sb.ID, "node", nodeID)
}

// cutBoot (SQL, startedAt): a boot that an earlier server left unfinished.
const cutBoot = `state IN ('provisioning','provisioned','cloning') AND COALESCE(json_extract(extra,'$.boot.run'),0)<>?`

// abortBoot ends a boot that found no node: an aborted create or fork never
// had a disk, so it is cancelled (LIFE-025); a resume keeps its saved disk stopped.
func (s *Server) abortBoot(sb *Sandbox, kind proto.BootKind, parent, msg string) {
	s.bootNeverPlaced(sb, kind, msg)
	if !sb.FirstBootDone && (kind == proto.BootCreate || kind == proto.BootFork) {
		sets := map[string]any{"error": msg, "stopped_at": store.Now()}
		if kind == proto.BootFork && parent != "" {
			sets["head_snapshot_id"] = parent // resume boots the fork from its source's disk
		}
		if _, ok := s.transition(sb.ID, startingStates, api.StateCancelled, sets); ok {
			s.closeRun(sb.ID)
		}
		return
	}
	if kind == proto.BootResume {
		if _, ok := s.transition(sb.ID, startingStates, api.StateArchived,
			map[string]any{"error": msg, "stopped_at": store.Now(), "archive_after": nil,
				"health": "ok", "health_reason": nil, "degraded_since": nil}); ok {
			s.closeRun(sb.ID)
		}
		return
	}
	s.failSandbox(sb.ID, msg)
}

// placeWaiting retries every waiting boot (reaper pass).
func (s *Server) placeWaiting() {
	rows, err := s.DB.Query(`SELECT id FROM sandboxes WHERE deleted_at IS NULL AND node_id IS NULL AND state IN ('provisioning','cloning') AND json_extract(extra,'$.pendingBoot.kind') IS NOT NULL ORDER BY created_at`)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		s.tryPlace(id)
	}
}

// layerWaits: sandbox id -> the snapshot its boot waits to be uploaded.
var layerWaits sync.Map

// waitingJSON adds the capacity or upload wait to the sandbox object.
func (s *Server) waitingJSON(sb *Sandbox, m map[string]any) {
	if pb := pendingBootOf(sb); pb != nil && sb.starting() && sb.NodeID == "" {
		m["waitingForCapacity"] = true
		m["waitingSince"] = tsMs(pb.Since)
		m["waitDeadline"] = tsMs(pb.Deadline)
		m["statusMessage"] = "Waiting for a node with room for a " + sb.Size + " sandbox (vCPU, memory or disk). It starts as soon as one frees up; pass failFast to get 503 no_ready_machine instead."
		if pb.NoRoom != "" {
			m["statusMessage"] = "Waiting for a node with room for its disk: " + pb.NoRoom + "."
		} else if pb.FitsSpare {
			m["fitsSpare"] = true
			m["statusMessage"] = m["statusMessage"].(string) + spareHint + " Then delete this one, which still waits."
		}
	}
	if m["waitingForCapacity"] == true && sb.Placement.GPU {
		place := s.gpuPlace(sb)
		m["gpuQueuePlace"] = place
		m["statusMessage"] = fmt.Sprintf("Waiting in line for a whole GPU, place %d. It starts by itself. Without CUDA or exact benchmarks a shared GPU is enough and usually free now: delete this one and use --gpu.", place)
	}
	if v, ok := layerWaits.Load(sb.ID); ok && sb.starting() {
		m["waitingForSnapshot"] = v
		m["statusMessage"] = "Waiting for snapshot " + v.(string) + " to finish uploading to the server from the node that holds it."
	}
}

// ---------------------------------------------------------------------------
// LIFE-014: resume while stopping
// ---------------------------------------------------------------------------

// resumeStartChecks runs a start's gates (credits, concurrency, start
// window) for a resume during a stop, which answers before handleResume's
// own: a stop and a resume restarted a sandbox past them, also one stopped
// for its credit cap (bugs-r11-sonnet 4).
func (s *Server) resumeStartChecks(sb *Sandbox) error {
	owner, err := s.UserByID(sb.OwnerID)
	if err != nil {
		return err
	}
	var org *Org
	if sb.OrgID != "" {
		org, _ = s.OrgByID(sb.OrgID)
	}
	unlock := s.lockLimits()
	defer unlock()
	if err := s.checkCredits(owner, org); err != nil {
		return err
	}
	if err := s.checkConcurrent(owner, org, 1); err != nil {
		return err
	}
	return s.checkStarts(sb.Wallet(), 1)
}

// resumeDuringStop cancels a stop whose machine still runs, or boots the
// sandbox again on the same node right after the stop finished.
func (s *Server) resumeDuringStop(c *Ctx, sb *Sandbox, ttl OptInt) error {
	sets := map[string]any{}
	if ttl.Set {
		if ttl.Null {
			sets["ttl_seconds"] = nil
		} else {
			sets["ttl_seconds"] = ttl.Value
		}
	}
	_ = s.updateSandbox(sb.ID, sets)
	sb, _ = s.SandboxByID(sb.ID)
	if op, err := s.stopByID(sb.StopID); err == nil {
		// No attempt of the stop begins while its node is asked: it would take
		// down the machine that this resume keeps.
		_, inFlight := stopRunning.LoadOrStore(op.ID, struct{}{})
		if !inFlight {
			id := sb.ID
			defer func() {
				stopRunning.Delete(op.ID)
				s.Go(func(ctx context.Context) { s.runStop(ctx, id, op.ID) }) // does nothing once cancelled
			}()
		}
		if node := s.nodes.get(sb.NodeID); node != nil && !inFlight && op.Status != "completed" {
			cctx, cancel := context.WithTimeout(c.R.Context(), 10*time.Second)
			var st proto.VMStatus
			err := node.Do(cctx, "GET", "/v1/vms/"+sb.ID, nil, &st)
			cancel()
			if err == nil && st.State == proto.VMRunning && st.GuestReady {
				// The machine never went down: the stop is cancelled.
				_, _ = s.DB.Exec(`UPDATE stops SET status='superseded', ended_at=? WHERE id=? AND status IN ('pending','failing')`, store.Now(), op.ID)
				up := map[string]any{"archive_after": nil, "error": nil}
				if sb.TTLSeconds != nil {
					up["archive_after"] = store.Now() + int64(*sb.TTLSeconds)*1000
				}
				driveMu.Lock()
				_, ok := s.transition(sb.ID, []string{api.StateArchiving}, readyState(sb), up, Event{Type: EvSandboxReady, Reason: "stop_cancelled"})
				if ok {
					s.resumeBilling(sb.ID, "") // it answers, and its stop is no longer refused
					s.ensureRun(sb.ID)
				}
				driveMu.Unlock()
				if ok {
					sb, _ = s.SandboxByID(sb.ID)
					return c.OK(202, "sandbox.resuming", map[string]any{"id": sb.ID, "status": sb.State, "sandbox": s.SandboxJSON(sb, c.P), "stopCancelled": true})
				}
			}
		}
	}
	_ = s.SetSandboxExtra(sb.ID, "resumeAfterStop", true)
	s.afterStopResume(sb.ID) // the stop may have ended just before
	sb, _ = s.SandboxByID(sb.ID)
	msg := "The sandbox is saving its disk; it starts again on the same machine right after."
	if err := s.nodeAway(sb); err != nil {
		msg = "It starts again once its disk is saved. " + err.Message
	}
	return c.OK(202, "sandbox.resuming", map[string]any{"id": sb.ID, "status": "resuming", "sandbox": s.SandboxJSON(sb, c.P), "message": msg})
}

// afterStopResume runs from finishStop: a resume requested while stopping.
func (s *Server) afterStopResume(id string) {
	unlock := s.sbLocks.Lock("resume:" + id)
	defer unlock()
	sb, err := s.SandboxByID(id)
	if err != nil || sb.DeletedAt != nil || sb.State != api.StateArchived {
		return
	}
	again, _ := sb.Extra["resumeAfterStop"].(bool)
	from, _ := sb.Extra["evacuateFrom"].(string) // stopped by an evacuation
	if from != "" && sb.NodeID != from {
		from = "" // stale: it moved off that node another way (rebuilt, node removed)
	}
	if sb.Extra["evacuateFrom"] != nil {
		_ = s.SetSandboxExtra(id, "evacuateFrom", nil)
	}
	if !again && from == "" {
		return
	}
	defer s.SetSandboxExtra(id, "resumeAfterStop", nil) // last: SandboxJSON hides "archived" until then
	if !sb.SnapshotsEnabled {
		return // nothing was kept; the resume cannot happen
	}
	if from != "" {
		s.evacuationResume(sb, from)
		return
	}
	kind, first := proto.BootResume, false
	if sb.HeadSnapshotID == "" && !sb.FirstBootDone {
		kind, first = proto.BootCreate, true
	}
	pb := pendingBoot{Kind: kind, FirstBoot: first, Parent: sb.HeadSnapshotID, Prefer: sb.NodeID, Reason: "resume_after_stop"}
	if sb.Extra["gpuMovedAt"] != nil { // nobody asked for its stop: it waits for a GPU as long as others do for theirs
		pb.Deadline = store.Now() + GPUWait.Milliseconds()
	}
	if !s.queueBoot(id, pb) {
		return
	}
	s.recordStart(sb.Wallet(), sb.OwnerID)
	s.Bus.Publish(Event{Type: EvSandboxState, SandboxID: sb.ID, SandboxName: sb.Name, OwnerID: sb.OwnerID, OrgID: sb.OrgID, PreviousState: api.StateArchived, State: api.StateProvisioning})
}

// ---------------------------------------------------------------------------
// LIFE-041: rebuild after node loss
// ---------------------------------------------------------------------------

// rebuildLost reschedules node_offline sandboxes whose latest snapshot (and
// its whole chain) is on the server, and whose node was removed or holds
// nothing newer.
func (s *Server) rebuildLost() {
	// The grace counts from this server's start at the earliest: while it
	// was down the node could not reconnect (bugs-r14-opus 4).
	cut := store.Now() - s.Cfg.NodeLostGrace.Milliseconds()
	if store.Now()-s.startedAt < s.Cfg.NodeLostGrace.Milliseconds() {
		return
	}
	rows, err := s.DB.Query(`SELECT id FROM sandboxes WHERE deleted_at IS NULL AND state='error' AND error='node_offline' AND snapshots_enabled=1
AND head_snapshot_id IS NOT NULL AND COALESCE(degraded_since,updated_at)<?`, cut)
	if err != nil {
		return
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		sb, err := s.SandboxByID(id)
		if err != nil || s.nodes.get(sb.NodeID) != nil || !s.nodeLost(sb) {
			continue // node is back: afterNodeConnect recovers it; or it holds newer work: that is waited for
		}
		uploaded := true
		for _, sn := range s.snapshotChain(sb.HeadSnapshotID) {
			if x, err := s.SnapshotByID(sn); err != nil || x.UploadedAt == nil {
				uploaded = false
				break
			}
		}
		if !uploaded {
			continue // the newest data is only on the lost node: hold
		}
		spec, _ := api.SizeByName(sb.Size)
		spec = diskSpec(sb, spec)
		if !s.couldEverPlace(schedReq{Size: spec, Placement: sb.Placement, Exclude: sb.NodeID, Owners: s.ownersFor(sb.OwnerID, sb.OrgID), Encrypted: sb.Disk == "luks"}) {
			// Pinned (--node, labels, ...) to the lost node: it waits for it.
			// Say so, or it just sits in node_offline (field test).
			if !sb.Placement.empty() && s.couldEverPlace(schedReq{Size: spec, Exclude: sb.NodeID, Owners: s.ownersFor(sb.OwnerID, sb.OrgID), Encrypted: sb.Disk == "luks"}) {
				s.notifySandbox(sb, "rebuild_blocked", "warning", 24*time.Hour, "Sandbox waits for its node",
					"The node hosting "+sb.Name+" is offline, and the sandbox's placement allows no other node, so CrowdVM does not rebuild it elsewhere. "+
						"Wait for the node, or move it with a placement another node meets: crowdvm resume "+sb.ID+" --node <node> (changes after its latest snapshot are lost).")
			}
			continue
		}
		lost := sb.NodeID
		if _, ok := s.transition(id, []string{api.StateError}, api.StateProvisioning, map[string]any{"error": nil, "health": "degraded", "health_reason": "rebuilding"}); !ok {
			continue
		}
		if !s.queueBootFrom(id, lost, pendingBoot{Kind: proto.BootResume, Parent: sb.HeadSnapshotID, Exclude: lost, Cleanup: lost, Reason: "node_lost"}) {
			continue // its node came back this moment, with its machine
		}
		s.notifySandbox(sb, "rebuilt", "info", time.Minute, "Sandbox rebuilt on another node",
			"The node hosting "+sb.Name+" went offline. CrowdVM is rebuilding it on another node from its latest snapshot; changes made after that snapshot are lost.")
		s.Log.Info("rebuilding sandbox after node loss", "sandbox", id, "lost", lost)
	}
}

// hydrationProgress: the last node.transfer download progress per sandbox
// (LIFE-012), shown as "hydration" while the sandbox is not hydrated.
var hydrationProgress sync.Map // sandbox id -> proto.TransferProgress

func hydrationJSON(sb *Sandbox, m map[string]any) {
	if sb.Hydrated || !(sb.starting() || sb.Usable()) { // lazy chains hydrate while usable
		hydrationProgress.Delete(sb.ID)
		return
	}
	v, ok := hydrationProgress.Load(sb.ID)
	if !ok {
		return
	}
	tp := v.(proto.TransferProgress)
	var total, pct any
	if tp.Total > 0 {
		total, pct = tp.Total, float64(tp.Bytes*1000/tp.Total)/10
	}
	phase := "downloading"
	if tp.Error != "" {
		phase = "degraded"
	}
	// Boat counts entries; a node pulls disk layers, so these are bytes.
	m["hydration"] = map[string]any{"phase": phase, "entriesDone": tp.Bytes, "entriesTotal": total, "percent": pct, "kind": tp.Kind, "unit": "bytes"}
}
