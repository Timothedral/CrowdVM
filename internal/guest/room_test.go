package guest

import (
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// ext4 as the kernel accounts it: d.avail follows from what is held back.
type fakeExt4 struct{ total, root, used, held int64 }

func (f *fakeExt4) space() diskSpace {
	free := f.total - f.used
	return diskSpace{size: 4096, total: f.total, free: free, avail: max(0, free-f.root-f.held)}
}

const blocks = 1 << 18 // per GiB

func TestRoomHoldsBackWhatTheNodeDoesNotHave(t *testing.T) {
	var m room
	f := fakeExt4{total: 50 * blocks, root: blocks / 2, used: 5 * blocks, held: 4096}
	tell := func(gib, dirty int64) (user, root int64) { // may write now
		f.held = m.hold(proto.RoomRequest{Bytes: gib << 30}, f.space(), f.held, dirty<<30)
		return f.space().avail, f.total - f.used - f.held
	}
	want := func(what string, user, root, wantUser, wantRoot int64) {
		t.Helper()
		if user != wantUser || root != wantRoot {
			t.Errorf("%s: a user may write %.2f GiB, root %.2f; want %.2f, %.2f", what, float64(user)/blocks, float64(root)/blocks, float64(wantUser)/blocks, float64(wantRoot)/blocks)
		}
	}
	u, r := tell(10, 0)
	want("room for 10", u, r, 10*blocks, 10*blocks+blocks/2)
	if !m.isTight() {
		t.Error("10 of 45 GiB: not tight")
	}
	u, r = tell(10, 3)
	want("3 of 10 are on their way to the drive", u, r, 7*blocks, 7*blocks+blocks/2)
	u, r = tell(100, 0)
	want("more room than disk", u, r, 45*blocks-blocks/2-4096, 45*blocks-4096)
	if m.isTight() {
		t.Error("more room than disk: tight")
	}

	// None left: root has its part, once, however often it is told.
	half := int64(blocks / 2)
	u, r = tell(0, 0)
	want("no room", u, r, 0, half)
	f.used += half / 2
	for range 3 {
		u, r = tell(0, 0)
		want("root took half of its part", u, r, 0, half/2)
	}
	f.used += half / 2
	u, r = tell(0, 0)
	want("root took it all", u, r, 0, 0)
	// What is deleted can be written again, as often as it takes until the
	// node has it back.
	f.used -= 2 * blocks
	for range 3 {
		u, r = tell(0, 0)
		want("deleted 2", u, r, 2*blocks-half, 2*blocks)
	}
	f.used += blocks
	u, r = tell(0, 0)
	want("wrote 1 of them", u, r, blocks-half, blocks)
	u, r = tell(3, 0)
	want("the node has 3", u, r, 3*blocks, 3*blocks+half)
	u, r = tell(0, 0)
	want("others took them", u, r, 0, half)

	// Past the limit deleting helps only as far as the node gets below it.
	f.used -= 4 * blocks
	u, r = tell(-3, 0)
	want("deleted 4, the node is past its limit by 3", u, r, blocks, blocks+half)
	u, r = tell(-5, 0)
	want("... by 5", u, r, 0, half)
}

// Without the rights to do it, and while a stop writes what it has to, the
// call changes nothing.
func TestRoomCallWhileStopping(t *testing.T) {
	e := newEnv(t, proto.GuestConfig{})
	e.mustOK("POST", "/v1/internal/room", proto.RoomRequest{})
	e.a.unpriv = false
	e.a.trim.hold()
	e.mustOK("POST", "/v1/internal/room", proto.RoomRequest{})
	e.a.unpriv = true
	if e.a.room.isTight() || e.a.room.lapse != nil {
		t.Error("the room was applied")
	}
}
