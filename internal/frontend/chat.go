package frontend

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/control"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

// ErrChatDisabled is what every chat operation answers until the operator turns
// chat on.
var ErrChatDisabled = errors.New("chat is off on this machine: turn it on with `hap config set chat.enabled true`")

// maxChatPerMinute bounds one sender: an agent posting in a loop fills every
// reader's context. The log has its own bound (chatlog.MaxPerChannel).
const maxChatPerMinute = 30

// ChatSender is who a chat command acts as.
type ChatSender struct {
	AgentID string // empty for the operator at a shell
	Name    string
	Machine string
}

// ChatChannelRow is one line of the channel list.
type ChatChannelRow struct {
	domain.ChatChannel
	// Messages is how many this machine holds.
	Messages int
	// Last is the newest of them (Seq 0: none), and New how many came after the
	// last one seen. Only ChatOverview fills these.
	Last domain.ChatMessage
	New  int
}

// chatStore checks that chat is on and hands back the two halves of it: the
// fleet's channel list and this machine's messages.
func (a *App) chatStore() (ports.ChatChannelStore, config.Config, error) {
	cfg, err := a.Config()
	if err != nil {
		return nil, cfg, err
	}
	if !cfg.Chat.Enabled {
		return nil, cfg, ErrChatDisabled
	}
	st, ok := a.Store.(ports.ChatChannelStore)
	if !ok || a.Chat == nil {
		return nil, cfg, errors.New("chat is not available in this process")
	}
	return st, cfg, nil
}

// chatMachine is this machine's name in a sender (the daemon's chatMachine).
func (a *App) chatMachine(cfg config.Config) string {
	host, _ := os.Hostname()
	return domain.ChatMachine(cfg.Database.NodeLabel, host, a.Store.NodeID())
}

// agentMarkers are what the coding agents hap supports set for the commands they
// run: Claude Code, codex and agy.
var agentMarkers = []string{"CLAUDECODE", "AI_AGENT", "CODEX_THREAD_ID", "CODEX_CI", "ANTIGRAVITY_CONVERSATION_ID"}

// agentMarker names the one that is set, or "".
func agentMarker() string {
	for _, name := range agentMarkers {
		if os.Getenv(name) != "" {
			return name
		}
	}
	return ""
}

// ChatSelf works out who is running this command, from the pane it runs in.
//
// The pane id comes from herdr's own environment, never from an argument, so an
// agent cannot post as a sibling by mistake. The daemon's published roster
// decides whether that pane holds an agent: agent_names alone cannot, because
// a name outlives its agent and herdr reuses pane ids, which would sign an
// operator's message from a plain shell with a dead agent's name. With no
// fresh roster the name table is the only evidence there is; a pane neither
// knows is REFUSED rather than called the operator, since an agent speaking as
// the operator is the one mistake a reader would act on. So is an agent in a
// pane a fresh roster lists none for: it has just started, and the daemon has
// yet to see it. An agent outside herdr has no name to wait for, and is the
// operator on purpose.
func (a *App) ChatSelf(ctx context.Context) (ChatSender, error) {
	cfg, err := a.Config()
	if err != nil {
		return ChatSender{}, err
	}
	return a.chatSelf(ctx, cfg)
}

func (a *App) chatSelf(ctx context.Context, cfg config.Config) (ChatSender, error) {
	who := ChatSender{Name: domain.ChatOperator, Machine: a.chatMachine(cfg)}
	pane := strings.TrimSpace(os.Getenv("HERDR_PANE_ID"))
	// The orchestrator is filtered out of the roster on purpose, so it is
	// recognized by the pane the daemon recorded for it. NOT by a.Author: any
	// process can take that author with HAP_ACTOR, which elsewhere only costs
	// it trust, and here would lend it the voice other agents follow.
	if a.InOrchestratorPane {
		who.AgentID, who.Name = pane, domain.OrchestratorAgentName
		return who, nil
	}
	if pane == "" {
		// herdr sets both in every pane, so one without the other is an agent's
		// shell that dropped its pane id, not the operator's own terminal. A
		// process that drops both cannot be told from the operator.
		if os.Getenv("HERDR_ENV") != "" {
			return ChatSender{}, errors.New("this runs inside herdr without HERDR_PANE_ID, so there is no telling which agent it is: keep the pane's own environment")
		}
		return a.chatOperator(who)
	}
	agentID, err := a.liveRosterAgentID(ctx, pane)
	switch {
	case errors.Is(err, errRosterUnavailable):
		names, nerr := a.Store.AgentNames(ctx)
		if nerr != nil {
			return ChatSender{}, nerr
		}
		if names[pane] == "" {
			return ChatSender{}, fmt.Errorf("cannot tell which agent runs in pane %s: %w", pane, err)
		}
		who.AgentID, who.Name = pane, names[pane]
		return who, nil
	case err != nil:
		return ChatSender{}, err
	case agentID == "":
		if marker := agentMarker(); marker != "" {
			return ChatSender{}, fmt.Errorf("a coding agent seems to run this (%s is set), but hap lists none in pane %s: an agent that has just started is listed within a minute, so try again then (see: hap agents); if you are the operator, this shell inherited %s, so unset it", marker, pane, marker)
		}
		return a.chatOperator(who) // a plain shell pane
	}
	name, err := a.Store.EnsureAgentName(ctx, agentID)
	if err != nil {
		return ChatSender{}, err
	}
	who.AgentID, who.Name = agentID, name
	return who, nil
}

