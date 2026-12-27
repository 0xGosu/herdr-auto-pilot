package domain

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Claude's AskUserQuestion / plan-mode multi-tab MCQ form renders a tab
// header row naming one tab per question plus a final Submit entry. Two
// layouts are live in the field:
//
//	←  ☐ New name  ☐ Rename depth  ☒ Config compat  ✔ Submit  →   (to v2.1.33x)
//	Ask  New name   Rename depth   Config compat ✔   Submit       (v2.1.339)
//
// The legacy layout sits between arrows and marks each question ☐
// (unanswered) or ☒ (answered). Since Claude Code v2.1.339 (verified live
// 2026-12-08) the row opens with a bold "Ask" label, drops the
// arrows and the boxes, separates tabs by runs of spaces, marks an answered
// tab with a trailing " ✔", and shows the focused tab only in reverse video
// — which a plain-text read loses. Submit carries no mark there.
//
// Alongside the header the pane carries a footer that names tab navigation:
// "Tab/Arrow keys to navigate" on older builds, "Tab to switch questions"
// since v2.1.207, "←/→ to switch" since v2.1.339 — the last one on EVERY tab,
// Submit and multi-select tabs included. A legacy ONE-question form has
// nothing to switch to and renders the plain selection footer instead; on
// v2.1.339 a one-question form has no tab row at all ("Ask · Scope"). The pane
// shows ONE question at a time; the header is the only signal that more tabs
// exist.
var (
	// The legacy header counts ☐ (unanswered), ☒ (answered) and the ✔ Submit.
	// ☒ must be counted too — an operator (or the daemon) may answer a tab
	// before the form is (re)captured, and missing ☒ undercounts the tabs
	// (verified live: a partially-answered 3-tab form read as 2). The second
	// alternative is the v2.1.339 row; parseMCQTabHeader validates its tokens.
	mcqTabHeaderRE = regexp.MustCompile(`(?m)^\s*←.*[☐☒✔].*→\s*$|^[ \t]*Ask[ \t]{2,}\S.*?[ \t]{2,}Submit[ \t]*$`)
	mcqTabEntryRE  = regexp.MustCompile(`[☐☒✔]`)
	// mcqAskTabSepRE splits a v2.1.339 header into its tabs: two or more
	// spaces, where a label's own words are one space apart.
	mcqAskTabSepRE = regexp.MustCompile(`[ \t]{2,}`)
	mcqTabFooterRE = regexp.MustCompile(`(?i)(tab/arrow keys to navigate|tab to switch questions|←/→ to switch)`)
	// mcqFooterRE ends a tab's form region. A v2.1.339 MULTI-SELECT tab's
	// footer reads "… ←/→ to switch · Space to toggle · Esc to cancel" with no
	// "Enter to select", so the tab-switch hint ends the region too.
	mcqFooterRE = regexp.MustCompile(`(?im)^.*(?:enter to select|←/→ to switch).*$`)
	// digitTokenRE matches one per-tab answer token: a single menu digit, or —
	// for a multi-select tab that toggles several options — a comma-separated
	// set of digits ("1,3"). There is still exactly ONE token per tab, so the
	// len(tokens)==TabCount guards hold whether or not a tab is multi-select.
	digitTokenRE = regexp.MustCompile(`^[1-9](,[1-9])*$`)
	// mcqTabCaretRE matches the option the selection caret currently sits on
	// ("❯ 2. Square" -> "2"). Delivery must confirm the caret reached the
	// intended option before pressing Enter, or Enter would commit whatever
	// option the caret happened to rest on.
	mcqTabCaretRE = regexp.MustCompile(`(?m)^[ \t]*❯[ \t]*(\d+)[.)][ \t]+`)
)

// mcqAskAnsweredMark is the v2.1.339 header's answered-tab suffix.
const mcqAskAnsweredMark = " ✔"

// mcqTabHeader is a tab header row reduced to its counts, whichever layout
// drew it.
type mcqTabHeader struct {
	// tabs counts every tab, Submit included.
	tabs int
	// unanswered counts the question tabs still owing an answer (legacy ☐).
	unanswered int
	// answered counts the question tabs already answered (legacy ☒).
	answered int
	// ask is true for the v2.1.339 layout.
	ask bool
}

