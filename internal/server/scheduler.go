package server

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/crowdvm/crowdvm/internal/api"
	"github.com/crowdvm/crowdvm/internal/proto"
	"github.com/crowdvm/crowdvm/internal/server/store"
)

// Placement is the CrowdVM extension field "placement" of create, resume and
// fork: hard requirements on the node that hosts the sandbox.
type Placement struct {
	GPU bool `json:"gpu,omitempty"` // node must have a GPU
	// SharedGPU: "vulkan" (OpenGL too) or "opengl": a GPU that the node and other
	// sandboxes use at the same time (proto.NodeInfo.SharedGPU).
	SharedGPU string            `json:"sharedGpu,omitempty"`
	Nested    bool              `json:"nested,omitempty"`  // node must support nested virtualization
	Labels    map[string]string `json:"labels,omitempty"`  // node labels that must match exactly
	MinTier   string            `json:"minTier,omitempty"` // bronze < silver < gold < platinum
	// Categories: minimum benchmark level per dimension, e.g. {"cpu":"high","disk":"medium"}.
	Categories map[string]string `json:"categories,omitempty"`
	Node       string            `json:"node,omitempty"` // pin to a node id or name
	// Trust (SEC-014): a node's owner can read the disks of the VMs it
	// hosts. "own" = only nodes of the sandbox's owner (for an organization
	// sandbox: of its members); "trusted" = those plus nodes an
	// administrator marked trusted; "" = any node.
	Trust string `json:"trust,omitempty"`
	// Spare: a spare sandbox (spare.go). Kept here because every placement needs
	// it; requests set it with the create's top-level field only.
	Spare bool `json:"spare,omitempty"`
}

func (p Placement) empty() bool {
	return !p.GPU && p.SharedGPU == "" && !p.Nested && len(p.Labels) == 0 && p.MinTier == "" && len(p.Categories) == 0 && p.Node == "" && p.Trust == "" && !p.Spare
}

// samePlacement compares placements; nil and empty maps are equal.
func samePlacement(a, b Placement) bool {
	return a.GPU == b.GPU && a.SharedGPU == b.SharedGPU && a.Nested == b.Nested && a.MinTier == b.MinTier && a.Node == b.Node && a.Trust == b.Trust && a.Spare == b.Spare &&
		maps.Equal(a.Labels, b.Labels) && maps.Equal(a.Categories, b.Categories)
}

var tierRank = map[string]int{"bronze": 1, "silver": 2, "gold": 3, "platinum": 4}
var levelRank = map[string]int{"none": 0, "low": 1, "medium": 2, "high": 3, "extreme": 4}

func (p Placement) validate() error {
	if p.Spare {
		return Err(400, "invalid_placement", "spare is a field of the create request, not of placement.")
	}
	if p.SharedGPU != "" && p.SharedGPU != "vulkan" && p.SharedGPU != "opengl" {
		return Err(400, "invalid_placement", "placement.sharedGpu must be vulkan or opengl.")
	}
	if p.SharedGPU != "" && p.GPU {
		return Err(400, "invalid_placement", "Choose placement.gpu (a GPU of its own) or placement.sharedGpu, not both.")
	}
	if p.Trust != "" && p.Trust != "own" && p.Trust != "trusted" && p.Trust != "any" {
		return Err(400, "invalid_placement", "placement.trust must be own, trusted or any.")
	}
	if p.MinTier != "" {
		if _, ok := tierRank[p.MinTier]; !ok {
			return Err(400, "invalid_placement", "placement.minTier must be bronze, silver, gold or platinum.")
		}
	}
	for k, v := range p.Categories {
		if _, ok := levelRank[v]; !ok {
			return Err(400, "invalid_placement", "placement.categories."+k+" must be low, medium, high or extreme.")
		}
	}
	return nil
}

