package server_test

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

func taskID(n int) string { return fmt.Sprintf("%016x", n) }

func putTask(env *servertest.Env, key string, n, gb int, more map[string]any) *servertest.Resp {
	body := map[string]any{"memoryGB": gb}
	for k, v := range more {
		body[k] = v
	}
	return env.Do(key, "PUT", "/api/v1/tasks/"+taskID(n), body)
}

func TestTasksShareASandbox(t *testing.T) {
	var mu sync.Mutex
	killed := map[string]bool{}
	env, n, create := spareEnv(t, servertest.NodeOptions{Spare: true, Guest: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, id, ok := strings.Cut(r.URL.Path, "/commands/start-"); ok && r.Method == "DELETE" {
			mu.Lock()
			killed[id] = true
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	})})
	key := map[string]any{"key": "00112233445566778899aabbccddeeff"}
	r := putTask(env, env.AdminKey, 1, 2, key)
	id, dir := r.Str("task.sandboxId"), r.Str("task.directory")
	if r.Status != 200 || dir != "/home/user/tasks/00112233445566778899aabbccddeeff-1" {
		t.Fatalf("first task: %s", r)
	}
	env.WaitState(env.AdminKey, id, "ready")
	if s, _ := n.Spec(id); !s.Spare || s.Size.MemoryMiB != 8192 {
		t.Fatalf("spec: %+v", s)
	}
	if r := putTask(env, env.AdminKey, 1, 2, key); r.Str("task.directory") != dir {
		t.Fatalf("asked twice: %s", r)
	}
	// 7 GB for tasks: 2 are taken.
	r = putTask(env, env.AdminKey, 2, 4, key)
	if r.Str("task.sandboxId") != id || r.Str("task.directory") != strings.TrimSuffix(dir, "1")+"2" {
		t.Fatalf("second task: %s", r)
	}
	if r := putTask(env, env.AdminKey, 3, 2, nil); r.Status != 503 || r.Str("code") != "no_ready_machine" {
		t.Fatalf("more RAM than there is, on the only node: %s", r)
	}
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "ready" {
		t.Fatalf("a sandbox with tasks ended for another task: %s", r)
	}
	// A place that is given back frees its RAM and folder, and ends what runs there.
	if r := env.Do(env.AdminKey, "DELETE", "/api/v1/tasks/"+taskID(1), nil); r.Status != 200 {
		t.Fatal(r)
	}
	env.Eventually("the first task's command is stopped", func() bool { mu.Lock(); defer mu.Unlock(); return killed[taskID(1)] })
	if r := putTask(env, env.AdminKey, 3, 1, key); r.Str("task.directory") != dir {
		t.Fatalf("does not reuse the folder: %s", r)
	}
	if r := putTask(env, env.AdminKey, 9, 1, map[string]any{"sandboxId": id, "directory": dir}); r.Status != 410 || r.Str("code") != "task_lost" {
		t.Fatalf("took a folder in use: %s", r)
	}
	// An ordinary sandbox gets the room, and the tasks hear of it.
	env.WaitState(env.AdminKey, create("8c32g", nil).Str("sandbox.id"), "ready")
	if r := putTask(env, env.AdminKey, 2, 4, map[string]any{"sandboxId": id, "directory": dir}); r.Status != 410 {
		t.Fatalf("keeps a place in a sandbox that ended: %s", r)
	}
	env.S.Reap()
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Status != 404 {
		t.Fatalf("ended task sandbox stays: %s", r)
	}
	if r := env.Do(env.AdminKey, "GET", "/api/v1/notices", nil); strings.Contains(r.String(), "Spare sandbox ended") {
		t.Fatalf("notice for a task sandbox: %s", r)
	}
}

