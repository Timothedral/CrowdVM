package client

import (
	"context"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/client/clienttest"
)

const commandsPath = "POST /api/v1/sandboxes/"

// The answer to a start is lost: the command is found, not started twice.
func TestStartCommandLostAnswer(t *testing.T) {
	c, f, _ := testClient(t)
	id := f.AddSandbox("ready")
	runs := 0
	f.Exec = func(_, _ string) (string, string, int) { runs++; return "hi\n", "", 3 }
	f.DropNext(commandsPath, 1)
	st, err := c.StartCommand(context.Background(), id, CommandRequest{Command: "make"})
	if err != nil || st.ProcessID != 4242 || runs != 1 {
		t.Fatalf("%+v %v, ran %d times", st, err, runs)
	}
}

// A guest without start keys cannot tell. The same command in its history may
// be somebody else's, so nothing is guessed and nothing runs twice.
func TestStartCommandLostAnswerOldGuest(t *testing.T) {
	c, f, _ := testClient(t)
	f.OldGuest = true
	id := f.AddSandbox("ready")
	f.On("GET /api/v1/sandboxes/{id}/command-history", func(w http.ResponseWriter, r *http.Request) {
		clienttest.OK(w, "command.history", map[string]any{"commands": []any{map[string]any{"commandId": "c", "command": "make",
			"mode": "detached", "status": "running", "processId": 77, "startedAt": time.Now().UTC().Format(time.RFC3339Nano)}}})
	})
	f.DropNext(commandsPath, 1)
	st, err := c.StartCommand(context.Background(), id, CommandRequest{Command: "make"})
	if !IsCode(err, "start_unknown") || f.Count(commandsPath) != 1 {
		t.Fatalf("%+v %v, asked %d times", st, err, f.Count(commandsPath))
	}
}

// The start was sent and then nothing answers any more: that is unknown too.
func TestStartCommandLostForGood(t *testing.T) {
	c, f, _ := testClient(t)
	id := f.AddSandbox("ready")
	f.DropNext(commandsPath, 1)
	f.On("GET /api/v1/sandboxes/{id}/commands/{pid}", func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) })
	if st, err := c.StartCommand(context.Background(), id, CommandRequest{Command: "make"}); !IsCode(err, "start_unknown") {
		t.Fatalf("%+v %v", st, err)
	}
}

