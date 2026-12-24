package guest

import (
	"os"
	"path/filepath"
	"testing"
)

func TestHugePages(t *testing.T) {
	p := filepath.Join(t.TempDir(), "enabled")
	hugePages(p) // a kernel without huge pages
	if _, err := os.Stat(p); err == nil {
		t.Fatal("created the file")
	}
	for in, want := range map[string]string{
		"always [madvise] never\n": "always",
		"always madvise [never]\n": "always madvise [never]\n", // the user's choice
	} {
		if err := os.WriteFile(p, []byte(in), 0o644); err != nil {
			t.Fatal(err)
		}
		hugePages(p)
		if b, _ := os.ReadFile(p); string(b) != want {
			t.Errorf("%q became %q, want %q", in, b, want)
		}
	}
}
