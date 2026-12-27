package deliver_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/deliver"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

// errRead / errSend are the induced adapter failures.
var (
	errRead = errors.New("induced read failure")
	errSend = errors.New("induced send failure")
)

// fakeHerdr is a plain HerdrPort: no keystrokes, no visible read. It is
// deliberately minimal so a test can prove the KEYSTROKE-LESS branches.
type fakeHerdr struct {
	pane    string
	inputs  []string
	readErr error
	sendErr error
}

func (f *fakeHerdr) Send(_ context.Context, _, input string) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.inputs = append(f.inputs, input)
	return nil
}
func (f *fakeHerdr) ReadPane(context.Context, string, int) (string, error) {
	return f.pane, f.readErr
}
func (f *fakeHerdr) ListAgents(context.Context) ([]domain.AgentTransition, error) {
	return nil, nil
}

// fakeKeyHerdr adds SendKey, so it satisfies ports.KeystrokeSender. keyScript /
// keyScriptFrames swap the pane content when a scripted key arrives — delivery
// verifies every keystroke against the pane, so a fake whose content never
// reacts cannot deliver at all.
type fakeKeyHerdr struct {
	fakeHerdr
	keys            []string
	keyScript       []string
	keyScriptFrames []string
}

func (f *fakeKeyHerdr) SendKey(_ context.Context, _, key string) error {
	f.keys = append(f.keys, key)
	if len(f.keyScript) > 0 && len(f.keyScriptFrames) > 0 && key == f.keyScript[0] {
		f.keyScript = f.keyScript[1:]
		f.pane = f.keyScriptFrames[0]
		f.keyScriptFrames = f.keyScriptFrames[1:]
	}
	return nil
}

const remoteEnvPane = `   Select remote environment

   Configure environments at: https://claude.ai/code

   ❯ 1. herdr-auto-pilot (env_01F41H1jxkGrT2zj55CqE4WQ) ✔
     2. myspec-monorepo (env_01CASfztpZp7mYRJPK41sGvK)
     3. Full-access (env_011CUW5BKtc4vkq5q1uSp7MY)
     4. Default (env_011CUKn5Aj1q6ujg5PFvEhTE)

   Enter to select · Esc to cancel
`

const remoteEnvPaneCaret4 = `   Select remote environment

   Configure environments at: https://claude.ai/code

     1. herdr-auto-pilot (env_01F41H1jxkGrT2zj55CqE4WQ) ✔
     2. myspec-monorepo (env_01CASfztpZp7mYRJPK41sGvK)
     3. Full-access (env_011CUW5BKtc4vkq5q1uSp7MY)
   ❯ 4. Default (env_011CUKn5Aj1q6ujg5PFvEhTE)

   Enter to select · Esc to cancel
`

const approvalMenuPane = `Bash command

  npm test

Do you want to proceed?
1. Yes
2. No, and tell Claude what to do differently
`

// fastCfg keeps the keystroke pacing out of the test's wall clock. Production
// callers leave KeyDelay zero so it defaults to DefaultKeyDelay.
func fastCfg(h ports.HerdrPort) deliver.Config {
	return deliver.Config{Herdr: h, KeyDelay: time.Nanosecond}
}

// TestDeliverMapsMenuLabelToDigit pins the core reason delivery re-reads the
// pane at all: a numbered menu only accepts the option's digit, never the label.
func TestDeliverMapsMenuLabelToDigit(t *testing.T) {
	h := &fakeHerdr{pane: approvalMenuPane}
	err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
		PaneID: "w1:p1", AgentType: "claude",
		SituationType: domain.SituationApproval, Outbound: "Yes",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.inputs) != 1 || h.inputs[0] != "1" {
		t.Errorf("inputs = %v, want [1] (the digit, not the label)", h.inputs)
	}
}

