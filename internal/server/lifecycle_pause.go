package server

// Billing pauses and refused stops (LIFE-034, LIFE-040, SNAP-008; Boat
// snapshots__stop "When a stop is refused", troubleshooting "A sandbox does
// not answer"):
//
//   - A stop saves the disk first. Before the guest runs prepare-stop (pre-stop
//     hook, docker stop, cache cleanup) the server takes a live snapshot as a
//     pre-flight; when that save fails the stop is refused: nothing on the
//     machine changed, the sandbox goes back to ready and stays usable, the
//     stop is "failing" and retried with backoff, and the meter pauses
//     (stop_refused). The pause ends when the stop completes, when a resume
//     cancels the stop, or, for a refused auto-stop, when the sandbox is used
//     again. A save that fails after the pre-flight leaves the sandbox usable
//     too when its machine still answers.
//   - A sandbox whose guest stops answering (degraded, guest_unreachable) is
//     not metered until it answers again (not_answering); its owner gets a
//     notice when that takes longer than silentNotice.

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

const (
	pauseStopRefused  = "stop_refused"
	pauseNotAnswering = "not_answering"
)

// billingPause is the reason sb's meter is paused ("" = metered normally).
func billingPause(sb *Sandbox) string {
	v, _ := sb.Extra["billingPaused"].(string)
	return v
}

func (s *Server) billingPausedByID(id string) bool {
	var v *string
	_ = s.DB.QueryRow(`SELECT json_extract(extra,'$.billingPaused') FROM sandboxes WHERE id=?`, id).Scan(&v)
	return v != nil && *v != ""
}

// pauseBilling stops metering id until resumeBilling lifts reason.
func (s *Server) pauseBilling(id, reason string) {
	_ = s.SetSandboxExtra(id, "billingPaused", reason)
	s.closeRun(id)
}

// resumeBilling lifts a pause with reason ("" = any) and meters the sandbox
// again when it runs.
func (s *Server) resumeBilling(id, reason string) {
	sb, err := s.SandboxByID(id)
	if err != nil {
		return
	}
	cur := billingPause(sb)
	if cur == "" || (reason != "" && cur != reason) {
		return
	}
	_ = s.SetSandboxExtra(id, "billingPaused", nil)
	if sb.Usable() || sb.State == api.StateProvisioned {
		s.ensureRun(id)
	}
}

// preflightSave takes a live snapshot before a stop touches the guest. An
// error means the save path is broken and the stop must be refused.
func (s *Server) preflightSave(ctx context.Context, node *NodeConn, sb *Sandbox) error {
	id := api.NewID(api.PrefixSnapshot, 20)
	cctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var ref proto.SnapshotRef
	if err := node.Do(cctx, "POST", "/v1/vms/"+sb.ID+"/snapshot", proto.SnapshotRequest{SnapshotID: id, UploadOnRequest: true}, &ref); err != nil {
		var ne *NodeError
		if errors.As(err, &ne) && ne.Status == 404 {
			return nil // no machine: the stop itself handles it
		}
		// Nor one that does not run any more (its node restarted during the
		// stop): there is no guest to keep going, the stop saves its disk.
		var st proto.VMStatus
		if node.Do(cctx, "GET", "/v1/vms/"+sb.ID, nil, &st) == nil && (st.State == proto.VMError || st.State == proto.VMStopped) {
			return nil
		}
		_, _ = s.DB.Exec(`UPDATE sandboxes SET last_snapshot_status='failed' WHERE id=?`, sb.ID)
		return err
	}
	if ref.ID == "" {
		ref.ID = id
	}
	if err := s.recordParents(ctx, node, sb.ID, ref.ParentID); err != nil {
		return err
	}
	return s.recordSnapshot(sb, ref, node.ID, "live")
}

// machineAnswers reports whether sb's guest still answers on its node.
func (s *Server) machineAnswers(ctx context.Context, node *NodeConn, id string) bool {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return node.Do(cctx, "GET", "/v1/vms/"+id+"/guest/health", nil, nil) == nil
}

// machineRuns reports whether sb's node says that its machine runs.
func (s *Server) machineRuns(ctx context.Context, node *NodeConn, id string) bool {
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var st proto.VMStatus
	return node.Do(cctx, "GET", "/v1/vms/"+id, nil, &st) == nil && st.State == proto.VMRunning
}