// schedReq describes what a sandbox needs from a node.
type schedReq struct {
	ID        string // the sandbox ("": not made yet)
	Since     int64  // it waits in line since then (0: it does not yet)
	Size      api.SizeSpec
	Placement Placement
	Chain     []string // snapshot chain, newest first (locality)
	ImageID   string
	Only      string // must run on this node (fork of a running sandbox)
	Exclude   string
	Tried     []string   // nodes that refused this boot: not these
	Owners    []string   // users whose nodes are "own" (placement.trust)
	Encrypted bool       // the sandbox's disk is encrypted: guest-channel nodes only
	Rekey     bool       // a copy whose disk still has to get its own key: DiskRekey nodes only
	Resume    bool       // the same sandbox again: see onHolder
	Refused   string     // a node that just refused it for its disk: onHolder does not apply there
	Without   []*Sandbox // as if these had left their nodes
	Waiting   bool       // it waits without a node: not when it was stopped, or got its machine back, meanwhile
}

// capacity is what n shares, or with now what of it sandboxes may take right
// now: disk sizes count against the space left below its owner's limit, which
// falls as sandboxes write. Nodes before 0.1.6 only say Capacity.DiskGiB.
// A drive that its owner fills lowers the limit too, so without now it does not
// tell what may fit one day: see everFits.
func (n *Node) capacity(now bool) proto.Capacity {
	c, u := n.Info.Capacity, n.Usage
	if u.DiskLimitGiB > 0 {
		c.DiskGiB = u.DiskLimitGiB * proto.DiskSizesPerGiB
		if now {
			c.DiskGiB = max(0, u.DiskLimitGiB-u.DiskUsedGiB) * proto.DiskSizesPerGiB
		}
	}
	return c
}

// everFits: c, which n shares, is big enough for size. The disk a node of 0.1.6
// shares calls no usual size impossible: its drive may only be short right now.
func (n *Node) everFits(c proto.Capacity, size api.SizeSpec) bool {
	disk := max(c.DiskGiB, n.Info.Capacity.DiskGiB)
	return c.VCPU >= size.VCPU && c.MemoryMiB >= size.MemoryMiB && (disk == 0 || disk >= size.DiskGiB)
}

// onHolder is the capacity c of node n for req when n holds the disk to resume
// from (proto.Capacity.ResumeDiskGiB).
func (r schedReq) onHolder(n *Node, c proto.Capacity) proto.Capacity {
	if r.Resume && r.Refused != n.ID {
		c.DiskGiB = max(c.DiskGiB, c.ResumeDiskGiB)
	}
	return c
}

// encrypted: the request needs a node that can give the guest its disk key.
func (r schedReq) encrypted(s *Server) bool {
	return r.Encrypted || (len(r.Chain) > 0 && s.encryptedChain(r.Chain[0]))
}

// diskSpec is spec with the disk a sandbox really has: a disk never shrinks,
// so after a resume at a smaller type it keeps the largest it booted with
// (extra.diskGiB, bugs-r17-opus 9).
func diskSpec(sb *Sandbox, spec api.SizeSpec) api.SizeSpec {
	if d, _ := sb.Extra["diskGiB"].(float64); int(d) > spec.DiskGiB {
		spec.DiskGiB = int(d)
	}
	return spec
}

// snapshotDiskGiB: the disk size the sandbox that took snapshot id had
// recorded (0: none).
func (s *Server) snapshotDiskGiB(id string) int {
	var d int
	if id != "" {
		_ = s.DB.QueryRow(`SELECT COALESCE(json_extract(b.extra,'$.diskGiB'),0) FROM snapshots n JOIN sandboxes b ON b.id=n.sandbox_id WHERE n.id=?`, id).Scan(&d)
	}
	return d
}

// liveStates: the sandbox states that hold room on their node.
const liveStates = `state IN ('provisioning','provisioned','cloning','ready','idle','running','archiving')`

// reservedOn sums the sizes of the sandboxes the server placed on a node.
func (s *Server) reservedOn(nodeID string) proto.Usage {
	return s.reservations(nodeID)[nodeID].Usage
}

