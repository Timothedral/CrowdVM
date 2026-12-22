package server_test

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
)

func bigNode() proto.Capacity {
	return proto.Capacity{VCPU: 128, MemoryMiB: 1 << 19, DiskGiB: 20000, MaxSandboxes: 50}
}

// Issue #19: a fleet key creates and manages only the sandboxes its name
// prefix and labels select, within its caps, and nothing else.
func TestFleetKey(t *testing.T) {
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{Capacity: bigNode()})
	sess := env.Session(env.Admin)

	for name, body := range map[string]map[string]any{
		"no selector":  {"fleet": map[string]any{"maxActive": 2}},
		"with preset":  {"preset": "ci", "fleet": map[string]any{"namePrefix": "farm-"}},
		"with sandbox": {"sandboxIds": []string{}, "fleet": map[string]any{"namePrefix": "farm-"}},
		"negative cap": {"fleet": map[string]any{"namePrefix": "farm-", "maxActive": -1}},
		"bad label":    {"fleet": map[string]any{"labels": map[string]string{"-x": "1"}}},
	} {
		if r := env.Do(sess, "POST", "/api/v1/api-keys/scoped", body); r.Status != 400 {
			t.Fatalf("%s: %s", name, r)
		}
	}
	r := env.Do(sess, "POST", "/api/v1/api-keys/scoped", map[string]any{"name": "farm", "fleet": map[string]any{
		"namePrefix": "farm-", "labels": map[string]string{"job": "7"}, "maxActive": 2, "maxVcpus": 8}})
	if r.Status != 201 || r.Str("apiKey.scope.fleet.namePrefix") != "farm-" || r.Str("apiKey.scope.fleet.maxActive") != "2" {
		t.Fatalf("create fleet key: %s", r)
	}
	fk := r.Str("secret")

	// Out of scope: no prefix, missing label, another user's.
	mine := createSandbox(t, env, sess, map[string]any{"name": "mine"})
	noLabel := createSandbox(t, env, sess, map[string]any{"name": "farm-nolabel"})
	_, bobKey := env.NewUser("bob", false)
	bobs := createSandbox(t, env, bobKey, map[string]any{"name": "farm-bob", "labels": map[string]string{"job": "7"}})
	// In scope although the user made it: prefix and label match.
	userFarm := createSandbox(t, env, sess, map[string]any{"name": "farm-user", "labels": map[string]string{"job": "7"}})
	for _, id := range []string{mine, noLabel, bobs} {
		for _, c := range []struct{ method, path string }{{"GET", ""}, {"POST", "/stop"}, {"POST", "/resume"}, {"POST", "/fork"}} {
			if r := env.Do(fk, c.method, "/api/v1/sandboxes/"+id+c.path, nil); r.Status/100 != 4 {
				t.Fatalf("%s %s%s: %s", c.method, id, c.path, r)
			}
		}
		if r := env.Do(fk, "PATCH", "/api/v1/sandboxes/"+id, map[string]any{"name": "farm-x"}); r.Status/100 != 4 {
			t.Fatalf("rename %s into the fleet: %s", id, r)
		}
		if r := env.Do(fk, "DELETE", "/api/v1/sandboxes/"+id, nil, "X-Ascii-Confirm-Delete: "+id); r.Status/100 != 4 {
			t.Fatalf("delete %s: %s", id, r)
		}
	}
	if r := env.Do(fk, "GET", "/api/v1/sandboxes", nil); len(r.Get("sandboxes").([]any)) != 1 || r.Str("sandboxes.0.id") != userFarm {
		t.Fatalf("list shows only the fleet: %s", r)
	}

	// No keys, account, settings or snapshots.
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/api/v1/api-keys/scoped", map[string]any{"preset": "read-only"}},
		{"POST", "/api/v1/api-keys/scoped", map[string]any{"fleet": map[string]any{"namePrefix": "farm-"}}},
		{"GET", "/api/v1/api-keys", nil},
		{"GET", "/api/v1/me", nil},
		{"GET", "/api/v1/account-settings", nil},
		{"GET", "/api/v1/environments", nil},
		{"GET", "/api/v1/saved-snapshots", nil},
		{"POST", "/api/v1/sandboxes", map[string]any{"name": "farm-h", "fleet": map[string]any{"namePrefix": "farm-"}}},
	} {
		if r := env.Do(fk, c.method, c.path, c.body); r.Status != 403 {
			t.Fatalf("%s %s: %s", c.method, c.path, r)
		}
	}

	// Creates: the name must carry the prefix, the labels are added.
	if r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"name": "web"}); r.Code() != "fleet_name_required" {
		t.Fatalf("create without prefix: %s", r)
	}
	if r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-a", "labels": map[string]string{"job": "8"}}); r.Code() != "fleet_label_required" {
		t.Fatalf("create with another label value: %s", r)
	}
	// userFarm (default, 4 vCPU) counts: one more default fits maxVcpus 8.
	r = env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{})
	if r.Status != 202 || r.Str("sandbox.labels.job") != "7" || r.Str("sandbox.name")[:5] != "farm-" {
		t.Fatalf("create with a default name: %s", r)
	}
	a := r.Str("sandbox.id")
	if r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-b", "type": "small"}); r.Code() != "fleet_limit_reached" {
		t.Fatalf("third sandbox past maxActive 2: %s", r)
	}
	env.WaitState(fk, a, "ready")

	// Manage: exec, extend, rename within the fleet, stop, delete.
	if r := env.Do(fk, "PATCH", "/api/v1/sandboxes/"+a, map[string]any{"ttlSeconds": 7200}); r.Status != 200 {
		t.Fatalf("extend: %s", r)
	}
	if r := env.Do(fk, "PATCH", "/api/v1/sandboxes/"+a, map[string]any{"name": "web"}); r.Code() != "fleet_name_required" {
		t.Fatalf("rename out of the fleet: %s", r)
	}
	if r := env.Do(fk, "PATCH", "/api/v1/sandboxes/"+a, map[string]any{"name": "farm-renamed"}); r.Status != 200 {
		t.Fatalf("rename within the fleet: %s", r)
	}
	if r := env.Do(fk, "POST", "/api/v1/sandboxes/"+a+"/commands", map[string]any{"command": "true"}); r.Status/100 != 2 {
		t.Fatalf("exec: %s", r)
	}
	if r := env.Do(fk, "POST", "/api/v1/sandboxes/"+a+"/fork", nil); r.Status != 403 {
		t.Fatalf("fork: %s", r)
	}
	if r := env.Do(fk, "POST", "/api/v1/sandboxes/"+a+"/stop", nil); r.Status/100 != 2 {
		t.Fatalf("stop: %s", r)
	}
	env.WaitState(fk, a, "archived")
	if r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-big", "type": "large"}); r.Code() != "fleet_limit_reached" || r.Get("error.details.maxVcpus") == nil {
		t.Fatalf("past maxVcpus: %s", r)
	}
	// Resuming counts against the caps: fill the slot first.
	b := createSandbox(t, env, fk, map[string]any{"name": "farm-b", "type": "small"})
	if r := env.Do(fk, "POST", "/api/v1/sandboxes/"+a+"/resume", nil); r.Code() != "fleet_limit_reached" {
		t.Fatalf("resume past maxActive: %s", r)
	}
	// The user is not held to the key's caps.
	if r := env.Do(sess, "POST", "/api/v1/sandboxes/"+a+"/resume", nil); r.Status != 202 {
		t.Fatalf("user resume: %s", r)
	}
	for _, id := range []string{a, b, userFarm} {
		r := env.Do(fk, "DELETE", "/api/v1/sandboxes/"+id, nil, "X-Ascii-Confirm-Delete: "+id)
		if r.Status != 202 {
			t.Fatalf("delete %s: %s", id, r)
		}
		// crowdvm delete follows the operation.
		if r := env.Do(fk, "GET", "/api/v1/deletion-operations/"+r.Str("operation.id"), nil); r.Status != 200 {
			t.Fatalf("follow the deletion of %s: %s", id, r)
		}
	}
	r = env.Do(sess, "DELETE", "/api/v1/sandboxes/"+mine, nil, "X-Ascii-Confirm-Delete: "+mine)
	if r := env.Do(fk, "GET", "/api/v1/deletion-operations/"+r.Str("operation.id"), nil); r.Status != 403 {
		t.Fatalf("deletion of an out-of-fleet sandbox: %s", r)
	}
}

