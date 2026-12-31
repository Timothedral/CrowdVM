# crowdvm CLI cheat sheet

Taken from `crowdvm --help` and `crowdvm <command> --help`. Inside a sandbox the same
binary answers to `crowdvm`, `boat` and `box`; `host ARGS` is `crowdvm host ARGS`.

`ID` is a sandbox id (`bx_...`), a sandbox name, `current` (the last sandbox created
or forked with this profile, or in this shell after `crowdvm shell-init`), or `self`
(the sandbox the CLI runs in). Commands shown with `[ID]` use the current sandbox when
the id is left out (inside a sandbox: the sandbox itself). In scripts and agent
sessions always pass the id.

## Global flags

| Flag | Env | Meaning |
|---|---|---|
| `--api-url URL` | `CROWDVM_API_BASE` (also `CROWDVM_API_URL`) | Server URL |
| `--json` | `CROWDVM_JSON=1` | One JSON object per line. On by default when piped, except for `exec`, `run`, `ssh`, `host` and `ssh-config --print`, which pass plain output through. `--json=false` forces text |
| `--org ORG` | `CROWDVM_ORG` | Run against this organization |
| `--profile NAME` | `CROWDVM_PROFILE` | Config profile |
| `--no-update` | `CROWDVM_NO_UPDATE=1` | Skip the newer-CLI check |
| | `CROWDVM_LABEL=K=V[,K=V]` | Labels every sandbox `new`, `run` and `fork` create. `stop` and `delete` then refuse a sandbox without these labels (`CROWDVM_LABEL= crowdvm stop|delete ID` goes ahead anyway) |

The API key comes from `CROWDVM_API_KEY`, else the profile, else `CROWDVM_TOKEN` /
`ASCII_TOKEN`.

Exit codes: 0 ok, 1 error, 2 usage error, 124 command timed out, 130 interrupted;
`exec` and `run` exit with the remote command's code. In JSON mode an error is the last
stdout line, `{"event":"error","error":...,"code":...,"status":...,"details":...}`; in
text mode it is `error: MESSAGE (CODE, HTTP STATUS)` on stderr.

## Lifecycle

```sh
crowdvm new [flags]                 # create and wait until ready; --json=false prints only the id
crowdvm list [--all] [--filter rsp] [--label K=V] # alias ls; groups: r up, s stopped, p pending, t stopping, e error
crowdvm info [ID]                   # state, size, IP, desktop, TTL
crowdvm stop ID [--wait] [--force] [--status OP_ID] [-y]   # returns at once; --wait waits for stopped
crowdvm resume ID [flags]           # --type/--environment/--no-env change a stopped sandbox
crowdvm delete ID [-y] [--no-wait|--wait] # alias rm; scripts must pass --yes; waits up to 10 s for the place to be free
crowdvm deletion status OPERATION_ID
crowdvm fork ID [flags]             # copy of the disk (a running sandbox is copied live); --wait waits until ready
crowdvm extend ID (--hours H | --ttl SECONDS | --no-auto-stop)
crowdvm recover ID                  # power-cycle a sandbox that does not respond
crowdvm rename ID NAME
crowdvm subdomain ID LABEL          # DNS label of hosted URLs (<label>-<port>.<domain>)
crowdvm share ID / crowdvm unshare ID   # org sandboxes: shared with members / private
crowdvm usage ID [--since T] [--until T]  # machine time and credits used
```

`new` flags:

