package chatlog

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

const markScan = "scan"

// wokenFor is how long single wakes are remembered, for WakesSince.
const wokenFor = 24 * time.Hour

func markAgent(id string) string     { return "agent:" + id }
func markChannel(name string) string { return "channel:" + name }

// Join puts an agent in a channel. Leaving is remembered: merely looking at a
// channel afterwards does not put the agent back, only rejoin (posting) does.
// herdr reuses pane ids, so a different terminal is a different agent and
// starts clean.
func (l *Log) Join(ctx context.Context, channel, agentID, terminalID string, rejoin bool) error {
	db, err := l.file.DB()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `
		INSERT INTO members (channel, agent_id, terminal_id) VALUES (?1, ?2, ?3)
		ON CONFLICT(channel, agent_id) DO UPDATE SET terminal_id = ?3, left_it = 0
		WHERE (?4 AND left_it = 1) OR (?3 != '' AND terminal_id != ?3)`,
		channel, agentID, terminalID, rejoin)
	return err
}

// Leave takes an agent out of a channel; false means it was not in.
func (l *Log) Leave(ctx context.Context, channel, agentID, terminalID string) (bool, error) {
	var was bool
	err := l.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM members
			WHERE channel = ? AND agent_id = ? AND left_it = 0`, channel, agentID).Scan(&n); err != nil {
			return err
		}
		was = n > 0
		_, err := tx.ExecContext(ctx, `
			INSERT INTO members (channel, agent_id, terminal_id, left_it) VALUES (?1, ?2, ?3, 1)
			ON CONFLICT(channel, agent_id) DO UPDATE SET terminal_id = ?3, left_it = 1`,
			channel, agentID, terminalID)
		return err
	})
	return was, err
}

// Members maps the channel's agents to the terminal each joined from ("" when
// it was not known).
func (l *Log) Members(ctx context.Context, channel string) (map[string]string, error) {
	db, err := l.file.DB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT agent_id, terminal_id FROM members WHERE channel = ? AND left_it = 0`, channel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, term string
		if err := rows.Scan(&id, &term); err != nil {
			return nil, err
		}
		out[id] = term
	}
	return out, rows.Err()
}

// Unscanned returns up to limit messages not yet searched for mentions.
func (l *Log) Unscanned(ctx context.Context, limit int) ([]domain.ChatMessage, error) {
	return l.query(ctx, `SELECT `+columns+` FROM messages
		WHERE seq > COALESCE((SELECT value FROM marks WHERE key = ?), 0) ORDER BY seq LIMIT ?`, markScan, limit)
}

// RecordScan stores the wakes found in the messages up to and including
// through, and marks those messages searched, in one transaction.
func (l *Log) RecordScan(ctx context.Context, through int64, wakes []domain.ChatWake) error {
	return l.tx(ctx, func(tx *sql.Tx) error {
		for _, w := range wakes {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO wakes (seq, agent_id, terminal_id, channel, sender, due_at)
				SELECT ?1, ?2, ?3, ?4, ?5, ?6 WHERE NOT EXISTS (SELECT 1 FROM seen WHERE seq = ?1 AND agent_id = ?2)
				ON CONFLICT DO NOTHING`,
				w.Seq, w.AgentID, w.TerminalID, w.Channel, w.Sender, w.DueAt.UnixMilli()); err != nil {
				return err
			}
			if w.Everyone {
				if err := setMark(ctx, tx, markChannel(w.Channel), w.DueAt.UnixMilli()); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM seen WHERE seq <= ?`, through); err != nil {
			return err
		}
		return setMark(ctx, tx, markScan, through)
	})
}

// PendingWakes returns every wake not yet made, oldest message first.
func (l *Log) PendingWakes(ctx context.Context) ([]domain.ChatWake, error) {
	db, err := l.file.DB()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT seq, agent_id, terminal_id, channel, sender, due_at FROM wakes ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ChatWake
	for rows.Next() {
		var w domain.ChatWake
		var due int64
		if err := rows.Scan(&w.Seq, &w.AgentID, &w.TerminalID, &w.Channel, &w.Sender, &due); err != nil {
			return nil, err
		}
		w.DueAt = time.UnixMilli(due)
		out = append(out, w)
	}
	return out, rows.Err()
}