// parseMCQTabHeader reads one line mcqTabHeaderRE matched. The v2.1.339 row
// is validated token by token — the regex only anchors "Ask … Submit" — so a
// narrated line that merely starts with "Ask" and ends with "Submit" but has
// no question tab is refused.
func parseMCQTabHeader(line string) (mcqTabHeader, bool) {
	line = strings.TrimSpace(line)
	if strings.HasPrefix(line, "←") {
		return mcqTabHeader{
			tabs:       len(mcqTabEntryRE.FindAllString(line, -1)),
			unanswered: strings.Count(line, "☐"),
			answered:   strings.Count(line, "☒"),
		}, true
	}
	rest, ok := strings.CutPrefix(line, "Ask")
	if !ok {
		return mcqTabHeader{}, false
	}
	tokens := mcqAskTabSepRE.Split(strings.TrimSpace(rest), -1)
	if len(tokens) < 2 || tokens[len(tokens)-1] != "Submit" {
		return mcqTabHeader{}, false
	}
	h := mcqTabHeader{tabs: len(tokens), ask: true}
	for _, tok := range tokens[:len(tokens)-1] {
		label, answered := strings.CutSuffix(tok, mcqAskAnsweredMark)
		if strings.TrimSpace(label) == "" {
			return mcqTabHeader{}, false
		}
		if answered {
			h.answered++
		} else {
			h.unanswered++
		}
	}
	return h, true
}

// clearAnsweredMarks rewrites one header row to its unanswered rendering.
func (h mcqTabHeader) clearAnsweredMarks(line string) string {
	if h.ask {
		return mcqAskAnsweredRE.ReplaceAllString(line, "$1")
	}
	return strings.ReplaceAll(line, "☒", "☐")
}

// mcqAskAnsweredRE matches a v2.1.339 tab's answered mark together with the
// separator after it, so dropping it restores the unanswered spacing exactly
// ("Color ✔   Shape" -> "Color   Shape", as Claude draws it unanswered).
var mcqAskAnsweredRE = regexp.MustCompile(` ✔([ \t]{2,})`)

// liveMCQTabHeader returns the LAST header match in pane — the live render —
// with its byte span, parsed.
func liveMCQTabHeader(pane string) (mcqTabHeader, [2]int, bool) {
	locs := mcqTabHeaderRE.FindAllStringIndex(pane, -1)
	for i := len(locs) - 1; i >= 0; i-- {
		if h, ok := parseMCQTabHeader(pane[locs[i][0]:locs[i][1]]); ok {
			return h, [2]int{locs[i][0], locs[i][1]}, true
		}
	}
	return mcqTabHeader{}, [2]int{}, false
}

// mcqSubmitScreenRE matches the final Submit tab's confirmation body. That
// tab keeps the `←…✔ Submit…→` header but DROPS the tab-navigation footer
// (issue #95), so the footer alone can not stand for "this is still the live
// multi-tab form". Either of two line-anchored body lines stands for it, so
// narration can not trip it:
//
//   - "Ready to submit your answers?" — the prompt up to Claude Code v2.1.329,
//     shown under a "Review your answers" heading.
//   - "Review your answers" — since v2.1.330 that heading is the only body
//     line left (verified live on v2.1.331, issue #605): the prompt is gone,
//     the conditional warning reads "⚠ Some questions are unanswered" and an
//     answered form lists "● <question>" / "→ <answer>" pairs instead.
//
// Both are present whether or not every question is answered. Matching only
// the old prompt aborted every multi-question sweep on its last tab.
var mcqSubmitScreenRE = regexp.MustCompile(`(?im)^\s*(?:ready to submit your answers\?|review your answers)\s*$`)