| Flag | Meaning |
|---|---|
| `--type small\|default\|large\|xlarge\|8c10g` | Machine size; `<vcpu>c<GB>g` is a custom shape |
| `--ttl SECONDS` | Auto-stop after this many seconds from start (default 3600) |
| `--no-auto-stop` | Never stop automatically |
| `--name NAME` | Display name |
| `--label KEY=VALUE` | Label (repeatable), added to the `CROWDVM_LABEL` labels |
| `--from NAME\|CODE` | Start from a saved snapshot or share code |
| `--count N` | With `--from`: create N sandboxes at once (prints the ids, does not wait until they are ready) |
| `-e, --env KEY=VALUE` | Per-sandbox variable (repeatable) |
| `--environment NAME` | Environment to start from (`crowdvm env list`) |
| `--no-env` | Give the sandbox none of your secrets (use it for untrusted code) |
| `--file SANDBOX_PATH=LOCAL_FILE` | Write a file before ready (repeatable) |
| `--setup-file SCRIPT` | Local shell script run once after ready (64 KB) |
| `--host PORT` / `--host PORT:public` | Host a port (repeatable) |
| `--no-snapshots` | Never snapshot; stopping erases the sandbox |
| `--snapshots` | Snapshot even when the account default is off (`crowdvm config set snapshots off`) |
| `--no-monitoring` | Keep no command output, process list or metrics |
| `--no-wait` | Return once the create is accepted |
| `--personal` | Bill your personal account even when an org is active |
| `--visibility private\|shared` | Org sandboxes |
| `--fleet prefix=P,label=K=V,max=N,vcpus=N,ttl=8h` | The sandbox's own key may also create and manage sandboxes named `P…` / labeled `K=V`, within the caps (needs your login or an admin key) |
| placement flags | See [Placement](#nodes-and-placement) |

`fork` takes `--name`, `--wait`, `--label`, `-e/--env`, `--environment`, `--no-env`, `--ttl`,
`--no-auto-stop`, `--snapshots`, `--no-snapshots`, `--no-monitoring`, `--type` and the
placement flags. `run` also takes `--label`.
`resume` takes `--no-wait`, `-e/--env`, `--environment`, `--no-env`, `--ttl`,
`--no-auto-stop`, `--type` and the placement flags.

## Run work

```sh
crowdvm exec [ID] [flags] [--] COMMAND...
crowdvm run [flags] [--] COMMAND...
crowdvm history ID [COMMAND_ID] [--limit N] [--mode M] [--stderr] [-f]
crowdvm ps ID                       # processes, busiest first
crowdvm ssh [-t] ID [--] [COMMAND...]
```

`exec`: one argument is a shell command line; more arguments run as argv. Commands run
as `user` in `/home/user`. Stdin is not passed (use `crowdvm ssh ID -- CMD` to pipe
data in). Ending the CLI (Ctrl-C, a killed terminal) stops the remote command, except
with `--detach`.

| Flag | Meaning |
|---|---|
| `--timeout N` | Stop after N seconds and exit 124. Default 30. `0` = no limit |
| `--cwd DIR` | Working directory, relative to `/home/user` |
| `--push DIR` | Push this local directory first and run in it |
| `--stream` | Print output as it is written |
| `--detach` | Run in the background, print the process id (`.processId` in JSON; the bare number with `--json=false`) |
| `--status PID` | Status and log tails of a detached process: `.status` (`running`, `exited`, `lost`), `.exitCode`, `.stdout`, `.stderr` |
| `--attach PID` | Print a detached process's output from the start and follow it; exits with its exit code. Interrupting it leaves the process running |
| `--kill PID` | Stop a detached process and its children |

`wait ID PID...` returns the moment those detached commands end, prints the last
`--lines N` (20) of their output and exits with their exit code. `wait ID --until CMD`
waits until a shell command succeeds in the sandbox. `--timeout N` gives up after N
seconds with 124, also without a connection; waiting never stops a command.

Commands and `push` survive cut connections and a restarting server: the CLI reconnects
for 10 minutes (`CROWDVM_PATIENCE=SECONDS`). Until a command has started, `exec` tries for
100 seconds, or for `--timeout` if you set a shorter one. Exit code 125 of `exec`, `run` and
`wait` is an error of CrowdVM, not of the command. After 125 the command may still run;
the message tells how to get its result.

`run` creates a sandbox, optionally pushes, runs with live output, prints time and
credits, deletes the sandbox, and exits with the command's exit code. Ctrl-C deletes the
sandbox. It takes no periodic snapshots, so it uploads no backups. Flags: `--push DIR`,
`--cwd DIR`, `--timeout N`, `--keep` (keep it; it stops 15 minutes later and snapshots
as usual), `--from`, `--type`, `-e/--env`, `--environment`, `--no-env`, `--personal`,
placement flags.

`history --mode` takes `commands`, `process`, `sync`, `stream` or `detached`.
`--limit` max 100 (default 20).

## Files

```sh
crowdvm push ID DIR [--to PATH]     # one-way git-aware copy; default /home/user/<dir name>
crowdvm scp [-r] [--api|--ssh] SRC... DST # ID:/path is the remote side; relative = /home/user; -r --api packs a folder
crowdvm ssh-config ID [--print]     # writes ~/.ssh/crowdvm/<id>.conf
crowdvm tunnel ID PORT              # stdin/stdout to 127.0.0.1:PORT (ssh ProxyCommand)
```

`push` in a git repository sends tracked files and untracked files that `.gitignore`
does not exclude (no `.git`, no `node_modules`, no ignored `.env`); elsewhere it sends
everything. A repeated push below `/home/user` uploads only the changes. It replaces files.
It deletes a file only if this directory was the last to push there, pushed that file, does
not have it any more, and nobody changed it in the sandbox. While a command runs in that
folder it deletes nothing; a later push does. It says how many files it deleted
(`.deleted` in JSON) and names those it leaves although they are not in the push any more.
A file can stay for good after a restore of the sandbox to an older state. `scp` uses the system `scp`, or the
API with `--api` or when `scp` is missing. `push` goes on after a cut connection; `scp` has
to be repeated.

After `ssh-config`, add `Include crowdvm/*.conf` at the top of `~/.ssh/config` once;
then `ssh <id>`, `scp file <id>:`, `rsync` and VS Code Remote-SSH work.

## URLs and ports

```sh
crowdvm host [ID] PORT [--public|--private] [--title T] [--localhost]
crowdvm host list [ID] [--all]      # alias ls; --all includes hidden ports
crowdvm host url [ID] PORT [--public] [--localhost]   # full URL, hosting first if needed
crowdvm host hide [ID] PORT         # take the URL down; the token is kept
crowdvm forward ID --remote PORT [--local PORT] [--bind ADDR]   # alias port-forward; runs until stopped
crowdvm forward ID --reverse --local PORT   # this machine's port at 127.0.0.1:PORT in the sandbox
crowdvm direct-ports ID [PORT[/udp]...] [--clear]   # raw TCP/UDP ports on the node's LAN address
crowdvm subdomain ID LABEL
```

- URLs: `http://<label>-<port>.<domain>/` (label = subdomain, or the id with `_` → `-`)
  and `http://<server>/p/<id>/<port>/`. The CrowdVM server serves them, so they open
  from wherever the server is reachable (the team's LAN or Tailscale).
- Private URLs carry `?_token=`. `--public` drops the token. Running `host` again
  returns the same URL.
- Ports 22, 5900-5902, 6080 and 7070 cannot be hosted. 50 hosted ports per sandbox.
- `--localhost` is accepted for Boat compatibility; the proxy reaches `localhost` and
  `0.0.0.0` services either way.

## Snapshots

```sh
crowdvm snapshot ID NAME [--no-wait]   # save under NAME (replaces an older NAME)
crowdvm snapshot list                  # alias ls
crowdvm snapshot info NAME
crowdvm snapshot rm NAME               # alias remove
crowdvm snapshot share NAME            # secret share code, shown once
crowdvm snapshot shares NAME
crowdvm snapshot unshare NAME SHARE_ID
crowdvm snapshot latest ID             # newest automatic snapshot of a sandbox
crowdvm snapshot tree SNAPSHOT_ID      # files and sizes
crowdvm snapshot pull SNAPSHOT_ID|ID -o DIR [--path P]...   # works while stopped; /home/user → DIR/home_user/, volumes → DIR/docker/
crowdvm snapshot delete SNAPSHOT_ID... [-y] | crowdvm snapshot delete --all SANDBOX_ID [-y]
crowdvm snapshots [ID] [--all] [--limit N]   # snapshots of all sandboxes, or of one
crowdvm new --from NAME|CODE [--count N]
```

## Environments

Environments hold what a new sandbox starts with: repositories, variables, secret files,
credentials. Each change is a new version. Not the same as `new --env KEY=VALUE`.

```sh
crowdvm env list | info NAME | new NAME | rename NAME NEW | rm NAME | default NAME
crowdvm env set-var NAME KEY[=VALUE]        # value from stdin when omitted
crowdvm env rm-var NAME KEY
crowdvm env set-file NAME PATH [--from LOCAL_FILE]   # else stdin
crowdvm env rm-file NAME PATH
crowdvm env add-repo NAME REPO [--branch B] | crowdvm env rm-repo NAME REPO
crowdvm env set NAME [--secrets B] [--github B] [--agents-credentials B] \
  [--crowdvm-credentials B] [--safe-for-third-parties B] [--proxy-ai-credentials B] \
  [--credential-profile P]                  # B = true|false
crowdvm env upgrade NAME [--sandbox ID]...  # move running sandboxes to the latest version
crowdvm env access NAME [--everyone | --only EMAILS | --add M | --remove M]
crowdvm repos [--query Q]
crowdvm repos sources [add --kind github|gitlab|gitea|git --token T [--base-url U] [--api-url U] [--name N] | rm SOURCE_ID]
```

`--crowdvm-credentials true` gives sandboxes `CROWDVM_API_KEY`, so the in-sandbox CLI
can manage its own sandbox.

## Integrated agents

```sh
crowdvm prompt [ID] MESSAGE [flags]
crowdvm events [ID] [-f] [--convo C]...
crowdvm steer [ID] MESSAGE [--convo C]
crowdvm interrupt [ID] [--convo C]
crowdvm conversations [ID]          # alias convos
```

`prompt` flags: `--provider claude|codex|opencode|pi|...`, `--model M`,
`--reasoning-effort none|low|medium|high|xhigh|max`, `--fast`, `--new`,
`--resume CONVO_ID|current`, `--attach FILE` (repeatable, saved under
`~/attachments`; alias `--image`), `--no-wait`, `--local-login[=auto|subscription|api-key]`
(this machine's own Claude/ChatGPT login or API key for this turn; needs `--provider`;
env `CROWDVM_LOCAL_LOGIN`). Without `--new`/`--resume` it continues
this profile's current conversation on that sandbox. `--conversation` is an alias of
`--convo`. `prompt` prints the agent's events until the turn ends (JSON Lines when
piped, text with `--json=false`) and exits 1 when the turn failed, 130 when it was
interrupted. Ending the CLI does not stop the turn; `crowdvm interrupt` does.

AI credentials:

```sh
crowdvm ai profiles [--org-only]
crowdvm ai profile new NAME [--copy-from P] | rename P NEW | rm P | default P
crowdvm ai profile set-key P CREDENTIAL [VALUE]       # e.g. anthropic-api-key; stdin when omitted
crowdvm ai profile sign-in P CREDENTIAL [TOKEN] [--label L] [--account-id A] [--region R]
crowdvm ai profile set-api P NAME --base-url URL [--value V]
crowdvm ai profile rm-key P CREDENTIAL | rm-api P NAME
crowdvm ai profile access P [--everyone | --only EMAILS | --add M | --remove M]
crowdvm ai accounts CREDENTIAL | add-account CREDENTIAL [VALUE] | switch CREDENTIAL ACCOUNT | forget-account CREDENTIAL ACCOUNT   # --profile P
crowdvm ai proxy [on|off]
crowdvm ai block ID | crowdvm ai unblock ID
crowdvm ai usage [ID] [--days N]
```

## Desktop

```sh
crowdvm desktop ID [--no-open] [--public]    # noVNC URL with a token
crowdvm browser ID [--no-open] [--profile /abs/chrome-dir]   # only Chrome, no desktop
```

Inside the sandbox: `DISPLAY=:0`, `ascii-record-desktop start FILE.mp4 | stop | status`.

## Nodes and placement

```sh
crowdvm nodes                       # machines in the pool, with benchmark categories
crowdvm nodes info NODE_ID
```

Placement flags (on `new`, `fork`, `resume`, `run`):

| Flag | Meaning |
|---|---|
| `--gpu` | Shared Vulkan and OpenGL for rendering, no CUDA (`placement.sharedGpu: "vulkan"`) |
| `--gpu=opengl` | OpenGL is enough, so Windows nodes also qualify (`placement.sharedGpu: "opengl"`) |
| `--whole-gpu` | Exclusive VFIO access only for CUDA or benchmarks that need repeatable speed (`placement.gpu: true`) |
| `--nested` | Nested virtualization (KVM inside the sandbox) |
| `--min-tier bronze\|silver\|gold\|platinum` | Minimum node tier |
| `--category DIM=LEVEL` | Minimum benchmark level, e.g. `cpu=high` (`low\|medium\|high\|extreme`; repeatable) |
| `--node ID\|NAME` | This node |
| `--node-label KEY=VALUE` | Node label that must match (repeatable) |
| `--fail-fast` | Fail with `no_ready_machine` instead of waiting |

Choose one GPU flag. A whole GPU blocks others even when idle until you stop
or delete the sandbox. Prepare elsewhere and delete it right after the job.
The usual 15-minute wait limit rises to 12 hours for a whole GPU. `new` shows
your place (`gpuQueuePlace`). The sandbox starts automatically, then its timer starts.
Watch stderr for a pending move (`gpuMoveAt`, files stay but processes end) or
a reminder that someone needs your whole GPU (`gpuWantedSince`).

Node administration (`nodes drain|undrain|remove|update|join-token|join-tokens`) is for
admins; `crowdvm admin ...` holds the server administration commands.

## Account, keys, settings

```sh
crowdvm status [--check]            # server, account, config paths; --check exits 1 if signed out
crowdvm login [--server URL] [--api-key K | --key-stdin | --email E [--code C] | --username U --password-stdin]
crowdvm login --json                # no terminal: prints URL and code, then: crowdvm login --wait
crowdvm logout
crowdvm onboard [--for own|others] [--email E] [--server URL]
crowdvm limits [--all]              # start limits, active sandboxes, credits, fitsNow per size
crowdvm credits                     # alias wallet
crowdvm credits transfer --to WALLET --amount N [--from WALLET]
crowdvm billing [--all] | billing plan | billing extra-starts on|off [--monthly-cap N]
crowdvm notices [--all] | notices dismiss [ID] [--all]
crowdvm dashboard [--no-open]       # one-time 15-minute signed-in link
crowdvm api-key create NAME [--preset read-only|full-sandbox|ci|admin | --actions A,B] [--ttl 90d] [--sandbox ID]... [--env ENV_ID]...
crowdvm api-key create NAME --fleet prefix=P,label=K=V,max=N,vcpus=N,ttl=8h [--ttl 1d]  # only creates and manages its fleet
crowdvm api-key list [--all] | revoke ID | rotate ID | usage ID [--verbose]
crowdvm org [list|status|switch ORG|create NAME|members|invite [EMAIL] [--role R]|join CODE|...]
crowdvm config list | get KEY | set KEY VALUE | unset KEY | path   # keys: server, profile, current, user, snapshots
crowdvm config set snapshots off     # account default: new sandboxes take no snapshots, so stopping (or auto-stop) erases them
crowdvm webhook create URL [--event E]... [--name N] | list | get ID | update ID | rotate ID | remove ID
crowdvm data-retention [status | enable -y]
crowdvm telemetry [set ENDPOINT [-H k=v]... | unset]
crowdvm ci [connect|repos|job|logs|public|unlink]   # GitHub Actions on CrowdVM
crowdvm feedback [MESSAGE]
crowdvm agent-instructions          # alias agents-md; short AGENTS.md / CLAUDE.md rule
crowdvm skill install [--agent A]... [--project DIR]   # this skill, for claude, codex, opencode, cursor, agents
                                    # a CLI update refreshes installed copies by itself
crowdvm skill path                  # where it is (or would be) installed
crowdvm shell-init bash|zsh|fish|powershell
crowdvm completions [bash|zsh|fish|powershell]
crowdvm self-update [--check] [--force]
crowdvm version
```
