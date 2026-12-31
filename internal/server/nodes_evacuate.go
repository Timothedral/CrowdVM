package server

// Node evacuation (node-ui design, "Evacuate"): a node's owner (or an
// admin) takes the machine back. The node is drained and its sandboxes'
// owners get a notice. At the deadline the reaper stops every sandbox still
// running there through the normal stop path (pre-flight save, pre-stop
// hook, disk saved; a failed save refuses the stop and it is retried, never
// forced), and afterStopResume boots each one on another node
// (extra.evacuateFrom). --no-snapshots sandboxes are erased by their stop.
// The evacuation ends when no sandbox is left on the node and no layer
// something needs has its only copy there (a stop's layer uploads in the
// background); the node stays drained. Node earnings for the heartbeat
// live here too.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/compat"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

func init() {
	store.Register("node_evacuations", store.Migration{Version: 1, SQL: `
CREATE TABLE node_evacuations (
  node_id TEXT PRIMARY KEY,
  started_at INTEGER NOT NULL,
  deadline INTEGER NOT NULL
);`}, store.Migration{Version: 2, SQL: `
CREATE INDEX IF NOT EXISTS credit_ledger_node ON credit_ledger(node_id, kind, created_at);`},
		// reason: 'owner' (its owner or an admin), 'node' (its owner, on the
		// machine: syncLeave) or 'outdated' (compat.go).
		store.Migration{Version: 3, SQL: `ALTER TABLE node_evacuations ADD COLUMN reason TEXT NOT NULL DEFAULT 'owner';`},
		// notified: the people concerned were told (outdated evacuations wait
		// OutdatedNoticeDelay, as most nodes update themselves at once).
		store.Migration{Version: 4, SQL: `ALTER TABLE node_evacuations ADD COLUMN notified INTEGER NOT NULL DEFAULT 0;`},
		// With the amounts in the index a sum reads no rows: with a million of
		// them the first dashboard after a start took half a minute.
		store.Migration{Version: 5, SQL: `
DROP INDEX IF EXISTS credit_ledger_node;
CREATE INDEX credit_ledger_node ON credit_ledger(node_id, kind, created_at, delta);
CREATE INDEX credit_ledger_sums ON credit_ledger(wallet_id, kind, created_at, delta);`},
		// Warnings about sandboxes deleted before clearSandboxErrorNotice took them along.
		store.Migration{Version: 6, SQL: `
DELETE FROM notices WHERE (kind='sandbox_error' OR level='warning' AND kind NOT LIKE 'security%')
	AND sandbox_id IN (SELECT id FROM sandboxes WHERE deleted_at IS NOT NULL);`})
}

// MaxEvacuationGrace caps the grace period of an evacuation.
const MaxEvacuationGrace = 24 * time.Hour

// onNodeStates: a sandbox in one of these states still occupies its node.
const onNodeStates = `state NOT IN ('archived','error','cancelled')`

// failedOnNode: a sandbox whose node went offline is still there (it comes
// back to ready when the node reconnects), and so is the disk of one whose
// machine failed (workOnNode).
const failedOnNode = `state='error' AND (error='node_offline' OR snapshots_enabled=1 AND first_boot_done=1 AND COALESCE(json_extract(extra,'$.neverUp'),0)=0)`

// evacuation returns node id's active evacuation (nil: none).
func (s *Server) evacuation(nodeID string) *proto.Evacuation {
	var started, deadline int64
	var reason string
	if s.DB.QueryRow(`SELECT started_at, deadline, reason FROM node_evacuations WHERE node_id=?`, nodeID).Scan(&started, &deadline, &reason) != nil {
		return nil
	}
	return &proto.Evacuation{StartedAt: store.Time(started), Deadline: store.Time(deadline), Reason: reason}
}

