package guest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenGPU(t *testing.T) {
	rules, dri := filepath.Join(t.TempDir(), "rules.d"), t.TempDir()
	node, card := filepath.Join(dri, "renderD128"), filepath.Join(dri, "card0")
	for _, p := range []string{node, card} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	openGPU(rules, dri)
	mode := func(p string) os.FileMode { fi, _ := os.Stat(p); return fi.Mode().Perm() }
	if mode(node) != 0o666 || mode(card) != 0o600 {
		t.Errorf("render node %o, card %o", mode(node), mode(card))
	}
	if b, _ := os.ReadFile(filepath.Join(rules, "99-crowdvm-gpu.rules")); !strings.Contains(string(b), `MODE="0666"`) {
		t.Errorf("udev rule: %q", b)
	}
}