// reservations sums placed sandbox sizes per node, for one node or (nodeID
// "") all of them, in one query. A sandbox's disk counts at the largest it
// booted with (bugs-r17-opus 9). Those on spare or shared CPU time book no vCPUs.
func (s *Server) reservations(nodeID string) map[string]booking {
	out := map[string]booking{}
	q := `SELECT node_id, size, COALESCE(json_extract(extra,'$.diskGiB'),0) AS disk, COALESCE(json_extract(placement,'$.spare'),0) AS spare,
		COALESCE(json_extract(extra,'$.sharedCpu'),0) AS shared, COALESCE(json_extract(extra,'$.placedAt'),0)>? AS starting, COUNT(*)
		FROM sandboxes WHERE node_id IS NOT NULL AND deleted_at IS NULL AND ` + liveStates
	args := []any{store.Now() - startingFor.Milliseconds()}
	if nodeID != "" {
		q += ` AND node_id=?`
		args = append(args, nodeID)
	}
	rows, err := s.DB.Query(q+` GROUP BY node_id, size, disk, spare, shared, starting`, args...)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id, sz string
		var disk, n int
		var spare, shared, starting bool
		if rows.Scan(&id, &sz, &disk, &spare, &shared, &starting, &n) != nil {
			continue
		}
		spec, _ := api.SizeByName(sz)
		u, vcpu := out[id], n*spec.VCPU
		switch {
		case spare:
		case shared:
			u.shared += vcpu
		default:
			u.VCPU += vcpu
		}
		if starting && !spare {
			u.starting += vcpu
		}
		mem, disk := n*spec.MemoryMiB, n*max(spec.DiskGiB, disk)
		u.MemoryMiB, u.DiskGiB, u.VMs = u.MemoryMiB+mem, u.DiskGiB+disk, u.VMs+n
		if spare {
			u.spare.MemoryMiB, u.spare.DiskGiB, u.spare.VMs = u.spare.MemoryMiB+mem, u.spare.DiskGiB+disk, u.spare.VMs+n
		}
		out[id] = u
	}
	return out
}

type candidate struct {
	node   *Node
	gpu    string // the address of its GPU there (gpus.go)
	score  float64
	hot    bool // its host is busy (score includes -hotPenalty)
	shared bool // it would book no vCPUs there (sched_shared.go)
}

// matchReason returns "" when n satisfies the placement, else why not.
// owners: the users whose nodes count as the sandbox owner's own.
func matchReason(n *Node, p Placement, owners []string) string {
	if p.Node != "" && p.Node != n.ID && !strings.EqualFold(p.Node, n.Name) {
		return "not the pinned node"
	}
	own := n.OwnerID != "" && slices.Contains(owners, n.OwnerID)
	switch {
	case p.Trust == "own" && !own:
		return "not one of your nodes"
	case p.Trust == "trusted" && !own && !n.Trusted:
		return "not a trusted node"
	}
	// A detected GPU is not enough: the node must hand one to the VM
	// (VFIO passthrough configured and validated by the node owner).
	if p.GPU && len(n.Info.GPUs) == 0 {
		if len(n.Info.Bench.GPUs) > 0 {
			return "GPU present but not configured for passthrough"
		}
		return "no GPU"
	}
	if p.SharedGPU != "" && !sharesGPU(n.Info.SharedGPU, p.SharedGPU) && !slices.ContainsFunc(n.Info.GPUs, func(g proto.PassthroughGPU) bool { return sharesGPU(g.Shared, p.SharedGPU) }) {
		if n.Info.SharedGPU != nil {
			return "shares its GPU for OpenGL only"
		}
		return "shares no GPU"
	}
	if p.Nested && !n.Info.Bench.Virtualization.Nested {
		return "no nested virtualization"
	}
	if p.Spare && !n.Info.Spare {
		return "cannot run spare sandboxes (crowdvm-node too old)"
	}
	labels := n.AllLabels()
	for k, v := range p.Labels {
		if labels[k] != v {
			return "label " + k + " does not match"
		}
	}
	if p.MinTier != "" && tierRank[n.Info.Bench.Tier] < tierRank[p.MinTier] {
		return "tier below " + p.MinTier
	}
	for k, v := range p.Categories {
		if levelRank[n.Info.Bench.Categories[k]] < levelRank[v] {
			return k + " below " + v
		}
	}
	return ""
}

// pickNode chooses the best online node for req (caller holds schedMu).
func (s *Server) pickNode(req schedReq) (*Node, error) {
	c, err := s.pick(req)
	return c.node, err
}

