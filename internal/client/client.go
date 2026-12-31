// Package client is the Go client for the CrowdVM public API (/api/v1, which
// mirrors Boat's v1 API), the CLI auth endpoints and sandbox tunnels.
//
//	c := client.New("http://10.0.0.5:8420", "cvm_...")
//	sb, err := c.CreateSandbox(ctx, &client.CreateSandboxRequest{Type: "small"}, "")
//
// Every API failure is returned as *Error (code, status, retryable). Requests
// that fail with 429/502/503/504 are retried with backoff, honoring
// retryAfterSeconds / Retry-After. Non-idempotent POSTs are only retried when
// they did not run (429/503, a refused connection), or when they carry an
// Idempotency-Key. Client.Patience extends this through outages.
package client

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	mrand "math/rand/v2"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/crowdvm/crowdvm/internal/compat"
	"github.com/crowdvm/crowdvm/internal/gz"
)

// Version is sent in the User-Agent. The CLI sets it at build time.
var Version = "dev"

// Client talks to one CrowdVM server. The zero value is not usable; use New.
type Client struct {
	// BaseURL is the server root, e.g. "http://10.0.0.5:8420" (no /api/v1).
	BaseURL string
	// APIKey is sent as "Authorization: Bearer <key>" when set.
	APIKey string
	// Org, when set, is sent as X-CrowdVM-Org on every request and as the
	// "org" query parameter on endpoints that take one.
	Org string
	// HTTP is the underlying client. It must not have a global Timeout,
	// because streams (exec, attach, tunnels) are long-lived; use contexts.
	HTTP      *http.Client
	UserAgent string
	// MaxRetries is the number of retries after the first attempt (default 4).
	MaxRetries int
	// MaxRetryWait caps a single wait between retries (default 60s).
	MaxRetryWait time.Duration
	// Patience is how long a call goes on trying while nothing answers (a cut
	// link, a restarting server), beyond MaxRetries. 0: MaxRetries only.
	Patience time.Duration
	// OnOutage, when set, is told once when an outage lasts (err is what
	// calls fail with) and once when it is over (err is nil).
	OnOutage func(err error, d time.Duration)
	// OnNotice, when set, is told what the server says about the sandbox of a
	// call: its machine is being taken back.
	OnNotice func(compat.Notice)
	link     link
	packs    sync.Map // sandbox id -> whether its guest unpacks uploads
	// tunnelHTTP carries tunnels, which cannot be resumed.
	tunnelHTTP *http.Client
	// sleep is replaced in tests.
	sleep func(context.Context, time.Duration) error
}

// New returns a client for base, which may be the server root
// ("http://host:8420") or the API base ("http://host:8420/api/v1").
func New(base, apiKey string) *Client {
	return &Client{
		BaseURL:      NormalizeBase(base),
		APIKey:       apiKey,
		HTTP:         newHTTP(),
		tunnelHTTP:   &http.Client{},
		UserAgent:    "crowdvm-cli/" + Version,
		MaxRetries:   4,
		MaxRetryWait: 60 * time.Second,
	}
}

// NormalizeBase strips trailing slashes and a trailing /api/v1 and adds
// http:// when no scheme is given.
func NormalizeBase(base string) string {
	base = strings.TrimSpace(base)
	if base != "" && !strings.Contains(base, "://") {
		base = "http://" + base
	}
	base = strings.TrimRight(base, "/")
	base = strings.TrimSuffix(base, "/api/v1")
	return strings.TrimRight(base, "/")
}

// APIBase returns BaseURL + "/api/v1".
func (c *Client) APIBase() string { return c.BaseURL + "/api/v1" }

// Error is an API error (the {"ok":false,...} envelope), or a synthesized one
// for non-JSON failures.
type Error struct {
	Status     int            `json:"status"`
	Code       string         `json:"code"`
	Message    string         `json:"message"`
	RequestID  string         `json:"requestId,omitempty"`
	Details    map[string]any `json:"details,omitempty"`
	RetryAfter time.Duration  `json:"-"`
}

