package qemu

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// Issue 26: the node's heartbeat lists the images, and s.mu is held across
// disk I/O (snapshot records, gc): listing must not wait for it.
func TestImagesDoNotWaitForTheStoreLock(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"img2", "img1"} {
		if err := os.WriteFile(filepath.Join(dir, "images", id+".json"), []byte(`{"id":"`+id+`"}`), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := openStore(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock() // a disk write in progress
	defer s.mu.Unlock()
	got := make(chan []string, 1)
	go func() { got <- s.Images() }()
	select {
	case ids := <-got:
		if !slices.Equal(ids, []string{"img1", "img2"}) {
			t.Fatalf("images %v", ids)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Images waited for the store lock")
	}
}