func (s *Server) pick(req schedReq) (best candidate, err error) {
	online := s.nodes.online()
	if len(online) == 0 {
		return best, ErrD(503, "out_of_capacity", "No node is online right now.", map[string]any{"retryAfterSeconds": s.Cfg.RetryAfter, "reason": "no_nodes", "full": []string{"no node is online"}})
	}
	located := map[string]int{} // node -> best chain depth
	held := map[string]int64{}  // node -> bytes of the chain it holds; "": of the whole chain
	if len(req.Chain) > 0 {
		depth := map[string]int{}
		for d, id := range req.Chain {
			if _, ok := depth[id]; !ok {
				depth[id] = d
			}
		}
		args := make([]any, len(req.Chain))
		for i, id := range req.Chain {
			args[i] = id
		}
		ph := strings.TrimSuffix(strings.Repeat("?,", len(args)), ",")
		rows, err := s.DB.Query(`SELECT id, '', size_bytes FROM snapshots WHERE id IN (`+ph+`) UNION ALL
			SELECT snapshot_id, l.node_id, COALESCE(size_bytes,0) FROM snapshot_locations l LEFT JOIN snapshots s ON s.id=snapshot_id WHERE snapshot_id IN (`+ph+`)`, append(args, args...)...)
		if err == nil {
			for rows.Next() {
				var sn, nid string
				var size int64
				if rows.Scan(&sn, &nid, &size) == nil {
					held[nid] += size
					if d, ok := located[nid]; !ok || depth[sn] < d {
						located[nid] = depth[sn]
					}
				}
			}
			rows.Close()
		}
	}
	nodes, err := s.Nodes() // one query for the pool, not one per node
	if err != nil {
		return best, err
	}
	reserved := s.reservations("")
	var queue []*gpuWaiter // no GPU to wait for: no line
	if slices.ContainsFunc(nodes, func(n *Node) bool { return len(n.Info.GPUs) > 0 }) {
		queue = s.gpuQueue()
	}
	var gpus map[string][]*gpuCard
	if len(queue) > 0 || req.Placement.GPU || req.Placement.SharedGPU != "" {
		gpus = s.gpuCards(nodes, queue)
	}
	// After the reservations: one that has left meanwhile must not make room twice.
	req.Without = slices.DeleteFunc(slices.Clone(req.Without), func(w *Sandbox) bool {
		return !slices.ContainsFunc(s.sparesOn(w.NodeID), func(sb *Sandbox) bool { return sb.ID == w.ID })
	})
	now := time.Now()
	var cands []candidate
	var reasons []string
	var full []string // why the nodes that match have no room
	noRoom := ""      // why a node cannot take the disk itself
	matching := 0
	encrypted := req.encrypted(s)
	haveCurrent := s.currentNodeOnline() // else outdated nodes still serve (compat.go)
	for _, n := range nodes {
		id := n.ID
		conn := online[id]
		if conn == nil || n.Disabled {
			if p := req.Placement.Node; p != "" && (p == id || strings.EqualFold(p, n.Name)) {
				full = append(full, n.Name+" is offline")
			}
			continue
		}
		if req.Only != "" && id != req.Only {
			continue
		}
		if id == req.Exclude {
			continue
		}
		if why := matchReason(n, req.Placement, req.Owners); why != "" {
			reasons = append(reasons, n.Name+": "+why)
			continue
		}
		if slices.Contains(req.Tried, id) {
			full = append(full, n.Name+": just refused it")
			continue
		}
		if n.Info.Paused { // a new sandbox only: the owner paused the node
			full = append(full, n.Name+": paused by its owner")
			continue
		}
		if nodeOutdated(n) && haveCurrent { // like a pause: it can come back once updated
			reasons = append(reasons, n.Name+": crowdvm-node misses a required update")
			continue
		}
		if encrypted && !n.Info.GuestChannel {
			reasons = append(reasons, n.Name+": cannot unlock an encrypted disk (crowdvm-node too old)")
			continue
		}
		if req.Rekey && !n.Info.DiskRekey {
			reasons = append(reasons, n.Name+": cannot give a copy its own disk key (crowdvm-node too old)")
			continue
		}
		matching++
		gpu, why := pickCard(n, gpus[id], req)
		if why != "" {
			full = append(full, n.Name+": "+why)
			continue
		}
		d, ok := located[id]
		newest := ok && d == 0
		capacity := n.capacity(true)
		if newest {
			capacity = req.onHolder(n, capacity)
		}
		used, ll := reserved[id], conn.liveLoad(now)
		if !req.Placement.Spare { // a spare one ends when the room is needed
			k := kept(gpus[id], req)
			used.VCPU, used.MemoryMiB, used.VMs = used.VCPU+k.VCPU, used.MemoryMiB+k.MemoryMiB, used.VMs+k.VMs
		}
		if req.Placement.Spare {
			used.VCPU, why = s.spareRoom(n, req, ll)
		}
		for _, w := range req.Without {
			if w.NodeID == id {
				used.Usage, ll = without(w, used.Usage, ll)
			}
		}
		load, hot, shared := 0.0, false, false
		switch {
		case why != "":
		case req.Placement.Spare:
			load, hot, why = assess(capacity, used.Usage, req.Size, ll)
		default:
			load, hot, shared, why = n.fit(capacity, used, req.Size, ll)
		}
		if why != "" {
			full = append(full, n.Name+": "+why)
			continue
		}
		// Past a limit that its owner set, all sandboxes there could write nothing.
		if u, missing := n.Usage, held[""]-held[id]; u.DiskLimitSet && !newest && missing > int64(u.DiskLimitGiB-u.DiskUsedGiB)<<30 {
			noRoom = fmt.Sprintf("%s would have to download %.1f GiB of its disk and has %d GiB left below its disk limit", n.Name, float64(missing)/(1<<30), u.DiskLimitGiB-u.DiskUsedGiB)
			full = append(full, noRoom)
			continue
		}
		backedOff := s.backedOff(id, now)
		hot = hot || backedOff
		score := load + float64(n.Info.Bench.Score)/20
		if hot {
			score -= hotPenalty
		}
		if shared {
			score -= sharedPenalty
		}
		if newest {
			score += 1000
		} else if ok {
			score += 500 - float64(d)
		}
		if backedOff && !newest { // a local resume still beats moving the disk
			score -= backoffPenalty
		}
		if req.ImageID != "" && slices.Contains(n.Info.Images, req.ImageID) {
			score += 50
		}
		cands = append(cands, candidate{node: n, gpu: gpu, score: score, hot: hot, shared: shared})
	}
	if len(cands) == 0 {
		sort.Strings(full)
		reasons = append(reasons, full...)
		sort.Strings(reasons)
		reason := "full"
		msg := fmt.Sprintf("No node has room for a %s sandbox right now.", req.Size.Name)
		if matching == 0 {
			reason = "no_matching_node"
			msg = "No online node matches the placement requirements."
			if req.Only != "" {
				msg = "The node that holds this sandbox is offline or full."
			}
		}
		details := map[string]any{"retryAfterSeconds": s.Cfg.RetryAfter, "reason": reason, "nodes": reasons, "full": full}
		if noRoom != "" {
			details["noRoom"] = noRoom
		}
		return best, ErrD(503, "out_of_capacity", msg, details)
	}
	sort.Slice(cands, func(i, j int) bool {
		if cands[i].score != cands[j].score {
			return cands[i].score > cands[j].score
		}
		return cands[i].node.ID < cands[j].node.ID
	})
	best = cands[0]
	s.Log.Debug("placement", "node", best.node.Name, "score", int(best.score), "hot", best.hot, "sharedCpu", best.shared, "candidates", len(cands), "size", req.Size.Name)
	return best, nil
}