func TestFleetOpenAPI(t *testing.T) {
	env := servertest.New(t)
	r := env.Do("", "GET", "/api/v1/openapi.json", nil)
	for _, p := range []string{"/api-keys/scoped", "/sandboxes"} {
		if r.Str("paths."+p+".post.requestBody.content.application/json.schema.properties.fleet.$ref") != "#/components/schemas/FleetScope" {
			t.Fatalf("%s lacks fleet: %v", p, r.Get("paths."+p+".post.requestBody"))
		}
	}
	if r.Get("components.schemas.FleetScope.properties.maxVcpus") == nil {
		t.Fatal("no FleetScope schema")
	}
}

// Parallel creates cannot pass a fleet key's maxActive together.
func TestFleetKeyCapsConcurrent(t *testing.T) {
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{Capacity: bigNode()})
	r := env.Do(env.Session(env.Admin), "POST", "/api/v1/api-keys/scoped", map[string]any{"fleet": map[string]any{"namePrefix": "farm-", "maxActive": 3}})
	fk := r.Str("secret")
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, limited := 0, 0
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"type": "small"})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case r.Status == 202:
				ok++
			case r.Code() == "fleet_limit_reached":
				limited++
			default:
				t.Errorf("create: %s", r)
			}
		}()
	}
	wg.Wait()
	if ok != 3 || limited != 9 {
		t.Fatalf("created %d, refused %d; want 3 and 9", ok, limited)
	}
}

