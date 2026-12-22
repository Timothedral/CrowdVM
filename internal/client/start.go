package client

import (
	"cmp"
	"context"
	"net/url"
	"time"
)

// startRef marks a start key in place of a process id.
const startRef = "start-"

// startWithin is how long a start may take, whatever Client.Patience says:
// before the command runs nothing is lost by giving up. A little longer than
// the server's 60 s for a sandbox that boots, to get its answer (a var for the
// test).
var startWithin = 102 * time.Second

var errStartUnknown = &Error{Code: "start_unknown", Message: "the connection broke while the command was started; it is unknown whether it ran"}

// StartCommand starts req in the background, once: when the answer is lost it
// finds out whether the command started before it asks again, or fails with
// start_unknown when it cannot tell (always with a guest up to 0.1.4). An
// empty req.StartKey gets a random one.
func (c *Client) StartCommand(ctx context.Context, id string, req CommandRequest) (*CommandStarted, error) {
	req.Stream, req.Detached = false, true
	if req.StartKey == "" {
		req.StartKey = NewIdempotencyKey()
	}
	limit := cmp.Or(req.StartWithin, startWithin)
	sctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	r := post(p("sandboxes", id, "commands"), req)
	st, err := c.start(sctx, id, req.StartKey, r)
	if err == nil || sctx.Err() == nil {
		return st, err
	}
	// Given up while the start may still arrive. Without anybody to read it
	// the command should not run, unless it ends by itself anyway.
	if r.sentBefore && (ctx.Err() == context.Canceled || req.KillAfterSeconds == 0) {
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_, _ = c.StopStarted(kctx, id, req.StartKey)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if r.sentBefore {
		return nil, &Error{Code: errStartUnknown.Code, Message: "no answer to the start of the command within " + limit.String() + "; it is unknown whether it ran"}
	}
	return nil, err
}

func (c *Client) start(ctx context.Context, id, key string, r *Request) (*CommandStarted, error) {
	for {
		st, err := call[CommandStarted](ctx, c, r)
		if err == nil || ctx.Err() != nil || !r.sentBefore || !Unreachable(err) {
			return st, err
		}
		found, err := c.findStart(ctx, id, key)
		if err != nil && Unreachable(err) {
			err = errStartUnknown
		}
		if found != nil || err != nil {
			return found, err
		}
		r.sentBefore = false
		if err := c.doSleep(ctx, backoff(0)); err != nil {
			return nil, err
		}
	}
}

// findStart looks for the command of a start whose answer was lost. nil, nil:
// it did not start.
func (c *Client) findStart(ctx context.Context, id string, key string) (*CommandStarted, error) {
	q := url.Values{"tailBytes": {"1"}}
	st, err := call[CommandStarted](ctx, c, get(p("sandboxes", id, "commands", startRef+key), q))
	switch {
	case err == nil:
		return st, nil
	case IsCode(err, "start_not_found"):
		return nil, nil
	case !IsCode(err, "process_not_found"):
		return nil, err
	}
	// The guest is older than start keys. Its history does not tell our
	// command from the same one of somebody else.
	return nil, errStartUnknown
}
