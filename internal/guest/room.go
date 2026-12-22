package guest

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// room makes the space the node still has for this sandbox the free space the
// sandbox sees: ext4 holds back the rest (reserved_clusters), so df is honest
// and a write past the node's limit fails with "No space left on device".
// Data ext4 has already accepted keeps its place. The 1 % of the disk that
// only root may use comes on top, once: services, a login and this agent work
// on with no room left.
//
// The node repeats its word every few seconds. A sandbox that hears nothing for
// roomFor (its node stopped, or went back to an older version) holds nothing
// back any more: the limit may then be passed, but no sandbox stays stuck. The
// reserve is in the kernel's memory only, so a boot starts without one too.
type room struct {
	mu    sync.Mutex
	size  int64 // of a block; the counts below are in blocks
	root  int64 // only root may take these
	over  int64 // ... and took so many of them although the node had no room
	peak  int64 // the sandbox may use as much as it did before it deleted
	above int64 // ... and the node had room for so much more
	tight bool  // the node's room is less than the disk's own
	lapse *time.Timer
}

var roomFor = 5 * time.Minute

// diskSpace is what statfs says of the sandbox's disk, in blocks.
type diskSpace struct{ size, total, free, avail int64 }

func diskSpaceOf(path string) (d diskSpace, err error) {
	var st unix.Statfs_t
	if err = unix.Statfs(path, &st); err == nil {
		d = diskSpace{int64(st.Bsize), int64(st.Blocks), int64(st.Bfree), int64(st.Bavail)}
	}
	return d, err
}

// usualReserve is what the kernel holds back by itself.
func (d diskSpace) usualReserve() int64 { return min(d.total/50, 4096) }

// hold returns the blocks to hold back for req; held are held back now, dirty
// bytes still have to reach the node's drive.
//
// What the sandbox deleted it may write again, although the node has the space
// back only after a trim, and what a save holds only when layers are merged. A
// node past its limit (req.Bytes < 0) takes that off, so that writing, saving
// and deleting in turn does not go on forever.
func (m *room) hold(req proto.RoomRequest, d diskSpace, held, dirty int64) int64 {
	if d.avail > 0 {
		m.root = d.free - d.avail - held
	}
	used := d.total - d.free
	if m.size > 0 {
		m.over += max(0, used-m.peak-m.above)
	}
	m.size, m.peak = d.size, max(m.peak, used)
	may, deleted := max(0, req.Bytes-dirty)/d.size, m.peak-used+min(0, req.Bytes)/d.size
	if m.above = may; may >= deleted {
		m.peak = used
	} else {
		m.above, may = 0, deleted
	}
	if m.above >= m.root {
		m.over = 0
	}
	h := max(d.usualReserve(), d.free-may-max(0, m.root-m.over))
	m.tight = h > d.usualReserve()
	return h
}

// lend lets root write a little more, until the node's next word: with nothing
// left at all no command would start, not even one that deletes files.
func (m *room) lend() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	held, err := readReserve()
	return err == nil && m.tight && os.WriteFile(reservePath(), []byte(strconv.FormatInt(max(0, held-(64<<20)/m.size), 10)), 0) == nil
}

func (m *room) isTight() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tight
}

// release holds back only what the kernel does by itself.
func (m *room) release() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tight = false
	if d, err := diskSpaceOf("/"); err == nil {
		_ = os.WriteFile(reservePath(), []byte(strconv.FormatInt(d.usualReserve(), 10)), 0)
	}
}

// POST /v1/internal/room [proto.RoomRequest]
func (a *Agent) handleRoom(w http.ResponseWriter, r *http.Request) {
	var req proto.RoomRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	m := &a.room
	m.mu.Lock()
	if a.unpriv || a.inspect() || a.trim.isHeld() { // a stop may still write what it has to
		m.mu.Unlock()
		used, _ := diskUsage(a.diskRoot())
		ok(w, "guest.room", map[string]any{"usedBytes": used})
		return
	}
	h, err := m.apply(req)
	if err == nil {
		if m.lapse != nil {
			m.lapse.Stop()
		}
		m.lapse = time.AfterFunc(roomFor, m.release)
	}
	tight := m.tight
	m.mu.Unlock()
	used, _ := diskUsage(a.diskRoot())
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "room_failed", err.Error())
		return
	}
	if tight {
		go a.trim.look(a, true)
	}
	ok(w, "guest.room", map[string]any{"heldBlocks": h, "usedBytes": used})
}

func (m *room) apply(req proto.RoomRequest) (int64, error) { // m.mu held
	held, err := readReserve()
	if err != nil {
		return 0, err
	}
	d, err := diskSpaceOf("/")
	if err != nil {
		return 0, err
	}
	mem := meminfo()
	h := m.hold(req, d, held, mem["Dirty"]+mem["Writeback"])
	return h, os.WriteFile(reservePath(), []byte(strconv.FormatInt(h, 10)), 0)
}

func readReserve() (int64, error) {
	b, err := os.ReadFile(reservePath())
	if err != nil {
		return 0, fmt.Errorf("the disk is no ext4: %w", err)
	}
	return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
}

// logRoom gives a new log file its first 16 KiB while the disk may get full: a
// command writes its output as the sandbox's user, and that of df or ls should
// get through then.
func (m *room) logRoom(f *os.File) {
	if d, err := diskSpaceOf(f.Name()); err == nil && (d.avail*d.size < 64<<20 || m.isTight()) {
		_ = unix.Fallocate(int(f.Fd()), unix.FALLOC_FL_KEEP_SIZE, 0, 16<<10)
	}
}

// reservePath is reserved_clusters of the ext4 the sandbox writes to: the
// encrypted data partition, or without one the root file system.
func reservePath() string {
	var st unix.Stat_t
	var dev uint64
	if unix.Stat("/dev/mapper/crowdvm-data", &st) == nil {
		dev = uint64(st.Rdev)
	} else if unix.Stat("/", &st) == nil {
		dev = uint64(st.Dev)
	}
	p, _ := filepath.EvalSymlinks(fmt.Sprintf("/sys/dev/block/%d:%d", unix.Major(dev), unix.Minor(dev)))
	return "/sys/fs/ext4/" + filepath.Base(p) + "/reserved_clusters"
}
