package tui

import (
	"context"
	"fmt"
	"maps"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/mattn/go-runewidth"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
)

// The Chat tab: the channels, and one of them followed live. It only reads.
//
// The messages have a poll of their own. They live in this machine's chat.db,
// which the change key does not cover, and must not: a message would then cost a
// full refresh. It is also exempt from the idle backoff, since following a
// channel without touching a key is the point.
const (
	chatPollInterval = time.Second
	// chatBatch is how much history opening a channel loads, and chatKeep how
	// much an open one holds.
	chatBatch = 500
	chatKeep  = 2000
	// chatRecent is how many messages the list's feed has to fill the pane with.
	chatRecent = 50
)

// chatState is what the tab shows. It is apart from Model.data because a failed
// refresh replaces that wholesale, and the chat log does not depend on it.
type chatState struct {
	enabled  bool
	registry []domain.ChatChannel
	regErr   error

	loaded bool // the first overview is in
	rows   []frontend.ChatChannelRow
	recent []domain.ChatMessage
	head   int64
	err    error

	// What counts as seen, for the NEW column: everything up to base, which is
	// where the log stood when this TUI started, and per channel up to the last
	// message shown at the end of its open view. In memory only.
	base int64
	seen map[string]int64

	gen     int       // of the live ticker; an older one stops itself
	started time.Time // the poll in flight, zero when none is
}

// chatView is an open channel (detailView.chat).
type chatView struct {
	channel string
	msgs    []domain.ChatMessage
	loaded  bool
	// follow keeps the view at the newest message. Scrolling up ends it, and
	// getting back to the end resumes it; unread counts what came in between.
	follow bool
	unread int
}

func (v *chatView) last() int64 {
	if len(v.msgs) == 0 {
		return 0
	}
	return v.msgs[len(v.msgs)-1].Seq
}

type chatTickMsg struct{ gen int }

// chatMsg is the result of one poll.
type chatMsg struct {
	overview *frontend.ChatOverview // nil when nothing changed
	view     *chatView              // the open view msgs were read for
	msgs     []domain.ChatMessage
	err      error
}

func (c chatState) seenIn(channel string) int64 { return max(c.base, c.seen[channel]) }

func (m Model) chatReadable() bool {
	return m.chat.enabled && m.app != nil && m.app.Chat != nil
}

// chatPoll reads what is new. Without force it re-reads the overview only when
// the log has grown.
func (m Model) chatPoll(force bool) tea.Cmd {
	if !m.chatReadable() {
		return nil
	}
	app, ctx, c := m.app, m.ctx, m.chat
	c.seen = maps.Clone(c.seen) // the update loop goes on writing to it
	var view *chatView
	var after int64
	channel := ""
	if m.detail != nil && m.detail.chat != nil {
		view = m.detail.chat
		channel, after = view.channel, view.last()
	}
	return func() tea.Msg { return readChat(ctx, app, c, force || !c.loaded, view, channel, after) }
}

func readChat(ctx context.Context, app *frontend.App, c chatState, force bool, view *chatView, channel string, after int64) chatMsg {
	out := chatMsg{view: view}
	if view != nil {
		if out.msgs, out.err = app.ChatWatch(ctx, channel, after, chatBatch); out.err != nil {
			return out
		}
	}
	if !force {
		head, err := app.ChatHead(ctx)
		if err != nil || head == c.head {
			out.err = err
			return out
		}
	}
	seen := c.seenIn
	if !c.loaded { // what was there before this TUI is not new
		head, err := app.ChatHead(ctx)
		if err != nil {
			out.err = err
			return out
		}
		seen = func(string) int64 { return head }
	}
	o, err := app.ChatOverview(ctx, c.registry, seen, chatRecent)
	if out.err = err; err == nil {
		out.overview = &o
	}
	return out
}

// startChatPoll is chatPoll for a caller that then waits for the answer.
func (m *Model) startChatPoll(force bool) tea.Cmd {
	cmd := m.chatPoll(force)
	if cmd != nil {
		m.chat.started = time.Now()
	}
	return cmd
}

