//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/classify"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/herdr"
)

// askClaude submits prompt and waits for the question form that contains every
// one of want. Detection is by text, not by the parsers under test, so a parser
// regression FAILS the case instead of skipping it.
func askClaude(t *testing.T, cli *herdr.CLI, pane, prompt string, want ...string) string {
	t.Helper()
	if err := cli.Send(t.Context(), pane, prompt); err != nil {
		t.Fatalf("send prompt to claude: %v", err)
	}
	tryHerdr("pane", "send-keys", pane, "enter")
	content := ""
	deadline := time.Now().Add(90 * time.Second)
wait:
	for time.Now().Before(deadline) {
		time.Sleep(500 * time.Millisecond)
		content, _ = cli.ReadPaneVisible(t.Context(), pane, 60)
		for _, w := range append(want, "[ ]", "Type something else") {
			if !strings.Contains(content, w) {
				continue wait
			}
		}
		// herdr notices the end of the turn a moment after the form is drawn.
		if strings.Contains(strings.ToLower(content), "esc to cancel") && herdrStatus(t, cli, pane) != "working" {
			return content
		}
	}
	t.Skipf("claude did not draw the checkbox form; nothing to assert.\npane:\n%s", lastLines(content, 40))
	return ""
}

// followStatus feeds h every status change herdr reports for pane, as the
// production event stream would — a sweep moving between tabs included.
func followStatus(t *testing.T, ctx context.Context, cli *herdr.CLI, h *testDaemon, pane string) {
	t.Helper()
	go func() {
		last := ""
		for ctx.Err() == nil {
			agents, err := (onePane{cli, pane}).ListAgents(ctx)
			if err == nil && len(agents) == 1 && agents[0].Status != last {
				last = agents[0].Status
				a := agents[0]
				a.At = time.Now()
				select {
				case h.Events.transitions <- a:
				case <-ctx.Done():
					return
				}
			}
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
				return
			}
		}
	}()
}

