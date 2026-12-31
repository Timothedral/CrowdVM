package compat

import (
	"strings"
	"time"
)

// NoticeHeader is set on the answers about one sandbox when its machine is
// being taken back: "moving; id=<sandbox>; at=<RFC 3339>[; lost | ; pinned]" or
// "moved; id=<sandbox>; at=<RFC 3339>". "; gpu": only its GPU is needed, whole,
// for another sandbox. "wanted; id=<sandbox>; at=<RFC 3339>": others wait for the
// whole GPU it has since then.
const NoticeHeader = "X-Crowdvm-Notice"

const (
	NoticeMoving = "moving"
	NoticeMoved  = "moved"
	NoticeWanted = "wanted" // others wait for its whole GPU since At
)

// Notice is what NoticeHeader says.
type Notice struct {
	Kind string
	ID   string // of the sandbox
	At   time.Time
	// Moving: it keeps no snapshots, so it is erased instead; or it is pinned
	// to its node, so it stays stopped.
	Lost, Pinned bool
	GPU          bool // moving or moved for a sandbox that needs its GPU whole
}

func (n Notice) String() string {
	s := n.Kind + "; id=" + n.ID + "; at=" + n.At.UTC().Format(time.RFC3339)
	if n.Lost {
		s += "; lost"
	} else if n.Pinned {
		s += "; pinned"
	}
	if n.GPU {
		s += "; gpu"
	}
	return s
}

// ParseNotice reads a NoticeHeader; ok is false for none and unknown ones.
func ParseNotice(v string) (n Notice, ok bool) {
	for i, f := range strings.Split(v, ";") {
		f = strings.TrimSpace(f)
		if at, is := strings.CutPrefix(f, "at="); is {
			n.At, _ = time.Parse(time.RFC3339, at)
		} else if id, is := strings.CutPrefix(f, "id="); is {
			n.ID = id
		} else if i == 0 {
			n.Kind = f
		} else if f == "lost" {
			n.Lost = true
		} else if f == "pinned" {
			n.Pinned = true
		} else if f == "gpu" {
			n.GPU = true
		}
	}
	return n, (n.Kind == NoticeMoving || n.Kind == NoticeMoved || n.Kind == NoticeWanted) && !n.At.IsZero()
}
