package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/0xGosu/herdr-auto-pilot/internal/classify"
	"github.com/0xGosu/herdr-auto-pilot/internal/control"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
	"github.com/0xGosu/herdr-auto-pilot/internal/testutil"
)

// --- fakes ---

type fakeHerdr struct {
	mu            sync.Mutex
	pane          string
	sent          []string
	notifications []string
	workspaces    []domain.WorkspaceInfo
	// focused records every FocusPane call (ports.FocusPort), so a test can
	// tell "the daemon focused the right pane" from "nothing happened".
	focused     [][2]string
	failFocus   bool
	failSend    bool
	panicOnRead bool
	failRead    bool
	// failReadOver, when > 0, fails ReadPane calls asking for more than
	// that many lines (isolates the deep LLM-context read from the
	// shallow classification read).
	failReadOver int
	// readGate holds every ReadPane call until it is closed, so a test can
	// park the daemon INSIDE a pane read and drive a concurrent event into
	// exactly that window.
	readGate     chan struct{}
	readLines    []int
	paneInfo     domain.PaneInfo
	failPaneInfo bool
	// paneInfos overrides paneInfo per pane, and paneInfoCalls counts every
	// lookup — the roster's cwd TTL is only observable as a call COUNT.
	paneInfos     map[string]domain.PaneInfo
	paneInfoCalls int
	// paneInfoDelay holds each lookup, and paneInfoMaxActive records how many
	// were ever in flight at once — the only observable form of "two roster
	// passes are running on top of each other".
	paneInfoDelay     time.Duration
	paneInfoActive    int
	paneInfoMaxActive int
	// workspaceCalls counts ListWorkspaces, since the location TTL, like the
	// cwd one, is only observable as a call COUNT.
	workspaceCalls int
	// listAgentsGate, when non-nil, parks every ListAgents until it is closed.
	// Held OUTSIDE the fake's mutex so the rest of the fake stays usable while
	// a listing is blocked — which is the whole point of the test using it.
	listAgentsGate chan struct{}
	// keys records every SendKey call (ports.KeystrokeSender). When frames
	// is set, "right"/"left" keys move frameIdx and ReadPane serves the
	// focused frame — simulating a multi-tab form under an arrow sweep.
	keys     []string
	frames   []string
	frameIdx int
	failKeys bool
	// mcqAnswered marks which multi-tab frames a digit has ANSWERED, and
	// mcqSubmitted whether the form has been submitted away. Delivery verifies
	// each keystroke against the pane, so the fake has to model what a digit
	// actually does to a real form (see internal/mcqdeliver): on a
	// single-select tab it commits the answer and auto-advances (the tab's ☐
	// becomes ☒), on the Submit tab it submits and the form disappears, and on
	// a multi-select tab it only toggles a checkbox — no answer, no advance.
	// Without this, every read returns the same all-unanswered header and no
	// delivery can ever verify.
	mcqAnswered  []bool
	mcqSubmitted bool
	// failKeyName fails only SendKey calls for that specific key (e.g.
	// "left" to break the sweep's reset burst but not its Right sweep).
	failKeyName string
	// keyScript updates pane content after selected keystrokes. It models
	// interactive forms whose visible state changes after a digit/Enter rather
	// than only after Left/Right navigation.
	keyScript       []string
	keyScriptFrames []string
	// agents is the current agent set ListAgents reports; listAgentsCalls
	// counts calls so a test can assert the retry guard short-circuits before
	// resolving the pane.
	agents          []domain.AgentTransition
	listAgentsCalls int
	agentsPinned    bool
	failListAgents  bool
	// onSend runs (under the lock) after each accepted Send, so a test can
	// model a pane that CHANGES in response to what was typed. The Claude
	// session-rename push verifies its own keystroke by re-reading the pane,
	// so a fake that never repaints could only ever prove the failure path.
	onSend func(f *fakeHerdr, input string)
	// onKey is onSend for SendKey, run after keyScript: a Claude menu digit
	// arrives as a KEY (domain.ClaudeMenuDigit), so a pane that changes in
	// response to an answer has to react here.
	onKey func(f *fakeHerdr, key string)
	// paneScript serves a DIFFERENT pane to each successive read, the last entry
	// sticking. A gate that is re-proven immediately before a send is invisible
	// to a fake that answers every read identically — such a test passes whether
	// or not the second proof is there — so the window has to be modelled as what
	// it is: the screen changing between one read and the next.
	paneScript []string
	// readAt / sentAt record WHEN each pane read and each send happened. A
	// verification that must wait for the agent's TUI to repaint before it reads
	// back cannot be proven by content alone: a fake that repaints inside Send
	// has the new screen up before the read either way. The GAP between the send
	// and the read is the thing under test, so it is recorded rather than
	// inferred. See TestAgyHandoutIsNotReadBackBeforeAgyCanRepaint.
	readAt []time.Time
	sentAt []time.Time
}

func (f *fakeHerdr) Send(ctx context.Context, paneID, input string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failSend {
		return errors.New("induced send failure")
	}
	f.sent = append(f.sent, input)
	f.sentAt = append(f.sentAt, time.Now())
	if f.onSend != nil {
		f.onSend(f, input)
	}
	return nil
}

func (f *fakeHerdr) ReadPane(ctx context.Context, paneID string, lines int) (string, error) {
	f.mu.Lock()
	gate := f.readGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.panicOnRead {
		panic("induced pane read panic")
	}
	f.readLines = append(f.readLines, lines)
	f.readAt = append(f.readAt, time.Now())
	if f.failRead {
		return "", errors.New("induced read failure")
	}
	if f.failReadOver > 0 && lines > f.failReadOver {
		return "", errors.New("induced deep read failure")
	}
	if len(f.paneScript) > 0 {
		content := f.paneScript[0]
		if len(f.paneScript) > 1 {
			f.paneScript = f.paneScript[1:]
		}
		return content, nil
	}
	if len(f.frames) > 0 {
		return f.renderFrame(), nil
	}
	return f.pane, nil
}

// setPaneScript makes successive reads return successive contents, the last one
// sticking once the script runs out.
func (f *fakeHerdr) setPaneScript(contents ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paneScript = append([]string(nil), contents...)
}

// renderFrame serves the focused multi-tab frame with the tab header marking
// the tabs a digit has already answered (legacy ☐ -> ☒; since Claude Code
// v2.1.339 a trailing " ✔" on the label) — what a real form shows and what
// delivery reads back to verify a keystroke landed. Once submitted, the form
// is gone and the pane shows ordinary agent output.
func (f *fakeHerdr) renderFrame() string {
	if f.mcqSubmitted {
		return "⏺ Answers received. Working on it now.\n\n❯ \n"
	}
	frame := f.frames[f.frameIdx]
	header, ok := domain.MCQTabHeaderLine(frame)
	if !ok {
		return frame
	}
	updated := header
	for tab, answered := range f.mcqAnswered {
		if answered {
			updated = setFakeTabMark(updated, tab, true)
		}
	}
	return strings.Replace(frame, header, updated, 1)
}

func (f *fakeHerdr) SendKey(ctx context.Context, paneID, key string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failKeys || (f.failKeyName != "" && key == f.failKeyName) {
		return errors.New("induced keystroke failure")
	}
	f.keys = append(f.keys, key)
	if len(f.keyScript) > 0 && len(f.keyScriptFrames) > 0 && key == f.keyScript[0] {
		f.keyScript = f.keyScript[1:]
		f.pane = f.keyScriptFrames[0]
		f.keyScriptFrames = f.keyScriptFrames[1:]
		f.frames = nil
		f.frameIdx = 0
	}
	if f.onKey != nil {
		f.onKey(f, key)
	}
	switch key {
	case "right":
		if f.frameIdx < len(f.frames)-1 {
			f.frameIdx++
		}
	case "left":
		if f.frameIdx > 0 {
			f.frameIdx--
		}
	default:
		f.pressMCQDigit(key)
	}
	return nil
}

// pressMCQDigit models what a digit does to the simulated multi-tab form.
// These frames are the PLAIN rendering, where a digit commits and advances;
// the preview rendering (digit moves the caret only, Enter commits) is covered
// against a real Claude in test/integration and by internal/mcqdeliver's own
// fake, so a digit here must never be a no-op or delivery could not verify.
func (f *fakeHerdr) pressMCQDigit(key string) {
	if len(f.frames) == 0 || f.mcqSubmitted {
		return
	}
	if _, err := strconv.Atoi(key); err != nil {
		return
	}
	if len(f.mcqAnswered) < len(f.frames) {
		f.mcqAnswered = make([]bool, len(f.frames))
	}
	// A multi-select tab toggles a checkbox: no answer, no advance — but the
	// box DOES flip, and delivery verifies exactly that before advancing, so
	// the flip has to be modelled or a correct delivery would read as one that
	// never landed. Ticking the first box ALSO flips that tab's header mark to
	// ☒ while the form still stands and still owes an answer (verified live
	// 2026-07-20, Claude Code v2.1.215), and the header is drawn on every tab.
	if domain.MultiSelectTab(domain.ExtractMCQForm(f.frames[f.frameIdx])) {
		f.frames[f.frameIdx] = toggleFakeCheckbox(f.frames[f.frameIdx], key)
		checked := false
		for _, on := range domain.OptionCheckStates(domain.ExtractMCQForm(f.frames[f.frameIdx])) {
			checked = checked || on
		}
		for i := range f.frames {
			f.frames[i] = markFakeTabAnswered(f.frames[i], f.frameIdx, checked)
		}
		return
	}
	// The last frame is the Submit tab: its digit submits the form away.
	if f.frameIdx == len(f.frames)-1 {
		f.mcqSubmitted = true
		return
	}
	f.mcqAnswered[f.frameIdx] = true
	f.frameIdx++
}

// toggleFakeCheckbox flips the `[ ]`/`[x]` box on the option line numbered
// digit, the way a real multi-select tab re-renders after its digit press.
func toggleFakeCheckbox(frame, digit string) string {
	re := regexp.MustCompile(`(?m)^([ \t]*(?:[❯›>][ \t]*)?` + regexp.QuoteMeta(digit) + `[.)][ \t]+)\[[ xX✔✓]\]`)
	return re.ReplaceAllStringFunc(frame, func(m string) string {
		box := "[ ]"
		if strings.HasSuffix(m, "[ ]") {
			box = "[✔]" // the glyph Claude actually renders when checked
		}
		return m[:strings.LastIndex(m, "[")] + box
	})
}

// markFakeTabAnswered sets the tab-th question mark in the frame's tab header
// to ☒ (answered) or ☐, mirroring how the real header tracks a tab that now
// carries a selection. The trailing ✔ Submit entry is never a question, so
// only the ☐/☒ marks are counted.
func markFakeTabAnswered(frame string, tab int, answered bool) string {
	header, ok := domain.MCQTabHeaderLine(frame)
	if !ok {
		return frame
	}
	return strings.Replace(frame, header, setFakeTabMark(header, tab, answered), 1)
}

// setFakeTabMark sets question tab tab's answered mark in one header row, in
// whichever layout the row is drawn.
func setFakeTabMark(header string, tab int, answered bool) string {
	if questionMarkRE.MatchString(header) {
		want := "☐"
		if answered {
			want = "☒"
		}
		seen := 0
		return questionMarkRE.ReplaceAllStringFunc(header, func(m string) string {
			defer func() { seen++ }()
			if seen == tab {
				return want
			}
			return m
		})
	}
	// v2.1.339: "Ask  Q one ✔   Q two   Submit".
	trimmed := strings.TrimLeft(header, " \t\n")
	indent := header[:len(header)-len(trimmed)]
	tokens := askTabSepRE.Split(strings.TrimSpace(trimmed), -1)
	if i := tab + 1; i >= 1 && i < len(tokens)-1 {
		tokens[i] = strings.TrimSuffix(tokens[i], " ✔")
		if answered {
			tokens[i] += " ✔"
		}
	}
	return indent + "Ask  " + strings.Join(tokens[1:], "   ")
}

var askTabSepRE = regexp.MustCompile(`[ \t]{2,}`)

var questionMarkRE = regexp.MustCompile(`[☐☒]`)

func (f *fakeHerdr) SendKeys(ctx context.Context, paneID string, keys ...string) error {
	for _, key := range keys {
		if err := f.SendKey(ctx, paneID, key); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeHerdr) keysSent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.keys...)
}

func (f *fakeHerdr) setFrames(frames []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// Copied: a digit press mutates the frame it lands on (checkbox toggles),
	// and the fixtures are package-level slices shared by every test.
	f.frames = append([]string(nil), frames...)
	f.frameIdx = 0
}

func (f *fakeHerdr) setKeyScript(initial string, keys, frames []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pane = initial
	f.frames = nil
	f.frameIdx = 0
	f.keyScript = append([]string(nil), keys...)
	f.keyScriptFrames = append([]string(nil), frames...)
}

func (f *fakeHerdr) PaneInfo(ctx context.Context, paneID string) (domain.PaneInfo, error) {
	f.mu.Lock()
	f.paneInfoCalls++
	f.paneInfoActive++
	if f.paneInfoActive > f.paneInfoMaxActive {
		f.paneInfoMaxActive = f.paneInfoActive
	}
	delay := f.paneInfoDelay
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paneInfoActive--
	if f.failPaneInfo {
		return domain.PaneInfo{}, errors.New("induced pane info failure")
	}
	if pi, ok := f.paneInfos[paneID]; ok {
		return pi, nil
	}
	return f.paneInfo, nil
}

func (f *fakeHerdr) setPaneInfoDelay(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paneInfoDelay = d
}

func (f *fakeHerdr) paneInfoMaxConcurrent() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paneInfoMaxActive
}

func (f *fakeHerdr) workspaceCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.workspaceCalls
}

func (f *fakeHerdr) setPaneInfos(infos map[string]domain.PaneInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.paneInfos = infos
}

func (f *fakeHerdr) paneInfoCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.paneInfoCalls
}

func (f *fakeHerdr) readLineCalls() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.readLines...)
}

func (f *fakeHerdr) ListAgents(ctx context.Context) ([]domain.AgentTransition, error) {
	f.mu.Lock()
	f.listAgentsCalls++
	gate := f.listAgentsGate
	f.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failListAgents {
		return nil, errors.New("induced agent-list failure")
	}
	return append([]domain.AgentTransition(nil), f.agents...), nil
}

func (f *fakeHerdr) setReadGate(gate chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readGate = gate
}

func (f *fakeHerdr) setListAgentsGate(gate chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listAgentsGate = gate
}

func (f *fakeHerdr) setAgents(agents []domain.AgentTransition) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.agents = agents
	f.agentsPinned = true
}

func (f *fakeHerdr) setFailListAgents(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failListAgents = fail
}

// observeTransition keeps the fake's live snapshot aligned with pushed Herdr
// events. Tests that call setAgents pin an explicit later snapshot (for example,
// "working" after a blocked event), which must not be overwritten here.
func (f *fakeHerdr) observeTransition(tr domain.AgentTransition) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.agentsPinned {
		return
	}
	for i := range f.agents {
		if f.agents[i].AgentID == tr.AgentID {
			f.agents[i] = tr
			return
		}
	}
	f.agents = append(f.agents, tr)
}

func (f *fakeHerdr) listAgentsCallCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listAgentsCalls
}

func (f *fakeHerdr) FocusPane(ctx context.Context, tabID, paneID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failFocus {
		return errors.New("no such pane")
	}
	f.focused = append(f.focused, [2]string{tabID, paneID})
	return nil
}

func (f *fakeHerdr) focusedPanes() [][2]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][2]string(nil), f.focused...)
}

func (f *fakeHerdr) ListWorkspaces(ctx context.Context) ([]domain.WorkspaceInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.workspaceCalls++
	return append([]domain.WorkspaceInfo(nil), f.workspaces...), nil
}

func (f *fakeHerdr) ListTabs(ctx context.Context) ([]domain.TabInfo, error) {
	return nil, nil
}

func (f *fakeHerdr) setWorkspaces(wss []domain.WorkspaceInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.workspaces = wss
}

func (f *fakeHerdr) Notify(ctx context.Context, title, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.notifications = append(f.notifications, title)
	return nil
}

func (f *fakeHerdr) setPane(content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pane = content
}

func (f *fakeHerdr) sentInputs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

// lastSendToLastReadGap is how long the fake waited between the last send it
// accepted and the last pane read after it — the settle a read-back has to
// interpose. Zero when either never happened, or when no read followed the send.
func (f *fakeHerdr) lastSendToLastReadGap() time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sentAt) == 0 || len(f.readAt) == 0 {
		return 0
	}
	send, read := f.sentAt[len(f.sentAt)-1], f.readAt[len(f.readAt)-1]
	if !read.After(send) {
		return 0
	}
	return read.Sub(send)
}

func (f *fakeHerdr) notified() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.notifications...)
}

type fakeEvents struct {
	ch chan domain.AgentTransition
}

func (f *fakeEvents) Subscribe(ctx context.Context, out chan<- domain.AgentTransition) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case tr := <-f.ch:
			out <- tr
		}
	}
}

type fakeLLM struct {
	configured bool
	consult    func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error)
}

func (f *fakeLLM) Configured() bool { return f.configured }
func (f *fakeLLM) Consult(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
	if f.consult == nil {
		return nil, errors.New("no consult configured")
	}
	return f.consult(ctx, req)
}

// fakeTaskGen layers ports.TaskGeneratorPort on the LLM fake so the daemon's
// type assertion finds the optional idle task-generation capability.
type fakeTaskGen struct {
	*fakeLLM
	mu       sync.Mutex
	generate func(ctx context.Context, req domain.TaskGenRequest) (string, error)
	requests []domain.TaskGenRequest
}

func (f *fakeTaskGen) GenerateTaskConfigured() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.generate != nil
}

func (f *fakeTaskGen) GenerateTask(ctx context.Context, req domain.TaskGenRequest) (string, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	fn := f.generate
	f.mu.Unlock()
	if fn == nil {
		return "", errors.New("no generate configured")
	}
	return fn(ctx, req)
}

func (f *fakeTaskGen) genCalls() []domain.TaskGenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.TaskGenRequest(nil), f.requests...)
}

// fakeLearner layers ports.LearnFromUserPort on the LLM fake so the daemon's
// type assertion finds the optional learn-from-correction capability. Every
// request is recorded so a test can assert what the CLI would have been told.
type fakeLearner struct {
	*fakeLLM
	mu       sync.Mutex
	learn    func(ctx context.Context, req domain.LearnRequest) (string, error)
	requests []domain.LearnRequest
}

func (f *fakeLearner) LearnFromUserConfigured() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.learn != nil
}

func (f *fakeLearner) LearnFromUser(ctx context.Context, req domain.LearnRequest) (string, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	fn := f.learn
	f.mu.Unlock()
	if fn == nil {
		return "", errors.New("no learn configured")
	}
	return fn(ctx, req)
}

func (f *fakeLearner) learnCalls() []domain.LearnRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]domain.LearnRequest(nil), f.requests...)
}

// failingStore injects persistence failures on audit writes (FR-024) and,
// optionally, on the LLM in-flight check.
type failingStore struct {
	ports.StorePort
	mu          sync.Mutex
	failAudit   bool
	failPending bool
	failDedup   bool
	// failRevert makes the compensating release of a claimed escalation fail,
	// which is how a row gets stranded in the transient 'auto_accepting' status
	// — invisible to both the operator's queue and the candidate query.
	failRevert bool
	// failGetAudit makes reading an audit row fail. It is how a MACHINERY
	// fault is induced on the agent-action path: the request itself is fine,
	// so the action must be retried rather than reported as a bad answer.
	// Counted, so a test can let a fault clear after N reads.
	failGetAudit  bool
	getAuditCalls int
}

// AdoptAgentName forwards the OPTIONAL ports.AgentNamerPort capability.
//
// It is not decoration: failingStore embeds the ports.StorePort INTERFACE, so
// a concrete method on the wrapped store is not promoted through it and the
// daemon's type assertion answers false. Every capability reached by
// type-assertion has to be forwarded here explicitly, or the feature is
// silently switched off for the whole daemon suite and its tests pass while
// asserting nothing.
func (s *failingStore) AdoptAgentName(ctx context.Context, agentID, base string) (string, error) {
	namer, ok := s.StorePort.(ports.AgentNamerPort)
	if !ok {
		return "", errors.New("wrapped store cannot rename agents")
	}
	return namer.AdoptAgentName(ctx, agentID, base)
}

// PruneAgedRows forwards the OPTIONAL ports.RowRetentionPort capability, for
// exactly the reason AdoptAgentName above is forwarded: without it the daemon's
// type assertion answers false and row retention is silently switched off for
// the whole suite.
func (s *failingStore) PruneAgedRows(ctx context.Context, now, cutoff time.Time) (domain.PruneCounts, error) {
	rp, ok := s.StorePort.(ports.RowRetentionPort)
	if !ok {
		return domain.PruneCounts{}, errors.New("wrapped store cannot prune rows")
	}
	return rp.PruneAgedRows(ctx, now, cutoff)
}

// StampDecayAnchors, ClearZeroSinceStamps, SetSignatureZeroSince and
// DeleteStaleSignature forward the
// OPTIONAL ports.RuleExpiryPort capability, for the reason PruneAgedRows above
// is forwarded: without them the daemon's type assertion answers false and the
// rule-expiry sweep is silently switched off for the whole suite.
func (s *failingStore) StampDecayAnchors(ctx context.Context, now time.Time) (int64, error) {
	rx, ok := s.StorePort.(ports.RuleExpiryPort)
	if !ok {
		return 0, errors.New("wrapped store cannot expire rules")
	}
	return rx.StampDecayAnchors(ctx, now)
}

func (s *failingStore) ClearZeroSinceStamps(ctx context.Context) (int64, error) {
	rx, ok := s.StorePort.(ports.RuleExpiryPort)
	if !ok {
		return 0, errors.New("wrapped store cannot expire rules")
	}
	return rx.ClearZeroSinceStamps(ctx)
}

func (s *failingStore) SetSignatureZeroSince(ctx context.Context, signature string, was, at time.Time) (bool, error) {
	rx, ok := s.StorePort.(ports.RuleExpiryPort)
	if !ok {
		return false, errors.New("wrapped store cannot expire rules")
	}
	return rx.SetSignatureZeroSince(ctx, signature, was, at)
}

func (s *failingStore) DeleteStaleSignature(ctx context.Context, state domain.SignatureState) (bool, int64, error) {
	rx, ok := s.StorePort.(ports.RuleExpiryPort)
	if !ok {
		return false, 0, errors.New("wrapped store cannot expire rules")
	}
	return rx.DeleteStaleSignature(ctx, state)
}

// SignatureEmbeddingsFingerprint forwards the OPTIONAL
// ports.KnowledgeFingerprinter capability for the same reason: without it every
// knowledge refresh in the suite silently rebuilds the index.
func (s *failingStore) SignatureEmbeddingsFingerprint(ctx context.Context) (string, error) {
	kf, ok := s.StorePort.(ports.KnowledgeFingerprinter)
	if !ok {
		return "", errors.New("wrapped store cannot fingerprint signature embeddings")
	}
	return kf.SignatureEmbeddingsFingerprint(ctx)
}

// RuleStateFingerprint forwards ports.RuleStateFingerprinter likewise: without
// it every refresh in the suite retires the in-flight re-rank verdicts.
func (s *failingStore) RuleStateFingerprint(ctx context.Context) (string, error) {
	rf, ok := s.StorePort.(ports.RuleStateFingerprinter)
	if !ok {
		return "", errors.New("wrapped store cannot fingerprint rule state")
	}
	return rf.RuleStateFingerprint(ctx)
}

// PruneAuditExcerpts, FreelistPages and Vacuum forward ports.RetentionPort for
// the same reason. All three are needed together: the daemon asserts the
// interface, not the methods.
func (s *failingStore) PruneAuditExcerpts(ctx context.Context, now, cutoff time.Time) (int64, error) {
	rp, ok := s.StorePort.(ports.RetentionPort)
	if !ok {
		return 0, errors.New("wrapped store cannot prune excerpts")
	}
	return rp.PruneAuditExcerpts(ctx, now, cutoff)
}

func (s *failingStore) FreelistPages(ctx context.Context) (int64, error) {
	rp, ok := s.StorePort.(ports.RetentionPort)
	if !ok {
		return 0, errors.New("wrapped store cannot report freelist pages")
	}
	return rp.FreelistPages(ctx)
}

func (s *failingStore) Vacuum(ctx context.Context) error {
	rp, ok := s.StorePort.(ports.RetentionPort)
	if !ok {
		return errors.New("wrapped store cannot vacuum")
	}
	return rp.Vacuum(ctx)
}

