package cli

import (
	"context"
	"errors"
	"time"

	"github.com/crowdvm/crowdvm/internal/client"
	"github.com/spf13/cobra"
)

// errSpareEnded: the server took the sandbox of `run --spare` away.
var errSpareEnded = errors.New("the server interrupted your command to make room for another sandbox; run the same command again, without --spare if urgent")

func (s *sandboxFlags) bindSpare(cmd *cobra.Command) {
	cmd.Flags().BoolVar(&s.spare, "spare", false, "use only CPU time that other sandboxes leave idle, for work that can be started again: "+
		"no vCPUs are booked, and the sandbox ends (without a snapshot) when its machine is needed")
}

// spareIgnored erases what a server made that dropped --spare without an
// error, as servers before 0.1.10 do: ordinary sandboxes that book their vCPUs.
func spareIgnored(ctx context.Context, c *client.Client, req *client.CreateSandboxRequest, res *client.CreateSandboxResponse) error {
	if !req.Spare || res.Sandbox != nil && res.Sandbox.Placement["spare"] == true {
		return nil
	}
	made := res.Sandboxes
	if len(made) == 0 && res.Sandbox != nil {
		made = []client.Sandbox{*res.Sandbox}
	}
	left := ""
	for _, sb := range made {
		if _, err := c.DeleteSandbox(ctx, sb.ID); err != nil {
			left += "; delete the ordinary sandbox it made: crowdvm delete " + sb.ID + " --yes"
		}
	}
	return &client.Error{Code: "not_supported", Message: "this server is too old for --spare; update it or run this without --spare" + left}
}

func spareEnded(c *client.Client, id string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	sb, err := c.GetSandbox(ctx, id)
	return err == nil && sb.SpareEnded
}
