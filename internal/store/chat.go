package store

import (
	"context"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

var _ ports.ChatChannelStore = (*Store)(nil)

// CreateChatChannel registers a channel, reporting false when it already
// exists. Channels are fleet-wide and keyed by name, so two machines creating
// the same one converge on one row.
func (s *Store) CreateChatChannel(ctx context.Context, c domain.ChatChannel) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO chat_channels (name, created_by, created_at) VALUES (?, ?, ?) ON CONFLICT(name) DO NOTHING`,
		c.Name, c.CreatedBy, unix(c.CreatedAt))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	s.noteWrite()
	return true, nil
}

// ChatChannels lists every channel, by name.
func (s *Store) ChatChannels(ctx context.Context) ([]domain.ChatChannel, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, created_by, created_at FROM chat_channels ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ChatChannel
	for rows.Next() {
		var c domain.ChatChannel
		var at int64
		if err := rows.Scan(&c.Name, &c.CreatedBy, &at); err != nil {
			return nil, err
		}
		c.CreatedAt = fromUnix(at)
		out = append(out, c)
	}
	return out, rows.Err()
}