// claudeTypographicApprovalPane is Claude Code 2.1.220's real Bash approval,
// captured live 2026-07-31: option 2 renders "don’t" with U+2019.
const claudeTypographicApprovalPane = `Bash command

  npm --version

This command requires approval
Do you want to proceed?
❯ 1. Yes
  2. Yes, and don’t ask again for: npm *
  3. No
`

// TestDeliverMatchesLabelAcrossTypography pins the fix for the reported bug: the
// operator's answer names option 2 in ASCII, the pane renders it with U+2019,
// and the digit that reaches the agent must still be 2.
func TestDeliverMatchesLabelAcrossTypography(t *testing.T) {
	h := &fakeHerdr{pane: claudeTypographicApprovalPane}
	err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
		PaneID: "w1:p1", AgentType: "claude",
		SituationType: domain.SituationApproval, Outbound: "Yes, and don't ask again",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.inputs) != 1 || h.inputs[0] != "2" {
		t.Errorf("inputs = %v, want [2] — an ASCII apostrophe must still find the U+2019 label", h.inputs)
	}
}

// TestDeliverUnmatchedMenuReplyRefuses is the safety half of the same bug. A
// reply matching no offered option must send NOTHING: typed literally, the
// agent ignores the letters and the trailing Enter commits the caret's option
// (the first one), so the old fall-through silently answered "Yes" and reported
// success.
func TestDeliverUnmatchedMenuReplyRefuses(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outbound string
	}{
		{"label the menu does not offer", "Yes, and always allow access to root/"},
		{"digit outside the offered range", "9"},
		{"free text at a standing menu", "please rerun the tests instead"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &fakeHerdr{pane: claudeTypographicApprovalPane}
			err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
				PaneID: "w1:p1", AgentType: "claude",
				SituationType: domain.SituationApproval, Outbound: tc.outbound,
			})
			if err == nil {
				t.Fatal("want a refusal, got nil")
			}
			if !strings.Contains(err.Error(), "matches none of the options") {
				t.Errorf("err = %v, want the unmatched-option refusal", err)
			}
			if len(h.inputs) != 0 {
				t.Errorf("nothing may reach the pane, got %v", h.inputs)
			}
		})
	}
}

// TestDeliverUnreadablePaneWithMenuEvidenceRefuses closes the read-failure hole:
// when the DECISION's own capture proves a menu was standing, an unreadable pane
// must refuse rather than send the literal blind — that literal's Enter is the
// same wrong-option commit, just one read later. The evidence gate is what keeps
// TestDeliverUnreadablePaneStillSendsLiteral (no excerpt) sending.
func TestDeliverUnreadablePaneWithMenuEvidenceRefuses(t *testing.T) {
	h := &fakeHerdr{readErr: errRead}
	err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
		PaneID: "w1:p1", AgentType: "claude",
		SituationType: domain.SituationApproval,
		PaneExcerpt:   claudeTypographicApprovalPane,
		Outbound:      "Yes",
	})
	if err == nil {
		t.Fatal("want a refusal, got nil")
	}
	if !strings.Contains(err.Error(), "could not be read to answer a menu") {
		t.Errorf("err = %v, want the unreadable-menu refusal", err)
	}
	if !errors.Is(err, errRead) {
		t.Errorf("the adapter error must stay unwrappable, got %v", err)
	}
	if len(h.inputs) != 0 {
		t.Errorf("nothing may reach the pane, got %v", h.inputs)
	}
}

// TestDeliverUnreadablePaneStillSendsLiteral proves the hoisted read's error is
// NOT fatal on the plain path: a free-text or unreadable situation delivers the
// literal reply unchanged.
func TestDeliverUnreadablePaneStillSendsLiteral(t *testing.T) {
	h := &fakeHerdr{readErr: errRead}
	err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
		PaneID: "w1:p1", AgentType: "claude",
		SituationType: domain.SituationApproval, Outbound: "Yes",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.inputs) != 1 || h.inputs[0] != "Yes" {
		t.Errorf("inputs = %v, want [Yes]", h.inputs)
	}
}

