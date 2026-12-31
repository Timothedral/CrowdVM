package server

import (
	"sync/atomic"
	"time"
)

// uploadMax is how long somebody waits for a layer at most: the progress may be
// that of other layers of its node.
const uploadMax = 24 * time.Hour

// snapshotUploadProgress is the last time the server stored a layer of this
// chain or received bytes from a holder of a missing layer. A layer can wait
// behind other uploads on its node.
func (s *Server) snapshotUploadProgress(id string) int64 {
	rows, err := s.DB.Query(`WITH RECURSIVE chain(id) AS (
		VALUES(?) UNION SELECT s.parent_id FROM snapshots s JOIN chain c ON s.id=c.id WHERE s.parent_id IS NOT NULL
	) SELECT COALESCE(s.uploaded_at,0),COALESCE(l.node_id,'')
	FROM chain c JOIN snapshots s ON s.id=c.id
	LEFT JOIN snapshot_locations l ON l.snapshot_id=c.id AND s.uploaded_at IS NULL
	WHERE s.purged_at IS NULL`, id)
	if err != nil {
		return 0
	}
	defer rows.Close()
	var last int64
	for rows.Next() {
		var stored int64
		var node string
		if rows.Scan(&stored, &node) != nil {
			continue
		}
		last = max(last, stored)
		if v, ok := s.snapshotUploads.Load(node); ok {
			last = max(last, v.(*atomic.Int64).Load())
		}
	}
	return last
}
