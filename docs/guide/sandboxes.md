# Sandboxes, snapshots and forks

A sandbox is a full Ubuntu 24.04 VM with its own kernel and disk. User `user`, home
`/home/user`, passwordless `sudo`, Docker, a desktop, Chrome, VS Code, Node.js, Bun,
Python, Rust, `gh`, Claude Code, Codex and OpenCode. Ids look like `bx_qzdsd908dm`.

`/home` is an overlay on the files of the image. Swap files, file handles (an NFS export)
and `O_TMPFILE` do not work there. Put those files below `/var/lib/containers`, which is a
plain ext4 file system: `sudo fallocate -l 4G /var/lib/containers/swapfile`.

## Lifecycle

```
new ──▶ provisioning ──▶ ready ⇄ running ──stop──▶ archiving ──▶ archived ──resume──▶ provisioning …
                                    │
                                    └──fork──▶ (a new sandbox)
```

| Command | What happens |
|---|---|
| `crowdvm new` | The scheduler picks a node with room and boots the base image (or `--from` a saved snapshot). Waits for capacity unless `--fail-fast`. |
| `crowdvm stop ID` | The guest runs `~/.crowdvm/pre-stop` (or `~/.boat/pre-stop`) if it exists, stops Docker containers, syncs, and the VM is frozen and powered off. The OS does not shut down and other programs get no signal. The disk becomes a snapshot and the node is free again. |
| `crowdvm resume ID` | Boots the latest snapshot on any node with room. The chain is copied to that node if it does not have it. |
| `crowdvm fork ID` | Copies a sandbox from its newest state. Forking a running sandbox takes a live snapshot (the filesystem freezes for about 80 ms) and starts the copy on the same node. |
| `crowdvm recover ID` | Power-cycles a sandbox that does not answer. |
| `crowdvm delete ID` | Erases the sandbox and its snapshots. |

If no machine has room, `--fail-fast` names each machine and says why. For example:

> No machine has room for a 12c24g sandbox right now: ai-box: 8 of 60 vCPUs free, 12 needed; laptop is offline.

`stop --force` skips the pre-stop hook and Docker and keeps only the last snapshot
that succeeded.

**When a stop is refused.** A stop saves the disk before it changes anything in the
guest. If that save fails, the stop is refused: the sandbox stays `ready` and usable with
its work on its disk, the stop shows `failing` (`crowdvm info ID` → `stop.status`), and the
server retries it by itself. You are not billed meanwhile (`billingPaused` in
`crowdvm info`). A resume cancels the stop; `stop --force` stops at once with the last
good snapshot; after 3 days of failed saves the stop is forced (you get a notice one day
before). A sandbox that stops answering is not billed either until it answers again.

A sandbox whose snapshots you deleted cannot be resumed or forked
(`409 snapshot_data_expired`); CrowdVM never boots an empty disk in its place.

A resume during `archiving` cancels the stop when the VM still runs. If a node goes
offline, its sandboxes wait for it and continue when it is back (see Snapshots).

## Auto-stop

A sandbox stops 1 hour after it was created or resumed (`--ttl SECONDS`, up to 30
days). A running agent prompt moves the deadline forward. Commands, SSH and services do
not. Change it while it runs with `crowdvm extend ID --hours 4`; turn it off with
`--no-auto-stop` (on `new`, `resume` or `extend`). Forgotten always-on sandboxes keep
holding a node, so use this sparingly.

## When the owner takes the machine back

Even with `--no-auto-stop`, the owner can take the machine back at once or give
you time to finish. During that time, every command that uses the sandbox prints
a warning with the deadline on stderr, even with `--json`. A warning that arrives
during `crowdvm wait` ends the wait early with exit code 124. The job keeps running.
If you start another wait while the warning is in effect, it keeps waiting.

Finish or save your work before the deadline. The sandbox moves to another node.
Files stay, but all processes end. To move sooner, run
`crowdvm stop ID && crowdvm resume ID`. A sandbox created with `--node` can't move:
it stays stopped. The first command after the move reminds
you to restart your jobs. If no node has room, the sandbox stays stopped and
you get another notice.