func (s *failingStore) GetAudit(ctx context.Context, id int64) (*domain.AuditRecord, error) {
	s.mu.Lock()
	s.getAuditCalls++
	fail := s.failGetAudit
	s.mu.Unlock()
	if fail {
		return nil, errors.New("induced audit read failure")
	}
	return s.StorePort.GetAudit(ctx, id)
}

func (s *failingStore) setFailGetAudit(v bool) {
	s.mu.Lock()
	s.failGetAudit = v
	s.mu.Unlock()
}

func (s *failingStore) RevertAutoAccept(ctx context.Context, auditID int64) (bool, error) {
	s.mu.Lock()
	fail := s.failRevert
	s.mu.Unlock()
	if fail {
		return false, errors.New("revert failed")
	}
	return s.StorePort.RevertAutoAccept(ctx, auditID)
}

func (s *failingStore) setFailRevert(v bool) {
	s.mu.Lock()
	s.failRevert = v
	s.mu.Unlock()
}

// pausingAutomationStore lets a test stop immediately before the real
// cross-process lifecycle claim, so an operator disable can deterministically
// win the race and prove the delivery path rechecks under the barrier.
type pausingAutomationStore struct {
	ports.StorePort
	reached chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (s *pausingAutomationStore) WithAgentAutomation(ctx context.Context,
	agentID string, fn func()) (bool, error) {
	s.once.Do(func() { close(s.reached) })
	select {
	case <-s.resume:
	case <-ctx.Done():
		return false, ctx.Err()
	}
	return s.StorePort.WithAgentAutomation(ctx, agentID, fn)
}

func (f *failingStore) setFailAudit(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failAudit = v
}

func (f *failingStore) setFailPending(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failPending = v
}

func (f *failingStore) setFailDedup(v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failDedup = v
}

func (f *failingStore) AppendAudit(ctx context.Context, a domain.AuditRecord) (int64, error) {
	f.mu.Lock()
	fail := f.failAudit
	f.mu.Unlock()
	if fail {
		return 0, errors.New("induced audit write failure")
	}
	return f.StorePort.AppendAudit(ctx, a)
}

func (f *failingStore) HasPendingLLMConsult(ctx context.Context, agentID string) (bool, error) {
	f.mu.Lock()
	fail := f.failPending
	f.mu.Unlock()
	if fail {
		return false, errors.New("induced pending-check failure")
	}
	return f.StorePort.HasPendingLLMConsult(ctx, agentID)
}

// The machine-to-machine chat (ports.ChatPeerStore); without these it is silently
// off for every harness test.
var _ ports.ChatPeerStore = (*failingStore)(nil)

func (f *failingStore) ListNodes(ctx context.Context) ([]domain.NodeInfo, error) {
	return f.StorePort.(ports.ChatPeerStore).ListNodes(ctx)
}

func (f *failingStore) PutChatSignal(ctx context.Context, to, payload string, at time.Time) error {
	return f.StorePort.(ports.ChatPeerStore).PutChatSignal(ctx, to, payload, at)
}

func (f *failingStore) ClearChatSignals(ctx context.Context, to string) error {
	return f.StorePort.(ports.ChatPeerStore).ClearChatSignals(ctx, to)
}

func (f *failingStore) ChatSignals(ctx context.Context) (map[string]string, error) {
	return f.StorePort.(ports.ChatPeerStore).ChatSignals(ctx)
}

func (f *failingStore) HoldChat(ctx context.Context, to string, m domain.ChatMessage, at time.Time) error {
	return f.StorePort.(ports.ChatPeerStore).HoldChat(ctx, to, m, at)
}

func (f *failingStore) HeldChat(ctx context.Context, limit int) ([]domain.ChatMessage, error) {
	return f.StorePort.(ports.ChatPeerStore).HeldChat(ctx, limit)
}

func (f *failingStore) TakeHeldChat(ctx context.Context, id string) error {
	return f.StorePort.(ports.ChatPeerStore).TakeHeldChat(ctx, id)
}

func (f *failingStore) DropHeldChat(ctx context.Context, to, id string) error {
	return f.StorePort.(ports.ChatPeerStore).DropHeldChat(ctx, to, id)
}

func (f *failingStore) ExpireHeldChat(ctx context.Context, cutoff time.Time) (int64, error) {
	return f.StorePort.(ports.ChatPeerStore).ExpireHeldChat(ctx, cutoff)
}

func (f *failingStore) PendingEscalationExcerpts(ctx context.Context, agentID, agentType string, resolvedSince time.Time) ([]domain.PendingEscalation, error) {
	f.mu.Lock()
	fail := f.failDedup
	f.mu.Unlock()
	if fail {
		return nil, errors.New("induced dedup-check failure")
	}
	return f.StorePort.PendingEscalationExcerpts(ctx, agentID, agentType, resolvedSince)
}

// EscalationsAwaitingAttention forwards the optional capability the
// orchestrator stream type-asserts for. failingStore embeds the StorePort
// INTERFACE, so without this the capability would be silently off suite-wide.
func (f *failingStore) EscalationsAwaitingAttention(ctx context.Context, afterID int64, limit int) ([]domain.AuditRecord, error) {
	l, ok := f.StorePort.(ports.EscalationAttentionLister)
	if !ok {
		return nil, errors.New("store cannot list pending escalations")
	}
	return l.EscalationsAwaitingAttention(ctx, afterID, limit)
}

// --- harness ---

type harness struct {
	t       *testing.T
	daemon  *Daemon
	store   ports.StorePort
	raw     *store.Store
	herdr   *fakeHerdr
	events  *fakeEvents
	llm     *fakeLLM
	cfgPath string
	ctlPath string
	cancel  context.CancelFunc
	runDone chan struct{} // closed when d.Run returns (after background drain)
	db      string        // the SQLite file, for tests that open it as another node
}

// dbPath is the harness's SQLite file.
func (h *harness) dbPath() string { return h.db }

// stop cancels the daemon and blocks until Run has fully returned — i.e. until
// shutdownBackground has drained every background goroutine/timer. Tests use it
// to close the shutdown→store-close race deterministically; it is idempotent
// and also runs automatically at t.Cleanup.
func (h *harness) stop() {
	h.t.Helper()
	h.cancel()
	select {
	case <-h.runDone:
	case <-time.After(5 * time.Second):
		h.t.Error("daemon Run did not return within 5s of cancel (background goroutine/timer leak?)")
	}
}

func newHarness(t *testing.T, cfgTOML string) *harness {
	fl := &fakeLLM{}
	return newHarnessCore(t, cfgTOML, nil, fl, fl, nil)
}

// newHarnessConsult builds a harness whose consult fake is installed BEFORE the
// daemon starts, for the same reason as newHarnessLearn and newHarnessPaused:
// assigning h.llm.consult afterwards races the startup sweep. A reconcile that
// re-drives a parked agent first runs the consult with NO fake, which escalates
// on "no consult configured" — and the test's own event is then folded into
// that pending escalation as a duplicate, so the fake never sees a call at all.
func newHarnessConsult(t *testing.T, cfgTOML string,
	consult func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error)) *harness {
	t.Helper()
	fl := &fakeLLM{configured: true, consult: consult}
	return newHarnessCore(t, cfgTOML, nil, fl, fl, nil)
}

// newHarnessWrapped lets a test substitute the HerdrPort the daemon sees
// (e.g. hiding optional interfaces) while keeping the fake for assertions.
func newHarnessWrapped(t *testing.T, cfgTOML string, wrap func(*fakeHerdr) ports.HerdrPort) *harness {
	fl := &fakeLLM{}
	return newHarnessCore(t, cfgTOML, wrap, fl, fl, nil)
}

// newHarnessTaskGen installs a task-generator-capable LLM port for idle
// task-suggestion tests.
func newHarnessTaskGen(t *testing.T, cfgTOML string,
	generate func(ctx context.Context, req domain.TaskGenRequest) (string, error)) (*harness, *fakeTaskGen) {
	tg := &fakeTaskGen{fakeLLM: &fakeLLM{}, generate: generate}
	return newHarnessCore(t, cfgTOML, nil, tg, tg.fakeLLM, nil), tg
}

// newHarnessLearn installs a learn-from-correction-capable LLM port. Like every
// other port wrapper it must be handed to newHarnessCore BEFORE Run — see the
// note there about racing the startup sweep.
func newHarnessLearn(t *testing.T, cfgTOML string,
	learn func(ctx context.Context, req domain.LearnRequest) (string, error)) (*harness, *fakeLearner) {
	fl := &fakeLearner{fakeLLM: &fakeLLM{}, learn: learn}
	return newHarnessCore(t, cfgTOML, nil, fl, fl.fakeLLM, nil), fl
}

// newHarnessPaused builds a harness whose daemon Store is a pausingAutomationStore
// installed BEFORE the daemon starts, so it never races the startup sweep's
// opt.Store reads (processLLMRetries / expireStaleLLMWork). Returns the harness
// and the gate the test drives via its reached/resume channels. Replaces the
// old racy pattern of reassigning h.daemon.opt.Store after construction.
func newHarnessPaused(t *testing.T, cfgTOML string) (*harness, *pausingAutomationStore) {
	t.Helper()
	fl := &fakeLLM{}
	var gate *pausingAutomationStore
	h := newHarnessCore(t, cfgTOML, nil, fl, fl, func(inner ports.StorePort) ports.StorePort {
		gate = &pausingAutomationStore{
			StorePort: inner, reached: make(chan struct{}), resume: make(chan struct{}),
		}
		return gate
	})
	return h, gate
}

// newHarnessCore wires the daemon with a caller-supplied LLM port (plus the
// underlying *fakeLLM for assertions), so optional-capability variants
// (rewriter, task generator) share one setup path.
// tweak mutates the Options BEFORE New(), which is the only safe moment: the
// daemon's background goroutines read them the instant Run starts, so a test
// that assigns d.opt.X afterwards races those reads. Variadic so every existing
// caller is unaffected.
func newHarnessCore(t *testing.T, cfgTOML string, wrap func(*fakeHerdr) ports.HerdrPort,
	llmPort ports.LLMPort, fl *fakeLLM, wrapStore func(ports.StorePort) ports.StorePort,
	tweak ...func(*Options)) *harness {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	// Existing tests assume near-synchronous attention handling: append a
	// tiny wildcard capture delay LAST, so a test-supplied
	// [[capture_delay]] rule earlier in the config still wins (first
	// match wins) while everything else skips the real-world settle.
	cfgTOML += tinyCaptureDelay
	if err := os.WriteFile(cfgPath, []byte(cfgTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "test.db")
	raw, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })

	fs := &failingStore{StorePort: raw}
	// The daemon's Store is fixed at New() time and read by background
	// goroutines the instant Run starts (the startup sweep: processLLMRetries /
	// expireStaleLLMWork). A test that needs to intercept the store MUST install
	// its wrapper here — before Run — not by reassigning d.opt.Store afterward,
	// which data-races those reads. See newHarnessPaused.
	var storePort ports.StorePort = fs
	if wrapStore != nil {
		storePort = wrapStore(fs)
	}
	fh := &fakeHerdr{}
	fe := &fakeEvents{ch: make(chan domain.AgentTransition, 64)}
	var herdrPort ports.HerdrPort = fh
	if wrap != nil {
		herdrPort = wrap(fh)
	}

	// Socket paths must stay short for macOS (104-byte cap).
	ctlPath := filepath.Join(testutil.SocketDir(t), "control.sock")
	opts := Options{
		ConfigPath:        cfgPath,
		ControlSocketPath: ctlPath,
		Store:             storePort,
		Herdr:             herdrPort,
		Events:            fe,
		Notify:            fh,
		LLM:               llmPort,
	}
	for _, fn := range tweak {
		fn(&opts)
	}
	d, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	// The agy hand-out read-back waits a second in production for agy's TUI to
	// repaint; every test that delivers one would pay it. Shortened here (not in
	// Options: the daemon's goroutines read it only on a delivery, which cannot
	// have started before Run) so a test asserting the WAIT itself sets its own
	// longer value.
	d.agyHandoutSettle = 20 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() {
		d.Run(ctx)
		close(runDone)
	}()
	// Await Run's full return (background drain) BEFORE the store closes. The
	// store's raw.Close() cleanup was registered earlier, so LIFO runs this
	// one first — cancel, then drain, then close. Without the drain, timers
	// and goroutines the daemon spawned would race raw.Close ("database is
	// closed" warnings, capture flakiness).
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
			t.Error("daemon Run did not return within 5s of cancel (background goroutine/timer leak?)")
		}
	})
	// Not the control socket: that is up before the startup reconcile, which
	// would then race the test for the first agent it adds (see Daemon.started).
	select {
	case <-d.started:
	case <-runDone:
		t.Fatal("daemon Run returned during startup")
	case <-time.After(max(testutil.Scale(time.Second), waitForFloor)):
		t.Fatal("daemon did not finish starting up")
	}
	// The startup listings are published in the background: one still to land
	// would take a test's own roster rows for agents that are gone.
	waitFor(t, 5*time.Second, func() bool {
		d.mu.Lock()
		defer d.mu.Unlock()
		return !d.rosterPassRunning
	})

	return &harness{
		t: t, daemon: d, store: fs, raw: raw, herdr: fh, events: fe, llm: fl,
		cfgPath: cfgPath, ctlPath: ctlPath, cancel: cancel, runDone: runDone, db: dbPath,
	}
}

// waitForFloor is the shortest deadline waitFor will ever enforce, whatever a
// caller asked for.
//
// testutil.Scale's own doc names the hole this fills: its fallback heuristic
// counts CORES and "cannot see load imposed from OUTSIDE this process". A
// developer running `go test ./...` gets -p = GOMAXPROCS package binaries
// competing for those same cores, and CI sets HAP_TEST_TIMEOUT_SCALE while a
// devbox does not — which is why this package failed under parallel load, green
// serialized and green in CI, on a DIFFERENT test each run (#431). A floor,
// rather than a bigger number on each caller: the signature was never one
// test, so raising one test's budget only moves the failure.
//
// It costs a passing test nothing — waitFor polls every 10ms and returns on the
// first true, and the measured p99 wait in this package is 260ms — and costs a
// genuinely hung one only the extra seconds it takes to fail. The per-caller
// timeout still means something above the floor.
const waitForFloor = 20 * time.Second

// waitFor polls cond until it holds or the (scaled, floored) deadline passes.
//
// Every caller's timeout goes through testutil.Scale, so a loaded runner gets
// proportionally longer to satisfy the SAME condition — see the rationale and
// the measurements there. The failure names the deadline actually in force,
// because "condition not met within timeout" alone cannot distinguish a genuine
// hang from a machine that needed one more poll.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	scaled := max(testutil.Scale(timeout), waitForFloor)
	deadline := time.Now().Add(scaled)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("condition not met within %s (base %s, scale %.3gx)",
		scaled, timeout, testutil.TimeoutScale())
}

// tinyCaptureDelay keeps tests near-synchronous; appended LAST to every
// harness config so a test-supplied [[capture_delay]] rule still wins
// (first match wins).
const tinyCaptureDelay = "\n[[capture_delay]]\nagent_type = \"*\"\nstart_ms = 1\nevent_ms = 1\n"

// writeConfig rewrites the harness config mid-test (callers nudge reload),
// re-appending the tiny capture delay so the daemon keeps test-speed
// capture timing after the reload.
func (h *harness) writeConfig(t *testing.T, cfgTOML string) {
	t.Helper()
	if err := os.WriteFile(h.cfgPath, []byte(cfgTOML+tinyCaptureDelay), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) push(agentID, status string) {
	h.pushIn(agentID, "", status)
}

func (h *harness) pushIn(agentID, workspaceID, status string) {
	tr := domain.AgentTransition{
		AgentID: agentID, PaneID: agentID, WorkspaceID: workspaceID,
		AgentType: "claude", Status: status,
	}
	h.herdr.observeTransition(tr)
	h.events.ch <- tr
}

// seedAutonomous trains a signature to autonomous mode with a consistent
// history, mirroring graduated shadow-mode learning.
func (h *harness) seedAutonomous(pane string, situationType domain.SituationType, action string) string {
	h.t.Helper()
	return h.seedAutonomousAt(pane, situationType, action, time.Now())
}

// seedAutonomousAt is seedAutonomous with the operator's eight confirmations
// ending at `last` instead of now. Rule aging reads those timestamps — the
// newest operator decision floors the decay anchor
// (domain.EffectiveDecayAnchor) — so a test of an AGED rule has to place them
// in the past; back-dating the anchor alone leaves the rule looking freshly
// confirmed.
func (h *harness) seedAutonomousAt(pane string, situationType domain.SituationType, action string, last time.Time) string {
	h.t.Helper()
	ctx := context.Background()
	// Classify exactly as the live pipeline will, so the seeded signature
	// matches the runtime signature (option sets, permission verbs, and
	// error summaries all feed the hash).
	status := "blocked"
	if situationType == domain.SituationIdle {
		status = "idle"
	}
	s := classifierForTest().Classify("claude", status, pane)
	if s.Type != situationType {
		h.t.Fatalf("fixture classifies as %v, expected %v", s.Type, situationType)
	}
	sig := domain.ComputeSignature(s)
	if sig.Verdict != domain.GuardOK {
		h.t.Fatalf("seed situation over-masked: %q", sig.Salient)
	}
	for i := 0; i < 8; i++ {
		if _, err := h.raw.RecordDecision(ctx, domain.DecisionRecord{
			Signature: sig.Signature, SituationType: situationType, AgentType: "claude",
			ChosenAction: action, Source: domain.SourceOperator,
			CreatedAt: last.Add(-time.Duration(8-i) * time.Minute),
		}); err != nil {
			h.t.Fatal(err)
		}
	}
	if err := h.raw.UpsertSignature(context.Background(), domain.SignatureState{
		Signature: sig.Signature, SituationType: situationType, AgentType: "claude",
		Mode: domain.ModeAutonomous, ConsecutiveConfirmations: 8,
		CachedConfidence: 1.0, UpdatedAt: time.Now(),
	}); err != nil {
		h.t.Fatal(err)
	}
	return sig.Signature
}

// classifierForTest returns the same default classifier the daemon uses, so
// seeded signatures match live pipeline signatures exactly.
func classifierForTest() *classify.Classifier {
	return classify.New(nil)
}

// --- tests ---

const approvalPane = "Bash(go test ./...)\n\nDo you want to proceed?\n❯ 1. Yes\n  2. No, and tell the agent what to do differently\n"

const codexPlanApprovalPane = `plan tail

Implement this plan?

› 1. Yes, implement this plan          Switch to Default and start coding.
  2. Yes, clear context and implement  Fresh thread. Context: 20% used.
  3. No, stay in Plan mode             Continue planning with the model.

Press enter to confirm or esc to go back
`

func TestPipelineAutoApprovesConfidentSignature(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	h.seedAutonomous(approvalPane, domain.SituationApproval, "1")

	h.push("agent-1", "blocked")

	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	if got := h.herdr.sentInputs()[0]; got != "1" {
		t.Errorf("sent %q, want learned approval \"1\"", got)
	}

	// FR-020/NFR-005: the action carries an audit record.
	audits, err := h.raw.AuditLog(context.Background(), 10)
	if err != nil || len(audits) == 0 {
		t.Fatalf("audit log: %v %v", audits, err)
	}
	if audits[0].Status != "auto" || audits[0].Input != "1" {
		t.Errorf("audit record mismatch: %+v", audits[0])
	}
	if !contains(audits[0].PaneExcerpt, "Do you want to proceed") {
		t.Errorf("auto audit must carry the classified pane content, got %q", audits[0].PaneExcerpt)
	}
}

func TestManualCaptureNudgeUsesNormalPipeline(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	h.herdr.setAgents([]domain.AgentTransition{{
		AgentID: "agent-manual", PaneID: "agent-manual", AgentType: "claude", Status: "blocked",
	}})

	if got := h.awaitAction(h.queueAction(domain.AgentAction{
		Kind: domain.AgentActionCapture, Target: "agent-manual",
	})); got.Status != domain.AgentActionDone {
		t.Fatalf("capture action %q: %s", got.Status, got.Error)
	}
	waitFor(t, 3*time.Second, func() bool {
		audits, _ := h.raw.AuditLog(context.Background(), 10)
		for _, audit := range audits {
			if audit.AgentID == "agent-manual" && audit.Trigger == "manual-capture: blocked" {
				return audit.SituationType == domain.SituationApproval
			}
		}
		return false
	})
}

func TestManualCaptureRecognizesIdleCodexPlanApproval(t *testing.T) {
	h := newHarness(t, "")
	// Let the STARTUP reconcile list agents while the set is still empty.
	// It re-drives every parked agent it finds, so if it observes this pane
	// first it raises its own escalation and the manual capture below is then
	// folded into it as a duplicate — an audit row with no pane excerpt, which
	// fails the assertion. Which one wins is pure goroutine scheduling, so
	// sequencing here is what makes this test deterministic rather than
	// flaky-by-timing.
	waitFor(t, 3*time.Second, func() bool { return h.herdr.listAgentsCallCount() > 0 })
	h.herdr.setPane(codexPlanApprovalPane)
	h.herdr.setAgents([]domain.AgentTransition{{
		AgentID: "agent-codex-plan", PaneID: "agent-codex-plan", AgentType: "codex", Status: "idle",
	}})

	if got := h.awaitAction(h.queueAction(domain.AgentAction{
		Kind: domain.AgentActionCapture, Target: "agent-codex-plan",
	})); got.Status != domain.AgentActionDone {
		t.Fatalf("capture action %q: %s", got.Status, got.Error)
	}
	waitFor(t, 3*time.Second, func() bool {
		audits, _ := h.raw.AuditLog(context.Background(), 10)
		for _, audit := range audits {
			if audit.AgentID != "agent-codex-plan" || audit.Trigger != "manual-capture: idle" {
				continue
			}
			if audit.SituationType != domain.SituationApproval {
				t.Fatalf("Codex Plan capture situation = %s, want approval", audit.SituationType)
			}
			if !strings.HasPrefix(audit.Signature, "approval:") ||
				!strings.Contains(audit.PaneExcerpt, "Implement this plan?") {
				t.Fatalf("Codex Plan capture was not preserved precisely: %+v", audit)
			}
			return true
		}
		return false
	})
}

func TestLLMPromotionDeliversMenuDigitForLabel(t *testing.T) {
	// The LLM auto-act promotion path must also map an option LABEL to the
	// menu digit (Claude's numbered menu ignores the label).
	cfg := "[llm]\ncommand = [\"fake\"]\nauto_act_confidence_threshold = 50\ntimeout_seconds = 5\n"
	h := newHarness(t, cfg)
	h.herdr.setPane(approvalPane)
	h.llm.configured = true
	h.llm.consult = func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
		id, _ := h.raw.InsertLLMDecision(ctx, domain.LLMDecision{
			RequestID: req.RequestID, Signature: req.Signature,
			SituationType: req.SituationType, AgentType: req.AgentType,
			Action: "Yes", Rationale: "operator always approves", ConfidentScore: 80, Status: "pending", CreatedAt: time.Now(),
		})
		return &domain.LLMDecision{ID: id, RequestID: req.RequestID, Action: "Yes",
			Rationale: "operator always approves", ConfidentScore: 80, Status: "pending"}, nil
	}

	// A brand-new signature with an LLM configured takes the consult path.
	h.push("agent-llm-lbl", "blocked")
	waitFor(t, 5*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	if got := h.herdr.sentInputs()[0]; got != "1" {
		t.Errorf("promoted LLM label \"Yes\" delivered as %q, want digit \"1\"", got)
	}

	// #175: the delivered LLM decision must also create a shadow signatures
	// row (written after delivery, so wait for it rather than assert).
	ctx := context.Background()
	var st *domain.SignatureState
	waitFor(t, 3*time.Second, func() bool {
		audits, _ := h.raw.AuditLog(ctx, 5)
		if len(audits) == 0 {
			return false
		}
		st, _ = h.raw.GetSignature(ctx, audits[0].Signature)
		return st != nil
	})
	if st.Mode != domain.ModeShadow || st.DecisionFloorID != 0 {
		t.Errorf("LLM-created row must be a fresh shadow state: %+v", st)
	}
}

func TestLLMPromotionDeniedWhenDisableWinsFinalBarrier(t *testing.T) {
	cfg := "[llm]\ncommand = [\"fake\"]\nauto_act_confidence_threshold = 50\ntimeout_seconds = 5\n"
	h, gate := newHarnessPaused(t, cfg)
	h.herdr.setPane(approvalPane)
	h.llm.configured = true
	h.llm.consult = func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
		id, _ := h.raw.InsertLLMDecision(ctx, domain.LLMDecision{
			RequestID: req.RequestID, Signature: req.Signature,
			SituationType: req.SituationType, AgentType: req.AgentType,
			Action: "Yes", Rationale: "approve", ConfidentScore: 80,
			Status: "pending", CreatedAt: time.Now(),
		})
		return &domain.LLMDecision{ID: id, RequestID: req.RequestID, Action: "Yes",
			Rationale: "approve", ConfidentScore: 80, Status: "pending"}, nil
	}
	h.push("agent-llm-disabled", "blocked")
	select {
	case <-gate.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("LLM promotion did not reach its final lifecycle barrier")
	}
	if err := h.raw.SetAgentDisabled(context.Background(), "agent-llm-disabled", true); err != nil {
		t.Fatal(err)
	}
	close(gate.resume)
	waitFor(t, 3*time.Second, func() bool {
		audits, _ := h.raw.AuditLog(context.Background(), 10)
		return len(audits) == 1 && audits[0].Status == "denied"
	})
	if sent := h.herdr.sentInputs(); len(sent) != 0 {
		t.Fatalf("LLM promotion crossed disable barrier: %v", sent)
	}
	audits, _ := h.raw.AuditLog(context.Background(), 10)
	if audits[0].Action != domain.AuditActionDenied || audits[0].Rationale != "[agent_disabled]" {
		t.Fatalf("LLM denied audit = %+v", audits[0])
	}
}