// sandboxesOn lists the sandboxes of node id in the given states.
func (s *Server) sandboxesOn(nodeID, states string) []*Sandbox {
	rows, err := s.DB.Query(`SELECT id FROM sandboxes WHERE node_id=? AND deleted_at IS NULL AND `+states, nodeID)
	if err != nil {
		return nil
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	var out []*Sandbox
	for _, id := range ids {
		if sb, err := s.SandboxByID(id); err == nil {
			out = append(out, sb)
		}
	}
	return out
}

func clockUTC(t time.Time) string { return t.UTC().Format("15:04") + " UTC" }

// handleEvacuateNode: POST /nodes/{nodeId}/evacuate {"graceSec": N}.
func (s *Server) handleEvacuateNode(c *Ctx) error {
	n, err := s.nodeByRef(c.Param("nodeId"))
	if err != nil {
		return errNotFound("Node")
	}
	if !s.canManageNode(c.P, n) {
		return Err(403, "forbidden", "Only the node owner or an administrator can evacuate it.")
	}
	var req struct {
		GraceSec *int `json:"graceSec"`
	}
	if err := c.Bind(&req); err != nil {
		return err
	}
	grace := 600
	if req.GraceSec != nil {
		grace = *req.GraceSec
	}
	// Compared in seconds: a huge value overflowed the Duration (bugs-r12-sonnet 5).
	if grace < 0 || grace > int(MaxEvacuationGrace/time.Second) {
		return Err(400, "invalid_grace", fmt.Sprintf("graceSec must be between 0 and %d.", int(MaxEvacuationGrace.Seconds())))
	}
	_, _ = s.DB.Exec(`UPDATE nodes SET disabled=1 WHERE id=?`, n.ID)
	if err := s.startEvacuation(n.ID, store.Now()+int64(grace)*1000, "owner"); err != nil {
		return err
	}
	s.Log.Info("node evacuation", "node", n.ID, "graceSec", grace, "by", c.P.User.ID)
	n, _ = s.NodeByID(n.ID)
	return c.OK(200, "node.evacuating", map[string]any{"node": s.nodeJSON(n, true)})
}

var errStays = errors.New("the sandbox can stay")

var errOffOnMachine = Err(409, "node_off", "The owner turned sharing off. To share again, run `crowdvm-node config set offer full` on the machine itself.")

// syncLeave follows what the machine's owner chose there (NodeInfo.LeaveAt):
// it goes before what the dashboard or an update asked for.
func (s *Server) syncLeave(nodeID string, info proto.NodeInfo) {
	ev := s.evacuation(nodeID)
	if info.LeaveAt == nil {
		if ev != nil && ev.Reason == "node" {
			_, _ = s.DB.Exec(`DELETE FROM node_evacuations WHERE node_id=? AND reason='node'`, nodeID)
			s.Log.Info("node stays", "node", nodeID)
		}
		return
	}
	at := *info.LeaveAt
	if info.Clock != nil {
		at = time.Now().Add(at.Sub(*info.Clock)) // in this machine's time
	}
	if ev != nil && ev.Reason == "node" && ev.Deadline.Sub(at).Abs() < leaveSlack {
		return // said before
	}
	if ev != nil && ev.Reason != "node" && ev.Deadline.Before(at) {
		at = ev.Deadline
	}
	s.Log.Info("node leaves", "node", nodeID, "at", at)
	if err := s.startEvacuation(nodeID, at.UnixMilli(), "node"); err != nil {
		s.Log.Warn("node leaves", "node", nodeID, "err", err)
	}
}

// leaveSlack is how far the same LeaveAt may shift from one report to the
// next: by the time a report takes.
const leaveSlack = 5 * time.Second

// startEvacuation starts node id's evacuation or moves its deadline.
func (s *Server) startEvacuation(id string, deadline int64, reason string) error {
	prev := s.evacuation(id)
	if _, err := s.DB.Exec(`INSERT INTO node_evacuations(node_id,started_at,deadline,reason) VALUES(?,?,?,?)
		ON CONFLICT(node_id) DO UPDATE SET deadline=CASE WHEN node_evacuations.reason='outdated' THEN MIN(node_evacuations.deadline, excluded.deadline) ELSE excluded.deadline END,
		reason=CASE WHEN node_evacuations.reason='outdated' AND excluded.reason='owner' THEN 'outdated' ELSE excluded.reason END`, id, store.Now(), deadline, reason); err != nil {
		return err
	}
	at := clockUTC(store.Time(deadline))
	// Owners are told once, and again only when the deadline moves earlier.
	notify := prev == nil || store.Time(deadline).Before(prev.Deadline)
	for _, sb := range s.sandboxesOn(id, onNodeStates) {
		if !notify {
			break // a re-POST that only moves the deadline later
		}
		if sb.SnapshotsEnabled {
			s.notifySandbox(sb, "node_evacuation", "warning", 0, "Sandbox will move to another node",
				"The machine hosting "+sb.Name+" is being reclaimed at "+at+". Stop or snapshot it before then to choose the moment; after that it is stopped and resumed on another node.")
		} else {
			s.notifySandbox(sb, "node_evacuation", "warning", 0, "Sandbox will be erased",
				"The machine hosting "+sb.Name+" is being reclaimed at "+at+". This sandbox has snapshots off, so it can't be moved and will be erased at "+at+". Copy out anything you need now.")
		}
	}
	s.evacuateStep(id) // ends at once on an empty node; stops now when the deadline is here
	return nil
}

// noticeSandbox tells a client that uses sb what happens to it: notices and
// mails go to its owner, and an agent at work in it reads neither.
func (s *Server) noticeSandbox(c *Ctx, sb *Sandbox) {
	if at := s.moveAt(sb); at != nil {
		c.W.Header().Set(compat.NoticeHeader, compat.Notice{Kind: compat.NoticeMoving, ID: sb.ID, At: *at, Lost: !sb.SnapshotsEnabled, Pinned: sb.Placement.Node != ""}.String())
		return
	}
	if n := s.gpuNotice(sb); n != nil {
		c.W.Header().Set(compat.NoticeHeader, n.String())
		return
	}
	// Told once, to whoever next deals with commands: those from before are gone.
	key := "movedAt"
	if sb.Extra[key] == nil {
		key = "gpuMovedAt"
	}
	ms, _ := sb.Extra[key].(float64)
	if ms == 0 || !sb.Usable() || !strings.HasPrefix(c.R.URL.Path, "/api/v1/sandboxes/"+sb.ID+"/commands") {
		return
	}
	res, err := s.DB.Exec(`UPDATE sandboxes SET extra=json_remove(extra,'$.`+key+`') WHERE id=? AND json_extract(extra,'$.`+key+`')=?`, sb.ID, int64(ms))
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 1 {
		c.W.Header().Set(compat.NoticeHeader, compat.Notice{Kind: compat.NoticeMoved, ID: sb.ID, At: store.Time(int64(ms)), GPU: key == "gpuMovedAt"}.String())
	}
}

// moveAt is when sb has to leave its node (nil: it can stay). The deadline of
// an outdated node slides, and most update before it: not worth a warning.
func (s *Server) moveAt(sb *Sandbox) *time.Time {
	if sb.NodeID == "" || !sb.Usable() {
		return nil
	}
	if ev := s.evacuation(sb.NodeID); ev != nil && ev.Reason != "outdated" {
		return &ev.Deadline
	}
	return nil
}

// handleCancelEvacuation: DELETE /nodes/{nodeId}/evacuate, allowed until
// the deadline. The node stays drained.
func (s *Server) handleCancelEvacuation(c *Ctx) error {
	n, err := s.nodeByRef(c.Param("nodeId"))
	if err != nil {
		return errNotFound("Node")
	}
	if !s.canManageNode(c.P, n) {
		return Err(403, "forbidden", "Only the node owner or an administrator can cancel its evacuation.")
	}
	ev := s.evacuation(n.ID)
	if ev == nil {
		return Err(404, "not_evacuating", "This node is not being evacuated.")
	}
	if ev.Reason == "node" {
		return errOffOnMachine
	}
	if ev.Reason == "outdated" {
		return Err(409, "node_outdated", "This node misses a required update; the evacuation ends by itself once it is updated (`"+NodeUpdateCommand+"` on the machine).")
	}
	res, _ := s.DB.Exec(`DELETE FROM node_evacuations WHERE node_id=? AND deadline>? AND reason<>'outdated'`, n.ID, store.Now())
	if k, _ := res.RowsAffected(); k == 0 {
		return Err(409, "evacuation_started", "The grace period is over: the sandboxes are already being moved.")
	}
	n, _ = s.NodeByID(n.ID)
	return c.OK(200, "node.evacuation_cancelled", map[string]any{"node": s.nodeJSON(n, true)})
}

// reapEvacuations runs every evacuation one step (reaper pass).
func (s *Server) reapEvacuations() {
	rows, err := s.DB.Query(`SELECT node_id FROM node_evacuations`)
	if err != nil {
		return
	}
	var list []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			list = append(list, id)
		}
	}
	rows.Close()
	for _, id := range list {
		s.evacuateStep(id)
	}
	s.slideOutdated()
	s.notifyOutdated()
}