**Without snapshots**, the sandbox and its files are erased at the deadline.
Copy out anything you need as soon as you see the warning.

## Snapshots

The node takes a snapshot of the disk at every stop, and one a day while a sandbox runs.
Each snapshot stores only the blocks that changed. Resume and fork always use the newest
snapshot; there is no point-in-time restore.

The disk of a stopped sandbox stays on its node for an hour before a copy goes to the
server, because most are resumed or deleted by then. What needs the copy earlier gets it at
once: a resume or fork on another node (it waits for the copy), a named save, a node that
is drained or evacuated. If the node goes offline before the copy is made, the sandbox can
start again once the node is back; `resume` then says which node that is.

The work since the last snapshot, up to a day of it, is only on the node. Before
something you can't lose, take one yourself: `crowdvm snapshot ID NAME`. If the node
goes offline, the sandbox waits and continues when the node is back, however long that
takes. It never goes back to an older save by itself. When you don't want to wait:
`crowdvm stop --force ID`, then `crowdvm resume ID` starts it elsewhere from the last
save, without the newer work. A sandbox that was never saved has nothing to go on from:
wait for its node, or delete it.

Not saved: `/tmp`, `~/.cache`, the system journal, the Docker build cache, and paths
matched by a `.crowdvmignore` file (gitignore syntax; `.boatignore` and `.boxignore`
work too). Everything else on the disk is saved, including Docker images, volumes and
changes under `/etc` and `/usr`.

`--no-snapshots` turns snapshots off: stopping such a sandbox erases it. `crowdvm run`
sandboxes take no periodic snapshots, since they are deleted when the command exits
(with `--keep` they snapshot like `new` sandboxes).

Snapshot uploads can fill a slow server uplink. If your sandboxes are throwaway, turn
snapshots off for all your new sandboxes once:

```sh
crowdvm config set snapshots off      # on again: crowdvm config set snapshots on
```

Like `--no-snapshots`, this means stopping such a sandbox, also by the TTL auto-stop,
erases it. `new` and `fork` print a reminder when a sandbox starts with snapshots off.

This is an account setting on the server (`PATCH /api/v1/account-settings` with
`{"newSandboxSnapshots": false}`), so it covers the CLI, the SDKs and agents alike.
`new --snapshots` or `"snapshots": true` in a request still turns them on for one sandbox,
and `--no-snapshots` turns them off when the default is on.

Read files from a stopped sandbox without resuming it:

```sh
crowdvm snapshot latest ID
crowdvm snapshot tree snap_...                          # files and sizes
crowdvm snapshot pull snap_... -o ./restore --path /home/user/project
```

## Saved snapshots

A saved snapshot is a named copy of a sandbox's disk that you can start new sandboxes
from. Use it for a prepared stack: dependencies installed, databases seeded.

```sh
crowdvm snapshot ID web-stack                 # save
crowdvm new --from web-stack                  # start from it
crowdvm new --from web-stack --count 5        # five at once
crowdvm snapshot list
crowdvm snapshot rm web-stack
```

To give a saved snapshot to another account, make a share code. The code is shown once:

```sh
crowdvm snapshot share web-stack              # prints the code
crowdvm new --from <code>                     # the other account
crowdvm snapshot unshare web-stack <shareId>  # revoke
```

When another account (or another member of your organization) starts from your saved
snapshot, the server removes your secrets before the sandbox becomes ready: Claude,
Codex and GitHub logins, SSH keys, the CLI token, environment secret files and repo
clones. Everything else on the disk, including files you wrote yourself, is copied as
is. Check a snapshot for keys and tokens in your own files before you share it.

## Environments

An environment is what a new sandbox starts with: variables, secret files, git
repositories with setup scripts, registry logins and AI credentials. Manage them with
`crowdvm env` or in the dashboard under Environments. `crowdvm new --environment NAME`
picks one; `--no-env` passes nothing in.