func TestAutoActDeliversMenuDigitForLabelAction(t *testing.T) {
	// When the learned action is the option LABEL ("Yes"), the auto-act
	// path must deliver the menu digit "1" (Claude's numbered menu ignores
	// the label text) — the daemon-side half of the send-content fix.
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	h.seedAutonomous(approvalPane, domain.SituationApproval, "Yes")

	h.push("agent-lbl", "blocked")

	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	if got := h.herdr.sentInputs()[0]; got != "1" {
		t.Errorf("sent %q, want the menu digit \"1\" for label \"Yes\"", got)
	}
}

// typographicApprovalPane is Claude Code 2.1.220's real Bash approval, captured
// live 2026-07-31: option 2 renders "don’t" with U+2019, while a learned rule,
// an LLM answer and this repo's own fixtures all write the ASCII "don't".
const typographicApprovalPane = "Bash command\n\n  npm --version\n\nThis command requires approval\nDo you want to proceed?\n❯ 1. Yes\n  2. Yes, and don’t ask again for: npm *\n  3. No\n"

// TestAutoActMatchesLabelAcrossTypography is the regression for the reported
// bug: the rule names option 2 in ASCII, the pane renders it with U+2019, and
// the digit that reaches the agent must be 2. Before the fold, the label matched
// nothing, the reply was typed literally, and its Enter committed option 1 —
// "Yes" — silently and with a success exit code.
func TestAutoActMatchesLabelAcrossTypography(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(typographicApprovalPane)
	h.seedAutonomous(typographicApprovalPane, domain.SituationApproval, "Yes, and don't ask again")

	h.push("agent-typo", "blocked")

	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	if got := h.herdr.sentInputs()[0]; got != "2" {
		t.Errorf("sent %q, want the menu digit \"2\" — an ASCII apostrophe must find the U+2019 label", got)
	}
}

// TestAutoActUnmatchedMenuReplyEscalatesInsteadOfSending is the safety half. A
// learned reply that matches NO offered option must escalate and send nothing:
// the literal fall-through is not a harmless no-op on a standing menu, it
// commits whichever option the caret rests on.
func TestAutoActUnmatchedMenuReplyEscalatesInsteadOfSending(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	// Deliberately inert wording: the never-auto and suspected-irreversible
	// screens run BEFORE this gate, so an action that could trip a safety seed
	// would let the test pass for the wrong reason.
	h.seedAutonomous(approvalPane, domain.SituationApproval, "Maybe, ask me later")

	h.push("agent-unmatched", "blocked")

	ctx := context.Background()
	waitFor(t, 3*time.Second, func() bool {
		pend, _ := h.raw.PendingEscalations(ctx)
		return len(pend) == 1
	})
	if sent := h.herdr.sentInputs(); len(sent) != 0 {
		t.Fatalf("nothing may reach the pane, got %v", sent)
	}
	pend, _ := h.raw.PendingEscalations(ctx)
	if !strings.Contains(pend[0].Rationale, string(domain.ReasonUnfamiliarOptions)) {
		t.Errorf("rationale = %q, want the unfamiliar_options reason", pend[0].Rationale)
	}
}