// ClaimWakes takes wakes off the list and records when the agent was woken. A
// zero at records nothing: the wakes are dropped, not made.
func (l *Log) ClaimWakes(ctx context.Context, agentID string, seqs []int64, at time.Time) error {
	return l.tx(ctx, func(tx *sql.Tx) error {
		for _, seq := range seqs {
			if _, err := tx.ExecContext(ctx, `DELETE FROM wakes WHERE agent_id = ? AND seq = ?`, agentID, seq); err != nil {
				return err
			}
		}
		if at.IsZero() {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM woken WHERE at < ?`, at.Add(-wokenFor).UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO woken (agent_id, at) VALUES (?, ?)`, agentID, at.UnixMilli()); err != nil {
			return err
		}
		return setMark(ctx, tx, markAgent(agentID), at.UnixMilli())
	})
}

// MoveWakes hands wakes kept under one key to another, for whichever terminal
// that one is on when they are made.
func (l *Log) MoveWakes(ctx context.Context, from, to string, seqs []int64) error {
	return l.tx(ctx, func(tx *sql.Tx) error {
		for _, seq := range seqs {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO wakes (seq, agent_id, terminal_id, channel, sender, due_at)
				SELECT seq, ?, '', channel, sender, due_at FROM wakes WHERE agent_id = ? AND seq = ?
				ON CONFLICT DO NOTHING`, to, from, seq); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM wakes WHERE agent_id = ? AND seq = ?`, from, seq); err != nil {
				return err
			}
		}
		return nil
	})
}

// MarkRead records that the agent read messages from..to of the channel by
// itself, so none of them wakes it: not one already found to mention it, and
// not one the daemon has yet to search.
func (l *Log) MarkRead(ctx context.Context, channel, agentID string, from, to int64) error {
	return l.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM wakes WHERE channel = ? AND agent_id = ? AND seq BETWEEN ? AND ?`,
			channel, agentID, from, to); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO seen (seq, agent_id)
			SELECT seq, ? FROM messages WHERE channel = ? AND seq BETWEEN ? AND ?
			AND seq > COALESCE((SELECT value FROM marks WHERE key = ?), 0)
			ON CONFLICT DO NOTHING`, agentID, channel, from, to, markScan)
		return err
	})
}

// LastWake is when the agent was last woken (zero: never).
func (l *Log) LastWake(ctx context.Context, agentID string) (time.Time, error) {
	return l.markTime(ctx, markAgent(agentID))
}

// WakesSince counts the agent's wakes after since, up to a day back.
func (l *Log) WakesSince(ctx context.Context, agentID string, since time.Time) (int, error) {
	db, err := l.file.DB()
	if err != nil {
		return 0, err
	}
	var n int
	err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM woken WHERE agent_id = ? AND at > ?`, agentID, since.UnixMilli()).Scan(&n)
	return n, err
}

// LastChannelWake is when @channel last woke this channel, or is due to.
func (l *Log) LastChannelWake(ctx context.Context, channel string) (time.Time, error) {
	return l.markTime(ctx, markChannel(channel))
}

func (l *Log) markTime(ctx context.Context, key string) (time.Time, error) {
	db, err := l.file.DB()
	if err != nil {
		return time.Time{}, err
	}
	var ms int64
	err = db.QueryRowContext(ctx, `SELECT value FROM marks WHERE key = ?`, key).Scan(&ms)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	return time.UnixMilli(ms), nil
}

func setMark(ctx context.Context, tx *sql.Tx, key string, value int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO marks (key, value) VALUES (?1, ?2)
		ON CONFLICT(key) DO UPDATE SET value = MAX(value, ?2)`, key, value)
	return err
}

func (l *Log) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	db, err := l.file.DB()
	if err != nil {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}