// onlyCopiesOn returns the layers something still needs (snapshotsNeeded)
// whose only copy is on node id: not stored on the server yet, no other
// node holds them. Removing the node loses them.
func (s *Server) onlyCopiesOn(nodeID string) []string {
	rows, err := s.DB.Query(`SELECT s.id FROM snapshot_locations l JOIN snapshots s ON s.id=l.snapshot_id
		WHERE l.node_id=? AND s.uploaded_at IS NULL AND s.purged_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM snapshot_locations o WHERE o.snapshot_id=s.id AND o.node_id<>l.node_id)
		ORDER BY s.generation, s.created_at`, nodeID)
	if err != nil {
		return nil
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if len(ids) == 0 {
		return nil
	}
	needed, _ := s.snapshotsNeeded(false)
	if needed == nil {
		return ids // database error: keep them all
	}
	out := ids[:0]
	for _, id := range ids {
		if needed[id] {
			out = append(out, id)
		}
	}
	return out
}

// evacuateStep ends the evacuation once no sandbox is on the node (one
// whose node is offline counts) and no needed layer is only there (it asks
// the node to upload those), and from the deadline on stops every sandbox
// still running there. A stop that is refused (its save failed) stays
// pending and is retried by the reaper; a sandbox a resume brought back is
// stopped again on the next pass.
func (s *Server) evacuateStep(nodeID string) {
	ev := s.evacuation(nodeID) // re-read: a cancel just before the deadline wins
	if ev == nil {
		return
	}
	// An outdated node's evacuation does nothing before its deadline, nor
	// while no current node could take its sandboxes (outdatedDue); after
	// it, an empty node is looked at every half minute (cheap reaper).
	if ev.Reason == "outdated" && !s.outdatedDue(nodeID, ev) {
		return
	}
	left := append(s.sandboxesOn(nodeID, onNodeStates), s.sandboxesOn(nodeID, failedOnNode)...)
	only := s.onlyCopiesOn(nodeID)
	if len(only) > 0 && s.evacUploadDue(nodeID) {
		s.Go(func(ctx context.Context) {
			defer s.evacUploadDone(nodeID)
			for _, id := range only {
				s.requestUpload(ctx, id)
			}
		})
	}
	if len(left) == 0 && len(only) == 0 {
		// A move whose boot failed while the node was away (its layer was
		// only there) can boot now that every layer is stored
		// (bugs-r12-opus 4).
		for _, sb := range s.failedEvacMoves(nodeID) {
			s.evacuationResume(sb, nodeID)
		}
		// An outdated node's evacuation lasts until it is updated
		// (syncOutdated ends it): it keeps the deadline for what lands there.
		_, _ = s.DB.Exec(`DELETE FROM node_evacuations WHERE node_id=? AND reason<>'outdated'`, nodeID)
		return
	}
	if time.Now().Before(ev.Deadline) {
		return
	}
	for _, sb := range left {
		failed := sb.State == api.StateError && s.nodes.get(nodeID) != nil && sb.Error != "node_offline" // a stop saves its disk
		if !sb.Usable() && sb.State != api.StateProvisioned && !failed {
			continue // starting (stopped on a later pass), already stopping, or its node is away
		}
		if sb.StopID != "" && !failed { // a failed machine gets a new stop
			if o, err := s.stopByID(sb.StopID); err == nil && o.Status == "failing" {
				// A refused stop still waits: its own (retried by the reaper),
				// or the owner's / a TTL stop, which takes it off the node
				// when it completes. Not turned into a move.
				continue
			}
		}
		// requestStop marks a new stop of ours (extra.evacuateFrom) so
		// afterStopResume boots the sandbox on another node.
		if _, err := s.requestStop(sb, false, "evacuated"); err != nil && err != errStays {
			s.Log.Warn("evacuation stop", "sandbox", sb.ID, "node", nodeID, "err", err)
		}
	}
}

// evacUploadEvery throttles the upload requests an evacuation sends a node
// (the reaper passes every few seconds; a failed upload restarts whole).
var evacUploadEvery = 30 * time.Second

// evacUploadDue: no request round is running for node id and the last one
// started evacUploadEvery ago; it then marks one running.
func (s *Server) evacUploadDue(nodeID string) bool {
	s.earnMu.Lock()
	defer s.earnMu.Unlock()
	if s.evacUploads == nil {
		s.evacUploads = map[string]time.Time{}
	}
	if at, ok := s.evacUploads[nodeID]; ok && (at.IsZero() || time.Since(at) < evacUploadEvery) {
		return false // zero: a round is still running
	}
	s.evacUploads[nodeID] = time.Time{}
	return true
}

func (s *Server) evacUploadDone(nodeID string) {
	s.earnMu.Lock()
	s.evacUploads[nodeID] = time.Now()
	s.earnMu.Unlock()
}

// evacuationResume (from afterStopResume): boot a sandbox an evacuation
// stopped on another node. When no other node could ever host it (or it is
// pinned to the evacuated node), it stays stopped and its owner is told.
// Not counted as a start of the owner's (the move was not theirs).
func (s *Server) evacuationResume(sb *Sandbox, from string) {
	spec, _ := api.SizeByName(sb.Size)
	spec = diskSpec(sb, spec) // bugs-r17-opus 9
	if !s.couldEverPlace(schedReq{Size: spec, Placement: sb.Placement, Exclude: from, Owners: s.ownersFor(sb.OwnerID, sb.OrgID), Encrypted: sb.Disk == "luks"}) {
		s.evacuationStranded(sb)
		return
	}
	// A stop the node died in falls back to the last stored snapshot, but
	// the stop's own, newer one is on that node: wait for it rather than
	// boot an older disk (bugs-r13-opus 3). failedEvacMoves boots it once
	// the evacuation has every layer stored.
	if snap, stored := s.newerSnapshotOn(sb, from); snap != "" {
		if !stored {
			_ = s.SetSandboxExtra(sb.ID, "evacuatedFrom", s.evacMark(from))
			msg := "snapshot_unavailable: the newest snapshot of this sandbox is still on node " + from + ", which went offline while it was evacuated; it starts on another node once that node is back (or resume it now from its last stored snapshot)"
			s.transition(sb.ID, []string{api.StateArchived}, api.StateError, map[string]any{"error": msg}, Event{Type: EvSandboxError, Reason: msg})
			return
		}
		_ = s.updateSandbox(sb.ID, map[string]any{"head_snapshot_id": snap})
		sb.HeadSnapshotID = snap
	}
	_ = s.updateSandbox(sb.ID, map[string]any{"error": nil, "stopped_at": nil, "archive_after": ttlDeadline(sb)})
	_ = s.SetSandboxExtra(sb.ID, "evacuatedFrom", s.evacMark(from)) // failedEvacMoves
	_ = s.SetSandboxExtra(sb.ID, "movedAt", store.Now())            // noticeSandbox
	s.queueBoot(sb.ID, pendingBoot{Kind: proto.BootResume, Parent: sb.HeadSnapshotID, Exclude: from, Reason: "evacuated"})
	s.Bus.Publish(Event{Type: EvSandboxState, SandboxID: sb.ID, SandboxName: sb.Name, OwnerID: sb.OwnerID, OrgID: sb.OrgID, PreviousState: api.StateArchived, State: api.StateProvisioning})
	s.Log.Info("resuming evacuated sandbox on another node", "sandbox", sb.ID, "from", from)
}

// newerSnapshotOn returns the newest snapshot sb took since its last boot
// that is newer than its head and stored or held by node from ("" if none).
func (s *Server) newerSnapshotOn(sb *Sandbox, from string) (id string, stored bool) {
	_ = s.DB.QueryRow(`SELECT n.id, n.uploaded_at IS NOT NULL FROM snapshots n JOIN sandboxes b ON b.id=n.sandbox_id
		WHERE b.id=? AND n.purged_at IS NULL AND n.deleted_at IS NULL AND n.created_at>=COALESCE(b.started_at,0)
		AND n.created_at>COALESCE((SELECT h.created_at FROM snapshots h WHERE h.id=b.head_snapshot_id),0)
		AND (n.uploaded_at IS NOT NULL OR EXISTS (SELECT 1 FROM snapshot_locations l WHERE l.snapshot_id=n.id AND l.node_id=?))
		ORDER BY n.created_at DESC LIMIT 1`, sb.ID, from).Scan(&id, &stored)
	return id, stored
}

// evacMark names node id's current evacuation ("<node>@<started ms>"), so
// a later evacuation of the same node never matches the moves of an earlier
// one (bugs-r13-sonnet 7).
func (s *Server) evacMark(nodeID string) string {
	var started int64
	_ = s.DB.QueryRow(`SELECT started_at FROM node_evacuations WHERE node_id=?`, nodeID).Scan(&started)
	return fmt.Sprintf("%s@%d", nodeID, started)
}

// failedEvacMoves: sandboxes moved off nodeID by its current evacuation
// whose boot failed because a layer was only on that node while it was
// offline.
func (s *Server) failedEvacMoves(nodeID string) []*Sandbox {
	var out []*Sandbox
	rows, err := s.DB.Query(`SELECT id FROM sandboxes WHERE deleted_at IS NULL AND state='error' AND error LIKE 'snapshot_unavailable%'
AND json_extract(extra,'$.evacuatedFrom')=?`, s.evacMark(nodeID))
	if err != nil {
		return nil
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
		if sb, err := s.SandboxByID(id); err == nil {
			out = append(out, sb)
		}
	}
	return out
}

// evacuationStranded: no other node took an evacuated sandbox (none fits,
// or none had room within CapacityWait). It stays stopped with its disk
// saved, and its owner is told.
func (s *Server) evacuationStranded(sb *Sandbox) {
	if sb.starting() {
		s.transition(sb.ID, startingStates, api.StateArchived, map[string]any{"stopped_at": store.Now(), "archive_after": nil})
	}
	s.notifySandbox(sb, "evacuation_stranded", "warning", 0, "Sandbox stopped",
		"The machine hosting "+sb.Name+" was reclaimed. Its disk was saved, but no other node can host it right now, so it stays stopped. Resume it when a node is available.")
}

func ttlDeadline(sb *Sandbox) any {
	if sb.TTLSeconds == nil {
		return nil
	}
	return store.Now() + int64(*sb.TTLSeconds)*1000
}

// ---------------------------------------------------------------------------
// Earnings in the heartbeat
// ---------------------------------------------------------------------------

type nodeEarnings struct {
	at           time.Time
	total, day24 float64
}

// EarningsCacheTTL: how long a node's summed earnings are reused (heartbeats
// come every 10 s).
var EarningsCacheTTL = time.Minute

// nodeEarned returns what node id earned in total and in the last 24 h,
// summed from the ledger at most once per EarningsCacheTTL.
func (s *Server) nodeEarned(nodeID string) (total, day float64) {
	s.earnMu.Lock()
	if s.earned == nil {
		s.earned = map[string]nodeEarnings{}
	}
	e, ok := s.earned[nodeID]
	s.earnMu.Unlock()
	if ok && time.Since(e.at) < EarningsCacheTTL {
		return e.total, e.day24
	}
	var t, d sql.NullFloat64
	_ = s.DB.QueryRow(`SELECT SUM(delta), SUM(CASE WHEN created_at>? THEN delta END) FROM credit_ledger WHERE node_id=? AND kind='earn'`,
		store.Now()-24*3600_000, nodeID).Scan(&t, &d)
	e = nodeEarnings{at: time.Now(), total: round6(t.Float64), day24: round6(d.Float64)}
	s.earnMu.Lock()
	s.earned[nodeID] = e
	s.earnMu.Unlock()
	return e.total, e.day24
}