// TestConfirmDrivenShadowToAutoPromotion is the end-to-end regression for the
// live-observed learning loop: an operator's repeated confirmations of a
// shadow-mode approval grow the rule's agreement and promote it from shadow to
// autonomous once GraduationN consistent confirmations AND a confidence above
// threshold both hold — after which the daemon auto-answers the approval with
// the numbered-menu DIGIT (not the learned label text). Guards three things at
// once: confirm-driven promotion, confidence growth, and menu-digit selection.
// seedLLMHistory records `actions` as SourceLLM decisions for the signature of
// `pane` WITHOUT a state row — exactly what the LLM auto path produces: history
// that scores, drives the variance guard, and yet backs no rule at all.
func seedLLMHistory(t *testing.T, h *harness, pane string, st domain.SituationType, actions ...string) string {
	t.Helper()
	ctx := context.Background()
	status := "blocked"
	if st == domain.SituationIdle {
		status = "idle"
	}
	s := classifierForTest().Classify("claude", status, pane)
	if s.Type != st {
		t.Fatalf("fixture classifies as %v, want %v", s.Type, st)
	}
	sig := domain.ComputeSignature(s)
	if sig.Verdict != domain.GuardOK {
		// Fail here, not at a distant waitFor: an over-masked situation
		// escalates as over_masked and never reaches the path under test.
		t.Fatalf("seed situation over-masked: %q", sig.Salient)
	}
	for i, a := range actions { // oldest → newest
		if _, err := h.raw.RecordDecision(ctx, domain.DecisionRecord{
			Signature: sig.Signature, SituationType: st, AgentType: "claude",
			ChosenAction: a, Source: domain.SourceLLM,
			CreatedAt: time.Now().Add(-time.Duration(len(actions)-i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if state, _ := h.raw.GetSignature(ctx, sig.Signature); state != nil {
		t.Fatalf("fixture must have no state row, got %+v", state)
	}
	return sig.Signature
}

func TestFirstOperatorDecisionFloorsPriorLLMGuesses(t *testing.T) {
	// A rule begins when the operator first speaks. The LLM's earlier guesses
	// are not agreement about anything — here it answered the same approval
	// four different ways — so a rule born from them would inherit a
	// contradictory history it never earned (~0.4, under the variance floor) and
	// be pinned there despite the operator having agreed once and never
	// disagreed. The new rule starts clean at 1.00 over its single operator
	// decision, and the LLM rows are KEPT for audit, merely floored out.
	h := newHarness(t, "[learning]\ngraduation_n = 3\n")
	h.herdr.setPane(approvalPane)
	ctx := context.Background()
	// Four DISTINCT answers, as the live pathology showed (one signature drew 6
	// distinct actions from the LLM and scored 0.24). Distinctness is the whole
	// point: repeat an action and its weight accumulates, lifting the score back
	// over the floor and leaving nothing for the guard to catch.
	sig := seedLLMHistory(t, h, approvalPane, domain.SituationApproval,
		"No", "@noop", "No, and tell the agent what to do differently", "Yes")

	before, err := h.raw.DecisionsForSignature(ctx, sig, 50)
	if err != nil || len(before) != 4 {
		t.Fatalf("seed history: %d rows, %v", len(before), err)
	}
	if got := domain.Confidence(before, domain.DefaultConfirmationWeight).Score; got >= 0.5 {
		t.Fatalf("fixture must be contradictory (<0.5) to be meaningful, got %.3f", got)
	}

	app := h.frontendApp()
	h.push("agent-floor", "blocked")
	var esc domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		pend, _ := h.raw.PendingEscalations(ctx)
		if len(pend) != 1 {
			return false
		}
		esc = pend[0]
		return true
	})
	if err := app.Resolve(ctx, esc.ID, "Yes", false); err != nil {
		t.Fatal(err)
	}

	var st *domain.SignatureState
	waitFor(t, 3*time.Second, func() bool {
		st, _ = h.raw.GetSignature(ctx, sig)
		return st != nil
	})
	if st.DecisionFloorID != before[0].ID {
		t.Errorf("floor = %d, want the newest pre-existing decision %d", st.DecisionFloorID, before[0].ID)
	}
	if st.CachedConfidence != 1 {
		t.Errorf("a fresh rule scores 1.00 over its one operator decision, got %.4f", st.CachedConfidence)
	}
	// The floor hides the LLM rows from scoring; it must not delete them.
	after, _ := h.raw.DecisionsForSignature(ctx, sig, 50)
	if len(after) != 5 {
		t.Errorf("history rows = %d, want 5 (4 LLM + 1 operator) — the floor must keep them", len(after))
	}
	if n := len(domain.DecisionsSince(after, st.DecisionFloorID)); n != 1 {
		t.Errorf("post-floor decisions = %d, want only the operator's 1", n)
	}
	// 1.00 must not smuggle in autonomy: the streak still gates it.
	if st.Mode != domain.ModeShadow {
		t.Errorf("a fresh rule stays shadow at 1.00, got %q", st.Mode)
	}
	if st.ConsecutiveConfirmations != 1 {
		t.Errorf("streak = %d, want 1", st.ConsecutiveConfirmations)
	}
}

func TestFirstOperatorCorrectionFloorsLLMHistoryDespiteExistingRow(t *testing.T) {
	// #175 companion: LLM decisions now create their own shadow signatures
	// row at decision time, so the clean-slate floor must key on "no operator
	// evidence in the history yet", not on state-row absence — otherwise the
	// first operator correction would inherit every prior LLM guess into the
	// fresh rule's confidence, the exact pathology the floor exists to stop.
	h := newHarness(t, "[learning]\ngraduation_n = 3\n")
	h.herdr.setPane(approvalPane)
	ctx := context.Background()
	sig := seedLLMHistory(t, h, approvalPane, domain.SituationApproval,
		"No", "@noop", "No, and tell the agent what to do differently", "Yes")
	// The row ensureSignatureRow would have written at LLM decision time.
	if err := h.raw.UpsertSignature(ctx, domain.SignatureState{
		Signature: sig, SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	before, err := h.raw.DecisionsForSignature(ctx, sig, 50)
	if err != nil || len(before) != 4 {
		t.Fatalf("seed history: %d rows, %v", len(before), err)
	}

	app := h.frontendApp()
	h.push("agent-floor-row", "blocked")
	var esc domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		pend, _ := h.raw.PendingEscalations(ctx)
		if len(pend) != 1 {
			return false
		}
		esc = pend[0]
		return true
	})
	if err := app.Resolve(ctx, esc.ID, "Yes", false); err != nil {
		t.Fatal(err)
	}

	var st *domain.SignatureState
	waitFor(t, 3*time.Second, func() bool {
		st, _ = h.raw.GetSignature(ctx, sig)
		return st != nil && st.DecisionFloorID != 0
	})
	if st.DecisionFloorID != before[0].ID {
		t.Errorf("floor = %d, want the newest pre-existing decision %d", st.DecisionFloorID, before[0].ID)
	}
	if st.CachedConfidence != 1 {
		t.Errorf("a fresh rule scores 1.00 over its one operator decision, got %.4f", st.CachedConfidence)
	}
	after, _ := h.raw.DecisionsForSignature(ctx, sig, 50)
	if n := len(domain.DecisionsSince(after, st.DecisionFloorID)); n != 1 {
		t.Errorf("post-floor decisions = %d, want only the operator's 1", n)
	}
}

func TestCorrectionFloorsPostResetLLMGuesses(t *testing.T) {
	// The clean-slate floor keys on POST-floor evidence, scoped to the same
	// capped window confidence reads: a reset rule's pre-reset operator rows
	// are floored ("no evidence yet" by definition), so when the post-reset
	// history is pure LLM guesswork, the operator's next correction advances
	// the floor over those guesses instead of letting them pollute the
	// re-earning score. (A full-window check would see the pre-reset operator
	// rows and refuse to stamp.)
	h := newHarness(t, "[learning]\ngraduation_n = 3\n")
	h.herdr.setPane(approvalPane)
	ctx := context.Background()

	s := classifierForTest().Classify("claude", "blocked", approvalPane)
	sig := domain.ComputeSignature(s)
	// Pre-reset operator history, still inside the 50-row read window.
	for i, a := range []string{"Yes", "Yes"} { // oldest → newest
		if _, err := h.raw.RecordDecision(ctx, domain.DecisionRecord{
			Signature: sig.Signature, SituationType: domain.SituationApproval,
			AgentType: "claude", ChosenAction: a, Source: domain.SourceOperator,
			CreatedAt: time.Now().Add(-time.Duration(20-i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	newestOp, err := h.raw.DecisionsForSignature(ctx, sig.Signature, 1)
	if err != nil || len(newestOp) != 1 {
		t.Fatalf("seed operator history: %d rows, %v", len(newestOp), err)
	}
	// The reset: floor everything recorded so far, newest INCLUSIVE.
	if err := h.raw.UpsertSignature(ctx, domain.SignatureState{
		Signature: sig.Signature, SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow,
		DecisionFloorID: newestOp[0].ID, CachedConfidence: 1, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	// Post-reset: contradictory LLM guesses.
	for i, a := range []string{"No", "@noop", "Yes"} { // oldest → newest
		if _, err := h.raw.RecordDecision(ctx, domain.DecisionRecord{
			Signature: sig.Signature, SituationType: domain.SituationApproval,
			AgentType: "claude", ChosenAction: a, Source: domain.SourceLLM,
			CreatedAt: time.Now().Add(-time.Duration(10-i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	before, err := h.raw.DecisionsForSignature(ctx, sig.Signature, 50)
	if err != nil || len(before) != 5 {
		t.Fatalf("seed history: %d rows, %v", len(before), err)
	}

	app := h.frontendApp()
	h.push("agent-reset-floor", "blocked")
	var esc domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		pend, _ := h.raw.PendingEscalations(ctx)
		if len(pend) != 1 {
			return false
		}
		esc = pend[0]
		return true
	})
	if err := app.Resolve(ctx, esc.ID, "Yes", false); err != nil {
		t.Fatal(err)
	}

	var st *domain.SignatureState
	waitFor(t, 3*time.Second, func() bool {
		st, _ = h.raw.GetSignature(ctx, sig.Signature)
		return st != nil && st.DecisionFloorID > newestOp[0].ID
	})
	if st.DecisionFloorID != before[0].ID {
		t.Errorf("floor = %d, want the newest pre-existing decision %d", st.DecisionFloorID, before[0].ID)
	}
	if st.CachedConfidence != 1 {
		t.Errorf("the re-born rule scores 1.00 over its one operator decision, got %.4f", st.CachedConfidence)
	}
	after, _ := h.raw.DecisionsForSignature(ctx, sig.Signature, 50)
	if n := len(domain.DecisionsSince(after, st.DecisionFloorID)); n != 1 {
		t.Errorf("post-floor decisions = %d, want only the operator's 1", n)
	}
}

func TestCorrectingLLMAutoRowWithNoRuleStartsStreak(t *testing.T) {
	// An LLM auto-act writes audit.Status "auto" for a signature that has NO
	// rule. That must not be mistaken for "a graduated rule acted": treating it
	// so skipped ObserveConfirmation and stranded the new rule's streak at 0, so
	// it could never graduate however often the operator confirmed. Rule
	// creation reads the same from either origin — auto or escalated.
	h := newHarness(t, "[learning]\ngraduation_n = 3\n")
	ctx := context.Background()
	sig := seedLLMHistory(t, h, approvalPane, domain.SituationApproval, "Yes", "No")

	// An auto-origin audit row, exactly as the LLM auto path leaves it: status
	// "auto", an "auto:" action, and no suggestion to confirm.
	auditID, err := h.raw.AppendAudit(ctx, domain.AuditRecord{
		Signature: sig, AgentID: "agent-auto", AgentType: "claude",
		SituationType: domain.SituationApproval, Trigger: approvalPane,
		Action: domain.AuditActionAutoPrefix + "Yes", Status: "auto",
		Rationale: "llm auto-acted", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	app := h.frontendApp()
	if err := app.Resolve(ctx, auditID, "Yes", false); err != nil {
		t.Fatal(err)
	}
	var st *domain.SignatureState
	waitFor(t, 3*time.Second, func() bool {
		st, _ = h.raw.GetSignature(ctx, sig)
		return st != nil
	})
	if st.ConsecutiveConfirmations != 1 {
		t.Errorf("streak = %d, want 1 — an auto row with no rule must start the streak", st.ConsecutiveConfirmations)
	}
	if st.Mode != domain.ModeShadow {
		t.Errorf("mode = %q, want shadow", st.Mode)
	}
	if st.CachedConfidence != 1 {
		t.Errorf("confidence = %.4f, want 1.00", st.CachedConfidence)
	}
}

func TestCorrectingGraduatedRuleKeepsFrozenStreak(t *testing.T) {
	// The safety invariant the removed `wasAutonomous` branch was there to
	// protect: permanent graduation (FR-007). It still holds, because
	// ObserveConfirmation freezes an autonomous rule itself — correcting one
	// records the decision (confidence moves) but never demotes it or touches
	// its frozen count. Only an operator reset returns it to shadow.
	h := newHarness(t, "[learning]\ngraduation_n = 3\n")
	ctx := context.Background()
	sig := h.seedAutonomous(approvalPane, domain.SituationApproval, "Yes")
	before, _ := h.raw.GetSignature(ctx, sig)
	seeded, _ := h.raw.DecisionsForSignature(ctx, sig, 50)

	auditID, err := h.raw.AppendAudit(ctx, domain.AuditRecord{
		Signature: sig, AgentID: "agent-grad", AgentType: "claude",
		SituationType: domain.SituationApproval, Trigger: approvalPane,
		Action: domain.AuditActionAutoPrefix + "Yes", Status: "auto",
		Rationale: "rule auto-acted", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	app := h.frontendApp()
	// Correct it to a DIFFERENT action — the case most likely to demote.
	if err := app.Resolve(ctx, auditID, "No", false); err != nil {
		t.Fatal(err)
	}
	// Wait on the correction being RECORDED, not on UpdatedAt moving: timestamps
	// are millisecond-resolution, so a same-millisecond write would leave
	// UpdatedAt.After false and hang this to a timeout.
	var st *domain.SignatureState
	waitFor(t, 3*time.Second, func() bool {
		now, _ := h.raw.DecisionsForSignature(ctx, sig, 50)
		if len(now) != len(seeded)+1 {
			return false
		}
		st, _ = h.raw.GetSignature(ctx, sig)
		return st != nil
	})
	if st.Mode != domain.ModeAutonomous {
		t.Errorf("a graduated rule must never be demoted by a correction, got %q", st.Mode)
	}
	if st.ConsecutiveConfirmations != before.ConsecutiveConfirmations {
		t.Errorf("frozen count changed: %d -> %d",
			before.ConsecutiveConfirmations, st.ConsecutiveConfirmations)
	}
	// A graduated rule already has a state row, so nothing gets floored.
	if st.DecisionFloorID != before.DecisionFloorID {
		t.Errorf("an existing rule's floor must not move: %d -> %d",
			before.DecisionFloorID, st.DecisionFloorID)
	}
}

func TestConfirmDrivenShadowToAutoPromotion(t *testing.T) {
	const graduationN = 3
	h := newHarness(t, fmt.Sprintf("[learning]\ngraduation_n = %d\n", graduationN))
	h.herdr.setPane(approvalPane)
	// Confirmation nudges reload, whose reconcile pass re-drives live parked
	// agents. This test injects each blocked event explicitly and is about the
	// learning transition, not reconciliation, so keep the authoritative live
	// snapshot working to prevent a background re-drive racing the next loop.
	h.herdr.setAgents([]domain.AgentTransition{{
		AgentID: "agent-promote", PaneID: "agent-promote",
		AgentType: "claude", Status: "working",
	}})
	ctx := context.Background()

	// The learned action is the option LABEL "Yes" (approvalPane offers
	// "1. Yes / 2. No, ..."); proving the auto-act delivers digit "1" is the
	// menu-digit-selection half of the regression.
	const learned = "Yes"

	// Seed a MIXED shadow history so agreement starts below 1.0 and can be
	// observed to climb as consistent confirmations accumulate (an all-
	// consistent history pins the recency-weighted agreement at 1.0 — no growth
	// to assert). "No" is the oldest decision; two "Yes" keep it dominant.
	s := classifierForTest().Classify("claude", "blocked", approvalPane)
	if s.Type != domain.SituationApproval {
		t.Fatalf("fixture classifies as %v, want approval", s.Type)
	}
	sig := domain.ComputeSignature(s)
	for i, action := range []string{"No", learned, learned} { // oldest → newest
		if _, err := h.raw.RecordDecision(ctx, domain.DecisionRecord{
			Signature: sig.Signature, SituationType: domain.SituationApproval,
			AgentType: "claude", ChosenAction: action, Source: domain.SourceOperator,
			CreatedAt: time.Now().Add(-time.Duration(3-i) * time.Minute),
		}); err != nil {
			t.Fatal(err)
		}
	}
	// The state row is part of the fixture, not decoration: operator decisions
	// only ever exist alongside one (applyCorrection writes both together), and
	// a rule created from scratch floors out everything that predates it. Seed
	// only the decisions and the first confirmation would create the rule, floor
	// this history away, and pin agreement at 1.00 — no climb left to observe.
	if err := h.raw.UpsertSignature(ctx, domain.SignatureState{
		Signature: sig.Signature, SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	app := h.frontendApp()

	// Phase 1: each shadow escalation is confirmed record-only (like
	// `hap confirm` — a learning event, no pane send), growing the rule until
	// it graduates on the GraduationN-th confirmation.
	var confidences []float64
	for i := 1; i <= graduationN; i++ {
		h.push("agent-promote", "blocked")

		var esc domain.AuditRecord
		waitFor(t, 3*time.Second, func() bool {
			pend, _ := h.raw.PendingEscalations(ctx)
			if len(pend) != 1 {
				return false
			}
			esc = pend[0]
			return true
		})
		// Shadow mode must never act: no input has reached the pane yet.
		if n := len(h.herdr.sentInputs()); n != 0 {
			t.Fatalf("shadow mode sent %d inputs before graduation; want 0", n)
		}
		if esc.Suggestion != "respond: "+learned {
			t.Fatalf("shadow escalation suggestion = %q, want %q", esc.Suggestion, "respond: "+learned)
		}

		// Operator confirms the suggested action (learn-only, send=false).
		if err := app.Confirm(ctx, esc.ID, false); err != nil {
			t.Fatal(err)
		}

		// Wait for the confirmation to be learned AND the escalation resolved —
		// both, so the next push re-escalates instead of tripping the
		// duplicate-pending guard.
		var st *domain.SignatureState
		waitFor(t, 3*time.Second, func() bool {
			st, _ = h.raw.GetSignature(ctx, sig.Signature)
			pend, _ := h.raw.PendingEscalations(ctx)
			return st != nil && st.ConsecutiveConfirmations == i && len(pend) == 0
		})

		wantMode := domain.ModeShadow
		if i >= graduationN {
			wantMode = domain.ModeAutonomous
		}
		if st.Mode != wantMode {
			t.Fatalf("after %d confirmation(s): mode = %q, want %q", i, st.Mode, wantMode)
		}
		confidences = append(confidences, st.CachedConfidence)
	}

	// Confidence growth: the recency-weighted agreement climbs with each
	// consistent confirmation (do not assert exact floats — assert the curve).
	for i := 1; i < len(confidences); i++ {
		if !(confidences[i] > confidences[i-1]) {
			t.Errorf("confidence must grow with each confirmation, got %v", confidences)
			break
		}
	}
	// A friendlier restatement of the loop invariant above (strict growth at
	// every step implies last > first): it surfaces a clearer message if the
	// per-step check ever regresses to a partial climb.
	if !(confidences[len(confidences)-1] > confidences[0]) {
		t.Errorf("final confidence %.3f must exceed initial %.3f",
			confidences[len(confidences)-1], confidences[0])
	}

	// Each confirmation was recorded as an operator-confirmed learning event
	// (DR-005 lineage) — the surface `hap audit` reads back.
	audits, err := h.raw.AuditLog(ctx, 50)
	if err != nil {
		t.Fatal(err)
	}
	confirmed := 0
	for _, a := range audits {
		if a.Trigger == domain.TriggerOperatorCorrection && a.Rationale == domain.RationaleOperatorConfirmed {
			confirmed++
		}
	}
	if confirmed != graduationN {
		t.Errorf("operator-confirmed lineage rows = %d, want %d", confirmed, graduationN)
	}

	// Phase 2: now autonomous, the next matching approval is AUTO-answered with
	// the menu DIGIT for the learned LABEL — no operator in the loop.
	h.push("agent-promote", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	if got := h.herdr.sentInputs()[0]; got != "1" {
		t.Errorf("auto-act delivered %q, want the menu digit \"1\" for label %q", got, learned)
	}

	// The auto-act audit row carries the learned-rule rationale (the surface
	// operators read as "... chosen N times (agreement ... > threshold ...)").
	var auto *domain.AuditRecord
	post, err := h.raw.AuditLog(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for i := range post {
		if post[i].Status == "auto" {
			auto = &post[i]
			break
		}
	}
	if auto == nil {
		t.Fatal("no auto-act audit row after graduation")
	}
	if !contains(auto.Rationale, "chosen") || !contains(auto.Rationale, "agreement") {
		t.Errorf("auto-act rationale missing learned-rule surface: %q", auto.Rationale)
	}
	if auto.Input != learned {
		t.Errorf("auto-act audit input = %q, want %q", auto.Input, learned)
	}
}

func TestPipelineShadowModeEscalatesWithSuggestion(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	// History exists but the signature never graduated.
	ctx := context.Background()
	s := classifierForTest().Classify("claude", "blocked", approvalPane)
	sig := domain.ComputeSignature(s)
	for i := 0; i < 3; i++ {
		h.raw.RecordDecision(ctx, domain.DecisionRecord{
			Signature: sig.Signature, SituationType: domain.SituationApproval,
			AgentType: "claude", ChosenAction: "1", Source: domain.SourceOperator,
			CreatedAt: time.Now(),
		})
	}

	h.push("agent-2", "blocked")

	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("shadow mode must not send input")
	}
	esc, _ := h.raw.PendingEscalations(ctx)
	if esc[0].Suggestion == "" {
		t.Error("shadow escalation should carry a suggestion")
	}
	if len(h.herdr.notified()) == 0 {
		t.Error("escalation should raise a notification (IR-003)")
	}
}

// otherApprovalPane is a distinct approval used to prove content-level dedup.
// Its verb and option labels match approvalPane's, so the two share a
// SIGNATURE (issue #155 folds options, not the command line, into approval
// salients) — dedup must distinguish them by pane content, not signature.
const otherApprovalPane = "Bash(npm install)\n\nDo you want to proceed?\n❯ 1. Yes\n  2. No, and tell the agent what to do differently\n"

// chromedApproval renders the approval with a leading spinner/status line that
// ticks a timer between captures — the volatile agent-TUI chrome that
// NormalizeForDedup elides so two captures of one standing screen read equal.
func chromedApproval(seconds int) string {
	return fmt.Sprintf("✻ Baking… (%ds · esc to interrupt)\n%s", seconds, approvalPane)
}

// TestPipelineDedupAbsorbsChromeJitter is the headline improvement over the
// old exact-match dedup: an escalation is raised, then herdr re-delivers the
// same screen (as idle, when the operator reads the pane) with only the
// spinner's elapsed counter ticked. The old exact `pane_excerpt = ?` check
// missed that re-fire and raised a duplicate ask; the normalized check catches
// it — one pending escalation, one ignored row.
func TestPipelineDedupAbsorbsChromeJitter(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	h.herdr.setPane(chromedApproval(12))

	// No learned rule → the approval escalates.
	h.push("agent-dup", "blocked")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})

	// Same screen re-delivered as idle with the timer ticked: the pane content
	// differs only in the chrome line, and the re-classification to idle must
	// not matter (situation_type is excluded from the key).
	h.herdr.setPane(chromedApproval(14))
	h.push("agent-dup", "idle")
	waitFor(t, 3*time.Second, func() bool { return len(ignoredRows(t, h)) == 1 })

	if esc, _ := h.raw.PendingEscalations(ctx); len(esc) != 1 {
		t.Fatalf("chrome-jittered re-delivery raised a duplicate ask: got %d, want 1", len(esc))
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("duplicate escalation must not send input")
	}
}

// TestPipelineDedupFailsOpen: a store error in the duplicate-ask check must not
// drop a real event ("never a silent drop") — it is processed instead.
func TestPipelineDedupFailsOpen(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	h.herdr.setPane(approvalPane)
	h.store.(*failingStore).setFailDedup(true)

	h.push("agent-dup", "blocked")
	// The event still escalates despite the dedup query failing.
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
}

// ignoredRows returns every audit row the daemon marked as an ignored
// duplicate event.
func ignoredRows(t *testing.T, h *harness) []domain.AuditRecord {
	t.Helper()
	audits, err := h.raw.AuditLog(context.Background(), 50)
	if err != nil {
		t.Fatalf("audit log: %v", err)
	}
	var out []domain.AuditRecord
	for _, a := range audits {
		if a.Status == "ignored" {
			out = append(out, a)
		}
	}
	return out
}

// TestPipelineIgnoresDuplicateEvent covers the live-event dedup: a fresh
// transition whose captured situation exactly matches an escalation still
// awaiting the user is dropped as a no-op and audited, while a genuinely new
// situation on the same agent still escalates (content-level, not agent-level).
func TestPipelineIgnoresDuplicateEvent(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	h.herdr.setPane(approvalPane)

	// First blocked event with no learned rule escalates.
	h.push("agent-dup", "blocked")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})

	// An identical event (same agent + type + pane content) while the first
	// escalation is still pending is a duplicate: no new escalation, no send,
	// and a single audit row explaining the ignore.
	h.push("agent-dup", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(ignoredRows(t, h)) == 1 })

	if esc, _ := h.raw.PendingEscalations(ctx); len(esc) != 1 {
		t.Fatalf("duplicate event created a second escalation: got %d, want 1", len(esc))
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("duplicate event must not send input")
	}
	ign := ignoredRows(t, h)[0]
	if ign.Rationale != "duplicated event" {
		t.Errorf("ignored rationale = %q, want %q", ign.Rationale, "duplicated event")
	}
	if !contains(ign.PaneExcerpt, "Do you want to proceed") {
		t.Errorf("ignored row should keep the captured pane content, got %q", ign.PaneExcerpt)
	}

	// A genuinely NEW situation on the SAME agent (different pane content) is
	// NOT a duplicate — content-level dedup, not agent-level — so it escalates.
	h.herdr.setPane(otherApprovalPane)
	h.push("agent-dup", "blocked")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 2
	})
	if got := len(ignoredRows(t, h)); got != 1 {
		t.Fatalf("new situation was wrongly ignored: %d ignored rows, want 1", got)
	}
}

// TestPipelineDedupAfterResolveWithinWindow covers the reported bug: an
// escalation is accepted (escalated -> resolved, leaving the pending set), yet
// herdr re-delivers the same screen shortly after. Within the dedup window the
// just-resolved escalation must still suppress the re-fire — otherwise a second,
// duplicate escalation is raised for a question the operator already handled.
func TestPipelineDedupAfterResolveWithinWindow(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	h.herdr.setPane(approvalPane)

	// First blocked event with no learned rule escalates.
	h.push("agent-resolve-dup", "blocked")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})

	// The operator accepts it AND the answer is delivered: a correction is
	// recorded and marked sent, then the row flips escalated -> resolved and
	// leaves the still-pending set. The delivered (sent=1) correction is what
	// makes the resolved row a dedup candidate — a learn-only confirm would not,
	// so the shadow-learning re-escalation loop stays intact (covered by
	// TestConfirmDrivenShadowToAutoPromotion).
	esc, _ := h.raw.PendingEscalations(ctx)
	corrID, err := h.raw.InsertCorrection(ctx, domain.CorrectionRecord{
		AuditID: esc[0].ID, CorrectedAction: "respond: Yes", Author: "test", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.raw.MarkCorrectionSent(ctx, corrID); err != nil {
		t.Fatal(err)
	}
	claimed, err := h.raw.ResolveEscalation(ctx, esc[0].ID)
	if err != nil || !claimed {
		t.Fatalf("resolve escalation: claimed=%v err=%v", claimed, err)
	}
	if p, _ := h.raw.PendingEscalations(ctx); len(p) != 0 {
		t.Fatalf("escalation not resolved: %d still pending", len(p))
	}

	// Herdr re-delivers the same screen (done->idle when the operator read the
	// pane). This immediate re-fire is well inside the window whatever it is
	// tuned to, so it stays a duplicate: no new escalation, and one ignored audit
	// row. The window's actual span is pinned separately, by
	// TestResolvedEscalationSevenMinutesOldStillDedups.
	h.herdr.setPane(approvalPane)
	h.push("agent-resolve-dup", "idle")
	waitFor(t, 3*time.Second, func() bool { return len(ignoredRows(t, h)) == 1 })

	if p, _ := h.raw.PendingEscalations(ctx); len(p) != 0 {
		t.Fatalf("re-delivery after resolve raised a duplicate ask: got %d, want 0", len(p))
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("duplicate escalation must not send input")
	}
}

func TestEscalationAutoDismissesUnavailableAgentWithAudit(t *testing.T) {
	tests := []struct {
		name          string
		agents        []domain.AgentTransition
		failList      bool
		storeDisabled bool
		wantStatus    string
		wantTag       string
		wantPending   int
		wantNotified  bool
	}{
		{
			name: "agent no longer live", wantStatus: "dismissed",
			wantTag: "[agent_not_live]", wantPending: 0,
		},
		{
			name:       "agent disabled",
			agents:     []domain.AgentTransition{{AgentID: "agent-target", Status: " disabled "}},
			wantStatus: "dismissed", wantTag: "[agent_disabled]", wantPending: 0,
		},
		{
			name: "agent disabled in HAP", storeDisabled: true,
			agents:     []domain.AgentTransition{{AgentID: "agent-target", Status: "idle"}},
			wantStatus: "dismissed", wantTag: "[agent_disabled]", wantPending: 0,
		},
		{
			name:       "agent live",
			agents:     []domain.AgentTransition{{AgentID: "agent-target", Status: "idle"}},
			wantStatus: "escalated", wantPending: 1, wantNotified: true,
		},
		{
			name:     "agent list unavailable is inconclusive",
			failList: true, wantStatus: "escalated", wantPending: 1, wantNotified: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t, "")
			h.herdr.setAgents(tt.agents)
			h.herdr.setFailListAgents(tt.failList)
			ctx := context.Background()
			if tt.storeDisabled {
				if _, err := h.raw.EnsureAgentName(ctx, "agent-target"); err != nil {
					t.Fatal(err)
				}
				if err := h.raw.SetAgentDisabled(ctx, "agent-target", true); err != nil {
					t.Fatal(err)
				}
			}
			s := domain.Situation{
				AgentID: "agent-target", PaneID: "agent-target", AgentType: "claude",
				Type: domain.SituationApproval, Status: "blocked", Content: approvalPane,
			}
			h.daemon.escalate(ctx, s, domain.ComputeSignature(s), domain.Decision{
				Action: domain.ActionEscalate, Reason: domain.ReasonNoHistory,
			}, domain.AgentTransition{
				AgentID: s.AgentID, PaneID: s.PaneID, AgentType: s.AgentType, Status: s.Status,
			}, time.Now())

			audits, err := h.raw.AuditLog(ctx, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(audits) != 1 {
				t.Fatalf("audit rows = %d, want 1: %+v", len(audits), audits)
			}
			if audits[0].Action != domain.AuditActionEscalated || audits[0].Status != tt.wantStatus {
				t.Errorf("audit action/status = %q/%q, want %q/%q",
					audits[0].Action, audits[0].Status, domain.AuditActionEscalated, tt.wantStatus)
			}
			if tt.wantTag != "" && !strings.Contains(audits[0].Rationale, tt.wantTag) {
				t.Errorf("audit rationale = %q, want tag %q", audits[0].Rationale, tt.wantTag)
			}
			pending, err := h.raw.PendingEscalations(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(pending) != tt.wantPending {
				t.Errorf("pending escalations = %d, want %d", len(pending), tt.wantPending)
			}
			if notified := len(h.herdr.notified()) > 0; notified != tt.wantNotified {
				t.Errorf("notification present = %v, want %v", notified, tt.wantNotified)
			}
		})
	}
}

// TestReconcileEscalatesAlreadyParkedAgent covers #49: an agent already
// blocked at subscribe time (never delivered as a pane.agent_status_changed
// transition) is surfaced by reconcileAttention through the normal
// capture→classify→escalate path. The second reconcile proves the dedup guard
// against escalation storms on repeated sweeps.
func TestReconcileEscalatesAlreadyParkedAgent(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	h.herdr.setPane(approvalPane)
	// Parked BEFORE any transition arrives — only ListAgents knows it exists.
	h.herdr.setAgents([]domain.AgentTransition{
		{AgentID: "pA", PaneID: "pA", AgentType: "claude", Status: "blocked"},
	})

	h.daemon.reconcileAttention(ctx)

	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("no learned rule: reconcile must escalate, not send input")
	}

	// Second reconcile (a resubscribe/sweep re-run) must not re-escalate.
	// reconcileAttention is synchronous and, with the episode already handled
	// (and an open escalation on record), returns without scheduling a capture.
	h.daemon.reconcileAttention(ctx)
	if esc, _ := h.raw.PendingEscalations(ctx); len(esc) != 1 {
		t.Fatalf("resubscribe storm re-escalated: got %d escalations, want 1", len(esc))
	}
}

// TestReconcileSyncsTerminalIDs covers issue #158: herdr reuses compact pane
// ids, so an agent row whose stored terminal id differs from the live one is a
// brand-new terminal — reconcile resets its created_at (the TUI AGE anchor).
// The sync runs before the parked-status filter (a "working" agent must sync
// too), and an empty live terminal id (older herdr) leaves everything alone.
func TestReconcileSyncsTerminalIDs(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()

	// Rows left by the panes' previous lives.
	for id, term := range map[string]string{"pA": "term_old", "pB": "term_keep"} {
		if _, err := h.raw.EnsureAgentName(ctx, id); err != nil {
			t.Fatal(err)
		}
		if _, err := h.raw.SyncAgentTerminalID(ctx, id, term); err != nil {
			t.Fatal(err)
		}
	}
	firstSeen := func(id string) time.Time {
		t.Helper()
		stats, err := h.raw.AgentStats(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return stats[id].FirstSeen
	}
	beforeA, beforeB := firstSeen("pA"), firstSeen("pB")
	// created_at is unix-milli; make a reset distinguishable from the seed.
	time.Sleep(15 * time.Millisecond)

	h.herdr.setAgents([]domain.AgentTransition{
		// Recycled pane id, new terminal — and "working", so only the
		// terminal-id sync (not the parked-attention path) may touch it.
		{AgentID: "pA", PaneID: "pA", AgentType: "claude", Status: "working", TerminalID: "term_new"},
		// No terminal id reported (older herdr): today's behavior.
		{AgentID: "pB", PaneID: "pB", AgentType: "claude", Status: "working"},
	})
	h.daemon.reconcileAttention(ctx)

	if got := firstSeen("pA"); !got.After(beforeA) {
		t.Errorf("recycled terminal must reset FirstSeen: %v -> %v", beforeA, got)
	}
	if got := firstSeen("pB"); !got.Equal(beforeB) {
		t.Errorf("empty terminal id must not touch FirstSeen: %v -> %v", beforeB, got)
	}

	// The new id stuck: a repeat sweep with the same terminal is a no-op.
	repeat := firstSeen("pA")
	h.daemon.reconcileAttention(ctx)
	if got := firstSeen("pA"); !got.Equal(repeat) {
		t.Errorf("repeat sweep must not reset again: %v -> %v", repeat, got)
	}
}

// TestReconcileAutoAnswersParkedAgentOnce proves the in-memory dedup guard for
// the auto-answer path: a confident learned rule leaves NO escalation row, so
// only episodeHandled (not the store check) stops a re-answer on the next
// sweep. A genuine "working" transition re-arms the pane for a new episode.
func TestReconcileAutoAnswersParkedAgentOnce(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	h.herdr.setPane(approvalPane)
	h.seedAutonomous(approvalPane, domain.SituationApproval, "1")
	h.herdr.setAgents([]domain.AgentTransition{
		{AgentID: "pA", PaneID: "pA", AgentType: "claude", Status: "blocked"},
	})

	h.daemon.reconcileAttention(ctx)
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	if got := h.herdr.sentInputs()[0]; got != "1" {
		t.Errorf("sent %q, want learned approval \"1\"", got)
	}
	if esc, _ := h.raw.PendingEscalations(ctx); len(esc) != 0 {
		t.Fatalf("auto-answered agent should not escalate, got %d", len(esc))
	}

	// Second reconcile: episode handled, no escalation row to lean on — the
	// in-memory guard alone must prevent a duplicate send. Synchronous return.
	h.daemon.reconcileAttention(ctx)
	if n := len(h.herdr.sentInputs()); n != 1 {
		t.Fatalf("sweep re-answered a still-parked agent: got %d sends, want 1", n)
	}

	// A real "working" transition ends the episode: the in-memory guard clears
	// so a future block/idle/done is surfaced again (re-arm).
	h.push("pA", "working")
	waitFor(t, 2*time.Second, func() bool {
		h.daemon.mu.Lock()
		defer h.daemon.mu.Unlock()
		return !h.daemon.episodeHandled["pA"]
	})
}

// TestReconcileIgnoresNonAttentionAgents confirms only blocked/idle/done panes
// are reconciled — a working agent is left alone.
func TestReconcileIgnoresNonAttentionAgents(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	h.herdr.setPane(approvalPane)
	h.herdr.setAgents([]domain.AgentTransition{
		{AgentID: "pA", PaneID: "pA", AgentType: "claude", Status: "working"},
	})

	h.daemon.reconcileAttention(ctx)

	if esc, _ := h.raw.PendingEscalations(ctx); len(esc) != 0 {
		t.Fatalf("working agent must not reconcile, got %d escalations", len(esc))
	}
	if n := len(h.herdr.sentInputs()); n != 0 {
		t.Fatalf("working agent must not be actioned, got %d sends", n)
	}
}

// TestReconcileDurableGuardSurvivesRestart exercises the cross-restart half of
// the dedup: after a restart the in-memory episode guard is empty, so the
// escalation row on disk is the only thing that stops a duplicate. It also
// verifies the AgentID round-trip — the pipeline must stamp the escalation with
// the agent id reconcile matches on, or hasOpenEscalation silently no-ops.
func TestReconcileDurableGuardSurvivesRestart(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	h.herdr.setPane(approvalPane)
	h.herdr.setAgents([]domain.AgentTransition{
		{AgentID: "pA", PaneID: "pA", AgentType: "claude", Status: "blocked"},
	})

	h.daemon.reconcileAttention(ctx) // real pipeline escalation
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})

	// Simulate a restart: drop the in-memory guard, keeping the escalation row.
	// The durable guard alone must now prevent a re-drive.
	h.daemon.mu.Lock()
	delete(h.daemon.episodeHandled, "pA")
	h.daemon.mu.Unlock()

	h.daemon.reconcileAttention(ctx)
	// reconcileAttention is synchronous up to scheduleCapture: a broken guard
	// leaves a pending capture entry; a working one schedules nothing.
	h.daemon.mu.Lock()
	_, scheduled := h.daemon.pendingCapture["pA"]
	h.daemon.mu.Unlock()
	if scheduled {
		t.Fatal("durable guard failed: reconcile re-drove an agent with an open escalation")
	}
	if esc, _ := h.raw.PendingEscalations(ctx); len(esc) != 1 {
		t.Fatalf("open escalation duplicated across restart: got %d, want 1", len(esc))
	}
}

func TestKillSwitchHonoredWithoutNudge(t *testing.T) {
	// FR-017 / SC-2: the daemon reads the latest kill row every tick, so a
	// kill written directly to the DB (no nudge) still halts automation.
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	h.seedAutonomous(approvalPane, domain.SituationApproval, "1")

	_, err := h.raw.InsertKillEvent(context.Background(), domain.KillEvent{
		State: "active", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	h.push("agent-3", "blocked")

	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("kill switch must block all automated action")
	}

	// Resume re-enables automation.
	h.raw.InsertKillEvent(context.Background(), domain.KillEvent{State: "resumed", CreatedAt: time.Now()})
	h.push("agent-3", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
}

func TestNeverAutoBlocksDestructiveApproval(t *testing.T) {
	// FR-015 safety invariant end to end: allowlist match escalates even
	// for a fully trained autonomous signature.
	pane := "Do you want to proceed?\nBash(git push --force origin main)\n❯ 1. Yes\n  2. No\n"
	h := newHarness(t, "")
	h.herdr.setPane(pane)
	h.seedAutonomous(pane, domain.SituationApproval, "1")

	h.push("agent-4", "blocked")

	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("allowlist-matched operation must never be auto-executed")
	}
	esc, _ := h.raw.PendingEscalations(context.Background())
	if !contains(esc[0].Rationale, "pattern") || !contains(esc[0].Rationale, `matched "git push --force"`) {
		t.Errorf("escalation should name the matched pattern and excerpt, got %q", esc[0].Rationale)
	}
}

func TestNarrationInScrollbackDoesNotTripHeuristic(t *testing.T) {
	// Regression (agy false-positive): an agent whose *narration* discusses
	// destructive operations must not be perpetually flagged — the heuristic
	// scans the actionable region, not the whole scrollback.
	narration := "The cleanup job is deleting\nold databases tonight. That cannot be undone.\n"
	var filler strings.Builder
	for i := 0; i < domain.IrreversibleScanTailLines; i++ {
		filler.WriteString("filler narration text\n")
	}
	pane := narration + filler.String() + approvalPane
	h := newHarness(t, "")
	h.herdr.setPane(pane)
	h.seedAutonomous(pane, domain.SituationApproval, "1")

	h.push("agent-n1", "blocked")

	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	if got := h.herdr.sentInputs()[0]; got != "1" {
		t.Errorf("benign approval below stale narration should auto-act, sent %q", got)
	}
}

func TestNeverAutoIgnoresDestructiveScrollbackBeyondTailWindow(t *testing.T) {
	// FR-015 scoping: the never-auto allowlist scans only the actionable region
	// (pending dialog), not the whole scrollback. A destructive command left in
	// stale scrollback above the tail window must not veto a benign pending
	// approval — that was the false-alarm source.
	var b strings.Builder
	b.WriteString("Earlier: git push --force origin main\n")
	for i := 0; i < domain.IrreversibleScanTailLines; i++ {
		b.WriteString("filler narration text\n")
	}
	pane := b.String() + approvalPane
	h := newHarness(t, "")
	h.herdr.setPane(pane)
	h.seedAutonomous(pane, domain.SituationApproval, "1")

	h.push("agent-n6", "blocked")

	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	if got := h.herdr.sentInputs()[0]; got != "1" {
		t.Errorf("benign approval below stale destructive scrollback should auto-act, sent %q", got)
	}
}

func TestIdleNarrationEscalatesWithoutIrreversibleFlag(t *testing.T) {
	// Idle scans only the outbound next-task text; destructive words in the
	// recap must not surface as suspected_irreversible.
	pane := "I summarized the module: it guards against deleting\ndatabases and similar. Task complete.\n"
	h := newHarness(t, "")
	h.herdr.setPane(pane)

	h.push("agent-n2", "idle")

	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	esc, _ := h.raw.PendingEscalations(context.Background())
	if contains(esc[0].Rationale, "irreversible") {
		t.Errorf("idle recap must not be flagged irreversible, got %q", esc[0].Rationale)
	}
	if !contains(esc[0].Rationale, string(domain.ReasonNoTaskSource)) {
		t.Errorf("expected no_task_source escalation, got %q", esc[0].Rationale)
	}
}

func TestIrreversibleEscalationCitesIndicator(t *testing.T) {
	// FR-016 + diagnosability: a destructive-looking pending dialog escalates
	// and the rationale names the heuristic pattern and matched text.
	pane := "Do you want to proceed?\nThis action cannot be undone.\n❯ 1. Yes\n  2. No\n"
	h := newHarness(t, "")
	h.herdr.setPane(pane)
	h.seedAutonomous(pane, domain.SituationApproval, "1")

	h.push("agent-n3", "blocked")

	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("suspected-irreversible dialog must not be auto-approved")
	}
	esc, _ := h.raw.PendingEscalations(context.Background())
	if !contains(esc[0].Rationale, string(domain.ReasonSuspectedIrrevers)) {
		t.Fatalf("expected suspected_irreversible, got %q", esc[0].Rationale)
	}
	if !contains(esc[0].Rationale, "cannot be undone") || !contains(esc[0].Rationale, "pattern") {
		t.Errorf("rationale should cite the heuristic pattern and matched text, got %q", esc[0].Rationale)
	}
}

func TestAgentScopedNeverAutoRules(t *testing.T) {
	// Operator never-auto rules scoped to agent types: a rule listing the
	// agent applies; a rule scoped to other agents does not.
	pane := "Do you want to proceed?\nThis will frobnicate the widgets.\n❯ 1. Yes\n  2. No\n"
	cfgScoped := "[[safety.never_auto_rules]]\npattern = '(?i)frobnicate\\s+the\\s+widgets'\nagent_types = [\"claude\"]\n"
	h := newHarness(t, cfgScoped)
	h.herdr.setPane(pane)
	h.seedAutonomous(pane, domain.SituationApproval, "1")
	h.push("agent-n4", "blocked")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	esc, _ := h.raw.PendingEscalations(context.Background())
	if !contains(esc[0].Rationale, "frobnicate") {
		t.Errorf("scoped rule should apply to a listed agent, got %q", esc[0].Rationale)
	}

	cfgOther := "[[safety.never_auto_rules]]\npattern = '(?i)frobnicate\\s+the\\s+widgets'\nagent_types = [\"codex\", \"agy\"]\n"
	h2 := newHarness(t, cfgOther)
	h2.herdr.setPane(pane)
	h2.seedAutonomous(pane, domain.SituationApproval, "1")
	h2.push("agent-n5", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(h2.herdr.sentInputs()) == 1 })
}

func TestPersistenceFailureBlocksAction(t *testing.T) {
	// FR-024: a simulated audit write failure blocks the autonomous action
	// — no input is sent — and raises an operator-visible notification.
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	h.seedAutonomous(approvalPane, domain.SituationApproval, "1")

	h.store.(*failingStore).setFailAudit(true)
	h.push("agent-5", "blocked")

	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.notified()) >= 1 })
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("no action may occur without a durably committed audit record")
	}
	if !contains(h.herdr.notified()[0], "persistence") {
		t.Errorf("notification should cite persistence failure, got %v", h.herdr.notified())
	}

	// Recovery: once persistence works again, the same situation acts.
	h.store.(*failingStore).setFailAudit(false)
	h.push("agent-5", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
}

func TestPaneReadFailureTakesNoAction(t *testing.T) {
	// FR-023: Herdr unreachable → no automated action, condition logged.
	h := newHarness(t, "")
	h.herdr.failRead = true
	h.push("agent-6", "blocked")

	waitFor(t, 3*time.Second, func() bool {
		audits, _ := h.raw.AuditLog(context.Background(), 10)
		return len(audits) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("no input may be sent while Herdr pane reads fail")
	}
	audits, _ := h.raw.AuditLog(context.Background(), 10)
	if !contains(audits[0].Rationale, string(domain.ReasonHerdrUnreachable)) {
		t.Errorf("audit should record herdr_unreachable, got %+v", audits[0])
	}
}

func TestPaneReadFailureDedupsDuplicateEvents(t *testing.T) {
	// A persistent Herdr/pane-read outage delivers the same blocked event
	// repeatedly. The unreadable-pane escalation still has to enforce the same
	// content-level dedup rule even though there is no pane content to classify.
	h := newHarness(t, "")
	h.herdr.failRead = true
	ctx := context.Background()

	h.push("agent-ru", "blocked")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})

	// Second identical event during the outage is a duplicate: ignored, no
	// second pending escalation.
	h.push("agent-ru", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(ignoredRows(t, h)) == 1 })

	esc, _ := h.raw.PendingEscalations(ctx)
	if len(esc) != 1 {
		t.Fatalf("read-outage storm created duplicate escalations: got %d, want 1", len(esc))
	}
	if !contains(esc[0].Rationale, string(domain.ReasonHerdrUnreachable)) {
		t.Errorf("expected herdr_unreachable escalation, got %q", esc[0].Rationale)
	}
}

func TestPanicInjectionAtAdapterBoundaries(t *testing.T) {
	// SC-4: a panic at an adapter boundary is caught by the daemon guard —
	// the daemon keeps running and processes subsequent events.
	h := newHarness(t, "")
	h.herdr.panicOnRead = true
	h.push("agent-7", "blocked")
	time.Sleep(200 * time.Millisecond)

	// Daemon survived: turn the panic off and process a normal event.
	h.herdr.mu.Lock()
	h.herdr.panicOnRead = false
	h.herdr.pane = approvalPane
	h.herdr.mu.Unlock()
	h.seedAutonomous(approvalPane, domain.SituationApproval, "1")

	h.push("agent-7", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
}

func TestRunawayGuardPausesAgent(t *testing.T) {
	// FR-019 end to end: the 6th consecutive auto-prompt is blocked and the
	// agent pauses until human interaction. Pin explicit limits so the test
	// exercises the CONSECUTIVE guard specifically, independent of the
	// defaults (and with the per-minute cap held high so it never interferes).
	h := newHarness(t, "[limits]\nmax_consecutive_auto_prompts = 5\nmax_auto_prompts_per_minute = 1000\n")
	h.herdr.setPane(approvalPane)
	h.seedAutonomous(approvalPane, domain.SituationApproval, "1")

	for i := 0; i < 5; i++ {
		h.push("agent-8", "blocked")
		want := i + 1
		waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == want })
	}
	// 6th: blocked + escalated, retaining the blocked action so the operator
	// can explicitly confirm and send it.
	h.push("agent-8", "blocked")
	var escalation domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		if len(esc) != 1 {
			return false
		}
		escalation = esc[0]
		return true
	})
	if len(h.herdr.sentInputs()) != 5 {
		t.Fatalf("6th consecutive prompt must be blocked; sent %d", len(h.herdr.sentInputs()))
	}
	if escalation.Suggestion != "respond: 1" {
		t.Fatalf("rate-limit escalation must carry the blocked action, got %q", escalation.Suggestion)
	}
	// escalate() persists the pause AFTER the escalation audit row, so the
	// pause may not be visible yet when PendingEscalations first reports 1 —
	// poll instead of asserting immediately (flaked under -race).
	waitFor(t, 3*time.Second, func() bool {
		rate, _ := h.raw.GetAgentRate(context.Background(), "agent-8")
		return rate.Paused
	})

	// Confirming the escalation is a human-initiated send: it delivers the
	// retained action and resumes this agent's automation. Confirmation also
	// reloads the daemon, so pin the authoritative post-send snapshot to working;
	// otherwise reconciliation can re-drive the intentionally stale blocked
	// event and immediately pause the agent again.
	h.herdr.setAgents([]domain.AgentTransition{{
		AgentID: "agent-8", PaneID: "agent-8", AgentType: "claude", Status: "working",
	}})
	app := h.frontendApp()
	if err := app.Confirm(context.Background(), escalation.ID, true); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 6 })
	if got := h.herdr.sentInputs()[5]; got != "1" {
		t.Fatalf("confirmed rate-limited action = %q, want %q", got, "1")
	}
	waitFor(t, 3*time.Second, func() bool {
		r, _ := h.raw.GetAgentRate(context.Background(), "agent-8")
		return !r.Paused && r.ConsecutiveAuto == 0
	})
}

