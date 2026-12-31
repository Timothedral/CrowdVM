package server

// Tasks (`crowdvm task`) are small commands that fill the gaps between
// sandboxes: many of them share a spare sandbox (spare.go), so they need no
// machine, no boot and no booking of their own. The server only gives places:
// some RAM and a folder in such a sandbox, which it makes when none of the
// user's has room. The client copies the files, runs the command there with
// the RAM as its limit, and asks for another place when this one is lost.
//
//	PUT    /tasks/{taskId}   get a place; again: keep it
//	DELETE /tasks/{taskId}   give it back
//
// A place stays taken until the sandbox confirms that its command is dead, so
// that no two tasks get the same folder or RAM.
//
// Places are kept in memory only. After a restart of the server the clients
// name theirs when they next keep it; the sandboxes from before get no new
// tasks until then (taskLearn).

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

const (
	taskLearn      = time.Minute // twice what clients take to keep their place (cli: taskKeep)
	taskReserveGiB = 1           // of the sandbox's RAM, for its system
	maxTaskGiB     = 7           // what the largest of taskSizes leaves
	tasksDir       = "/home/user/tasks/"
)

// taskKeep is how long a place lasts without its client, and a sandbox without
// tasks (a var for the test).
var taskKeep = 5 * time.Minute

// taskSizes are tried in this order. The more tasks fit in one the better:
// it ends anyway when another sandbox needs its room.
var taskSizes = []string{"8c8g", "4c4g", "2c2g"}

var (
	taskIDRe  = regexp.MustCompile(`^[0-9a-f]{16,64}$`)
	taskDirRe = regexp.MustCompile(`^` + tasksDir + `[0-9a-f]{16,64}(-[0-9]{1,4})?$`)
)

type taskPlace struct {
	owner, sandbox, dir string
	gib                 int
	until               time.Time // then it ends, or its command is stopped again
	ending              bool      // over; its command may still run
}

type taskPlaces struct {
	giving sync.Mutex // one at a time: the next one sees the sandbox made for this one
	mu     sync.Mutex
	m      map[string]taskPlace // by task id
	gone   map[string]time.Time // ids that ended: a late request must not bring them back
	since  time.Time            // when this server started
	// started counts new tasks by node since the latest statistics sample.
	started map[string]int
}

func init() {
	RegisterFeature("tasks", func(s *Server) error {
		s.places.m, s.places.gone, s.places.since = map[string]taskPlace{}, map[string]time.Time{}, time.Now()
		s.places.started = map[string]int{}
		s.API("PUT /tasks/{taskId}", "sandbox.create", s.handlePutTask)
		s.API("DELETE /tasks/{taskId}", "sandbox.create", s.handleDeleteTask)
		return nil
	})
}

var errTaskLost = Err(410, "task_lost", "The task lost its place: the machine was needed for another sandbox, or it is gone. Start the task again.")

var errTaskKey = Err(403, "api_key_action_forbidden", "This key is limited to some sandboxes, and tasks share one.")