// Users never share one; one that waits for tasks makes way for another user's.
func TestTasksOfTwoUsers(t *testing.T) {
	env, _, _ := spareEnv(t, servertest.NodeOptions{Spare: true})
	_, other := env.NewUser("other", false)
	a := putTask(env, env.AdminKey, 1, 1, nil).Str("task.sandboxId")
	env.WaitState(env.AdminKey, a, "ready")
	if r := putTask(env, other, 2, 1, nil); r.Status != 503 {
		t.Fatalf("another user's task: %s", r)
	}
	if r := putTask(env, other, 1, 1, nil); r.Status != 404 {
		t.Fatalf("another user's task id: %s", r)
	}
	if r := env.Do(other, "DELETE", "/api/v1/tasks/"+taskID(1), nil); r.Status != 404 {
		t.Fatalf("ended another user's task: %s", r)
	}
	limited := env.Do(env.Session(env.Admin), "POST", "/api/v1/api-keys/scoped", map[string]any{"name": "limited", "actions": []string{"sandbox.create"}, "sandboxIds": []string{a}, "ttl": "1d"}).Str("secret")
	for _, m := range []string{"PUT", "DELETE"} {
		if r := env.Do(limited, m, "/api/v1/tasks/"+taskID(1), map[string]any{"memoryGB": 1}); r.Status != 403 {
			t.Fatalf("%s with a key limited to a sandbox: %s", m, r)
		}
	}
	if r := putTask(env, other, 2, 1, nil); r.Status != 503 {
		t.Fatalf("another user freed the place: %s", r)
	}
	env.Do(env.AdminKey, "DELETE", "/api/v1/tasks/"+taskID(1), nil)
	env.Eventually("the other user's task gets a place", func() bool {
		r := putTask(env, other, 2, 1, nil)
		return r.Status == 200 && r.Str("task.sandboxId") != a
	})
}

func TestTaskSizes(t *testing.T) {
	env := servertest.New(t)
	if r := putTask(env, env.AdminKey, 1, 1, nil); r.Status != 409 || r.Str("code") != "tasks_unavailable" {
		t.Fatalf("no node at all: %s", r)
	}
	env.StartNode(servertest.NodeOptions{Name: "small", Spare: true, Capacity: proto.Capacity{VCPU: 4, MemoryMiB: 3000, DiskGiB: 400, MaxSandboxes: 3}})
	for _, gb := range []int{0, 8} {
		if r := putTask(env, env.AdminKey, 1, gb, nil); r.Status != 400 {
			t.Fatalf("%d GB: %s", gb, r)
		}
	}
	if r := putTask(env, env.AdminKey, 1, 2, nil); r.Status != 409 {
		t.Fatalf("never fits: %s", r)
	}
	r := putTask(env, env.AdminKey, 1, 1, nil)
	if r = env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+r.Str("task.sandboxId"), nil); r.Str("sandbox.type") != "2c2g" {
		t.Fatalf("on a small node: %s", r)
	}
}

// A client that is gone loses its place, a restarted server learns it again.
func TestTaskPlacesEnd(t *testing.T) {
	defer server.SetTaskKeep(time.Second)()
	env, _, _ := spareEnv(t, servertest.NodeOptions{Spare: true})
	r := putTask(env, env.AdminKey, 1, 1, nil)
	again := map[string]any{"sandboxId": r.Str("task.sandboxId"), "directory": r.Str("task.directory")}
	if r := putTask(env, env.AdminKey, 5, 1, map[string]any{"sandboxId": again["sandboxId"], "directory": "/home/user/tasks/" + taskID(5)}); r.Status != 200 {
		t.Fatalf("a place from before the restart: %s", r)
	}
	time.Sleep(1100 * time.Millisecond)
	env.S.Reap()
	if r := putTask(env, env.AdminKey, 1, 1, again); r.Status != 410 {
		t.Fatalf("its time was over: %s", r)
	}
}

// A place stays taken until its command is dead, and never comes back after.
func TestTaskPlaceIsFreeOnceItsCommandIsDead(t *testing.T) {
	var kills atomic.Int32
	var broken atomic.Bool
	broken.Store(true)
	env, _, _ := spareEnv(t, servertest.NodeOptions{Spare: true, Guest: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "/commands/start-") {
			kills.Add(1)
			if broken.Load() {
				w.WriteHeader(500)
			}
		}
		w.Write([]byte(`{"ok":true}`))
	})})
	r := putTask(env, env.AdminKey, 1, 7, nil)
	id := r.Str("task.sandboxId")
	env.WaitState(env.AdminKey, id, "ready")
	env.Do(env.AdminKey, "DELETE", "/api/v1/tasks/"+taskID(1), nil)
	if r := putTask(env, env.AdminKey, 2, 1, nil); r.Status != 503 || kills.Load() == 0 {
		t.Fatalf("got the RAM of a command that may still run (%d kills): %s", kills.Load(), r)
	}
	for _, more := range []map[string]any{nil, {"sandboxId": id, "directory": r.Str("task.directory")}} {
		if r := putTask(env, env.AdminKey, 1, 7, more); r.Status != 410 {
			t.Fatalf("a late request brought the place back: %s", r)
		}
	}
	broken.Store(false)
	env.S.ExpireTasks()
	env.S.Reap()
	env.Eventually("the place is free", func() bool { return putTask(env, env.AdminKey, 2, 7, nil).Status == 200 })
	if r := putTask(env, env.AdminKey, 1, 7, nil); r.Status != 410 {
		t.Fatalf("a late request after the end: %s", r)
	}
}

