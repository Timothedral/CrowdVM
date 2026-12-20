package node

import (
	"bytes"
	"context"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// keepAwakeLoop holds a logind sleep inhibitor while this node hosts
// sandboxes, so the machine does not idle-suspend under them (field test: a
// laptop node went to sleep, and its sandbox had to move to another node,
// losing what changed since its last snapshot). Closing a laptop's lid still
// suspends: logind ignores inhibitors for the lid switch by default. Linux
// with systemd only; `crowdvm-node config set keep-awake false` turns it off.
func (n *Node) keepAwakeLoop(ctx context.Context) {
	if runtime.GOOS != "linux" || n.config().NoKeepAwake || sleepMasked(ctx) {
		return
	}
	bin, err := exec.LookPath("systemd-inhibit")
	if err != nil {
		return // no systemd: nothing to hold
	}
	var cmd *exec.Cmd
	var exited chan struct{}
	var stderr bytes.Buffer
	var retryAt time.Time
	held := false                // the inhibitor survived a tick and was announced
	failed, lastErr := false, "" // each failure is logged once, not every 10 minutes
	release := func() {
		if cmd == nil {
			return
		}
		_ = cmd.Process.Kill()
		<-exited
		cmd = nil
		if held {
			n.log.Info("no sandboxes here: the machine may sleep again")
		}
		held = false
	}
	defer release()
	t := time.NewTicker(awakeTick)
	defer t.Stop()
	for {
		// Checked before a new start, so a fresh inhibitor gets a tick to be refused.
		if cmd != nil {
			select {
			case <-exited: // refused (polkit) or killed from outside
				cmd, held, retryAt = nil, false, time.Now().Add(awakeRetry)
				msg := strings.TrimSpace(stderr.String())
				if failed && msg == lastErr {
					break
				}
				failed, lastErr = true, msg
				// Without a login session (a headless server) polkit refuses the
				// inhibitor: "Access denied" up to systemd 256 and from 258 on,
				// "Interactive authentication required" in 257.
				if m := strings.ToLower(msg); strings.Contains(m, "access denied") || strings.Contains(m, "interactive authentication") {
					n.log.Info("cannot keep the machine awake: logind refuses the sleep inhibitor. "+
						"Allow it with a polkit rule for org.freedesktop.login1.inhibit-block-sleep (takes effect within 10 minutes), "+
						"or on a machine that should never sleep run: sudo systemctl mask sleep.target", "err", msg)
				} else {
					n.log.Warn("cannot keep the machine awake: the sleep inhibitor ended", "err", msg)
				}
			default:
				if !held {
					n.log.Info("hosting sandboxes: keeping the machine awake (closing the lid still suspends)")
					held, failed = true, false
				}
			}
		}
		n.mu.Lock()
		hosting := len(n.vms) > 0
		n.mu.Unlock()
		switch {
		case hosting && cmd == nil && time.Now().After(retryAt):
			stderr.Reset()
			c := exec.Command(bin, "--what=sleep", "--mode=block", "--who=CrowdVM node",
				"--why=Hosting sandboxes for the CrowdVM pool (crowdvm-node config set keep-awake false allows sleep)", "sleep", "infinity")
			c.Stderr = &stderr
			dieWithNode(c)
			if err := c.Start(); err != nil {
				n.log.Warn("cannot keep the machine awake", "err", err)
				retryAt = time.Now().Add(awakeRetry)
				break
			}
			cmd, exited = c, make(chan struct{})
			go func(c *exec.Cmd, done chan struct{}) { _ = c.Wait(); close(done) }(c, exited)
		case !hosting:
			release()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

var awakeTick, awakeRetry = 10 * time.Second, 10 * time.Minute

// sleepMasked: the owner masked sleep.target, so no suspend or hibernate can
// start and there is nothing to hold.
func sleepMasked(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, _ := exec.CommandContext(ctx, "systemctl", "is-enabled", "sleep.target").Output()
	return strings.HasPrefix(strings.TrimSpace(string(out)), "masked")
}