// mcqSingleFooterRE matches Claude's single-question selection footer — the
// "Enter to select" line plus its navigation tail (a "·" separator or the
// word "navigate"). The tail keeps an agent merely narrating "press enter to
// select" (fzf-style help text in dev output) from reading as a live prompt.
// The single-question form carries no tab header, so this footer is the only
// structural signal it is a live menu — and a ONE-question tab form renders
// this same footer, where it corroborates the tab header instead (see
// MultiTabForm).
var mcqSingleFooterRE = regexp.MustCompile(`(?im)^.*enter to select.*(·|\bnavigate\b).*$`)

// MCQTabHeaderLine returns the LIVE (last) AskUserQuestion tab header row, if
// the pane carries one. It reports the header ALONE, without the live-form
// corroboration MultiTabForm also requires, so a caller can tell "no form is
// rendered" apart from "a form is rendered but did not qualify" — the
// integration suite needs that split to fail, rather than skip, when detection
// regresses. Callers deciding whether to send keystrokes must use
// MultiTabForm; a bare header can be scrollback.
func MCQTabHeaderLine(pane string) (string, bool) {
	_, loc, ok := liveMCQTabHeader(pane)
	if !ok {
		return "", false
	}
	return pane[loc[0]:loc[1]], true
}

// MCQTabHeaderUnanswered reports how many question tabs the LIVE tab header
// marks as still owing an answer (legacy ☐; a v2.1.339 label without its
// " ✔"), reading the header ALONE like MCQTabHeaderLine. It lets the
// integration suite ask "is a form standing" without hard-coding one layout's
// glyphs — a ☐ test silently skipped every real-Claude case once v2.1.339
// stopped drawing the box.
func MCQTabHeaderUnanswered(pane string) (int, bool) {
	header, _, ok := liveMCQTabHeader(pane)
	return header.unanswered, ok
}

// ClaudeMCQForm reports whether pane content shows any of Claude Code's
// on-screen MCQ selection prompts: the multi-tab AskUserQuestion form (a tab
// header plus a live-form footer, via MultiTabForm) or the single-question
// form (an "Enter to select … navigate" footer). This is the choice-
// classification signal for claude, replacing brittle numbered-line matching
// that any narrated list would trip.
func ClaudeMCQForm(pane string) bool {
	if _, ok := MultiTabForm(pane); ok {
		return true
	}
	return mcqSingleFooterRE.MatchString(pane)
}

// claudeQuestionFooterRE matches the key-hint line under every AskUserQuestion
// render since v2.1.207, whatever the focused row offers: "enter to select" on
// options, "space to toggle" on checkboxes, "enter to confirm" on a checkbox
// question's Submit row. Both ends are required, so the remote-environment
// picker ("Enter to select · Esc to cancel") and the permission dialogs, which
// have deliverers of their own, do not match.
var claudeQuestionFooterRE = regexp.MustCompile(`(?i)^(?:enter to select · .*|↑/↓ )to navigate · .*esc to cancel$`)

// ClaudeQuestionStanding reports whether an AskUserQuestion form is what
// Claude is waiting at: its key hints are the LAST thing in the capture, with
// numbered options above. End-anchored, unlike ClaudeMCQForm, so it needs no
// "blocked" from herdr to tell a live form from one left in the scrollback — a
// live composer always draws below the latter.
//
// That matters because herdr (0.9.5, Claude Code 2.1.358, verified live) reports
// a question with a CHECKBOX row focused as "done": its blocked rule wants an
// Enter hint and that footer has none. Taken for a finished turn, the form got a
// task hand-out typed into its free-text row.
func ClaudeQuestionStanding(pane string) bool {
	_, ok := claudeQuestionFooter(pane)
	return ok
}

// ClaudeCheckboxFocused reports a standing question (ClaudeQuestionStanding)
// whose focused row is a checkbox: the one state herdr reports as "done".
func ClaudeCheckboxFocused(pane string) bool {
	footer, ok := claudeQuestionFooter(pane)
	return ok && strings.Contains(strings.ToLower(footer), "space to toggle")
}