// chatOperator signs as the operator, unless the process says it is an
// orchestrator: that is an agent, and nothing vouches for which.
func (a *App) chatOperator(who ChatSender) (ChatSender, error) {
	if a.Author == domain.OrchestratorAuthor {
		return ChatSender{}, fmt.Errorf("%s=%s does not say which agent this is: only the pane hap started its orchestrator in posts as %s",
			domain.ActorEnv, a.Author, domain.OrchestratorAgentName)
	}
	return who, nil
}

// ChatCreateChannel registers a channel. An existing one is not an error, so an
// agent can create the channel it is about to use without looking first.
func (a *App) ChatCreateChannel(ctx context.Context, raw string) (name string, created bool, err error) {
	st, cfg, err := a.chatStore()
	if err != nil {
		return "", false, err
	}
	if name, err = domain.NormalizeChatChannel(raw); err != nil {
		return "", false, err
	}
	who, err := a.chatSelf(ctx, cfg)
	if err != nil {
		return "", false, err
	}
	created, err = st.CreateChatChannel(ctx, domain.ChatChannel{
		Name: name, CreatedBy: who.Name + "@" + who.Machine, CreatedAt: a.now(),
	})
	if err != nil {
		return "", false, err
	}
	return name, created, a.chatJoin(ctx, who, name, true)
}

// chatJoin puts the running agent in a channel, which is what @channel reaches.
// Nobody has to join first: using a channel is joining it. After `leave`, only
// taking part again (rejoin) does.
func (a *App) chatJoin(ctx context.Context, who ChatSender, channel string, rejoin bool) error {
	if who.AgentID == "" || a.InOrchestratorPane {
		return nil
	}
	terminal, err := a.Store.AgentTerminalID(ctx, who.AgentID)
	if err != nil {
		return err
	}
	return a.Chat.Join(ctx, channel, who.AgentID, terminal, rejoin)
}

// ChatLeave takes the running agent out of a channel, so @channel no longer
// wakes it. A mention by name still does.
func (a *App) ChatLeave(ctx context.Context, raw string) (name string, was bool, err error) {
	if name, err = a.ChatChannel(ctx, raw); err != nil {
		return "", false, err
	}
	who, err := a.ChatSelf(ctx)
	if err != nil {
		return "", false, err
	}
	if who.AgentID == "" || a.InOrchestratorPane {
		return "", false, errors.New("only an agent is in a channel: run this from the agent's own pane")
	}
	terminal, err := a.Store.AgentTerminalID(ctx, who.AgentID)
	if err != nil {
		return "", false, err
	}
	was, err = a.Chat.Leave(ctx, name, who.AgentID, terminal)
	return name, was, err
}

// ChatPage is one page of a channel, oldest message first.
type ChatPage struct {
	Channel  string
	Messages []domain.ChatMessage
	// Older and Newer count the messages on either side of the page.
	Older, Newer int
}

// ChatRead returns up to limit of the channel's messages, leaving out the newest
// offset, and counts the running agent as having seen them: it joins the
// channel, and is not woken for a mention it has just read.
func (a *App) ChatRead(ctx context.Context, raw string, offset, limit int) (ChatPage, error) {
	name, err := a.ChatChannel(ctx, raw)
	if err != nil {
		return ChatPage{}, err
	}
	msgs, total, err := a.Chat.Page(ctx, name, offset, limit)
	if err != nil {
		return ChatPage{}, err
	}
	page := ChatPage{Channel: name, Messages: msgs, Newer: min(offset, total), Older: max(total-offset-len(msgs), 0)}
	// A pane nobody can identify may still read; it just joins nothing.
	who, err := a.ChatSelf(ctx)
	if err != nil || who.AgentID == "" {
		return page, nil
	}
	if err := a.chatJoin(ctx, who, name, false); err != nil {
		return ChatPage{}, err
	}
	if len(msgs) > 0 {
		from, to := msgs[0].Seq, msgs[len(msgs)-1].Seq
		err = a.Chat.MarkRead(ctx, name, who.AgentID, from, to)
		if err == nil && a.InOrchestratorPane {
			// The daemon's chatKey. The agent id counts too: mentions from before
			// hap adopted the session wait under it until the daemon next looks.
			err = a.Chat.MarkRead(ctx, name, domain.OrchestratorAgentName, from, to)
		}
	}
	return page, err
}

