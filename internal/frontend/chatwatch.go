package frontend

import (
	"context"
	"sort"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

// This file is chat as someone looking over it sees it (the TUI's Chat tab).
// Nothing here asks who is looking (ChatSelf) or records anything: ChatRead
// joins the caller to the channel and settles its mentions, and a TUI running
// in an agent's pane would take that agent's wakes away. Nor does it ask the
// config each time; the caller stops calling when chat is off, because opening
// the log creates it.

// ChatOverview is every channel with its newest message.
type ChatOverview struct {
	Channels []ChatChannelRow // by name
	Recent   []domain.ChatMessage
	// Head is the log's newest sequence number when this was read.
	Head int64
}

// ChatRegistry returns the channels the fleet knows, or nil when chat is off.
func (a *App) ChatRegistry(ctx context.Context) ([]domain.ChatChannel, error) {
	cfg, err := a.Config()
	if err != nil || !cfg.Chat.Enabled {
		return nil, err
	}
	st, _, err := a.chatStore()
	if err != nil {
		return nil, err
	}
	return st.ChatChannels(ctx)
}

// ChatHead is the log's newest sequence number: what has to move before
// anything else here can show something new.
func (a *App) ChatHead(ctx context.Context) (int64, error) { return a.Chat.Head(ctx) }

// ChatOverview reads the state of every channel. A channel that has messages and
// is not in registry is listed too: messages come straight from the machine that
// wrote them, and the registry later, through the database. seen gives the last
// message already seen in a channel, on which ChatChannelRow.New counts.
func (a *App) ChatOverview(ctx context.Context, registry []domain.ChatChannel, seen func(channel string) int64, recent int) (ChatOverview, error) {
	var out ChatOverview
	var err error
	// First, so that what arrives meanwhile is read again rather than missed.
	if out.Head, err = a.Chat.Head(ctx); err != nil {
		return out, err
	}
	counts, err := a.Chat.Counts(ctx)
	if err != nil {
		return out, err
	}
	newest, err := a.Chat.Newest(ctx)
	if err != nil {
		return out, err
	}
	rows := map[string]*ChatChannelRow{}
	for _, c := range registry {
		rows[c.Name] = &ChatChannelRow{ChatChannel: c}
	}
	for _, m := range newest {
		row := rows[m.Channel]
		if row == nil {
			row = &ChatChannelRow{ChatChannel: domain.ChatChannel{Name: m.Channel}}
			rows[m.Channel] = row
		}
		row.Last, row.Messages = m, counts[m.Channel]
		if last := seen(m.Channel); m.Seq > last {
			if row.New, err = a.Chat.CountSince(ctx, m.Channel, last); err != nil {
				return out, err
			}
		}
	}
	for _, row := range rows {
		out.Channels = append(out.Channels, *row)
	}
	sort.Slice(out.Channels, func(i, j int) bool { return out.Channels[i].Name < out.Channels[j].Name })
	out.Recent, err = a.Chat.Recent(ctx, recent)
	return out, err
}

// ChatWatch returns the channel's messages after the given one, oldest first,
// or its newest `limit` when after is 0.
func (a *App) ChatWatch(ctx context.Context, channel string, after int64, limit int) ([]domain.ChatMessage, error) {
	if after == 0 {
		return a.Chat.Latest(ctx, channel, limit)
	}
	var out []domain.ChatMessage
	for {
		msgs, err := a.Chat.Since(ctx, channel, after, limit)
		out = append(out, msgs...)
		if err != nil || len(msgs) < limit {
			return out, err
		}
		after = msgs[len(msgs)-1].Seq
	}
}