## Fleet keys

A fleet key creates and manages only some of your sandboxes: those whose name starts
with a prefix, those with certain labels, or both. Use one for a driver that runs for
hours, starts a few sandboxes, works in them and deletes them, without handing it your
full key.

```sh
# The sandbox's own key (CROWDVM_API_KEY) may run up to 4 farm- sandboxes for 8 hours
crowdvm new --name driver --ttl 28800 --fleet prefix=farm-,max=4,ttl=8h
# then, inside it:
crowdvm new --name farm-1 --type large
crowdvm ssh-config ID; crowdvm extend ID --hours 2; crowdvm delete ID

# Or a key of its own, for a driver that runs somewhere else
crowdvm api-key create farm --ttl 1d --fleet prefix=farm-,label=job=7,max=4,vcpus=16
```

`--fleet` takes comma-separated parts; `prefix` or `label` is required:

| Part | Meaning |
|---|---|
| `prefix=P` | The name starts with `P` |
| `label=KEY=VALUE` | The sandbox has this label (repeatable) |
| `max=N` | At most `N` fleet sandboxes that are not stopped |
| `vcpus=N` | At most `N` vCPUs across them |
| `ttl=8h` | The fleet rights end then (default: when the key ends). A sandbox made with `crowdvm new --fleet` still stops after its own `--ttl` (default 1 hour) |

In its fleet the key can create, read, extend, rename, stop, resume and delete
sandboxes, run commands, copy files, use SSH and host ports. It cannot fork, save
snapshots, read or pick environments, make keys, or touch account, organization or
billing settings.

- A sandbox the key creates must match: a name without the prefix is refused, a
  sandbox without a name gets the prefix, and the fleet's labels are added.
- Sandboxes the key creates start without an environment: no secrets, logins or
  `CROWDVM_API_KEY` (as with `--no-env`).
- The key cannot see your other sandboxes, also not in `crowdvm list`, and cannot
  rename a sandbox into or out of its fleet. Labels cannot be changed after creation.
- Your own sandboxes that match are in the fleet too, and the key can read everything
  in them, including logins their environment put there. Other people's sandboxes
  never are.
- The fleet stays in one wallet: a personal key creates and sees only personal
  sandboxes, an organization key only that organization's.
- The caps count every fleet sandbox that is not stopped, including ones in `error`.
  They bind the key, not you.
- The key can resume a sandbox only once its stop has finished; until then the API
  answers `sandbox_stopping`. `crowdvm resume` waits for it.
- With `crowdvm new --fleet`, the sandbox's key keeps its usual rights on its own
  sandbox and gains the fleet. Its own sandbox is never part of the fleet, even when
  its name matches. This needs your login or an admin key, and a sandbox that gets
  `CROWDVM_API_KEY`: not with `--no-env` or an environment that withholds CrowdVM
  credentials. Forks and copies of the sandbox do not get the fleet.

## Sizes

| Size | vCPU | RAM | Credits per hour |
|---|---|---|---|
| small | 2 | 4 GB | 0.5 |
| default | 4 | 8 GB | 1 |
| large | 8 | 16 GB | 2 |
| xlarge | 16 | 32 GB | 4 |
| custom, e.g. `8c10g` | 1–64 | 2–256 GB | 0.125 per vCPU + 0.0625 per GB |

