package server

// Diagnostics: what the server, its network link, the nodes and the sandboxes
// did, one JSON object per line in <data dir>/diagnostics/<day>.jsonl, to find
// out later what is slow and what is worth improving. Every line has "t" and
// "type":
//
//	server    each minute: network card, link pacing, traffic by purpose, own use
//	node      each minute and node: booked and used CPU and memory, delay
//	sandbox   each minute and sandbox: what it got (the node's pressure.tsv)
//	boot      each start of a sandbox: its steps and how it ended
//	transfer  each snapshot or image a node sent or fetched
//
// Nothing here says what a sandbox does: no commands, paths, addresses or
// sandbox names. Sandboxes with monitoring off get no sandbox lines, and their
// boots and transfers no id.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/gz"
	"github.com/crowdvm/crowdvm/internal/mux"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

const (
	diagKeepDays  = 30
	diagMaxBytes  = 256 << 20 // of all days; the oldest go first
	diagPingEvery = 5         // seconds
	diagSamples   = 4096      // per minute and purpose
)

// diagMinute is how many seconds one server line covers (tests: fewer).
var diagMinute = 60

// diagFlow counts the traffic of one purpose since the last line.
type diagFlow struct {
	n, up, down, relayed atomic.Int64 // up: from nodes and sandboxes; relayed: crossed the link a second time
	mu                   sync.Mutex
	first                []float64 // ms until the answer began
}

func (f *diagFlow) answered(d time.Duration) {
	f.mu.Lock()
	if len(f.first) < diagSamples {
		f.first = append(f.first, float64(d.Microseconds())/1000)
	}
	f.mu.Unlock()
}

// Purposes of traffic.
const (
	flowExec = iota
	flowFiles
	flowCalls // all other calls to sandboxes
	flowTunnel
	flowWeb // public URLs
	flowEgress
	flowSnapshot
	flowImage
	flowDownload // installers and updates
	flowCount
)

var flowNames = [flowCount]string{"exec", "files", "calls", "tunnel", "web", "egress", "snapshot", "image", "download"}

type diag struct {
	dir   string // "": off
	flows [flowCount]diagFlow
	fmu   sync.Mutex // the files
	bad   bool       // the last write failed

	mu    sync.Mutex
	pings map[string][]float64 // by node, ms; -1: no answer
	boots map[string]*bootTrace
}

func newDiag(cfg Config) *diag {
	d := &diag{pings: map[string][]float64{}, boots: map[string]*bootTrace{}}
	if !cfg.NoDiagnostics {
		d.dir = filepath.Join(cfg.DataDir, "diagnostics")
	}
	return d
}

// ---------------------------------------------------------------------------
// The files
// ---------------------------------------------------------------------------

func diagLine(typ string, v map[string]any) []byte {
	b, err := json.Marshal(v)
	if err != nil || len(b) < 3 {
		return nil
	}
	return fmt.Appendf(nil, `{"t":%q,"type":%q,%s`+"\n", time.Now().UTC().Format(time.RFC3339), typ, b[1:])
}

func (s *Server) diagWrite(lines ...[]byte) {
	d := s.diag
	b := bytes.Join(lines, nil)
	if d.dir == "" || len(b) == 0 {
		return
	}
	d.fmu.Lock()
	defer d.fmu.Unlock()
	err := os.MkdirAll(d.dir, 0o700)
	if err == nil {
		var f *os.File
		if f, err = os.OpenFile(filepath.Join(d.dir, time.Now().UTC().Format(time.DateOnly)+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			_, err = f.Write(b)
			f.Close()
		}
	}
	if err != nil && !d.bad {
		s.Log.Warn("cannot write diagnostics", "err", err)
	}
	d.bad = err != nil
}

// days lists the files, oldest first.
func (d *diag) days() []string {
	l, _ := filepath.Glob(filepath.Join(d.dir, "????-??-??.jsonl"))
	slices.Sort(l)
	return l
}

func (d *diag) prune(now time.Time) {
	l := d.days()
	oldest := now.UTC().AddDate(0, 0, -diagKeepDays).Format(time.DateOnly) + ".jsonl"
	var sum int64
	for i := len(l) - 1; i >= 0; i-- {
		if st, err := os.Stat(l[i]); err == nil {
			sum += st.Size()
		}
		if i < len(l)-1 && (sum > diagMaxBytes || filepath.Base(l[i]) < oldest) {
			_ = os.Remove(l[i])
		}
	}
}

// handleAdminDiagnostics (GET /admin/diagnostics?since=24h) sends the lines
// since then as NDJSON.
func (s *Server) handleAdminDiagnostics(c *Ctx) error {
	if s.diag.dir == "" {
		return Err(409, "diagnostics_off", "This server records no diagnostics (--diagnostics=false).")
	}
	since := 24 * time.Hour
	if v := c.Query("since"); v != "" {
		var err error
		if n, ok := strings.CutSuffix(v, "d"); ok {
			var days int
			days, err = strconv.Atoi(n)
			since = time.Duration(days) * 24 * time.Hour
		} else {
			since, err = time.ParseDuration(v)
		}
		if err != nil || since <= 0 {
			return Err(400, "invalid_since", "since must be a duration such as 6h or 7d.")
		}
	}
	from := time.Now().UTC().Add(-since).Format(time.RFC3339)
	gz.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		for _, p := range s.diag.days() {
			if filepath.Base(p)[:10] >= from[:10] && r.Context().Err() == nil {
				copyDiag(w, p, from)
			}
		}
	})).ServeHTTP(c.W, c.R)
	return nil
}