// claudeQuestionFooter returns the key hints of a standing question.
func claudeQuestionFooter(pane string) (string, bool) {
	lines := trimTrailingBlank(strings.Split(strings.ReplaceAll(pane, "\r", ""), "\n"))
	// A narrow pane wraps the hints, so the footer is the trailing run of
	// non-blank lines: a blank separates it from the form.
	footer := ""
	for i, n := len(lines)-1, 0; i >= 0 && n < claudeQuestionFooterLines; i, n = i-1, n+1 {
		line := strings.TrimSpace(lines[i])
		if line == "" {
			break
		}
		footer = strings.TrimSpace(line + " " + footer)
		if claudeQuestionFooterRE.MatchString(footer) {
			return footer, len(ParseNumberedOptions(strings.Join(lines[:i], "\n"))) > 0
		}
	}
	return "", false
}

// claudeQuestionFooterLines is how many lines a wrapped footer may take.
const claudeQuestionFooterLines = 4

// ClaudeQuestionUnanswerable reports a standing AskUserQuestion form hap has no
// deliverer for: the single question with checkboxes, which since v2.1.339 has
// no tab row and commits on an unnumbered Submit row. No text or digit answers
// it — text lands in its "Type something else" row — so it is the operator's to
// answer in the pane.
func ClaudeQuestionUnanswerable(pane string) bool {
	return ClaudeQuestionStanding(pane) && !ClaudeMCQForm(pane)
}

// AnswersAPrompt reports whether a reply to sitType answers a prompt on screen
// rather than being a message for the composer. Approval counts beside choice:
// a question worded "Do you want to …" is classified as one.
func AnswersAPrompt(sitType SituationType) bool {
	return sitType == SituationChoice || sitType == SituationApproval
}

// ParseMCQForm recognizes the agent's structural MCQ form and returns the
// navigation protocol state. It deliberately remains agent-scoped: identical
// text from another agent is narration, not a license to send keystrokes.
func ParseMCQForm(agentType, pane string) (MCQFormState, bool) {
	switch {
	case strings.EqualFold(agentType, "codex"):
		return CodexMCQForm(pane)
	case strings.EqualFold(agentType, "claude"):
		if tabs, ok := MultiTabForm(pane); ok {
			return MCQFormState{Kind: MCQClaudeTabs, AnswerCount: tabs}, true
		}
		if ClaudeMCQForm(pane) {
			return MCQFormState{AnswerCount: 1}, true
		}
	}
	return MCQFormState{}, false
}

// MultiTabForm reports whether pane content shows the multi-tab MCQ variant
// and how many tabs it has (checkbox entries plus the Submit entry). The tab
// header is always required; alongside it the pane must carry a live-form
// signal: the tab-navigation footer (a form with two or more question tabs),
// the Submit confirmation body (the final tab drops the footer — issue #95),
// or the plain selection footer.
//
// That last case is a ONE-question form (`←  ☐ Scope  ✔ Submit  →`): with no
// sibling question to switch to, Claude omits the tab hint and renders the
// same footer as the single-question form. Requiring the header plus SOME
// live-menu footer still keeps a narrated checkbox list from false-positiving,
// while routing these forms to the verified tab deliverer — treating one as a
// plain menu sent a blind digit that only toggled its checkbox and never
// reached the Submit tab, leaving the agent blocked.
//
// The LAST header occurrence is the live render: a consuming "recent" read can
// carry earlier renders (or an older form) above the current one. The
// corroborating footer is searched BELOW that header only — a live form always
// renders its footer under its header, so a footer left in scrollback above it
// cannot stand in. ClaudeTabForm and ExtractMCQForm scope to the same region.
//
// The plain footer is the weakest of the three signals, because an ordinary
// single-question menu carries it too: a submitted form's header left in
// scrollback ABOVE such a menu would otherwise borrow it and route that menu
// into the Right-arrow sweep — where a digit COMMITS. So that branch needs a
// second signal that the header describes what is on screen: either a tab that
// still owes an answer (☐), or checkbox options in the live region, which a
// plain menu never renders.
//
// Both are needed. A ☐ test alone is wrong — verified live (2026-07-20, Claude
// Code v2.1.215) a one-question form flips its header to ☒ the moment its
// first checkbox is ticked while still standing and still owed an answer, and
// demanding ☐ made delivery lose the form it was mid-way through answering.
// A checkbox test alone is wrong too: a single-select one-question form has no
// boxes at all.
//
// Neither signal proves the header is live — an unanswered form's ☐ header
// left in scrollback above an ordinary menu would satisfy the first. Measured
// live (2026-07-21, Claude Code v2.1.215) that pairing does not arise on the
// VISIBLE pane: submitting a form replaces the whole widget with "User
// answered Claude's questions", ESC-cancelling it with "User declined to
// answer questions", and in both cases the header line is gone; the plain
// permission menu that follows carries no header at all. A consuming "recent"
// read can still hold an older render, so the guarantee that matters is
// downstream, not here: every path that sends a keystroke re-reads the visible
// pane and refuses before pressing anything (daemon.sweepFrames checks its
// first frame BEFORE its first arrow — see
// TestSweepFailsClosedWhenVisiblePaneIsNotTheForm — and seriesStale,
// reverifyMultiSelect, mcqdeliver and the frontend confirm path all re-read
// too). Over-claiming here therefore costs an escalation, never a keystroke.
func MultiTabForm(pane string) (tabs int, ok bool) {
	header, last, ok := liveMCQTabHeader(pane)
	if !ok {
		return 0, false
	}
	live := pane[last[0]:]
	switch {
	case mcqTabFooterRE.MatchString(live), mcqSubmitScreenRE.MatchString(live):
	case mcqSingleFooterRE.MatchString(live) &&
		(header.unanswered > 0 || MultiSelectTab(ExtractMCQForm(pane))):
	default:
		return 0, false
	}
	if header.tabs < 2 {
		return 0, false
	}
	return header.tabs, true
}

