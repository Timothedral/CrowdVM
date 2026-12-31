# Node owner guide

A node is a machine that lends CPU, RAM and disk to the pool. You decide how much,
when, and you can take it back at any time. Setup is in
[Getting started](getting-started.md#3-add-a-node-on-linux); this page covers
running a node.

## The local page

`crowdvm-node open` opens the node's page (`http://127.0.0.1:8421`) in your browser,
logged in. From there you pause and resume, set a schedule, change the shared
resources, see what runs on the machine and what it earned, and follow the steps to
leave the pool. Without the login the page is read-only.

`open` logs the browser in with a link that works once, within a minute. The CLI
authenticates with the control token in the data dir (`ui-token`, readable only by
you), so the page and `crowdvm-node config set` change the same settings. The page
changes only pause, schedule and shared resources; network, GPU, driver and server
settings stay with `crowdvm-node config set`. Delete `ui-token` and restart the node to
log out every browser and issue a new token.

The page listens on `127.0.0.1` only. If you set `ui-addr` to a LAN address, its
login and settings travel over plain HTTP; keep it on loopback.

## Benchmark, categories and tier

`crowdvm-node join` benchmarks the machine and sends the result to the server (with
`--skip-bench`, the first start does it). Run it again with `crowdvm-node bench` (`--quick` takes under 5 seconds and is less
accurate). It measures:

| Dimension | Measure | medium from | high from | extreme from |
|---|---|---|---|---|
| cpu | multi-thread work units/s | 8,000 | 20,000 | 60,000 |
| memory | total GiB | 8 | 32 | 128 |
| disk | write MB/s (see below) | 300 | 1,000 | 3,000 |
| network | min(down, up) Mbps to the server | 100 | 1,000 | 5,000 |
| gpu | VRAM GiB | 4 | 8 | 20 |

Below "medium" a dimension is "low". Disk is also "low" with less than 50 GiB free;
network is "none" when it was not measured; gpu is "none" without a GPU. For scale: a
Ryzen 7 5700X does about 43,000 CPU units/s, a 4-core laptop about 12,000.

The disk's write MB/s is its sequential write speed, with two limits. Many drives
write into a fast cache first (QLC and DRAM-less SSDs), so a short sequential test
says little about a busy sandbox.

- Flushes. The benchmark times random 64 KiB writes that each wait for the disk
  (fdatasync), 8 at a time next to 8 random reads. That is what a sandbox waits for
  when it saves a file. The p99 caps the write MB/s at 60,000 ÷ p99 in ms: 20 ms
  rates like 3,000 MB/s, 60 ms like 1,000, 200 ms like 300. Healthy SSDs measure 5
  to 15 ms, so their category does not change.
- Use. On Linux the node watches the disk that holds its data directory (the
  kernel's counters, no extra writes). When writes wait on the disk for a whole
  minute (writes in flight 90 % of it, waiting 50 ms on average), what it wrote per
  second caps its write MB/s. Short bursts, however deep, and minutes in which the
  disk trims (`fstrim`) do not count. The lowest
  such rate holds for a week after the disk last fell that low, also across
  `crowdvm-node bench --quick`; a full `crowdvm-node bench` drops it. A drive that
  drops to 50 MB/s once its cache is full is rated "low".

The node's page (`crowdvm-node open`) shows both (`flush p99`, `sustained`) without
running anything; `crowdvm-node bench` starts a new benchmark. A node updated from a
build without the flush test runs the disk test again once when it starts.

The overall **score** (0 to 1000) is a weighted mean: cpu 35 %, memory 20 %, disk 20 %,
network 15 %, gpu 10 %. Each part is log-scaled between a floor and a ceiling. Without
hardware virtualization the score is halved (software emulation) or quartered (none).

| Tier | Score |
|---|---|
| bronze | below 250, or no hardware virtualization |
| silver | 250 to 499 |
| gold | 500 to 749 |
| platinum | 750 and up |

Users ask for nodes with `crowdvm new --min-tier gold` or `--category cpu=high`. The
scheduler also places by `--gpu` (shared), `--whole-gpu` (VFIO), `--nested` (KVM
inside the sandbox), `--node` and `--node-label`. Set labels with `crowdvm nodes update <node> --label room=2 --label
gpu=a100` (this replaces all labels; `--label ""` removes them all).

## Statistics

Open **Statistics** in the dashboard sidebar (`/stats`). Select a machine to see only that one.
CPU and memory use include everything running on the machine. Booked amounts are sandbox reservations.
Ordinary sandboxes, spare sandboxes and tasks can use idle CPU even when all vCPUs are booked.
With **All** selected, each chart shows every machine as a band of its own colour, with its current amount below. Point at a chart to see the amounts at another time.
The page refreshes every 5 seconds. Starting with version 0.1.11, the server keeps one sample per minute for 7 days.

## Capacity

By default a node shares half its logical CPUs, half its RAM and half of the free disk
space. Change it with `join`/`run` flags or later:

```sh
crowdvm-node config set cpus 8
crowdvm-node config set memory 24G
crowdvm-node config set disk 300G             # or auto
crowdvm-node config set max-sandboxes 4      # default: cpus
crowdvm-node config get                       # all settings
```

`cpus`, `memory`, `disk` and `max-sandboxes` apply at once while the node runs. A lower
limit only keeps new sandboxes out; running ones are never stopped. Pass `""` to go back
to a default. Other settings (network, GPU, driver) apply after a restart: the local
page shows a Restart button when the node runs as an installed service, or use
`systemctl --user restart crowdvm-node` (on Windows, restart the service). Running
sandboxes keep running through the restart; the node picks them up again when it is
back. (A node installed before this behavior: `crowdvm-node update` brings its unit up
to date.)

These limits are what you lend. Within them the scheduler also watches your machine's
real load. While your own programs keep the CPU busy or use the memory, or programs
stall waiting for the disk (Linux I/O pressure), new sandboxes go to other nodes first,
and none start here while memory is short. When two boots time out on your node within
2 hours, new sandboxes go to other nodes first for the next hour. Running sandboxes
are not moved.

From `crowdvm-node` 0.1.15, `max-sandboxes` defaults to `cpus`. Even when all
`cpus` vCPUs are booked, ordinary sandboxes can start on [idle CPU](sandboxes.md#shared-cpu).
Older nodes require free vCPUs for ordinary sandboxes. The extra sandboxes can
have up to `cpus` vCPUs in total. They count in full toward RAM, disk and
`max-sandboxes`. Under full load their threads get about a third of the CPU time
of booked threads on Linux and the same share on Windows. On Linux each runs in
a systemd scope with a low `CPUWeight`, or without systemd at a niceness of 5.

From `crowdvm-node` 0.1.12, several [spare sandboxes](sandboxes.md#spare-sandboxes)
can run alongside the sandboxes that book your `cpus`. Together they have at most
`cpus` vCPUs. Each counts toward your RAM, disk and `max-sandboxes` limits.
Another starts only if at least a fifth of your CPU is idle. CPU time used by
running spare sandboxes counts as busy.

Spare sandboxes can keep your CPU busy and make your machine warmer and louder.
Your programs and the other sandboxes run only a little slower: when they want the whole
CPU, a spare sandbox gets a small part of it (7 to 16 % when measured).
On Linux, QEMU runs with `SCHED_IDLE` in a systemd scope with `CPUWeight=idle`.
Without systemd 252 or later only `SCHED_IDLE` is used. QEMU then stays behind
the other sandboxes but can share the CPU with programs in other cgroups.
On Windows (`crowdvm-node` 0.1.11 or later), QEMU runs at the lowest process priority.

Sandbox RAM is kept out of KSM, the Linux kernel's merging of equal memory pages
(often turned on by a `qemu-kvm` or `ksm` service). Scanning it costs CPU and kernel
memory, and pages merged across sandboxes let one sandbox learn about another's memory
through timing. `crowdvm-node config set mem-merge true` turns merging back on, which
can save memory when many sandboxes run the same image. Only turn it on if you trust
everyone whose sandboxes run on the node. The setting applies after a restart, to
sandboxes that start after it. For the same reason, a sandbox that was already running
when the node was updated stays mergeable until it is stopped and resumed. Sandboxes
with a passed-through GPU are never merged: VFIO pins their RAM.

`disk` is the space CrowdVM may use on your drive, everything it keeps included: the
base image, saved disks and the disks of running sandboxes. `join` asks for it. Without
an answer (`auto`) it is half of what your drive would have free without CrowdVM, so it
shrinks when you fill the drive. `crowdvm-node status`, the node's page, the dashboard
and `crowdvm nodes` all show the same three numbers: used, limit and free on the drive.

The limit keeps new sandboxes out; it never stops or deletes one. A sandbox starts small
and grows as it writes, so fewer start as the space runs out: the disk sizes of running
sandboxes may add up to 4 times the space still left. A stopped sandbox whose disk is
still on your node may resume there even over the limit, because that takes no new space.
One whose disk has to be downloaded first starts here only when the limit you set has room
for it. Disks of stopped sandboxes on your node count too, until they are erased a day after
their stop.

Running sandboxes share the space that is left. Each sees its part as the free space of its
disk, and at the limit its writes fail with "No space left on device" while the others work
on. That goes for a limit you set. The automatic one only keeps new sandboxes out: your own
files may push it below what the running sandboxes use, so these may write until your drive
is down to `disk-reserve` (below). Set `disk` for a limit that holds for them too. CrowdVM
can pass it for a while in three cases:

- A sandbox may use again what it deleted, but the minute saves keep the old data until they
  are merged. That takes minutes, for old data hours. A sandbox that rewrites everything it
  holds can so take up to twice that.
- While the saves of a sandbox are merged, their data is on the drive twice. That does not
  count against the others, so one that writes a lot meanwhile can go past the limit. Then
  all of them see a full disk until something is deleted or you raise `disk`.
- Sandboxes started before your node was updated to 0.1.6 do not know the limit until their
  next stop.

With less than 2 GiB left per running sandbox, disks of stopped sandboxes that the server
also has are erased from your drive, the longest stopped first. One that could start on no
other node now keeps its disk here, unless the drive itself is full.

CrowdVM also starts and downloads nothing that would leave less than `disk-reserve`
(default 10G) free on the drive. When that is less than your limit allows, the shown
limit drops to what the drive can give.

Should your drive get full all the same, CrowdVM stops filling it. Below half of
`disk-reserve` (of 40G when it is larger) the node pauses the sandboxes that keep writing,
below a quarter every one that writes. You get a notice, and they go on by themselves,
where they were, once three quarters of it are free again.

Sandboxes give back the space they free. Their agent runs `fstrim` within a minute after
1 GiB was freed, sooner when little is left, and about once an hour for the rest. QEMU then
releases those blocks in the sandbox's disk file. On Windows QEMU cannot do that, so the
node does it each time a disk file is finished: at a save and at a stop. The file keeps its
size there, but takes less space on the drive ("Size on disk" in its properties).

Your drive learns that the space is free only when the host filesystem under the data
directory trims too. Without that, an SSD keeps treating the space as used, which slows
writes and wears it
faster (QLC drives the most). Most Linux distributions run `fstrim.timer` weekly; check
with `systemctl status fstrim.timer` and turn it on with
`sudo systemctl enable --now fstrim.timer`. Windows and macOS trim by default.

Writes wear SSDs out. A drive is rated for a total it can write (TBW; about 800 TB for
a 4 TB QLC drive), and build sandboxes can write terabytes a day. `crowdvm-node status`
and the local page show what the data directory's disk wrote and read in the last 24
hours, and what each sandbox wrote. The disk figure counts everything on that disk, your
own programs included. A sandbox's figure is what its QEMU process wrote. Divide the
rating by the daily writes for a rough lifetime. If it comes out too short, lower
`max-sandboxes`, set a schedule, or move the data directory to a drive made for heavy
writes. The figures are Linux only. Until the node has run a day they cover a shorter
time, or for the disk the time since boot. When the data directory spans several disks
(RAID, LVM over several drives, multi-device btrfs, ZFS) or sits on no physical disk,
the disk figure is left out.

What a node stores: the base image, the disks of its running sandboxes, and a cache of
the disks of sandboxes it stopped. Layers that periodic snapshots merged away are erased
right after the merge, even while uploads to the server fail. A stopped sandbox's disk
goes to the server an hour after the stop, or as soon as something needs it there; if your
machine is off or asleep by then, it goes once it is back. Until then only your node has it.
It is erased one day after the stop once the server holds a copy (server flag
`--node-cache`); resuming it later downloads it again, so from then on it needs as much
room on a node as a new sandbox (13 GiB left below the limit). The disk of a new sandbox
that never came up is erased at once. An old base image goes a week after the last sandbox
or save that builds on it, wherever that is; the newest one always stays.

`crowdvm-node status` and the node page say when the node takes no new sandboxes
because of its disk, and whether `disk` or the free space on your drive is the reason.
They also show when snapshot uploads fail, with the server's error. When the server has
no room for a snapshot, the node tries that one again every 5 minutes. Smaller ones
that still fit are uploaded meanwhile.

On Linux, sandbox disks skip your page cache (QEMU `cache=none`, with io_uring, else
native AIO, else threads) and each disk gets its own I/O thread (not with QEMU 10.2 or
later, where an idle one can make your disk look stalled). A sandbox that writes a lot
then waits on its own writes only. With the page cache, gigabytes of unwritten data pile
up and while the drive works through them every sandbox, and anything else on your
machine that writes to that drive, stalls. The node tries the mode in its data directory
when it starts and logs the one it uses. If the filesystem does not take direct I/O, it
logs a warning and uses the page cache as before. To choose yourself:

```sh
crowdvm-node config set disk-cache writeback   # none | writeback | auto (default)
crowdvm-node config set disk-aio threads       # io_uring | native | threads | auto (default)
```

A mode you set that does not work keeps the node from starting, with QEMU's reason.
The change applies after a restart, to each sandbox at its next boot. Without the page
cache, a sandbox's reads come from the drive unless the guest cached them, so a guest
that reads a lot wants enough RAM.

With native AIO, each sandbox can take 2048 of the machine's `fs.aio-max-nr` (often
65536, so about 32 sandboxes). When it is used up, the next sandbox fails to boot with
"failed to create linux AIO context". If the node logs `aio=native` and you run that
many, raise the limit with `sysctl` or set `disk-aio threads`.

Keep the data directory on ext4 or XFS. On btrfs, current kernels (6.15 or later, or an
up-to-date 6.12, 6.6 or Ubuntu 24.04 kernel) send these writes through the page cache
again unless checksums are off for the directory. Older kernels can store a wrong
checksum, and the block is then unreadable: update the kernel or set
`disk-cache writeback`.

By default nothing limits how fast a sandbox reads and writes, so one busy sandbox can
take your whole drive. To share the drive fairly and keep part of it for yourself, set
a disk budget for all sandboxes together:

```sh
crowdvm-node config set disk-mbps 200    # MB/s, reads and writes; off (default)
crowdvm-node config set disk-iops 4000   # operations per second; off (default)
```

Each sandbox gets the share of the budget that its vCPUs are of `cpus`. With `cpus 16`
and `disk-mbps 200`, a 4-vCPU sandbox gets at most 50 MB/s, even while the drive is
otherwise idle. Base the budget on what your drive sustains, not on its peak.
The node's page (`crowdvm-node open`) shows `sustained` once the node has seen the drive
fall behind (see [Benchmark, categories and tier](#benchmark-categories-and-tier)). Until then its
write figure is the drive's peak, which is why the node sets no budget by itself. The
budget covers what the sandboxes
read and write. The node's own work for them (snapshot uploads, merges, downloads) comes
on top.

Once a minute the node writes what each sandbox got to `pressure.tsv` in its data
directory (at most 16 MB, plus one older file): CPUs, CPU wait, disk MB/s, requests and
their times, the memory it holds, and the machine's own CPU, clock, memory and I/O pressure. `probe_us` is how
long a core takes for a small fixed piece of work. It grows when two busy threads share a
core or the clock drops, which `cpu_wait_pct` does not show. An empty column is not known.
The server gets the same lines with the heartbeat (not of sandboxes with monitoring off) and keeps
them for its administrator: `crowdvm admin diagnostics`.

Check what one vCPU gets (budget ÷ `cpus`) before you set a low budget on a node with
many cpus. A `small` sandbox (2 vCPUs) needs about 15 seconds to boot at 25 MB/s and
500 IOPS, a minute at 6 MB/s and 125 IOPS, and 2 minutes at 1.5 MB/s, more with a larger
image. Below about 1 MB/s it hits the 3-minute boot timeout. A stop gives a sandbox 2
minutes to write out its data. What it cannot write in that time at its share is missing
after the next resume, as after a power cut, so keep each sandbox's share well above what
it writes. The node logs a warning at start when a 2-vCPU sandbox would get less than
5 MB/s or 200 IOPS.

The setting applies when the node restarts, to running sandboxes too. A changed `cpus`
also needs a restart before the shares follow it.

## Network policy

Sandboxes reach the internet and the CrowdVM server, but not your machine, your LAN or
your tailnet ([Security model](security.md#network) has the full table). To open more:

```sh
crowdvm-node config set net.allow-lan true                  # all private ranges: RFC 1918, 100.64/10, IPv6 ULA
crowdvm-node config set net.allow "192.168.1.50/32,10.0.5.0/24"
crowdvm-node config set net.deny "203.0.113.0/24"           # block parts of the internet
```

`net.allow` and `net.deny` take comma-separated CIDRs or addresses; the longest
matching prefix wins. Your machine's own addresses only open with an exact `/32`.
The change applies after a restart. Prefer opening one host over `net.allow-lan`.

If the server lets sandboxes send UDP to listed destinations (`--egress-allow-udp`),
that UDP leaves from your machine and your policy still decides: a LAN destination
needs your `net.allow`.

### Files between nodes on one network

When a sandbox moves to your machine and another node on your network already has its
disk or base image, your node fetches the files from that node instead of the server.
On a server behind a slow line this is much faster. The server names the other node, says
which file may be read and for how long (two minutes to start), and its checksum decides
whether the file is accepted.

A node that has such a file listens on **TCP port 8424**, on its private addresses only,
and only while the server has let another node read something. The connection is
encrypted, and whoever has no token from the server gets nothing.

| Your machine | What to do |
|---|---|
| Linux, no firewall | nothing |
| Linux with ufw or firewalld | let your network in: `sudo ufw allow from 192.168.1.0/24 to any port 8424 proto tcp`, or `sudo firewall-cmd --permanent --add-port=8424/tcp && sudo firewall-cmd --reload` |
| Windows | off by default, so Windows does not ask about a new listener. To take part, `crowdvm-node config set peer-port 8424` and, as administrator, `New-NetFirewallRule -DisplayName "CrowdVM peers" -Direction Inbound -Protocol TCP -LocalPort 8424 -RemoteAddress LocalSubnet -Action Allow` |

Only the machine that sends needs the open port. If it is closed, nothing breaks: the
other node waits a second, takes the file from the server and does not try your machine
again for ten minutes. `crowdvm-node config set peer-port off` turns sending off, another
number moves the port. Restart the node after a change.

## GPUs

### Share your GPU

Sharing is on by default when your machine supports it. Sandboxes that request
`--gpu` can render while your screen and other sandboxes use the same GPU.
Their graphics commands run in your graphics driver, increasing the attack surface.
A heavy job can make your screen stutter.

- **Linux** shares Vulkan and OpenGL. You need QEMU's `virtio-gpu-gl` and
  `egl-headless` modules, virglrenderer, a `/dev/dri/renderD*` device the node user
  can open and a Vulkan driver for the card. The NVIDIA driver works. On Arch and
  CachyOS, `qemu-full` includes `qemu-hw-display-virtio-gpu-pci-gl`,
  `qemu-ui-egl-headless` and `virglrenderer`.
- **Windows** shares OpenGL only (up to 4.2 in our tests). You need QEMU 11.2
  and a card that supports Direct3D 11. Sandboxes can request it with
  `--gpu=opengl`.

To turn sharing off, run `crowdvm-node config set gpu.share off`. On Linux, replace
`off` with a device path such as `/dev/dri/renderD128` to choose a GPU. Restart the
node after either change. Sandboxes that already share the GPU keep it until they
stop. If sharing is unavailable, look for
`sandboxes cannot share this machine's GPU:` in the node log.

### GPU passthrough

On Linux you can offer a GPU that drives no screen. Keep using `gpu.share`
for your display card. A sandbox that asks for `--whole-gpu` gets a card to
itself via VFIO until it stops or is deleted.

#### Switch NVIDIA cards between shared and whole use

Enable the IOMMU (Intel VT-d or AMD-Vi) and find the cards with `lspci -D`.
On Ubuntu, sharing needs `qemu-system-modules-opengl`, `virgl-server` and
`libnvidia-extra-<driver version>`. Run setup once with your PCI addresses,
then set the same addresses as a comma-separated list and restart the node.

```sh
sudo crowdvm-node gpu setup 0000:81:00.0 0000:c1:00.0
crowdvm-node config set gpu.passthrough 0000:81:00.0,0000:c1:00.0
```

Setup installs a small root helper at `/usr/local/sbin/crowdvm-gpu`, a sudo
rule for that program alone and, on Ubuntu, an AppArmor profile.
`sudo crowdvm-node gpu setup --remove` removes all three.

The node switches each card independently between the NVIDIA driver for sharing
and VFIO for whole GPU jobs. This takes a second or two. You can leave the cards
on the NVIDIA driver at boot. If another program uses a card, the node waits
until the program releases it before offering it.

#### Offer whole cards only

Without `gpu setup`, each card in `gpu.passthrough` must be bound to
`vfio-pci` and serves one sandbox at a time.

1. Turn the IOMMU on: VT-d (Intel) or AMD-Vi/IOMMU in the firmware, and boot with
   `intel_iommu=on iommu=pt` (Intel) or `amd_iommu=on iommu=pt` (AMD).
2. Bind every device of the GPU's IOMMU group (usually the GPU and its HDMI audio) to
   `vfio-pci`, e.g. `sudo driverctl set-override 0000:0b:00.0 vfio-pci` and the same for
   `0000:0b:00.1`. `lspci -D` lists addresses; `ls /sys/bus/pci/devices/0000:0b:00.0/iommu_group/devices`
   shows the group.
3. Give the node's user the group device (`/dev/vfio/<group>`, e.g. a udev rule
   `SUBSYSTEM=="vfio", OWNER="<user>"`) and an unlimited memlock limit: VFIO pins all
   RAM of the sandbox (`LimitMEMLOCK=infinity` in the service unit, or
   `/etc/security/limits.conf`).
4. `crowdvm-node config set gpu.passthrough 0000:0b:00.0` (comma-separate several GPUs)
   and restart the node.

The node checks all of this when it starts. If anything is missing it does not start
and says which device and what to change, for example
`gpu.passthrough 0000:0b:00.0: it is bound to nvidia, not vfio-pci`. Unset it with
`crowdvm-node config set gpu.passthrough ""`.

### OpenGL for every sandbox

You rarely need `crowdvm-node config set gpu.virgl on`. It gives every sandbox
OpenGL via virgl, even when it did not request a shared GPU. It requires a render
device the node user can open and QEMU with virglrenderer. The node checks both
at startup.

## Credits

Credits replace billing. One credit is one hour of a `default` sandbox. A running
sandbox spends its size's rate per hour (small 0.5, default 1, large 2, xlarge about
5.6) from the wallet of whoever started it, and the owner of the node that hosts it
earns that amount times the server's earn rate (default 1, `--node-earn-rate`).

```sh
crowdvm credits                  # balance and recent entries
crowdvm nodes info <node>        # what a node hosts and earned
```

The dashboard's Credits & usage page shows the daily balance of earned and spent
credits. Admins can grant credits (`crowdvm-server user grant-credits`). Unless the
server runs with `--enforce-credits`, a negative balance blocks nothing.

## When the node offers

The node offers compute unless one of these says no:

| Setting | Who | Effect |
|---|---|---|
| `paused` | you, on the page or `crowdvm-node config set paused true` | No new sandboxes until you resume. Applies at once. |
| `schedule` | you | Offers only inside these weekly windows, in local time. |
| `schedule-hold` | you, "Offer until 08:00" / "Pause until 19:00" on the page | Overrides the schedule until its next boundary. |
| drain | you or an admin, `crowdvm nodes drain <node>` or the dashboard | No new sandboxes, and no request waits for this node. |

```sh
crowdvm-node config set schedule "mon-fri 19:00-08:00; sat,sun"   # evenings and weekends
crowdvm-node config set schedule "daily 22:00-07:00"              # nights
crowdvm-node config set schedule-hold offer                        # offer now, until the next boundary
crowdvm-node config set schedule ""                                # always
```

Days are `mon` to `sun`, ranges (`mon-fri`), lists (`sat,sun`), `daily`, `weekdays` and
`weekends`. A range that ends before it starts, like `19:00-08:00`, runs past midnight.
Without a time the whole day counts.

Pausing never stops a running sandbox: it keeps running until its user stops it or it
auto-stops (1 hour by default). Note that a request that only fits your machine waits
while it is paused (by you or by the schedule), but not while it is drained.

## Taking the machine back

The easiest way is the tray icon (Linux only for now). Run `crowdvm-node tray`
for this session or `crowdvm-node tray --install` for now and at each login.
`crowdvm-node tray --remove` removes the icon without changing sharing.

Choose **Full** for your configured limits or **Half** for half the CPUs and RAM.
**Off in 10 minutes** gives users time to save work. **Off now** skips the wait.
Both move sandboxes to other machines. Files stay, but all processes end.
Sandboxes without snapshots are erased.

Without the icon, run `crowdvm-node config set offer "off 10m"`. Use `off` for
an immediate stop, or `full` or `half` to share again. Your schedule still applies.

You can also manage the node remotely.

| You want to… | Do this | Running sandboxes |
|---|---|---|
| Stop for a while | Pause, or let the schedule pause it | keep running |
| Stop for good | Drain | keep running |
| Have it back now | `crowdvm nodes evacuate <node>` (`--grace 10m` by default, `--grace 0` for now) or Evacuate on the dashboard | after the grace period: stopped with their disks saved, then resumed on other nodes |

Evacuating drains the node and warns everyone with a sandbox on it. At the deadline
each one is stopped as if its user had stopped it (the disk is saved as a snapshot;
running processes end) and resumed on another node. Sandboxes created with
`--no-snapshots` cannot be moved: they are erased at the deadline, after the same
warning. `crowdvm nodes evacuate <node> --cancel` stops an evacuation before its
deadline.

**Do not stop the node service to get your machine back.** Its sandboxes go offline and
wait for your machine, and their owners cannot work until it is back. Evacuate it instead.

## Updating

The node installs new releases from its server:

```sh
crowdvm-node update --check     # exit 1 when the server offers a newer release
crowdvm-node update             # install it; the node restarts, its sandboxes keep running
crowdvm-node update --rollback  # back to the files the last update replaced
```

`update` downloads `crowdvm-node`, plus `crowdvm-guest` and `crowdvm-linux-amd64` when
they sit next to it (the `crowdvm` CLI updates itself with `crowdvm self-update`). It
checks each file against the server's sha256 and runs the new node once before it swaps
anything; the previous files stay next to them as `<name>.old`. Then it restarts a
running node, and the new build brings the systemd unit up to date. An older or skipped
release is only installed with `--force`. When the page knows of a newer release it
shows an Update node button that does the same.

On Windows with `install-service --logon-task`, `update` ends the running
`crowdvm-node.exe`, starts it again and says when the new version is connected. A node older
than 0.1.7 does not do that yet: run `update` a second time, that restarts it. To do it by
hand, end `crowdvm-node.exe` (not `qemu-system-x86_64.exe`) in the Task Manager and run
`schtasks /Run /TN crowdvm-node`. Do not end the task itself, that can take the sandboxes
along.

When the server says the node misses a required update, a node that runs as a service
updates itself (see [Updates and compatibility](updates.md) for what an outdated node
may still do, the `auto-update` setting and when it is unavailable).

## Leaving the pool

The page's "Leave the pool" section walks through it:

1. Drain: `crowdvm nodes drain <node>`.
2. Wait for the sandboxes to stop, or evacuate: `crowdvm nodes evacuate <node>`.
3. Remove: `crowdvm nodes remove <node>` (or on the dashboard).
4. `crowdvm-node uninstall-service`, then delete the data dir.

## Day to day

| Task | Command |
|---|---|
| See what runs here and what it earned | `crowdvm-node open`, or `crowdvm-node status` |
| Pause / resume | the page's Pause button, or `crowdvm-node config set paused true` / `false` |
| Drain / undrain | `crowdvm nodes drain <node>` / `crowdvm nodes undrain <node>`, or the dashboard |
| Remove the node | see [Leaving the pool](#leaving-the-pool) |
| Rename it | `crowdvm nodes update <node> --name lab-gpu` |
| Update it | `crowdvm-node update`, or Update node on the page (see [Updates](updates.md)) |

While it hosts sandboxes, a Linux node keeps the machine from going to sleep on its
own (a systemd "sleep" inhibitor, listed by `systemd-inhibit --list`). Closing a
laptop's lid still suspends it, and a node without sandboxes sleeps as usual. Turn it
off with `crowdvm-node config set keep-awake false` and a restart.

On a machine where `sleep.target` is masked the node holds no inhibitor: it cannot
sleep anyway. On a headless server without a login session, logind refuses the
inhibitor. The node logs that once and keeps asking quietly every 10 minutes. To
allow it, add a polkit rule (replace `USER` with the account that runs the node); it
takes effect within 10 minutes:

```js
// /etc/polkit-1/rules.d/50-crowdvm-node.rules
polkit.addRule(function(action, subject) {
    if (action.id == "org.freedesktop.login1.inhibit-block-sleep" && subject.user == "USER") {
        return polkit.Result.YES;
    }
});
```

The rule needs polkit 0.106 or newer (Ubuntu 22.04 and Debian 11 ship 0.105). On
those, on a machine without polkit, or on a server that should never sleep, run
`sudo systemctl mask sleep.target` instead.

Sandboxes on a node that goes offline wait for it and continue when it is back; their
owners get a notice. An owner who doesn't want to wait runs `crowdvm stop --force <id>`,
then `crowdvm resume <id>`: it starts on another node from its last save, without the
work since. So evacuate a node before you shut it down for long. Removing an offline node
that sandboxes wait for needs `--force`, and gives up that work: they start elsewhere from
their last save.

Removing a node that is online erases the snapshot copies it holds that the server
no longer needs or also stores. Removing it while it is offline cannot erase
anything: deletions of data it held then report `blocked` with `node_removed` in
`lastError`. Wipe its data dir by hand in that case (uninstalling the service does
not).

Node data lives in `--data-dir` (default `~/.local/share/crowdvm/node`, on Windows
`%LOCALAPPDATA%\CrowdVM\node`): images, cached snapshots and the disks of running VMs. None of it
is encrypted. Treat the folder as other people's data.
