package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestGPUHelperScript(t *testing.T) {
	s := gpuHelper([]string{"0000:81:00.0", "0000:c1:00.0"}, "tl")
	if strings.Contains(s, "@USER@") || strings.Contains(s, "@CARDS@") || !strings.Contains(s, "CARDS=\"0000:81:00.0 0000:c1:00.0\"\nOWNER=\"tl\"\n") {
		t.Fatal("placeholders left")
	}
	p := filepath.Join(t.TempDir(), "crowdvm-gpu")
	if err := os.WriteFile(p, []byte(s), 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("sh", "-n", p).CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	out, err := exec.Command("sh", p, "status").Output()
	if err != nil || strings.Count(string(out), "\n") != 2 || !strings.HasPrefix(string(out), "0000:81:00.0 ") {
		t.Fatalf("status: %q %v", out, err)
	}
	// It is run as root: only the GPUs named at setup, and only its commands.
	for _, a := range [][]string{{"whole"}, {"share", "0000:08:00.0"}, {"whole", "0000:81:00.0 0000:c1:00.0"}, {"share", "../x"}, {""}} {
		if out, err := exec.Command("sh", append([]string{p}, a...)...).CombinedOutput(); err == nil || !strings.Contains(string(out), "not a GPU of") {
			t.Errorf("%q: %s", a, out)
		}
	}
}

func TestSwitchableGPU(t *testing.T) {
	dir := t.TempDir()
	dev := filepath.Join(dir, "0000:81:00.0")
	put := func(name, s string) {
		os.MkdirAll(filepath.Dir(filepath.Join(dev, name)), 0o755)
		if err := os.WriteFile(filepath.Join(dev, name), []byte(s+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := func(s string) {
		t.Helper()
		err := switchableGPU(dir, "0000:81:00.0")
		if (err == nil) != (s == "") || err != nil && !strings.Contains(err.Error(), s) {
			t.Fatalf("%v, want %q", err, s)
		}
	}
	want("no such device")
	put("vendor", "0x1002")
	put("class", "0x030000")
	want("only NVIDIA")
	put("vendor", "0x10de")
	want("IOMMU is off")
	put("iommu_group/x", "")
	put("drm/card1/card1-DP-1/status", "disconnected")
	want("")
	put("drm/card1/card1-HDMI-A-1/status", "connected")
	want("drives a screen")
}
