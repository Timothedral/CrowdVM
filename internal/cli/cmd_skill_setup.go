package cli

import (
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"
)

// setupAgents are the coding agents `skill setup` names, in this order.
var setupAgents = []struct{ id, name string }{
	{"claude", "Claude Code"}, {"codex", "Codex"}, {"opencode", "OpenCode"}, {"cursor", "Cursor"},
}

// stdinIsTerminal is replaced in tests.
var stdinIsTerminal = func(a *App) bool { return isTerminal(a.In) }

func (a *App) skillSetupCmd() *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "setup",
		Short: "Teach the coding agents on this machine to use CrowdVM (installs the skill)",
		Long: `Install the crowdvm skill into every coding agent found in your home folder
(Claude Code, Codex, OpenCode, Cursor). It writes nothing into CLAUDE.md or
AGENTS.md, and removes the block that older versions put there.
After an update of the CLI, its next command updates the installed skills.

Asks first on a terminal. Without one (or with CI set) it only prints the
command; --yes or CROWDVM_AGENT_SETUP=1 sets up without asking,
CROWDVM_AGENT_SETUP=0 skips it.

  crowdvm skill setup
  crowdvm skill setup --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error { return a.skillSetup(yes) },
	}
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "set up without asking")
	return cmd
}

func (a *App) skillSetup(yes bool) error {
	home := a.homeDir()
	var names []string
	for _, ag := range setupAgents {
		if exists(filepath.Join(home, skillAgentHomes[ag.id])) {
			names = append(names, ag.name)
		}
	}
	const later = "crowdvm skill setup --yes"
	if len(names) == 0 {
		return a.result(map[string]any{"event": "no_agents", "next": "crowdvm skill setup"}, func() {
			a.printf("No coding agent found (Claude Code, Codex, OpenCode, Cursor). After installing one, run: crowdvm skill setup\n")
		})
	}
	switch a.Getenv("CROWDVM_AGENT_SETUP") {
	case "1":
		yes = true
	case "0":
		if !yes {
			return nil
		}
	}
	interactive := !yes && !a.jsonOut && a.Getenv("CI") == "" && stdinIsTerminal(a)
	if !yes && !interactive {
		return a.result(map[string]any{"event": "agents_found", "agents": names, "next": later}, func() {
			a.printSetupIntro(names)
			a.printf("Recommended: %s\n", later)
		})
	}
	if interactive {
		a.printSetupIntro(names)
		a.printf("Set up %s to use CrowdVM? [Y/n] ", joinAnd(names))
		ans, err := readLine(a.In)
		if ans = strings.ToLower(strings.TrimSpace(ans)); (err != nil && ans == "") || (ans != "" && ans != "y" && ans != "yes") {
			a.printf("Skipped. Later: %s\n", later)
			return nil
		}
	}
	dirs, err := a.skillTargets(nil, "", false)
	if err != nil {
		return err
	}
	if err := a.installSkills(dirs, false); err != nil {
		return err
	}
	return a.result(map[string]any{"event": "done", "agents": names}, func() {
		a.printf("Restart running agent sessions to pick up the change.\n")
	})
}

func (a *App) printSetupIntro(names []string) {
	a.printf("Coding agents found: %s.\nThey can use CrowdVM sandboxes once they have the crowdvm skill.\n", strings.Join(names, ", "))
}

// joinAnd joins names as "A", "A and B", "A, B and C".
func joinAnd(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
