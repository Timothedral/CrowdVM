---
name: crowdvm
description: Need more compute, or did the user mention CrowdVM? Use this skill! Use it when local CPU or RAM is stretched, a build or test suite is slow, you can split work or run jobs in parallel, or you need more agents. Use it for Docker, root, a clean Ubuntu machine, a GPU for rendering or CUDA, untrusted or generated code, jobs that must outlast the session, or a browser, desktop or URL others can open. Use it if you see a sandbox ID like bx_... or if CROWDVM_SANDBOX_ID is set (you are inside a sandbox). Add sandboxes alongside local work and keep short commands local.
---

# CrowdVM

A sandbox is a persistent Ubuntu 24.04 VM on a machine in the team's pool: user `user`,
home `/home/user`, passwordless `sudo`, Docker, Node.js, Python, Go, Rust, Chrome, a
desktop, outbound internet. The `crowdvm` CLI creates and drives it. Ids look like
`bx_f7k2q9hd`.

If `echo "$CROWDVM_SANDBOX_ID"` prints an id, you are inside a sandbox. Go to
[Inside a sandbox](#inside-a-sandbox).

## When to use a sandbox

Sandboxes add compute to this machine; they do not replace it. By default keep running
work locally as usual and use sandboxes on top, unless the user says to use only
sandboxes or only this machine.

Add sandboxes for extra capacity:

- run independent work in parallel while this machine is busy: test shards, a second
  build, variants, other agents (one sandbox each);
- take on a heavy build or test suite when local CPU or RAM is short (sizes go up to
  16 vCPU / 32 GB), while you keep working here.

Move work to a sandbox entirely only when it:

- needs Docker, root, system packages or a clean machine;
- runs untrusted, generated or destructive code;
- must keep running when this session ends;
- needs a browser or desktop, or a URL that other people can open.

Keep quick edits and short commands local, and work that needs files, devices or
services only this machine or its LAN has. A sandbox reaches the internet over TCP and
DNS (other UDP only where the server admin opened it, no `ping`), not your LAN or
localhost (`crowdvm forward --reverse` lends it one local port).

## Sign in

```sh
crowdvm status --check        # exit 1 = not signed in, 125 = no answer (the login may be fine)
```

If that fails, ask the human to run `crowdvm login --server http://<server>:8420`. Or
run `crowdvm login --json` yourself (with `--server URL` when none is configured), show
them the URL and code, then run `crowdvm login --wait`. Never invent a key or a URL.

## One-shot job

Try `crowdvm task --push . -- make test` first for short, repeatable builds, tests
and linters. Tasks share a sandbox and can run more than once. Never use them for
deploys, publishing or migrations. Use `run` for a job that needs its own sandbox,
a GPU or more than 7 GB. Use `new` for servers or to copy results back.

```sh
crowdvm run --push . --type 8c4g -- make -j8 test
```

This creates a sandbox, copies this folder, runs the command there with live output,
deletes the sandbox and exits with the command's exit code. It takes no periodic
snapshots, so parallel `run` jobs upload no disk backups.

## A sandbox you keep

```sh
id=$(crowdvm new --type 8c4g --json=false)                # prints only the id, once ready
crowdvm exec "$id" --push . --timeout 0 -- make -j8 test  # copy this folder, run in the copy
crowdvm exec "$id" --cwd <folder> "ls dist"               # --cwd is relative to /home/user
crowdvm scp -r --api "$id":/home/user/<folder>/dist ./dist # copy results back, packed in one piece
crowdvm stop "$id"                                        # or: crowdvm delete "$id" --yes
```

- Always pass the id. Without one the CLI uses the profile's `current` sandbox, which
  another session may have changed.
- Other agents may share this account and see the same `crowdvm list`. Set
  `export CROWDVM_LABEL=agent=<unique name>` before you create anything: every sandbox
  you create gets that label, `crowdvm list --label agent=<name>` shows only yours,
  and `stop` and `delete` refuse a sandbox without it (`label_mismatch`). Never stop
  or delete a sandbox you did not create.
- `--push DIR` and `crowdvm push "$id" DIR` copy to `/home/user/<folder>` (the local
  directory's name; `--to PATH` changes it). In a git repo only tracked and untracked,
  not-ignored files go: no `.git`, no `node_modules`, no ignored `.env`. A repeated push
  sends only the changes. The copy is one way: it replaces files, deletes only files it
  pushed before that are gone here and unchanged there, and nothing comes back by itself.
  Fetch results with `crowdvm scp`. To commit or push from the sandbox, clone the repository
  there instead.
- Start with `--type small` (2 vCPU / 4 GB) unless the job needs more. Without
  `--type` you get `default` (4 / 8). `large` is 8 / 16, `xlarge` 16 / 32.
  Choose CPU and RAM separately with `<vcpu>c<GB>g`: `8c4g` gives 8 vCPU / 4 GB.
  Idle CPU is shared. Book only the RAM the job needs, as others cannot use it.
  Go up if the job runs out of RAM. Follow the size hint next time for similar work.
  `crowdvm limits` shows what you may start, `crowdvm nodes` the pool.
- For rendering and graphics tests use `--gpu` (shared Vulkan and OpenGL, no CUDA).
  `--gpu=opengl` fits more nodes, including Windows. Speed and video memory vary.
  Avoid `--node` unless you need that machine. It can wait while others sit idle.
- Use `--whole-gpu` only for CUDA or benchmarks that need repeatable speed.
  You may wait hours. Sandboxes sharing the card have to move. Even idle, you
  block everyone else until you stop or delete the sandbox. Clone, build and
  download first without a GPU, then `crowdvm stop "$id"` and
  `crowdvm resume "$id" --whole-gpu`. Stop or delete it right after the job.
- A sandbox stops itself 1 hour after it starts, and a job that runs longer
  dies with it. Pass `--ttl SECONDS` or `--no-auto-stop`, or run
  `crowdvm extend "$id" --hours 4`. Commands, SSH and services do not move the
  deadline. A running agent prompt does.
- For untrusted code or other people's work, pass `--no-env` to `run` or `new`. The
  sandbox then gets none of your secrets. Use one sandbox per end user and delete it
  afterwards.
- When the work is done, `crowdvm stop "$id"` saves the disk and frees the machine,
  and `crowdvm resume "$id"` boots it again like a reboot. `crowdvm delete "$id" --yes`
  erases it for good. A running sandbox holds CPU and RAM on someone's machine and
  spends credits, so leave none behind. `crowdvm list` shows what still runs.

## Run commands

| Need | Command |
|---|---|
| Short command (cut after 30 s, exit 124) | `crowdvm exec "$id" "npm test"` |
| No time limit, live output | `crowdvm exec "$id" --timeout 0 -- make test` |
| Long job or server, in the background | `pid=$(crowdvm exec "$id" --detach --json=false "npm run dev")` |
| Wait for its end: last output lines and its exit code | `crowdvm wait "$id" "$pid"` (or `--timeout 540`) |
| Wait for anything else, such as a file or a line in a log | `crowdvm wait "$id" --until 'grep -q READY app.log'` |
| Its state now (`.status`: `running`, `exited`, `lost`; `.exitCode`; log tails) | `crowdvm exec "$id" --status "$pid"` |
| Follow its output from the start / stop it | `crowdvm exec "$id" --attach "$pid"` / `--kill "$pid"` |
| Pipe data in (`exec` has no stdin) | `crowdvm ssh "$id" -- bash -s < setup.sh` |
| Past commands, and the stored output of one | `crowdvm history "$id"`, `crowdvm history "$id" CMD_ID` |

- `exec` exits with the remote exit code and prints the command's output as is. One
  argument is a shell command line (`"cd app && make"`); arguments after `--` run as
  argv. Commands run as `user` in `/home/user`.
- Ending the CLI (Ctrl-C, or the time limit of the tool you run it with) stops the
  remote command. For anything longer than that limit use `--detach` and
  `crowdvm wait`, which never stops the command. Run the wait in the background if
  your tool can, and you are told the moment the job ends. Otherwise give it a
  `--timeout` below your tool's limit: on timeout (124), wait again.
- A move warning on stderr can also end `wait` early (124). Finish or save work
  before the deadline. Files stay, but all processes end. Restart jobs after the move.
  To move now, run `crowdvm stop "$id" && crowdvm resume "$id"`.
  Without snapshots the sandbox is erased. Copy out what you need now.
- Never loop over `sleep` and a look at the log: `wait` returns within a second.
- A cut connection, a restarting server or a sleeping laptop does not stop a command or a
  `push`: the CLI reconnects for up to 10 minutes. A command that cannot even start (its
  node is offline) fails after 100 seconds. Exit code 125 is an error of CrowdVM, not of your
  command, and the message says how to go on.

## Parallel work

```sh
base=$(crowdvm new --type small --json=false)
crowdvm exec "$base" --push . --timeout 0 "npm ci"       # prepare once
for i in 1 2 3; do
  f=$(crowdvm fork "$base" --wait --json=false)          # a copy with its own disk and machine
  jobs="$jobs $f:$(crowdvm exec "$f" --detach --json=false --cwd <folder> "npm test -- --shard=$i/3")"
done
for j in $jobs; do crowdvm wait "${j%:*}" "${j#*:}"; done
```

- A fork copies the disk, not running programs. Start them again in the fork. Docker
  containers that ran and enabled systemd services start by themselves.
- Each sandbox needs room on a node. Without `--fail-fast`, `new`, `fork`, `run` and
  `resume` wait up to 15 minutes for room (12 hours for a whole GPU).
  To size the batch, see the next section.
- `crowdvm snapshot "$base" NAME` saves the disk; `crowdvm new --from NAME` starts from
  it later (`--count N` creates N at once and does not wait until they are ready).
- To put a coding agent to work inside a sandbox, run
  `crowdvm prompt "$f" --new --no-wait "task"`, then watch `running` in
  `crowdvm conversations "$f"` and read `crowdvm events "$f"`. Without `--no-wait`,
  `prompt` prints the agent's work until the turn ends. `--provider` picks `claude`,
  `codex`, `opencode`, `pi` and others. On `provider_not_configured`, add
  `--provider claude --local-login` (or `codex`) to use this machine's own login.

Waiting costs more than the job itself:

- Before a long run, ask whether its result changes what you do next. Run the tests
  your change can break, and leave the whole suite to the last check before a merge.
- Start each independent job as its own background command, not as one long chain, and
  retry a failed one at once beside the others. Then go on with the next task.
- Stop a script when a step fails (`set -e`), and write results piece by piece, so that
  a retry continues instead of starting again.

## Use what is free

The pool is other people's machines and fills up. When the user says to use CrowdVM
"as availability allows", or you split work without knowing how much room there is,
send out only what fits now and run the rest here. Never wait for room.

```sh
crowdvm limits --json | jq -c '.machineTypes[] | {type, fitsNow, fitsSpare}'
```

- Start up to `fitsNow` sandboxes of one size with `--fail-fast`. This includes idle
  CPU even when all vCPUs are booked. Ordinary sandboxes keep their disks and snapshots.
- If you get `no_ready_machine`, try a smaller size or run locally. Run work that hits
  `limit_reached` or `rate_limited` locally.
- `fitsSpare` estimates how many disposable sandboxes fit with `--spare`. They yield
  CPU and CrowdVM erases them when ordinary sandboxes need their RAM (exit 125).
- Both estimates include account limits. Don't add them. Check again before each batch.
- Stop or delete each sandbox as soon as its piece is done.
- `crowdvm nodes` shows the pool per node: free room, and live load in `--json`
  (`load.cpuBusy`, `load.hot`: the machine is busy with its owner's work or a stalled disk).

## URLs and ports

```sh
crowdvm exec "$id" --detach "npm run dev -- --port 3000"
crowdvm host "$id" 3000               # prints the URL; its ?_token= works like a password
crowdvm host "$id" 3000 --public      # no token
crowdvm forward "$id" --remote 3000 & # localhost:3000 on this machine, until you kill it
```

The CrowdVM server serves these URLs (`http://bx-f7k2q9hd-3000.<domain>/` or
`http://<server>/p/bx_f7k2q9hd/3000/`), so they open from the team's LAN or Tailscale,
not from the internet. The app may listen on `localhost` or `0.0.0.0`. Vite and similar
dev servers need the domain in `allowedHosts`.

## Inside a sandbox

You are user `user` (home `/home/user`, passwordless `sudo`). The CLI already knows the
server and this sandbox, and is also installed as `host`, `boat` and `box`. With no id,
`host`, `info` and `prompt` act on this sandbox; commands that require an id take `self`.

```sh
host 3000                          # URL for port 3000 of this sandbox (= crowdvm host 3000)
host 3000 --public                 # no token
host list; host url 3000; host hide 3000
crowdvm info                       # state, size, IP, desktop, auto-stop time
crowdvm extend self --hours 4      # keep running longer
crowdvm snapshot self my-stack     # save this disk as a named snapshot
crowdvm stop self                  # stop yourself (your session ends)
```

- **Credentials.** `CROWDVM_TOKEN`/`ASCII_TOKEN` (always there) can only read this
  sandbox and host ports. `CROWDVM_API_KEY` (there unless the environment withholds CLI
  credentials) adds stop, extend, exec, files, desktop and snapshots, for this sandbox
  only. Creating, forking or deleting sandboxes needs a broader key from the human
  (`crowdvm login --api-key cvm_...`), or a sandbox the human made with
  `crowdvm new --fleet prefix=P,max=N`: its key also creates, extends, stops and deletes
  sandboxes named `P…`, within the caps (they start without an environment, and
  `--environment` is refused). A `403` means the key lacks the action;
  `fleet_name_required` means the name needs the prefix.
- **What a stop keeps.** The disk, and the same holds for resume, fork and
  `new --from`. That covers every home, folders you create at `/`, your changes in
  `/etc`, `/usr`, `/opt` and `/var` (packages, systemd units, databases), Docker
  volumes, containers and the images they use.
- **"No space left on device" with a half-empty disk.** The node has no more disk space to
  lend; `df -h` shows what is left. Delete files (the space is free at once), or stop the
  sandbox and resume it on another node (`crowdvm resume ID --node NAME`).
- **What a stop drops.** Running programs, memory and open ports, `/tmp` and
  `~/.cache`, paths matched by a `.crowdvmignore` file (gitignore syntax), the Docker
  build cache and unused images, ufw rules.
- **A resume is a reboot.** To keep something running across stops, make it an enabled
  systemd service (system unit, or a user unit; `user` lingers). Docker containers
  that were running start again by themselves. Containers you stopped stay stopped.
- **Pre-stop hook.** `~/.crowdvm/pre-stop` runs as `user` before every normal stop,
  for at most 60 s, and a failure is ignored. Use it to flush databases.
- **Desktop.** Xfce on `DISPLAY=:0` (1920x1080) from boot; commands already get
  `DISPLAY=:0`. Drive it with `xdotool`, `wmctrl`, `xclip`; screenshot with
  `scrot shot.png`; record with `ascii-record-desktop start demo.mp4`, then
  `ascii-record-desktop stop`. Integrated agents have the `computer` MCP server. A
  human watches with `crowdvm desktop ID` or `crowdvm browser ID` (only Chrome).

## Output and errors

- Piped, which is how you run it, most commands print JSON, one object per line.
  `exec`, `run`, `ssh` and `host` print plain output. `--json=false` forces text
  (`new` and `fork` then print only the id), `--json` forces JSON.
- A failure exits non-zero. JSON commands end with
  `{"event":"error","error":...,"code":...,"status":...}` on stdout; the others print
  `error: MESSAGE (CODE, HTTP STATUS)` on stderr.

| Code | Do |
|---|---|
| `sandbox_starting`, `sandbox_securing` | Retry; `exec` has done so for a minute already |
| `machine_not_running` | `crowdvm resume "$id"` |
| `node_offline` with `retryable: false` | Do not loop on it: the sandbox continues by itself when its node is back. Do repeatable work in a new sandbox. `crowdvm stop --force "$id"` and `resume` go on from the last save (`savedAt`) and lose what came after: only if that is worth nothing, or the user agrees |
| `no_ready_machine` | Use the `--type` the message names, retry, or drop placement flags |
| `size_unavailable` | No node can host this size: use a size from `crowdvm limits` |
| `not_signed_in` | See [Sign in](#sign-in) |
| `billing_required`, `rate_limited` | Ask the human / wait `retryAfterSeconds` |

Debug with `crowdvm status`, `crowdvm notices`, `crowdvm info ID`, `crowdvm ps ID`.

## Rules and more

- Never quote prices or credit rates from memory. Run `crowdvm limits` and
  `crowdvm credits`.
- Private URLs, desktop links and `cvm_` keys are secrets. Keep them out of logs,
  commits and public places.
- [references/cli.md](references/cli.md): every command and flag, placement
  (`--gpu`, `--whole-gpu`, `--nested`, `--node`), snapshots, environments, integrated agents, API keys.
- [references/in-sandbox.md](references/in-sandbox.md): the machine, network, env
  vars, what a snapshot keeps, systemd and pre-stop examples, desktop.
- [references/api.md](references/api.md): the HTTP API and the docs endpoints.
