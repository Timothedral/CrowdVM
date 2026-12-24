package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
)

// projectHash names the git project of the working directory, the same in all
// its clones and worktrees ("" outside of one).
func projectHash() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for _, args := range [][]string{{"config", "--get", "remote.origin.url"}, {"rev-parse", "--path-format=absolute", "--git-common-dir"}} {
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).Output()
		if v := strings.TrimSpace(string(out)); err == nil && v != "" {
			h := sha256.Sum256([]byte(v))
			return hex.EncodeToString(h[:16])
		}
	}
	return ""
}

// createHint tells about the next sandbox, never about the one just made: an
// agent must not stop to resize it.
func createHint(h *client.SizeHint) string {
	if h == nil || h.SuggestedType == "" {
		return ""
	}
	return fmt.Sprintf("Keep using this sandbox (%d GB RAM). Across %d earlier sandboxes for this project, peak RAM was %g GB. For similar work next time, use --type %s.",
		h.BookedGB, h.Sandboxes, h.PeakGB, h.SuggestedType)
}

func endHint(h *client.SizeHint) string {
	switch {
	case h == nil || h.SuggestedType == "":
		return ""
	case h.OutOfMemory:
		return fmt.Sprintf("The sandbox ran out of RAM (%d GB) and the kernel killed processes. If you retry this job, use --type %s.", h.BookedGB, h.SuggestedType)
	}
	return fmt.Sprintf("Used at most %g of %d GB RAM. Next time for a similar job, use --type %s.", h.PeakGB, h.BookedGB, h.SuggestedType)
}

// endHintFor asks before a stop or delete, which does not wait long for it.
func endHintFor(ctx context.Context, c *client.Client, id string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	u, err := c.SandboxUsage(ctx, id, "", "")
	if err != nil {
		return ""
	}
	return endHint(u.Memory)
}
