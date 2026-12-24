# Peer transfers: what is left to do

Built: a node fetches blobs **the server already stores** from another node on its
network (`internal/node/peer.go`, `internal/server/peers.go`).

Not built: moving a layer that only its node has. A resume elsewhere within an hour of a
stop, a fork to another node and an evacuation all wait until that layer is uploaded
(`ensureChain`), so it still crosses the server's line once before the boot.

## Design

1. **Checksum from the holder.** `POST /v1/peer/grant` with `size: 0` makes the holder hash
   its file and answer with `sha256` and `size`. The server passes them on. The holder is
   the only source of that layer today as well, so this trusts nobody new: a bad holder can
   already upload a bad layer.
2. **All bytes from the peer.** There is no server copy for the first 64 KiB, so the
   checksum is over the holder's file, header included. The import rewrites the header
   afterwards, as today.
3. **Whole layer before the boot.** No lazy boot on such a layer: a running machine would get
   I/O errors if the holder went away. On a gigabit network 5 GB take under a minute.
4. **`ensureChain`** first asks the target node to fetch from the holder, and requests the
   upload only when that fails. Then `addLocation` for the new node.
5. **Safety.** The first holder keeps its copy, and `resting` must stop counting such a layer
   as resting once its sandbox runs on another node, so the upload still happens within the
   same hour. Until then there are two copies on nodes and none on the server, against one
   on a node and one on the server today.
6. **Evacuation keeps uploading.** It exists to get the only copy off a node that is leaving.
   Two nodes of one owner may leave together, so a peer copy is no substitute.

The gain is time to boot after a move, not bytes over the line: the upload still happens
unless the layer is merged away or its sandbox deleted before then.
