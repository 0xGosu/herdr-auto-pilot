// Package chatlog is this machine's copy of the chat (`hap chat`): every
// message posted here, in one SQLite file in the state directory.
//
// It is deliberately NOT a table in the main store. That store may be shared by
// several machines through a server, and the libsql replica copies every table
// in it: message bodies would all pass through the server, where they are meant
// to stay on the machines that talk. A plain file is also open to every hap
// process, including a CLI under a shared engine, where only the daemon may
// open the store. (The channel LIST is in the main store: every machine must
// agree on it.)
//
// Seq is SQLite's AUTOINCREMENT rowid: strictly increasing, never reused after
// a prune, and different on every machine. It is a reading cursor; a message's
// identity is its ID.
package chatlog

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/localdb"
)

// FileName is the log's file name inside the state directory.
const FileName = "chat.db"

// Retention is how long this machine keeps a message.
const Retention = 7 * 24 * time.Hour

// MaxPerChannel is how many messages a channel keeps; the oldest make room.
// Unlike Retention it holds with no daemon running to sweep the log.
const MaxPerChannel = 5000

const schema = `
CREATE TABLE IF NOT EXISTS messages (
	seq     INTEGER PRIMARY KEY AUTOINCREMENT,
	id      TEXT    NOT NULL UNIQUE,
	channel TEXT    NOT NULL,
	agent   TEXT    NOT NULL,
	machine TEXT    NOT NULL,
	node_id TEXT    NOT NULL,
	sent_at INTEGER NOT NULL,
	-- When THIS machine stored it, which is what retention counts from: the
	-- sender's clock is another machine's, and a message that arrives late
	-- must not be pruned before anyone could read it.
	stored_at INTEGER NOT NULL,
	body    TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS messages_channel ON messages(channel, seq);
CREATE INDEX IF NOT EXISTS messages_stored ON messages(stored_at);
CREATE TABLE IF NOT EXISTS members (
	channel     TEXT    NOT NULL,
	agent_id    TEXT    NOT NULL,
	terminal_id TEXT    NOT NULL,
	left_it     INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (channel, agent_id)
);
CREATE TABLE IF NOT EXISTS wakes (
	seq         INTEGER NOT NULL,
	agent_id    TEXT    NOT NULL,
	terminal_id TEXT    NOT NULL,
	channel     TEXT    NOT NULL,
	sender      TEXT    NOT NULL,
	due_at      INTEGER NOT NULL,
	PRIMARY KEY (seq, agent_id)
);
-- seen: messages an agent read before the daemon searched them for mentions.
CREATE TABLE IF NOT EXISTS seen (
	seq      INTEGER NOT NULL,
	agent_id TEXT    NOT NULL,
	PRIMARY KEY (seq, agent_id)
);
-- marks: 'scan' is the last seq searched for mentions; 'agent:<id>' and
-- 'channel:<name>' are when each was last woken (unix ms).
CREATE TABLE IF NOT EXISTS marks (
	key   TEXT    PRIMARY KEY,
	value INTEGER NOT NULL
);
-- woken: every wake of the last day (ClaimWakes), for the hourly cap.
CREATE TABLE IF NOT EXISTS woken (
	agent_id TEXT    NOT NULL,
	at       INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS woken_agent ON woken(agent_id, at);
-- A log written before mentions existed: what it already holds wakes nobody.
INSERT INTO marks (key, value)
	SELECT 'scan', COALESCE((SELECT seq FROM sqlite_sequence WHERE name = 'messages'), 0)
	WHERE NOT EXISTS (SELECT 1 FROM marks WHERE key = 'scan');
`

// Log is a lazily opened handle on the chat log (see localdb.File).
type Log struct {
	file          *localdb.File
	maxPerChannel int
}

// InStateDir returns a handle on the log in stateDir, opened on first use.
func InStateDir(stateDir string) *Log {
	return &Log{file: localdb.New(filepath.Join(stateDir, FileName), schema+outboxSchema), maxPerChannel: MaxPerChannel}
}

// Path is the log's file path.
func (l *Log) Path() string { return l.file.Path() }

// NewID returns a fresh message id.
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (it aborts instead)
	return hex.EncodeToString(b[:])
}