// ChatFollow prepares to stream a channel: its name, and who is following it.
func (a *App) ChatFollow(ctx context.Context, raw string) (string, ChatSender, error) {
	name, err := a.ChatChannel(ctx, raw)
	if err != nil {
		return "", ChatSender{}, err
	}
	who, err := a.ChatSelf(ctx)
	if err != nil {
		return "", ChatSender{}, err
	}
	return name, who, a.chatJoin(ctx, who, name, false)
}

// ChatChannels lists every channel the fleet knows.
func (a *App) ChatChannels(ctx context.Context) ([]ChatChannelRow, error) {
	st, _, err := a.chatStore()
	if err != nil {
		return nil, err
	}
	channels, err := st.ChatChannels(ctx)
	if err != nil {
		return nil, err
	}
	counts, err := a.Chat.Counts(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]ChatChannelRow, 0, len(channels))
	for _, c := range channels {
		rows = append(rows, ChatChannelRow{ChatChannel: c, Messages: counts[c.Name]})
	}
	return rows, nil
}

// ChatChannel resolves a channel as typed to the name of one that exists.
func (a *App) ChatChannel(ctx context.Context, raw string) (string, error) {
	st, _, err := a.chatStore()
	if err != nil {
		return "", err
	}
	name, err := domain.NormalizeChatChannel(raw)
	if err != nil {
		return "", err
	}
	return name, requireChatChannel(ctx, st, name)
}

func requireChatChannel(ctx context.Context, st ports.ChatChannelStore, name string) error {
	channels, err := st.ChatChannels(ctx)
	if err != nil {
		return err
	}
	for _, c := range channels {
		if c.Name == name {
			return nil
		}
	}
	return fmt.Errorf("there is no channel #%s: see `hap chat channel list`, or create it with `hap chat channel create \"#%s\"`", name, name)
}

// ChatSend posts one message. The header may name the sender, but only
// truthfully: a from: that is not the agent and machine running this command is
// refused rather than corrected, because whoever wrote it believes something
// about their own identity that is wrong.
func (a *App) ChatSend(ctx context.Context, header, body string) (domain.ChatMessage, error) {
	st, cfg, err := a.chatStore()
	if err != nil {
		return domain.ChatMessage{}, err
	}
	h, err := domain.ParseChatHeader(header)
	if err != nil {
		return domain.ChatMessage{}, err
	}
	if body, err = domain.CleanChatBody(body); err != nil {
		return domain.ChatMessage{}, err
	}
	who, err := a.chatSelf(ctx, cfg)
	if err != nil {
		return domain.ChatMessage{}, err
	}
	if (h.Agent != "" && h.Agent != who.Name) || (h.Machine != "" && !strings.EqualFold(h.Machine, who.Machine)) {
		claimed := h.Agent
		if h.Machine != "" {
			claimed += "@" + h.Machine
		}
		return domain.ChatMessage{}, fmt.Errorf("from:%s is not you: this command runs as %s@%s — use that, or leave from: out",
			claimed, who.Name, who.Machine)
	}
	if err := requireChatChannel(ctx, st, h.Channel); err != nil {
		return domain.ChatMessage{}, err
	}
	m := domain.ChatMessage{
		ID: chatlog.NewID(), Channel: h.Channel, Agent: who.Name, Machine: who.Machine,
		NodeID: a.Store.NodeID(), SentAt: a.now(), Body: body,
	}
	sent, err := a.Chat.SentSince(ctx, m.NodeID, m.Agent, time.Now().Add(-time.Minute))
	if err != nil {
		return m, err
	}
	if sent >= maxChatPerMinute {
		return m, fmt.Errorf("not sent: %s posted %d messages in the last minute, the most allowed — wait, then say it in one message", who.Name, sent)
	}
	if m.Seq, err = a.Chat.Append(ctx, m); err != nil {
		return m, err
	}
	a.nudge(ctx, control.KindChat)
	// The message is posted either way; a failure here must not read as "not
	// sent", or the agent sends it again.
	if err := a.chatJoin(ctx, who, h.Channel, true); err != nil {
		slog.Warn("chat: could not record that the sender is in the channel", "channel", h.Channel, "error", err)
	}
	return m, nil
}