// With patience a call sits out refused connections and says so once.
func TestPatience(t *testing.T) {
	f := clienttest.New(t)
	id := f.AddSandbox("ready")
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // refuses now
	c := New("http://"+addr, clienttest.Key)
	if _, err := c.GetSandbox(context.Background(), id); !Unreachable(err) {
		t.Fatalf("without patience: %v", err)
	}
	c.Patience = 30 * time.Second
	var told []string
	c.OnOutage = func(err error, _ time.Duration) {
		if err != nil {
			told = append(told, "down")
		} else {
			told = append(told, "up")
		}
	}
	time.AfterFunc(5*time.Second, func() {
		l, err := net.Listen("tcp", addr)
		if err != nil {
			t.Error(err)
			return
		}
		u, _ := url.Parse(f.URL)
		srv := &http.Server{Handler: httputil.NewSingleHostReverseProxy(u)}
		t.Cleanup(func() { srv.Close() })
		srv.Serve(l)
	})
	if _, err := c.GetSandbox(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if strings.Join(told, ",") != "down,up" {
		t.Fatalf("told %v", told)
	}
}

// "Still starting, retry in a few seconds" is for the client to do.
func TestPatienceWaitsForStart(t *testing.T) {
	c, f, _ := testClient(t)
	id := f.AddSandbox("ready")
	n := 0
	f.On("POST /api/v1/sandboxes/{id}/commands", func(w http.ResponseWriter, r *http.Request) {
		if n++; n < 9 {
			clienttest.Error(w, 409, "sandbox_starting", "The sandbox is still starting.")
			return
		}
		clienttest.OK(w, "command.started", map[string]any{"processId": 5})
	})
	c.Patience = time.Minute
	if st, err := c.StartCommand(context.Background(), id, CommandRequest{Command: "x"}); err != nil || st.ProcessID != 5 {
		t.Fatalf("%+v %v", st, err)
	}
}

// Only calls that are safe to repeat are repeated after they were sent.
func TestLostAnswerRepeats(t *testing.T) {
	c, f, _ := testClient(t)
	id := f.AddSandbox("ready")
	ctx := context.Background()
	f.DropNext("POST /api/v1/sandboxes/"+id+"/commands", 1)
	if _, err := c.Exec(ctx, id, CommandRequest{Command: "rm x"}); err == nil || f.Count("POST /api/v1/sandboxes/"+id+"/commands") != 1 {
		t.Fatalf("a plain exec must not be repeated: %v", err)
	}
	f.DropNext("DELETE /api/v1/sandboxes/", 1)
	if _, err := c.DeleteSandbox(ctx, id); err != nil {
		t.Fatalf("deleted, but the answer was lost: %v", err)
	}
	f.DropNext("PUT ", 1)
	id = f.AddSandbox("ready")
	if err := c.Upload(ctx, id, "/tmp/x", strings.NewReader("abc"), 0); err != nil || string(f.Files[id+":/tmp/x"]) != "abc" {
		t.Fatalf("upload: %v", err)
	}
}

// The first piece of an upload has a limit of its own, below Patience.
func TestUploadPatience(t *testing.T) {
	f := clienttest.New(t)
	c := New(f.URL, clienttest.Key)
	c.Patience = time.Minute
	f.On("PUT /api/v1/sandboxes/{id}/files/raw", func(w http.ResponseWriter, r *http.Request) {
		clienttest.ErrorDetails(w, 502, "sandbox_direct_failed", "offline", map[string]any{"message": "sandbox_restoring"})
	})
	start := time.Now()
	err := c.Upload(context.Background(), f.AddSandbox("ready"), "/tmp/x", strings.NewReader("abc"), time.Second)
	if d := time.Since(start); !IsCode(err, "sandbox_direct_failed") || d > 15*time.Second {
		t.Fatalf("%v after %s", err, d)
	}
}

// Before the command runs nothing is lost, so a start gives up long before
// Patience does, and says whether the command may have run.
func TestStartGivesUp(t *testing.T) {
	defer func(d time.Duration) { startWithin = d }(startWithin)
	startWithin = time.Second
	hang := func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	for name, c := range map[string]struct {
		post  http.HandlerFunc
		req   CommandRequest
		code  string
		stops int
	}{
		"node offline": {post: func(w http.ResponseWriter, r *http.Request) {
			clienttest.ErrorDetails(w, 502, "sandbox_direct_failed", "The node hosting this sandbox is offline; the call did not run.", map[string]any{"message": "sandbox_restoring"})
		}, code: "sandbox_direct_failed"},
		"silent":            {post: hang, code: "start_unknown", stops: 1},
		"silent, ends soon": {post: hang, req: CommandRequest{KillAfterSeconds: 20}, code: "start_unknown"},
		"its own limit": {post: func(w http.ResponseWriter, r *http.Request) {
			clienttest.Error(w, 409, "sandbox_starting", "The sandbox is still starting.")
		}, req: CommandRequest{StartWithin: 2 * time.Second}, code: "sandbox_starting"},
	} {
		t.Run(name, func(t *testing.T) {
			f := clienttest.New(t)
			cl := New(f.URL, clienttest.Key)
			cl.Patience = time.Minute
			id := f.AddSandbox("ready")
			f.On("POST /api/v1/sandboxes/{id}/commands", c.post)
			c.req.Command = "make"
			start := time.Now()
			_, err := cl.StartCommand(context.Background(), id, c.req)
			if d := time.Since(start); !IsCode(err, c.code) || d > 5*time.Second || f.Count("DELETE ") != c.stops {
				t.Fatalf("%v after %s, stopped %d times", err, d, f.Count("DELETE "))
			}
		})
	}
}
