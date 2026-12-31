package node

// GPUs that several sandboxes share until one needs a whole one. VFIO takes a
// GPU away from this machine, sharing needs it in this machine's own driver, and
// only root may move it. So `sudo crowdvm-node gpu setup` installs a small root
// helper once (cmd/crowdvm-node/gpu_linux.go). With it the node moves each GPU of
// gpu.passthrough when a VM asks for the other kind. Which sandbox gets which
// GPU is the server's decision (VMSpec.GPUCard). A GPU stays the way the last VM
// used it.

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// GPUHelper is run through sudo: `share ADDR`, `whole ADDR` or `status`.
const GPUHelper = "/usr/local/sbin/crowdvm-gpu"

const (
	gpuShare = "share" // in this machine's driver
	gpuWhole = "whole" // with VFIO
)

// gpuSwitchTime covers the helper's wait for a VM that just ended (10 s).
const gpuSwitchTime = 30 * time.Second

type gpuSwitch struct {
	host    gpuHost
	mu      sync.Mutex      // one move at a time
	checked map[string]bool // address -> looked at what it can be shared for
	busy    map[string]bool // address -> being checked, no VM may take it
}

func runGPUHelper(ctx context.Context, args ...string) (string, error) {
	c := exec.CommandContext(ctx, "sudo", append([]string{"-n", GPUHelper}, args...)...)
	c.WaitDelay = time.Second
	out, err := c.CombinedOutput()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		return "", errors.New(firstNonEmpty(lines[len(lines)-1], err.Error()))
	}
	return string(out), nil
}

// switches reports whether the helper is there and moves all of addrs.
func (h gpuHost) switches(ctx context.Context, addrs []string) bool {
	if h.helper == nil || h.goos != "linux" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := h.helper(ctx, "status")
	if err != nil {
		return false
	}
	return !slices.ContainsFunc(addrs, func(a string) bool { return !strings.Contains("\n"+out, "\n"+a+" ") })
}

func (g *gpuSwitch) move(ctx context.Context, addr, to string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, gpuSwitchTime)
	defer cancel()
	if _, err := g.host.helper(ctx, to, addr); err != nil {
		return fmt.Errorf("GPU %s: %w", addr, err)
	}
	return nil
}

// prepareGPU moves the GPU that takeGPULocked gave spec to where it needs it.
func (n *Node) prepareGPU(spec proto.VMSpec) error {
	if n.gpuSwitch == nil || spec.GPUCard == "" {
		return nil
	}
	to := gpuShare
	if spec.GPU {
		to = gpuWhole
	}
	err := n.gpuSwitch.move(n.ctx, spec.GPUCard, to)
	if err != nil {
		n.log.Warn("cannot hand out a GPU", "sandbox", spec.SandboxID, "for", to, "err", err)
	}
	return err
}

// retakeGPU gets r (its op held) its GPU back before a restart: another VM may
// have it since r failed, and this machine's driver since a reboot. undo gives it
// back.
func (n *Node) retakeGPU(r *vmRec) (undo func(), err error) {
	undo = func() {}
	spec := r.spec
	if !spec.GPU && spec.GPUCard == "" {
		return undo, nil
	}
	n.mu.Lock()
	if old := r.status.State; !active(old) {
		spec.GPUCard = firstNonEmpty(spec.GPUCard, gpuOf(spec))
		if err := n.takeGPULocked(&spec); err != nil {
			n.mu.Unlock()
			return undo, err
		}
		r.status.State = proto.VMStarting // counts as its user from now on
		undo = func() {
			n.mu.Lock()
			r.status.State = old
			n.mu.Unlock()
		}
	}
	n.mu.Unlock()
	if err := n.prepareGPU(spec); err != nil {
		undo()
		return func() {}, &capacityError{err.Error()}
	}
	return undo, nil
}

// gpuLoop offers each GPU once it has been moved both ways and shown what it
// can be shared for. One that a VM has to itself is looked at when it is free,
// and one that a program on this machine holds as soon as that lets go.
func (n *Node) gpuLoop(ctx context.Context) {
	said := map[string]string{}
	for {
		left := 0
		for _, addr := range n.config().GPU.Passthrough {
			err := n.checkSwitchGPU(ctx, addr)
			if err != nil && err != errGPUInUse && said[addr] != err.Error() {
				said[addr] = err.Error()
				n.log.Warn("GPU not offered yet", "err", err)
			}
			if err != nil {
				left++
			}
		}
		if left == 0 || !sleepCtx(ctx, 20*time.Second) {
			return
		}
	}
}

var errGPUInUse = errors.New("a VM has this GPU to itself")

func (n *Node) checkSwitchGPU(ctx context.Context, addr string) error {
	sw := n.gpuSwitch
	n.mu.Lock()
	if sw.checked[addr] {
		n.mu.Unlock()
		return nil
	}
	whole := slices.ContainsFunc(n.gpusInUseLocked(), func(a string) bool { return a == addr })
	shared := n.sharersLocked(addr) > 0
	sw.busy[addr] = true
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		delete(sw.busy, addr)
		n.mu.Unlock()
	}()
	if !whole && !shared {
		if err := sw.move(ctx, addr, gpuWhole); err != nil {
			return err
		}
	}
	var g proto.PassthroughGPU
	var err error
	if shared {
		g, err = sw.host.checkGPU(addr, false)
	} else {
		var all []proto.PassthroughGPU
		if all, err = sw.host.passthrough([]string{addr}, n.config().Capacity().MemoryMiB); err == nil {
			g = all[0]
		}
	}
	if err != nil {
		return err
	}
	if whole {
		n.offerGPU(g, false)
		return errGPUInUse
	}
	if err := sw.move(ctx, addr, gpuShare); err != nil {
		return err
	}
	if d, ok := n.drv.(interface {
		CardShare(ctx context.Context, addr string) (*proto.SharedGPU, error)
	}); ok && n.config().GPU.Share != "off" {
		if g.Shared, err = d.CardShare(ctx, addr); err != nil {
			n.log.Warn("this GPU goes to one sandbox at a time only", "gpu", addr, "err", err)
		} else {
			g.Shared.Model = g.Model
		}
	}
	n.offerGPU(g, true)
	n.log.Info("GPU ready", "gpu", addr, "model", g.Model, "shared", g.Shared != nil, "vulkan", g.Shared != nil && g.Shared.Vulkan)
	return nil
}

// gpusInUseLocked (n.mu held): the GPUs that VMs have to themselves.
func (n *Node) gpusInUseLocked() (out []string) {
	for _, r := range n.vms {
		if g := gpuOf(r.spec); g != "" && active(r.status.State) {
			out = append(out, g)
		}
	}
	return out
}

func (n *Node) offerGPU(g proto.PassthroughGPU, checked bool) {
	n.mu.Lock()
	gpus := slices.DeleteFunc(slices.Clone(n.gpus), func(o proto.PassthroughGPU) bool { return o.Address == g.Address })
	n.gpus = append(gpus, g)
	slices.SortFunc(n.gpus, func(a, b proto.PassthroughGPU) int { return strings.Compare(a.Address, b.Address) })
	n.gpuSwitch.checked[g.Address] = checked
	n.mu.Unlock()
	n.markInfoDirty()
}