func (s *Server) handlePutTask(c *Ctx) error {
	id := c.Param("taskId")
	var req struct {
		MemoryGB int    `json:"memoryGB"`
		Key      string `json:"key"` // tasks with the same key reuse each other's folder, one after the other
		Org      string `json:"org"`
		// Of the place to keep:
		SandboxID string `json:"sandboxId"`
		Directory string `json:"directory"`
	}
	if err := c.Bind(&req); err != nil {
		return err
	}
	switch {
	case !taskIDRe.MatchString(id) || req.Key != "" && !taskIDRe.MatchString(req.Key) || req.Directory != "" && !taskDirRe.MatchString(req.Directory):
		return Err(400, "invalid_task", "A task id and key are 16 to 64 hex digits.")
	case req.MemoryGB < 1 || req.MemoryGB > maxTaskGiB:
		return Err(400, "invalid_memory", fmt.Sprintf("memoryGB must be 1 to %d.", maxTaskGiB))
	case c.P.Key != nil && c.P.Key.Restricted():
		return errTaskKey
	}
	org, err := c.Scope(req.Org)
	if err != nil {
		return err
	}
	c.R.Header.Del("Idempotency-Key") // the task id is one; createSandbox would take it for its own
	u, t := c.P.User, &s.places
	t.mu.Lock()
	p, ok := t.m[id]
	_, gone := t.gone[id]
	t.mu.Unlock()
	switch {
	case ok && p.owner != u.ID:
		return errNotFound("Task")
	case gone:
		return errTaskLost
	case !ok && req.SandboxID != "":
		// Known only if it is from before a restart of this server.
		if p, ok = s.relearnTask(u, id, taskPlace{owner: u.ID, sandbox: req.SandboxID, dir: req.Directory, gib: req.MemoryGB}); !ok {
			return errTaskLost
		}
	case !ok:
		if p, err = s.giveTaskPlace(c, u, org, id, req.Key, req.MemoryGB); err != nil {
			return err
		}
	}
	sb, err := s.SandboxByID(p.sandbox)
	if err != nil || !takesTasks(sb) {
		return errTaskLost
	}
	if err := s.authorizeSandbox(c.P, sb, "sandbox.create", true); err != nil {
		return err
	}
	t.mu.Lock()
	p, ok = t.m[id] // it may have ended meanwhile
	if ok = ok && !p.ending; ok {
		p.until = time.Now().Add(taskKeep)
		t.m[id] = p
	}
	t.mu.Unlock()
	if !ok {
		return errTaskLost
	}
	_, _ = s.DB.Exec(`UPDATE sandboxes SET archive_after=? WHERE id=? AND archive_after IS NOT NULL`, p.until.UnixMilli(), sb.ID)
	return c.OK(200, "task", map[string]any{"task": map[string]any{"id": id, "sandboxId": sb.ID, "directory": p.dir, "memoryGB": p.gib}})
}

func (s *Server) handleDeleteTask(c *Ctx) error {
	id := c.Param("taskId")
	if !taskIDRe.MatchString(id) {
		return Err(400, "invalid_task", "A task id is 16 to 64 hex digits.")
	}
	if c.P.Key != nil && c.P.Key.Restricted() {
		return errTaskKey
	}
	t := &s.places
	t.mu.Lock()
	p, ok := t.m[id]
	t.mu.Unlock()
	if ok {
		if p.owner != c.P.User.ID {
			return errNotFound("Task")
		}
		if sb, err := s.SandboxByID(p.sandbox); err == nil {
			if err := s.authorizeSandbox(c.P, sb, "sandbox.create", true); err != nil {
				return err
			}
		}
	}
	t.mu.Lock()
	t.gone[id] = time.Now()
	t.mu.Unlock()
	// Done before the answer, so that the next task gets the same folder.
	s.endTask(context.WithoutCancel(c.R.Context()), id)
	return c.OK(200, "task.deleted", map[string]any{"id": id})
}