// paneEscalation waits for the daemon's pending escalation about pane's
// question: a row for the finished turn before it does not count.
func paneEscalation(t *testing.T, h *testDaemon, pane string, sit domain.SituationType) domain.AuditRecord {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		pending, err := h.Store.PendingEscalations(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pending {
			if p.AgentID == pane && p.SituationType == sit {
				return p
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
	audits, _ := h.Store.AuditLog(context.Background(), 20)
	t.Fatalf("the daemon raised no %s escalation for the form; audit: %+v", sit, audits)
	return domain.AuditRecord{}
}

// TestRealClaudeOneQuestionCheckboxFormIsLeftToTheOperator drives a REAL Claude
// to ONE question with checkboxes. Since 2.1.339 that form has no tab row and an
// unnumbered Submit row, so hap has no deliverer for it, and herdr (0.9.5)
// reports it "done". With a task list that sends without asking, hap used to
// take the agent for idle and type the next task into the free-text row.
//
// A real daemon must escalate it and press nothing, and the operator's reply
// must be refused rather than typed.
func TestRealClaudeOneQuestionCheckboxFormIsLeftToTheOperator(t *testing.T) {
	requireClaude(t)
	cli := herdr.NewCLI()
	pane := startClaudeAgent(t, cli, t.TempDir())
	ctx := t.Context()
	form := askClaude(t, cli, pane, "Use the AskUserQuestion tool right now and nothing else. Ask exactly ONE "+
		"question, header 'Shape', question 'Which shapes do you like?', and allow MULTIPLE answers to be "+
		"selected (multiSelect true) with options Circle, Square and Triangle. No previews.",
		"Which shapes do you like?")

	status := herdrStatus(t, cli, pane)
	t.Logf("herdr reports the checkbox question %q", status)
	if s := classify.New(nil).Classify("claude", status, form); s.Type != domain.SituationUnclassifiable {
		t.Fatalf("classified %s at %q, want unclassifiable.\npane:\n%s", s.Type, status, form)
	}

	tasks := filepath.Join(t.TempDir(), "tasks.md")
	const task = "- [ ] hap-itest: reply with the word pineapple"
	if err := os.WriteFile(tasks, []byte(task+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h := newTestDaemon(t, cli, pane, fmt.Sprintf(
		"[[task_sources]]\nprovider = \"local_fs\"\nagent = %q\npath = %q\nenable_auto_send_task_when_idle = true\n", pane, tasks))
	dctx, cancel := context.WithCancel(context.Background())
	runDaemon(t, dctx, cancel, h.Daemon)
	followStatus(t, dctx, cli, h, pane)
	rec := paneEscalation(t, h, pane, domain.SituationUnclassifiable)

	if err := h.App().Resolve(ctx, rec.ID, "Circle", true); err == nil ||
		!strings.Contains(err.Error(), "answer it in the agent's pane") {
		t.Errorf("the operator's reply = %v, want it refused", err)
	}
	time.Sleep(3 * time.Second) // a stray send would show by now
	now, err := cli.ReadPaneVisible(ctx, pane, 60)
	if err != nil {
		t.Fatal(err)
	}
	if !domain.ClaudeQuestionUnanswerable(now) || strings.Contains(now, "[✔]") || strings.Contains(now, "pineapple") ||
		strings.Count(now, "[ ]") != strings.Count(form, "[ ]") {
		t.Fatalf("something reached the form.\npane:\n%s", now)
	}
	if b, err := os.ReadFile(tasks); err != nil || strings.TrimSpace(string(b)) != task {
		t.Errorf("the task left the list: %q (%v)", b, err)
	}
}

// TestRealClaudeCheckboxFirstFormIsAnswered is the multi-tab form whose FIRST
// tab has checkboxes, which herdr reports "done" as well. It has a deliverer, so
// the daemon must capture all its tabs from that status, escalate it ONCE
// although the sweep itself flips herdr's status between tabs, and submit the
// operator's series.
func TestRealClaudeCheckboxFirstFormIsAnswered(t *testing.T) {
	requireClaude(t)
	cli := herdr.NewCLI()
	pane := startClaudeAgent(t, cli, t.TempDir())
	ctx := t.Context()
	form := askClaude(t, cli, pane, "Use the AskUserQuestion tool right now and nothing else. Ask exactly two "+
		"questions with no previews: (1) header 'Colors', question 'Which colors?', multiSelect true, options Red, "+
		"Green and Blue; (2) header 'Shape', question 'Which shape?', multiSelect false, options Circle and Square.",
		"Which colors?", "Submit")

	status := herdrStatus(t, cli, pane)
	t.Logf("herdr reports the checkbox tab %q", status)
	if s := classify.New(nil).Classify("claude", status, form); s.Type != domain.SituationChoice || s.TabCount != 3 {
		t.Fatalf("classified %s with %d tabs at %q, want a 3-tab choice.\npane:\n%s", s.Type, s.TabCount, status, form)
	}

	h := newTestDaemon(t, cli, pane, "")
	dctx, cancel := context.WithCancel(context.Background())
	runDaemon(t, dctx, cancel, h.Daemon)
	followStatus(t, dctx, cli, h, pane)
	rec := paneEscalation(t, h, pane, domain.SituationChoice)
	time.Sleep(10 * time.Second) // a sweep that re-triggered itself would add rows
	audits, err := h.Store.AuditLog(ctx, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(audits) != 1 {
		t.Errorf("%d audit rows for one standing form, want 1: %+v", len(audits), audits)
	}

	if err := h.App().Resolve(ctx, rec.ID, "1,2 2 1", true); err != nil {
		now, _ := cli.ReadPaneVisible(ctx, pane, 60)
		t.Fatalf("resolving the form: %v\npane:\n%s", err, now)
	}
	last := ""
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		last, _ = cli.ReadPaneVisible(ctx, pane, 60)
		if !domain.ClaudeQuestionStanding(last) && strings.Contains(last, "Which colors? → Red, Green") &&
			strings.Contains(last, "Which shape? → Square") {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("the form was not submitted with Red, Green / Square.\npane:\n%s", last)
}
