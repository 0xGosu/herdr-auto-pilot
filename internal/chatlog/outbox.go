package chatlog

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

var _ ports.ChatOutbox = (*Log)(nil)

// The outbox is what this machine still owes the others: one row per message
// and machine, gone once that machine says it stored the message. It is kept
// here, not in memory, so nothing is lost across a daemon restart.
const outboxSchema = `
CREATE TABLE IF NOT EXISTS deliveries (
	seq        INTEGER NOT NULL,
	node_id    TEXT    NOT NULL,
	-- Set once the message also waits in the shared database.
	held       INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	PRIMARY KEY (seq, node_id)
);
CREATE INDEX IF NOT EXISTS deliveries_node ON deliveries(node_id, seq);
`

// Address queues every message self posted since the last call for each of
// nodes, and moves past them: a machine that appears later is not sent what was
// said before it was there. Messages from other machines are never passed on;
// each sender reaches everyone itself.
func (l *Log) Address(ctx context.Context, self string, nodes []string, now time.Time) error {
	db, err := l.file.DB()
	if err != nil {
		return err
	}
	var from, to int64
	err = db.QueryRowContext(ctx, `SELECT value FROM marks WHERE key = 'addressed'`).Scan(&from)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err := db.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM messages`).Scan(&to); err != nil || to <= from {
		return err
	}
	return l.tx(ctx, func(tx *sql.Tx) error {
		for _, n := range nodes {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO deliveries (seq, node_id, created_at)
				SELECT seq, ?, ? FROM messages WHERE seq > ? AND seq <= ? AND node_id = ?
				ON CONFLICT DO NOTHING`, n, now.UnixMilli(), from, to, self); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO marks (key, value) VALUES ('addressed', ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`, to)
		return err
	})
}

// Undelivered returns the oldest messages node has not confirmed.
func (l *Log) Undelivered(ctx context.Context, node string, limit int) ([]domain.ChatMessage, error) {
	return l.query(ctx, `SELECT `+columns+` FROM messages
		WHERE seq IN (SELECT seq FROM deliveries WHERE node_id = ?) ORDER BY seq LIMIT ?`, node, limit)
}

// Overdue returns messages queued for node before cutoff that do not yet wait
// in the shared database.
func (l *Log) Overdue(ctx context.Context, node string, cutoff time.Time, limit int) ([]domain.ChatMessage, error) {
	return l.query(ctx, `SELECT `+columns+` FROM messages
		WHERE seq IN (SELECT seq FROM deliveries WHERE node_id = ? AND held = 0 AND created_at < ?)
		ORDER BY seq LIMIT ?`, node, cutoff.UnixMilli(), limit)
}

// MarkHeld records that the message now waits in the shared database for node.
func (l *Log) MarkHeld(ctx context.Context, node string, seq int64) error {
	db, err := l.file.DB()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE deliveries SET held = 1 WHERE node_id = ? AND seq = ?`, node, seq)
	return err
}

// Delivered settles one message node confirmed, reporting whether a copy may
// still wait in the shared database.
func (l *Log) Delivered(ctx context.Context, node, id string) (held bool, err error) {
	db, err := l.file.DB()
	if err != nil {
		return false, err
	}
	err = db.QueryRowContext(ctx, `DELETE FROM deliveries
		WHERE node_id = ? AND seq = (SELECT seq FROM messages WHERE id = ?) RETURNING held`, node, id).Scan(&held)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return held, err
}

// Waiting counts the unconfirmed messages per machine.
func (l *Log) Waiting(ctx context.Context) (map[string]int, error) {
	db, err := l.file.DB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT node_id, COUNT(*) FROM deliveries GROUP BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var node string
		var n int
		if err := rows.Scan(&node, &n); err != nil {
			return nil, err
		}
		out[node] = n
	}
	return out, rows.Err()
}