// refuseStop keeps a stop waiting after a failed save: the sandbox stays
// usable and unmetered while the reaper retries.
func (s *Server) refuseStop(sb *Sandbox, op *stopOp, msg string) {
	defer s.sbLocks.Lock(sb.ID)() // a user's stop may join this one (requestStopLocked)
	if cur, err := s.SandboxByID(sb.ID); err == nil && movesOffGPU(cur) && cur.StopID == op.ID {
		// Nobody asked for this stop: the sandbox goes on, and reapGPUs tells it again.
		_ = s.SetSandboxExtra(sb.ID, "resumeAfterStop", nil)
		_ = s.SetSandboxExtra(sb.ID, "gpuMovedAt", nil)
		_, _ = s.DB.Exec(`UPDATE stops SET status='superseded', error=?, ended_at=? WHERE id=?`, msg, store.Now(), op.ID)
		if _, ok := s.transition(sb.ID, []string{api.StateArchiving}, readyState(cur), nil); ok {
			s.ensureRun(sb.ID)
		}
		s.Log.Warn("a sandbox stays on a GPU that is needed whole: its save failed", "sandbox", sb.ID, "err", msg)
		return
	}
	_, _ = s.DB.Exec(`UPDATE stops SET status='failing', error=?, last_attempt_at=? WHERE id=?`, msg, store.Now(), op.ID)
	s.pauseBilling(sb.ID, pauseStopRefused)
	if sb.State == api.StateArchiving {
		s.transition(sb.ID, []string{api.StateArchiving}, readyState(sb), map[string]any{"archive_after": nil})
	}
	s.Log.Warn("stop refused: the save failed; the sandbox keeps running", "sandbox", sb.ID, "err", msg)
	if cur, err := s.SandboxByID(sb.ID); err == nil {
		s.notifySandbox(cur, "stop_failing", "warning", errorHold, "Stopping a sandbox is failing",
			"Saving the disk of "+cur.Name+" failed, so the stop was refused: the sandbox keeps running with its work on its disk. CrowdVM retries the stop automatically and does not bill the sandbox meanwhile. To stop now and keep only the last snapshot, run crowdvm stop --force "+cur.ID+". After 3 days the stop is forced.")
	}
}

// cancelRefusedStop: a resume of a sandbox whose stop was refused cancels
// the stop and starts the meter again.
func (s *Server) cancelRefusedStop(sb *Sandbox) {
	if sb.StopID == "" {
		return
	}
	res, _ := s.DB.Exec(`UPDATE stops SET status='superseded', ended_at=? WHERE id=? AND status='failing'`, store.Now(), sb.StopID)
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	if sb.TTLSeconds != nil {
		_, _ = s.DB.Exec(`UPDATE sandboxes SET archive_after=? WHERE id=?`, store.Now()+int64(*sb.TTLSeconds)*1000, sb.ID)
	}
	s.resumeBilling(sb.ID, pauseStopRefused)
}

// onSandboxUsed: a refused auto-stop meters again once the sandbox is used.
func (s *Server) onSandboxUsed(sb *Sandbox) {
	if billingPause(sb) == pauseStopRefused {
		if r, _ := sb.Extra["stopReason"].(string); r == "auto_stop" {
			s.resumeBilling(sb.ID, pauseStopRefused)
		}
	}
}

// pausedReason: why sb's node paused its machine ("" = it did not).
func (sb *Sandbox) pausedReason() string {
	if sb.HealthReason == proto.PausedDiskFull {
		return sb.HealthReason
	}
	return ""
}

// pausedText says so to people and agents.
func (s *Server) pausedText(sb *Sandbox) string {
	name := sb.NodeID
	if n, err := s.NodeByID(sb.NodeID); err == nil {
		name = n.Name
	}
	return "Paused: the drive of its node " + name + " is nearly full. Nothing is lost. It goes on by itself, where it was, as soon as there is room." +
		" To go on now on another node: crowdvm stop " + sb.ID + ", then crowdvm resume " + sb.ID + "."
}

// pausedErr answers calls into a paused sandbox at once, instead of letting
// them hang. Not a 503: clients would repeat that silently.
func (s *Server) pausedErr(sb *Sandbox) error {
	return ErrD(409, "sandbox_paused", s.pausedText(sb)+" The call did not run.",
		map[string]any{"retryable": true, "retryAfterSeconds": 60, "reason": sb.pausedReason()})
}

// driveMu: two reports at once (an event, a heartbeat) make one notice, and a
// sandbox that recovers waits until the report before it paused the meter.
var driveMu sync.Mutex