// A fleet key cannot queue a resume behind a stop: that boot would skip the caps.
func TestFleetKeyResumeWhileStopping(t *testing.T) {
	env := servertest.New(t)
	node := env.StartNode(servertest.NodeOptions{Capacity: bigNode()})
	r := env.Do(env.Session(env.Admin), "POST", "/api/v1/api-keys/scoped", map[string]any{"fleet": map[string]any{"namePrefix": "farm-", "maxActive": 1}})
	fk := r.Str("secret")
	a := createSandbox(t, env, fk, map[string]any{"name": "farm-a", "type": "small"})
	env.WaitState(fk, a, "ready")
	// The save fails and the node goes away: the stop stays open.
	node.FailNext("POST /v1/vms/" + a + "/stop")
	if r := env.Do(fk, "POST", "/api/v1/sandboxes/"+a+"/stop", nil); r.Status != 202 {
		t.Fatalf("stop: %s", r)
	}
	env.WaitFor(fk, "/api/v1/sandboxes/"+a, "sandbox.stop.status", 5*time.Second, "failing")
	node.Disconnect()
	env.Eventually("node offline", func() bool { return env.S.NodeConn(node.ID) == nil })
	if r := env.Do(fk, "POST", "/api/v1/sandboxes/"+a+"/resume", nil); r.Status != 409 || r.Code() != "sandbox_stopping" || r.Get("error.details.retryable") != true {
		t.Fatalf("resume while stopping: %s", r)
	}
	if err := node.Connect(); err != nil {
		t.Fatal(err)
	}
	env.WaitState(fk, a, "archived")
	createSandbox(t, env, fk, map[string]any{"name": "farm-b", "type": "small"})
	if r := env.Do(fk, "POST", "/api/v1/sandboxes/"+a+"/resume", nil); r.Code() != "fleet_limit_reached" {
		t.Fatalf("resume past maxActive: %s", r)
	}
}

