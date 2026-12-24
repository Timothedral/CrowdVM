package cli

import (
	"os/exec"
	"strings"
	"testing"

	"github.com/crowdvm/crowdvm/internal/client"
)

func TestSizeHintTexts(t *testing.T) {
	h := &client.SizeHint{Sandboxes: 3, PeakGB: 2.8, BookedGB: 10, SuggestedType: "8c4g"}
	if s := endHint(h); s != "Used at most 2.8 of 10 GB RAM. Next time for a similar job, use --type 8c4g." {
		t.Error(s)
	}
	if s := createHint(h); !strings.HasPrefix(s, "Keep using this sandbox") || strings.Contains(s, "\n") {
		t.Error(s) // it must not make an agent start over
	}
	if s := endHint(&client.SizeHint{PeakGB: 8, BookedGB: 8, OutOfMemory: true, SuggestedType: "4c16g"}); !strings.Contains(s, "ran out of RAM (8 GB)") || !strings.HasSuffix(s, "use --type 4c16g.") {
		t.Error(s)
	}
	for _, h := range []*client.SizeHint{nil, {PeakGB: 7, BookedGB: 8}} {
		if createHint(h)+endHint(h) != "" {
			t.Errorf("a hint for a size that is about right: %v", h)
		}
	}
}

func TestProjectHash(t *testing.T) {
	git := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	dir := t.TempDir()
	t.Setenv("GIT_CEILING_DIRECTORIES", dir)
	t.Chdir(dir)
	if projectHash() != "" {
		t.Error("a hash outside of a project")
	}
	git("init", "-q", "a")
	git("-C", "a", "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "x")
	git("-C", "a", "worktree", "add", "-q", "../b")
	t.Chdir("a")
	a := projectHash()
	t.Chdir("../b")
	if a == "" || projectHash() != a {
		t.Error("a worktree is another project")
	}
	git("remote", "add", "origin", "https://example.com/x.git")
	remote := projectHash()
	git("clone", "-q", "../a", "../c")
	t.Chdir("../c")
	git("remote", "set-url", "origin", "https://example.com/x.git")
	if remote == a || projectHash() != remote {
		t.Error("a clone is another project")
	}
}
