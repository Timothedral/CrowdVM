package qemu

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// The console log goes on across the boots of a sandbox: only this boot's
// line counts, and an older guest prints none.
func TestBootStages(t *testing.T) {
	p := filepath.Join(t.TempDir(), "console.log")
	first := "kernel\r\n" + proto.BootStagesPrefix + "preinit 9.00s, api 9.90s\r\n"
	if err := os.WriteFile(p, []byte(first+"kernel\r\n"+proto.BootStagesPrefix+"preinit 0.88s, api 4.20s\r\nlogin:"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := bootStages(p, int64(len(first))); got != "; boot stages (since the kernel started): preinit 0.88s, api 4.20s" {
		t.Errorf("second boot: %q", got)
	}
	os.WriteFile(p, []byte(first+"kernel\r\n"), 0o644)
	if got := bootStages(p, int64(len(first))); got != "" {
		t.Errorf("an older guest: %q", got)
	}
	if got := bootStages(p, 1<<20); got != "" {
		t.Errorf("a truncated log: %q", got)
	}
}