func TestIdleDeclaredTaskSourceDrivesNextPrompt(t *testing.T) {
	// FR-011 tier 1: operator-declared task list → next unchecked item.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [x] step one\n- [ ] step two\n- [ ] step three\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	cfg := fmt.Sprintf("[[task_sources]]\nagent = \"agent-9\"\npath = %q\n", taskFile)
	h := newHarness(t, cfg)
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	name, err := h.raw.EnsureAgentName(context.Background(), "agent-9")
	if err != nil {
		t.Fatal(err)
	}
	h.push("agent-9", "idle")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	want := (&domain.DeclaredTask{Task: "step two", Path: taskFile, AgentName: name, SourceIndex: "0"}).Prompt()
	if got := h.herdr.sentInputs()[0]; got != want {
		t.Errorf("sent %q, want templated prompt for next unchecked item %q", got, want)
	}
}

func TestIdleDeclaredTaskCustomTemplate(t *testing.T) {
	// A per-source next_task_template overrides the outbound prompt format.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [ ] polish docs\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	cfg := fmt.Sprintf(
		"[[task_sources]]\nagent = \"agent-19\"\npath = %q\nnext_task_template = \"Task: {next_task_content} ({task_list_path})\"\n",
		taskFile)
	h := newHarness(t, cfg)
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	h.push("agent-19", "idle")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	want := fmt.Sprintf("Task: polish docs (%s)", taskFile)
	if got := h.herdr.sentInputs()[0]; got != want {
		t.Errorf("sent %q, want custom-templated prompt %q", got, want)
	}
}

func TestIdleDeclaredTaskAgentNameTemplate(t *testing.T) {
	// {agent_name} in a next_task_template renders the agent's resolved
	// short name in the delivered prompt.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [ ] polish docs\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	cfg := fmt.Sprintf(
		"[[task_sources]]\nagent = \"agent-name-19\"\npath = %q\nnext_task_template = \"Hey {agent_name}, next: {next_task_content}\"\n",
		taskFile)
	h := newHarness(t, cfg)
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	name, err := h.raw.EnsureAgentName(context.Background(), "agent-name-19")
	if err != nil {
		t.Fatal(err)
	}
	h.push("agent-name-19", "idle")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	want := fmt.Sprintf("Hey %s, next: polish docs", name)
	if got := h.herdr.sentInputs()[0]; got != want {
		t.Errorf("sent %q, want agent-name-templated prompt %q", got, want)
	}
}

func TestIdleDeclaredTaskRealTaskBeatsCompletedSource(t *testing.T) {
	// A later matching source with a real remaining task takes precedence
	// over an earlier matched source whose checklist is fully completed.
	dir := t.TempDir()
	doneFile := filepath.Join(dir, "done.md")
	os.WriteFile(doneFile, []byte("- [x] all finished\n"), 0o600)
	nextFile := filepath.Join(dir, "next.md")
	os.WriteFile(nextFile, []byte("- [ ] real task\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	cfg := fmt.Sprintf(
		"[[task_sources]]\nagent = \"agent-21\"\npath = %q\n\n[[task_sources]]\nagent = \"agent-21\"\npath = %q\n",
		doneFile, nextFile)
	h := newHarness(t, cfg)
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	name, err := h.raw.EnsureAgentName(context.Background(), "agent-21")
	if err != nil {
		t.Fatal(err)
	}
	h.push("agent-21", "idle")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	want := (&domain.DeclaredTask{Task: "real task", Path: nextFile, AgentName: name, SourceIndex: "1"}).Prompt()
	if got := h.herdr.sentInputs()[0]; got != want {
		t.Errorf("sent %q, want the real remaining task to win over the completed source: %q", got, want)
	}
}

func TestIdleNonChecklistTaskFileDoesNotResolve(t *testing.T) {
	// A matched file without a single checklist item is not a completed
	// list: tier-1 must not send "none"; with no structured pane signal the
	// situation escalates instead.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "notes.md")
	os.WriteFile(taskFile, []byte("just prose notes, no checklist here\n"), 0o600)

	idlePane := "Task is complete. I could also look into performance sometime.\n"
	cfg := fmt.Sprintf("[[task_sources]]\nagent = \"agent-22\"\npath = %q\n", taskFile)
	h := newHarness(t, cfg)
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	h.push("agent-22", "idle")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("a non-checklist task file must not produce a \"none\" prompt")
	}
}

func TestIdleDeclaredTaskCompletedListEscalatesNoop(t *testing.T) {
	// A matched source with every item checked never delivers the templated
	// "none" prompt: it escalates a confirmable @noop suggestion instead.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [x] step one\n- [x] step two\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	cfg := fmt.Sprintf("[[task_sources]]\nagent = \"agent-20\"\npath = %q\n", taskFile)
	h := newHarness(t, cfg)
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	ctx := context.Background()
	h.push("agent-20", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if !strings.Contains(esc[0].Rationale, string(domain.ReasonTaskSourceExhausted)) {
		t.Errorf("rationale should carry the exhausted tag, got %q", esc[0].Rationale)
	}
	if esc[0].Suggestion != domain.ActionNoopSuggestion {
		t.Errorf("completed source should suggest doing nothing, got %q", esc[0].Suggestion)
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("no templated \"none\" prompt may be sent for a completed source")
	}
}

func TestIdleAutonomousNoopRuleEscalatesPendingDeclaredTasks(t *testing.T) {
	// #175 second live occurrence: a graduated, operator-backed noop rule
	// (learned on no-work screens) matches an idle screen whose declared
	// source has real pending items. Standing down silently would park the
	// list forever with zero escalations — the conflict must escalate with
	// the next declared task as the confirmable suggestion instead.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [x] step one\n- [ ] step two\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	cfg := fmt.Sprintf("[[task_sources]]\nagent = \"agent-42\"\npath = %q\n", taskFile)
	h := newHarness(t, cfg)
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNoop)

	ctx := context.Background()
	name, err := h.raw.EnsureAgentName(ctx, "agent-42")
	if err != nil {
		t.Fatal(err)
	}
	h.push("agent-42", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if !strings.Contains(esc[0].Rationale, string(domain.ReasonNoopVsPendingTasks)) {
		t.Errorf("rationale should carry the noop-vs-pending tag, got %q", esc[0].Rationale)
	}
	want := "send next declared task: " + (&domain.DeclaredTask{Task: "step two", Path: taskFile, AgentName: name, SourceIndex: "0"}).Prompt()
	if esc[0].Suggestion != want {
		t.Errorf("suggestion = %q, want %q", esc[0].Suggestion, want)
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("the conflict must not deliver anything autonomously")
	}
}

func TestIdleTaskSourceMatchesWorkspaceNameWildcard(t *testing.T) {
	// The workspace selector matches the workspace's herdr name (label)
	// with "*" wildcards, not the raw workspace id.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [ ] workspace task\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	cfg := fmt.Sprintf("[[task_sources]]\nworkspace = \"codex-*\"\npath = %q\n", taskFile)
	h := newHarness(t, cfg)
	h.herdr.setWorkspaces([]domain.WorkspaceInfo{{ID: "w7", Label: "codex-main"}})
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	name, err := h.raw.EnsureAgentName(context.Background(), "agent-23")
	if err != nil {
		t.Fatal(err)
	}
	h.pushIn("agent-23", "w7", "idle")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	want := (&domain.DeclaredTask{Task: "workspace task", Path: taskFile, AgentName: name, SourceIndex: "0"}).Prompt()
	if got := h.herdr.sentInputs()[0]; got != want {
		t.Errorf("sent %q, want workspace-name-matched prompt %q", got, want)
	}
}

func TestIdleTaskSourceWorkspaceNameMismatchEscalates(t *testing.T) {
	// A workspace selector that matches neither the workspace name nor the
	// id leaves the agent without a source; the idle situation escalates.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [ ] other team's task\n"), 0o600)

	idlePane := "Task is complete. I could also look into performance sometime.\n"
	cfg := fmt.Sprintf("[[task_sources]]\nworkspace = \"*-vscode3\"\npath = %q\n", taskFile)
	h := newHarness(t, cfg)
	h.herdr.setWorkspaces([]domain.WorkspaceInfo{{ID: "w7", Label: "codex-main"}})
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	h.pushIn("agent-24", "w7", "idle")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("a non-matching workspace selector must not deliver the source's task")
	}
}

func TestIdleTaskSourceWorkspaceIdFallback(t *testing.T) {
	// When no workspace name resolves (empty listing), the selector still
	// matches the raw workspace id so existing id-based configs keep working.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [ ] fallback task\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	cfg := fmt.Sprintf("[[task_sources]]\nworkspace = \"w9\"\npath = %q\n", taskFile)
	h := newHarness(t, cfg)
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	name, err := h.raw.EnsureAgentName(context.Background(), "agent-25")
	if err != nil {
		t.Fatal(err)
	}
	h.pushIn("agent-25", "w9", "idle")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	want := (&domain.DeclaredTask{Task: "fallback task", Path: taskFile, AgentName: name, SourceIndex: "0"}).Prompt()
	if got := h.herdr.sentInputs()[0]; got != want {
		t.Errorf("sent %q, want id-fallback-matched prompt %q", got, want)
	}
}

func TestIdleTaskSourceMatchesAgentShortName(t *testing.T) {
	// Task-source selectors match the auto-generated (or renamed) short
	// name, not just pane ids.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [ ] short-name task\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	h := newHarness(t, "")
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	// Name the agent the way the daemon will, then rename it and point a
	// task source at the new name.
	ctx := context.Background()
	if _, err := h.raw.EnsureAgentName(ctx, "agent-15"); err != nil {
		t.Fatal(err)
	}
	if err := h.raw.RenameAgent(ctx, "agent-15", "docs-writer"); err != nil {
		t.Fatal(err)
	}
	cfgTOML := fmt.Sprintf("[[task_sources]]\nagent = \"docs-writer\"\npath = %q\n", taskFile)
	h.writeConfig(t, cfgTOML)
	if err := control.Nudge(ctx, h.ctlPath, control.KindReload); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, func() bool {
		cfg, _, _ := h.daemon.snapshot()
		return len(cfg.TaskSources) == 1
	})
	// The reload ends with a reconcile, which would hand the task out a second
	// time if it saw the agent. A nudge that does nothing is picked up only
	// after it.
	h.daemon.nudges <- control.KindFleetPush
	waitFor(t, 2*time.Second, func() bool { return len(h.daemon.nudges) == 0 })

	h.push("agent-15", "idle")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	want := (&domain.DeclaredTask{Task: "short-name task", Path: taskFile, AgentName: "docs-writer", SourceIndex: "0"}).Prompt()
	if got := h.herdr.sentInputs()[0]; got != want {
		t.Errorf("sent %q, want the short-name-matched task prompt %q", got, want)
	}
}

func TestIdleWithoutTaskSourceEscalates(t *testing.T) {
	// FR-011: no declared source, no structured signal → escalate, never a
	// synthesized "continue".
	idlePane := "Task is complete. I could also look into performance sometime.\n"
	h := newHarness(t, "")
	h.herdr.setPane(idlePane)
	h.seedAutonomous(idlePane, domain.SituationIdle, domain.ActionNextDeclaredTask)

	h.push("agent-10", "idle")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("no arbitrary prompt may be synthesized")
	}
}

func TestIdleGeneratesTaskSuggestionEscalation(t *testing.T) {
	// FR-011 relaxation: idle with no task source and task_generate_command
	// configured surfaces an LLM-suggested task as a (non-retryable)
	// escalation, and sends nothing to the pane.
	idlePane := "Task is complete.\n"
	h, tg := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return "Investigate the flaky auth test and add a retry guard", nil
	})
	h.herdr.setPane(idlePane)

	ctx := context.Background()
	h.push("agent-20", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	want := domain.SuggestTaskPrefix + "Investigate the flaky auth test and add a retry guard"
	if esc[0].Suggestion != want {
		t.Errorf("escalation suggestion = %q, want %q", esc[0].Suggestion, want)
	}
	if domain.IsRetryableLLMEscalation(&esc[0]) {
		t.Error("a successful task suggestion must NOT be retryable (operator confirms/dismisses)")
	}
	if calls := tg.genCalls(); len(calls) != 1 {
		t.Fatalf("generator should be called once, got %d", len(calls))
	} else if calls[0].AgentType != "claude" && calls[0].AgentType != "unknown" {
		t.Errorf("generator request should carry the agent type, got %q", calls[0].AgentType)
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatalf("nothing may be sent to the pane before the operator confirms, sent %v", h.herdr.sentInputs())
	}
	// The pending guard was cleared on the outcome path.
	if pending, _ := h.raw.HasPendingLLMConsult(ctx, "agent-20"); pending {
		t.Error("a resolved task generation must not leave a pending request")
	}
}

