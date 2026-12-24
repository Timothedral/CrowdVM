package mux

import (
	"net"
	"sync"
	"syscall"
	"time"
)

// Pacing keeps the queue of a slow link short. TCP fills whatever queue a link
// has, hundreds of milliseconds, and every small call waits behind it.
//
// Each TCP connection of the server to another machine gets two caps on the
// bytes on their way: the window it offers (to the server) and the kernel's
// send buffer (from the server). While the round trip stays within paceSlack
// of the shortest one, a cap that limits its connection grows. Above that the
// link's queue is filled, so what arrives now is this connection's share of the
// link, and the cap becomes that rate times the round trip wanted. So nothing
// needs to know the link's rate, nor which connections share it, and a
// connection whose link has no queue is not slowed down.
const (
	paceTick  = 50 * time.Millisecond
	paceSlack = 15 * time.Millisecond // the queue wanted; without one the link runs dry
	paceStart = 100e6 / 8             // bytes/s: the first cap is right for such a link
	paceFloor = 6 << 10
	paceMax   = 64 << 20 // as good as no cap
	paceBulk  = 125e3    // bytes/s; a direction below it carries small calls only

	// Every probeEvery ticks a connection with a queue shrinks its caps for
	// probeTicks, which takes its own share out of the queue. The round trip
	// left is the one to compare with from then on: it holds what is not ours,
	// such as traffic of others or a busy peer that answers late. Giving way to
	// that would only make us slower and slower.
	probeEvery = 100
	probeTicks = 4
)

// pacedDir is one direction of a connection.
type pacedDir struct {
	cap   int     // bytes on their way
	rate  float64 // bytes/s, mean of the last few ticks
	best  float64 // the highest rate lately
	total uint64  // the kernel's counter
}

// moved notes the kernel's counter dt after the last time.
func (d *pacedDir) moved(total uint64, dt time.Duration) {
	d.rate += (float64(total-d.total)/dt.Seconds() - d.rate) / 3
	d.best = max(d.best*(1-dt.Seconds()/50), d.rate)
	d.total = total
}

// probe is the cap that empties the queue for a moment.
func (d *pacedDir) probe(base time.Duration) int {
	return max(min(d.cap, int(d.rate*(base+paceSlack).Seconds()))/4, paceFloor/4)
}

// step sets the cap, for a direction that l bulk transfers use.
func (d *pacedDir) step(rtt, base time.Duration, l *pacedLink) {
	want := int(d.rate * (base + l.slack).Seconds())
	switch {
	case d.rate < paceBulk:
	case rtt > base+l.slack:
		// Until the shortest round trip is forgotten, traffic of others must
		// not take everything: together keep a quarter of the best rate.
		floor := max(int(d.best/4/float64(max(l.bulk, 1))*rtt.Seconds()), paceFloor)
		d.cap = max(min(d.cap, want), min(floor, d.cap*3/2))
	case d.rate*rtt.Seconds() > float64(d.cap)/2:
		d.cap = min(max(d.cap, min(want, d.cap*3/2)), paceMax)
	}
}

type pacedConn struct {
	raw     syscall.RawConn
	at      time.Time
	in, out pacedDir
	base    time.Duration // the round trip without our queue
	queued  bool          // there was a queue in this round
	probing bool
	full    uint64  // the kernel's counter of the time the send buffer was full
	sndbuf  int     // set last; 0: the kernel's
	fill    float64 // data in a full send buffer / its size, the rest is overhead
}

// pacedLink is one direction of all connections together. The round trip does
// not say in which direction the queue is. When both carry bulk data, one that
// is far below the best rate seen gets twice the slack, or it would give way
// to the queue of the other.
type pacedLink struct {
	rate  float64
	bulk  int // connections that carry bulk data
	slack time.Duration
}

func (l *pacedLink) add(d *pacedDir) {
	l.rate += d.rate
	if d.rate > paceBulk {
		l.bulk++
	}
}

var pacing struct {
	off     bool // NoPacing
	mu      sync.Mutex
	conns   map[*pacedConn]struct{}
	in, out pacedLink
	best    float64
	ticks   int
	status  PaceStatus
}

// PaceStatus is what pacing sees of the server's links.
type PaceStatus struct {
	Bulk                 int           // connections that carry bulk data
	Queued               int           // those of them whose link is full
	ToServer, FromServer float64       // bytes/s of all connections
	RTT, Shortest        time.Duration // of the connection with the longest queue
}

// Pacing returns the current state.
func Pacing() PaceStatus {
	pacing.mu.Lock()
	defer pacing.mu.Unlock()
	return pacing.status
}

// NoPacing turns pacing off, for connections made from then on. To be called
// before the first one.
func NoPacing() { pacing.off = true }

