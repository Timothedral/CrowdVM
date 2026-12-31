package qemu

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// gpuShare is a GPU that sandboxes (VMSpec.SharedGPU) use next to the host's
// screen: a virtio-gpu whose OpenGL (virgl) and, on Linux, Vulkan (Venus)
// calls run in the host's own driver.
type gpuShare struct {
	node   string // DRM render node (Linux)
	vulkan bool
	hide   []string // device files of other GPUs, see hideDevices
}

// SharedGPU: the GPU sandboxes may share (proto.NodeInfo.SharedGPU), nil if none.
func (d *Driver) SharedGPU() *proto.SharedGPU {
	if g := d.sharedGPU(); g != nil {
		return &proto.SharedGPU{Vulkan: g.vulkan}
	}
	return nil
}

// sharedGPU waits a moment for the first look at the GPU after a start.
func (d *Driver) sharedGPU() *gpuShare {
	if d.gpuSeen != nil {
		select {
		case <-d.gpuSeen:
		case <-time.After(5 * time.Second):
		}
	}
	return d.gpu.Load()
}

// CardShare is what sandboxes get from the GPU at PCI address addr when they
// share it. It must be in this machine's driver.
func (d *Driver) CardShare(ctx context.Context, addr string) (*proto.SharedGPU, error) {
	node, err := renderNode(addr)
	if err != nil {
		return nil, err
	}
	g, err := findShare(ctx, d.qemu, []string{node}, true)
	if err != nil {
		return nil, err
	}
	return &proto.SharedGPU{Vulkan: g.vulkan}, nil
}

// gpuFor returns the shared GPU for a sandbox that asked for mode want ("" none),
// on the GPU at address card if set. It never gives less than asked, also on a
// reboot after the GPU changed.
func (d *Driver) gpuFor(want, card string) (*gpuShare, error) {
	if want == "" {
		return nil, nil
	}
	if card != "" {
		node, err := renderNode(card)
		if err != nil {
			return nil, fmt.Errorf("qemu: %w", err)
		}
		return &gpuShare{node: node, vulkan: want == "vulkan", hide: otherGPUs(node)}, nil
	}
	g := d.sharedGPU()
	switch {
	case g == nil:
		return nil, errors.New("qemu: this node shares no GPU")
	case want == "vulkan" && !g.vulkan:
		return nil, errors.New("qemu: this node shares its GPU for OpenGL only")
	}
	return &gpuShare{node: g.node, vulkan: want == "vulkan", hide: g.hide}, nil
}

// watchGPU looks for a GPU to share, twice more if there is none: at boot the
// node can be up before the graphics driver.
func (d *Driver) watchGPU(qemuBin, want string) {
	if want == "off" {
		close(d.gpuSeen)
		return
	}
	for i, wait := range []time.Duration{0, time.Minute, 5 * time.Minute} {
		select {
		case <-d.ctx.Done():
			return
		case <-time.After(wait):
		}
		g, err := findShare(d.ctx, qemuBin, d.shareNodes(want), len(d.opt.GPUCards) > 0)
		if d.ctx.Err() != nil {
			return
		}
		if g != nil {
			d.gpu.Store(g)
			d.opt.Logf("qemu: sandboxes can share this machine's GPU (Vulkan: %v)", g.vulkan)
		} else if err != nil && i == 0 {
			d.opt.Logf("qemu: sandboxes cannot share this machine's GPU: %v", err)
		}
		if i == 0 {
			close(d.gpuSeen)
		}
		if err == nil {
			return
		}
	}
}

func (g *gpuShare) display() string {
	if g.node == "" {
		// Windows: SDL uses the card's own OpenGL driver. egl-headless works too, but
		// goes through Direct3D and leaves the guest OpenGL 2.1.
		return "sdl,gl=on"
	}
	return "egl-headless,rendernode=" + strings.ReplaceAll(g.node, ",", ",,")
}