// fullNodes is what pickNode's error says of each node that matches the request.
func fullNodes(err error) []string {
	var e *api.Error
	if !errors.As(err, &e) {
		return nil
	}
	full, _ := e.Err.Details["full"].([]string)
	return full
}

// whyFull is ": " and the first of fullNodes for a message, or why no node matches,
// else "".
func whyFull(err error) string {
	full := fullNodes(err)
	if e := (*api.Error)(nil); len(full) == 0 && errors.As(err, &e) {
		full, _ = e.Err.Details["nodes"].([]string)
	}
	if len(full) > 5 {
		full = append(slices.Clone(full[:5]), fmt.Sprintf("and %d more", len(full)-5))
	}
	if len(full) == 0 {
		return ""
	}
	return ": " + strings.Join(full, "; ")
}

// ownersFor lists the users whose nodes are "own" for a sandbox of
// owner (and org): the owner, plus every member of the organization.
func (s *Server) ownersFor(owner, org string) []string {
	out := []string{owner}
	if org == "" {
		return out
	}
	rows, err := s.DB.Query(`SELECT user_id FROM org_members WHERE org_id=?`, org)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var u string
		if rows.Scan(&u) == nil && u != owner {
			out = append(out, u)
		}
	}
	return out
}

// needsRekey: a copy made with newDiskKey, until its disk has its own key.
func (s *Server) needsRekey(sbID string) (yes bool) {
	_ = s.DB.QueryRow(`SELECT rekey_from!='' OR (COALESCE(json_extract(extra,'$.newDiskKey'),0)=1 AND COALESCE(data_key,'')='') FROM sandboxes WHERE id=?`, sbID).Scan(&yes)
	return yes
}