// TestDeliverSendFailure pins the bare error the frontend wraps with
// "correction recorded, but %w".
func TestDeliverSendFailure(t *testing.T) {
	h := &fakeHerdr{pane: approvalMenuPane, sendErr: errSend}
	err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
		PaneID: "w1:p1", AgentType: "claude",
		SituationType: domain.SituationApproval, Outbound: "Yes",
	})
	if err == nil || !strings.HasPrefix(err.Error(), "sending to the agent failed: ") {
		t.Fatalf("err = %v, want a bare \"sending to the agent failed: …\"", err)
	}
	if !errors.Is(err, errSend) {
		t.Errorf("the adapter error must stay unwrappable, got %v", err)
	}
}

// TestDeliverSeriesRefusals covers every answer-series refusal. All three must
// refuse BEFORE any keystroke, and none may fall through to a literal send —
// "1 2 1" typed as text would land in the first question's input.
func TestDeliverSeriesRefusals(t *testing.T) {
	tests := []struct {
		name    string
		herdr   func() *fakeKeyHerdr
		plain   bool // use the keystroke-LESS adapter
		wantErr string
	}{
		{
			name:    "unreadable pane",
			herdr:   func() *fakeKeyHerdr { return &fakeKeyHerdr{fakeHerdr: fakeHerdr{readErr: errRead}} },
			wantErr: "the pane could not be read to deliver the answer series: induced read failure",
		},
		{
			name:    "form no longer showing",
			herdr:   func() *fakeKeyHerdr { return &fakeKeyHerdr{fakeHerdr: fakeHerdr{pane: "just some output\n"}} },
			wantErr: "the pane no longer shows a 3-tab form; answer series not delivered",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := tt.herdr()
			err := deliver.Deliver(context.Background(), deliver.Config{Herdr: h, KeyDelay: time.Nanosecond},
				deliver.Request{
					PaneID: "w1:p1", SituationType: domain.SituationChoice, Outbound: "1 2 1",
				})
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if len(h.keys) != 0 {
				t.Errorf("refusal must happen before any keystroke, got %v", h.keys)
			}
			if len(h.inputs) != 0 {
				t.Errorf("a refused series must never fall through to a literal send: %v", h.inputs)
			}
		})
	}
}

// TestDeliverSeriesKeystrokelessAdapter pins the one refusal that depends on
// the adapter's capability rather than the pane. It reaches the check only with
// a form actually on screen, so it is separate from the table above.
func TestDeliverSeriesKeystrokelessAdapter(t *testing.T) {
	h := &fakeHerdr{pane: multiTabPane(3)}
	err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
		PaneID: "w1:p1", SituationType: domain.SituationChoice, Outbound: "1 2 1",
	})
	want := "this herdr adapter cannot send keystrokes for the answer series"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if len(h.inputs) != 0 {
		t.Errorf("a refused series must never fall through to a literal send: %v", h.inputs)
	}
}

// TestDeliverRemoteEnvAdaptive: a standing picker is answered with verified
// keystrokes, never a text send whose trailing Enter could commit whatever
// option the caret happens to rest on.
func TestDeliverRemoteEnvAdaptive(t *testing.T) {
	h := &fakeKeyHerdr{
		fakeHerdr:       fakeHerdr{pane: remoteEnvPane},
		keyScript:       []string{"4", "enter"},
		keyScriptFrames: []string{remoteEnvPaneCaret4, "● Launching remote agent…\n"},
	}
	err := deliver.Deliver(context.Background(), deliver.Config{Herdr: h, KeyDelay: time.Nanosecond},
		deliver.Request{
			PaneID: "w1:p1", AgentType: "claude", SituationType: domain.SituationApproval,
			PaneExcerpt: remoteEnvPane, Outbound: "Default (env_011CUKn5Aj1q6ujg5PFvEhTE)",
		})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(h.keys, ","); got != "4,enter" {
		t.Errorf("keys = %q, want \"4,enter\"", got)
	}
	if len(h.inputs) != 0 {
		t.Errorf("the picker must be answered with keystrokes, not a text send: %v", h.inputs)
	}
}