// TestIdleUnusableSourceEscalatesWithItsOwnReason: a declared source whose list
// cannot be read withholds task generation (inventing work for an agent whose
// real list may be full of it is the wrong answer), and the row must SAY so.
// It used to reuse the generate decision, so it read "[] idle with no task
// source; generating a task suggestion" — no reason tag, no source, no error,
// and a claim that generation was under way when it had been refused.
// TestIdleGeneratesTaskSuggestionEscalation is the control: the same harness
// with no source at all does reach the generator.
func TestIdleUnusableSourceEscalatesWithItsOwnReason(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone.md")
	cfg := fmt.Sprintf("[[task_sources]]\nagent = \"agent-20\"\npath = %q\n", missing)
	h, tg := newHarnessTaskGen(t, cfg, func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return "Invent some work", nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	h.push("agent-20", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if got := domain.EscalationReasonTag(esc[0].Rationale); got != string(domain.ReasonTaskSourceUnusable) {
		t.Errorf("reason tag = %q, want %q (rationale %q)", got, domain.ReasonTaskSourceUnusable, esc[0].Rationale)
	}
	for _, want := range []string{"not generating tasks", "task source #0", "gone.md"} {
		if !strings.Contains(esc[0].Rationale, want) {
			t.Errorf("rationale %q does not mention %q", esc[0].Rationale, want)
		}
	}
	if strings.Contains(esc[0].Rationale, "generating a task suggestion") {
		t.Errorf("rationale still claims a generation was under way: %q", esc[0].Rationale)
	}
	if esc[0].Suggestion != "" {
		t.Errorf("an unusable source must not carry a suggestion, got %q", esc[0].Suggestion)
	}
	if calls := tg.genCalls(); len(calls) != 0 {
		t.Errorf("the generator must not run for an agent with an unreadable source, ran %d time(s)", len(calls))
	}
}

func TestIdleTaskGenListModeCapturesRationale(t *testing.T) {
	// When the model wraps a bullet list in prose, the list items become the
	// confirmable tasks (RAW, in the suggestion) and the ignored non-list prose
	// is surfaced as the escalation's rationale — escalate() renders it after
	// the "[reason]" tag.
	raw := "Because the auth suite is red, here is the plan:\n" +
		"- Fix the flaky auth test\n" +
		"- Add a retry guard"
	h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return raw, nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	h.push("agent-20", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	// The suggestion still carries the RAW text (the confirm path normalizes).
	if want := domain.SuggestTaskPrefix + raw; esc[0].Suggestion != want {
		t.Errorf("suggestion = %q, want %q", esc[0].Suggestion, want)
	}
	// The ignored prose lands in the rationale.
	if !strings.Contains(esc[0].Rationale, "Because the auth suite is red, here is the plan:") {
		t.Errorf("rationale should carry the ignored prose, got %q", esc[0].Rationale)
	}
	// The bullet text must NOT leak into the rationale (it is a task, not prose).
	if strings.Contains(esc[0].Rationale, "Fix the flaky auth test") {
		t.Errorf("rationale must not include list items, got %q", esc[0].Rationale)
	}
}

func TestIdleTaskGenMultipleListsKeepsLastList(t *testing.T) {
	// A model that reasons out loud often lists the options it weighed before
	// listing the work it settled on. Only the LAST list is real work: the
	// superseded one must not become a confirmable task, and must show up in
	// the rationale instead so the operator can see what was dropped. The
	// suggestion still carries the RAW text — the confirm path runs the same
	// parse, so both sides pick the same list.
	raw := "I weighed two approaches:\n" +
		"\n" +
		"- Rewrite the parser from scratch\n" +
		"- Patch the existing regex\n" +
		"\n" +
		"Final tasks:\n" +
		"\n" +
		"- Add multi-list handling to the parser\n" +
		"- Cover it with unit tests"
	h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return raw, nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	h.push("agent-20", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if want := domain.SuggestTaskPrefix + raw; esc[0].Suggestion != want {
		t.Errorf("suggestion = %q, want %q", esc[0].Suggestion, want)
	}
	// The superseded list's items are surfaced as rationale, not as tasks.
	if !strings.Contains(esc[0].Rationale, "Rewrite the parser from scratch") {
		t.Errorf("rationale should carry the dropped list, got %q", esc[0].Rationale)
	}
	if !strings.Contains(esc[0].Rationale, "ignored 1 other list") {
		t.Errorf("rationale should note the dropped list, got %q", esc[0].Rationale)
	}
	// The accepted list's items are tasks, so they stay out of the rationale.
	if strings.Contains(esc[0].Rationale, "Add multi-list handling to the parser") {
		t.Errorf("rationale must not include the accepted list, got %q", esc[0].Rationale)
	}
	// What the confirm path would write: only the last list.
	tasks := domain.NormalizeGeneratedTasks(strings.TrimPrefix(esc[0].Suggestion, domain.SuggestTaskPrefix))
	want := []string{"Add multi-list handling to the parser", "Cover it with unit tests"}
	if len(tasks) != len(want) {
		t.Fatalf("confirm-time tasks = %v, want %v", tasks, want)
	}
	for i := range want {
		if tasks[i] != want[i] {
			t.Errorf("confirm-time task[%d] = %q, want %q", i, tasks[i], want[i])
		}
	}
}

func TestIdleTaskGenPlainModeHasNoRationaleProse(t *testing.T) {
	// A plain (no-list) generation ignores nothing, so the success escalation
	// carries only the bare "[reason]" tag — no extra prose grafted on.
	h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return "Investigate the flaky auth test and add a retry guard", nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	h.push("agent-20", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if want := "[" + string(domain.ReasonNoTaskSource) + "]"; esc[0].Rationale != want {
		t.Errorf("plain-mode rationale = %q, want the bare tag %q", esc[0].Rationale, want)
	}
}

func TestIdleTaskGenNoopParksInsteadOfPersisting(t *testing.T) {
	// The model's explicit decline must NOT be written into a checklist as a
	// literal "@noop" task, and must NOT masquerade as a broken CLI: it
	// surfaces as the human-readable noop suggestion, which the confirm path
	// round-trips to a learned @noop.
	for _, raw := range []string{"@noop", "  @noop\n", "- @noop", "`@noop`", "NO-OP", "```\n@noop\n```", "- @noop\n- noop"} {
		t.Run(strings.ReplaceAll(strings.TrimSpace(raw), "\n", "|"), func(t *testing.T) {
			h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
				return raw, nil
			})
			h.herdr.setPane("Task is complete.\n")

			ctx := context.Background()
			h.push("agent-20", "idle")
			var esc []domain.AuditRecord
			waitFor(t, 3*time.Second, func() bool {
				esc, _ = h.raw.PendingEscalations(ctx)
				return len(esc) == 1
			})
			if esc[0].Suggestion != domain.ActionNoopSuggestion {
				t.Errorf("suggestion = %q, want the noop suggestion %q",
					esc[0].Suggestion, domain.ActionNoopSuggestion)
			}
			if strings.HasPrefix(esc[0].Suggestion, domain.SuggestTaskPrefix) {
				t.Error("a decline must never be surfaced as a confirmable generated task")
			}
			// The CLI worked, so offering `l: retry LLM` would only re-ask a
			// model that already answered.
			if domain.IsRetryableLLMEscalation(&esc[0]) {
				t.Errorf("a decline must not be retryable, got rationale %q", esc[0].Rationale)
			}
			if strings.Contains(esc[0].Rationale, string(domain.ReasonTaskGenFailed)) {
				t.Errorf("a decline must not be tagged as a failure, got %q", esc[0].Rationale)
			}
			// Confirming it learns @noop, never the literal sentinel text.
			if got := suggestionAction(&esc[0]); got != domain.ActionNoop {
				t.Errorf("suggestionAction = %q, want %q", got, domain.ActionNoop)
			}
			if len(h.herdr.sentInputs()) != 0 {
				t.Errorf("nothing may be sent to the pane, sent %v", h.herdr.sentInputs())
			}
			if pending, _ := h.raw.HasPendingLLMConsult(ctx, "agent-20"); pending {
				t.Error("a resolved task generation must not leave a pending request")
			}
		})
	}
}

func TestIdleTaskGenStripsNoopFromRealTasks(t *testing.T) {
	// A model told to reply "@noop" often adds real tasks (or a justification)
	// beside it. The real work must survive, but the sentinel must NEVER reach
	// the suggestion — from there a confirm --send would type the literal
	// "@noop" into the agent's pane.
	cases := map[string]string{
		"- @noop\n- Add the missing parser tests": "- Add the missing parser tests",
		"- Add the missing parser tests\n- @noop": "- Add the missing parser tests",
	}
	for raw, wantTask := range cases {
		t.Run(strings.ReplaceAll(raw, "\n", "|"), func(t *testing.T) {
			h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
				return raw, nil
			})
			h.herdr.setPane("Task is complete.\n")

			ctx := context.Background()
			h.push("agent-20", "idle")
			var esc []domain.AuditRecord
			waitFor(t, 3*time.Second, func() bool {
				esc, _ = h.raw.PendingEscalations(ctx)
				return len(esc) == 1
			})
			if want := domain.SuggestTaskPrefix + wantTask; esc[0].Suggestion != want {
				t.Errorf("suggestion = %q, want %q", esc[0].Suggestion, want)
			}
			// Belt and braces: whatever the confirm path would write must not
			// contain the sentinel.
			confirmable := strings.TrimPrefix(esc[0].Suggestion, domain.SuggestTaskPrefix)
			for _, task := range domain.NormalizeGeneratedTasks(confirmable) {
				if domain.IsNoopAction(domain.NormalizeNoopAction(task)) {
					t.Errorf("sentinel survived into confirmable task %q", task)
				}
			}
		})
	}
}

func TestIdleTaskGenUnusableOutputIsRetryableEscalation(t *testing.T) {
	// Output that is non-empty but parses to no task (a bare horizontal rule,
	// punctuation only) used to become a confirmable escalation that could
	// ONLY fail at confirm time. It is a broken CLI, so it is retryable —
	// unlike the decline above, which is the CLI working as asked.
	for _, raw := range []string{"---", "***", "- \n- ", "..."} {
		t.Run(strings.TrimSpace(raw), func(t *testing.T) {
			h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
				return raw, nil
			})
			h.herdr.setPane("Task is complete.\n")

			ctx := context.Background()
			h.push("agent-21", "idle")
			var esc []domain.AuditRecord
			waitFor(t, 3*time.Second, func() bool {
				esc, _ = h.raw.PendingEscalations(ctx)
				return len(esc) == 1
			})
			if strings.HasPrefix(esc[0].Suggestion, domain.SuggestTaskPrefix) {
				t.Errorf("unusable output must not be confirmable, got suggestion %q", esc[0].Suggestion)
			}
			if esc[0].Suggestion == domain.ActionNoopSuggestion {
				t.Error("unusable output is a broken CLI, not a decline")
			}
			if !domain.IsRetryableLLMEscalation(&esc[0]) {
				t.Errorf("unusable output should be retryable, got rationale %q", esc[0].Rationale)
			}
		})
	}
}

func TestIdleTaskGenEscalatesRawSoConfirmParsesOnce(t *testing.T) {
	// The daemon must NOT pre-normalize: NormalizeGeneratedTasks is not
	// idempotent, so a normalized "1. Fix the parser" would re-read as an
	// ordered-list marker on the confirm path's own parse and silently drop
	// the unmarked item beside it. Escalating the raw text keeps that to one
	// pass. The sentinel line is still removed.
	h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return "- 1. Fix the parser\n- Add tests\n- @noop", nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	h.push("agent-20", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	want := domain.SuggestTaskPrefix + "- 1. Fix the parser\n- Add tests"
	if esc[0].Suggestion != want {
		t.Fatalf("suggestion = %q, want the raw (sentinel-stripped) %q", esc[0].Suggestion, want)
	}
	// What the confirm path would actually write: both tasks, neither lost.
	got := domain.NormalizeGeneratedTasks(strings.TrimPrefix(esc[0].Suggestion, domain.SuggestTaskPrefix))
	wantTasks := []string{"1. Fix the parser", "Add tests"}
	if len(got) != len(wantTasks) {
		t.Fatalf("confirm would write %q, want %q", got, wantTasks)
	}
	for i := range wantTasks {
		if got[i] != wantTasks[i] {
			t.Errorf("task %d = %q, want %q", i, got[i], wantTasks[i])
		}
	}
}

func TestIdleTaskGenFailureIsRetryableEscalation(t *testing.T) {
	// A failed generation surfaces the rationale and is retryable with `l`.
	h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return "", errors.New("generate-task CLI failed: boom")
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	h.push("agent-21", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if !domain.IsRetryableLLMEscalation(&esc[0]) {
		t.Fatalf("a failed generation should be retryable, got rationale %q", esc[0].Rationale)
	}
	if !strings.Contains(esc[0].Rationale, string(domain.ReasonTaskGenFailed)) ||
		!strings.Contains(esc[0].Rationale, "boom") {
		t.Errorf("rationale should carry the failure tag and message, got %q", esc[0].Rationale)
	}
}

func TestIdleTaskGenRetryReDrivesGeneration(t *testing.T) {
	// A queued retry re-injects the idle status (not blocked) so the pane
	// re-classifies as idle and re-enters the generate-task path.
	var mu sync.Mutex
	calls := 0
	h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			return "", errors.New("generate-task timeout after 5s")
		}
		return "Write the missing unit tests for the parser", nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	h.push("agent-22", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1 && domain.IsRetryableLLMEscalation(&esc[0])
	})

	// Agent still live on its pane: queue a retry and nudge.
	h.herdr.setAgents([]domain.AgentTransition{{AgentID: "agent-22", PaneID: "agent-22", Status: "idle"}})
	if _, err := h.raw.InsertLLMRetry(ctx, esc[0].ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := control.Nudge(ctx, h.ctlPath, control.KindReload); err != nil {
		t.Fatal(err)
	}

	// The retry re-drove generation, which this time yielded a suggestion.
	want := domain.SuggestTaskPrefix + "Write the missing unit tests for the parser"
	waitFor(t, 5*time.Second, func() bool {
		all, _ := h.raw.PendingEscalations(ctx)
		for _, e := range all {
			if e.Suggestion == want {
				return true
			}
		}
		return false
	})
}

func TestIdleTaskGenDropsStaleSuggestion(t *testing.T) {
	// If the agent starts work while the LLM runs (its live herdr status is no
	// longer idle when the result returns), the suggestion is DROPPED — never
	// surfaced, so it can't be confirmed and sent into a busy agent.
	var h *harness
	h, tg := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		// Simulate the agent moving on mid-generation.
		h.herdr.setAgents([]domain.AgentTransition{{AgentID: "agent-30", PaneID: "agent-30", Status: "working"}})
		return "Some now-stale task", nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	h.push("agent-30", "idle")
	// The drop path clears the pending row and writes NO audit, so once the
	// outcome is processed (pending cleared, generator ran) the assertion is
	// stable.
	waitFor(t, 3*time.Second, func() bool {
		pending, _ := h.raw.HasPendingLLMConsult(ctx, "agent-30")
		return !pending && len(tg.genCalls()) == 1
	})
	esc, _ := h.raw.PendingEscalations(ctx)
	if len(esc) != 0 {
		t.Errorf("a stale suggestion must not be surfaced, got %d escalations", len(esc))
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Errorf("nothing may be sent for a dropped suggestion, got %v", h.herdr.sentInputs())
	}
}

func TestIdleTaskGenAutoDismissesWhenAgentExits(t *testing.T) {
	// Regression for an LLM generation that outlives its Codex process: Herdr
	// successfully reports that the originating agent is gone, so the outcome
	// must remain in Audit as dismissed and never enter the pending queue.
	var h *harness
	h, tg := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		h.herdr.setAgents(nil)
		return "Implement the next repository task", nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	h.push("agent-exited", "idle")
	// The row is written after the pending request is cleared, so only the row
	// itself says the outcome was handled.
	waitFor(t, 3*time.Second, func() bool {
		audits, _ := h.raw.AuditLog(ctx, 10)
		return len(audits) > 0 && len(tg.genCalls()) == 1
	})

	if pending, _ := h.raw.PendingEscalations(ctx); len(pending) != 0 {
		t.Fatalf("exited agent left %d pending escalation(s), want 0", len(pending))
	}
	audits, err := h.raw.AuditLog(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 || audits[0].Status != "dismissed" {
		t.Fatalf("task-generation audit = %+v, want one dismissed row", audits)
	}
	if !strings.Contains(audits[0].Rationale, "[agent_not_live]") {
		t.Errorf("dismissed audit rationale = %q, missing lifecycle reason", audits[0].Rationale)
	}
	if got := len(h.herdr.notified()); got != 0 {
		t.Errorf("auto-dismissed escalation raised %d notification(s), want 0", got)
	}
}

func TestDisabledAgentDeniesAutonomousAction(t *testing.T) {
	h, gate := newHarnessPaused(t, "[learning]\ngraduation_n = 3\n")
	h.herdr.setPane(approvalPane)
	h.seedAutonomous(approvalPane, domain.SituationApproval, "Yes")
	ctx := context.Background()
	if _, err := h.raw.EnsureAgentName(ctx, "agent-disabled"); err != nil {
		t.Fatal(err)
	}

	h.push("agent-disabled", "blocked")
	select {
	case <-gate.reached:
	case <-time.After(3 * time.Second):
		t.Fatal("autonomous delivery did not reach its final lifecycle barrier")
	}
	if err := h.raw.SetAgentDisabled(ctx, "agent-disabled", true); err != nil {
		t.Fatal(err)
	}
	close(gate.resume)
	waitFor(t, 3*time.Second, func() bool {
		audits, _ := h.raw.AuditLog(ctx, 10)
		return len(audits) == 1
	})
	audits, _ := h.raw.AuditLog(ctx, 10)
	if got := audits[0]; got.Action != domain.AuditActionDenied || got.Status != "denied" || got.Rationale != "[agent_disabled]" {
		t.Fatalf("disabled action audit = %+v, want denied/[agent_disabled]", got)
	}
	if sent := h.herdr.sentInputs(); len(sent) != 0 {
		t.Fatalf("disabled agent received autonomous input: %v", sent)
	}
	if pending, _ := h.raw.PendingEscalations(ctx); len(pending) != 0 {
		t.Fatalf("disabled autonomous decision left pending escalations: %+v", pending)
	}
}

func TestIdleDeclaredTaskExhaustedNeverGenerates(t *testing.T) {
	// An exhausted declared source escalates task_source_exhausted with a
	// confirmable @noop and NEVER calls the generator — refilling a list the
	// operator wrote is their call. It used to refill when both
	// task_generate_command and the removed task_generate_command_start were
	// set; asserting zero generator calls with task_generate_command
	// CONFIGURED is what makes this the guard against that coming back, since
	// a half-restored refill path would satisfy the surviving half of the old
	// gate. Nothing reaches the pane either way.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	os.WriteFile(taskFile, []byte("- [x] old task\n"), 0o600)

	idlePane := "All tests pass. Task is complete.\n"
	cfg := fmt.Sprintf(
		"[[task_sources]]\nagent = \"agent-41\"\npath = %q\n\n[llm]\ntask_generate_command = [\"fake\"]\n",
		taskFile)
	h, tg := newHarnessTaskGen(t, cfg, func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return "Add more regression tests", nil
	})
	h.herdr.setPane(idlePane)

	ctx := context.Background()
	h.push("agent-41", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if esc[0].Suggestion != domain.ActionNoopSuggestion {
		t.Errorf("escalation suggestion = %q, want %q", esc[0].Suggestion, domain.ActionNoopSuggestion)
	}
	if !strings.Contains(esc[0].Rationale, string(domain.ReasonTaskSourceExhausted)) {
		t.Errorf("escalation should be tagged task_source_exhausted, got %q", esc[0].Rationale)
	}
	if calls := tg.genCalls(); len(calls) != 0 {
		t.Errorf("the generator ran for an exhausted declared source: %+v", calls)
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("nothing may be sent to the pane for an exhausted source")
	}
}

func TestIdleTaskGenSkipsWhenOverMaxTasks(t *testing.T) {
	// Drives generateTask DIRECTLY, and has to: the exhausted-source branch is
	// dormant since the refill path went with llm.task_generate_command_start,
	// so Decide can no longer reach it. The cap guard is kept beside the branch
	// it protects (see generateTask), and this is what keeps it honest until a
	// refill path returns.
	//
	// A source with more items than its max_tasks cap must NOT be topped up:
	// generateTask logs a warning and returns without staging an LLM request
	// or invoking the generator. Asserting "no staged request" (not just "no
	// escalation") is the load-bearing check — StageLLMRequest runs
	// synchronously before the generation goroutine, so a regression that
	// failed to skip would leave HasPendingLLMConsult == true the instant the
	// call returns.
	dir := t.TempDir()
	taskFile := filepath.Join(dir, "tasks.md")
	// Three items (all done → pending exhausted, so generation would fire)
	// with max_tasks = 3: at-cap counts as full (3 >= 3) — appending even one
	// generated task would exceed the cap, and the confirm-time append would
	// refuse it, so generating would only raise unconfirmable escalations.
	os.WriteFile(taskFile, []byte("- [x] a\n- [x] b\n- [x] c\n"), 0o600)

	cfg := fmt.Sprintf(
		"[[task_sources]]\nagent = \"agent-77\"\npath = %q\nmax_tasks = 3\n\n[llm]\ntask_generate_command = [\"fake\"]\n",
		taskFile)
	h, tg := newHarnessTaskGen(t, cfg, func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return "should never be generated", nil
	})

	ctx := context.Background()
	loaded, _, _ := h.daemon.snapshot()
	agentID := "agent-77"
	sig := domain.SignatureResult{Signature: "sig-77"}
	situation := domain.Situation{Type: domain.SituationIdle, AgentID: agentID, AgentType: "claude"}
	tr := domain.AgentTransition{AgentID: agentID, PaneID: agentID, Status: "idle"}

	// sourceExhausted = true: the branch that carries a [[task_sources]] entry.
	h.daemon.generateTask(ctx, loaded, situation, sig, tr, time.Now(), true)

	// Synchronous, race-free: if the skip did NOT happen, StageLLMRequest would
	// already have registered a pending consult by now.
	if pending, _ := h.raw.HasPendingLLMConsult(ctx, agentID); pending {
		t.Fatal("over-limit source must skip generation without staging an LLM request")
	}
	if n := len(tg.genCalls()); n != 0 {
		t.Fatalf("generator must not be invoked for an over-limit source, got %d call(s)", n)
	}
	if esc, _ := h.raw.PendingEscalations(ctx); len(esc) != 0 {
		t.Fatalf("skipping generation must not escalate, got %d escalation(s)", len(esc))
	}
}

func TestErrorRetryCeilingEndToEnd(t *testing.T) {
	// FR-014: up to 2 automated retries per error signature; 3rd escalates.
	// A Claude error/retry situation (interrupt prompt) — generic build-log
	// text no longer classifies as error (it is ordinary narration).
	errorPane := "⎿  Interrupted · What should Claude do instead?\n"
	h := newHarness(t, "")
	h.herdr.setPane(errorPane)
	h.seedAutonomous(errorPane, domain.SituationError, "retry")

	for i := 0; i < 2; i++ {
		h.push("agent-11", "blocked")
		want := i + 1
		waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == want })
	}
	h.push("agent-11", "blocked")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 2 {
		t.Fatalf("3rd error occurrence must escalate; sent %d", len(h.herdr.sentInputs()))
	}
}

func TestCorrectionDoesNotDemoteGraduatedSignature(t *testing.T) {
	// Permanent graduation (revised FR-007) via the control socket: a
	// front-end-written correction of an autonomous decision records the
	// decision but never demotes the signature or changes its frozen streak.
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	sigKey := h.seedAutonomous(approvalPane, domain.SituationApproval, "1")

	h.push("agent-12", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })

	ctx := context.Background()
	audits, _ := h.raw.AuditLog(ctx, 1)
	if _, err := h.raw.InsertCorrection(ctx, domain.CorrectionRecord{
		AuditID: audits[0].ID, CorrectedAction: "2", Author: "operator", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := control.Nudge(ctx, h.ctlPath, control.KindReload); err != nil {
		t.Fatal(err)
	}

	// Wait for the lineage audit — the LAST write applyCorrection makes before
	// resolving — so every earlier effect is durably visible when we assert.
	waitFor(t, 3*time.Second, func() bool {
		log, _ := h.raw.AuditLog(ctx, 5)
		for _, r := range log {
			if r.CorrectsAuditID == audits[0].ID {
				return true
			}
		}
		return false
	})

	st, err := h.raw.GetSignature(ctx, sigKey)
	if err != nil || st == nil {
		t.Fatalf("signature state: %v %v", st, err)
	}
	if st.Mode != domain.ModeAutonomous || st.ConsecutiveConfirmations != 8 {
		t.Errorf("correcting a graduated rule must leave it autonomous with a frozen streak: %+v", st)
	}

	// The correction is still recorded as a decision, so the recency-weighted
	// confidence reflects it (drops below the seeded 1.0).
	if st.CachedConfidence >= 1.0 {
		t.Errorf("correction should still lower cached confidence, got %.3f", st.CachedConfidence)
	}
}

func TestResetFloorSuppressesAutoActButKeepsSuggestion(t *testing.T) {
	// After a reset stamps a decision-id floor above all existing decisions,
	// the post-floor history is empty → confidence 0, so a would-be autonomous
	// rule must NOT auto-act; it escalates instead, still suggesting the learned
	// answer from full history.
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	sigKey := h.seedAutonomous(approvalPane, domain.SituationApproval, "1")
	ctx := context.Background()

	newest, err := h.raw.DecisionsForSignature(ctx, sigKey, 1)
	if err != nil || len(newest) == 0 {
		t.Fatalf("seed decisions: %v %v", newest, err)
	}
	st, _ := h.raw.GetSignature(ctx, sigKey)
	st.DecisionFloorID = newest[0].ID // floor above every seeded decision
	if err := h.raw.UpsertSignature(ctx, *st); err != nil {
		t.Fatal(err)
	}

	h.push("agent-floor", "blocked")
	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if n := len(h.herdr.sentInputs()); n != 0 {
		t.Fatalf("a floored rule has 0 post-floor confidence and must not auto-act; sent %d", n)
	}
	esc, _ := h.raw.PendingEscalations(ctx)
	if !strings.Contains(esc[0].Suggestion, "1") {
		t.Errorf("floored rule should still suggest its learned answer, got %q", esc[0].Suggestion)
	}
}

func TestConfigReloadPropagatesWithinBudget(t *testing.T) {
	// NFR-009 / SC-2: a config edit + nudge is reflected ≤ 1s.
	h := newHarness(t, "[confidence_thresholds]\napproval = 0.8\n")
	h.writeConfig(t, "[confidence_thresholds]\napproval = 0.99\n")

	start := time.Now()
	if err := control.Nudge(context.Background(), h.ctlPath, control.KindReload); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Second, func() bool {
		cfg, _, _ := h.daemon.snapshot()
		return cfg.ConfidenceThresholds.Approval == 0.99
	})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("reload took %s, budget is 1s", elapsed)
	}
}

