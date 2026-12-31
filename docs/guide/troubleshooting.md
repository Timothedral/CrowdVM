# Troubleshooting

Start with these three commands. They answer most questions:

```sh
crowdvm status          # which server, which account, which config file
crowdvm notices         # what the server wants you to know: low credits, stopped or failing sandboxes, full disks
crowdvm nodes           # which nodes are online, how full they are
```

Every API error has a `code`. The CLI prints it, and `--json` puts it in the last line.

## Sandboxes

**`crowdvm new` waits and nothing happens.** No online node has room for the size
you asked for. Without `--fail-fast` the server usually waits up to 15 minutes for capacity
(`waitingForCapacity: true` in `crowdvm info`). Try a smaller `--type`, drop
placement flags (`--gpu`, `--min-tier`, `--node`), or stop sandboxes you no longer
need. `crowdvm nodes` shows free capacity.

**`crowdvm new --whole-gpu` shows a place in line.** The sandbox starts on its
own when a card is free. The [queue](sandboxes.md#waiting-for-a-whole-gpu) can
take up to 12 hours. For rendering, use `--gpu` instead.

**The sandbox is `degraded`.** The node stopped hearing from the VM (three missed
health checks), or the node itself answers slowly. It often recovers by itself. If not:
`crowdvm recover ID` power-cycles it.

**The sandbox is `error` after its node went away.** It continues when the node is
back, however long that takes; work since the last save is only there. To go on without it,
run `crowdvm stop --force ID`, then `crowdvm resume ID`: it starts elsewhere from the last
save. Commands and `resume` answer `node_offline` with the node's name and since when it
is away. With snapshots off there is no save: wait, or give it up with `crowdvm delete ID`.
Work that is easy to repeat can go on in a new sandbox meanwhile.

| Code | Meaning | Fix |
|---|---|---|
| `sandbox_starting` | Still booting | Retry; `crowdvm exec` has done so for a minute already |
| `sandbox_securing` | The server removes secrets before handing the sandbox over (`--no-env`, a saved snapshot from someone else) | Retry; after 3 failures the sandbox goes to `error` |
| `machine_not_running` | Stopped | `crowdvm resume ID` |
| `snapshot_data_expired` | The stopped sandbox's snapshots were deleted (or expired), so there is no disk to resume or fork | Deploy a saved snapshot or create a new sandbox |
| `resume_failed` | The sandbox is in `error` and never completed a snapshot, and its node is away or lost its machine; a resume would boot an empty disk | `crowdvm recover ID` once the node is back |
| `machine_class_plan_required` (403) | An admin's size policy does not allow this `--type` | Pick a size from `crowdvm limits`, or ask an admin |
| `org_suspended` (403) | An admin suspended the organization; it cannot start sandboxes | Ask an admin; personal sandboxes still work |
| `no_ready_machine` | No capacity and `--fail-fast` was set | See above |
| `billing_required` (402) | The wallet is out of credits and the server enforces credits | Ask an admin for credits |
| `agent_outdated` | The node boots an old guest agent | Stop and resume the sandbox; the node owner updates `crowdvm-node` |
| `provider_not_configured` | `crowdvm prompt` for a harness without credentials | Add a key or sign-in under AI credentials, or `crowdvm ai` |
| `rate_limited` (429) | Too many requests or starts | Wait `retryAfterSeconds` |
| `fleet_limit_reached` (429) | A [fleet key](sandboxes.md#fleet-keys) is at its `max` or `vcpus` cap | Stop or delete a fleet sandbox, or pick a smaller `--type` |
| `fleet_name_required`, `fleet_label_required` (403) | A fleet key may only create or rename sandboxes inside its fleet | Use a name with the fleet's prefix; keep its labels |
| `api_key_fleet_expired` (403) | The fleet key's `ttl` has passed | Make a new fleet key |
| `fleet_environment_forbidden` (403) | A fleet key asked for an environment | Leave out `--environment`; fleet sandboxes start without one |
| `fleet_without_key` (400) | `new --fleet` with `--no-env` or an environment that withholds CrowdVM credentials | Pick an environment that passes them (`crowdvm env set ENV --crowdvm-credentials true`) |

## Connecting

**`crowdvm ssh` hangs or fails.** It runs OpenSSH through `crowdvm tunnel`, which goes
through the server. Check that `ssh` is installed and that `crowdvm exec ID -- true`
works. `crowdvm ssh-config ID` writes an entry for VS Code and `rsync`.

**The desktop says "Could not connect".** Desktop links work for 10 minutes and only
while the sandbox runs. Open the desktop again from the dashboard, or get a new link
with `crowdvm desktop ID`. A desktop that is still starting shows "Starting the
desktop session…" for up to a minute.

**Everything is slow while files are copied.** The server's network link may be full.
The server log then says `network link full` once a minute, with the measured rates and
round trips; an administrator can also ask for them with `GET /api/v1/admin/link`. The server slows the
transfers just enough that commands stay quick. It cannot do that for other programs on the
same link, nor behind a reverse proxy on its own host. `crowdvm-server serve --pace-link=false`
(or `CROWDVM_PACE_LINK=0`) turns it off.

**Something is slow and you want to know what.** An administrator runs

```sh
crowdvm admin diagnostics --since 24h                          # a summary
crowdvm admin diagnostics --since 7d --json > diagnostics.jsonl  # the records
```

It shows how full the server's network link was and what filled it (`exec`, `files`,
`tunnel` for ssh and scp, `web` for public URLs, `egress` for sandboxes' internet traffic,
`snapshot`, `image`, `download`), how long small messages took to each node, how much of
the booked CPU and memory sandboxes used, how long each step of a boot took and why boots
failed, and how fast nodes moved snapshots. The network card's figures include all programs
on that machine: where they are far above CrowdVM's own traffic, something else fills the
link. The records are in `<data dir>/diagnostics`, one file a day, 30 days and 256 MB at most.
They hold no commands, paths, addresses or sandbox names. `--diagnostics=false` (or
`CROWDVM_DIAGNOSTICS=0`) turns them off.

## Public URLs

| Symptom | Cause | Fix |
|---|---|---|
| 502 "Nothing answered on port N" | The app is not running, or listens on another port | Start it; `crowdvm ps ID` |
| "Blocked request. This host is not allowed." | Vite rejects the Host header | Add the domain to `server.allowedHosts`, see [Public URLs](public-urls.md#dev-servers-that-check-the-host-header) |
| The `nip.io` name does not resolve | No public DNS, or the router blocks answers with private IPs | Use `--public-domain` with your own wildcard DNS, or the `/p/<id>/<port>/` URL |
| 401 on a private URL | The token is missing or the cookie expired | Open the full URL again: `crowdvm host url ID PORT` |
| 404 on a host-routed URL | The port is not hosted, or the label is wrong | `crowdvm host list ID` |

## Nodes

**The node does not show up or is offline.** Run `crowdvm-node status`. The node dials
the server URL from its config (`crowdvm-node config get server`); that address must
be reachable from the node, and it must match the server's `--public-url` host for
sandboxes to reach the server. Check the log: `journalctl --user -u crowdvm-node -f` on
Linux, `node.log` in the data directory on Windows.

**`log output blocked, lines dropped`.** The node does not wait for its log. When
journald or the disk under `node.log` falls behind, the node drops lines and logs how
many. The usual cause is a slow or stalling disk. Check `dmesg` for I/O errors and
timeouts.

**`/dev/kvm` permission denied.** `sudo usermod -aG kvm $USER`, log out and in again,
then restart the node. Without KVM the node runs VMs in software and is ranked bronze.

**Windows VMs are very slow.** Turn on "Windows Hypervisor Platform" in Windows
features and reboot. `crowdvm-node bench` then reports `whpx` as the accelerator.

**A Windows node gets no `--nested` sandboxes.** Install QEMU 11.2 or newer and restart
the node. The node also needs Windows 11 and an Intel CPU. On AMD, VMs inside sandboxes
crash too often. Sandboxes already running get `/dev/kvm` the next time you stop and
resume them.

**No base image.** A node without the image downloads it from the server before the
first boot. If the server has none either, build it on one node and push it
(`crowdvm-node image build`, then `image push`); see
[Getting started](getting-started.md#3-add-a-node-on-linux).

**The node refuses sandboxes although it looks idle.** A new sandbox needs at least 13 GiB
left below the node's `disk` limit, and as much on the drive above `disk-reserve` (10G);
each running sandbox needs room to grow too (a stopped sandbox whose disk is already on the
node may still resume there). `crowdvm-node status` then prints `FULL, no new sandboxes:`
with the reason. Free disk space or raise `disk`. A node that is paused, outside its
`schedule` or drained takes no new sandboxes either; `crowdvm-node status` says which.

**"No space left on device", but the sandbox's disk is not full.** Its node has reached the
disk space its owner lends (`crowdvm nodes`), or its drive is down to `disk-reserve`.
`df -h` in the sandbox shows what it can still write. Delete files in it: the space is free
again at once. Or go on elsewhere:
`crowdvm stop ID`, then `crowdvm resume ID --node <another node>`. The owner can raise
`disk` or free space on the drive.

**A sandbox shows `paused (node_disk_full)`.** The drive of its node is nearly full, by
sandboxes or by other files on that PC. Nothing is lost: free space there and it goes on by
itself within seconds. Until then calls into it answer `sandbox_paused`. To go on now on
another node, stop and resume it.

**`Uploads ... FAILING` in `crowdvm-node status`.** The node cannot store some
snapshots on the server. The line shows how many, and the server's error for the one
that has failed longest. `server blob store is full` means the server has no room for
that snapshot, and its operator has to free space. The periodic snapshots of running
sandboxes leave 5 % of the server's drive free (1 to 20 GiB), so that stops and saves still
find room; those leave 1 GiB. The node keeps the snapshot and tries it again every 5
minutes. Until it goes through, the server has no copy of the newest disk of that sandbox.
Snapshots that still fit are uploaded meanwhile.

**Sandboxes on my node fail with "boot timeout".** The guest did not answer within 3
minutes. Usually the disk is saturated and the console stops at "formatting the
encrypted data partition". Check with `iostat -x 5` or `cat /proc/pressure/io`. While
the disk stalls, and for an hour after two boot timeouts within 2 hours, the scheduler
sends new sandboxes to other nodes first. A faster disk, or a separate one for the
node's data directory, fixes it.

**"cannot keep the machine awake: logind refuses the sleep inhibitor".** The node
runs without a login session, so logind does not let it block sleep. It logs this
once and goes on hosting. Add the polkit rule from [Node owners](node-owners.md#day-to-day)
(it takes effect within 10 minutes), or mask sleep on a server that should never
sleep: `sudo systemctl mask sleep.target`.

**A sandbox's disk is slower than the node's drive.** The node owner may have set a disk
budget (`disk-mbps`, `disk-iops`). Each sandbox gets the share of it that its vCPUs are
of the node's, so a larger size gets more.

**Sandboxes fail with "boot timeout" on a node with a disk budget.** Each sandbox's share
of `disk-mbps`/`disk-iops` is too small to read its system in time. The node warns
about this at start. Raise the budget, set it to `off` or lower `cpus`, then restart
the node ([Capacity](node-owners.md#capacity)).

**My disk is rated "low" although the benchmark wrote fast.** The node saw writes
wait on the disk for a whole minute and rates it by the rate it wrote then
(`sustained` on the node's page, `crowdvm-node open`), or the disk's flushes took long
(`flush p99`).
Drives with a write cache in front of slow flash (QLC, DRAM-less) do this once the
cache is full. The rating comes back a week after the disk last fell that low. A
faster disk, or a separate one for the node's data directory, fixes it: run
`crowdvm-node bench` after the move
([Node owner guide](node-owners.md#benchmark-categories-and-tier)).

**The node logs "sandbox disks use the host page cache".** The data directory's
filesystem refused direct I/O (some tmpfs, overlay, ecryptfs and ZFS setups), so heavy
writes in one sandbox can stall the others and your machine. Move the data directory to
ext4 or XFS. See [Capacity](node-owners.md#capacity) for `disk-cache` and
`disk-aio`.

**A sandbox cannot reach a service on my LAN.** That is the default egress policy.
The node owner can open single addresses with `crowdvm-node config set net.allow`
([Node owner guide](node-owners.md#network-policy)).

## The CLI

**`not_signed_in`.** `crowdvm login`, or set `CROWDVM_API_BASE` and `CROWDVM_API_KEY`.

**Several servers or accounts.** Use profiles: `crowdvm login --profile work`, then
`--profile work` or `CROWDVM_PROFILE=work` per command.

**"A newer crowdvm is available".** Run `crowdvm self-update`. It installs the
server's build only when it is newer than yours. `--no-update` silences the check.
