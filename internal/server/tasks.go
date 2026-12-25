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
// Places are kept in memory only. After a restart of the server the clients
// name theirs when they next keep it; until then its RAM looks free.

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

const (
	taskReserveGiB = 1 // of the sandbox's RAM, for its system
	maxTaskGiB     = 7 // what the largest of taskSizes leaves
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
	until               time.Time
}

type taskPlaces struct {
	giving sync.Mutex // one at a time: the next one sees the sandbox made for this one
	mu     sync.Mutex
	m      map[string]taskPlace // by task id
	since  time.Time            // when this server started
}

func init() {
	RegisterFeature("tasks", func(s *Server) error {
		s.places.m, s.places.since = map[string]taskPlace{}, time.Now()
		s.API("PUT /tasks/{taskId}", "sandbox.create", s.handlePutTask)
		s.API("DELETE /tasks/{taskId}", "sandbox.create", s.handleDeleteTask)
		return nil
	})
}

var errTaskLost = Err(410, "task_lost", "The task lost its place: the machine was needed for another sandbox, or it is gone. Start the task again.")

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
		return Err(403, "api_key_action_forbidden", "This key is limited to some sandboxes, and tasks share one.")
	}
	org, err := c.Scope(req.Org)
	if err != nil {
		return err
	}
	u, t := c.P.User, &s.places
	t.mu.Lock()
	p, ok := t.m[id]
	t.mu.Unlock()
	switch {
	case ok && p.owner != u.ID:
		return errNotFound("Task")
	case !ok && req.SandboxID != "":
		// Known only if it is from before a restart of this server. Else its
		// time was over, and its command was ended.
		if _, dirs := s.tasksIn(req.SandboxID); time.Since(t.since) > taskKeep || slices.Contains(dirs, req.Directory) {
			return errTaskLost
		}
		p = taskPlace{owner: u.ID, sandbox: req.SandboxID, dir: req.Directory, gib: req.MemoryGB}
	case !ok:
		if p, err = s.giveTaskPlace(c, u, org, id, req.Key, req.MemoryGB); err != nil {
			return err
		}
	}
	sb, err := s.SandboxByID(p.sandbox)
	if err != nil || sb.OwnerID != u.ID || !takesTasks(sb) {
		return errTaskLost
	}
	p.until = time.Now().Add(taskKeep)
	t.mu.Lock()
	t.m[id] = p
	t.mu.Unlock()
	_, _ = s.DB.Exec(`UPDATE sandboxes SET archive_after=? WHERE id=? AND archive_after IS NOT NULL`, p.until.UnixMilli(), sb.ID)
	return c.OK(200, "task", map[string]any{"task": map[string]any{"id": id, "sandboxId": sb.ID, "directory": p.dir, "memoryGB": p.gib}})
}

func (s *Server) handleDeleteTask(c *Ctx) error {
	id := c.Param("taskId")
	s.places.mu.Lock()
	p, ok := s.places.m[id]
	ok = ok && p.owner == c.P.User.ID
	if ok {
		delete(s.places.m, id)
	}
	s.places.mu.Unlock()
	if ok {
		s.Go(func(ctx context.Context) { s.killTask(ctx, id, p) })
	}
	return c.OK(200, "task.deleted", map[string]any{"id": id})
}

// killTask ends what a task left running: its client is gone, or it started
// something in the background.
func (s *Server) killTask(ctx context.Context, id string, p taskPlace) {
	sb, err := s.SandboxByID(p.sandbox)
	if err != nil || !sb.Usable() {
		return
	}
	conn, err := s.NodeForSandbox(sb)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	_ = conn.Do(ctx, "DELETE", "/v1/vms/"+sb.ID+"/guest/commands/start-"+id, nil, nil)
}

func isTaskSandbox(sb *Sandbox) bool { return sb.Extra["tasks"] == true }

func takesTasks(sb *Sandbox) bool {
	return isTaskSandbox(sb) && sb.DeletedAt == nil && slices.Contains([]string{api.StateProvisioning, api.StateProvisioned, api.StateReady, api.StateIdle, api.StateRunning}, sb.State)
}

// tasksIn is the RAM of the tasks in a sandbox and their folders.
func (s *Server) tasksIn(sandbox string) (gib int, dirs []string) {
	s.places.mu.Lock()
	defer s.places.mu.Unlock()
	for _, p := range s.places.m {
		if p.sandbox == sandbox {
			gib += p.gib
			dirs = append(dirs, p.dir)
		}
	}
	return gib, dirs
}

// withoutTasks: sb is there for tasks and has none.
func (s *Server) withoutTasks(sb *Sandbox) bool {
	gib, _ := s.tasksIn(sb.ID)
	return isTaskSandbox(sb) && gib == 0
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
		spec, _ := api.SizeByName(sb.Size)
		used, in := s.tasksIn(sb.ID)
		if free := spec.MemoryMiB/1024 - taskReserveGiB - used; takesTasks(sb) && free >= gib && free > most {
			sandbox, most, dirs = sb.ID, free, in
		}
	}
	if sandbox == "" {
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
	s.places.mu.Lock()
	s.places.m[id] = p
	s.places.mu.Unlock()
	return p, nil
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
	for _, req.Size = range sizes {
		s.schedMu.Lock()
		_, err := s.pickNode(req)
		s.schedMu.Unlock()
		if err == nil {
			return req.Size.Name, nil
		}
	}
	ever := false
	for _, req.Size = range sizes {
		if s.endSpareFor(req) {
			ever = true
			break
		}
		ever = ever || s.couldEverPlace(req)
	}
	if !ever {
		return "", Err(409, "tasks_unavailable", fmt.Sprintf("No node can run tasks with %d GB of RAM: they need a Linux node with crowdvm-node 0.1.10 or later. Use crowdvm run instead.", gib))
	}
	return "", ErrD(503, "no_ready_machine", "No machine has room for the task right now.", map[string]any{"retryAfterSeconds": 2})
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
	now, late := time.Now(), map[string]taskPlace{}
	s.places.mu.Lock()
	for id, p := range s.places.m {
		if now.After(p.until) {
			late[id] = p
			delete(s.places.m, id)
		}
	}
	s.places.mu.Unlock()
	for id, p := range late {
		s.Go(func(ctx context.Context) { s.killTask(ctx, id, p) })
	}
	for _, sb := range s.taskSandboxes(`state IN ('archived','cancelled','error') AND updated_at>?`, store.Now()-24*time.Hour.Milliseconds()) {
		if _, err := s.DeleteSandbox(sb, "tasks_ended"); err != nil {
			s.Log.Warn("delete ended task sandbox", "sandbox", sb.ID, "err", err)
		}
	}
}