func TestLLMFallbackStagingRegateAndPromotion(t *testing.T) {
	// FR-010/SC-5: LLM staged decision is re-gated and promoted; timeout
	// and no-submit escalate.
	// Pin approval = 0.8 so the seeded 0.73 history stays below threshold and
	// takes the consult path (the default dropped to 0.70 in c8b3e82).
	cfg := "[llm]\ncommand = [\"fake\"]\nauto_act_confidence_threshold = 50\ntimeout_seconds = 5\n[confidence_thresholds]\napproval = 0.8\n"
	h := newHarness(t, cfg)
	h.herdr.setPane(approvalPane)
	var requestID atomicString
	h.llm.configured = true
	h.llm.consult = func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
		requestID.set(req.RequestID)
		id, err := h.raw.InsertLLMDecision(ctx, domain.LLMDecision{
			RequestID: req.RequestID, Signature: req.Signature,
			SituationType: req.SituationType, AgentType: req.AgentType,
			Action: "1", Rationale: "matches operator's usual approval",
			ConfidentScore: 80, Status: "pending", CreatedAt: time.Now(),
		})
		if err != nil {
			return nil, err
		}
		return &domain.LLMDecision{
			ID: id, RequestID: req.RequestID, Action: "1",
			Rationale: "matches operator's usual approval", ConfidentScore: 80, Status: "pending",
		}, nil
	}

	// Autonomous signature but history too mixed to clear the gate →
	// consult path.
	ctx := context.Background()
	s := classifierForTest().Classify("claude", "blocked", approvalPane)
	sig := domain.ComputeSignature(s)
	actions := []string{"1", "1", "1", "1", "2"}
	for i, a := range actions {
		h.raw.RecordDecision(ctx, domain.DecisionRecord{
			Signature: sig.Signature, SituationType: domain.SituationApproval,
			AgentType: "claude", ChosenAction: a, Source: domain.SourceOperator,
			CreatedAt: time.Now().Add(-time.Duration(len(actions)-i) * time.Minute),
		})
	}
	h.raw.UpsertSignature(ctx, domain.SignatureState{
		Signature: sig.Signature, SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeAutonomous,
		ConsecutiveConfirmations: 8, UpdatedAt: time.Now(),
	})

	h.push("agent-13", "blocked")
	waitFor(t, 5*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
	if got := h.herdr.sentInputs()[0]; got != "1" {
		t.Errorf("promoted LLM action %q, want \"1\"", got)
	}
	// Waited for, not read once: the daemon marks the decision accepted only
	// AFTER the send returns, so a read taken the moment the keystroke lands can
	// see it still pending — observed under full-suite load.
	var decs *domain.LLMDecision
	waitFor(t, 5*time.Second, func() bool {
		decs, _ = h.raw.LLMDecisionByRequest(ctx, requestID.get())
		return decs != nil && decs.Status == "accepted"
	})
	if decs == nil || decs.Status != "accepted" {
		t.Errorf("staged decision should be accepted, got %+v", decs)
	}
	// The auto-acted audit row captures BOTH scores: the LLM's self-reported
	// 0-100 and the computed 0-1 agreement over this signature's history
	// (4×"1" vs 1×"2" → 0.8-ish, always > 0), so the Audit view never shows an
	// LLM=80 row alongside a misleading conf=0.00.
	audits, _ := h.raw.AuditLog(ctx, 10)
	var promoted *domain.AuditRecord
	for i := range audits {
		if audits[i].Action == "auto:1" && audits[i].Trigger == "llm-fallback" {
			promoted = &audits[i]
			break
		}
	}
	if promoted == nil {
		t.Fatalf("no promoted llm-fallback audit row found in %+v", audits)
	}
	if promoted.LLMConfidence == nil || *promoted.LLMConfidence != 80 {
		t.Errorf("promoted row LLMConfidence = %v, want 80", promoted.LLMConfidence)
	}
	if promoted.Confidence <= 0 {
		t.Errorf("promoted row computed Confidence = %v, want > 0", promoted.Confidence)
	}
}

func TestLLMConfidentScoreShownOnEscalation(t *testing.T) {
	// The agent's self-reported confident_score (0-100) must reach the
	// escalation entry the operator sees; without one (-1) nothing is added.
	cfg := "[llm]\ncommand = [\"fake\"]\ntimeout_seconds = 5\n" // threshold defaults to 85: 62 < 85 → escalate
	h := newHarness(t, cfg)
	h.herdr.setPane(approvalPane)
	h.llm.configured = true
	h.llm.consult = func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
		id, err := h.raw.InsertLLMDecision(ctx, domain.LLMDecision{
			RequestID: req.RequestID, Signature: req.Signature,
			SituationType: req.SituationType, AgentType: req.AgentType,
			Action: "1", Rationale: "operator always approves",
			ConfidentScore: 62, Status: "pending", CreatedAt: time.Now(),
		})
		if err != nil {
			return nil, err
		}
		return &domain.LLMDecision{
			ID: id, RequestID: req.RequestID, Action: "1",
			Rationale: "operator always approves", ConfidentScore: 62, Status: "pending",
		}, nil
	}

	ctx := context.Background()
	h.push("agent-cs", "blocked")
	var esc []domain.AuditRecord
	waitFor(t, 5*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if !strings.Contains(esc[0].Rationale, "llm confidence 62/100") {
		t.Errorf("escalation rationale should carry the confident score, got %q", esc[0].Rationale)
	}
	if !strings.Contains(esc[0].Rationale, "[llm_low_confidence]") {
		t.Errorf("below-threshold reject expected, got %q", esc[0].Rationale)
	}
	// The score is also captured as a structured field on the audit row, not
	// only embedded in the rationale prose.
	if esc[0].LLMConfidence == nil || *esc[0].LLMConfidence != 62 {
		t.Errorf("escalation LLMConfidence = %v, want 62", esc[0].LLMConfidence)
	}
}

func TestAutoActConfidenceThresholdGate(t *testing.T) {
	// The LLM decision auto-acts only when its confidence meets the operator's
	// threshold; below it (or with no reported score) the situation escalates
	// with [llm_low_confidence].
	cases := []struct {
		name      string
		threshold int
		score     int
		promote   bool
	}{
		{"above threshold promotes", 50, 80, true},
		{"at threshold promotes (inclusive)", 70, 70, true},
		{"below threshold escalates", 70, 40, false},
		{"reported 0 promotes at threshold 0", 0, 0, true},
		{"unreported (-1) escalates even at threshold 0", 0, -1, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := fmt.Sprintf("[llm]\ncommand = [\"fake\"]\nauto_act_confidence_threshold = %d\ntimeout_seconds = 5\n", tc.threshold)
			h := newHarness(t, cfg)
			h.herdr.setPane(approvalPane)
			h.llm.configured = true
			h.llm.consult = func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
				dec := domain.LLMDecision{
					RequestID: req.RequestID, Signature: req.Signature,
					SituationType: req.SituationType, AgentType: req.AgentType,
					Action: "1", Rationale: "matches operator", ConfidentScore: tc.score,
					Status: "pending", CreatedAt: time.Now(),
				}
				id, _ := h.raw.InsertLLMDecision(ctx, dec)
				dec.ID = id
				return &dec, nil
			}

			ctx := context.Background()
			h.push("agent-thr", "blocked")
			if tc.promote {
				waitFor(t, 5*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })
				if got := h.herdr.sentInputs()[0]; got != "1" {
					t.Errorf("promoted action = %q, want \"1\"", got)
				}
				return
			}
			waitFor(t, 5*time.Second, func() bool {
				esc, _ := h.raw.PendingEscalations(ctx)
				return len(esc) == 1
			})
			if len(h.herdr.sentInputs()) != 0 {
				t.Fatalf("below-threshold decision must not act, sent %v", h.herdr.sentInputs())
			}
			esc, _ := h.raw.PendingEscalations(ctx)
			if !strings.Contains(esc[0].Rationale, "[llm_low_confidence]") {
				t.Errorf("expected llm_low_confidence escalation, got %q", esc[0].Rationale)
			}
			// The structured LLM score on the escalation row follows the
			// not-reported convention: an unreported score (-1) must land as
			// nil, NOT a stored -1; a reported-but-low score is kept verbatim.
			got := esc[0].LLMConfidence
			if tc.score < 0 {
				if got != nil {
					t.Errorf("unreported score must store nil LLMConfidence, got %v", *got)
				}
			} else if got == nil || *got != tc.score {
				t.Errorf("escalation LLMConfidence = %v, want %d", got, tc.score)
			}
		})
	}
}

type atomicString struct {
	mu sync.Mutex
	v  string
}

func (a *atomicString) set(v string) { a.mu.Lock(); a.v = v; a.mu.Unlock() }
func (a *atomicString) get() string  { a.mu.Lock(); defer a.mu.Unlock(); return a.v }

func TestLLMFailureEscalates(t *testing.T) {
	// Pin approval = 0.8 so the seeded 0.73 history stays below threshold and
	// takes the consult path (the default dropped to 0.70 in c8b3e82).
	cfg := "[llm]\ncommand = [\"fake\"]\nauto_act_confidence_threshold = 0\ntimeout_seconds = 1\n[confidence_thresholds]\napproval = 0.8\n"
	h := newHarness(t, cfg)
	h.herdr.setPane(approvalPane)
	h.llm.configured = true
	h.llm.consult = func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
		return nil, errors.New("llm timeout after 1s without submit_decision")
	}

	ctx := context.Background()
	s := classifierForTest().Classify("claude", "blocked", approvalPane)
	sig := domain.ComputeSignature(s)
	// Mostly-consistent history: above the variance guard's floor but below
	// the approval threshold, so the daemon takes the LLM consult path.
	for i, a := range []string{"1", "1", "1", "1", "2"} {
		h.raw.RecordDecision(ctx, domain.DecisionRecord{
			Signature: sig.Signature, SituationType: domain.SituationApproval,
			AgentType: "claude", ChosenAction: a, Source: domain.SourceOperator,
			CreatedAt: time.Now().Add(time.Duration(i) * time.Second),
		})
	}
	h.raw.UpsertSignature(ctx, domain.SignatureState{
		Signature: sig.Signature, SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeAutonomous, UpdatedAt: time.Now(),
	})

	h.push("agent-14", "blocked")
	waitFor(t, 5*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("LLM failure must escalate, not act")
	}
	esc, _ := h.raw.PendingEscalations(ctx)
	if !contains(esc[0].Rationale, "llm") && !contains(esc[0].Rationale, "LLM") {
		t.Errorf("escalation should cite the LLM failure: %+v", esc[0])
	}
}

func TestRetryLLMReDrivesConsultAsFreshEscalation(t *testing.T) {
	// A failed consult leaves a retryable escalation; a queued retry re-drives
	// a fresh consult against the agent's live pane. Even a high-confidence
	// result returns to the operator as a new escalation instead of auto-acting.
	cfg := "[llm]\ncommand = [\"fake\"]\nauto_act_confidence_threshold = 50\ntimeout_seconds = 5\n"
	h := newHarness(t, cfg)
	h.herdr.setPane(approvalPane)
	h.llm.configured = true

	var mu sync.Mutex
	calls := 0
	h.llm.consult = func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			// First consult times out → the escalation the operator retries.
			return nil, errors.New("llm timeout after 5s without submit_decision")
		}
		// The retry consult submits with high confidence, but retry intent forces
		// the result back to human review.
		id, _ := h.raw.InsertLLMDecision(ctx, domain.LLMDecision{
			RequestID: req.RequestID, Signature: req.Signature,
			SituationType: req.SituationType, AgentType: req.AgentType,
			Action: "@noop", Rationale: "no reply is needed", ConfidentScore: 99, Status: "pending", CreatedAt: time.Now(),
		})
		return &domain.LLMDecision{ID: id, RequestID: req.RequestID, Action: "@noop",
			Rationale: "no reply is needed", ConfidentScore: 99, Status: "pending"}, nil
	}

	ctx := context.Background()
	// Brand-new signature + configured LLM → consult path.
	h.push("agent-retry", "blocked")
	var esc []domain.AuditRecord
	waitFor(t, 5*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if !domain.IsRetryableLLMEscalation(&esc[0]) {
		t.Fatalf("first consult should leave a retryable LLM escalation, got %q", esc[0].Rationale)
	}
	// The failed consult cleared its pending request (the guard is reset on
	// every outcome path, including the failure branch), so a retry is allowed.
	if pending, _ := h.raw.HasPendingLLMConsult(ctx, "agent-retry"); pending {
		t.Fatal("a resolved (failed) consult must not leave a pending request")
	}

	// The agent is still live on its pane: queue a retry and nudge.
	h.herdr.setAgents([]domain.AgentTransition{{AgentID: "agent-retry", PaneID: "agent-retry", Status: "blocked"}})
	if _, err := h.raw.InsertLLMRetry(ctx, esc[0].ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := control.Nudge(ctx, h.ctlPath, control.KindReload); err != nil {
		t.Fatal(err)
	}

	// The retry re-drove the consult and created a distinct review item.
	var fresh domain.AuditRecord
	waitFor(t, 5*time.Second, func() bool {
		pending, _ := h.raw.PendingEscalations(ctx)
		for _, row := range pending {
			if row.AgentID == "agent-retry" && row.ID != esc[0].ID {
				fresh = row
				return true
			}
		}
		return false
	})
	if got := h.herdr.sentInputs(); len(got) != 0 {
		t.Fatalf("retry result must not auto-act, sent inputs: %q", got)
	}
	if fresh.Suggestion != "LLM suggested: "+domain.ActionNoopSuggestion {
		t.Errorf("fresh escalation suggestion = %q, want a no-reply suggestion", fresh.Suggestion)
	}
	if !strings.Contains(fresh.Rationale, "["+string(domain.ReasonLLMRetry)+"]") ||
		!strings.Contains(fresh.Rationale, fmt.Sprintf("#%d", esc[0].ID)) ||
		!strings.Contains(fresh.Rationale, "no reply is needed") {
		t.Errorf("fresh escalation should identify its retry source, got %q", fresh.Rationale)
	}
	if original, _ := h.raw.GetAudit(ctx, esc[0].ID); original == nil || original.Status != "retried" {
		t.Errorf("accepted retry must retire its source escalation, got %+v", original)
	}
}

func TestRetryLLMOutcomeNeverAutoActs(t *testing.T) {
	// Exercise the promotion boundary without starting Run (and therefore
	// without a control socket): retry provenance must override a high model
	// confidence and turn @noop into a fresh, reviewable escalation.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[llm]\nauto_act_confidence_threshold = 50\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err := store.Open(filepath.Join(dir, "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	fh := &fakeHerdr{}
	fh.setAgents([]domain.AgentTransition{{
		AgentID: "agent-retry-boundary", PaneID: "pane-retry-boundary",
		AgentType: "claude", Status: "blocked",
	}})
	d, err := New(Options{ConfigPath: cfgPath, Store: raw, Herdr: fh, LLM: &fakeLLM{}})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	s := domain.Situation{
		Type: domain.SituationApproval, AgentID: "agent-retry-boundary",
		AgentType: "claude", PaneID: "pane-retry-boundary", Status: "blocked",
		Content: approvalPane, RetryAuditID: 297,
	}
	sig := domain.ComputeSignature(s)
	request := domain.LLMRequest{
		RequestID: "retry-boundary-request", AgentID: s.AgentID,
		Signature: sig.Signature, SituationType: s.Type, AgentType: s.AgentType,
		RetryAuditID: 297,
	}
	decisionID, err := raw.InsertLLMDecision(ctx, domain.LLMDecision{
		RequestID: request.RequestID, Signature: sig.Signature,
		SituationType: s.Type, AgentType: s.AgentType,
		Action: "@noop", Rationale: "no reply is needed", ConfidentScore: 99,
		Status: "pending", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	d.handleLLMOutcome(ctx, llmOutcome{
		situation: s, sig: sig, request: request,
		decision: &domain.LLMDecision{
			ID: decisionID, RequestID: request.RequestID, Action: "@noop",
			Rationale: "no reply is needed", ConfidentScore: 99, Status: "pending",
		},
	})

	if got := fh.sentInputs(); len(got) != 0 {
		t.Fatalf("retry result auto-acted, sent inputs: %q", got)
	}
	pending, err := raw.PendingEscalations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("retry result created %d pending escalations, want 1: %+v", len(pending), pending)
	}
	if pending[0].Suggestion != "LLM suggested: "+domain.ActionNoopSuggestion {
		t.Errorf("retry suggestion = %q, want no-reply suggestion", pending[0].Suggestion)
	}
	if !strings.Contains(pending[0].Rationale, "[llm_retry]") ||
		!strings.Contains(pending[0].Rationale, "#297") ||
		!strings.Contains(pending[0].Rationale, "no reply is needed") {
		t.Errorf("retry rationale lost provenance or fresh reasoning: %q", pending[0].Rationale)
	}
}

func TestRetryLLMGuardSkipsWhileConsultInFlight(t *testing.T) {
	// The retry must never stack onto a consult that is still running: with a
	// pending llm_requests row for the agent, the retry short-circuits BEFORE
	// resolving the pane, and is still drained from the queue.
	h := newHarness(t, "")
	ctx := context.Background()
	id, _ := h.raw.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "agent-busy", Signature: "sig", Trigger: "agent-status: blocked",
		SituationType: domain.SituationApproval, Action: "escalated",
		Rationale: "[llm_timeout] llm timeout", Status: "escalated", CreatedAt: time.Now(),
	})
	if _, err := h.raw.StageLLMRequest(ctx, domain.LLMRequest{
		RequestID: "req-agent-busy-1", Signature: "sig", SituationType: domain.SituationApproval,
		AgentType: "claude", AgentID: "agent-busy", ContextJSON: "{}", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	h.herdr.setAgents([]domain.AgentTransition{{AgentID: "agent-busy", PaneID: "agent-busy", Status: "blocked"}})

	if _, err := h.raw.InsertLLMRetry(ctx, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	// Drain directly for determinism. ListAgents is the guard's witness: a
	// retry resolves an agent's pane through it, so a skipped retry adds no
	// call. The startup attention reconcile (#49) also calls ListAgents once,
	// so measure the DELTA around processLLMRetries rather than an absolute
	// count — after waiting for that one reconcile call to land.
	waitFor(t, 2*time.Second, func() bool { return h.herdr.listAgentsCallCount() >= 1 })
	base := h.herdr.listAgentsCallCount()
	h.daemon.processLLMRetries(ctx)

	if n := h.herdr.listAgentsCallCount() - base; n != 0 {
		t.Errorf("retry must not resolve the pane while a consult is in flight; ListAgents called %d extra time(s)", n)
	}
	if q, _ := h.raw.UnprocessedLLMRetries(ctx); len(q) != 0 {
		t.Errorf("a skipped retry should still be drained, got %+v", q)
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("a guarded retry must not send anything")
	}
	if original, _ := h.raw.GetAudit(ctx, id); original == nil || original.Status != "escalated" {
		t.Errorf("a guarded retry must leave its source escalation pending, got %+v", original)
	}

	// Once the consult resolves, a fresh retry is allowed to resolve the pane.
	if err := h.raw.UpdateLLMRequestStatus(ctx, "req-agent-busy-1", "done"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.raw.InsertLLMRetry(ctx, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	base = h.herdr.listAgentsCallCount()
	h.daemon.processLLMRetries(ctx)
	if n := h.herdr.listAgentsCallCount() - base; n == 0 {
		t.Error("after the consult resolved, the retry should resolve the agent's pane")
	}
	if original, _ := h.raw.GetAudit(ctx, id); original == nil || original.Status != "retried" {
		t.Errorf("accepted retry must retire its source escalation, got %+v", original)
	}
}

func TestRetryLLMTransientPendingCheckFailureStaysQueued(t *testing.T) {
	h := newHarness(t, "")
	ctx := context.Background()
	id, err := h.raw.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "agent-transient", Signature: "sig", Trigger: "agent-status: blocked",
		SituationType: domain.SituationApproval, Action: "escalated",
		Rationale: "[llm_timeout] llm timeout", Status: "escalated", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.raw.InsertLLMRetry(ctx, id, time.Now()); err != nil {
		t.Fatal(err)
	}

	h.store.(*failingStore).setFailPending(true)
	h.daemon.processLLMRetries(ctx)
	if q, _ := h.raw.UnprocessedLLMRetries(ctx); len(q) != 1 || q[0].AuditID != id {
		t.Errorf("transient pending-check failure must preserve the queued retry, got %+v", q)
	}
	if original, _ := h.raw.GetAudit(ctx, id); original == nil || original.Status != "escalated" {
		t.Errorf("transient retry failure must leave its source pending, got %+v", original)
	}
}

func TestRetryLLMAgentGoneNotifies(t *testing.T) {
	// A retry for an agent that is no longer present notifies the operator and
	// takes no action, but is still drained.
	h := newHarness(t, "")
	ctx := context.Background()
	id, _ := h.raw.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "agent-ghost", Signature: "sig", Trigger: "agent-status: blocked",
		SituationType: domain.SituationApproval, Action: "escalated",
		Rationale: "[llm_no_submit] llm exited without submitting", Status: "escalated", CreatedAt: time.Now(),
	})
	// No live agents (setAgents left empty) and no pending consult.
	if _, err := h.raw.InsertLLMRetry(ctx, id, time.Now()); err != nil {
		t.Fatal(err)
	}
	before := len(h.herdr.notified())
	h.daemon.processLLMRetries(ctx)

	if n := h.herdr.listAgentsCallCount(); n == 0 {
		t.Fatal("retry should attempt to resolve the (now absent) agent's pane")
	}
	if len(h.herdr.notified()) <= before {
		t.Error("a retry for a vanished agent should notify the operator")
	}
	if q, _ := h.raw.UnprocessedLLMRetries(ctx); len(q) != 0 {
		t.Errorf("a retry for a gone agent should still be drained, got %+v", q)
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("no send for a vanished agent")
	}
	if original, _ := h.raw.GetAudit(ctx, id); original == nil || original.Status != "escalated" {
		t.Errorf("a retry for a vanished agent was not accepted and must stay pending, got %+v", original)
	}
}

// TestRetryLLMRefreshesLiveHerdrStatus proves the retry re-drives with herdr's
// CURRENT status/type from `agent list`, not a fabricated "blocked". The
// original escalation was recorded while herdr reported "blocked"; by retry
// time the agent has moved on and herdr reports "done" with type "claude". The
// re-driven escalation must render that live status (and carry the live agent
// type), so a stale/fabricated status never leaks onto a retry.
func TestRetryLLMRefreshesLiveHerdrStatus(t *testing.T) {
	// No [llm] section → llm.configured is false, so the re-driven capture
	// escalates deterministically (no consult branch) and we can assert the
	// resulting trigger.
	h := newHarness(t, "")
	ctx := context.Background()

	// Seed a retryable LLM escalation captured earlier at status "blocked".
	seed, err := h.raw.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "agent-r", Signature: "sig", Trigger: "agent-status: blocked",
		SituationType: domain.SituationApproval, Action: "escalated",
		Rationale: "[llm_timeout] llm timeout", Status: "escalated", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Live herdr snapshot at retry time: the agent has moved on to "done" and
	// its type is known. A pane is present for the re-classification read.
	h.herdr.setPane(approvalPane)
	h.herdr.setAgents([]domain.AgentTransition{
		{AgentID: "agent-r", PaneID: "agent-r", AgentType: "claude", Status: "done"},
	})

	if _, err := h.raw.InsertLLMRetry(ctx, seed, time.Now()); err != nil {
		t.Fatal(err)
	}
	h.daemon.processLLMRetries(ctx)

	// The retry re-drives capture→classify→escalate on the live status. A new
	// escalation appears whose trigger reflects herdr's REAL status ("done"),
	// never the fabricated "blocked". Using "blocked" here (as the old code
	// did) would have produced another "agent-status: blocked" row instead.
	var redriven domain.AuditRecord
	waitFor(t, 5*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		for _, e := range esc {
			if e.ID != seed && e.AgentID == "agent-r" {
				redriven = e
				return true
			}
		}
		return false
	})
	if redriven.Trigger != "agent-status: done" {
		t.Errorf("re-driven escalation trigger = %q, want %q (herdr's live status)",
			redriven.Trigger, "agent-status: done")
	}
	// The live agent type must propagate too (empty type would fall back to
	// "unknown" and break Claude's structural detectors / signature lookup).
	if redriven.AgentType != "claude" {
		t.Errorf("re-driven escalation agent type = %q, want \"claude\" (live from agent list)",
			redriven.AgentType)
	}
	if original, _ := h.raw.GetAudit(ctx, seed); original == nil || original.Status != "retried" {
		t.Errorf("re-driven retry must retire its source escalation, got %+v", original)
	}
}

func contains(s, sub string) bool { return strings.Contains(s, sub) }

func TestAgentNamedOnDiscoveryAndWorking(t *testing.T) {
	// A brand-new agent must get its short name the moment it is seen —
	// on a "detected" discovery event or a "working" transition — not only
	// when it first needs attention.
	h := newHarness(t, "")
	ctx := context.Background()

	h.push("w23:p5", "detected")
	waitFor(t, 2*time.Second, func() bool {
		names, _ := h.raw.AgentNames(ctx)
		return names["w23:p5"] != ""
	})

	h.push("w24:p1", "working")
	waitFor(t, 2*time.Second, func() bool {
		names, _ := h.raw.AgentNames(ctx)
		return names["w24:p1"] != ""
	})

	// Names are two-word adjective-animal slugs, and a detected event never
	// triggers any automated action.
	names, _ := h.raw.AgentNames(ctx)
	for _, id := range []string{"w23:p5", "w24:p1"} {
		if !strings.Contains(names[id], "-") {
			t.Errorf("agent %s name %q should be a two-word slug", id, names[id])
		}
	}
	if inputs := h.herdr.sentInputs(); len(inputs) != 0 {
		t.Errorf("discovery must not cause sends, got %v", inputs)
	}
}

// captureConsultContext wires the fake LLM to record req.ContextJSON and
// fail the consult (the escalation path is not under test here).
func captureConsultContext(h *harness) *atomicString {
	var captured atomicString
	h.llm.configured = true
	h.llm.consult = func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
		captured.set(req.ContextJSON)
		return nil, errors.New("consult not under test")
	}
	return &captured
}

func decodeContext(t *testing.T, raw string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatalf("context JSON unparseable: %v (%s)", err, raw)
	}
	return m
}

