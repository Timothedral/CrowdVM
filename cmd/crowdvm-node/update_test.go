package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/crowdvm/crowdvm/internal/node"
)

// The new files are installed, but the node of a logon task runs on in the old
// version (`update` of an older version leaves it so): `update` restarts it.
func TestUpdateRestartsALogonTask(t *testing.T) {
	exe, _ := os.Executable()
	b, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	name := "crowdvm-node"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { // offers what is installed
		json.NewEncoder(w).Encode(map[string]any{"version": node.Version, "downloads": []map[string]any{
			{"os": runtime.GOOS, "arch": runtime.GOARCH, "name": name, "sha256": fmt.Sprintf("%x", sha256.Sum256(b))}}})
	}))
	defer srv.Close()
	var running atomic.Value
	var token string
	var restarts atomic.Int32
	dir, token := impostorDir(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/hello":
			fmt.Fprintf(w, `{"proof":%q}`, node.HelloProof(token, r.URL.Query().Get("nonce")))
		case "/api/status":
			fmt.Fprintf(w, `{"version":%q,"connection":{"connected":true}}`, running.Load())
		case "/api/restart":
			restarts.Add(1)
			http.Error(w, `{"error":{"code":"no_service_manager","message":"not a service"}}`, 409)
		}
	})
	cfg, _ := node.LoadConfig(dir)
	cfg.Server = srv.URL
	if err := cfg.Save(); err != nil {
		t.Fatal(err)
	}
	defer func(f func(string, []string, func() bool) error) { restartLogonTask = f }(restartLogonTask)
	restartLogonTask = func(port string, args []string, up func() bool) error {
		if !strings.HasSuffix(cfg.UIAddr, ":"+port) || !slices.Equal(args, []string{"run", "--data-dir", dir}) {
			t.Errorf("port %s, args %v", port, args)
		}
		running.Store(node.Version)
		if !up() {
			t.Error("the new node answers, but was not seen")
		}
		return nil
	}
	update := func(flags ...string) string {
		return captureStdout(t, func() {
			if err := run(t, append([]string{"--data-dir", dir, "update"}, flags...)...); err != nil {
				t.Error(err)
			}
		})
	}
	running.Store("0.0.1")
	if out := update("--check"); restarts.Load() != 0 {
		t.Errorf("--check restarted the node: %q", out)
	}
	if out := update(); !strings.Contains(out, "still 0.0.1") || !strings.Contains(out, "The node runs "+node.Version+" and is connected") {
		t.Errorf("update with an old node running: %q", out)
	}
	if out := update(); restarts.Load() != 1 || strings.Contains(out, "still") {
		t.Errorf("%d restarts; with the new one running: %q", restarts.Load(), out)
	}
}