// ClaudeTabForm parses the LIVE multi-tab render into the state a delivery
// keystroke can be verified against: how many question tabs still owe an
// answer, and which option the caret sits on.
//
// It exists because Claude renders the SAME form with two different key
// protocols, decided per tab by whether its options carry a preview
// (verified live 2026-07-16, Claude Code):
//
//   - plain options ("1. Apple" / "2. Banana"): the DIGIT selects and commits,
//     auto-advancing to the next tab.
//   - options with previews (option list left, preview box right, "Notes:
//     press n to add notes"): the digit only MOVES THE CARET, exactly like
//     ↑/↓ — ENTER is what commits and advances.
//
// The footer is identical in both ("Enter to select · ↑/↓ to navigate · …")
// and never advertises digits, so the binding cannot be told apart by
// rendering alone — and a form can mix the two (a preview form's generated
// Submit tab renders plain). Delivery therefore presses the digit, re-reads,
// and only presses Enter if the answer did not commit; see internal/mcqdeliver.
// Blind digit-only delivery is a silent no-op on preview tabs.
func ClaudeTabForm(pane string) (MCQFormState, bool) {
	total, ok := MultiTabForm(pane)
	if !ok {
		return MCQFormState{}, false
	}
	header, last, _ := liveMCQTabHeader(pane)
	// The question tabs not yet marked answered (legacy ☐, a v2.1.339 label
	// without its " ✔") are the Claude analogue of Codex's "(N unanswered)"
	// counter, and the signal that tells delivery whether a keystroke
	// actually committed.
	state := MCQFormState{
		Kind:        MCQClaudeTabs,
		AnswerCount: total,
		Unanswered:  header.unanswered,
	}
	// Scope the caret search to the live form: from the last header down to
	// its footer, so a stale render (or the composer) can not supply it.
	region := pane[last[0]:]
	if end := mcqFooterRE.FindStringIndex(region); end != nil {
		region = region[:end[0]]
	}
	if m := mcqTabCaretRE.FindStringSubmatch(region); m != nil {
		state.SelectedOption = m[1]
	}
	state.Question = claudeTabQuestion(region)
	return state, true
}

