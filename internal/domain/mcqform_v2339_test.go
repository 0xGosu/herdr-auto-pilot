package domain

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The claude_v2339_* fixtures are LIVE captures (2026-12-08, Claude Code
// v2.1.339, herdr visible read) of the AskUserQuestion layout that shipped
// broken (escalation #23): the tab header lost its arrows and boxes
// ("Ask  Color ✔   Shape   Submit"), every tab — Submit and multi-select
// included — carries "←/→ to switch", and the Submit body lists
// "<header>:  <answer|Not answered>". Every tab of a multi-question form read
// as a one-answer choice, so the sweep never ran and a learned digit answered
// one tab and left the agent blocked.
func readV2339Fixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestClaudeTabFormReadsV2339Layout(t *testing.T) {
	cases := []struct {
		fixture        string
		unanswered     int
		question       string
		fullyUnanswerd bool
		multiSelect    bool
	}{
		{"claude_v2339_tabs_q1.txt", 2, "Pick a color?", true, false},
		{"claude_v2339_tabs_q2.txt", 2, "Pick a shape?", true, false},
		{"claude_v2339_tabs_q2_q1answered.txt", 1, "Pick a shape?", false, false},
		{"claude_v2339_tabs_submit.txt", 2, "Color:  Not answered", true, false},
		{"claude_v2339_tabs_submit_answered.txt", 0, "Color:  Red", false, false},
		{"claude_v2339_multiselect_q1.txt", 2, "Which languages?", true, true},
		// Ticking a box marks its tab answered while the tab still stands,
		// as the legacy ☐ -> ☒ flip did.
		{"claude_v2339_multiselect_q1_toggled.txt", 1, "Which languages?", false, true},
		{"claude_v2339_multiselect_submit_partial.txt", 1, "Langs:  Go, Python", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			pane := readV2339Fixture(t, tc.fixture)
			if tabs, ok := MultiTabForm(pane); !ok || tabs != 3 {
				t.Fatalf("MultiTabForm = (%d,%v), want (3,true)", tabs, ok)
			}
			form, ok := ParseMCQForm("claude", pane)
			if !ok || form.Kind != MCQClaudeTabs || form.AnswerCount != 3 {
				t.Fatalf("ParseMCQForm = (%+v,%v), want a 3-answer %q form", form, ok, MCQClaudeTabs)
			}
			state, ok := ClaudeTabForm(pane)
			if !ok {
				t.Fatal("ClaudeTabForm refused the form")
			}
			if state.Unanswered != tc.unanswered {
				t.Errorf("Unanswered = %d, want %d", state.Unanswered, tc.unanswered)
			}
			if state.SelectedOption != "1" {
				t.Errorf("SelectedOption = %q, want 1", state.SelectedOption)
			}
			if state.Question != tc.question {
				t.Errorf("Question = %q, want %q", state.Question, tc.question)
			}
			if got := MCQFormFullyUnanswered(pane); got != tc.fullyUnanswerd {
				t.Errorf("MCQFormFullyUnanswered = %v, want %v", got, tc.fullyUnanswerd)
			}
			if n, ok := MCQTabHeaderUnanswered(pane); !ok || n != tc.unanswered {
				t.Errorf("MCQTabHeaderUnanswered = (%d,%v), want (%d,true)", n, ok, tc.unanswered)
			}
			region := ExtractMCQForm(pane)
			if !strings.HasPrefix(strings.TrimSpace(region), "Ask  ") {
				t.Errorf("ExtractMCQForm must start at the tab header, got:\n%s", region)
			}
			// The multi-select footer has no "Enter to select"; the region must
			// still stop above it, or every frame carries the hint line.
			if strings.Contains(region, "to switch") || strings.Contains(region, "Esc to cancel") {
				t.Errorf("ExtractMCQForm kept the footer:\n%s", region)
			}
			if got := MultiSelectTab(region); got != tc.multiSelect {
				t.Errorf("MultiSelectTab = %v, want %v", got, tc.multiSelect)
			}
		})
	}
}

// An answered tab must normalize to its unanswered render — the v2.1.339
// " ✔" is the legacy ☒ — or auto-accept's held-still comparison would reject
// a form it half-delivered itself.
func TestNormalizeMCQFrameFoldsV2339AnsweredMarks(t *testing.T) {
	answered := ExtractMCQForm(readV2339Fixture(t, "claude_v2339_tabs_q2_q1answered.txt"))
	clean := ExtractMCQForm(readV2339Fixture(t, "claude_v2339_tabs_q2.txt"))
	if NormalizeMCQFrame(answered) != NormalizeMCQFrame(clean) {
		t.Errorf("answered and unanswered renders of one tab normalize differently:\n%q\n%q",
			NormalizeMCQFrame(answered), NormalizeMCQFrame(clean))
	}
	toggled := ExtractMCQForm(readV2339Fixture(t, "claude_v2339_multiselect_q1_toggled.txt"))
	untouched := ExtractMCQForm(readV2339Fixture(t, "claude_v2339_multiselect_q1.txt"))
	if NormalizeMCQFrame(toggled) != NormalizeMCQFrame(untouched) {
		t.Errorf("toggled and untouched multi-select tab normalize differently:\n%q\n%q",
			NormalizeMCQFrame(toggled), NormalizeMCQFrame(untouched))
	}
	if got := ClearCheckboxMarks("  Ask  Color ✔   Shape ✔   Submit"); got != "  Ask  Color   Shape   Submit" {
		t.Errorf("ClearCheckboxMarks(header) = %q", got)
	}
	// A legacy header keeps its own fold, ✔ Submit untouched.
	if got := ClearCheckboxMarks("←  ☒ Color  ☐ Size  ✔ Submit  →"); got != "←  ☐ Color  ☐ Size  ✔ Submit  →" {
		t.Errorf("ClearCheckboxMarks(legacy header) = %q", got)
	}
}