// endTask stops what a task left running (its client is gone, or it started
// something in the background) and frees its place. While that fails the place
// stays taken, and reapTasks tries again.
func (s *Server) endTask(ctx context.Context, id string) {
	const limit = 10 * time.Second
	t := &s.places
	t.mu.Lock()
	p, ok := t.m[id]
	if ok {
		p.ending, p.until = true, time.Now().Add(2*limit)
		t.m[id] = p
		t.gone[id] = time.Now()
	}
	t.mu.Unlock()
	if !ok {
		return
	}
	if sb, err := s.SandboxByID(p.sandbox); err == nil && takesTasks(sb) {
		conn, err := s.NodeForSandbox(sb)
		if err != nil {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		err = conn.Do(ctx, "DELETE", "/v1/vms/"+sb.ID+"/guest/commands/start-"+id, nil, nil)
		if ne := (*NodeError)(nil); err != nil && !(errors.As(err, &ne) && ne.Status == 404) { // 404: it never started
			return
		}
	}
	t.mu.Lock()
	delete(t.m, id)
	t.mu.Unlock()
}

// relearnTask takes a place back that a client had before this server started.
func (s *Server) relearnTask(u *User, id string, p taskPlace) (taskPlace, bool) {
	s.places.giving.Lock()
	defer s.places.giving.Unlock()
	sb, err := s.SandboxByID(p.sandbox)
	if err != nil || sb.OwnerID != u.ID || !takesTasks(sb) || time.Since(s.places.since) > taskKeep {
		return p, false // its time was over, and its command was stopped
	}
	free, dirs := s.taskRoom(sb)
	p.until = time.Now().Add(taskKeep)
	s.places.mu.Lock()
	defer s.places.mu.Unlock()
	if _, gone := s.places.gone[id]; gone || p.dir == "" || free < p.gib || slices.Contains(dirs, p.dir) {
		return p, false
	}
	s.places.m[id] = p
	return p, true
}

func isTaskSandbox(sb *Sandbox) bool { return sb.Extra["tasks"] == true }

func takesTasks(sb *Sandbox) bool {
	return isTaskSandbox(sb) && sb.DeletedAt == nil && slices.Contains([]string{api.StateProvisioning, api.StateProvisioned, api.StateReady, api.StateIdle, api.StateRunning}, sb.State)
}

// taskRoom is the RAM that a sandbox has left for tasks, and the folders in use.
func (s *Server) taskRoom(sb *Sandbox) (gib int, dirs []string) {
	spec, _ := api.SizeByName(sb.Size)
	gib = spec.MemoryMiB/1024 - taskReserveGiB
	s.places.mu.Lock()
	defer s.places.mu.Unlock()
	for _, p := range s.places.m {
		if p.sandbox == sb.ID {
			gib -= p.gib
			dirs = append(dirs, p.dir)
		}
	}
	return gib, dirs
}

// tasksKnown: after a restart it takes a moment to learn what runs in sb.
func (s *Server) tasksKnown(sb *Sandbox) bool {
	return time.Since(s.places.since) > taskLearn || sb.CreatedAt.After(s.places.since)
}

// withoutTasks: sb is there for tasks and has none.
func (s *Server) withoutTasks(sb *Sandbox) bool {
	if !isTaskSandbox(sb) || !s.tasksKnown(sb) {
		return false
	}
	_, dirs := s.taskRoom(sb)
	return len(dirs) == 0
}

func (s *Server) giveTaskPlace(c *Ctx, u *User, org *Org, id, key string, gib int) (taskPlace, error) {
	s.places.giving.Lock()
	defer s.places.giving.Unlock()
	s.places.mu.Lock()
	p, ok := s.places.m[id]
	s.places.mu.Unlock()
	if ok { // the same request again, its first answer was lost
		return p, nil
	}
	sandbox, most, dirs := "", 0, []string(nil)
	for _, sb := range s.taskSandboxes(`owner_id=? AND COALESCE(org_id,'')=? AND `+liveStates, u.ID, orgID(org)) {
		if s.moveAt(sb) != nil {
			continue
		}
		if free, in := s.taskRoom(sb); takesTasks(sb) && s.tasksKnown(sb) && free >= gib && free > most {
			sandbox, most, dirs = sb.ID, free, in
		}
	}
	if sandbox == "" {
		if err := s.mayStart(u, org); err != nil {
			return p, err // before another sandbox ends for it
		}
		size, err := s.taskSize(u, org, gib)
		if err != nil {
			return p, err
		}
		req := &CreateSandboxRequest{Type: size, Spare: true, FailFast: true, Name: "crowdvm tasks", Org: orgID(org),
			TTLSeconds: OptInt{Set: true, Value: int(taskKeep / time.Second)}}
		if org != nil {
			req.Visibility = "private" // the tasks have their user's environment
		}
		resp, err := s.createSandbox(c, req, nil)
		if err != nil {
			return p, err
		}
		sandbox, _ = resp["sandbox"].(map[string]any)["id"].(string)
		if err := s.SetSandboxExtra(sandbox, "tasks", true); err != nil {
			return p, err
		}
	}
	p = taskPlace{owner: u.ID, sandbox: sandbox, dir: tasksDir + id, gib: gib, until: time.Now().Add(taskKeep)}
	if key != "" {
		for n := 1; ; n++ {
			if p.dir = fmt.Sprintf("%s%s-%d", tasksDir, key, n); !slices.Contains(dirs, p.dir) {
				break
			}
		}
	}
	nodeID := ""
	if sb, err := s.SandboxByID(p.sandbox); err == nil {
		nodeID = sb.NodeID
	}
	s.places.mu.Lock()
	defer s.places.mu.Unlock()
	if _, gone := s.places.gone[id]; gone {
		return p, errTaskLost // its client gave up
	}
	s.places.m[id] = p
	s.places.started[nodeID]++
	return p, nil
}

// mayStart: the limits of u and org allow one more sandbox.
func (s *Server) mayStart(u *User, org *Org) error {
	defer s.lockLimits()()
	if err := s.checkCredits(u, org); err != nil {
		return err
	}
	if err := s.checkConcurrent(u, org, 1); err != nil {
		return err
	}
	return s.checkStarts(walletOf(u, org), 1)
}

// taskSize is the size of a new sandbox for a task that needs gib of RAM. If
// none fits, one without tasks (another user's, or too small) makes way.
func (s *Server) taskSize(u *User, org *Org, gib int) (string, error) {
	req := schedReq{Placement: Placement{Spare: true}, ImageID: s.defaultImage(), Owners: s.ownersFor(u.ID, orgID(org))}
	var sizes []api.SizeSpec
	for _, name := range taskSizes {
		if sz, _ := api.SizeByName(name); sz.MemoryMiB/1024-taskReserveGiB >= gib && s.mayUseSize(u, org, sz) {
			sizes = append(sizes, sz)
		}
	}
	var err error
	for _, req.Size = range sizes {
		s.schedMu.Lock()
		_, err = s.pickNode(req)
		s.schedMu.Unlock()
		if err == nil {
			return req.Size.Name, nil
		}
	}
	ever := false
	for _, req.Size = range sizes {
		if s.endSpareFor("", req) {
			ever = true
			break
		}
		ever = ever || s.couldEverPlace(req)
	}
	if !ever {
		return "", Err(409, "tasks_unavailable", fmt.Sprintf("No node can run tasks with %d GB of RAM: they need a Linux node with crowdvm-node 0.1.10 or later. Use crowdvm run instead.", gib))
	}
	return "", ErrD(503, "no_ready_machine", "No machine has room for the task right now"+whyFull(err)+".", map[string]any{"retryAfterSeconds": 2})
}

func (s *Server) taskSandboxes(where string, args ...any) (out []*Sandbox) {
	rows, err := s.DB.Query(`SELECT id FROM sandboxes WHERE deleted_at IS NULL AND `+where+` AND json_extract(extra,'$.tasks')`, args...)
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

// reapTasks takes the places of clients that are gone, and removes the
// sandboxes that ended: they hold nothing.
func (s *Server) reapTasks() {
	now := time.Now()
	var late []string
	s.places.mu.Lock()
	for id, p := range s.places.m {
		if now.After(p.until) {
			late = append(late, id)
		}
	}
	for id, at := range s.places.gone {
		if _, ending := s.places.m[id]; !ending && now.Sub(at) > taskKeep {
			delete(s.places.gone, id)
		}
	}
	s.places.mu.Unlock()
	for _, id := range late {
		s.Go(func(ctx context.Context) { s.endTask(ctx, id) })
	}
	for _, sb := range s.taskSandboxes(`state IN ('archived','cancelled','error') AND updated_at>?`, store.Now()-24*time.Hour.Milliseconds()) {
		if _, err := s.DeleteSandbox(sb, "tasks_ended"); err != nil {
			s.Log.Warn("delete ended task sandbox", "sandbox", sb.ID, "err", err)
		}
	}
}

// tasksByNode counts the tasks that have a place.
func (s *Server) tasksByNode() map[string]int {
	out := map[string]int{}
	for _, sb := range s.taskSandboxes(liveStates) {
		_, dirs := s.taskRoom(sb)
		out[sb.NodeID] += len(dirs)
	}
	return out
}