func chatTick(gen int) tea.Cmd {
	return tea.Tick(chatPollInterval, func(time.Time) tea.Msg { return chatTickMsg{gen: gen} })
}

// enterChat starts following the log for an operator who came to the tab.
func (m *Model) enterChat() tea.Cmd {
	m.chat.gen++
	return tea.Batch(m.startChatPoll(true), chatTick(m.chat.gen))
}

// handleChatTick runs one step of the live poll. The ticker ends with the tab.
func (m Model) handleChatTick(msg chatTickMsg) (tea.Model, tea.Cmd) {
	if msg.gen != m.chat.gen || m.tab != tabChat {
		return m, nil
	}
	cmd := m.chatPollIfIdle() // apart from the return: it changes m
	return m, tea.Batch(cmd, chatTick(msg.gen))
}

// chatPollIfIdle keeps one poll at a time; the bound is a backstop, as for the
// refresh.
func (m *Model) chatPollIfIdle() tea.Cmd {
	if !m.chat.started.IsZero() && time.Since(m.chat.started) < pollInFlightLimit {
		return nil
	}
	return m.startChatPoll(false)
}

// refreshChat takes over what a refresh knows of chat.
func (m *Model) refreshChat(msg refreshMsg) tea.Cmd {
	if msg.err != nil { // it carries no config; chat goes on as it was
		return nil
	}
	m.chat.enabled, m.chat.regErr = msg.cfg.Chat.Enabled, msg.chatErr
	if msg.chatErr == nil {
		m.chat.registry = msg.chatChannels
	}
	return m.startChatPoll(true)
}

func (m *Model) handleChat(msg chatMsg) {
	m.chat.started = time.Time{}
	if m.chat.err = msg.err; msg.err != nil {
		return
	}
	// A view that was closed, or closed and opened again, gets nothing.
	if msg.view != nil && m.detail != nil && m.detail.chat == msg.view {
		m.addChatMessages(msg.msgs)
	}
	o := msg.overview
	if o == nil || (m.chat.loaded && o.Head < m.chat.head) { // overtaken by a later poll
		m.settleChatRows()
		return
	}
	if !m.chat.loaded {
		m.chat.loaded = true
		m.chat.base = o.Head
	}
	// The cursor stays on its channel: one that sorts above it can appear at any
	// moment, from another machine, and enter would open the wrong one.
	selected := ""
	if rows := m.visibleChatRows(); m.cursors[tabChat] < len(rows) {
		selected = rows[m.cursors[tabChat]].Name
	}
	m.chat.rows, m.chat.recent, m.chat.head = o.Channels, o.Recent, o.Head
	for i, r := range m.visibleChatRows() {
		if r.Name == selected {
			m.cursors[tabChat] = i
		}
	}
	m.settleChatRows()
	m.clampListViewport()
}

// settleChatRows drops the count of channels seen to the end, which a poll that
// started before cannot know of.
func (m *Model) settleChatRows() {
	for i, r := range m.chat.rows {
		if r.New > 0 && r.Last.Seq <= m.chat.seenIn(r.Name) {
			m.chat.rows[i].New = 0
		}
	}
}

// openChannel follows the selected channel.
func (m Model) openChannel() (tea.Model, tea.Cmd) {
	rows := m.visibleChatRows()
	if m.cursors[tabChat] >= len(rows) {
		return m, nil
	}
	m.message, m.status = "", nil
	m.detail = &detailView{chat: &chatView{channel: rows[m.cursors[tabChat]].Name, follow: true}}
	m.layoutChat()
	cmd := m.startChatPoll(false) // apart from the return: it changes m
	return m, cmd
}