// TestDeliverRemoteEnvFailsClosed: a picker that cannot be read, or has already
// gone, refuses rather than falling through to the literal-label send.
func TestDeliverRemoteEnvFailsClosed(t *testing.T) {
	tests := []struct {
		name    string
		herdr   *fakeKeyHerdr
		wantErr string
	}{
		{
			name:    "unreadable",
			herdr:   &fakeKeyHerdr{fakeHerdr: fakeHerdr{readErr: errRead}},
			wantErr: "the pane could not be read to answer the remote environment picker: induced read failure",
		},
		{
			name:    "picker gone",
			herdr:   &fakeKeyHerdr{fakeHerdr: fakeHerdr{pane: "● Working…\n"}},
			wantErr: "the pane no longer shows the remote environment picker",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := deliver.Deliver(context.Background(), deliver.Config{Herdr: tt.herdr, KeyDelay: time.Nanosecond},
				deliver.Request{
					PaneID: "w1:p1", AgentType: "claude", SituationType: domain.SituationApproval,
					// The historical capture is what identifies the situation
					// when the live read fails or the picker has moved on.
					PaneExcerpt: remoteEnvPane, Outbound: "Default (env_011CUKn5Aj1q6ujg5PFvEhTE)",
				})
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
			if len(tt.herdr.keys) != 0 || len(tt.herdr.inputs) != 0 {
				t.Errorf("nothing may be delivered: keys=%v inputs=%v", tt.herdr.keys, tt.herdr.inputs)
			}
		})
	}
}

// TestDeliverRemoteEnvKeystrokelessFallsThrough is the branch-B → branch-C
// fallthrough. A keystroke-less adapter may still answer the picker, but ONLY
// when the reply maps to a live option digit — that digit is safe under both
// key bindings. Extracting branch B as a plain error-returning function would
// silently destroy this path, so it is pinned explicitly.
func TestDeliverRemoteEnvKeystrokelessFallsThrough(t *testing.T) {
	h := &fakeHerdr{pane: remoteEnvPane}
	err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
		PaneID: "w1:p1", AgentType: "claude", SituationType: domain.SituationApproval,
		PaneExcerpt: remoteEnvPane, Outbound: "Default (env_011CUKn5Aj1q6ujg5PFvEhTE)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.inputs) != 1 || h.inputs[0] != "4" {
		t.Errorf("inputs = %v, want [4] (the mapped option digit)", h.inputs)
	}
}

// TestDeliverRemoteEnvKeystrokelessUnknownLabelFailsClosed is the other half of
// the fallthrough: an unmapped label has no safe digit, so it refuses.
func TestDeliverRemoteEnvKeystrokelessUnknownLabelFailsClosed(t *testing.T) {
	h := &fakeHerdr{pane: remoteEnvPane}
	err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
		PaneID: "w1:p1", AgentType: "claude", SituationType: domain.SituationApproval,
		PaneExcerpt: remoteEnvPane, Outbound: "Staging",
	})
	want := `"Staging" matches none of the offered environments and this herdr adapter cannot send verified keystrokes`
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if len(h.inputs) != 0 {
		t.Errorf("nothing may be sent: %v", h.inputs)
	}
}