// pausedByNode: sb's node paused its machine because of the drive. The sandbox
// keeps its state, is not metered, and says why; it recovers like one that did
// not answer (reconcileVM). One that was node_offline is back with this.
func (s *Server) pausedByNode(sb *Sandbox, why string) {
	if sb.HealthReason == why {
		return
	}
	driveMu.Lock()
	defer driveMu.Unlock()
	sb, err := s.SandboxByID(sb.ID)
	if err != nil || sb.HealthReason == why {
		return
	}
	to, set := sb.State, map[string]any{"health": "degraded", "health_reason": why, "degraded_since": store.Now()}
	evs := []Event{{Type: EvSandboxDegraded, Reason: why}}
	if sb.State == api.StateError && sb.Error == "node_offline" && diskOnNode(sb) && !isSecuring(sb) {
		to, set["error"] = readyState(sb), nil
		keepAfterReturn(sb, set)
		evs = append([]Event{{Type: EvSandboxReady, Reason: "node_returned"}}, evs...)
	} else if !sb.starting() && !sb.Usable() {
		return
	}
	cur, done := s.transition(sb.ID, []string{sb.State}, to, set, evs...)
	if !done {
		return
	}
	s.pauseBilling(sb.ID, pauseNotAnswering)
	s.notifySandbox(cur, why, "warning", 6*time.Hour, "Sandbox paused: its node's drive is full", cur.Name+": "+s.pausedText(cur))
	if n, err := s.NodeByID(sb.NodeID); err == nil && n.OwnerID != "" && s.newNotice(n.OwnerID, "node_drive_full", n.Name, 6*time.Hour) {
		s.walletNotify(n.OwnerID, n.OwnerID, "node_drive_full", "The drive of "+n.Name+" is nearly full",
			"CrowdVM paused sandboxes on "+n.Name+" so that they do not fill its drive. Free some space there; they go on by themselves. What CrowdVM itself stores: crowdvm-node status.")
	}
}

// newNotice reports whether user got no notice of kind naming subject within window.
func (s *Server) newNotice(user, kind, subject string, window time.Duration) bool {
	var n int
	_ = s.DB.QueryRow(`SELECT COUNT(*) FROM notices WHERE user_id=? AND kind=? AND instr(title,?)>0 AND created_at>?`, user, kind, subject, store.Now()-window.Milliseconds()).Scan(&n)
	return n == 0
}

// serverDriveFull tells the administrators that uploads wait for room.
func (s *Server) serverDriveFull() {
	driveMu.Lock()
	defer driveMu.Unlock()
	for _, id := range s.walletIDs(`SELECT id FROM users WHERE is_admin=1 AND disabled=0`) {
		if s.newNotice(id, "server_drive_full", "server", 6*time.Hour) {
			s.walletNotify(id, id, "server_drive_full", "The drive of the CrowdVM server is nearly full",
				"New snapshots do not fit on the CrowdVM server. They wait on their nodes and are uploaded once there is room; until then a node that is lost takes them with it. Free some space on the server.")
		}
	}
}

// silentNotice: how long a sandbox does not answer before its owner is told.
// Most answer again within seconds.
var silentNotice = time.Minute

// reapSilent tells the owners of sandboxes that stay silent, once per silence.
// Runs from the reaper.
func (s *Server) reapSilent() {
	driveMu.Lock() // none recovers meanwhile
	defer driveMu.Unlock()
	for _, id := range s.walletIDs(`SELECT id FROM sandboxes WHERE deleted_at IS NULL AND state IN ('ready','idle','running') AND health_reason='guest_unreachable' AND degraded_since<?`,
		store.Now()-silentNotice.Milliseconds()) {
		sb, err := s.SandboxByID(id)
		if err != nil || sb.DegradedSince == nil {
			continue
		}
		// Without its node nobody knows: it may answer again since before a
		// restart of the server.
		if c := s.nodes.get(sb.NodeID); c == nil || time.Since(c.connectedAt) < silentNotice {
			continue
		}
		last := ""
		if sb.SnapshotsEnabled && sb.HeadSnapshotID != "" {
			last = ", and only if that does not help crowdvm resume " + sb.ID + " (comes back from the last snapshot)"
		}
		s.notifySandbox(sb, "not_answering", "warning", time.Since(*sb.DegradedSince), "Sandbox does not answer",
			"The sandbox "+sb.Name+" does not answer. Billing is paused while it does not answer, and its disk stays on the machine. "+
				"Wait a few minutes: it reconnects by itself when it answers again. Otherwise run crowdvm recover "+sb.ID+
				" (restarts the machine, keeps the disk)"+last+".")
	}
}