// Append stores m and returns its sequence number here, or 0 when a message
// with this ID is already in the log.
func (l *Log) Append(ctx context.Context, m domain.ChatMessage) (int64, error) {
	db, err := l.file.DB()
	if err != nil {
		return 0, err
	}
	if m.ID == "" {
		return 0, errors.New("append chat message: no id")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	res, err := tx.ExecContext(ctx, `
		INSERT INTO messages (id, channel, agent, machine, node_id, sent_at, stored_at, body)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(id) DO NOTHING`,
		m.ID, m.Channel, m.Agent, m.Machine, m.NodeID, m.SentAt.UnixMilli(), time.Now().UnixMilli(), m.Body)
	if err != nil {
		return 0, fmt.Errorf("append chat message: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return 0, err
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE channel = ?1 AND seq <=
		(SELECT seq FROM messages WHERE channel = ?1 ORDER BY seq DESC LIMIT 1 OFFSET ?2)`, m.Channel, l.maxPerChannel); err != nil {
		return 0, err
	}
	return seq, tx.Commit()
}

// SentSince counts the messages agent posted on node since the given time, by
// this machine's clock.
func (l *Log) SentSince(ctx context.Context, node, agent string, since time.Time) (int, error) {
	db, err := l.file.DB()
	if err != nil {
		return 0, err
	}
	var n int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE stored_at > ? AND node_id = ? AND agent = ?`,
		since.UnixMilli(), node, agent).Scan(&n)
	return n, err
}

const columns = `seq, id, channel, agent, machine, node_id, sent_at, body`

// Latest returns the channel's newest messages, up to limit, oldest first.
func (l *Log) Latest(ctx context.Context, channel string, limit int) ([]domain.ChatMessage, error) {
	msgs, err := l.query(ctx, `SELECT `+columns+` FROM messages WHERE channel = ? ORDER BY seq DESC LIMIT ?`, channel, limit)
	slices.Reverse(msgs)
	return msgs, err
}

// Page returns up to limit of the channel's messages, oldest first, leaving out
// the newest offset, and how many the channel has in all. A message past
// Retention counts for neither: only a running daemon prunes it.
func (l *Log) Page(ctx context.Context, channel string, offset, limit int) (msgs []domain.ChatMessage, total int, err error) {
	db, err := l.file.DB()
	if err != nil {
		return nil, 0, err
	}
	// One transaction: a message stored between the two reads would push one off
	// the page that the count does not know of.
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	cutoff := time.Now().Add(-Retention).UnixMilli()
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE channel = ? AND stored_at >= ?`,
		channel, cutoff).Scan(&total); err != nil {
		return nil, 0, err
	}
	msgs, err = scanMessages(ctx, tx, `SELECT `+columns+` FROM messages WHERE channel = ? AND stored_at >= ?
		ORDER BY seq DESC LIMIT ? OFFSET ?`, channel, cutoff, limit, offset)
	slices.Reverse(msgs)
	return msgs, total, err
}

// Since returns up to limit of the channel's messages after seq, oldest first.
func (l *Log) Since(ctx context.Context, channel string, after int64, limit int) ([]domain.ChatMessage, error) {
	return l.query(ctx, `SELECT `+columns+` FROM messages WHERE channel = ? AND seq > ? ORDER BY seq LIMIT ?`, channel, after, limit)
}

// Newest returns the last message of every channel that has one.
func (l *Log) Newest(ctx context.Context) ([]domain.ChatMessage, error) {
	return l.query(ctx, `SELECT `+columns+` FROM messages WHERE seq IN (SELECT MAX(seq) FROM messages GROUP BY channel) ORDER BY channel`)
}

// Recent returns the newest messages of all channels, up to limit, oldest first.
func (l *Log) Recent(ctx context.Context, limit int) ([]domain.ChatMessage, error) {
	msgs, err := l.query(ctx, `SELECT `+columns+` FROM messages ORDER BY seq DESC LIMIT ?`, limit)
	slices.Reverse(msgs)
	return msgs, err
}

// CountSince counts the channel's messages after seq.
func (l *Log) CountSince(ctx context.Context, channel string, after int64) (int, error) {
	db, err := l.file.DB()
	if err != nil {
		return 0, err
	}
	var n int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE channel = ? AND seq > ?`, channel, after).Scan(&n)
	return n, err
}

func (l *Log) query(ctx context.Context, q string, args ...any) ([]domain.ChatMessage, error) {
	db, err := l.file.DB()
	if err != nil {
		return nil, err
	}
	return scanMessages(ctx, db, q, args...)
}

// scanMessages runs a query for columns on the database or a transaction.
func scanMessages(ctx context.Context, db interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}, q string, args ...any) ([]domain.ChatMessage, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ChatMessage
	for rows.Next() {
		var m domain.ChatMessage
		var at int64
		if err := rows.Scan(&m.Seq, &m.ID, &m.Channel, &m.Agent, &m.Machine, &m.NodeID, &at, &m.Body); err != nil {
			return nil, err
		}
		m.SentAt = time.UnixMilli(at)
		out = append(out, m)
	}
	return out, rows.Err()
}

// Head is the highest sequence number ever assigned (0 for a fresh log),
// whatever has been pruned since.
func (l *Log) Head(ctx context.Context) (int64, error) {
	db, err := l.file.DB()
	if err != nil {
		return 0, err
	}
	var head int64
	err = db.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name = 'messages'`).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return head, err
}

// Counts returns how many retained messages each channel has.
func (l *Log) Counts(ctx context.Context) (map[string]int, error) {
	db, err := l.file.DB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT channel, COUNT(*) FROM messages GROUP BY channel`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var name string
		var n int
		if err := rows.Scan(&name, &n); err != nil {
			return nil, err
		}
		out[name] = n
	}
	return out, rows.Err()
}

// Prune deletes every message this machine stored before cutoff, with any wake
// or delivery still waiting on one, and reports how many messages went.
func (l *Log) Prune(ctx context.Context, cutoff time.Time) (int64, error) {
	db, err := l.file.DB()
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(ctx, `DELETE FROM messages WHERE stored_at < ?`, cutoff.UnixMilli())
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	for _, q := range []string{
		`DELETE FROM seen WHERE seq NOT IN (SELECT seq FROM messages)`,
		`DELETE FROM wakes WHERE seq NOT IN (SELECT seq FROM messages)`,
		`DELETE FROM deliveries WHERE seq NOT IN (SELECT seq FROM messages)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			return n, err
		}
	}
	return n, nil
}

// Close releases the database, if it was ever opened, and refuses every later
// call.
func (l *Log) Close() error { return l.file.Close() }