// TestDeliverNonPickerApprovalIgnoresRemoteEnvBranch: an ordinary claude
// approval is not a picker, so the branch declines to handle it and the plain
// menu-digit path runs.
func TestDeliverNonPickerApprovalIgnoresRemoteEnvBranch(t *testing.T) {
	h := &fakeHerdr{pane: approvalMenuPane}
	err := deliver.Deliver(context.Background(), fastCfg(h), deliver.Request{
		PaneID: "w1:p1", AgentType: "claude", SituationType: domain.SituationApproval,
		PaneExcerpt: approvalMenuPane, Outbound: "Yes",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.inputs) != 1 || h.inputs[0] != "1" {
		t.Errorf("inputs = %v, want [1]", h.inputs)
	}
}

// multiTabPane renders a live Claude multi-tab question form of n tabs (Submit
// included) so the answer-count check passes and delivery reaches the
// capability assertion. Mirrors the rendering the frontend fakes use.
func multiTabPane(n int) string {
	marks := make([]string, 0, n-1)
	for i := 0; i < n-1; i++ {
		marks = append(marks, "☐ Q"+strconv.Itoa(i+1))
	}
	return "←  " + strings.Join(marks, "  ") + "  ✔ Submit  →\n\nQuestion 1?\n" +
		"❯ 1. sqlite\n  2. postgres\n\n" +
		"Enter to select · ↑/↓ to navigate · Tab to switch questions · Esc to cancel\n"
}

func folderTrustFixture(t *testing.T) (caretNo, caretYes string) {
	t.Helper()
	b, err := os.ReadFile("../classify/testdata/transcripts/approval_claude_folder_trust_settings.txt")
	if err != nil {
		t.Fatal(err)
	}
	caretNo = string(b)
	caretYes = strings.NewReplacer(" ❯ No, exit", "   No, exit",
		"   Yes, I trust this folder", " ❯ Yes, I trust this folder").Replace(caretNo)
	return caretNo, caretYes
}

// An operator's resolve by label walks the caret to the named row and commits
// it with Enter. A text send would type the label and its Enter would commit
// the row under the caret — "No, exit" on Claude 2.1.301.
func TestDeliverFolderTrustWalksTheCaretByLabel(t *testing.T) {
	caretNo, caretYes := folderTrustFixture(t)
	h := &fakeKeyHerdr{
		fakeHerdr:       fakeHerdr{pane: caretNo},
		keyScript:       []string{"down", "enter"},
		keyScriptFrames: []string{caretYes, "❯ \n  ? for shortcuts\n"},
	}
	err := deliver.Deliver(context.Background(), deliver.Config{Herdr: h, KeyDelay: time.Nanosecond},
		deliver.Request{
			PaneID: "w1:p1", AgentType: "claude", SituationType: domain.SituationApproval,
			PaneExcerpt: caretNo, Outbound: "Yes, I trust this folder",
		})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(h.keys, ","); got != "down,enter" {
		t.Errorf("keys = %q, want \"down,enter\"", got)
	}
	if len(h.inputs) != 0 {
		t.Errorf("the dialog must be answered with keystrokes, not a text send: %v", h.inputs)
	}
}

// Every way the dialog can be unanswerable refuses with nothing pressed or
// typed — including a free-text reply (a task hand-out an operator confirmed
// while the dialog stood) and an adapter without keystrokes.
func TestDeliverFolderTrustFailsClosed(t *testing.T) {
	caretNo, _ := folderTrustFixture(t)
	tests := []struct {
		name     string
		herdr    ports.HerdrPort
		excerpt  string
		outbound string
		sitType  domain.SituationType
	}{
		{name: "unreadable", herdr: &fakeKeyHerdr{fakeHerdr: fakeHerdr{readErr: errRead}},
			excerpt: caretNo, outbound: "No, exit", sitType: domain.SituationApproval},
		{name: "dialog gone", herdr: &fakeKeyHerdr{fakeHerdr: fakeHerdr{pane: "● Working…\n"}},
			excerpt: caretNo, outbound: "No, exit", sitType: domain.SituationApproval},
		{name: "no keystrokes", herdr: &fakeHerdr{pane: caretNo},
			excerpt: caretNo, outbound: "No, exit", sitType: domain.SituationApproval},
		{name: "unmatched label", herdr: &fakeKeyHerdr{fakeHerdr: fakeHerdr{pane: caretNo}},
			excerpt: caretNo, outbound: "Yes, proceed", sitType: domain.SituationApproval},
		{name: "hand-out into a live dialog", herdr: &fakeKeyHerdr{fakeHerdr: fakeHerdr{pane: caretNo}},
			excerpt: "❯ \n", outbound: "Next task: run the test suite", sitType: domain.SituationIdle},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := deliver.Deliver(context.Background(), deliver.Config{Herdr: tt.herdr, KeyDelay: time.Nanosecond},
				deliver.Request{
					PaneID: "w1:p1", AgentType: "claude", SituationType: tt.sitType,
					PaneExcerpt: tt.excerpt, Outbound: tt.outbound,
				})
			if err == nil {
				t.Fatal("delivered")
			}
			var inputs, keys []string
			switch h := tt.herdr.(type) {
			case *fakeKeyHerdr:
				inputs, keys = h.inputs, h.keys
			case *fakeHerdr:
				inputs = h.inputs
			}
			if len(inputs) != 0 || len(keys) != 0 {
				t.Errorf("nothing may be delivered: keys=%v inputs=%v", keys, inputs)
			}
		})
	}
}