// claudeTabQuestion returns the tab's question line — the first non-empty line
// after the tab header. It is the only per-tab identity the render exposes (the
// header carries no "1/3" index), and unlike the option lines it is stable
// while the caret moves: in the preview layout the option lines carry the
// preview box, whose CONTENT changes with the focused option.
func claudeTabQuestion(region string) string {
	lines := strings.Split(region, "\n")
	for _, line := range lines[1:] { // lines[0] is the header itself
		if t := strings.TrimSpace(line); t != "" {
			return t
		}
	}
	return ""
}

// ParseDigitSeries parses the space-separated per-tab answer tokens for a
// multi-tab form ("1 2 3 2 1", one token per tab including the final Submit
// tab). A token is a menu digit or — for a multi-select tab — a comma-
// separated set of digits to toggle ("1,3"). There is exactly one token per
// tab, so callers that gate on len(tokens)==TabCount stay correct. A single
// token is NOT a series: that is an ordinary single-menu answer. Delivery
// uses ParseTabSelections to expand each token into its individual digits.
func ParseDigitSeries(s string) ([]string, bool) {
	fields := strings.Fields(s)
	if len(fields) < 2 {
		return nil, false
	}
	for _, f := range fields {
		if !digitTokenRE.MatchString(f) {
			return nil, false
		}
	}
	return fields, true
}

// ParseTabSelections expands ParseDigitSeries into per-tab digit lists: each
// tab's token is comma-split into the option digits to press, with duplicates
// removed in first-seen order ("1 1,3 2" -> [["1"],["1","3"],["2"]]). The
// number of groups equals the tab count, so len==TabCount guards still hold.
func ParseTabSelections(s string) ([][]string, bool) {
	fields, ok := ParseDigitSeries(s)
	if !ok {
		return nil, false
	}
	groups := make([][]string, len(fields))
	for i, f := range fields {
		seen := make(map[string]bool)
		var digs []string
		for _, d := range strings.Split(f, ",") {
			if !seen[d] {
				seen[d] = true
				digs = append(digs, d)
			}
		}
		groups[i] = digs
	}
	return groups, true
}

// ExtractMCQForm returns just the form region of one pane frame: from the
// LAST tab header line (the live render — earlier ones are stale re-renders
// in the scrollback) through the option list, stopping before the
// navigation footer. Scrollback above the form is dropped so aggregating N
// frames does not repeat it N times. A frame without the header is returned
// unchanged.
func ExtractMCQForm(frame string) string {
	_, loc, ok := liveMCQTabHeader(frame)
	if !ok {
		return frame
	}
	region := frame[loc[0]:]
	if end := mcqFooterRE.FindStringIndex(region); end != nil {
		region = region[:end[0]]
	}
	return strings.TrimRight(region, "\n \t")
}

// ExtractAgentMCQForm dispatches scrollback trimming to the form variant.
func ExtractAgentMCQForm(kind MCQKind, frame string) string {
	if kind == MCQCodexQuestions {
		return ExtractCodexMCQForm(frame)
	}
	return ExtractMCQForm(frame)
}

// FirstMCQQuestion returns the frame-1 form region embedded in an
// AggregateMCQFrames result. Delivery-time staleness checks compare it to
// the live pane: two forms with the SAME tab count but different questions
// must never receive each other's answers.
func FirstMCQQuestion(aggregate string) string {
	block := aggregate
	if i := strings.Index(block, "\n\n[question 2/"); i >= 0 {
		block = block[:i]
	}
	if i := strings.Index(block, "]\n"); i >= 0 && strings.HasPrefix(block, "[question ") {
		block = block[i+2:]
	}
	return block
}

// aggregateMarkerRE matches one AggregateAgentMCQFrames block header
// ("[question 2/4]" on its own line), capturing the index and the total.
var aggregateMarkerRE = regexp.MustCompile(`(?m)^\[question (\d+)/(\d+)\]$`)