func (e *Error) Error() string {
	msg := e.Message
	if msg == "" {
		msg = http.StatusText(e.Status)
	}
	if e.Code == "" {
		return fmt.Sprintf("HTTP %d: %s", e.Status, msg)
	}
	return e.Code + ": " + msg
}

// Retryable reports whether repeating the same request later can succeed.
func (e *Error) Retryable() bool {
	if b, ok := e.Details["retryable"].(bool); ok {
		return b
	}
	switch e.Status {
	case 429, 502, 503, 504:
		return true
	}
	return e.Code == "sandbox_starting" || e.Code == "sandbox_restoring"
}

// AsError returns the *Error in err's chain.
func AsError(err error) (*Error, bool) {
	var e *Error
	ok := errors.As(err, &e)
	return e, ok
}

// IsCode reports whether err is an API error with one of the given codes.
func IsCode(err error, codes ...string) bool {
	e, ok := AsError(err)
	if !ok {
		return false
	}
	for _, c := range codes {
		if e.Code == c {
			return true
		}
	}
	return false
}

// IsStatus reports whether err is an API error with the given HTTP status.
func IsStatus(err error, status int) bool {
	e, ok := AsError(err)
	return ok && e.Status == status
}

// parseError decodes an error envelope from a non-2xx response body.
func parseError(resp *http.Response, body []byte) *Error {
	var env struct {
		Status    int    `json:"status"`
		Code      string `json:"code"`
		Message   string `json:"message"`
		RequestID string `json:"requestId"`
		Err       *struct {
			Code    string         `json:"code"`
			Message string         `json:"message"`
			Status  int            `json:"status"`
			Details map[string]any `json:"details"`
		} `json:"error"`
		RetryAfterSeconds *float64 `json:"retryAfterSeconds"`
	}
	e := &Error{Status: resp.StatusCode}
	if json.Unmarshal(body, &env) == nil {
		e.Code, e.Message, e.RequestID = env.Code, env.Message, env.RequestID
		if env.Err != nil {
			if e.Code == "" {
				e.Code = env.Err.Code
			}
			if e.Message == "" {
				e.Message = env.Err.Message
			}
			e.Details = env.Err.Details
		}
		if env.RetryAfterSeconds != nil {
			e.RetryAfter = secs(*env.RetryAfterSeconds)
		}
	} else if s := strings.TrimSpace(string(body)); s != "" && len(s) < 500 {
		e.Message = s
	}
	if e.Code == "" {
		e.Code = codeForStatus(resp.StatusCode)
	}
	if e.RequestID == "" {
		e.RequestID = resp.Header.Get("X-Request-Id")
	}
	if v, ok := e.Details["retryAfterSeconds"].(float64); ok && e.RetryAfter == 0 {
		e.RetryAfter = secs(v)
	}
	if e.RetryAfter == 0 {
		if s, err := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64); err == nil {
			e.RetryAfter = secs(s)
		}
	}
	return e
}

