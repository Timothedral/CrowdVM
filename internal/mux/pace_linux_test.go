package mux

import (
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fakeLink is a link with a queue in each direction and connections that always
// have more to send.
type fakeLink struct {
	base            time.Duration
	mbitIn, mbitOut float64
	alienQueue      time.Duration // of traffic that is not the server's
	in, out         []*pacedConn
	total           map[*pacedConn]*pacedInfo
	caps            map[*pacedConn][2]int // in the kernel
	qIn, qOut       time.Duration
	tick            int
}

func newFakeLink(in, out int) *fakeLink {
	pacing.in, pacing.out, pacing.best = pacedLink{}, pacedLink{}, 0
	l := &fakeLink{base: 3 * time.Millisecond, mbitIn: 45, mbitOut: 45, total: map[*pacedConn]*pacedInfo{}, caps: map[*pacedConn][2]int{}}
	add := func(n int) (cs []*pacedConn) {
		for range n {
			p := &pacedConn{}
			p.start(l.base)
			l.total[p], l.caps[p] = &pacedInfo{}, [2]int{p.in.cap, p.out.cap}
			cs = append(cs, p)
		}
		return cs
	}
	l.in, l.out = add(in), add(out)
	return l
}

// run returns the mean use of each direction and the longest round trip.
func (l *fakeLink) run(d time.Duration) (useIn, useOut float64, longest time.Duration) {
	n := int(d / paceTick)
	// The bytes on their way fill the link for a round trip, the rest queues.
	dir := func(cs []*pacedConn, mbit float64, other time.Duration, capOf func(*pacedConn) int, add func(*pacedInfo, uint64)) (queue time.Duration, use float64) {
		sum, rate := 0, mbit*1e6/8
		for _, p := range cs {
			sum += capOf(p)
		}
		rtt := l.base + other + l.alienQueue
		queue = max(0, time.Duration(float64(sum)/rate*float64(time.Second))-rtt)
		for _, p := range cs {
			moved := float64(capOf(p)) * paceTick.Seconds() / (rtt + queue).Seconds()
			use += moved / (rate * paceTick.Seconds())
			add(l.total[p], uint64(moved))
		}
		return queue, use
	}
	for range n {
		var a, b float64
		l.qIn, a = dir(l.in, l.mbitIn, l.qOut, func(p *pacedConn) int { return l.caps[p][0] }, func(i *pacedInfo, m uint64) { i.received += m })
		l.qOut, b = dir(l.out, l.mbitOut, l.qIn, func(p *pacedConn) int { return l.caps[p][1] }, func(i *pacedInfo, m uint64) { i.acked += m })
		useIn, useOut = useIn+a/float64(n), useOut+b/float64(n)
		rtt := l.base + l.qIn + l.qOut + l.alienQueue
		longest = max(longest, rtt)
		var in, out pacedLink
		pacing.best = max(pacing.best, pacing.in.rate, pacing.out.rate)
		pacing.in.slack, pacing.out.slack = slackOf(&pacing.in, &pacing.out), slackOf(&pacing.out, &pacing.in)
		for p, i := range l.total {
			i.rtt, i.rcvRTT = rtt, rtt
			if in, out := p.update(*i, paceTick, l.tick%probeEvery); in > 0 {
				l.caps[p] = [2]int{in, out}
			}
			in.add(&p.in)
			out.add(&p.out)
		}
		pacing.in, pacing.out = in, out
		l.tick++
	}
	return useIn, useOut, longest
}

func TestPaceKeepsQueueShort(t *testing.T) {
	const wanted = 25 * time.Millisecond
	for _, n := range []int{1, 4, 8} {
		l := newFakeLink(n, 0)
		l.run(3 * time.Second)
		if use, _, rtt := l.run(20 * time.Second); use < 0.95 || rtt > wanted {
			t.Errorf("%d connections: %.0f%% used, round trip up to %v", n, use*100, rtt)
		}
		for _, mbit := range []float64{20, 50, 25} { // powerline
			l.mbitIn = mbit
			l.run(2 * time.Second)
			if use, _, rtt := l.run(4 * time.Second); use < 0.9 || rtt > wanted {
				t.Errorf("%d connections, now %v Mbit/s: %.0f%% used, round trip up to %v", n, mbit, use*100, rtt)
			}
		}
	}
}

func TestPaceBothDirections(t *testing.T) {
	l := newFakeLink(4, 0)
	l.run(3 * time.Second)
	add := newFakeLink(0, 1) // joins late, with little of its own to show
	pacing.best = 45e6 / 8
	for p, i := range add.total {
		p.out.cap = paceFloor
		l.out, l.total[p], l.caps[p] = append(l.out, p), i, [2]int{p.in.cap, p.out.cap}
	}
	l.run(5 * time.Second)
	in, out, rtt := l.run(20 * time.Second)
	if in < 0.8 || out < 0.8 || rtt > 45*time.Millisecond {
		t.Errorf("%.0f%% to and %.0f%% from the server used, round trip up to %v", in*100, out*100, rtt)
	}
}

// A queue that others fill, or a peer that answers late, does not starve us:
// first the floor holds, then the long round trip is the new normal.
func TestPaceNextToOthers(t *testing.T) {
	l := newFakeLink(1, 0)
	l.run(3 * time.Second)
	l.alienQueue = 200 * time.Millisecond
	l.run(2 * time.Second)
	if use, _, _ := l.run(8 * time.Second); use < 0.15 {
		t.Errorf("at first: %.0f%% used", use*100)
	}
	l.run(20 * time.Second)
	if use, _, _ := l.run(10 * time.Second); use < 0.8 {
		t.Errorf("then: %.0f%% used", use*100)
	}
}

// Small calls leave the caps alone: the next transfer starts as fast as ever.
func TestPaceLeavesSmallCalls(t *testing.T) {
	var p pacedConn
	p.start(time.Millisecond)
	first := p.in.cap
	var i pacedInfo
	for n := range 3 * probeEvery {
		i = pacedInfo{received: i.received + 500, acked: i.acked + 500, rtt: 300 * time.Millisecond, rcvRTT: 300 * time.Millisecond}
		if in, _ := p.update(i, paceTick, n%probeEvery); in != 0 {
			t.Fatal("applied a cap")
		}
	}
	if p.in.cap != first || p.out.cap != first {
		t.Errorf("caps %d and %d", p.in.cap, p.out.cap)
	}
}

// A full send buffer shows how much of it is data.
func TestPaceSendBufferFill(t *testing.T) {
	p := &pacedConn{sndbuf: 100_000, fill: 1}
	var i pacedInfo
	for range 40 {
		i.held, i.sndbufFull = 60_000, i.sndbufFull+1
		p.update(i, paceTick, 0)
	}
	if p.fill < 0.59 || p.fill > 0.61 {
		t.Errorf("fill %.2f, want 0.60", p.fill)
	}
	i.held = 5000 // not full: says nothing
	if p.update(i, paceTick, 0); p.fill < 0.59 {
		t.Errorf("fill %.2f after a buffer that was not full", p.fill)
	}
}

// The caps reach the kernel, and connections on this machine have none.
func TestPaceSockets(t *testing.T) {
	l, err := Listen(t.Context(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go net.Dial("tcp", l.Addr().String())
	c, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	pacing.mu.Lock()
	n := len(pacing.conns)
	pacing.mu.Unlock()
	if n != 0 {
		t.Error("a local connection is paced")
	}
	raw, _ := c.(*net.TCPConn).SyscallConn()
	p := &pacedConn{raw: raw, fill: 0.5}
	if !p.apply(90<<10, 60<<10) {
		t.Fatal("apply")
	}
	raw.Control(func(fd uintptr) {
		if v, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_WINDOW_CLAMP); err != nil || v != 90<<10 {
			t.Errorf("TCP_WINDOW_CLAMP %d, %v", v, err)
		}
		if v, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_SNDBUF); err != nil || v != 120<<10 {
			t.Errorf("SO_SNDBUF %d, %v", v, err)
		}
	})
	// A larger cap gives the send buffer back to the kernel's tuning.
	p.apply(90<<10, 1<<20)
	raw.Control(func(fd uintptr) {
		if v, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_BUF_LOCK); err != nil || v != 0 {
			t.Errorf("SO_BUF_LOCK %d, %v", v, err)
		}
	})
	if _, ok := p.info(); !ok {
		t.Error("no info of an open connection")
	}
	c.Close()
	if _, ok := p.info(); ok || p.apply(1, 1) {
		t.Error("a closed connection stays")
	}
}