// addChatMessages appends what a poll brought to the open channel.
func (m *Model) addChatMessages(msgs []domain.ChatMessage) {
	v := m.detail.chat
	first := !v.loaded
	v.loaded = true
	added := 0
	for _, msg := range msgs {
		if msg.Seq > v.last() { // two polls may have read the same one
			v.msgs = append(v.msgs, msg)
			added++
		}
	}
	if added == 0 && !first {
		return
	}
	if over := len(v.msgs) - chatKeep; over > 0 {
		// The text on screen must not move under someone reading back.
		before := len(m.detail.lines)
		kept := v.msgs[over:]
		v.msgs = v.msgs[:len(v.msgs)-added]
		if over < len(v.msgs) {
			dropped := before - len(chatLines(m.styles(), &chatView{loaded: true, msgs: v.msgs[over:]}, m.wrapWidth()))
			m.detail.offset = max(0, m.detail.offset-dropped)
		}
		v.msgs = append([]domain.ChatMessage(nil), kept...)
	}
	m.layoutChat()
	if v.follow {
		m.chatSeen()
	} else {
		v.unread += added
	}
}

// chatSeen records that the open channel was read to its end.
func (m *Model) chatSeen() {
	v := m.detail.chat
	v.unread = 0
	if m.chat.seen == nil {
		m.chat.seen = map[string]int64{}
	}
	m.chat.seen[v.channel] = max(m.chat.seen[v.channel], v.last())
	m.settleChatRows()
}

// layoutChat renders the open channel's messages into the overlay's lines.
func (m *Model) layoutChat() {
	v, st := m.detail.chat, m.styles()
	m.detail.build = func(width int, _ bool) []string { return chatLines(st, v, width) }
	m.detail.lines = m.detail.build(m.wrapWidth(), false)
}

// chatLines renders messages: a line saying when and who, and the body under it.
// EVERY row of a body is indented, wrapped ones too: it is another agent's text,
// and a row at the left edge could pass for the next message's sender.
func chatLines(st styles, v *chatView, width int) []string {
	switch {
	case !v.loaded:
		return []string{st.help.Render("loading…")}
	case len(v.msgs) == 0:
		return []string{st.help.Render("no messages yet")}
	}
	const indent = "  "
	var out []string
	day := ""
	for _, msg := range v.msgs {
		at := msg.SentAt.Local()
		if d := at.Format("Mon 2 Jan 2006"); d != day {
			day = d
			out = append(out, st.help.Render("── "+d+" ──"))
		}
		out = append(out, st.help.Render(at.Format("15:04:05"))+" "+
			st.section.Render(oneLine(msg.Sender(), max(1, width-len("15:04:05 ")))))
		body := controlChars.ReplaceAllString(ansiEscape.ReplaceAllString(msg.Body, ""), "")
		for _, row := range wrapInputText(body, width-len(indent), width-len(indent)) {
			out = append(out, indent+row)
		}
	}
	return out
}

// chatTitle heads an open channel and says whether it is live.
func (m Model) chatTitle() string {
	v := m.detail.chat
	state := "live"
	switch {
	case !m.chat.enabled:
		state = "chat is off"
	case m.chat.err != nil:
		state = "cannot read the chat log, retrying: " + m.chat.err.Error()
	case !v.follow && v.unread > 0:
		state = fmt.Sprintf("scrolled up, %d new below — end: latest", v.unread)
	case !v.follow:
		state = "scrolled up — end: latest"
	}
	return oneLine("#"+v.channel+"  ·  "+state, m.contentWidth())
}

// scrollDetail moves the overlay by a number of lines, and in a channel decides
// whether it still follows.
func (m *Model) scrollDetail(by int) {
	d := m.detail
	bottom := max(0, len(d.lines)-m.detailPageSize())
	if d.chat != nil && d.chat.follow {
		d.offset = bottom
	}
	d.offset = min(max(0, d.offset+by), bottom)
	if d.chat != nil && d.chat.loaded {
		if d.chat.follow = d.offset == bottom; d.chat.follow {
			m.chatSeen()
		}
	}
}

func (m Model) visibleChatRows() []frontend.ChatChannelRow {
	if !m.chat.enabled { // turned off while this runs: nothing is read any more
		return nil
	}
	if m.query[tabChat] == "" {
		return m.chat.rows
	}
	var out []frontend.ChatChannelRow
	for _, r := range m.chat.rows {
		if m.matchesQuery(tabChat, "#"+r.Name, r.Last.Sender(), r.Last.Body) {
			out = append(out, r)
		}
	}
	return out
}