func TestConsultContextCarriesLocationCwdAndDeepExcerpt(t *testing.T) {
	// The consult context must hand the LLM the agent's herdr location
	// (workspace/tab/pane ids), the pane cwd, and a pane excerpt sourced
	// from a deeper read than the classification snapshot.
	h := newHarness(t, "")
	captured := captureConsultContext(h)
	filler := strings.Repeat("compiling module alpha beta gamma\n", 200) // ~6800 chars
	h.herdr.setPane(filler + approvalPane)
	h.herdr.mu.Lock()
	h.herdr.paneInfo = domain.PaneInfo{
		PaneID: "w2:p7", TabID: "w2:t3", WorkspaceID: "w2",
		Cwd: "/home/op/project", ForegroundCwd: "/home/op/project/sub",
		AgentSessionID: "ba9a6f5a-ca6a-49dc-bcec-d4869ba97851",
	}
	h.herdr.mu.Unlock()

	// Fresh signature + configured LLM → consult (no seeding needed).
	h.events.ch <- domain.AgentTransition{
		AgentID: "w2:p7", PaneID: "w2:p7", TabID: "w2:t3", WorkspaceID: "w2",
		AgentType: "claude", Status: "blocked",
	}
	waitFor(t, 5*time.Second, func() bool { return captured.get() != "" })

	m := decodeContext(t, captured.get())
	for key, want := range map[string]string{
		"workspace_id":     "w2",
		"tab_id":           "w2:t3",
		"pane_id":          "w2:p7",
		"agent_id":         "w2:p7",
		"agent_session_id": "ba9a6f5a-ca6a-49dc-bcec-d4869ba97851",
		"cwd":              "/home/op/project",
		"foreground_cwd":   "/home/op/project/sub",
	} {
		if got, _ := m[key].(string); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	// agent_name carries the agent's resolved short name (for {agent_name}).
	wantName, _ := h.raw.EnsureAgentName(context.Background(), "w2:p7")
	if got, _ := m["agent_name"].(string); got == "" || got != wantName {
		t.Errorf("agent_name = %q, want resolved short name %q", got, wantName)
	}
	excerpt, _ := m["pane_excerpt"].(string)
	if len(excerpt) != 5000 {
		t.Errorf("pane_excerpt length = %d, want the 5000-char default", len(excerpt))
	}
	if !strings.Contains(excerpt, "Do you want to proceed?") {
		t.Error("pane_excerpt must keep the tail of the pane")
	}
	// The deep read asks for pane_excerpt_chars/10 lines; the shallow
	// classification read keeps the PaneReadLines default.
	lines := h.herdr.readLineCalls()
	if len(lines) < 1 || lines[0] != 50 {
		t.Errorf("classification read should request 50 lines, got calls %v", lines)
	}
	if len(lines) < 2 || lines[len(lines)-1] != 500 {
		t.Errorf("deep read should request 500 lines, got calls %v", lines)
	}
}

func TestConsultContextExcerptSizeConfigurable(t *testing.T) {
	h := newHarness(t, "[llm]\ncommand = [\"fake\"]\npane_excerpt_chars = 300\n")
	captured := captureConsultContext(h)
	h.herdr.setPane(strings.Repeat("noise line for the excerpt budget\n", 40) + approvalPane)

	h.push("agent-ex", "blocked")
	waitFor(t, 5*time.Second, func() bool { return captured.get() != "" })

	m := decodeContext(t, captured.get())
	excerpt, _ := m["pane_excerpt"].(string)
	if len(excerpt) != 300 {
		t.Errorf("pane_excerpt length = %d, want the configured 300", len(excerpt))
	}
}

func TestConsultContextDegradesWithoutPaneInfo(t *testing.T) {
	// A failing `pane get` must not block the consult: location falls back
	// to the transition ids and cwd stays empty.
	h := newHarness(t, "")
	captured := captureConsultContext(h)
	h.herdr.setPane(approvalPane)
	h.herdr.mu.Lock()
	h.herdr.failPaneInfo = true
	h.herdr.mu.Unlock()

	h.events.ch <- domain.AgentTransition{
		AgentID: "w3:p1", PaneID: "w3:p1", TabID: "w3:t1", WorkspaceID: "w3",
		AgentType: "claude", Status: "blocked",
	}
	waitFor(t, 5*time.Second, func() bool { return captured.get() != "" })

	m := decodeContext(t, captured.get())
	if got, _ := m["cwd"].(string); got != "" {
		t.Errorf("cwd should degrade to empty, got %q", got)
	}
	if got, _ := m["tab_id"].(string); got != "w3:t1" {
		t.Errorf("tab_id should come from the transition, got %q", got)
	}
}

func TestConsultContextFallsBackToClassificationSnapshot(t *testing.T) {
	// When the deep read fails, the excerpt falls back to the (shallow)
	// classification snapshot instead of aborting the consult.
	h := newHarness(t, "")
	captured := captureConsultContext(h)
	h.herdr.setPane(approvalPane)
	h.herdr.mu.Lock()
	h.herdr.failReadOver = 50 // classification read (50 lines) passes, deep read fails
	h.herdr.mu.Unlock()

	h.push("agent-fb", "blocked")
	waitFor(t, 5*time.Second, func() bool { return captured.get() != "" })

	m := decodeContext(t, captured.get())
	if excerpt, _ := m["pane_excerpt"].(string); excerpt != approvalPane {
		t.Errorf("excerpt should fall back to the classification snapshot, got %q", excerpt)
	}
}

// inspectorlessHerdr exposes only the base HerdrPort surface, hiding the
// fake's PaneInfo to exercise the optional-InspectorPort degradation.
type inspectorlessHerdr struct{ f *fakeHerdr }

func (h inspectorlessHerdr) Send(ctx context.Context, paneID, input string) error {
	return h.f.Send(ctx, paneID, input)
}

func (h inspectorlessHerdr) ReadPane(ctx context.Context, paneID string, lines int) (string, error) {
	return h.f.ReadPane(ctx, paneID, lines)
}

func (h inspectorlessHerdr) ListAgents(ctx context.Context) ([]domain.AgentTransition, error) {
	return h.f.ListAgents(ctx)
}

func TestConsultContextWithoutInspectorPort(t *testing.T) {
	// An adapter without the optional InspectorPort still consults: ids
	// come from the transition and cwd stays empty.
	h := newHarnessWrapped(t, "", func(f *fakeHerdr) ports.HerdrPort {
		return inspectorlessHerdr{f}
	})
	captured := captureConsultContext(h)
	h.herdr.setPane(approvalPane)

	h.events.ch <- domain.AgentTransition{
		AgentID: "w4:p1", PaneID: "w4:p1", TabID: "w4:t2", WorkspaceID: "w4",
		AgentType: "claude", Status: "blocked",
	}
	waitFor(t, 5*time.Second, func() bool { return captured.get() != "" })

	m := decodeContext(t, captured.get())
	if got, _ := m["cwd"].(string); got != "" {
		t.Errorf("cwd must stay empty without InspectorPort, got %q", got)
	}
	if got, _ := m["tab_id"].(string); got != "w4:t2" {
		t.Errorf("tab_id should come from the transition, got %q", got)
	}
	if got, _ := m["workspace_id"].(string); got != "w4" {
		t.Errorf("workspace_id should come from the transition, got %q", got)
	}
}

func TestTailTrimsAtRuneBoundary(t *testing.T) {
	if got := tail("hello", 10); got != "hello" {
		t.Errorf("short input must pass through, got %q", got)
	}
	if got := tail("abcdef", 3); got != "def" {
		t.Errorf("ascii cut = %q, want \"def\"", got)
	}
	// A 4-byte budget on "héllo" lands inside the 2-byte é: the leading
	// continuation byte must be skipped, never emitted.
	if got := tail("héllo", 4); got != "llo" {
		t.Errorf("mid-rune cut = %q, want \"llo\"", got)
	}
	if got := tail("héllo", 5); got != "éllo" {
		t.Errorf("boundary cut = %q, want \"éllo\"", got)
	}
	if got := tail(strings.Repeat("界", 10), 7); !utf8.ValidString(got) {
		t.Errorf("tail must never emit invalid UTF-8, got %q", got)
	}
}

func TestTruncateTailRunesKeepsBottomContext(t *testing.T) {
	if got := truncateTailRunes("short", 10); got != "short" {
		t.Errorf("short input must pass through, got %q", got)
	}
	if got := truncateTailRunes("abcdef", 3); got != "…def" {
		t.Errorf("tail cut = %q, want %q", got, "…def")
	}
	if got := truncateTailRunes("top界界bottom", 8); got != "…界界bottom" {
		t.Errorf("rune-safe tail cut = %q, want %q", got, "…界界bottom")
	}
}

func TestStoredSituationSnapshotsKeepBottomContext(t *testing.T) {
	h := newHarness(t, "")
	pane := "TOP-SCROLLBACK-MARKER\n" + strings.Repeat("old shell output 界\n", 400) + approvalPane
	h.herdr.setPane(pane)

	h.push("agent-tail-snapshot", "blocked")
	ctx := context.Background()
	var current domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		escalations, _ := h.raw.PendingEscalations(ctx)
		if len(escalations) == 0 {
			return false
		}
		current = escalations[0]
		return true
	})

	original, err := h.raw.GetSignatureSnapshot(ctx, current.Signature)
	if err != nil {
		t.Fatalf("original situation: %v", err)
	}
	for label, got := range map[string]string{
		"Current situation":  current.PaneExcerpt,
		"Original situation": original,
	} {
		if !strings.HasPrefix(got, "…") || !strings.HasSuffix(got, approvalPane) {
			t.Errorf("%s must retain the bottom of oversized context, got %q", label, got)
		}
		if strings.Contains(got, "TOP-SCROLLBACK-MARKER") {
			t.Errorf("%s retained the top of oversized context", label)
		}
		if n := len([]rune(got)); n != snapshotMaxRunes+1 {
			t.Errorf("%s length = %d runes, want %d including marker", label, n, snapshotMaxRunes+1)
		}
	}
}

// Every classified situation records the pane snapshot its signature was
// first seen with (rule provenance); later differing renders never
// overwrite the original.
func TestSignatureSnapshotRecordedOnFirstSighting(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(approvalPane)
	sig := h.seedAutonomous(approvalPane, domain.SituationApproval, "1")

	h.push("agent-snap", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 1 })

	ctx := context.Background()
	snap, err := h.raw.GetSignatureSnapshot(ctx, sig)
	if err != nil || !contains(snap, "Do you want to proceed?") {
		t.Fatalf("snapshot should hold the classification pane, got %q err=%v", snap, err)
	}

	// A second transition with slightly different content (same signature —
	// options unchanged) must keep the original snapshot.
	h.herdr.setPane("EXTRA NARRATION\n" + approvalPane)
	h.push("agent-snap", "blocked")
	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.sentInputs()) == 2 })
	snap2, _ := h.raw.GetSignatureSnapshot(ctx, sig)
	if snap2 != snap {
		t.Errorf("later sighting must not overwrite the original snapshot")
	}
}

// --- Claude "Select remote environment" picker (remote sub-agent launch) ---

// remoteEnvPane is a live capture shape: Herdr reports the pane IDLE while
// this modal stands, so it classifies via the parked-approval exception.
const remoteEnvPane = `● 2 background agents launched (↓ to manage)
▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔▔
   Select remote environment

   Configure environments at: https://claude.ai/code

   ❯ 1. herdr-auto-pilot (env_01F41H1jxkGrT2zj55CqE4WQ) ✔
     2. myspec-monorepo (env_01CASfztpZp7mYRJPK41sGvK)
     3. Full-access (env_011CUW5BKtc4vkq5q1uSp7MY)
     4. Default (env_011CUKn5Aj1q6ujg5PFvEhTE)

   Enter to select · Esc to cancel
`

// remoteEnvPaneCaret3 is the same picker after a "3" keystroke under the
// caret-only binding (digit moves ❯, Enter commits).
const remoteEnvPaneCaret3 = `   Select remote environment

   Configure environments at: https://claude.ai/code

     1. herdr-auto-pilot (env_01F41H1jxkGrT2zj55CqE4WQ) ✔
     2. myspec-monorepo (env_01CASfztpZp7mYRJPK41sGvK)
   ❯ 3. Full-access (env_011CUW5BKtc4vkq5q1uSp7MY)
     4. Default (env_011CUKn5Aj1q6ujg5PFvEhTE)

   Enter to select · Esc to cancel
`

const remoteEnvClosedPane = "● Environment selected. Launching remote agent…\n"

// The headline regression: the picker at IDLE status must classify as an
// approval and raise an escalation — before this support it classified idle
// and was dismissed as over_masked, leaving the agent silently blocked.
func TestRemoteEnvPickerAtIdleEscalatesAsApproval(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(remoteEnvPane)

	h.push("agent-env", "idle")

	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	esc, _ := h.raw.PendingEscalations(context.Background())
	if esc[0].SituationType != domain.SituationApproval {
		t.Fatalf("situation = %s, want approval", esc[0].SituationType)
	}
	if !strings.HasPrefix(esc[0].Signature, "approval:") {
		t.Errorf("signature = %q, want an approval signature", esc[0].Signature)
	}
	if strings.Contains(esc[0].Rationale, "over_masked") {
		t.Errorf("picker must not be dismissed as over_masked: %+v", esc[0])
	}
	if len(h.herdr.sentInputs()) != 0 || len(h.herdr.keysSent()) != 0 {
		t.Fatal("a first sighting must escalate, not answer")
	}
}

// A graduated rule answers the picker adaptively via verified keystrokes —
// here the caret-only binding: the digit moves ❯, Enter commits. The learned
// LABEL is what history stores; the live digit is derived per delivery.
func TestAutoActDeliversRemoteEnvSelectionAdaptively(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(remoteEnvPane)
	h.seedAutonomous(remoteEnvPane, domain.SituationApproval, "Full-access (env_011CUW5BKtc4vkq5q1uSp7MY)")
	h.herdr.mu.Lock()
	h.herdr.keyScript = []string{"3", "enter"}
	h.herdr.keyScriptFrames = []string{remoteEnvPaneCaret3, remoteEnvClosedPane}
	h.herdr.mu.Unlock()

	h.push("agent-env-auto", "idle")

	waitFor(t, 3*time.Second, func() bool { return len(h.herdr.keysSent()) == 2 })
	if got := strings.Join(h.herdr.keysSent(), ","); got != "3,enter" {
		t.Errorf("keys = %q, want \"3,enter\"", got)
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Errorf("the picker must be answered with keystrokes, not a text send: %v", h.herdr.sentInputs())
	}
	audits, err := h.raw.AuditLog(context.Background(), 10)
	if err != nil || len(audits) == 0 {
		t.Fatalf("audit log: %v %v", audits, err)
	}
	if audits[0].Status != "auto" || !strings.HasPrefix(audits[0].Input, "Full-access") {
		t.Errorf("audit record mismatch: %+v", audits[0])
	}
}

// The cross-project backstop end to end: the picker's approval signature is
// global (verb-only), so a rule learned on another project's environment list
// resolves here — and its label matches nothing on the live menu. Delivery
// must refuse before any keystroke and flip the audit to escalated.
func TestAutoActRemoteEnvUnknownLabelEscalates(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(remoteEnvPane)
	h.seedAutonomous(remoteEnvPane, domain.SituationApproval, "other-project (env_01ZZZZZZZZZZZZZZZZZZZZZZZZ)")

	h.push("agent-env-x", "idle")

	waitFor(t, 3*time.Second, func() bool {
		audits, _ := h.raw.AuditLog(context.Background(), 10)
		return len(audits) > 0 && audits[0].Status == "escalated"
	})
	if got := h.herdr.keysSent(); len(got) != 0 {
		t.Fatalf("no keystroke may be sent for an unmappable label, got %v", got)
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatal("no text may be sent for an unmappable label")
	}
}

// The LLM promotion path answers the picker through the same adaptive
// deliverer — here the digit-commits binding (no Enter needed).
func TestLLMPromotionDeliversRemoteEnvSelection(t *testing.T) {
	cfg := "[llm]\ncommand = [\"fake\"]\nauto_act_confidence_threshold = 50\ntimeout_seconds = 5\n"
	h := newHarness(t, cfg)
	h.herdr.setPane(remoteEnvPane)
	h.herdr.mu.Lock()
	h.herdr.keyScript = []string{"2"}
	h.herdr.keyScriptFrames = []string{remoteEnvClosedPane}
	h.herdr.mu.Unlock()
	h.llm.configured = true
	h.llm.consult = func(ctx context.Context, req domain.LLMRequest) (*domain.LLMDecision, error) {
		id, _ := h.raw.InsertLLMDecision(ctx, domain.LLMDecision{
			RequestID: req.RequestID, Signature: req.Signature,
			SituationType: req.SituationType, AgentType: req.AgentType,
			Action: "myspec-monorepo (env_01CASfztpZp7mYRJPK41sGvK)", Rationale: "project default",
			ConfidentScore: 90, Status: "pending", CreatedAt: time.Now(),
		})
		return &domain.LLMDecision{ID: id, RequestID: req.RequestID,
			Action:    "myspec-monorepo (env_01CASfztpZp7mYRJPK41sGvK)",
			Rationale: "project default", ConfidentScore: 90, Status: "pending"}, nil
	}

	h.push("agent-env-llm", "idle")

	waitFor(t, 5*time.Second, func() bool { return len(h.herdr.keysSent()) == 1 })
	if got := h.herdr.keysSent()[0]; got != "2" {
		t.Errorf("key = %q, want the live menu digit \"2\"", got)
	}
	if len(h.herdr.sentInputs()) != 0 {
		t.Errorf("the picker must be answered with keystrokes, not a text send: %v", h.herdr.sentInputs())
	}

	// #175: the delivered picker decision must also create a shadow
	// signatures row (written after delivery, so wait rather than assert).
	ctx := context.Background()
	var st *domain.SignatureState
	waitFor(t, 3*time.Second, func() bool {
		audits, _ := h.raw.AuditLog(ctx, 5)
		if len(audits) == 0 {
			return false
		}
		st, _ = h.raw.GetSignature(ctx, audits[0].Signature)
		return st != nil
	})
	if st.Mode != domain.ModeShadow || st.DecisionFloorID != 0 {
		t.Errorf("LLM-created row must be a fresh shadow state: %+v", st)
	}
}

// A keystroke-less adapter must fail CLOSED on the picker: the plain text
// send would type the literal label + Enter, and under the caret binding
// Enter commits whatever option the caret rests on — so the daemon escalates
// instead of falling through.
func TestAutoActRemoteEnvWithoutKeystrokesEscalates(t *testing.T) {
	h := newHarnessWrapped(t, "", func(f *fakeHerdr) ports.HerdrPort {
		return inspectorlessHerdr{f}
	})
	h.herdr.setPane(remoteEnvPane)
	h.seedAutonomous(remoteEnvPane, domain.SituationApproval, "Full-access (env_011CUW5BKtc4vkq5q1uSp7MY)")

	h.push("agent-env-nokeys", "idle")

	waitFor(t, 3*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(context.Background())
		return len(esc) == 1
	})
	if len(h.herdr.sentInputs()) != 0 {
		t.Fatalf("no text may be sent without verified keystrokes, sent %v", h.herdr.sentInputs())
	}
	if len(h.herdr.keysSent()) != 0 {
		t.Fatalf("no keystroke path exists on this adapter, sent %v", h.herdr.keysSent())
	}
}

// The sqlite task-source provider is an OPTIONAL store capability the daemon
// type-asserts for (ports.TaskListStore). failingStore embeds the StorePort
// INTERFACE, so without these forwarders the assertion fails and the provider
// is silently off across the whole suite — the trap CLAUDE.md documents for
// every type-asserted capability.
func (f *failingStore) ReadTaskList(ctx context.Context, nodeID, name string) (domain.StoredTaskList, error) {
	return f.StorePort.(ports.TaskListStore).ReadTaskList(ctx, nodeID, name)
}

func (f *failingStore) MutateTaskList(ctx context.Context, nodeID, name string, now time.Time,
	fn func(string) (string, error)) (string, error) {
	return f.StorePort.(ports.TaskListStore).MutateTaskList(ctx, nodeID, name, now, fn)
}

func (f *failingStore) EnsureTaskList(ctx context.Context, nodeID, name, agentName, initial string, now time.Time) (bool, error) {
	return f.StorePort.(ports.TaskListStore).EnsureTaskList(ctx, nodeID, name, agentName, initial, now)
}

func (f *failingStore) ListTaskLists(ctx context.Context) ([]domain.StoredTaskList, error) {
	return f.StorePort.(ports.TaskListStore).ListTaskLists(ctx)
}

// TestIdleTaskGenDropsTasksNamingAnotherAgent: the generator treats the pane as
// ground truth, and the pane routinely carries a SIBLING's name — every
// hand-out hap sends renders "hap task <name> list" into it — so it proposed
// work naming an agent the task was not for (#508). Neither outbound screen can
// catch that: both are never-auto patterns plus the irreversible heuristic, and
// the operator's own confirm is screened by nothing at all. The clean task must
// survive, and the rationale must name the agent that was dropped.
func TestIdleTaskGenDropsTasksNamingAnotherAgent(t *testing.T) {
	h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return "- Add the missing parser tests\n- Run `hap task wise-wombat list` to see the rest", nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	nameOtherAgent(t, h, "agent-other", "wise-wombat")

	h.push("agent-40", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	want := domain.SuggestTaskPrefix + "- Add the missing parser tests"
	if esc[0].Suggestion != want {
		t.Errorf("suggestion = %q, want %q", esc[0].Suggestion, want)
	}
	if !strings.Contains(esc[0].Rationale, "wise-wombat") {
		t.Errorf("rationale = %q, want it to name the dropped agent", esc[0].Rationale)
	}
	// Belt and braces: nothing the confirm path would write may name the other
	// agent, since that text is what a confirm --send types into the pane.
	confirmable := strings.TrimPrefix(esc[0].Suggestion, domain.SuggestTaskPrefix)
	for _, task := range domain.NormalizeGeneratedTasks(confirmable) {
		if strings.Contains(task, "wise-wombat") {
			t.Errorf("another agent's name survived into confirmable task %q", task)
		}
	}
}

// TestIdleTaskGenAllForeignTasksAreRetryableNotADecline pins the branch ORDER.
// A reply of "@noop" beside a foreign-name line strips to nothing with the
// decline flag set, so a guard placed after the decline branch never runs and
// the escalation reports "the model declined" — hiding the only fact worth
// knowing, and parking the agent on a noop rule it never asked for.
func TestIdleTaskGenAllForeignTasksAreRetryableNotADecline(t *testing.T) {
	h, _ := newHarnessTaskGen(t, "", func(ctx context.Context, req domain.TaskGenRequest) (string, error) {
		return "- @noop\n- Run `hap task wise-wombat list` and finish its items", nil
	})
	h.herdr.setPane("Task is complete.\n")

	ctx := context.Background()
	nameOtherAgent(t, h, "agent-other", "wise-wombat")

	h.push("agent-41", "idle")
	var esc []domain.AuditRecord
	waitFor(t, 3*time.Second, func() bool {
		esc, _ = h.raw.PendingEscalations(ctx)
		return len(esc) == 1
	})
	if strings.HasPrefix(esc[0].Suggestion, domain.SuggestTaskPrefix) {
		t.Errorf("a generation that named only another agent must not be confirmable, got %q", esc[0].Suggestion)
	}
	if esc[0].Suggestion == domain.ActionNoopSuggestion {
		t.Error("this is not a decline: the model answered, it just answered about another agent")
	}
	if !domain.IsRetryableLLMEscalation(&esc[0]) {
		t.Errorf("want a retryable escalation so `l: retry LLM` can re-ask, got rationale %q", esc[0].Rationale)
	}
	if !strings.Contains(esc[0].Rationale, "wise-wombat") {
		t.Errorf("rationale = %q, want it to name the agent that was proposed instead", esc[0].Rationale)
	}
}

// nameOtherAgent makes a SECOND agent known to this node under an exact name,
// so a test can put that name in a generation without guessing the generated
// one. Named before the agent under test is pushed, so the screening read
// cannot race it.
func nameOtherAgent(t *testing.T, h *harness, agentID, name string) {
	t.Helper()
	ctx := context.Background()
	if _, err := h.raw.EnsureAgentName(ctx, agentID); err != nil {
		t.Fatal(err)
	}
	if err := h.raw.RenameAgent(ctx, agentID, name); err != nil {
		t.Fatal(err)
	}
}