A custom shape is `<vCPU>c<GB>g`: `crowdvm new --type 8c10g` asks for 8 vCPU and 10 GB of RAM.
Every size is priced by the same formula. A custom shape gets the disk of the smallest named
size that covers it (`8c10g` gets large's 111 GB). An admin size policy that allows `large`
also allows any custom shape up to 8 vCPU and 16 GB. CI labels take shapes too: `crowdvm-8c10g`.

Each size also has a disk size; `GET /api/v1/server` lists the sizes this server
offers. Change the size of a stopped sandbox with `crowdvm resume ID --type large`. A
larger size grows the disk; a smaller one keeps the larger disk. `df -h` in the sandbox shows
what it can still write: less than its size when its node has little space left.

### Size hints

CrowdVM measures RAM use inside each sandbox about once a second and keeps the
peak for 30 days per project. It uses these peaks to suggest a size for similar
jobs and never changes the size on its own. The server tells projects apart by
a hash of the git remote, not by name or path. Sandboxes created with
`--no-monitoring` skip these measurements.

`crowdvm run`, `stop` and `delete` print the hint for the sandbox they end, `new` the one
from at least two earlier sandboxes of the project. With `--json` it is the field `hint`.

## Tasks

Use `crowdvm task` for short builds, tests and linters. There is no size to
pick and nothing to delete. **Your command may run more than once.** Never use
a task to deploy, publish or run migrations.

```sh
crowdvm task --push . -- go test ./...
crowdvm task --push . --memory 4 --cwd web -- "npm ci && npm test"
```

Your tasks share spare sandboxes. A task starts a new one only when none of
your task sandboxes has enough free RAM.
Tasks run on Linux and Windows machines. Windows requires `crowdvm-node` 0.1.11 or later.
In our tests the first task took 4 to 13 seconds to start and later ones about
0.1 seconds. `crowdvm list` shows each as "crowdvm tasks". Each ends
about five minutes after the last task. While it exists, it costs the same
credits as an ordinary sandbox of its size.

Tasks use idle CPU and free RAM and book no vCPUs.

- If no machine has room, the CLI waits up to 15 minutes. Add `--fail-fast`
  to get `no_ready_machine` immediately.
- If an ordinary sandbox needs the room, the CLI restarts your command elsewhere
  up to three times. If it loses its place again, the CLI exits with 125.
- Tasks start with 1 GB of RAM unless you set `--memory`. If a task runs out,
  the CLI retries with twice as much RAM, up to 7 GB.

On a terminal you see stdout as the command runs. In a pipe or file you get
only the last attempt's stdout when it ends. Stderr appears immediately.
The CLI returns the command's exit code, 124 on timeout or 125 on a CrowdVM error.

With `--push`, a later task from the same directory can reuse build output in
the same sandbox. Concurrent tasks in that sandbox get separate folders but share processes,
a home directory, ports and your environment. Use `crowdvm run` or `crowdvm new`
for untrusted code, servers on fixed ports, GPUs or more than 7 GB of RAM.
Use `crowdvm new` if you need to copy results back.

## Shared CPU

`crowdvm new` and `crowdvm run` use free vCPUs first. When too few are free,
CrowdVM can start an ordinary sandbox on idle CPU without a flag. `fitsNow` in
`crowdvm limits` includes this room. The sandbox keeps its disk and snapshots.
CrowdVM never ends it to make room for another sandbox.

The node must have all the requested RAM and disk.
It needs at least one idle thread per two requested vCPUs. CrowdVM counts
sandboxes started in the last minute as using all their vCPUs. Together,
sandboxes on shared CPU can have at most as many vCPUs as the node lends.

Look for `"sharedCpu": true` in the sandbox JSON. When everyone wants the whole
CPU, each thread gets at most about a third of the CPU time a booked thread gets on
Linux. On Windows they get equal shares.

## Rendering with a shared GPU

`crowdvm new --gpu` gives you Vulkan and OpenGL while the node's screen
and other sandboxes keep using the GPU. If OpenGL is enough, use
`--gpu=opengl` to include Windows nodes too. Sharing gives you no
guaranteed speed or video memory. CUDA, OptiX and `nvidia-smi` are unavailable.

**OpenGL** works off-screen with EGL right away. OpenGL apps in a window
on the virtual desktop (Xvfb/VNC) still render in software.

**Vulkan** needs a driver. Inside the sandbox, install it and the tools to check it.

```sh
sudo apt-get update && sudo apt-get install -y mesa-vulkan-drivers
sudo apt-get install -y vulkan-tools
vulkaninfo --summary
```

Look for `Virtio-GPU Venus (<card>)` in the device list. `llvmpipe` is a software
renderer.

In a 1280×720 Vulkan test with a heavy pixel shader and 2 vCPUs, an Intel HD 520
laptop ran at 49 fps in the sandbox and 6 fps in software. A GTX 1050 Ti ran at
322 fps in the sandbox, 311 fps directly on the node and 7 fps in software.

## Waiting for a whole GPU

CrowdVM puts four sandboxes on one card before it uses the next, so more cards
stay free for whole GPU jobs.
For CUDA or benchmarks that need repeatable speed, `--whole-gpu` gives one
sandbox the card via VFIO. Even idle, it blocks everyone else until you stop
or delete it. Prepare elsewhere and delete it right after the job.

Requests wait in order of arrival for up to 12 hours. `crowdvm new` shows your
place in line (`gpuQueuePlace` in JSON). The sandbox starts automatically when
a card is free. Its auto-stop timer starts then. Use `--fail-fast` to skip the wait.

The next card in line takes no new sandboxes. After an hour of waiting, sandboxes
sharing that card get 10 minutes to save work. CrowdVM then stops them, saves
their disks and starts them on another shared GPU when one has room. Files stay.
All processes end. CrowdVM never moves sandboxes this way if snapshots are off.

Every `crowdvm` command for an affected sandbox prints the warning on stderr
(`gpuMoveAt` in JSON). If you hold a whole GPU and someone is waiting, each
command reminds you when they joined the queue (`gpuWantedSince`).

## Spare sandboxes

Use `--spare` only for work you can discard and restart, such as a test shard.

```sh
crowdvm run --spare --type 8c4g --push . -- make -j8 test
```

You can also use `crowdvm new --spare` or `"spare": true` in the API.

- A spare sandbox books no vCPUs and yields CPU to other work.
- A machine can run several spare sandboxes at once. Together they can have at most
  as many vCPUs as the machine lends (`cpus`). Nodes running `crowdvm-node` older than 0.1.12
  run only one at a time. Windows requires 0.1.11 or later.
- If an ordinary sandbox has to wait or the server refuses it for lack of room,
  the server suggests `--spare` when the same size fits on idle CPU time. Look for
  `fitsSpare: true` in the waiting sandbox or in the error's `details`.
- A spare sandbox starts only when at least a fifth of the machine's CPU is idle.
  If less is idle, the request waits or fails with `--fail-fast`. CPU time used by
  running spare sandboxes counts as busy.
- RAM and disk count in full. When an ordinary sandbox needs RAM, only as many spare
  sandboxes end as needed, first those waiting for tasks, then the newest. Their disks
  are erased. `crowdvm run --spare` exits with 125 if this happens. Copy results out as
  you go if losing them would hurt.
- Spare sandboxes have no snapshots, no GPU and no nested virtualization.
- An ordinary sandbox gets its room with `--fail-fast` too, and `fitsNow` in `crowdvm limits`
  counts that room as free.
- Each costs the same credits as an ordinary sandbox of its size.

## Watching a sandbox

- `crowdvm info ID`, `crowdvm ps ID` (processes, busiest first), `crowdvm history ID`
  (commands and their stored output, also while stopped).
- `crowdvm history ID --mode process` lists the output of the sandbox's other
  processes, one record per process, within about 30 s: ssh sessions (with or without
  a terminal) and what they leave running, processes an agent starts, systemd services
  and Docker containers. It keeps what they write to a terminal, a pipe or a socket
  (up to 64 KiB/s per process, 1 MiB bursts), not files or binary output. Commands
  run with `crowdvm exec` keep their own record and are not repeated here.
- The dashboard's sandbox page has a Metrics tab: CPU, memory, disk and I/O pressure
  for the last hour up to 7 days, from the 30-second samples the guest reports.
  `--no-monitoring` keeps none of this.
- `crowdvm desktop ID` opens the Linux desktop in your browser.