// AggregatedMCQFrames splits a swept aggregate back into the per-tab form
// blocks AggregateAgentMCQFrames built it from, reporting false for content
// that is not one.
//
// It exists because the aggregate — not any single frame — is what mints a
// multi-tab form's signature, so a caller re-reading the pane later holds ONE
// frame and must not compare it against the whole. Recognition is structural,
// not a substring test: the markers must run 1..N with N of them, so an agent
// merely printing "[question 1/4]" in its output cannot pass.
func AggregatedMCQFrames(aggregate string) ([]string, bool) {
	locs := aggregateMarkerRE.FindAllStringSubmatchIndex(aggregate, -1)
	if len(locs) == 0 {
		return nil, false
	}
	total, err := strconv.Atoi(aggregate[locs[0][4]:locs[0][5]])
	if err != nil || total != len(locs) {
		return nil, false
	}
	frames := make([]string, 0, len(locs))
	for i, loc := range locs {
		if n, err := strconv.Atoi(aggregate[loc[2]:loc[3]]); err != nil || n != i+1 {
			return nil, false
		}
		end := len(aggregate)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		frames = append(frames, strings.Trim(aggregate[loc[1]:end], mcqFrameCutset))
	}
	return frames, true
}

// mcqFrameCutset is trimmed from BOTH sides of every frame comparison. Split
// and normalize must agree on it: the tab header matches with leading
// whitespace allowed, so trimming spaces on one side only would make a stored
// frame and a live frame differ by an indent forever, and the form would be
// dismissed as stale every time with nothing in the fixtures to show why.
const mcqFrameCutset = "\n \t"

// SurvivingMCQFrames recovers the per-tab blocks that are still INTACT in a
// head-truncated aggregate, together with the tab total the markers declare.
//
// A stored aggregate that lost its head no longer parses as one
// (AggregatedMCQFrames requires markers running 1..N with N of them), and the
// blocks that DID survive are the only identity evidence such a row still
// carries. They are fully usable: truncation cuts everything before the first
// surviving marker, and a marker only matches on its own line, so every block
// after it is byte-intact.
//
// Recognition stays structural, for the same reason AggregatedMCQFrames is
// structural. All markers must declare the SAME total, their indices must run
// consecutively, and the run must END at that total — which is what a tail window
// onto an aggregate always looks like, and what an agent printing
// "[question 2/4]" in its own output does not.
//
// One shape it cannot tell apart, deliberately: a lone line-anchored
// "[question 4/4]" satisfies every rule, because a genuine capture in which only
// the LAST block survived looks exactly like that — and that is the common case,
// so refusing it would defeat the purpose. Callers must therefore never treat a
// true return as identity on its own; daemon.mcqSalientHeldStill pairs it with
// the tab count and with frame equality against the recovered block.
//
// ok is false when nothing usable survived (no markers, disagreeing totals, a
// gap, or a run that does not reach the end). Callers must treat that as "no
// evidence", never as "the screen changed".
func SurvivingMCQFrames(aggregate string) (frames []string, total int, ok bool) {
	locs := aggregateMarkerRE.FindAllStringSubmatchIndex(aggregate, -1)
	if len(locs) == 0 {
		return nil, 0, false
	}
	total, err := strconv.Atoi(aggregate[locs[0][4]:locs[0][5]])
	if err != nil || total < 1 {
		return nil, 0, false
	}
	first, err := strconv.Atoi(aggregate[locs[0][2]:locs[0][3]])
	if err != nil || first < 1 {
		return nil, 0, false
	}
	// The surviving run must be the TAIL of the form: first..total, consecutive.
	if first+len(locs)-1 != total {
		return nil, 0, false
	}
	for i, loc := range locs {
		n, err := strconv.Atoi(aggregate[loc[2]:loc[3]])
		if err != nil || n != first+i {
			return nil, 0, false
		}
		if t, err := strconv.Atoi(aggregate[loc[4]:loc[5]]); err != nil || t != total {
			return nil, 0, false
		}
		end := len(aggregate)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		frames = append(frames, strings.Trim(aggregate[loc[1]:end], mcqFrameCutset))
	}
	return frames, total, true
}