func (g *gpuShare) device() string {
	if !g.vulkan {
		return "virtio-gpu-gl-pci"
	}
	return "virtio-gpu-gl-pci,venus=on,blob=on,hostmem=4G"
}

// shareNodes lists the render nodes to share from (Linux): want or all, but not
// those of Options.GPUCards, which come and go.
func (d *Driver) shareNodes(want string) []string {
	nodes := []string{want}
	if want == "" {
		nodes, _ = filepath.Glob("/dev/dri/renderD*")
	}
	slices.Sort(nodes)
	return slices.DeleteFunc(nodes, func(n string) bool {
		return slices.ContainsFunc(d.opt.GPUCards, func(a string) bool { c, err := renderNode(a); return err == nil && c == n })
	})
}

// findShare returns the first GPU of nodes to share, or why there is none. It
// starts QEMU with it once: only that shows that the driver works. alone: it must
// not touch other GPUs.
func findShare(ctx context.Context, qemuBin string, nodes []string, alone bool) (*gpuShare, error) {
	if err := canShareGPU(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	g := &gpuShare{}
	help, _ := exec.CommandContext(ctx, qemuBin, "-device", "virtio-gpu-gl-pci,help").Output()
	if len(help) == 0 {
		return nil, errors.New("this QEMU has no virtio-gpu-gl-pci")
	}
	if runtime.GOOS == "linux" {
		if len(nodes) == 0 {
			return nil, errors.New("no GPU driver with a render node (/dev/dri/renderD*)")
		}
		g.node = nodes[0]
		g.vulkan = strings.Contains(string(help), "venus=") && renderServer() && hostVulkan(g.node)
		if alone {
			g.hide = otherGPUs(g.node)
		}
	}
	c := exec.CommandContext(ctx, qemuBin, "-nodefaults", "-no-user-config", "-machine", "q35", "-accel", "tcg", "-m", "64", "-S",
		"-display", g.display(), "-device", "virtio-gpu-gl-pci", "-qmp", "stdio")
	if err := hideDevices(c, g.hide); err != nil {
		return nil, err
	}
	in, err := c.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := c.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var log bytes.Buffer
	c.Stderr = &log
	if err := c.Start(); err != nil {
		return nil, err
	}
	_, _ = io.WriteString(in, `{"execute":"qmp_capabilities"}`+"\n")
	ok := false // it answers commands once display and device work
	for sc := bufio.NewScanner(out); !ok && sc.Scan(); {
		ok = strings.HasPrefix(sc.Text(), `{"return"`)
	}
	_ = c.Process.Kill()
	_ = c.Wait()
	if !ok {
		lines := strings.Split(strings.TrimSpace(log.String()), "\n")
		return nil, fmt.Errorf("qemu ended: %s", lines[len(lines)-1])
	}
	return g, nil
}

// renderServer: virglrenderer's helper that runs the guest's Vulkan calls.
func renderServer() bool {
	for _, p := range []string{os.Getenv("RENDER_SERVER_EXEC_PATH"), "/usr/lib/virgl_render_server", "/usr/libexec/virgl_render_server"} {
		if _, err := exec.LookPath(p); p != "" && err == nil {
			return true
		}
	}
	return false
}

// hostVulkan: the kernel driver behind render node has a Vulkan driver installed.
func hostVulkan(node string) bool {
	drv, _ := os.Readlink(filepath.Join("/sys/class/drm", filepath.Base(node), "device/driver"))
	icd := map[string]string{"i915": "intel", "xe": "intel", "amdgpu": "radeon", "nvidia": "nvidia", "nouveau": "nouveau"}[filepath.Base(drv)]
	if icd == "" {
		return false
	}
	for _, dir := range []string{"/usr/share/vulkan/icd.d", "/etc/vulkan/icd.d"} {
		if m, _ := filepath.Glob(filepath.Join(dir, icd+"_icd*.json")); len(m) > 0 {
			return true
		}
	}
	return false
}
