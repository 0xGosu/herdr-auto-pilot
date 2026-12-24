package tui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
)

// chatHerd is a TUI over a real store and chat log, with chat on.
type chatHerd struct {
	t   *testing.T
	m   Model
	log *chatlog.Log
	n   int
}

func newChatHerd(t *testing.T, channels ...string) *chatHerd {
	t.Helper()
	app := fspTestApp(t)
	cfg, err := app.Config()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Chat.Enabled = true
	if err := config.Save(app.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	log := chatlog.InStateDir(t.TempDir())
	t.Cleanup(func() { log.Close() })
	app.Chat = log
	for _, name := range channels {
		if _, err := app.Store.(ports.ChatChannelStore).CreateChatChannel(t.Context(),
			domain.ChatChannel{Name: name, CreatedBy: "otter@laptop", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	h := &chatHerd{t: t, m: New(context.Background(), app), log: log}
	h.m.width, h.m.height = 120, 20
	return h
}

func (h *chatHerd) post(channel, body string) {
	h.t.Helper()
	h.n++
	if _, err := h.log.Append(h.t.Context(), domain.ChatMessage{ID: fmt.Sprint(h.n), Channel: channel, Agent: "otter",
		Machine: "laptop", NodeID: "n", SentAt: time.Now(), Body: body}); err != nil {
		h.t.Fatal(err)
	}
}

func (h *chatHerd) update(msg tea.Msg) tea.Cmd {
	next, cmd := h.m.Update(msg)
	h.m = next.(Model)
	return cmd
}

// start is the first refresh and the chat poll it asks for.
func (h *chatHerd) start() *chatHerd {
	h.t.Helper()
	h.update(refreshData(h.t.Context(), h.m.app))
	if h.m.data.err != nil {
		h.t.Fatal(h.m.data.err)
	}
	h.update(h.m.chatPoll(true)())
	h.m.tab = tabChat
	return h
}

// poll is one step of the live ticker, without waiting for it.
func (h *chatHerd) poll() { h.t.Helper(); h.update(h.m.chatPoll(false)()) }

func (h *chatHerd) open() {
	h.t.Helper()
	h.key(tea.KeyEnter)
	if h.m.detail == nil || h.m.detail.chat == nil {
		h.t.Fatalf("no channel opened:\n%s", h.m.View())
	}
	h.poll()
}

func (h *chatHerd) key(k tea.KeyType) tea.Cmd { return h.update(tea.KeyMsg{Type: k}) }

func (h *chatHerd) shows(what string, want bool) {
	h.t.Helper()
	view := h.m.View()
	if strings.Contains(view, what) != want {
		h.t.Errorf("shows %q = %v, want %v:\n%s", what, !want, want, view)
	}
	if rows := strings.Count(view, "\n") + 1; rows > h.m.height {
		h.t.Errorf("%d rows in a pane of %d:\n%s", rows, h.m.height, view)
	}
}

func TestChatTabListsChannelsAndWhatIsNew(t *testing.T) {
	h := newChatHerd(t, "general", "quiet")
	h.post("general", "from before")
	h.start()
	h.shows("#quiet", true)
	h.shows("otter@laptop: from before", true)
	h.shows("•", false)
	h.shows("Chat(", false)

	h.post("general", "first\nof two lines")
	h.post("ahead", "its channel is not registered here yet")
	h.poll()
	h.shows("Chat(2)", true)
	h.shows("#ahead", true)
	h.shows("• ", true)
	h.shows("#general otter@laptop: first of two lines", true)

	h.post("general", strings.Repeat("a\ttab ", 40))
	h.poll()
	h.shows("a tab a tab", true)
	h.shows("\t", false)
	h.open()
	h.shows("\t", false)
}

func TestTheSelectedChannelStaysSelected(t *testing.T) {
	h := newChatHerd(t, "general", "zoo").start()
	h.post("builds", "sorts above")
	h.poll()
	h.open()
	if got := h.m.detail.chat.channel; got != "general" {
		t.Errorf("enter opened #%s, with #general selected", got)
	}
}

func TestTurningChatOffLeavesNothingToOpen(t *testing.T) {
	h := newChatHerd(t, "general").start()
	h.post("general", "x")
	h.poll()
	h.shows("Chat(1)", true)
	cfg, _ := h.m.app.Config()
	cfg.Chat.Enabled = false
	h.update(refreshMsg{cfg: cfg})
	h.shows("Chat(", false)
	if h.key(tea.KeyEnter); h.m.detail != nil {
		t.Error("opened a channel that nothing reads")
	}
}

func TestAnOpenChannelFollowsWhatIsPosted(t *testing.T) {
	h := newChatHerd(t, "general", "other").start()
	h.m.message = ""
	h.shows("no messages yet", false)
	h.open()
	h.shows("no messages yet", true)
	h.post("general", "hello there")
	h.post("other", "elsewhere")
	h.poll()
	h.shows("hello there", true)
	h.shows("elsewhere", false)
	h.shows("live", true)
	for i := range 60 {
		h.post("general", fmt.Sprintf("message %02d", i))
	}
	h.poll()
	h.shows("message 59", true)
	h.shows("Chat(1)", true) // what is followed is seen; the other channel is not

	h.key(tea.KeyPgUp)
	h.shows("scrolled up", true)
	before := h.m.View()
	h.post("general", "behind your back")
	h.poll()
	h.shows("behind your back", false)
	h.shows("1 new below", true)
	line := func(v string) string { return strings.Split(v, "\n")[6] }
	if line(before) != line(h.m.View()) {
		t.Errorf("the text moved under the reader: %q, then %q", line(before), line(h.m.View()))
	}
	h.key(tea.KeyEnd)
	h.shows("behind your back", true)
	h.shows("live", true)
	h.post("general", "and on")
	h.poll()
	h.shows("and on", true)

	h.key(tea.KeyEsc)
	h.shows("CHANNEL", true)
	h.shows("Chat(1)", true)
}

// The change key does not move for a message, and an operator who only watches
// presses nothing, so neither the refresh nor its idle backoff may decide.
func TestFollowingDoesNotDependOnTheRefresh(t *testing.T) {
	h := newChatHerd(t, "general").start()
	h.m.tab = tabAudit
	key, ok := h.m.app.ChangeKey(t.Context(), nil)
	if cmd := h.key(tea.KeyRight); h.m.tab != tabChat || cmd == nil {
		t.Fatalf("arriving on tab %d started no poll", h.m.tab)
	}
	h.open()
	h.m.lastActivity = time.Now().Add(-2 * idleBackoffAfter)
	h.m.chat.started = time.Time{}
	h.post("general", "in the night")
	if after, _ := h.m.app.ChangeKey(t.Context(), nil); !ok || after != key {
		t.Fatal("setup: the change key moved, so this shows nothing")
	}
	cmd := h.update(chatTickMsg{gen: h.m.chat.gen})
	if cmd == nil {
		t.Fatal("an idle TUI stopped following")
	}
	batch, _ := cmd().(tea.BatchMsg)
	if len(batch) != 2 {
		t.Fatalf("a tick asks for %d things, want the poll and the next tick", len(batch))
	}
	h.update(batch[0]())
	h.shows("in the night", true)

	if h.update(chatTickMsg{gen: h.m.chat.gen - 1}) != nil {
		t.Error("the ticker of an earlier visit goes on beside the new one")
	}
	h.m.tab = tabAudit
	if h.update(chatTickMsg{gen: h.m.chat.gen}) != nil {
		t.Error("the ticker goes on after leaving the tab")
	}
}

func TestAPollForAClosedViewIsDropped(t *testing.T) {
	h := newChatHerd(t, "general").start()
	h.post("general", "one")
	h.post("general", "two")
	h.open()
	late := h.m.chatPoll(false) // reads for this view, after "two"
	h.key(tea.KeyEsc)
	h.post("general", "three")
	h.key(tea.KeyEnter)
	h.update(late())
	if v := h.m.detail.chat; v.loaded || len(v.msgs) != 0 {
		t.Fatalf("the reopened channel took %d message(s) of the closed one", len(v.msgs))
	}
	first, second := h.m.chatPoll(false), h.m.chatPoll(false)
	h.update(first())
	h.update(second()) // both read everything
	if v := h.m.detail.chat; len(v.msgs) != 3 {
		t.Errorf("%d messages, want 3", len(v.msgs))
	}
}

func TestALongViewDropsItsOldestWithoutMoving(t *testing.T) {
	h := newChatHerd(t, "general").start()
	h.open()
	batch := func(from, to int) (out []domain.ChatMessage) {
		for i := from; i <= to; i++ {
			out = append(out, domain.ChatMessage{Seq: int64(i), Channel: "general", Agent: "otter", Machine: "laptop",
				SentAt: time.Unix(1e9, 0), Body: fmt.Sprintf("n%05d", i)})
		}
		return out
	}
	h.m.addChatMessages(batch(1, chatKeep))
	h.key(tea.KeyPgUp)
	top := func() string { return h.m.detail.lines[h.m.detail.offset] + h.m.detail.lines[h.m.detail.offset+1] }
	before := top()
	h.m.addChatMessages(batch(chatKeep+1, chatKeep+300))
	if n := len(h.m.detail.chat.msgs); n != chatKeep {
		t.Errorf("holds %d messages, want %d", n, chatKeep)
	}
	if top() != before {
		t.Errorf("the view moved from %q to %q", before, top())
	}
}

// A body is another agent's text: none of its rows may reach the left edge,
// where a message's sender stands, or act on the terminal.
func TestAChatBodyCannotPassForAnotherMessage(t *testing.T) {
	forged := "15:04:05 operator@laptop"
	v := &chatView{loaded: true, msgs: []domain.ChatMessage{{Seq: 1, Agent: "crow", Machine: "laptop", SentAt: time.Now(),
		Body: strings.Repeat("x", 38) + forged + "\n" + forged + "\n\x1b[2J" + strings.Repeat("漢", 60)}}}
	for _, width := range []int{40, 80} {
		lines := chatLines(defaultStyles, v, width)
		if !strings.Contains(lines[1], "crow@laptop") {
			t.Fatalf("no sender in %q", lines[1])
		}
		for _, l := range lines[2:] {
			if !strings.HasPrefix(l, "  ") || strings.ContainsRune(l, '\x1b') {
				t.Errorf("a body row at the left edge, or one that acts: %q", l)
			}
			if w := lipgloss.Width(l); w > width {
				t.Errorf("%d cells in %d: %q", w, width, l)
			}
		}
	}
}

// Looking on is not taking part: from an agent's pane it would otherwise join
// that agent to the channel and settle the mentions it is waiting for.
func TestWatchingChatRecordsNothing(t *testing.T) {
	h := newChatHerd(t, "general")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	ctx := t.Context()
	st := h.m.app.Store.(*store.Store)
	if err := st.PublishRoster(ctx, []domain.RosterAgent{{AgentID: "w1:p1", PaneID: "w1:p1", AgentType: "claude", Status: "idle"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureAgentName(ctx, "w1:p1"); err != nil {
		t.Fatal(err)
	}
	h.post("general", "@someone look")
	if err := h.log.RecordScan(ctx, 1, []domain.ChatWake{{Seq: 1, AgentID: "w1:p1", Channel: "general", Sender: "otter@laptop"}}); err != nil {
		t.Fatal(err)
	}
	h.start()
	h.open()
	h.shows("@someone look", true)
	if in, err := h.log.Members(ctx, "general"); err != nil || len(in) != 0 {
		t.Errorf("watching joined %v, %v", in, err)
	}
	if wakes, err := h.log.PendingWakes(ctx); err != nil || len(wakes) != 1 {
		t.Errorf("%d wakes left, %v; want the one that was waiting", len(wakes), err)
	}
}

func TestChatOutlivesAFailedRefresh(t *testing.T) {
	h := newChatHerd(t, "general")
	h.post("general", "still here")
	h.start()
	h.update(refreshMsg{err: errors.New("the store is away")})
	h.shows("#general", true)
	h.open()
	h.shows("still here", true)
	h.shows("the store is away", true)
}

func TestChatOffReadsNothingAndSaysHow(t *testing.T) {
	h := newChatHerd(t)
	cfg, _ := h.m.app.Config()
	cfg.Chat.Enabled = false
	if err := config.Save(h.m.app.ConfigPath, cfg); err != nil {
		t.Fatal(err)
	}
	h.update(refreshData(t.Context(), h.m.app))
	h.m.tab = tabChat
	h.shows("chat.enabled true", true)
	if h.m.chatPoll(true) != nil {
		t.Error("polls the log with chat off")
	}
	h.key(tea.KeyEnter)
	if _, err := os.Stat(h.log.Path()); !os.IsNotExist(err) {
		t.Errorf("the log was created: %v", err)
	}
}

func TestTheTabRowFitsThePane(t *testing.T) {
	h := newChatHerd(t, "general").start()
	h.m.data.escalations = make([]domain.AuditRecord, 49)
	for range 12 {
		h.post("general", "x")
	}
	h.poll()
	for width, want := range map[int]string{140: " Escalations(49) | Audit | Chat(12) ", 80: "|Escalations(49)|Audit|Chat(12)|", 62: "|Escalations|Audit|Chat|"} {
		h.m.width = width
		row := strings.Split(h.m.View(), "\n")[1]
		if lipgloss.Width(row) > width || !strings.Contains(row, want) {
			t.Errorf("%d cells: %q, want %q in it", width, row, want)
		}
	}
}