// Text sent while Claude asks a question lands in the form's "Type something
// else" row and reports success. The one-question checkbox form has no
// deliverer, so every reply to it is refused; any other form refuses only a
// reply that was not decided on it.
func TestDeliverNeverTypesIntoAClaudeQuestion(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("../classify/testdata/transcripts/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	checkbox := read("unclassifiable_claude_checkbox_question.txt")
	tabs := read("choice_claude_mcq_tabs_checkbox_first.txt")
	const task = "Next task: run the test suite"
	tests := []struct {
		name     string
		pane     string
		readErr  error
		excerpt  string
		outbound string
		sitType  domain.SituationType
		withheld bool
	}{
		{name: "label", pane: checkbox, excerpt: checkbox, outbound: "Circle",
			sitType: domain.SituationUnclassifiable, withheld: true},
		{name: "digit", pane: checkbox, excerpt: checkbox, outbound: "1",
			sitType: domain.SituationChoice, withheld: true},
		{name: "hand-out", pane: checkbox, excerpt: "❯ \n", outbound: task,
			sitType: domain.SituationIdle, withheld: true},
		{name: "unreadable", readErr: errRead, excerpt: checkbox, outbound: "Circle",
			sitType: domain.SituationUnclassifiable, withheld: true},
		{name: "hand-out into a tab form", pane: tabs, excerpt: "❯ \n", outbound: task,
			sitType: domain.SituationIdle},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &fakeKeyHerdr{fakeHerdr: fakeHerdr{pane: tt.pane, readErr: tt.readErr}}
			err := deliver.Deliver(context.Background(), deliver.Config{Herdr: h, KeyDelay: time.Nanosecond},
				deliver.Request{PaneID: "w1:p1", AgentType: "claude", SituationType: tt.sitType,
					PaneExcerpt: tt.excerpt, Outbound: tt.outbound})
			if err == nil {
				t.Error("delivered")
			}
			if errors.Is(err, deliver.ErrReplyWithheld) != tt.withheld {
				t.Errorf("err = %v, withheld want %v", err, tt.withheld)
			}
			if len(h.inputs) != 0 || len(h.keys) != 0 {
				t.Errorf("reached the pane: inputs=%v keys=%v", h.inputs, h.keys)
			}
		})
	}
	// Control: the same hand-out at a free composer is sent.
	h := &fakeKeyHerdr{fakeHerdr: fakeHerdr{pane: "────────────\n❯ \n────────────\n"}}
	if err := deliver.Deliver(context.Background(), deliver.Config{Herdr: h},
		deliver.Request{PaneID: "w1:p1", AgentType: "claude", SituationType: domain.SituationIdle, Outbound: task}); err != nil ||
		len(h.inputs) != 1 {
		t.Errorf("control: err=%v inputs=%v", err, h.inputs)
	}
}
