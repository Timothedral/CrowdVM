package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"fyne.io/systray"
	"github.com/godbus/dbus/v5"
	"github.com/spf13/cobra"
	"golang.org/x/sys/unix"

	"github.com/crowdvm/crowdvm/internal/node"
)

// The tray icon: how much of this machine sandboxes may use, one click away.
// It is a client of the daemon's local API like the other commands, and runs in
// the owner's desktop session, which the daemon does not.

const (
	trayPoll     = 2 * time.Second
	trayPatience = 10 * time.Second // with the daemon
)

var errTrayRuns = errors.New("the tray icon is already running")

func (g *globals) trayLock() string { return filepath.Join(g.dataDir, "tray.lock") }

func addTray(root *cobra.Command, g *globals) {
	var install, remove bool
	c := &cobra.Command{
		Use:   "tray",
		Short: "Control sharing from the Linux system tray",
		Long: `Use the Linux system tray to choose how much of this computer to share.
Full shares up to your configured limits. Half shares half the CPUs and RAM.
Off in 10 minutes warns users and gives them time to save work. Off now skips
the wait. Both move sandboxes to other computers. Files stay, but all processes
end. Sandboxes without snapshots are erased.

Without the icon, use crowdvm-node config set offer full|half|off|"off 10m".`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			switch {
			case install:
				return installTray(g)
			case remove:
				return removeTray(g)
			}
			return runTray(g)
		},
	}
	c.Flags().BoolVar(&install, "install", false, "show the icon now and at each login")
	c.Flags().BoolVar(&remove, "remove", false, "hide the icon and stop showing it at login")
	c.MarkFlagsMutuallyExclusive("install", "remove")
	root.AddCommand(c)
}

func runTray(g *globals) error {
	unlock, err := lockTray(g.trayLock())
	if err != nil {
		return err
	}
	defer unlock()
	ctx, cancel := signalCtx()
	defer cancel()
	bus, err := dbus.ConnectSessionBus() // the tray library would wait for one for ever
	if err != nil {
		return fmt.Errorf("no desktop session: %w", err)
	}
	defer bus.Close()
	go func() { <-bus.Context().Done(); cancel() }() // logged out
	exe, _ := os.Executable()
	built := modTime(exe)
	again := false
	systray.Run(func() {
		t := newTray(ctx, g)
		go func() {
			defer systray.Quit()
			for {
				t.refresh()
				select {
				case <-ctx.Done():
					return
				case <-t.now:
				case <-time.After(trayPoll):
				}
				if m := modTime(exe); !m.IsZero() && !m.Equal(built) {
					again = true // updated: go on as the new one
					return
				}
			}
		}()
	}, nil)
	if again {
		unlock()
		return syscall.Exec(exe, os.Args, os.Environ())
	}
	return nil
}

type tray struct {
	ctx                   context.Context
	g                     *globals
	now                   chan struct{} // refresh now
	info                  *systray.MenuItem
	full, half, soon, off *systray.MenuItem
	shown                 view
	clicked               atomic.Bool // the desktop may have moved the check mark itself
	leaving               bool        // sandboxes were still here at the last look
}

// trayGrace is how long "off soon" leaves the sandboxes.
const trayGrace = 10 * time.Minute

func newTray(ctx context.Context, g *globals) *tray {
	t := &tray{ctx: ctx, g: g, now: make(chan struct{}, 1)}
	systray.SetTitle("CrowdVM")
	t.info = systray.AddMenuItem("CrowdVM", "")
	t.info.Disable()
	systray.AddSeparator()
	pick := func(offer string) *systray.MenuItem {
		it := systray.AddMenuItemCheckbox("", "", false)
		go t.clicks(it, func() error { return t.set(offer) })
		return it
	}
	t.full = pick(node.OfferFull)
	t.half = pick(node.OfferHalf)
	t.soon = pick(node.OfferOff + " " + trayGrace.String())
	t.off = pick(node.OfferOff)
	systray.AddSeparator()
	go t.clicks(systray.AddMenuItem("Details…", ""), func() error {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		return exec.Command(exe, "--data-dir", g.dataDir, "open").Run()
	})
	return t
}

func (t *tray) clicks(it *systray.MenuItem, do func() error) {
	for {
		select {
		case <-t.ctx.Done():
			return
		case <-it.ClickedCh:
		}
		if err := do(); err != nil {
			notifyDesktop("CrowdVM action failed", err.Error())
		}
		t.clicked.Store(true)
		select {
		case t.now <- struct{}{}:
		default:
		}
	}
}

func (t *tray) set(offer string) error {
	cfg, err := t.g.config()
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]string{"key": "offer", "value": offer})
	ctx, cancel := context.WithTimeout(t.ctx, trayPatience)
	defer cancel()
	ran, err := daemonBody(ctx, cfg, "POST", "/api/config", string(body), nil)
	if err == nil && !ran {
		err = errors.New("the CrowdVM node is not running")
	}
	return err
}

func (t *tray) refresh() {
	var st *node.Status
	if cfg, err := t.g.config(); err == nil {
		var s node.Status
		ctx, cancel := context.WithTimeout(t.ctx, trayPatience)
		defer cancel()
		if ran, err := daemon(ctx, cfg, "GET", "/api/status", &s); ran && err == nil {
			st = &s
		}
	}
	if v := trayView(st, time.Now()); t.clicked.Swap(false) || v != t.shown { // an update closes an open menu on some desktops
		t.show(v, st != nil)
	}
	if st == nil {
		return
	}
	here := len(st.VMs) > 0
	if t.leaving && !here && st.Offer == node.OfferOff {
		notifyDesktop("Sharing is off", "No sandboxes are running on this computer.")
	}
	t.leaving = here && st.Offer == node.OfferOff
}

