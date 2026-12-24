package server_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/servertest"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

func TestBlobPeers(t *testing.T) {
	env := servertest.New(t)
	put := func(kind, id string, size int) string {
		t.Helper()
		data := bytes.Repeat([]byte("x"), size)
		sum := sha256.Sum256(data)
		sha := hex.EncodeToString(sum[:])
		if _, err := env.S.Blobs.Put(kind, id, bytes.NewReader(data), sha, room(t, env, kind, size)); err != nil {
			t.Fatal(err)
		}
		return sha
	}
	sha := put(store.BlobImage, "big", 5<<20)
	put(store.BlobImage, "small", 1<<20)
	put(store.BlobSnapshot, "snap_secret", 5<<20)

	var mu sync.Mutex
	grants := map[string][]proto.PeerGrant{} // by node name
	node := func(name string, port int, images []string, lan ...string) *servertest.FakeNode {
		return env.StartNode(servertest.NodeOptions{Name: name, Images: images, LANAddrs: lan, PeerPort: port, Routes: func(m *http.ServeMux) {
			m.HandleFunc("POST /v1/peer/grant", func(w http.ResponseWriter, r *http.Request) {
				var g proto.PeerGrant
				json.NewDecoder(r.Body).Decode(&g)
				mu.Lock()
				grants[name] = append(grants[name], g)
				mu.Unlock()
				json.NewEncoder(w).Encode(map[string]string{"pin": "pin-" + name})
			})
		}})
	}
	has := []string{"big", "small"}
	me := node("me", 8424, nil, "192.168.1.5")
	holder := node("holder", 8424, has, "192.168.1.6", "8.8.8.8")
	node("older", 0, has, "192.168.1.7")
	node("empty", 8424, nil, "192.168.1.8")

	ask := func(n *servertest.FakeNode, kind, id string) (int, proto.PeerOffer) {
		t.Helper()
		req, _ := http.NewRequest("GET", env.URL+"/node/v1/blobs/"+kind+"/"+id+"/peers", nil)
		req.Header.Set("Authorization", "Bearer "+n.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var o proto.PeerOffer
		json.NewDecoder(resp.Body).Decode(&o)
		return resp.StatusCode, o
	}

	code, o := ask(me, "image", "big")
	if code != 200 || o.SHA256 != sha || o.Size != 5<<20 || len(o.Peers) != 1 {
		t.Fatalf("offer: %d %+v", code, o)
	}
	p := o.Peers[0]
	// 8.8.8.8 is not private: no node is sent there.
	if p.NodeID != holder.ID || p.Pin != "pin-holder" || !slices.Equal(p.Addrs, []string{"192.168.1.6:8424"}) {
		t.Fatalf("peer: %+v", p)
	}
	mu.Lock()
	if g := grants["holder"]; len(g) != 1 || g[0] != (proto.PeerGrant{Kind: "image", ID: "big", Size: 5 << 20, Token: p.Token}) || len(p.Token) < 32 || len(grants) != 1 {
		t.Fatalf("grants: %+v", grants)
	}
	mu.Unlock()
	if _, o2 := ask(me, "image", "big"); o2.Peers[0].Token == p.Token {
		t.Fatal("two downloads share a token")
	}
	if code, o := ask(me, "image", "small"); code != 200 || len(o.Peers) != 0 {
		t.Fatalf("small blob: %d %+v", code, o)
	}
	if code, o := ask(holder, "image", "big"); code != 200 || len(o.Peers) != 0 {
		t.Fatalf("the holder was sent to itself: %d %+v", code, o)
	}
	// A layer the node may not read from the server it cannot read from a peer either.
	if code, _ := ask(me, "snapshot", "snap_secret"); code != 404 {
		t.Fatalf("secret layer: %d", code)
	}
	holder.Disconnect()
	env.Eventually("holder offline", func() bool { return env.S.NodeConn(holder.ID) == nil })
	if _, o := ask(me, "image", "big"); len(o.Peers) != 0 {
		t.Fatalf("offline holder offered: %+v", o)
	}
}

func room(t *testing.T, env *servertest.Env, kind string, size int) *store.Upload {
	t.Helper()
	u, err := env.S.Blobs.Reserve(kind, int64(size), false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(u.Close)
	return u
}
