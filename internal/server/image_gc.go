package server

import (
	"time"

	"github.com/crowdvm/crowdvm/internal/server/store"
)

func init() {
	store.Register("image_gc", store.Migration{Version: 1, SQL: `ALTER TABLE images ADD COLUMN last_needed_at INTEGER;
		CREATE INDEX snapshots_image ON snapshots(image_id) WHERE purged_at IS NULL`})
}

// imageGrace: how long a base image stays after the last time it was needed.
const imageGrace = 7 * 24 * time.Hour

// unneededImages notes which images are needed now and returns those that were
// not for imageGrace. Needed are the default image, the newest of each name
// (the id without its version), and the image of every sandbox that is not
// deleted (whatever its state) and of every snapshot that is not purged: saves,
// forks and layers only a node holds are all rows there. A row that does not say
// its image could need any of them.
func (s *Server) unneededImages() (ids []string, err error) {
	now := store.Now()
	if _, err := s.DB.Exec(`WITH used(id) AS (
			SELECT image_id FROM sandboxes WHERE deleted_at IS NULL
			UNION SELECT image_id FROM snapshots WHERE purged_at IS NULL)
		UPDATE images SET last_needed_at=?1 WHERE last_needed_at IS NULL OR id=?2
			OR created_at=(SELECT MAX(n.created_at) FROM images n WHERE rtrim(n.id,'0123456789.')=rtrim(images.id,'0123456789.'))
			OR id IN (SELECT id FROM used) OR '' IN (SELECT id FROM used)`, now, s.defaultImage()); err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`SELECT id FROM images WHERE last_needed_at<? ORDER BY id`, now-imageGrace.Milliseconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// sweepImages erases the server's copy of unneeded images. Their rows stay, so
// that nodes learn of it whenever they ask (handleNodeImages).
func (s *Server) sweepImages() {
	ids, err := s.unneededImages()
	if err != nil {
		s.Log.Warn("could not look for old base images", "err", err)
		return
	}
	for _, id := range ids {
		bi, err := s.Blobs.Stat(store.BlobImage, id)
		if err != nil {
			continue // erased before
		}
		if err := s.Blobs.Delete(store.BlobImage, id); err != nil {
			s.Log.Warn("could not erase an old base image", "image", id, "err", err)
			continue
		}
		s.Log.Info("erased a base image nothing needed for a week", "image", id, "bytes", bi.Size)
	}
}