// placeSandbox picks a node and atomically assigns it with the new state.
func (s *Server) placeSandbox(sbID, state string, req schedReq) (*Node, error) {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	req.ID, req.Rekey = sbID, s.needsRekey(sbID)
	best, err := s.pick(req)
	if err != nil {
		return nil, err
	}
	n, spec := best.node, req.Size
	// neverUp until its guest answers (reconcileVM): until then the node holds
	// nothing of it that is newer than its last save. boot.run: this server
	// boots it (continueBoot).
	res, err := s.DB.Exec(`UPDATE sandboxes SET node_id=?, state=?, size=?, updated_at=?, extra=json_set(extra,'$.neverUp',json('true'),'$.boot',json_object('run',?),'$.sharedCpu',json(?),'$.gpuCard',?,'$.placedAt',?) WHERE id=? AND state NOT IN ('ready','idle','running')
		AND (? OR node_id IS NULL AND state IN ('provisioning','cloning'))`, n.ID, state, spec.Name, store.Now(), s.startedAt, strconv.FormatBool(best.shared), best.gpu, store.Now(), sbID, !req.Waiting)
	if err != nil {
		return nil, err
	}
	if k, _ := res.RowsAffected(); k == 0 {
		return nil, errInUse
	}
	return n, nil
}

// errInUse: the node of a sandbox came back with its machine while a resume,
// which read the sandbox before, starts it again. Somebody may work in it by now.
// Or a waiting boot is not wanted any more (schedReq.Waiting).
var errInUse = errors.New("the sandbox works again")

// fitsInstead names the largest standard size that would start now ("":
// none), for a create that does not wait.
func (s *Server) fitsInstead(req schedReq, allowed func(api.SizeSpec) bool) string {
	s.schedMu.Lock()
	defer s.schedMu.Unlock()
	for _, sz := range slices.Backward(api.Sizes) {
		req.Size = sz
		if _, err := s.pickNode(req); err == nil && allowed(sz) {
			return sz.Name
		}
	}
	return ""
}

// canEverFit reports per size whether some online node could host it.
func (s *Server) sizeAvailability() map[string]string {
	out := map[string]string{}
	online := s.nodes.online()
	haveCurrent := s.currentNodeOnline()
	for _, sz := range api.Sizes {
		reason := "no node is online"
		for id := range online {
			n, err := s.NodeByID(id)
			if err != nil || n.Disabled || (haveCurrent && nodeOutdated(n)) {
				continue
			}
			c := n.capacity(false)
			fits := n.everFits(c, sz)
			if n.Info.Paused {
				if fits {
					reason = "only a node its owner paused can host " + sz.Name + " (a request waits until it is resumed)"
				} else if reason == "no node is online" {
					reason = "every online node is paused by its owner"
				}
				continue
			}
			if fits {
				reason = ""
				break
			}
			if !strings.HasPrefix(reason, "only a node its owner paused") {
				reason = "no node in the pool is big enough for " + sz.Name
			}
		}
		out[sz.Name] = reason
	}
	return out
}

// defaultImage returns the base image for new sandboxes.
func (s *Server) defaultImage() string {
	if s.Cfg.DefaultImage != "" {
		return s.Cfg.DefaultImage
	}
	var id string
	if s.DB.QueryRow(`SELECT id FROM images ORDER BY created_at DESC LIMIT 1`).Scan(&id) == nil {
		return id
	}
	count := map[string]int{}
	for nid := range s.nodes.online() {
		if n, err := s.NodeByID(nid); err == nil {
			for _, im := range n.Info.Images {
				count[im]++
			}
		}
	}
	best := ""
	for im, c := range count {
		if c > count[best] || (c == count[best] && im > best) {
			best = im
		}
	}
	return best
}
