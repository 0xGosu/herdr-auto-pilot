package daemon

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

func claudeQuestionPane(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile("../classify/testdata/transcripts/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// herdr reports a Claude question "done" while a checkbox row has focus
// (Claude Code 2.1.358, herdr 0.9.5). The next task of an auto-send list was
// typed into the form's free-text row and logged as delivered.
func TestNoTaskIsTypedIntoAClaudeCheckboxQuestion(t *testing.T) {
	question := claudeQuestionPane(t, "unclassifiable_claude_checkbox_question.txt")
	for name, tc := range map[string]struct {
		reads []string
		sends int
	}{
		"standing when captured": {reads: []string{question}},
		// The capture still showed the finished turn; only the last look sees
		// the question drawn since.
		"drawn after the capture": {reads: []string{autoSendIdlePane, question}},
		"control: free composer":  {reads: []string{autoSendIdlePane}, sends: 1},
	} {
		t.Run(name, func(t *testing.T) {
			h, taskFile := autoSendFixture(t, "", "- [ ] step one\n", true)
			h.herdr.setPaneScript(tc.reads...)

			h.push("agent-question", "done")

			if tc.sends > 0 {
				waitFor(t, 5*time.Second, func() bool { return len(h.herdr.sentInputs()) == tc.sends })
				return
			}
			if name == "standing when captured" {
				waitFor(t, 5*time.Second, func() bool {
					esc, _ := h.raw.PendingEscalations(context.Background())
					return len(esc) == 1 && esc[0].SituationType == domain.SituationUnclassifiable
				})
			} else {
				waitFor(t, 5*time.Second, func() bool {
					h.herdr.mu.Lock()
					defer h.herdr.mu.Unlock()
					return len(h.herdr.readAt) >= 2
				})
			}
			time.Sleep(300 * time.Millisecond) // a send would follow the last read
			if in, keys := h.herdr.sentInputs(), h.herdr.keysSent(); len(in) != 0 || len(keys) != 0 {
				t.Errorf("reached the form: inputs=%v keys=%v", in, keys)
			}
			if got := readTasks(t, taskFile); !strings.Contains(got, "- [ ] step one") {
				t.Errorf("the task was taken off the list: %q", got)
			}
		})
	}
}

// mcqCheckboxFirstFrames is a form whose FIRST tab has checkboxes, as Claude Code
// 2.1.358 draws it: the tab herdr reports done.
var mcqCheckboxFirstFrames = []string{
	"──────\n  Ask  Colors   Shape   Submit\n\n  Which colors?\n  ❯ 1. [ ] Red\n    2. [ ] Green\n" +
		"    3. [ ] Type something else\n       Next\n\n  ↑/↓ to navigate · ←/→ to switch · space to toggle · esc to cancel\n",
	"──────\n  Ask  Colors   Shape   Submit\n\n  Which shape?\n  ❯ 1. Circle\n    2. Square\n" +
		"    3. Type something else\n\n  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel\n",
	"──────\n  Ask  Colors   Shape   Submit\n\n  Colors:  Not answered\n  Shape:  Not answered\n\n" +
		"  ❯ 1. Submit answers\n    2. Cancel\n\n  ↑/↓ to navigate · ←/→ to switch · enter to select · esc to cancel\n",
}

// The multi-tab form is answerable, so at "done" it is swept and answered like
// at "blocked" — the status it has only while a checkbox tab is focused.
func TestMultiTabFormReportedDoneIsSweptAndAnswered(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setFrames(mcqCheckboxFirstFrames)
	sig := h.seedSeriesRuleFrom(t, mcqCheckboxFirstFrames, "1,2 2 1")

	h.push("agent-mcq-done", "done")

	waitFor(t, 10*time.Second, func() bool {
		decs, _ := h.raw.DecisionsForSignature(context.Background(), sig, 10)
		return len(decs) == 9
	})
	if keys := strings.Join(h.herdr.keysSent(), " "); !strings.HasSuffix(keys, " 1 2 right 2 1") {
		t.Errorf("keys = %q, want them to end in 1 2 right 2 1", keys)
	}
	if in := h.herdr.sentInputs(); len(in) != 0 {
		t.Errorf("text sent into the form: %v", in)
	}
}

// Walking a form that mixes checkbox and plain tabs flips herdr's status, and
// the event can arrive after the walk: it must not start another one. Seen live
// as a walk per second, for as long as the form stood.
func TestASweepIsNotRestartedByTheStatusChangeItCaused(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setFrames(mcqCheckboxFirstFrames)
	push := func(at time.Time) {
		tr := domain.AgentTransition{AgentID: "agent-echo", PaneID: "agent-echo", AgentType: "claude",
			Status: "done", At: at}
		h.herdr.observeTransition(tr)
		h.events.ch <- tr
	}
	audits := func() int {
		rows, err := h.raw.AuditLog(context.Background(), 20)
		if err != nil {
			t.Fatal(err)
		}
		return len(rows)
	}
	raised := time.Now()
	push(raised)
	waitFor(t, 10*time.Second, func() bool { return audits() == 1 })
	walked := len(h.herdr.keysSent())
	if walked == 0 {
		t.Fatal("setup: the form was not swept")
	}

	for range 3 {
		push(time.Now())
	}
	time.Sleep(time.Second) // a second walk would have pressed by now
	if n := len(h.herdr.keysSent()); n != walked {
		t.Errorf("the echo pressed %d more keys", n-walked)
	}
	if n := audits(); n != 1 {
		t.Errorf("%d audit rows, want 1", n)
	}

	// Controls: a recapture reusing the event that led to the walk is not its
	// echo, and an event past the window is news. Both walk the form again.
	push(raised)
	waitFor(t, 10*time.Second, func() bool { return audits() == 2 })
	if n := len(h.herdr.keysSent()); n <= walked {
		t.Error("a recapture was dropped as an echo")
	}
	walked = len(h.herdr.keysSent())
	push(time.Now().Add(2 * sweepEchoWindow))
	waitFor(t, 10*time.Second, func() bool { return len(h.herdr.keysSent()) > walked })
}

// A form herdr reports "done" looks parked to the auto-send poll, on every
// pass: it must neither walk the tabs again nor hold on to the task.
func TestTheIdlePollLeavesASweptFormAlone(t *testing.T) {
	h, taskFile := autoSendFixture(t, "", "- [ ] step one\n", true)
	h.herdr.setFrames(mcqCheckboxFirstFrames)
	ctx := context.Background()
	h.push("agent-form", "done")
	waitFor(t, 10*time.Second, func() bool {
		esc, _ := h.raw.PendingEscalations(ctx)
		return len(esc) == 1 && esc[0].SituationType == domain.SituationChoice
	})
	walked := len(h.herdr.keysSent())
	// Minutes pass before a poll takes the agent for parked: the echo window
	// must not be what refuses it here.
	h.daemon.mu.Lock()
	mark := h.daemon.lastSweep["agent-form"]
	mark.start, mark.end = mark.start.Add(-10*time.Minute), mark.end.Add(-10*time.Minute)
	h.daemon.lastSweep["agent-form"] = mark
	h.daemon.mu.Unlock()

	for pass := range 2 {
		agents := parkIdle(h, 10*time.Minute, "agent-form")
		expireRedriveBackoff(h, "agent-form")
		h.herdr.mu.Lock()
		reads := len(h.herdr.readAt)
		h.herdr.mu.Unlock()
		h.daemon.autoSendIdleTasks(ctx, agents)
		waitFor(t, 5*time.Second, func() bool { // the poll's capture, and its claim given back
			h.herdr.mu.Lock()
			read := len(h.herdr.readAt) > reads
			h.herdr.mu.Unlock()
			_, claimed := h.daemon.autoTaskClaimFor("agent-form")
			return read && !claimed
		})
		time.Sleep(300 * time.Millisecond)
		if n := len(h.herdr.keysSent()); n != walked {
			t.Fatalf("pass %d pressed %d keys into the form", pass, n-walked)
		}
	}
	if in := h.herdr.sentInputs(); len(in) != 0 {
		t.Errorf("typed into the form: %v", in)
	}
	if got := readTasks(t, taskFile); !strings.Contains(got, "- [ ] step one") {
		t.Errorf("the task was taken off the list: %q", got)
	}
}

func TestComposerRefusalDuringAClaudeQuestion(t *testing.T) {
	h := newHarness(t, "")
	h.herdr.setPane(claudeQuestionPane(t, "choice_claude_mcq_tabs_checkbox_first.txt"))
	ctx := context.Background()
	if err := h.daemon.composerRefusal(ctx, "w1:p1", "claude"); !errors.Is(err, errClaudeQuestion) {
		t.Errorf("composerRefusal = %v, want errClaudeQuestion", err)
	}
	if err := h.daemon.composerRefusal(ctx, "w1:p1", "codex"); err != nil {
		t.Errorf("composerRefusal(codex) = %v, want nil", err)
	}
	// The answer to the question itself must still get through.
	for sit, refused := range map[domain.SituationType]bool{
		domain.SituationChoice: false, domain.SituationApproval: false,
		domain.SituationIdle: true, domain.SituationError: true,
	} {
		if err := h.daemon.replyRefusal(ctx, "w1:p1", "claude", sit); (err != nil) != refused {
			t.Errorf("replyRefusal(%s) = %v, want refused=%v", sit, err, refused)
		}
	}
}
