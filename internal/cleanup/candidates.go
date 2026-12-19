// Package cleanup provides offline, administrator-only ghost retirement checks.
package cleanup

import (
	"context"
	"database/sql"
	"errors"
)

type Candidate struct {
	UID  int64
	Room string
}

// Candidates considers the entire bridge, never just one receiver's portals.
// Only one historical group membership may exist, and its owner must have
// explicitly hidden the group. Absence of a portal is insufficient evidence.
func Candidates(ctx context.Context, tx *sql.Tx) ([]Candidate, error) {
	var incomplete bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM users u WHERE (u.max_viewer_id > 0 OR u.is_authed OR u.token <> '')
		AND NOT EXISTS (SELECT 1 FROM max_ghost_refs r WHERE r.kind='login'
			AND r.receiver_mxid=u.mxid AND r.user_id=u.max_viewer_id)
	)`).Scan(&incomplete)
	if err != nil {
		return nil, err
	}
	if incomplete {
		return nil, errors.New("missing MAX contact list for at least one login")
	}
	// Check every DM, including unlinked ones. XOR is done in Go to use the
	// same expression on SQLite and PostgreSQL.
	rows, err := tx.QueryContext(ctx, `SELECT p.chat_id, u.max_viewer_id FROM portals p
		LEFT JOIN users u ON u.mxid=p.receiver_mxid WHERE p.chat_id>0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	protected := make(map[int64]bool)
	for rows.Next() {
		var cid, viewer int64
		if err := rows.Scan(&cid, &viewer); err != nil {
			return nil, err
		}
		if viewer <= 0 {
			return nil, errors.New("cannot identify owner of a MAX dialog")
		}
		protected[viewer^cid] = true
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	refs, err := tx.QueryContext(ctx, `SELECT r.user_id, r.room_id FROM max_ghost_refs r
		JOIN portals p ON p.receiver_mxid=r.receiver_mxid AND p.chat_id=r.chat_id
		JOIN users u ON u.mxid=r.receiver_mxid AND u.max_viewer_id>0
		WHERE r.kind='join' AND r.chat_id<0 AND r.room_id<>'' AND r.user_id>0 AND r.user_id<>543835
		  AND p.ignored AND p.room_id='' AND p.chat_type IN ('CHAT','GROUP')
		  AND NOT EXISTS (SELECT 1 FROM portals other WHERE other.room_id=r.room_id
				OR (other.chat_id=r.chat_id AND other.room_id<>''))
		  AND NOT EXISTS (SELECT 1 FROM users login WHERE login.max_viewer_id=r.user_id)
		  AND NOT EXISTS (
			SELECT 1 FROM max_ghost_refs x WHERE x.user_id=r.user_id AND
			 (x.receiver_mxid<>r.receiver_mxid OR x.kind IN ('login','contact') OR
			 (x.kind='join' AND (x.room_id<>r.room_id OR x.chat_id<>r.chat_id))))
		ORDER BY r.user_id`)
	if err != nil {
		return nil, err
	}
	defer refs.Close()
	var found []Candidate
	for refs.Next() {
		var c Candidate
		if err := refs.Scan(&c.UID, &c.Room); err != nil {
			return nil, err
		}
		if !protected[c.UID] {
			found = append(found, c)
		}
	}
	return found, refs.Err()
}