func (t *tray) show(v view, running bool) {
	if v.icon != t.shown.icon {
		systray.SetIcon(trayIcon(v.icon))
	}
	t.shown = v
	systray.SetTooltip("CrowdVM: " + v.info)
	t.info.SetTitle(v.info)
	for i, it := range []*systray.MenuItem{t.full, t.half, t.soon, t.off} {
		it.SetTitle(v.items[i])
		if v.checked == i {
			it.Check()
		} else {
			it.Uncheck()
		}
		if running {
			it.Enable()
		} else {
			it.Disable()
		}
	}
}

// view is what the tray shows.
type view struct {
	icon    string // full, half, leaving, off
	info    string
	items   [4]string // full, half, off soon, off now
	checked int       // of items; -1: none
}

func trayView(st *node.Status, now time.Time) view {
	v := view{icon: "off", checked: -1, info: "Node not running",
		items: [4]string{"Full", "Half", fmt.Sprintf("Off in %d minutes", int(trayGrace.Minutes())), "Off now"}}
	if st == nil {
		return v
	}
	size := func(div int) string {
		return fmt.Sprintf(" (%d CPUs, %d GB)", max(1, st.FullCapacity.VCPU/div), int(math.Round(float64(st.FullCapacity.MemoryMiB)/float64(div)/1024)))
	}
	v.items[0] += size(1)
	v.items[1] += size(2)
	n := len(st.VMs)
	running := fmt.Sprintf("%d sandboxes running", n)
	switch n {
	case 0:
		running = "No sandboxes running"
	case 1:
		running = "1 sandbox running"
	}
	v.info = running
	switch st.Offer {
	case node.OfferFull:
		v.icon, v.checked = "full", 0
	case node.OfferHalf:
		v.icon, v.checked = "half", 1
	case node.OfferOff:
		v.checked = 3
		switch {
		case n == 0:
			v.info = "Off"
		case st.LeaveAt != nil && st.LeaveAt.After(now):
			v.icon, v.checked = "leaving", 2
			v.info = "Off at " + st.LeaveAt.Local().Format("15:04") + " · " + running
		default:
			v.icon, v.info = "leaving", "Turning off · "+running
		}
		return v
	default:
		v.info = "Paused · " + running
		return v
	}
	switch {
	case !st.Connection.Connected:
		v.icon, v.info = "off", "Server disconnected"
	case st.Drained:
		v.icon, v.info = "off", "No new sandboxes (drained from dashboard)"
	case st.Pause.Paused:
		v.icon, v.info = "off", "Paused by schedule · "+running
	}
	return v
}

// trayIcon draws a disc that is as full as what is offered; its colors show on
// light and dark panels.
func trayIcon(kind string) []byte {
	const size, mid, r = 64, 31.5, 28.0
	col := map[string]color.NRGBA{"full": {46, 194, 126, 255}, "half": {46, 194, 126, 255}, "leaving": {245, 158, 11, 255}}[kind]
	if col.A == 0 {
		col = color.NRGBA{140, 140, 140, 255}
	}
	im := image.NewNRGBA(image.Rect(0, 0, size, size))
	for y := range size {
		for x := range size {
			d := math.Hypot(float64(x)-mid, float64(y)-mid)
			in := kind == "full" || d > r-8 || (kind == "half" || kind == "leaving") && y > size/2
			if a := math.Min(1, r+.5-d); a > 0 && in {
				c := col
				c.A = uint8(255 * a)
				im.SetNRGBA(x, y, c)
			}
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, im)
	return b.Bytes()
}

func notifyDesktop(title, text string) {
	c, err := dbus.SessionBus()
	if err != nil {
		return
	}
	c.Object("org.freedesktop.Notifications", "/org/freedesktop/Notifications").Go("org.freedesktop.Notifications.Notify", dbus.FlagNoReplyExpected, nil,
		"CrowdVM", uint32(0), "", title, text, []string{}, map[string]dbus.Variant{}, int32(-1))
}

func modTime(path string) time.Time {
	st, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// lockTray keeps it to one icon; the file names the process that has it.
// It is in the data dir, where no other user can put one.
func lockTray(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, errTrayRuns
	}
	_ = f.Truncate(0)
	fmt.Fprint(f, os.Getpid())
	return func() { f.Close() }, nil
}

func trayAutostart() (string, error) {
	dir, err := os.UserConfigDir()
	return filepath.Join(dir, "autostart", "crowdvm-tray.desktop"), err
}

func installTray(g *globals) error {
	path, err := trayAutostart()
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if strings.ContainsAny(exe+g.dataDir, "\"`$\\%\n") {
		return fmt.Errorf("cannot start %s at login because its path or data directory contains special characters", exe)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=CrowdVM
Comment=Choose how much of this computer sandboxes may use
Exec="%s" --data-dir "%s" tray
Icon=computer
NoDisplay=true
X-GNOME-Autostart-enabled=true
`, exe, g.dataDir)), 0o644); err != nil {
		return err
	}
	c := exec.Command(exe, "--data-dir", g.dataDir, "tray")
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return err
	}
	fmt.Println("Tray icon enabled now and at each login. To remove it, run crowdvm-node tray --remove")
	return nil
}

func removeTray(g *globals) error {
	path, err := trayAutostart()
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if unlock, err := lockTray(g.trayLock()); err == nil {
		unlock() // not running
	} else if b, rerr := os.ReadFile(g.trayLock()); rerr == nil && errors.Is(err, errTrayRuns) {
		var pid int
		if _, err := fmt.Sscan(string(b), &pid); err == nil && pid > 1 {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
	}
	fmt.Println("Tray icon removed. Sharing settings are unchanged.")
	return nil
}