// A sandbox created with "fleet" gets the fleet rights on its own key.
func TestSandboxFleetKey(t *testing.T) {
	env := servertest.New(t)
	node := env.StartNode(servertest.NodeOptions{Capacity: bigNode()})
	sess := env.Session(env.Admin)
	fleet := map[string]any{"namePrefix": "farm-", "maxActive": 1}

	ci := env.Key(env.Admin, "ci")
	if r := env.Do(ci, "POST", "/api/v1/sandboxes", map[string]any{"fleet": fleet}); r.Status != 403 {
		t.Fatalf("a ci key hands out a fleet: %s", r)
	}
	if r := env.Do(sess, "POST", "/api/v1/sandboxes", map[string]any{"fleet": fleet, "noEnv": true}); r.Code() != "fleet_without_key" {
		t.Fatalf("fleet with noEnv: %s", r)
	}
	if r := env.Do(sess, "POST", "/api/v1/sandboxes", map[string]any{"fleet": map[string]any{}}); r.Code() != "invalid_fleet" {
		t.Fatalf("empty fleet: %s", r)
	}
	// The answer names the fleet (the CLI then knows the server is not too old),
	// also when the client retries the create.
	var home string
	for range 2 {
		r := env.Do(sess, "POST", "/api/v1/sandboxes", map[string]any{"name": "driver", "fleet": fleet}, "Idempotency-Key: driver")
		if r.Status != 202 || r.Str("fleet.namePrefix") != "farm-" || r.Str("fleet.maxActive") != "1" {
			t.Fatalf("create with a fleet: %s", r)
		}
		home = r.Str("sandbox.id")
	}
	if r := env.Do(sess, "POST", "/api/v1/sandboxes", map[string]any{"name": "plain"}); r.Status != 202 || r.Get("fleet") != nil {
		t.Fatalf("create without a fleet: %s", r)
	}
	env.WaitState(sess, home, "ready")
	key := guestSpec(t, node, home).Env["CROWDVM_API_KEY"]
	if key == "" {
		t.Fatal("no CROWDVM_API_KEY")
	}
	if r := env.Do(key, "GET", "/auth/me", nil); r.Str("apiKey.scope.fleet.namePrefix") != "farm-" || r.Str("apiKey.sandboxId") != home {
		t.Fatalf("key: %s", r)
	}
	mine := createSandbox(t, env, sess, map[string]any{"name": "mine"})
	if r := env.Do(key, "GET", "/api/v1/sandboxes/"+mine, nil); r.Status/100 != 4 {
		t.Fatalf("out-of-fleet read: %s", r)
	}
	// Its own sandbox keeps the per-sandbox rights, no more.
	if r := env.Do(key, "GET", "/api/v1/sandboxes/"+home, nil); r.Status != 200 {
		t.Fatalf("home read: %s", r)
	}
	if r := env.Do(key, "DELETE", "/api/v1/sandboxes/"+home, nil, "X-Ascii-Confirm-Delete: "+home); r.Status != 403 {
		t.Fatalf("home delete: %s", r)
	}
	if r := env.Do(key, "PATCH", "/api/v1/sandboxes/"+home, map[string]any{"name": "farm-driver"}); r.Code() != "fleet_name_required" {
		t.Fatalf("home renamed into the fleet: %s", r)
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"name": "web"}); r.Code() != "fleet_name_required" {
		t.Fatalf("create outside the fleet: %s", r)
	}
	worker := createSandbox(t, env, key, map[string]any{"name": "farm-1", "type": "small"})
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-2"}); r.Code() != "fleet_limit_reached" {
		t.Fatalf("past maxActive: %s", r)
	}
	if r := env.Do(key, "POST", "/api/v1/sandboxes", map[string]any{"name": "web"}); r.Code() != "fleet_name_required" {
		t.Fatalf("outside the fleet at the cap: %s", r)
	}
	if r := env.Do(key, "GET", "/api/v1/sandboxes", nil); len(r.Get("sandboxes").([]any)) != 2 {
		t.Fatalf("list: home and worker: %s", r)
	}
	if r := env.Do(key, "DELETE", "/api/v1/sandboxes/"+worker, nil, "X-Ascii-Confirm-Delete: "+worker); r.Status != 202 {
		t.Fatalf("delete worker: %s", r)
	}
	if r := env.Do(key, "POST", "/api/v1/api-keys/scoped", map[string]any{"preset": "read-only"}); r.Status != 403 {
		t.Fatalf("mints a key: %s", r)
	}
}