// chatNew is how many messages came in that nobody looked at here.
func (m Model) chatNew() int {
	if !m.chat.enabled {
		return 0
	}
	n := 0
	for _, r := range m.chat.rows {
		n += r.New
	}
	return n
}

const (
	chatNameColWidth = 24
	chatRowFmt       = "%s %6s %5s %-12s  %s"
	// The width before the last column: 24+6+5+12 and five gap cells.
	chatRowPrefix = 52
)

// chatPreview is a message for a one-line row. A tab counts as no cell when a row
// is cut to size, and the terminal then draws several.
func chatPreview(msg domain.ChatMessage) string {
	return msg.Sender() + ": " + strings.ReplaceAll(msg.Body, "\t", " ")
}

func (m Model) renderChat(b *strings.Builder) {
	st := m.styles()
	hint := func(s string) { fmt.Fprintln(b, st.help.Render(oneLine(s, m.contentWidth()))) }
	rows := m.visibleChatRows()
	switch {
	case !m.chat.enabled:
		hint("chat is off — agents talk in channels once you run: hap config set chat.enabled true")
		return
	case m.app != nil && m.app.Chat == nil:
		hint("chat is not available in this process")
		return
	case m.chat.err != nil:
		fmt.Fprintln(b, st.err.Render(oneLine("cannot read the chat log: "+m.chat.err.Error(), m.contentWidth())))
	case !m.chat.loaded:
		hint("loading…")
		return
	case len(m.chat.rows) == 0 && m.chat.regErr != nil:
		fmt.Fprintln(b, st.err.Render(oneLine("cannot list the channels: "+m.chat.regErr.Error(), m.contentWidth())))
		return
	case len(m.chat.rows) == 0:
		hint("no channels yet — create one with: hap chat channel create \"#general\"")
		return
	case len(rows) == 0:
		hint("no channels match the filter — / edits, backspace clears")
		return
	default:
		fmt.Fprintln(b, st.section.Render(fmt.Sprintf(chatRowFmt,
			runewidth.FillRight("CHANNEL", chatNameColWidth), "MSGS", "NEW", "LAST", "LATEST MESSAGE")))
	}
	width, _ := m.budget(chatRowPrefix, false)
	start, end := m.window(len(rows))
	for i := start; i < end; i++ {
		r := rows[i]
		fresh, latest := "-", "-"
		if r.New > 0 {
			fresh = fmt.Sprint(r.New)
		}
		if r.Last.Seq > 0 {
			latest = chatPreview(r.Last)
		}
		line := fmt.Sprintf(chatRowFmt, runewidth.FillRight(oneLine("#"+r.Name, chatNameColWidth), chatNameColWidth),
			fmt.Sprint(r.Messages), fresh, humanizeWhen(r.Last.SentAt.Local(), m.renderNow()), oneLine(latest, width))
		switch {
		case i == m.cursors[m.tab]:
			line = st.selected.Render(line)
		case r.New > 0:
			line = st.warn.Render(line)
		}
		fmt.Fprintln(b, line)
	}
	m.renderMoreRows(b, len(rows)-end)
	if end == len(rows) && m.query[tabChat] == "" {
		m.renderChatFeed(b, m.listPageSize()-(end-start))
	}
}

// renderChatFeed fills the rows the list leaves with the newest messages of all
// channels.
func (m Model) renderChatFeed(b *strings.Builder, room int) {
	const heading = 2 // a blank line and the title
	if room <= heading || len(m.chat.recent) == 0 || m.prompt != nil || m.confirm != nil {
		return
	}
	st := m.styles()
	fmt.Fprintf(b, "\n%s\n", st.section.Render("RECENT MESSAGES"))
	for _, msg := range m.chat.recent[max(0, len(m.chat.recent)-(room-heading)):] {
		mark := " "
		if msg.Seq > m.chat.seenIn(msg.Channel) {
			mark = "•"
		}
		line := oneLine(fmt.Sprintf("%s %s #%s %s", mark, msg.SentAt.Local().Format("Jan _2 15:04"),
			msg.Channel, chatPreview(msg)), m.contentWidth())
		if mark != " " {
			line = st.warn.Render(line)
		}
		fmt.Fprintln(b, line)
	}
}
