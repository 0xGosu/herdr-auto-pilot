package store

import (
	"context"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

var _ ports.ChatPeerStore = (*Store)(nil)

// chat_signals and chat_held are letters between two nodes: node_id is the one
// a row is FOR, from_node the one that wrote it. So a node writes and withdraws
// its own under another's node_id, and the recipient deletes what it has taken,
// which another node wrote. Each statement binds s.self to its own side
// (chatPeerStatements in nodescope_test.go).

// PutChatSignal replaces this node's one message to node `to`.
func (s *Store) PutChatSignal(ctx context.Context, to, payload string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat_signals (node_id, from_node, payload, created_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(node_id, from_node) DO UPDATE SET payload = excluded.payload, created_at = excluded.created_at`,
		to, s.self, payload, unix(at))
	if err == nil {
		s.noteWrite()
	}
	return err
}

// ClearChatSignals deletes what this node wrote, to one node or ("") to all.
func (s *Store) ClearChatSignals(ctx context.Context, to string) error {
	_, err := s.deleteChat(ctx, `DELETE FROM chat_signals WHERE from_node = ? AND (? = '' OR node_id = ?)`, s.self, to, to)
	return err
}

// ChatSignals returns what other nodes wrote to this one, by sender.
func (s *Store) ChatSignals(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT from_node, payload FROM chat_signals WHERE node_id = ?`, s.self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var from, payload string
		if err := rows.Scan(&from, &payload); err != nil {
			return nil, err
		}
		out[from] = payload
	}
	return out, rows.Err()
}

// HoldChat stores a message for a node that did not confirm it.
func (s *Store) HoldChat(ctx context.Context, to string, m domain.ChatMessage, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO chat_held (node_id, id, from_node, channel, agent, machine, sent_at, seq, body, held_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT(node_id, id) DO NOTHING`,
		to, m.ID, s.self, m.Channel, m.Agent, m.Machine, m.SentAt.UnixMilli(), m.Seq, m.Body, unix(at))
	if err == nil {
		s.noteWrite()
	}
	return err
}

// HeldChat returns messages held for this node, oldest first, by nodes that are
// in the fleet and have chat on. A row from anyone else is passed over, and does
// not count against limit; `hap nodes prune` clears it once its node is gone.
func (s *Store) HeldChat(ctx context.Context, limit int) ([]domain.ChatMessage, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, from_node, channel, agent, machine, sent_at, body FROM chat_held
		WHERE node_id = ? AND from_node IN (SELECT node_id FROM nodes WHERE chat_enabled = 1)
		ORDER BY sent_at, from_node, seq LIMIT ?`, s.self, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ChatMessage
	for rows.Next() {
		var m domain.ChatMessage
		var at int64
		if err := rows.Scan(&m.ID, &m.NodeID, &m.Channel, &m.Agent, &m.Machine, &at, &m.Body); err != nil {
			return nil, err
		}
		m.SentAt = time.UnixMilli(at)
		out = append(out, m)
	}
	return out, rows.Err()
}

// TakeHeldChat deletes a message held for this node.
func (s *Store) TakeHeldChat(ctx context.Context, id string) error {
	_, err := s.deleteChat(ctx, `DELETE FROM chat_held WHERE node_id = ? AND id = ?`, s.self, id)
	return err
}

// DropHeldChat deletes a message this node held for `to`.
func (s *Store) DropHeldChat(ctx context.Context, to, id string) error {
	_, err := s.deleteChat(ctx, `DELETE FROM chat_held WHERE from_node = ? AND node_id = ? AND id = ?`, s.self, to, id)
	return err
}

// ExpireHeldChat deletes what this node held before cutoff, for any node.
func (s *Store) ExpireHeldChat(ctx context.Context, cutoff time.Time) (int64, error) {
	return s.deleteChat(ctx, `DELETE FROM chat_held WHERE from_node = ? AND held_at < ?`, s.self, unix(cutoff))
}

// deleteChat runs a DELETE and notes a write only when it removed something: on
// a shared engine every noted write is a push.
func (s *Store) deleteChat(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err == nil && n > 0 {
		s.noteWrite()
	}
	return n, err
}