// Pace starts pacing c, unless it is not TCP or stays on this machine. It ends
// with the connection.
func Pace(c net.Conn) {
	t, ok := c.(*net.TCPConn)
	if !ok || pacing.off {
		return
	}
	local, remote := t.LocalAddr().(*net.TCPAddr), t.RemoteAddr().(*net.TCPAddr)
	if remote.IP.IsLoopback() || remote.IP.Equal(local.IP) {
		return
	}
	raw, err := t.SyscallConn()
	if err != nil {
		return
	}
	p := &pacedConn{raw: raw, at: time.Now()}
	i, ok := p.info()
	if !ok {
		return
	}
	p.start(i.rtt)
	p.apply(p.in.cap, p.out.cap)
	pacing.mu.Lock()
	defer pacing.mu.Unlock()
	if pacing.conns == nil {
		pacing.conns = map[*pacedConn]struct{}{}
		pacing.ticks = 2 * probeTicks // the first round needs no probe
		go func() {
			for range time.Tick(paceTick) {
				paceAll()
			}
		}()
	}
	pacing.conns[p] = struct{}{}
}

// start sets what holds until there is something to measure. rtt is that of the
// connection's handshake.
func (p *pacedConn) start(rtt time.Duration) {
	first := int(paceStart * (rtt + paceSlack).Seconds())
	p.in.cap, p.out.cap, p.base, p.fill = first, first, rtt, 0.6
}

func slackOf(l, other *pacedLink) time.Duration {
	if l.rate < pacing.best*0.85 && other.rate > pacing.best/4 {
		return 2 * paceSlack
	}
	return paceSlack
}

func paceAll() {
	pacing.mu.Lock()
	defer pacing.mu.Unlock()
	in, out := &pacing.in, &pacing.out
	pacing.best = max(pacing.best*(1-paceTick.Seconds()/30), in.rate, out.rate)
	in.slack, out.slack = slackOf(in, out), slackOf(out, in)
	var in2, out2 pacedLink
	var st PaceStatus
	now := time.Now()
	for p := range pacing.conns {
		i, ok := p.info()
		if !ok { // closed
			delete(pacing.conns, p)
			continue
		}
		if in, out := p.update(i, now.Sub(p.at), pacing.ticks%probeEvery); in > 0 {
			p.apply(in, out)
		}
		p.at = now
		in2.add(&p.in)
		out2.add(&p.out)
		st.add(p, i)
	}
	*in, *out = in2, out2
	st.ToServer, st.FromServer = in.rate, out.rate
	pacing.status = st
	pacing.ticks++
}

// update takes what the kernel says in tick n of a round and returns the caps to
// apply (0: leave them).
func (p *pacedConn) update(i pacedInfo, dt time.Duration, n int) (in, out int) {
	p.in.moved(i.received, dt)
	p.out.moved(i.acked, dt)
	if i.sndbufFull > p.full && p.sndbuf > 0 {
		p.fill += (min(max(float64(i.held)/float64(p.sndbuf), 0.3), 1) - p.fill) / 4
	}
	p.full = i.sndbufFull
	rtt := p.bulkRTT(i)
	switch {
	case rtt == 0:
		if p.probing {
			p.probing = false
			return p.in.cap, p.out.cap
		}
		return 0, 0
	case rtt < p.base:
		p.base = rtt
	case rtt > p.base+paceSlack/4: // all that share the queue must empty it
		p.queued = true
	}
	if n == 0 {
		p.probing, p.queued = p.queued, false
	}
	switch {
	case p.probing && n < probeTicks:
		return p.in.probe(p.base), p.out.probe(p.base)
	case p.probing && n == probeTicks:
		p.base = rtt
	case p.probing && n < 2*probeTicks: // the rates recover
	default:
		p.probing = false
		p.in.step(i.rcvRTT, p.base, &pacing.in)
		p.out.step(i.rtt, p.base, &pacing.out)
	}
	return p.in.cap, p.out.cap
}

// bulkRTT is the round trip of the direction that carries bulk data, of both
// the longer one, and 0 without any.
func (p *pacedConn) bulkRTT(i pacedInfo) (rtt time.Duration) {
	if p.in.rate > paceBulk {
		rtt = i.rcvRTT
	}
	if p.out.rate > paceBulk {
		rtt = max(rtt, i.rtt)
	}
	return rtt
}

func (st *PaceStatus) add(p *pacedConn, i pacedInfo) {
	rtt := p.bulkRTT(i)
	if rtt == 0 {
		return
	}
	st.Bulk++
	if rtt > p.base+paceSlack/2 {
		st.Queued++
	}
	if rtt-p.base >= st.RTT-st.Shortest {
		st.RTT, st.Shortest = rtt, p.base
	}
}

// pacedInfo is what the kernel knows of a connection. rtt comes from data that
// was sent, rcvRTT from data that was received.
type pacedInfo struct {
	received, acked uint64
	rtt, rcvRTT     time.Duration
	held            int    // bytes in the send buffer
	sndbufFull      uint64 // how long it was the limit
}

type pacedListener struct{ net.Listener }

func (l pacedListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		Pace(c)
	}
	return c, err
}
