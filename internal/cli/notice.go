package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
	"github.com/crowdvm/crowdvm/internal/compat"
)

// lookEvery is how often a command that waits looks whether its sandbox has
// to move (a var so tests can shorten it).
var lookEvery = 30 * time.Second

// errMoves ends a wait early: the sandbox has to move and whoever waits should
// know it now, while there is time to act.
var errMoves = errors.New("the sandbox moves to another machine")

// errTakenBack: the sandbox of `run` ended with the time of its machine.
var errTakenBack = errors.New("the owner took the machine back and your command stopped. Run the same command again")

// onNotice says once per command, on stderr and also with --json, that the
// sandbox's machine is taken back or its GPU is needed. Agents read the output of what they run;
// they never looked at `crowdvm notices`.
func (a *App) onNotice(n compat.Notice) {
	a.noticeMu.Lock()
	defer a.noticeMu.Unlock()
	if a.noticed == n {
		return
	}
	a.noticed = n
	fmt.Fprintln(a.Err, noticeText(n, time.Now()))
}

func (a *App) moves() bool {
	a.noticeMu.Lock()
	defer a.noticeMu.Unlock()
	return a.noticed.Kind == compat.NoticeMoving
}

func noticeText(n compat.Notice, now time.Time) string {
	switch {
	case n.Kind == compat.NoticeWanted:
		return fmt.Sprintf("crowdvm: Another sandbox has waited since %s for the whole GPU that %s holds. Nobody else can use this GPU until you delete the sandbox. Delete it as soon as you are done: crowdvm rm %s. To render only, use --gpu.",
			n.At.Local().Format("15:04"), n.ID, n.ID)
	case n.Kind == compat.NoticeMoved && n.GPU:
		return fmt.Sprintf("crowdvm: Sandbox %s moved to another shared GPU at %s because another sandbox needed the whole one. Your files are safe. All processes ended. Restart any jobs you still need.",
			n.ID, n.At.Local().Format("15:04"))
	case n.Kind == compat.NoticeMoved:
		return fmt.Sprintf("crowdvm: Sandbox %s moved to another machine at %s because the owner took the old machine back. Your files are safe. All processes ended. Restart any jobs you still need.",
			n.ID, n.At.Local().Format("15:04"))
	}
	when := "now"
	if left := n.At.Sub(now); left > 0 {
		when = fmt.Sprintf("at %s (in %s)", n.At.Local().Format("15:04"), shortDur(left.Round(time.Second)))
	}
	if n.GPU {
		return fmt.Sprintf("crowdvm: WARNING: Sandbox %s stops %s because another sandbox needs its GPU whole. It starts again on another shared GPU as soon as one has room. Files stay. All processes end. "+
			"Finish or save your work before that.", n.ID, when)
	}
	if n.Lost {
		return fmt.Sprintf("crowdvm: WARNING: Sandbox %s will be ERASED %s when the owner takes the machine back. Snapshots are off. All files and processes will be lost. Copy out what you need now. Start long jobs in a new sandbox.", n.ID, when)
	}
	if n.Pinned {
		return fmt.Sprintf("crowdvm: WARNING: Sandbox %s stops %s when the owner takes the machine back, and stays stopped: it was created for this machine only (--node). Files stay. All processes end. "+
			"Finish or save your work before that. Go on in a new sandbox.", n.ID, when)
	}
	return fmt.Sprintf("crowdvm: WARNING: Sandbox %s moves to another machine %s when the owner takes this one back. Files stay. All processes end. "+
		"Finish or save your work before the move. To move now, run crowdvm stop %s && crowdvm resume %s", n.ID, when, n.ID, n.ID)
}

// look asks for the sandbox now and then, so that a notice that came up since
// the command started is not missed; the answer brings it (onNotice).
func (f *follower) look(ctx context.Context) error {
	if !f.a.moves() && time.Since(f.looked) >= lookEvery {
		f.looked = time.Now()
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_ = f.c.Do(ctx, &client.Request{Path: "/sandboxes/" + f.id, NoRetry: true}, nil)
	}
	if f.wake && !f.knew && f.a.moves() {
		return errMoves
	}
	return nil
}

func takenBack(c *client.Client, id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sb, err := c.GetSandbox(ctx, id)
	return err == nil && sb.LostToOwner
}