// A restarted server gives no RAM away that tasks from before may use.
func TestTasksAfterARestart(t *testing.T) {
	env, _, _ := spareEnv(t, servertest.NodeOptions{Spare: true})
	_, other := env.NewUser("other", false)
	r := putTask(env, env.AdminKey, 1, 5, nil)
	id := r.Str("task.sandboxId")
	env.WaitState(env.AdminKey, id, "ready")
	env.S.ForgetTasks(0)
	for _, key := range []string{env.AdminKey, other} {
		if r := putTask(env, key, 2, 5, nil); r.Status != 503 {
			t.Fatalf("a new task before the old ones are known: %s", r)
		}
	}
	at := func(n int) map[string]any {
		return map[string]any{"sandboxId": id, "directory": "/home/user/tasks/" + taskID(n)}
	}
	if r := putTask(env, env.AdminKey, 1, 5, at(1)); r.Status != 200 {
		t.Fatalf("keep after the restart: %s", r)
	}
	if r := putTask(env, env.AdminKey, 3, 5, at(3)); r.Status != 410 {
		t.Fatalf("more RAM than the sandbox has: %s", r)
	}
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+id, nil); r.Str("sandbox.state") != "ready" {
		t.Fatalf("ended although it may have tasks: %s", r)
	}
	env.S.ForgetTasks(2 * time.Minute)
	if r := putTask(env, env.AdminKey, 2, 5, nil); r.Str("task.sandboxId") != id {
		t.Fatalf("nobody came back for it: %s", r)
	}
}

// Who may not start a sandbox ends nobody else's.
func TestTasksKeepTheLimits(t *testing.T) {
	env := servertest.New(t, func(c *server.Config) { c.EnforceCredits = true })
	env.StartNode(servertest.NodeOptions{Spare: true})
	_, other := env.NewUser("other", false)
	a := putTask(env, env.AdminKey, 1, 1, nil).Str("task.sandboxId")
	env.WaitState(env.AdminKey, a, "ready")
	env.Do(env.AdminKey, "DELETE", "/api/v1/tasks/"+taskID(1), nil)
	if r := env.Do(env.AdminKey, "POST", "/api/v1/admin/credits", map[string]any{"user": "other", "amount": -100000}); r.Status/100 != 2 {
		t.Fatal(r)
	}
	if r := putTask(env, other, 2, 1, nil); r.Status != 402 {
		t.Fatalf("a task without credits: %s", r)
	}
	if r := env.Do(env.AdminKey, "GET", "/api/v1/sandboxes/"+a, nil); r.Str("sandbox.state") != "ready" {
		t.Fatalf("ended for a user without credits: %s", r)
	}
}

// Idempotency-Key is for POST /sandboxes; a task has its id.
func TestTaskIgnoresIdempotencyKey(t *testing.T) {
	env := servertest.New(t)
	for i := range 2 {
		env.StartNode(servertest.NodeOptions{Name: fmt.Sprint("n", i), Spare: true})
	}
	body := map[string]any{"memoryGB": 7}
	a := env.Do(env.AdminKey, "PUT", "/api/v1/tasks/"+taskID(1), body, "Idempotency-Key", "k")
	b := env.Do(env.AdminKey, "PUT", "/api/v1/tasks/"+taskID(2), body, "Idempotency-Key", "k")
	if a.Status != 200 || b.Status != 200 || a.Str("task.sandboxId") == b.Str("task.sandboxId") {
		t.Fatalf("two tasks with one key: %s\n%s", a, b)
	}
}
