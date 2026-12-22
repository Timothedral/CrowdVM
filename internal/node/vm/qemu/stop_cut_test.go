package qemu

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
)

// The node died in a stop after it had recorded the disk as the stop's layer
// and before it removed the machine: the next attempt ends the stop with that
// layer, and nothing erases it.
func TestStopCutAfterItsLayerWasRecorded(t *testing.T) {
	dir := t.TempDir()
	tool := filepath.Join(dir, "tool") // stands in for qemu-img and qemu
	_ = os.WriteFile(tool, []byte("#!/bin/sh\necho '{\"format\":\"qcow2\",\"virtual-size\":1048576,\"actual-size\":4096}'\n"), 0o755)
	open := func() *Driver {
		d, err := New(Options{DataDir: filepath.Join(dir, "data"), QEMU: tool, QEMUImg: tool, Accel: "tcg", Logf: t.Logf})
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, id := range []string{"bx_stop", "bx_other", "bx_deleted", "bx_destroy"} {
		snap, next := "snap_"+id, "snap_"+id // the layer, and the id of the next attempt
		d := open()
		m := &machine{id: id, rec: vmRecord{Spec: proto.VMSpec{SandboxID: id}, ImageID: "img", Disk: "disks/" + id + "-1.qcow2"}}
		_ = os.WriteFile(d.store.abs(m.rec.Disk), []byte("the work"), 0o644)
		d.vms[id] = m
		_ = os.MkdirAll(d.vmDir(id), 0o700)
		d.saveRec(m)
		if _, err := d.freeze(m, snap); err != nil { // as Stop does, which then dies before remove
			t.Fatal(err)
		}
		d.Close()

		d = open()
		switch id {
		case "bx_other": // a new stop, with an id of its own
			next = "snap_next"
		case "bx_deleted": // the server had never heard of the layer
			if err := d.store.DeleteSnapshot(snap); err != nil {
				t.Fatal(err)
			}
			d.store.gc()
			snap, next = "snap_again", "snap_again"
		}
		if id != "bx_destroy" {
			if ref, err := d.Stop(context.Background(), id, next, true); err != nil || ref.ID != snap || ref.SandboxID != id {
				t.Fatalf("the next attempt: %+v %v", ref, err)
			}
		} else if err := d.Destroy(context.Background(), id); err != nil { // what a boot of the sandbox does first
			t.Fatal(err)
		}
		if _, ok := d.Status(id); ok {
			t.Fatalf("%s: the machine is still there", id)
		}
		if p, err := d.store.SnapshotPath(snap); err != nil {
			t.Fatal(err)
		} else if b, _ := os.ReadFile(p); string(b) != "the work" {
			t.Fatalf("%s: the stop's layer is gone", id)
		}
		d.Close()
	}
}
