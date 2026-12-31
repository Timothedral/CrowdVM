package main

import (
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/crowdvm/crowdvm/internal/node"
	"github.com/crowdvm/crowdvm/internal/node/vm/qemu"
)

//go:embed gpu-helper.sh
var gpuHelperScript string

const (
	gpuHelperPath  = node.GPUHelper
	gpuSudoers     = "/etc/sudoers.d/crowdvm-gpu"
	gpuAppArmor    = "/etc/apparmor.d/crowdvm-node"
	appArmorUserns = "/proc/sys/kernel/apparmor_restrict_unprivileged_userns"
)

func addGPU(root *cobra.Command) {
	root.AddCommand(&cobra.Command{
		Use: qemu.HideCommand, Hidden: true, DisableFlagParsing: true,
		RunE: func(_ *cobra.Command, args []string) error { return qemu.ExecHidden(args) },
	})
	gpu := &cobra.Command{Use: "gpu", Short: "Let sandboxes share a second GPU or take a whole one (Linux, NVIDIA)"}
	var remove bool
	setup := &cobra.Command{
		Use:   "setup PCI-ADDRESS...",
		Short: "Allow this node to move GPUs between sharing and whole use (run with sudo)",
		Long: `Allow crowdvm-node to move these NVIDIA GPUs between this machine's driver, where
several sandboxes share one, and VFIO, where one sandbox has it to itself. The
node then decides by what sandboxes ask for. Not for a GPU that drives a screen.

It installs ` + gpuHelperPath + `, a sudo rule for that one program and, on
Ubuntu, an AppArmor profile that lets crowdvm-node hide the other GPUs from a
sandbox that shares one. --remove takes all of that away again.`,
		Example: "  sudo crowdvm-node gpu setup 0000:81:00.0 0000:c1:00.0\n  crowdvm-node config set gpu.passthrough 0000:81:00.0,0000:c1:00.0",
		RunE: func(cmd *cobra.Command, args []string) error {
			if os.Geteuid() != 0 {
				return errors.New("this needs root: sudo crowdvm-node gpu setup " + strings.Join(args, " "))
			}
			if remove {
				_ = exec.Command("apparmor_parser", "-R", gpuAppArmor).Run()
				for _, p := range []string{gpuSudoers, gpuHelperPath, gpuAppArmor} {
					if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
						return err
					}
				}
				return nil
			}
			return setupGPUs(cmd, args)
		},
	}
	setup.Flags().BoolVar(&remove, "remove", false, "undo the setup")
	gpu.AddCommand(setup)
	root.AddCommand(gpu)
}

var userNameRe = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)

func setupGPUs(cmd *cobra.Command, args []string) error {
	user := os.Getenv("SUDO_USER")
	if user == "" {
		user = "root"
	}
	if !userNameRe.MatchString(user) {
		return fmt.Errorf("unusual user name %q", user)
	}
	cards, err := node.ParsePCIList(strings.Join(args, " "))
	if err != nil {
		return err
	}
	if len(cards) == 0 {
		return errors.New("name the GPUs, for example 0000:81:00.0 (`lspci -D | grep -i nvidia` lists them)")
	}
	for _, c := range cards {
		if err := switchableGPU("/sys/bus/pci/devices", c); err != nil {
			return fmt.Errorf("%s: %w", c, err)
		}
	}
	script := gpuHelper(cards, user)
	if err := os.WriteFile(gpuHelperPath, []byte(script), 0o755); err != nil {
		return err
	}
	if err := os.Chmod(gpuHelperPath, 0o755); err != nil { // whatever the umask
		return err
	}
	if user != "root" {
		// Checked before it counts: a broken file here disables sudo.
		tmp := gpuSudoers + ".new" // sudo skips names with a dot
		defer os.Remove(tmp)
		if err := os.WriteFile(tmp, []byte(user+" ALL=(root) NOPASSWD: "+gpuHelperPath+"\n"), 0o440); err != nil {
			return err
		}
		if out, err := exec.Command("visudo", "-cf", tmp).CombinedOutput(); err != nil {
			return fmt.Errorf("visudo: %s", strings.TrimSpace(string(out)))
		}
		if err := os.Rename(tmp, gpuSudoers); err != nil {
			return err
		}
	}
	if b, _ := os.ReadFile(appArmorUserns); strings.TrimSpace(string(b)) == "1" {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		if err := os.WriteFile(gpuAppArmor, []byte(appArmorProfile(self)), 0o644); err != nil {
			return err
		}
		if out, err := exec.Command("apparmor_parser", "-r", gpuAppArmor).CombinedOutput(); err != nil {
			return fmt.Errorf("apparmor_parser: %s", strings.TrimSpace(string(out)))
		}
	}
	list := strings.Join(cards, ",")
	fmt.Fprintf(cmd.OutOrStdout(), "Done. As %s, run `crowdvm-node config set gpu.passthrough %s` and restart the node.\n", user, list)
	return nil
}

func gpuHelper(cards []string, user string) string {
	return strings.NewReplacer("@CARDS@", strings.Join(cards, " "), "@USER@", user).Replace(gpuHelperScript)
}

func appArmorProfile(path string) string {
	return "# Installed by `crowdvm-node gpu setup`: user namespaces for this program, nothing else changes.\n" +
		"abi <abi/4.0>,\ninclude <tunables/global>\nprofile crowdvm-node \"" + path + "\" flags=(unconfined) {\n  userns,\n}\n"
}

// switchableGPU says why the GPU at addr cannot come and go (dir: sysfs).
func switchableGPU(dir, addr string) error {
	dir = filepath.Join(dir, addr)
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(dir, name))
		return strings.TrimSpace(string(b))
	}
	switch {
	case read("vendor") == "":
		return errors.New("no such device (`lspci -D` lists them)")
	case read("vendor") != "0x10de" || !strings.HasPrefix(read("class"), "0x03"):
		return errors.New("only NVIDIA GPUs can be switched")
	}
	if _, err := os.Stat(filepath.Join(dir, "iommu_group")); err != nil {
		return errors.New("the IOMMU is off: enable VT-d or AMD-Vi in the firmware and boot with intel_iommu=on or amd_iommu=on")
	}
	screens, _ := filepath.Glob(filepath.Join(dir, "drm/card*/card*-*/status"))
	if slices.ContainsFunc(screens, func(p string) bool { b, _ := os.ReadFile(p); return strings.TrimSpace(string(b)) == "connected" }) {
		return errors.New("this GPU drives a screen. It is shared anyway, see gpu.share")
	}
	return nil
}