// LooksLikeAggregatedMCQ reports whether content carries an aggregate's block
// markers at all, whether or not it parses as a complete one.
//
// It is the guard against a TRUNCATED capture. Excerpts are stored through
// truncateTailRunes, which keeps the TAIL and prefixes "…" — and the aggregate
// from the incident this was written for measures 3606 runes against a 4000
// cap. One more tab, a wider terminal or a longer preview and the "[question
// 1/N]" head is gone; AggregatedMCQFrames then sees markers 2..N, correctly
// refuses to call that a complete aggregate, and a caller treating "not an
// aggregate" as "some other kind of capture" would fall straight back into the
// whole-vs-frame comparison this exists to prevent. Callers must therefore ask
// this before concluding the row is anything else.
func LooksLikeAggregatedMCQ(content string) bool {
	return aggregateMarkerRE.MatchString(content)
}

// MCQFormFullyUnanswered reports whether a live multi-tab render still owes an
// answer on EVERY question tab — no ☒ (v2.1.339: no " ✔") in its header.
//
// Answering a single-select tab flips its ☐ to ☒ and advances, and ticking a
// checkbox does the same while the form still stands (verified live
// 2026-07-20), so a ☒ is positive evidence that someone has already started
// answering. It is the only such evidence a form carries: an answered
// single-select tab is NOT re-checked at delivery the way a multi-select tab's
// boxes are by CheckedOutside, and delivery resets to tab 1 and retypes every
// tab — so a caller that treats a part-answered form as untouched overwrites
// the operator's picks. This mirrors the checkbox doctrine: a widened baseline
// needs evidence, and absent evidence the form must be clean.
func MCQFormFullyUnanswered(pane string) bool {
	header, _, ok := liveMCQTabHeader(pane)
	return ok && header.answered == 0
}

// NormalizeMCQFrame folds the state a STANDING form legitimately changes while
// it waits, so two renders of the same form compare equal. Three things move
// without anything being answered:
//
//   - the selection caret, which ↑/↓ move — and which, on a preview tab, a
//     DIGIT moves too, so hap's own failed delivery attempt moves it;
//   - the preview box, whose content is a function of the focused option (see
//     ClaudeTabForm), so folding the caret without folding the box would leave
//     the entire right-hand column different and defeat the point;
//   - the checkbox/answered marks, via ClearCheckboxMarks.
//
// What survives is the form's identity: the tab header, the question, and each
// option's own first line. Two forms differing in any of those still compare
// unequal, which is the property that matters — the caller answers "held
// still" by typing a learned digit series into the pane.
//
// The preview fold is why the caller must ALSO check MCQFormFullyUnanswered:
// with the marks folded, this function alone cannot tell an untouched form
// from one the operator is halfway through.
func NormalizeMCQFrame(frame string) string {
	frame = ClearCheckboxMarks(frame)
	lines := strings.Split(frame, "\n")
	for i, line := range lines {
		line = mcqOptionCaretRE.ReplaceAllString(line, "${1} ${2}")
		lines[i] = strings.TrimRight(trimPreviewColumn(line), " \t")
	}
	return strings.Trim(strings.Join(lines, "\n"), mcqFrameCutset)
}

// mcqOptionCaretRE matches the selection caret in front of a numbered option,
// keeping the surrounding spacing so replacing the glyph with a space leaves
// the line aligned with its unselected siblings. Anchoring on the option
// number is what keeps it off an ordinary quoted line beginning with ">".
var mcqOptionCaretRE = regexp.MustCompile(`(?m)^([ \t]*)[❯›>]([ \t]*(?:\d+[.)]|\[\d+\]))`)

// AggregateMCQFrames merges the per-tab frames captured by the daemon's
// Right-arrow sweep into one content block — question i/N plus its options,
// in order. This aggregate (not any single frame) feeds the signature, the
// escalation body, and the LLM consult context.
func AggregateMCQFrames(frames []string) string {
	return AggregateAgentMCQFrames(MCQClaudeTabs, frames)
}

// AggregateAgentMCQFrames merges every answer frame in form order.
func AggregateAgentMCQFrames(kind MCQKind, frames []string) string {
	var b strings.Builder
	for i, f := range frames {
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "[question %d/%d]\n%s", i+1, len(frames), ExtractAgentMCQForm(kind, f))
	}
	return b.String()
}