// The fleet rights end with fleet.ttl; the in-sandbox key keeps its own.
func TestFleetKeyExpiry(t *testing.T) {
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{Capacity: bigNode()})
	sess := env.Session(env.Admin)
	r := env.Do(sess, "POST", "/api/v1/api-keys/scoped", map[string]any{"fleet": map[string]any{"namePrefix": "farm-", "ttl": "1"}})
	fk := r.Str("secret")
	id := createSandbox(t, env, fk, map[string]any{"name": "farm-1"})
	time.Sleep(1100 * time.Millisecond)
	if r := env.Do(fk, "GET", "/api/v1/sandboxes/"+id, nil); r.Status != 403 {
		t.Fatalf("read after expiry: %s", r)
	}
	if r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-2"}); r.Code() != "api_key_fleet_expired" {
		t.Fatalf("create after expiry: %s", r)
	}
}

// A fleet key's sandboxes get no environment, and the key cannot name one:
// it must not read the user's secrets through them.
func TestFleetKeyNoEnvironment(t *testing.T) {
	env := servertest.New(t)
	node := env.StartNode(servertest.NodeOptions{Capacity: bigNode()})
	sess := env.Session(env.Admin)
	env.Do(sess, "POST", "/api/v1/environments", map[string]any{"name": "prod"})
	env.Do(sess, "PUT", "/api/v1/environments/prod", map[string]any{"envContents": "PROD_SECRET=topsecret\n", "isDefault": true})
	fk := env.Do(sess, "POST", "/api/v1/api-keys/scoped", map[string]any{"fleet": map[string]any{"namePrefix": "farm-"}}).Str("secret")

	if r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-x", "environment": "prod"}); r.Code() != "fleet_environment_forbidden" {
		t.Fatalf("create with an environment: %s", r)
	}
	r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-x"})
	if r.Status != 202 || r.Str("sandbox.noEnv") != "true" || r.Str("sandbox.holdsCreatorLogins") != "false" {
		t.Fatalf("create: %s", r)
	}
	id := r.Str("sandbox.id")
	env.WaitState(fk, id, "ready")
	if g := guestSpec(t, node, id); g.Env["PROD_SECRET"] != "" || g.Env["CROWDVM_API_KEY"] != "" {
		t.Fatalf("guest env: %v", g.Env)
	}
	env.Do(fk, "POST", "/api/v1/sandboxes/"+id+"/stop", nil)
	env.WaitState(fk, id, "archived")
	if r := env.Do(fk, "POST", "/api/v1/sandboxes/"+id+"/resume", map[string]any{"environment": "prod"}); r.Code() != "fleet_environment_forbidden" {
		t.Fatalf("resume with an environment: %s", r)
	}
	if r := env.Do(fk, "POST", "/api/v1/sandboxes/"+id+"/resume", nil); r.Status != 202 || r.Str("sandbox.noEnv") != "true" {
		t.Fatalf("resume: %s", r)
	}

	// A driver whose environment withholds the key would silently lose it.
	env.Do(sess, "PUT", "/api/v1/environments/prod", map[string]any{"passSandboxCredentials": false})
	if r := env.Do(sess, "POST", "/api/v1/sandboxes", map[string]any{"fleet": map[string]any{"namePrefix": "farm-"}}); r.Code() != "fleet_without_key" {
		t.Fatalf("fleet with a withholding environment: %s", r)
	}
}

// The fleet object of POST /sandboxes is strict like POST /api-keys: a
// misspelled cap must not give an uncapped key.
func TestSandboxFleetStrict(t *testing.T) {
	env := servertest.New(t)
	sess := env.Session(env.Admin)
	for _, f := range []map[string]any{{"namePrefix": "x-", "max": 1}, {"namePrefix": "x-", "expiresAt": "2026-12-21T00:00:00Z"}} {
		if r := env.Do(sess, "POST", "/api/v1/sandboxes", map[string]any{"name": "drv", "fleet": f}); r.Code() != "unknown_field" {
			t.Fatalf("fleet %v: %s", f, r)
		}
	}
}

