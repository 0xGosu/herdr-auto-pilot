package frontend

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

// ErrChatDisabled is what every chat operation answers until the operator turns
// chat on.
var ErrChatDisabled = errors.New("chat is off on this machine: turn it on with `hap config set chat.enabled true`")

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

// chatMachine is this machine's name in a sender, resolved exactly as the
// daemon resolves the label it publishes for the node.
func (a *App) chatMachine(cfg config.Config) string {
	if l := domain.ChatLabel(cfg.Database.NodeLabel); l != "" {
		return l
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return domain.ChatLabel(h)
	}
	return domain.NodeLabelOrID(domain.NodeInfo{ID: a.Store.NodeID()})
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
// the operator is the one mistake a reader would act on.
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
	// recognized by the author this process already resolved.
	if a.Author == domain.OrchestratorAuthor {
		who.AgentID, who.Name = pane, domain.OrchestratorAgentName
		return who, nil
	}
	if pane == "" {
		return who, nil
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
		return who, nil // a plain shell pane: the operator
	}
	name, err := a.Store.EnsureAgentName(ctx, agentID)
	if err != nil {
		return ChatSender{}, err
	}
	who.AgentID, who.Name = agentID, name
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
	return name, created, err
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
	m.Seq, err = a.Chat.Append(ctx, m)
	return m, err
}
