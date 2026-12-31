package cli

import (
	"strings"

	"github.com/spf13/cobra"
)

// agentGuide is the rule `crowdvm agent-instructions` prints: when to use a
// sandbox, the core commands, and a pointer to the crowdvm skill (skills/crowdvm)
// for the rest. Keep it short; details belong in the skill.
const agentGuide = `## Remote sandboxes (CrowdVM)

Use CrowdVM sandboxes (remote Ubuntu VMs with root and Docker, up to 16 vCPU / 32 GB)
in addition to this computer, not instead of it, unless the user says otherwise. Keep
working locally as usual and add sandboxes for extra capacity: run independent work
(test shards, builds, variants, other agents) on them in parallel while this machine
is busy. Move work there entirely only when it needs Docker, root or a clean machine,
runs untrusted or generated code, or must keep running after this session. Keep short
commands local. Details: the ` + "`" + `crowdvm` + "`" + ` skill (` + "`" + `crowdvm skill install` + "`" + `) or
` + "`" + `crowdvm <command> --help` + "`" + `. Limits and credits: ` + "`" + `crowdvm limits` + "`" + `, never from memory.

- Signed in? ` + "`" + `crowdvm status --check` + "`" + ` (exit 1: ask the human to run ` + "`" + `crowdvm login` + "`" + `; exit 125: the server does not answer, the login may be fine)
- For short, repeatable builds, tests and linters, try ` + "`" + `crowdvm task --push . -- make test` + "`" + ` first. Tasks share a sandbox and may run more than once. Never use for deploys, publishing or migrations
- ` + "`" + `crowdvm run --push . --type small -- make test` + "`" + ` copies this folder, runs the job, deletes the VM and returns the exit code. Use ` + "`" + `--spare` + "`" + ` (` + "`" + `fitsSpare` + "`" + `) only for disposable work. It yields CPU and is erased when others need its RAM (exit 125)
- Keep a sandbox: ` + "`" + `id=$(crowdvm new --type small --json=false)` + "`" + ` (prints the id when ready). Start small unless the job needs more. Choose CPU and RAM separately, e.g. ` + "`" + `8c4g` + "`" + ` = 8 vCPU / 4 GB. Stops itself after 1 hour unless ` + "`" + `--ttl SECONDS` + "`" + `
- Run: ` + "`" + `crowdvm exec "$id" --push . --timeout 0 -- npm test` + "`" + ` (copies this folder to /home/user/<folder> and runs there; ` + "`" + `--timeout 0` + "`" + ` = no limit, the default cuts a command after 30 s)
- Long job: ` + "`" + `pid=$(crowdvm exec "$id" --detach --json=false "make test")` + "`" + `, then ` + "`" + `crowdvm wait "$id" "$pid"` + "`" + ` (returns the moment it ends, with its last output lines and exit code; run it in the background if your tool can, or add ` + "`" + `--timeout 540` + "`" + `: exit 124 = still running, wait again). Waiting for something else: ` + "`" + `crowdvm wait "$id" --until 'test -e done'` + "`" + `. Never loop over ` + "`" + `sleep` + "`" + ` and a look at the log
- Exit code 125 = an error of CrowdVM, not of your command; the message says how to go on. Do not add your own retries: commands and ` + "`" + `push` + "`" + ` survive cut connections and a restarting server for 10 minutes
- Files: ` + "`" + `crowdvm push "$id" .` + "`" + ` sends git-tracked and new, not-ignored files one way; ` + "`" + `crowdvm scp -r --api "$id":/home/user/<folder>/dist ./dist` + "`" + ` copies results back
- Network: sandboxes reach the internet over TCP and DNS; other UDP is refused unless the server admin opened its destination
- URL for a port: ` + "`" + `crowdvm host "$id" 3000` + "`" + ` (opens on the team's LAN or Tailscale)
- Untrusted code or other people's work: add ` + "`" + `--no-env` + "`" + `; one sandbox per end user
- ` + "`" + `crowdvm limits --json` + "`" + `: ` + "`" + `machineTypes[].fitsNow` + "`" + ` includes idle CPU. Use ` + "`" + `--fail-fast` + "`" + ` up to that count for one size. Run the rest locally. Use ` + "`" + `--gpu` + "`" + ` for rendering and ` + "`" + `--whole-gpu` + "`" + ` only for CUDA or benchmarks that need repeatable speed. You may wait hours and force others to move. Even idle, you block the card until you stop or delete the sandbox. Prepare elsewhere and delete it right after the job. Avoid ` + "`" + `--node` + "`" + ` unless you need that specific machine. It waits even if other nodes are idle.
- Other agents may share this account: set ` + "`" + `export CROWDVM_LABEL=agent=<unique name>` + "`" + ` first. Every sandbox you create gets that label, ` + "`" + `crowdvm list --label agent=<name>` + "`" + ` shows yours, and stop and delete refuse sandboxes without it. Never stop or delete a sandbox you did not create
- Always pass the sandbox id. When done: ` + "`" + `crowdvm stop "$id"` + "`" + ` (keeps the disk; ` + "`" + `crowdvm resume "$id"` + "`" + ` later) or ` + "`" + `crowdvm delete "$id" --yes` + "`" + ` (erases it)
`

func (a *App) agentInstructionsCmd() *cobra.Command {
	return &cobra.Command{
		Use:     "agent-instructions",
		Aliases: []string{"agents-md"},
		Short:   "Print the AGENTS.md rule that tells a coding agent when and how to use crowdvm",
		Long: `Print a short rule for coding agents (Claude Code, Codex, Cursor, ...): when
to add sandboxes to the compute of this computer, and the core commands. Append it to
your project's AGENTS.md or CLAUDE.md:

  crowdvm agent-instructions >> AGENTS.md

Most agents do not need it: they load the crowdvm skill by themselves
('crowdvm skill install'), and updates keep that current.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if a.jsonOut && a.jsonSet {
				a.emit(map[string]any{"markdown": agentGuide})
				return nil
			}
			a.printf("%s", strings.TrimLeft(agentGuide, "\n"))
			return nil
		},
	}
}