// copyDiag writes the lines of the file from the time on.
func copyDiag(w io.Writer, path, from string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	bw := bufio.NewWriterSize(w, 64<<10)
	defer bw.Flush()
	const at = len(`{"t":"`)
	r := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := r.ReadBytes('\n')
		if err != nil { // a line cut by a crash or a full drive is left out
			return
		}
		if len(line) > at+len(from) && string(line[at:at+len(from)]) >= from {
			if _, err := bw.Write(line); err != nil {
				return
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Each minute
// ---------------------------------------------------------------------------

func (s *Server) diagLoop(ctx context.Context) {
	if s.diag.dir == "" {
		return
	}
	s.diag.prune(time.Now())
	var link linkMinute
	link.nic, link.nicOK = nicBytes()
	cpu, _ := selfUse()
	start, n := time.Now(), 0
	last := start
	every(ctx, time.Second, func() {
		now := time.Now()
		link.sample(now.Sub(last).Seconds())
		last = now
		n++
		if n%diagPingEvery == 0 {
			s.pingNodes()
		}
		if n%diagMinute != 0 {
			return
		}
		used, rss := selfUse()
		sec := now.Sub(start).Seconds()
		v := link.line(sec)
		v["traffic"] = s.diag.traffic()
		v["goroutines"] = runtime.NumGoroutine()
		if rss > 0 {
			v["cpuPct"], v["rssMiB"] = round1(100*(used-cpu)/sec), rss>>20
		}
		var waiting int
		_ = s.DB.QueryRow(`SELECT count(*) FROM sandboxes WHERE deleted_at IS NULL AND node_id IS NULL AND state IN ('provisioning','cloning')`).Scan(&waiting)
		v["waiting"] = waiting
		s.diagWrite(append([][]byte{diagLine("server", v)}, s.nodeLines()...)...)
		link = linkMinute{nic: link.nic, nicOK: link.nicOK}
		cpu, start = used, now
		s.diag.forget(now)
		if n%3600 == 0 {
			s.diag.prune(now)
		}
	})
}

// linkMinute is what one minute saw of the network.
type linkMinute struct {
	nic             [2]int64 // the cards' counters: in, out
	nicOK           bool
	nicSum          [2]int64
	nicPeak         [2]float64 // bytes/s
	busy, full      int        // seconds with bulk transfers, and with a full link
	paced           [2]float64 // sums of bytes/s
	rtt, rttNoQueue time.Duration
}

func (l *linkMinute) sample(sec float64) {
	if now, ok := nicBytes(); ok && l.nicOK && sec > 0 {
		for i := range now {
			if d := now[i] - l.nic[i]; d > 0 { // a card that went away takes its count along
				l.nicSum[i] += d
				l.nicPeak[i] = max(l.nicPeak[i], float64(d)/sec)
			}
		}
		l.nic = now
	} else if ok {
		l.nic, l.nicOK = now, true
	}
	st := mux.Pacing()
	if st.Bulk > 0 {
		l.busy++
	}
	if st.Queued > 0 {
		l.full++
	}
	l.paced[0] += st.ToServer
	l.paced[1] += st.FromServer
	if st.RTT > l.rtt {
		l.rtt, l.rttNoQueue = st.RTT, st.Shortest
	}
}

func (l *linkMinute) line(sec float64) map[string]any {
	v := map[string]any{"link": map[string]any{"busySec": l.busy, "fullSec": l.full,
		"toServerMbit": mbit(l.paced[0] / sec), "fromServerMbit": mbit(l.paced[1] / sec),
		"maxRoundTripMs": ms(l.rtt), "shortestRoundTripMs": ms(l.rttNoQueue)}}
	if l.nicOK { // also what other programs of this machine send
		v["nic"] = map[string]any{"inMbit": mbit(float64(l.nicSum[0]) / sec), "outMbit": mbit(float64(l.nicSum[1]) / sec),
			"inPeakMbit": mbit(l.nicPeak[0]), "outPeakMbit": mbit(l.nicPeak[1])}
	}
	return v
}

// traffic takes the counts of all purposes that had any.
func (d *diag) traffic() map[string]any {
	out := map[string]any{}
	for i := range d.flows {
		f := &d.flows[i]
		n, up, down, relayed := f.n.Swap(0), f.up.Swap(0), f.down.Swap(0), f.relayed.Swap(0)
		f.mu.Lock()
		first := f.first
		f.first = nil
		f.mu.Unlock()
		if n+up+down == 0 {
			continue
		}
		v := map[string]any{"n": n, "up": up, "down": down, "relayed": relayed}
		if len(first) > 0 {
			v["firstByteMs"] = spread(first)
		}
		out[flowNames[i]] = v
	}
	return out
}

// spread is {p50, p95, max}; it sorts v.
func spread(v []float64) map[string]any {
	slices.Sort(v)
	at := func(p float64) float64 { return round1(v[int(float64(len(v)-1)*p)]) }
	return map[string]any{"p50": at(0.5), "p95": at(0.95), "max": at(1)}
}

func round1(v float64) float64 { return float64(int64(v*10+0.5)) / 10 }

// pingNodes measures how long a small message takes to each node and back,
// next to whatever else is on the link.
func (s *Server) pingNodes() {
	for _, c := range s.nodes.online() {
		if !c.pinging.CompareAndSwap(false, true) {
			continue // still waits for the last one
		}
		go func() {
			defer c.pinging.Store(false)
			d, err := c.sess.Ping()
			v := float64(d.Microseconds()) / 1000
			if err != nil {
				v = -1
			}
			s.diag.mu.Lock()
			s.diag.pings[c.ID] = append(s.diag.pings[c.ID], v)
			s.diag.mu.Unlock()
		}()
	}
}

func (s *Server) nodeLines() (out [][]byte) {
	s.diag.mu.Lock()
	pings := s.diag.pings
	s.diag.pings = map[string][]float64{}
	s.diag.mu.Unlock()
	nodes, err := s.Nodes()
	if err != nil {
		return nil
	}
	for _, n := range nodes {
		c := s.nodes.get(n.ID)
		if c == nil {
			continue
		}
		booked, shared := s.reservedOn(n.ID), n.capacity(false)
		v := map[string]any{"node": n.ID, "name": n.Name, "version": n.Info.Version, "sandboxes": booked.VMs, "paused": n.Info.Paused,
			"vcpuBooked": booked.VCPU, "vcpuShared": shared.VCPU, "memBookedMiB": booked.MemoryMiB, "memSharedMiB": shared.MemoryMiB}
		c.mu.Lock()
		load, at, use := c.load.last, c.load.at, c.dbUsage
		c.mu.Unlock()
		v["diskUsedGiB"], v["diskLimitGiB"], v["diskFreeGiB"] = use.DiskUsedGiB, use.DiskLimitGiB, use.DiskFreeGiB
		if time.Since(at) < loadStale {
			v["load"] = load
		}
		ok := slices.DeleteFunc(slices.Clone(pings[n.ID]), func(x float64) bool { return x < 0 })
		if len(ok) > 0 {
			v["pingMs"] = spread(ok)
		}
		if lost := len(pings[n.ID]) - len(ok); lost > 0 {
			v["pingsLost"] = lost
		}
		out = append(out, diagLine("node", v))
	}
	return out
}

// diagSandboxes writes a node's pressure.tsv lines (with their header).
func (s *Server) diagSandboxes(nodeID, tsv string) {
	rows := strings.Split(strings.TrimSpace(tsv), "\n")
	if s.diag.dir == "" || len(rows) < 2 || len(tsv) > 1<<20 {
		return
	}
	cols := strings.Split(strings.TrimPrefix(rows[0], "#"), "\t")
	var out [][]byte
	for _, r := range rows[1:] {
		v, f := map[string]any{"node": nodeID}, strings.Split(r, "\t")
		var sb *Sandbox
		for i, c := range cols[:min(len(cols), len(f), 64)] {
			if c == "sandbox" {
				sb, _ = s.SandboxByID(f[i])
			} else if x, err := strconv.ParseFloat(f[i], 64); err == nil && x-x == 0 && c != "node" { // x-x: not infinite, not NaN
				v[c] = x
			}
		}
		if sb == nil || sb.NodeID != nodeID || !sb.Monitoring {
			continue
		}
		size, _ := api.SizeByName(sb.Size)
		v["sandbox"], v["mem_booked_MiB"] = sb.ID, size.MemoryMiB
		// What the sandbox says itself: the only CPU use known on a Windows node.
		var raw string
		var smp proto.GuestSample
		if s.DB.QueryRow(`SELECT data FROM process_samples WHERE sandbox_id=? AND sampled_at>? ORDER BY sampled_at DESC LIMIT 1`, sb.ID, store.Now()-120_000).Scan(&raw) == nil &&
			json.Unmarshal([]byte(raw), &smp) == nil {
			v["programs_MiB"] = smp.MemoryUsedBytes >> 20
			if v["cpus_used"] == nil {
				v["cpus_used"], v["vcpu"] = round2(smp.CPUUtilization*float64(size.VCPU)), size.VCPU
			}
		}
		out = append(out, diagLine("sandbox", v))
	}
	s.diagWrite(out...)
}

// ---------------------------------------------------------------------------
// Boots and transfers
// ---------------------------------------------------------------------------

// bootTrace is one start of a sandbox, from the request until it is usable.
type bootTrace struct {
	start, last time.Time
	kind, node  string
	tries       int
	steps       map[string]int64 // ms
}

func (t *bootTrace) step(name string) {
	now := time.Now()
	t.steps[name] += now.Sub(t.last).Milliseconds()
	t.last = now
}

// bootBegin: a node was picked. since is when the wait for one began (0: no wait).
func (d *diag) bootBegin(id, kind, node string, since int64) {
	d.mu.Lock()
	defer d.mu.Unlock()
	t := d.boots[id]
	if t != nil {
		if _, over := t.steps["node"]; over { // it was stopped as it started
			t = nil
		}
	}
	if t == nil {
		t = newBootTrace(kind, since)
		d.boots[id] = t
	}
	t.step("wait")
	t.node = node
	t.tries++
}

func newBootTrace(kind string, since int64) *bootTrace {
	at := time.Now()
	if since > 0 {
		at = time.UnixMilli(since)
	}
	return &bootTrace{start: at, last: at, kind: kind, steps: map[string]int64{}}
}

func (d *diag) bootStep(id, name string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t := d.boots[id]; t != nil {
		t.step(name)
	}
}

// bootEnd writes the line of the boot that runs, if any. msg is empty for a
// boot that worked.
func (s *Server) bootEnd(id, msg string) {
	d := s.diag
	d.mu.Lock()
	t := d.boots[id]
	delete(d.boots, id)
	d.mu.Unlock()
	if t == nil {
		return
	}
	last := "guest" // qemu, the kernel and the agent
	if _, up := t.steps["node"]; !up {
		last = "unfinished"
	}
	t.step(last)
	total := time.Since(t.start).Milliseconds()
	result, _, _ := strings.Cut(firstNonEmpty(msg, "ok"), ":")
	if len(result) > 40 || strings.Contains(result, " ") {
		result = "error" // text, not a code
	}
	v := map[string]any{"kind": t.kind, "node": t.node, "tries": t.tries, "ms": total, "steps": t.steps, "result": result}
	if sb, err := s.SandboxByID(id); err == nil {
		v["size"] = sb.Size
		if sb.Monitoring {
			v["sandbox"] = id
		}
	}
	s.diagWrite(diagLine("boot", v))
	if msg == "" {
		s.Log.Info("sandbox started", "sandbox", id, "node", t.node, "kind", t.kind, "ms", total, "steps", mustJSON(t.steps))
	}
}

// bootNeverPlaced: no node had room until the wait was over.
func (s *Server) bootNeverPlaced(sb *Sandbox, kind proto.BootKind, msg string) {
	d := s.diag
	d.mu.Lock()
	if d.boots[sb.ID] == nil {
		since := store.Now()
		if pb := pendingBootOf(sb); pb != nil {
			since = pb.Since
		}
		d.boots[sb.ID] = newBootTrace(string(kind), since)
	}
	d.mu.Unlock()
	s.bootEnd(sb.ID, msg)
}

// bootDrop: the boot was called off.
func (d *diag) bootDrop(id string) {
	d.mu.Lock()
	delete(d.boots, id)
	d.mu.Unlock()
}

// forget drops boots nobody will end, e.g. of sandboxes deleted as they started.
func (d *diag) forget(now time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, t := range d.boots {
		if now.Sub(t.last) > 3*time.Hour {
			delete(d.boots, id)
		}
	}
}

func (s *Server) diagTransfer(nodeID, sandboxID string, tp proto.TransferProgress) {
	v := map[string]any{"node": nodeID, "kind": tp.Kind, "direction": tp.Direction, "bytes": tp.Bytes, "ms": tp.Ms}
	if tp.PeerBytes > 0 {
		v["fromPeer"] = tp.PeerBytes
	}
	if tp.Error != "" {
		v["failed"] = true
	}
	if sb, err := s.SandboxByID(sandboxID); err == nil && sb.Monitoring {
		v["sandbox"] = sb.ID
	}
	s.diagWrite(diagLine("transfer", v))
}

// ---------------------------------------------------------------------------
// Counting traffic
// ---------------------------------------------------------------------------

// farClient reports whether the client is on another machine, so that what a
// sandbox sends it crosses the server's link twice.
func farClient(r *http.Request) bool {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() {
		return false
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr)
	return !ok || !ip.Equal(local.IP)
}

// flowOf is the purpose of a call to a sandbox.
func flowOf(rest string) int {
	first, _, _ := strings.Cut(rest, "/")
	switch first {
	case "commands":
		return flowExec
	case "files", "artifacts":
		return flowFiles
	}
	return flowCalls
}

// meter counts bytes of one purpose.
type meter struct {
	f   *diagFlow
	far bool
}

func (d *diag) meter(flow int, far bool) meter { return meter{&d.flows[flow], far} }

func (m meter) up(n int)   { m.f.up.Add(int64(n)); m.relay(n) }
func (m meter) down(n int) { m.f.down.Add(int64(n)); m.relay(n) }
func (m meter) relay(n int) {
	if m.far {
		m.f.relayed.Add(int64(n))
	}
}

// transport counts the calls that rt carries to a sandbox.
func (m meter) transport(rt http.RoundTripper) http.RoundTripper { return &meteredTransport{m, rt} }

type meteredTransport struct {
	m  meter
	rt http.RoundTripper
}

func (t *meteredTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	start := time.Now()
	t.m.f.n.Add(1)
	if r.Body != nil && r.Body != http.NoBody {
		r = r.Clone(r.Context())
		r.Body = &meteredBody{r.Body, t.m.down}
	}
	resp, err := t.rt.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	t.m.f.answered(time.Since(start))
	if rw, ok := resp.Body.(io.ReadWriteCloser); ok && resp.StatusCode == http.StatusSwitchingProtocols {
		resp.Body = &meteredStream{rw, t.m}
	} else {
		resp.Body = &meteredBody{resp.Body, t.m.up}
	}
	return resp, nil
}

type meteredBody struct {
	io.ReadCloser
	add func(int)
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.add(n)
	return n, err
}

// meteredStream is an upgraded connection to a sandbox.
type meteredStream struct {
	io.ReadWriteCloser
	m meter
}

func (s *meteredStream) Read(p []byte) (int, error) {
	n, err := s.ReadWriteCloser.Read(p)
	s.m.up(n)
	return n, err
}

func (s *meteredStream) Write(p []byte) (int, error) {
	n, err := s.ReadWriteCloser.Write(p)
	s.m.down(n)
	return n, err
}

// CloseWrite lets httputil.ReverseProxy end one direction only.
func (s *meteredStream) CloseWrite() error {
	if cw, ok := s.ReadWriteCloser.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

// conn counts a raw connection to a sandbox.
func (m meter) conn(c net.Conn) net.Conn {
	m.f.n.Add(1)
	return &meteredConn{c, m}
}

type meteredConn struct {
	net.Conn
	m meter
}

func (c *meteredConn) Unwrap() net.Conn  { return c.Conn } // for mux.Join
func (c *meteredConn) CloseWrite() error { return mux.CloseWrite(c.Conn) }

func (c *meteredConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.m.up(n)
	return n, err
}

func (c *meteredConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.m.down(n)
	return n, err
}

// writer counts an answer to a node or an installer.
func (m meter) writer(w http.ResponseWriter) http.ResponseWriter {
	m.f.n.Add(1)
	return &meteredWriter{w, m}
}

type meteredWriter struct {
	http.ResponseWriter
	m meter
}

func (w *meteredWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *meteredWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	w.m.down(n)
	return n, err
}
