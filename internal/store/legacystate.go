package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"
)

// LegacyState is how a local sqlite database and a shared store stand to each
// other: what decides whether copying the first into the second is safe, and
// whether it may happen without anyone asking.
type LegacyState struct {
	// Exists: there is a local database to copy.
	Exists bool
	// Recorded: the shared store says this node's copy already completed, at
	// RecordedAt (Unix ms).
	Recorded   bool
	RecordedAt int64
	// History: this node already has audit rows in the shared store, the oldest
	// written at Oldest (Unix ms).
	History bool
	Oldest  int64
	// SameIDs: the local file's first row is in the shared store under the id a
	// copy derives for it (importIDs), so a copy ran — or was cut short — and
	// running it again only adds what is missing.
	SameIDs bool
}

// Automatic reports whether a starting daemon may copy without being asked: a
// node with no history here yet, or one whose copy was cut short. A node that
// has been living in the shared store needs the operator's word, since pending
// escalations and reservations from before would come back to life in it.
func (s LegacyState) Automatic() bool {
	return s.Exists && !s.Recorded && (!s.History || s.SameIDs)
}

// Wanted is Automatic, for an import that has been due since the given time
// (Unix ms, 0 = it has not): history made while it waited is no reason against
// it, history from before is.
func (s LegacyState) Wanted(since int64) bool {
	return s.Automatic() || since != 0 && s.Exists && !s.Recorded && s.Oldest >= since
}

// ReadLegacyState compares the sqlite database at legacyPath with dst. The
// local file is only opened when dst has no record of the copy, so the start of
// an already-imported node costs one read of its own store. A state returned
// WITH an error is what was known before the local file failed to read; one
// where dst itself could not be read says nothing at all.
func ReadLegacyState(ctx context.Context, legacyPath string, dst *Store) (LegacyState, error) {
	if _, err := os.Stat(legacyPath); errors.Is(err, fs.ErrNotExist) {
		return LegacyState{}, nil
	} else if err != nil {
		return LegacyState{}, err
	}
	st, err := dst.sharedState(ctx, dst.db)
	if err != nil {
		return LegacyState{}, err
	}
	if st.Recorded {
		return st, nil
	}
	src, err := Open(legacyPath)
	if err != nil {
		return st, fmt.Errorf("open %s: %w", legacyPath, err)
	}
	defer src.Close()
	// The first audit row counts as written at the earliest time any row after
	// it was (importTimes), so its id needs no other row to be read.
	var first sql.NullInt64
	if err := src.db.QueryRowContext(ctx, `SELECT MIN(created_at) FROM audit_log WHERE created_at BETWEEN ? AND ?`,
		int64(idEpochMs), unix(time.Now())).Scan(&first); err != nil {
		return st, err
	}
	if first.Valid {
		id := newImportIDs(NodeBits(dst.self)).next("audit_log", first.Int64)
		if err := dst.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM audit_log WHERE node_id = ? AND id = ?)`,
			dst.self, id).Scan(&st.SameIDs); err != nil {
			return st, err
		}
	}
	return st, nil
}

// sharedState is the half of the state the shared store alone answers.
func (s *Store) sharedState(ctx context.Context, q rowQueryer) (LegacyState, error) {
	st := LegacyState{Exists: true}
	err := q.QueryRowContext(ctx, `SELECT imported_at FROM legacy_imports WHERE node_id = ?`, s.self).Scan(&st.RecordedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return st, err
	}
	st.Recorded = err == nil
	var oldest sql.NullInt64
	err = q.QueryRowContext(ctx, `SELECT MIN(created_at) FROM audit_log WHERE node_id = ?`, s.self).Scan(&oldest)
	st.History, st.Oldest = oldest.Valid, oldest.Int64
	return st, err
}

// ImportRecorded reports whether this node's import is recorded as complete.
func (s *Store) ImportRecorded(ctx context.Context) (bool, error) {
	st, err := s.sharedState(ctx, s.db)
	return st.Recorded, err
}