// The key's own sandbox is never in its fleet: it takes no cap slot and
// the key cannot delete it, even when its name matches.
func TestFleetKeyOwnSandbox(t *testing.T) {
	env := servertest.New(t)
	node := env.StartNode(servertest.NodeOptions{Capacity: bigNode()})
	sess := env.Session(env.Admin)
	home := createSandbox(t, env, sess, map[string]any{"name": "farm-driver", "fleet": map[string]any{"namePrefix": "farm-", "maxActive": 1}})
	env.WaitState(sess, home, "ready")
	key := guestSpec(t, node, home).Env["CROWDVM_API_KEY"]
	createSandbox(t, env, key, map[string]any{"name": "farm-1", "type": "small"})
	if r := env.Do(key, "DELETE", "/api/v1/sandboxes/"+home, nil, "X-Ascii-Confirm-Delete: "+home); r.Status != 403 {
		t.Fatalf("delete its own sandbox: %s", r)
	}
}

// A personal fleet key bills only the personal wallet; an org fleet key's
// caps count only that org's sandboxes.
func TestFleetKeyWallet(t *testing.T) {
	env := servertest.New(t)
	env.StartNode(servertest.NodeOptions{Capacity: bigNode()})
	sess := env.Session(env.Admin)
	if r := env.Do(sess, "POST", "/api/v1/orgs", map[string]any{"name": "Acme"}); r.Status != 201 {
		t.Fatalf("org: %s", r)
	}
	fk := env.Do(sess, "POST", "/api/v1/api-keys/scoped", map[string]any{"fleet": map[string]any{"namePrefix": "farm-"}}).Str("secret")
	if r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-org", "org": "acme"}); r.Code() != "api_key_org_mismatch" {
		t.Fatalf("personal fleet key bills an org: %s", r)
	}
	// The active org does not move it either.
	if r := env.Do(sess, "PATCH", "/api/v1/orgs/active", map[string]any{"org": "acme"}); r.Status != 200 {
		t.Fatalf("switch: %s", r)
	}
	if r := env.Do(fk, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-p"}); r.Status != 202 || r.Get("sandbox.team") != nil {
		t.Fatalf("personal create: %s", r)
	}

	ok := env.Do(sess, "POST", "/api/v1/api-keys/scoped", map[string]any{"org": "acme", "fleet": map[string]any{"namePrefix": "farm-", "maxActive": 1}}).Str("secret")
	if r := env.Do(ok, "POST", "/api/v1/sandboxes", map[string]any{"name": "farm-o"}); r.Status != 202 {
		t.Fatalf("org fleet key with a personal farm- sandbox: %s", r)
	}
}

// After a rollback to a server without fleet keys, the stored rows grant
// no more than a per-sandbox key, or read on the sandboxes the key made.
func TestFleetKeyRowForOlderServers(t *testing.T) {
	env := servertest.New(t)
	node := env.StartNode(servertest.NodeOptions{Capacity: bigNode()})
	sess := env.Session(env.Admin)
	fid := env.Do(sess, "POST", "/api/v1/api-keys/scoped", map[string]any{"fleet": map[string]any{"namePrefix": "farm-"}}).Str("apiKey.id")
	home := createSandbox(t, env, sess, map[string]any{"name": "driver", "fleet": map[string]any{"namePrefix": "farm-"}})
	env.WaitState(sess, home, "ready")
	_ = guestSpec(t, node, home)
	var acts, sbs string
	if err := env.S.DB.QueryRow(`SELECT actions,sandbox_ids FROM api_keys WHERE id=?`, fid).Scan(&acts, &sbs); err != nil || acts != `["sandbox.read"]` || sbs != `[]` {
		t.Fatalf("standalone row: %s %s %v", acts, sbs, err)
	}
	if err := env.S.DB.QueryRow(`SELECT actions FROM api_keys WHERE sandbox_id=? AND revoked_at IS NULL AND preset<>'sandbox-token'`, home).Scan(&acts); err != nil ||
		strings.Contains(acts, "sandbox.create") || strings.Contains(acts, "sandbox.delete") {
		t.Fatalf("in-sandbox row: %s %v", acts, err)
	}
}