// v2.1.339 draws a one-question form with no tab row ("Ask · Color"), so it
// must stay off the tab route: a single-select one is an ordinary key-answered
// menu (the digit commits it — verified live).
func TestV2339SingleQuestionIsNotATabForm(t *testing.T) {
	pane := readV2339Fixture(t, "claude_v2339_question_single.txt")
	if _, ok := MultiTabForm(pane); ok {
		t.Fatal("a one-question form has no tab row; MultiTabForm must refuse it")
	}
	form, ok := ParseMCQForm("claude", pane)
	if !ok || form.Kind == MCQClaudeTabs || form.AnswerCount != 1 {
		t.Fatalf("ParseMCQForm = (%+v,%v), want a one-answer menu", form, ok)
	}
	menu, ok := ParseClaudeMenu(pane)
	if !ok || !menu.Offers("1") || !menu.Offers("2") || menu.Caret != "1" {
		t.Fatalf("ParseClaudeMenu = (%+v,%v), want the Red/Blue menu with the caret on 1", menu, ok)
	}

	// The one-question MULTI-select form is a different protocol (toggle, then
	// the unnumbered Submit row) that no deliverer speaks yet; it must not be
	// read as a tab form, where the sweep would press Right on it.
	multi := readV2339Fixture(t, "claude_v2339_question_single_multiselect.txt")
	if _, ok := MultiTabForm(multi); ok {
		t.Fatal("the one-question multi-select form must not read as a tab form")
	}
}

func TestV2339HeaderRejectsNarration(t *testing.T) {
	cases := map[string]string{
		// The header without any live-form footer below it.
		"header without footer": "  Ask  Color   Shape   Submit\n\nPick a color?\n❯ 1. Red\n  2. Blue\n",
		// "Ask … Submit" with no question tab between them.
		"no question tab": "  Ask  Submit\n\n❯ 1. Submit answers\n  2. Cancel\n\n↑/↓ to navigate · ←/→ to switch · Enter to select · Esc to cancel\n",
		// Prose that happens to start with Ask and end with Submit.
		"single-spaced prose": "Ask the team before you Submit\n❯ 1. Yes\n  2. No\n↑/↓ to navigate · ←/→ to switch · Enter to select · Esc to cancel\n",
		// The header sits ABOVE the footer only in scrollback: the live
		// footer is the composer's, not a form's.
		"footer only above header": "↑/↓ to navigate · ←/→ to switch · Enter to select · Esc to cancel\n  Ask  Color   Shape   Submit\nall done\n",
	}
	for name, pane := range cases {
		t.Run(name, func(t *testing.T) {
			if tabs, ok := MultiTabForm(pane); ok {
				t.Errorf("MultiTabForm = (%d,true), want false", tabs)
			}
		})
	}
}

// ClaudeQuestionStanding is what tells a live question from a finished turn when
// herdr says "done" over both, so it must read every layout and footer, and
// nothing that has been answered or belongs to another dialog.
func TestClaudeQuestionStanding(t *testing.T) {
	for _, name := range []string{
		"claude_question_single.txt", "claude_question_single_preview.txt",
		"claude_v2339_question_single.txt", "claude_v2339_question_single_multiselect.txt",
		"claude_v2339_multiselect_q1.txt", "claude_v2339_tabs_q1.txt", "claude_v2339_tabs_submit.txt",
		"mcq_preview_visible_tab1.txt",
	} {
		if !ClaudeQuestionStanding(readV2339Fixture(t, name)) {
			t.Errorf("%s: a standing question was not recognised", name)
		}
	}
	for _, name := range []string{"unclassifiable_claude_checkbox_question.txt",
		"unclassifiable_claude_checkbox_question_submit.txt"} {
		pane := readTrustFixture(t, name)
		if !ClaudeQuestionStanding(pane) || !ClaudeQuestionUnanswerable(pane) {
			t.Errorf("%s: standing=%v unanswerable=%v, want both", name,
				ClaudeQuestionStanding(pane), ClaudeQuestionUnanswerable(pane))
		}
	}
	if ClaudeQuestionUnanswerable(readTrustFixture(t, "choice_claude_mcq_tabs_checkbox_first.txt")) {
		t.Error("a checkbox tab of a multi-tab form has a deliverer")
	}

	wrapped := "────────────\n  Ask · Shape\n\n  Which?\n  ❯ 1. [ ] Circle\n       Submit\n\n" +
		"  ↑/↓ to navigate · space to\n  toggle · esc to cancel\n"
	if !ClaudeQuestionStanding(wrapped) {
		t.Error("a footer wrapped by a narrow pane was not recognised")
	}

	for name, pane := range map[string]string{
		"answered":       readV2339Fixture(t, "claude_question_single_answered.txt"),
		"remote env":     readTrustFixture(t, "approval_claude_remote_env.txt"),
		"folder trust":   readTrustFixture(t, "approval_claude_folder_trust_v2358.txt"),
		"permission":     readV2339Fixture(t, "claude_paged_approval_1of3.txt"),
		"plan":           readTrustFixture(t, "approval_claude_plan.txt"),
		"narrated hints": "● The footer reads:\n  ↑/↓ to navigate · space to toggle · esc to cancel\n",
	} {
		if ClaudeQuestionStanding(pane) {
			t.Errorf("%s: read as a standing question", name)
		}
	}
}
