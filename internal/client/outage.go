package client

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// An outage is a time in which calls get no answer from the server or from
// the sandbox behind it: a cut link, a restarting server, this computer just
// back from sleep. A client with Patience sits it out.

// outageTold: an outage this long is worth a message.
const outageTold = 3 * time.Second

// outageRetry caps the wait between attempts during an outage, so work goes
// on soon after it ends.
const outageRetry = 3 * time.Second

// link follows whether the server answers, across the client's calls.
type link struct {
	mu      sync.Mutex
	reached bool // it answered at least once
	since   time.Time
	told    bool
}

func (c *Client) linkDown(err error) {
	c.link.mu.Lock()
	defer c.link.mu.Unlock()
	if c.link.since.IsZero() {
		c.link.since = time.Now()
	}
	if d := time.Since(c.link.since); !c.link.told && d >= outageTold && c.OnOutage != nil {
		c.link.told = true
		c.OnOutage(err, d)
	}
}

func (c *Client) linkUp() {
	c.link.mu.Lock()
	defer c.link.mu.Unlock()
	if c.link.told && c.OnOutage != nil {
		c.OnOutage(nil, time.Since(c.link.since))
	}
	c.link.reached, c.link.told, c.link.since = true, false, time.Time{}
}

func (c *Client) wasReached() bool {
	c.link.mu.Lock()
	defer c.link.mu.Unlock()
	return c.link.reached
}

// newHTTP returns the HTTP client of API calls. A peer that vanished without
// a word (sleep, a pulled cable) is noticed after about 30 s instead of the
// kernel's 15 minutes. Every call here can be repeated or resumed; tunnels
// cannot and use a client without this limit.
func newHTTP() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	d := &net.Dialer{Timeout: 10 * time.Second, Control: limitUnacked,
		KeepAliveConfig: net.KeepAliveConfig{Enable: true, Idle: 15 * time.Second, Interval: 5 * time.Second, Count: 3}}
	t.DialContext = d.DialContext
	return &http.Client{Transport: t}
}

// linkError reports a failure of the connection, which a later attempt may
// not see. A wrong URL, a bad certificate and a cancelled call are none.
func linkError(err error) bool {
	var ue *url.Error
	if err == nil || errors.Is(err, context.Canceled) || err == context.DeadlineExceeded ||
		errors.As(err, &ue) && ue.Err == context.DeadlineExceeded { // not errors.Is: a dial timeout claims to be one
		return false
	}
	var cert *tls.CertificateVerificationError
	var rec tls.RecordHeaderError
	if errors.As(err, &cert) || errors.As(err, &rec) {
		return false
	}
	var oe *net.OpError
	var de *net.DNSError
	if errors.As(err, &oe) || errors.As(err, &de) || isEOF(err) {
		return true
	}
	// What net/http has no type for.
	return errors.As(err, &ue) && (ue.Timeout() ||
		containsAny(ue.Err.Error(), "closed idle connection", "connection lost", "GOAWAY", "connection broken"))
}

// noSuchHost: a name that does not exist. Laptops say so too while they have
// no network, so it only counts as final before the first answer.
func noSuchHost(err error) bool {
	var de *net.DNSError
	return errors.As(err, &de) && de.IsNotFound
}

// Unreachable reports whether err means that no answer came from the server
// or the sandbox behind it. It says nothing about work already started there.
func Unreachable(err error) bool {
	if e, ok := AsError(err); ok {
		return e.gateway()
	}
	return linkError(err)
}

// gateway: the answer came from something in front of the sandbox which could
// not reach it.
func (e *Error) gateway() bool {
	return e.Status == 502 || e.Status == 504 || e.Status == 503 && (e.Code == "unavailable" || e.Code == "http_503")
}

// notRun: the server says that it did not pass the call on.
func (e *Error) notRun() bool {
	m, _ := e.Details["message"].(string)
	return m == "sandbox_restoring"
}

// Blob is content that can be sent again from its start.
type Blob interface {
	io.ReaderAt
	Size() int64
}
