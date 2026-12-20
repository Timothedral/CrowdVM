package node

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crowdvm/crowdvm/internal/node/vm"
)

func TestFindDisk(t *testing.T) {
	sys := t.TempDir()
	mk := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(sys, filepath.Dir(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sys, p), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ln := func(target, p string) {
		t.Helper()
		os.MkdirAll(filepath.Join(sys, filepath.Dir(p)), 0o755)
		if err := os.Symlink(filepath.Join(sys, target), filepath.Join(sys, p)); err != nil {
			t.Fatal(err)
		}
	}
	nvme := "devices/pci0/nvme/nvme0/nvme0n1"
	mk(nvme + "/stat")
	mk(nvme + "/nvme0n1p2/stat")
	mk(nvme + "/nvme0n1p2/partition")
	mk("devices/pci0/ata1/block/sda/stat")
	mk("devices/pci0/ata1/block/sda/sda1/partition")
	mk("devices/pci0/ata2/block/sdb/stat")
	mk("devices/pci0/ata2/block/sdb/sdb1/partition")
	mk("devices/virtual/block/dm-0/stat") // LVM / LUKS on the NVMe partition
	ln(nvme+"/nvme0n1p2", "devices/virtual/block/dm-0/slaves/nvme0n1p2")
	mk("devices/virtual/block/md0/stat") // RAID over two disks
	ln("devices/pci0/ata1/block/sda/sda1", "devices/virtual/block/md0/slaves/sda1")
	ln("devices/pci0/ata2/block/sdb/sdb1", "devices/virtual/block/md0/slaves/sdb1")
	mk("devices/virtual/block/loop0/stat")
	mk("devices/virtual/nvme-subsystem/nvme-subsys1/nvme1n1/stat") // NVMe multipath head
	ln(nvme+"/nvme0n1p2", "dev/block/259:2")
	ln("devices/virtual/block/dm-0", "dev/block/253:0")
	ln("devices/virtual/block/md0", "dev/block/9:0")
	ln("devices/virtual/block/loop0", "dev/block/7:0")
	ln("devices/virtual/nvme-subsystem/nvme-subsys1/nvme1n1", "dev/block/259:5")
	ln(nvme+"/nvme0n1p2", "fs/btrfs/aaaa/devices/nvme0n1p2")
	ln("devices/pci0/ata1/block/sda/sda1", "fs/btrfs/bbbb/devices/sda1")
	ln("devices/pci0/ata2/block/sdb/sdb1", "fs/btrfs/bbbb/devices/sdb1")

	mountinfo := filepath.Join(sys, "mountinfo")
	lines := []string{
		"1 0 0:20 / / rw - tmpfs tmpfs rw",
		"2 1 259:2 / /ext4 rw shared:1 - ext4 /dev/nvme0n1p2 rw",
		"3 1 253:0 / /lvm rw - xfs /dev/mapper/vg-data rw",
		"4 1 9:0 / /raid rw - ext4 /dev/md0 rw",
		"5 1 7:0 / /loop rw - ext4 /dev/loop0 rw",
		"6 1 0:35 /@home /btrfs rw - btrfs /dev/nvme0n1p2 rw,subvol=/@home",
		"7 1 0:36 / /btrfs-raid rw - btrfs /dev/sda1 rw",
		"8 1 0:50 / /zfs rw - zfs tank/data rw",
		"9 1 259:5 / /my\\040disk rw - ext4 /dev/nvme1n1 rw",
		"10 2 0:21 / /ext4/tmp rw - tmpfs tmpfs rw",
	}
	os.WriteFile(mountinfo, []byte(strings.Join(lines, "\n")+"\n"), 0o644)
	for dir, want := range map[string]string{
		"/ext4/crowdvm":       "nvme0n1", // partition: its disk
		"/ext4":               "nvme0n1",
		"/ext4x/crowdvm":      "", // not under /ext4: tmpfs at /
		"/ext4/tmp/crowdvm":   "", // a mount over it
		"/lvm/node":           "nvme0n1",
		"/raid/node":          "",
		"/loop/node":          "",
		"/btrfs/tl/crowdvm":   "nvme0n1",
		"/btrfs-raid/crowdvm": "",
		"/zfs/crowdvm":        "",
		"/my disk/crowdvm":    "nvme1n1",
	} {
		if got := findDisk(sys, mountinfo, dir); got != want {
			t.Errorf("%s: %q, want %q", dir, got, want)
		}
	}
	if got := findDisk(sys, filepath.Join(sys, "none"), "/ext4"); got != "" {
		t.Errorf("no mountinfo: %q", got)
	}
}

func TestProcIO(t *testing.T) {
	ticks, _, _, ok := procIO(os.Getpid())
	if !ok {
		t.Skip("/proc/self/io not readable here")
	}
	// Both count from boot: this test process started just now.
	start, now := time.Duration(ticks)*10*time.Millisecond, uptime()
	if age := now - start; age < 0 || age > time.Hour {
		t.Fatalf("started %v after boot, now %v", start, now)
	}
	if _, _, _, ok := procIO(0); ok {
		t.Fatal("pid 0: ok")
	}
}

type pidDriver struct {
	vm.Driver
	pid int
}

func (d pidDriver) PID(string) int { return d.pid }

// A sandbox's I/O is its VM process's: here this test process stands in.
func TestSampleIOPerSandbox(t *testing.T) {
	cfg, err := LoadConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	n := New(cfg, pidDriver{pid: os.Getpid()}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	n.vms["bx_a"] = &vmRec{}
	_, rd0, wr0, ok := procIO(os.Getpid())
	if !ok {
		t.Skip("/proc/self/io not readable here")
	}
	_, vms := n.sampleIO()
	_, rd1, wr1, _ := procIO(os.Getpid())
	// All of the process's I/O since it started (just now) counts.
	if d := vms["bx_a"]; d == nil || d.WrittenBytes < wr0 || d.WrittenBytes > wr1 || d.ReadBytes < rd0 || d.ReadBytes > rd1 ||
		d.Seconds < 0 || d.Seconds > 3600 || d.Device != "" {
		t.Fatalf("sandbox I/O: %+v", d)
	}
	n.mu.Lock()
	delete(n.vms, "bx_a")
	n.mu.Unlock()
	if _, vms := n.sampleIO(); len(vms) != 0 || len(n.io.vms) != 0 {
		t.Fatalf("deleted sandbox still tracked: %v", vms)
	}
}