func secs(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

func codeForStatus(s int) string {
	switch s {
	case 400:
		return "bad_request"
	case 401:
		return "unauthorized"
	case 403:
		return "forbidden"
	case 404:
		return "not_found"
	case 409:
		return "conflict"
	case 429:
		return "rate_limited"
	case 503:
		return "unavailable"
	}
	return "http_" + strconv.Itoa(s)
}

// Request describes one API call for Client.Do.
type Request struct {
	Method string
	// Path is relative to the API base ("/sandboxes"), or to the server root
	// when RootPath is set.
	Path   string
	Query  url.Values
	Body   any // JSON-encoded unless it is a Blob, an io.Reader or []byte
	Header http.Header
	// IdempotencyKey makes the POST safe to retry after network errors.
	IdempotencyKey string
	// RootPath means Path is relative to the server root, not /api/v1.
	RootPath bool
	// NoRetry disables retries.
	NoRetry bool
	// Patience caps the client's for this call (0: no cap).
	Patience time.Duration
	// sentBefore: an attempt whose answer was lost may have taken effect.
	sentBefore bool
	reread     bool
	pack       bool // send a Blob as gzip
}

func (r *Request) idempotent() bool {
	switch r.Method {
	case "", http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete:
		return true
	}
	return r.IdempotencyKey != ""
}

// Do performs req and decodes a 2xx JSON body into out (if non-nil).
func (c *Client) Do(ctx context.Context, req *Request, out any) error {
	resp, err := c.send(ctx, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if w, ok := out.(io.Writer); ok {
		_, err = io.Copy(w, resp.Body)
		return err
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil && !errors.Is(err, io.EOF) {
		req.sentBefore = true
		if linkError(err) && req.idempotent() && !req.NoRetry && !req.reread && ctx.Err() == nil {
			req.reread = true // cut in the middle of the answer: ask again
			return c.Do(ctx, req, out)
		}
		return fmt.Errorf("decode %s %s: %w", req.Method, req.Path, err)
	}
	return nil
}

// Raw performs req and returns the 2xx response; the caller closes Body.
// Use it for byte streams and NDJSON.
func (c *Client) Raw(ctx context.Context, req *Request) (*http.Response, error) {
	return c.send(ctx, req)
}

// send runs the request with retries and returns a 2xx response or an error.
func (c *Client) send(ctx context.Context, req *Request) (*http.Response, error) {
	var body []byte
	var stream io.Reader
	var blob Blob
	ctype := ""
	switch b := req.Body.(type) {
	case nil:
	case []byte:
		body, ctype = b, "application/octet-stream"
	case Blob:
		blob, ctype = b, "application/octet-stream"
	case io.Reader:
		stream, ctype = b, "application/octet-stream"
	default:
		var err error
		if body, err = json.Marshal(b); err != nil {
			return nil, err
		}
		ctype = "application/json"
	}
	u := c.url(req)
	idempotent := req.idempotent()
	retries := c.MaxRetries
	if req.NoRetry || stream != nil {
		retries = 0
	}
	patience := c.Patience
	if req.Patience > 0 {
		patience = min(patience, req.Patience)
	}
	var down time.Time // since when nothing answers
	var last error     // of the attempt before; says more than "deadline exceeded"
	for attempt := 0; ; attempt++ {
		var rd io.Reader = stream
		if body != nil {
			rd = bytes.NewReader(body)
		} else if blob != nil {
			// A reader of its own per attempt: the transport may still read
			// the last one's body.
			rd = io.NewSectionReader(blob, 0, blob.Size())
			if req.pack {
				rd = packed(rd)
			}
		}
		var sent atomic.Bool
		tctx := httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { sent.Store(true) }})
		hr, err := http.NewRequestWithContext(tctx, orGET(req.Method), u, rd)
		if err != nil {
			return nil, err
		}
		if blob != nil && !req.pack {
			hr.ContentLength = blob.Size()
		}
		c.setHeaders(hr.Header)
		if ctype != "" {
			hr.Header.Set("Content-Type", ctype)
		}
		if req.IdempotencyKey != "" {
			hr.Header.Set("Idempotency-Key", req.IdempotencyKey)
		}
		for k, vs := range req.Header {
			hr.Header[k] = vs
		}
		resp, err := c.HTTP.Do(hr)
		var wait time.Duration
		var again, outage bool // may be sent again; and for as long as Patience lasts
		if err != nil {
			req.sentBefore = req.sentBefore || sent.Load()
			if ctx.Err() == context.DeadlineExceeded && last != nil {
				return nil, last
			} else if ctx.Err() != nil {
				return nil, err
			}
			outage = linkError(err) && (!noSuchHost(err) || c.wasReached())
			again = idempotent || outage && !sent.Load()
		} else {
			noteClientStatus(resp)
			if n, ok := compat.ParseNotice(resp.Header.Get(compat.NoticeHeader)); ok && c.OnNotice != nil {
				c.OnNotice(n)
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				c.linkUp()
				return resp, nil
			}
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			resp.Body.Close()
			apiErr := parseError(resp, b)
			outage = apiErr.gateway()
			switch {
			case apiErr.Code == "idempotency_in_progress":
				again, outage = true, true // the first attempt's answer was lost; it still runs
			case apiErr.Code == "sandbox_starting" && c.Patience > 0:
				again, outage = true, true // it did not run
			case resp.StatusCode == 429, resp.StatusCode == 503:
				// no_ready_machine answers failFast: the caller asked not to wait.
				again = apiErr.Code != "no_ready_machine"
			case outage:
				again = idempotent || apiErr.notRun()
			}
			req.sentBefore = req.sentBefore || apiErr.gateway() && !apiErr.notRun()
			err, wait = apiErr, apiErr.RetryAfter
		}
		if outage {
			c.linkDown(err)
			if down.IsZero() {
				down = time.Now()
			}
		} else {
			down = time.Time{}
		}
		patient := outage && patience > 0 && !req.NoRetry && stream == nil && time.Since(down) < patience
		if !again || attempt >= retries && !patient {
			return nil, err
		}
		if wait <= 0 {
			wait = backoff(attempt)
			if outage {
				wait = min(wait, outageRetry)
			}
		}
		if c.MaxRetryWait > 0 && wait > c.MaxRetryWait {
			wait = c.MaxRetryWait
		}
		last = err
		if err := c.doSleep(ctx, wait); err != nil {
			if err == context.DeadlineExceeded {
				err = last
			}
			return nil, err
		}
	}
}

// packed is r as gzip. The transport closes it, which ends the packing.
func packed(r io.Reader) io.Reader {
	pr, pw := io.Pipe()
	go func() {
		_, err := gz.Copy(pw, r)
		pw.CloseWithError(err)
	}()
	return pr
}

func orGET(m string) string {
	if m == "" {
		return http.MethodGet
	}
	return m
}

func backoff(attempt int) time.Duration {
	d := 500 * time.Millisecond << min(attempt, 5)
	if d > 10*time.Second {
		d = 10 * time.Second
	}
	return d/2 + time.Duration(mrand.Int64N(int64(d/2)+1))
}

func (c *Client) doSleep(ctx context.Context, d time.Duration) error {
	if c.sleep != nil {
		return c.sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) setHeaders(h http.Header) {
	if c.APIKey != "" {
		h.Set("Authorization", "Bearer "+c.APIKey)
	}
	if c.Org != "" {
		h.Set("X-CrowdVM-Org", c.Org)
	}
	if c.UserAgent != "" {
		h.Set("User-Agent", c.UserAgent)
	}
	h.Set("Accept", "application/json, application/x-ndjson")
	h.Set(compat.Header, strconv.Itoa(compat.APIGen))
}

func (c *Client) url(req *Request) string {
	base := c.APIBase()
	if req.RootPath {
		base = c.BaseURL
	}
	u := base + req.Path
	if len(req.Query) > 0 {
		u += "?" + req.Query.Encode()
	}
	return u
}

// NewIdempotencyKey returns a random key for Idempotency-Key headers.
func NewIdempotencyKey() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// orgQuery returns the "org" query for endpoints that take one.
func (c *Client) orgQuery(q url.Values) url.Values {
	if q == nil {
		q = url.Values{}
	}
	if c.Org != "" && q.Get("org") == "" {
		q.Set("org", c.Org)
	}
	return q
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

func p(parts ...string) string {
	var sb strings.Builder
	for _, s := range parts {
		sb.WriteByte('/')
		sb.WriteString(url.PathEscape(s))
	}
	return sb.String()
}

func get(path string, q url.Values) *Request { return &Request{Method: "GET", Path: path, Query: q} }
func post(path string, body any) *Request    { return &Request{Method: "POST", Path: path, Body: body} }
func put(path string, body any) *Request     { return &Request{Method: "PUT", Path: path, Body: body} }
func patch(path string, body any) *Request   { return &Request{Method: "PATCH", Path: path, Body: body} }
func del(path string, q url.Values) *Request {
	return &Request{Method: "DELETE", Path: path, Query: q}
}

// Object is an untyped JSON object, used for payloads with open shapes.
type Object = map[string]any

// call is a typed shorthand for Do.
func call[T any](ctx context.Context, c *Client, req *Request) (*T, error) {
	out := new(T)
	if err := c.Do(ctx, req, out); err != nil {
		return nil, err
	}
	return out, nil
}
