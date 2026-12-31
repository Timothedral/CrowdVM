package server

import (
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

// ForgetNodeConn drops node id's connection without the disconnect handling,
// like a node that went away while the server restarted (tests).
func (s *Server) ForgetNodeConn(id string) {
	if c := s.nodes.get(id); c != nil {
		s.nodes.remove(id, c)
	}
}

// SetNodeReconnectWindow sets how long nodes get to reconnect after a server
// start and returns the restore function (tests; call before servertest.New).
func SetNodeReconnectWindow(d time.Duration) func() {
	old := nodeReconnectWindow
	nodeReconnectWindow = d
	return func() { nodeReconnectWindow = old }
}

// RequestStop runs a server-initiated stop with reason (tests: billing,
// suspension and closure stops call requestStop like this).
func (s *Server) RequestStop(id, reason string) error {
	sb, err := s.SandboxByID(id)
	if err != nil {
		return err
	}
	_, err = s.requestStop(sb, false, reason)
	return err
}

// SetEgressStall sets how long an egress write may wait and returns the
// restore function (tests).
func SetEgressStall(d time.Duration) func() {
	old := egressStall
	egressStall = d
	return func() { egressStall = old }
}

// LoseBootAnswer: the node of sandbox id went away without answering its boot.
func (s *Server) LoseBootAnswer(id string) {
	if sb, err := s.SandboxByID(id); err == nil {
		s.requeueBoot(id, bootOpts{Kind: "resume"}, &nodeFullError{parent: sb.HeadSnapshotID, node: sb.NodeID, offline: true})
	}
}

// NodeLost: the server gives up on the node of sandbox id.
func (s *Server) NodeLost(id string) bool {
	sb, err := s.SandboxByID(id)
	return err == nil && s.nodeLost(sb)
}

// ResumePendingStops: what the server does with unfinished stops at its start.
func (s *Server) ResumePendingStops() { s.resumePendingStops() }

// SetNodeBackGrace sets nodeBackGrace and returns the restore function (tests;
// call before servertest.New).
func SetNodeBackGrace(d time.Duration) func() {
	old := nodeBackGrace
	nodeBackGrace = d
	return func() { nodeBackGrace = old }
}

// SetSilentNotice sets silentNotice and returns the restore function (tests;
// call before servertest.New).
func SetSilentNotice(d time.Duration) func() {
	old := silentNotice
	silentNotice = d
	return func() { silentNotice = old }
}

// HoldPlacement keeps every placement waiting until release.
func (s *Server) HoldPlacement() (release func()) {
	s.schedMu.Lock()
	return s.schedMu.Unlock
}

// TryPlace is one attempt to place the waiting sandbox id.
func (s *Server) TryPlace(id string) bool { return s.tryPlace(id) }

// LoseFailFastAnswer is LoseBootAnswer of a boot with failFast.
func (s *Server) LoseFailFastAnswer(id string) {
	if sb, err := s.SandboxByID(id); err == nil {
		s.requeueBoot(id, bootOpts{Kind: "resume", FailFast: true}, &nodeFullError{parent: sb.HeadSnapshotID, node: sb.NodeID, offline: true})
	}
}

// ReadyAgainstRequeue lets a returning node's "ready" and the queueing of the
// same boot, both decided on the state of now, happen one after the other.
func (s *Server) ReadyAgainstRequeue(id string, readyFirst bool) {
	sb, err := s.SandboxByID(id)
	if err != nil {
		return
	}
	ready := func() { s.markReady(sb) }
	requeue := func() {
		s.queueBootFrom(id, sb.NodeID, pendingBoot{Kind: "resume", Parent: sb.HeadSnapshotID, Cleanup: sb.NodeID, Reason: "node_offline", NotBefore: store.Now() + time.Hour.Milliseconds()})
	}
	if readyFirst {
		ready()
		requeue()
	} else {
		requeue()
		ready()
	}
}

// OpenRunAfterRequeue: the boot of sandbox id is queued again just before a
// report, read earlier, starts to meter it.
func (s *Server) OpenRunAfterRequeue(id string) {
	if sb, err := s.SandboxByID(id); err == nil {
		s.queueBootFrom(id, sb.NodeID, pendingBoot{Kind: "resume", Parent: sb.HeadSnapshotID, NotBefore: store.Now() + time.Hour.Milliseconds()})
		s.openRun(sb)
	}
}

func SetSavingTimeout(d time.Duration) func() {
	old := savingTimeout
	savingTimeout = d
	return func() { savingTimeout = old }
}

func SetChainUploadTimeout(d time.Duration) func() {
	old := chainUploadTimeout
	chainUploadTimeout = d
	return func() { chainUploadTimeout = old }
}

// SetChainTouch sets chainTouch and returns the restore function (tests).
func SetChainTouch(d time.Duration) func() {
	old := chainTouch
	chainTouch = d
	return func() { chainTouch = old }
}

// FitsWithout: a sandbox of size would start once those with ids have ended.
func (s *Server) FitsWithout(size string, ids ...string) bool {
	req := schedReq{}
	req.Size, _ = api.SizeByName(size)
	for _, id := range ids {
		if sb, err := s.SandboxByID(id); err == nil {
			req.Without = append(req.Without, sb)
		}
	}
	defer s.HoldPlacement()()
	_, err := s.pickNode(req)
	return err == nil
}

// ForgetPlacements: as if the latest placement was a while ago.
func (s *Server) ForgetPlacements() {
	_, _ = s.DB.Exec(`UPDATE sandboxes SET extra=json_remove(extra,'$.placedAt')`)
}

func (s *Server) Reserved(nodeID string) proto.Usage { return s.reservedOn(nodeID) }

// NotifyLate: a notice that was on its way when sandbox id was deleted.
func (s *Server) NotifyLate(id, kind string) {
	sb, _ := s.SandboxByID(id)
	s.notifySandbox(sb, kind, "warning", 0, "t", "m")
}
