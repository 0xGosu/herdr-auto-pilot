//go:build integration

// Package integration holds LOCAL, real-dependency tests: they drive an
// actual running herdr (and, for the claude cases, a real Claude Code CLI).
// They are excluded from the normal build and from CI by the `integration`
// build tag — run them by hand after finishing a feature:
//
//	go test -tags integration ./test/integration/ -v
//
// Each test SKIPS (never fails) when its dependency is unavailable, so the
// suite is safe to run anywhere; it only asserts when the real tools are
// present. See CLAUDE.md → "Local integration suite".
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/classify"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/herdr"
	"github.com/0xGosu/herdr-auto-pilot/internal/mcqdeliver"
)

// herdrBin resolves the herdr binary the same way the plugin does.
func herdrBin() string {
	if b := os.Getenv("HERDR_BIN_PATH"); b != "" {
		return b
	}
	return "herdr"
}

// requireHerdr skips the test unless a herdr instance is reachable.
func requireHerdr(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath(herdrBin()); err != nil {
		t.Skipf("herdr binary not found (%v); skipping real-herdr integration test", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(ctx, herdrBin(), "pane", "list").Run(); err != nil {
		t.Skipf("herdr not responding to `pane list` (%v); skipping", err)
	}
}

// runHerdr runs a herdr CLI command and returns trimmed stdout.
//
// The failure message carries stderr, where herdr puts the reason: a bare
// "exit status 1" cannot tell an unknown verb (exit 2, usage banner) from a
// refused operation (exit 1, JSON error body), which is exactly the
// distinction that matters when herdr reshapes its CLI under the suite.
func runHerdr(t *testing.T, args ...string) string {
	t.Helper()
	// `agent start` waits for the agent's REPL, which can exceed a short
	// bound on a cold start; every other call here is a fast control action.
	timeout := 10 * time.Second
	if len(args) >= 2 && args[0] == "agent" && args[1] == "start" {
		timeout = 150 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, herdrBin(), args...)
	var errb strings.Builder
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("herdr %s: %v (stderr: %s)",
			strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(string(out))
}

// tryHerdr runs a best-effort herdr command with a bounded timeout, ignoring
// the result — used for fire-and-forget keystrokes and teardown so a stuck
// herdr can never wedge the test loop or cleanup.
func tryHerdr(args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, herdrBin(), args...).Run()
}

// newScratchPane opens a throwaway WORKSPACE and returns its root pane id,
// closing the workspace when the test ends.
//
// herdr 0.7.5 reshaped `agent start` to `--kind KIND --pane ID`: it now starts a
// KNOWN agent kind in an EXISTING pane, and can no longer launch an arbitrary
// command as a named agent (the old `agent start <name> --cwd D -- <argv>` exits
// 2). So a pane is created first, and what runs in it is a separate step.
//
// A workspace of its own, never a tab: `tab create` without `--workspace` lands
// in whichever workspace the UI has focused, so the suite's agents used to open
// beside whatever the operator (or the orchestrator) was looking at. Every
// input here names its pane explicitly, but a scratch agent has no business
// sitting in someone else's workspace.
func newScratchPane(t *testing.T, cwd, label string) string {
	t.Helper()
	out := runHerdr(t, "workspace", "create", "--cwd", cwd, "--label", "hap-itest-"+label, "--no-focus")
	var resp struct {
		Result struct {
			Workspace struct {
				WorkspaceID string `json:"workspace_id"`
			} `json:"workspace"`
			RootPane struct {
				PaneID string `json:"pane_id"`
			} `json:"root_pane"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &resp); err != nil {
		t.Fatalf("parse workspace create output: %v (%s)", err, out)
	}
	ws, pane := resp.Result.Workspace.WorkspaceID, resp.Result.RootPane.PaneID
	if ws == "" || pane == "" {
		t.Fatalf("no workspace or pane id in workspace create output: %s", out)
	}
	t.Cleanup(func() { tryHerdr("workspace", "close", ws) })
	return pane
}

// startAgentInPane runs `agent start`, retrying while herdr reports the pane is
// not yet an available shell.
//
// `agent start` requires the pane to be AT its interactive shell prompt and
// refuses with `agent_pane_busy` otherwise. A pane created moments ago has often
// not finished spawning its shell, so the first attempt loses that race —
// observed failing a real run. Skips (never fails) on any other error, matching
// the rest of this suite.
func startAgentInPane(t *testing.T, pane, name, kind string, agentArgs ...string) {
	t.Helper()
	args := append([]string{"agent", "start", name, "--kind", kind, "--pane", pane,
		"--timeout", "120000"}, agentArgs...)
	deadline := time.Now().Add(45 * time.Second)
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 130*time.Second)
		out, err := exec.CommandContext(ctx, herdrBin(), args...).CombinedOutput()
		cancel()
		if err == nil {
			return
		}
		// Claude is running but stopped at its folder-trust dialog, which herdr
		// reports blocked (verified, herdr 0.9.1); the caller's readiness loop
		// answers it. agy gets the same refusal at its own trust prompt
		// (herdr 0.9.5, agy 1.5.2), and startAgyAgent's loop clears that one —
		// before this, every real-agy case silently skipped here.
		if (kind == "claude" || kind == "agy") && strings.Contains(string(out), "agent_not_ready") &&
			strings.Contains(string(out), "blocked during startup") {
			return
		}
		if !strings.Contains(string(out), "agent_pane_busy") || !time.Now().Before(deadline) {
			t.Skipf("could not start %s in pane %s: %v (%s)", kind, pane, err, out)
		}
		time.Sleep(2 * time.Second)
	}
}

// agentNameMaxLen is herdr's limit: an agent name must start with a lowercase
// letter and hold 1-32 characters of [a-z0-9_-].
const agentNameMaxLen = 32

// sanitizeAgentName reduces a test name to something herdr accepts as an agent
// name. Truncation keeps the LEADING characters, which is what distinguishes
// one case from another here — the shared "TestRealClaude" prefix plus the
// first distinguishing word fits well inside the limit.
func sanitizeAgentName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case b.Len() > 0 && !strings.HasSuffix(b.String(), "-"):
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > agentNameMaxLen {
		out = strings.Trim(out[:agentNameMaxLen], "-")
	}
	// Must start with a letter, and never be empty.
	if out == "" || out[0] < 'a' || out[0] > 'z' {
		out = "itest" + out
		if len(out) > agentNameMaxLen {
			out = out[:agentNameMaxLen]
		}
	}
	return out
}

// startScriptAgent runs a shell script in a scratch pane and tells herdr the
// pane hosts a blocked claude, so the daemon's agent discovery sees it.
//
// The stand-in is deliberately a script, not a real agent: these cases assert
// hap's DELIVERY, which must not depend on an LLM. Note the one thing such a
// pane cannot receive — `agent prompt` refuses any pane whose reported agent is
// not its foreground process (`agent_not_ready`), so a script stand-in only ever
// gets the typed route (`pane send-text` / `pane send-keys`). That is exactly
// the route a menu digit takes, which is what these tests are for.
func startScriptAgent(t *testing.T, name, body string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), name+".sh")
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	pane := newScratchPane(t, "/tmp", name)
	runHerdr(t, "pane", "run", pane, "bash "+script)
	runHerdr(t, "pane", "report-agent", pane,
		"--source", "hap-itest", "--agent", "claude", "--state", "blocked")
	return pane
}

// fillViewportSh is shell that pushes a scratch pane's output past its own
// viewport before the interesting part is printed.
//
// It exists because `pane read --source recent` — the source the DAEMON
// classifies from — is a scrollback-shaped delta, not the screen: verified live
// (2026-09-10, herdr 0.8.2) it returns EMPTY for a pane whose entire output
// still fits on screen, and returns content once that output has scrolled. Every
// real agent pane has scrolled (a live claude pane returns kilobytes), which is
// why production never meets this; a five-line scratch script had not, so the
// daemon captured nothing and escalated `unclassifiable` / `over_masked` instead
// of consulting — with no wall-clock involved. Only the cases that drive the real
// daemon need it; the delivery cases read `--source visible` and are unaffected,
// but they share these helpers and a scrolled pane is no worse for them.
//
// The height comes from `tput lines` INSIDE the pane, so the fixture does not
// silently depend on how tall the operator's terminal happens to be — which is
// the same class of hidden environmental assumption as the fixed sleep this
// replaces. Digit-free filler on purpose: the classifier masks numbers to
// placeholders, and a salient made mostly of placeholders trips the over-masking
// floor, which is the other way these captures fail.
const fillViewportSh = "for _ in $(seq 1 $(( $(tput lines 2>/dev/null || echo 60) + 20 ))); do " +
	"echo 'preparing the workspace, one moment please'; done\n"

// startMenuAgent spawns a scratch agent that presents a numbered menu
// (bash `select`, exactly the shape Claude's approvals use) and returns its
// pane id. The agent writes its picked option to markerPath.
func startMenuAgent(t *testing.T, markerPath string) string {
	t.Helper()
	return startScriptAgent(t, "hapitest", "#!/bin/bash\n"+
		fillViewportSh+
		"echo 'Do you want to proceed?'\n"+
		"select x in Yes No; do echo \"$x\" > "+markerPath+"; break; done\n"+
		"sleep 60\n")
}

// paneTextTimeout bounds every "has the scratch pane painted yet" wait.
//
// Generous because the thing being waited on is a shell start plus a script's
// first write, and the suite's own daemons reconcile the whole herd at the same
// moment. The alternative to waiting is what issue #397 was: a fixed sleep that
// held on an idle machine and lost under full-suite load.
const paneTextTimeout = 15 * time.Second

// waitForPaneText blocks until want is on the pane's screen, failing the test
// (never skipping) if it never arrives — a scratch pane that does not paint is a
// broken fixture, and falling through would classify an empty screen instead.
//
// It reads --source visible, deliberately: --source recent is a CONSUMING delta,
// so polling it here would eat the very capture the daemon under test is about
// to take.
func waitForPaneText(t *testing.T, cli *herdr.CLI, pane, want string) {
	t.Helper()
	last := ""
	deadline := time.Now().Add(paneTextTimeout)
	for time.Now().Before(deadline) {
		if content, err := cli.ReadPaneVisible(context.Background(), pane, 20); err == nil {
			last = content
			if strings.Contains(content, want) {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("%q never appeared in scratch pane %s within %s; last read:\n%s",
		want, pane, paneTextTimeout, last)
}

func waitForMenu(t *testing.T, cli *herdr.CLI, pane string) {
	t.Helper()
	waitForPaneText(t, cli, pane, "1) Yes")
}

// TestRealPaneInfo verifies the InspectorPort against a live herdr pane:
// PaneInfo must report the pane's ids and working directory.
func TestRealPaneInfo(t *testing.T) {
	requireHerdr(t)
	cli := herdr.NewCLI()
	marker := filepath.Join(t.TempDir(), "picked")
	pane := startMenuAgent(t, marker)

	info, err := cli.PaneInfo(context.Background(), pane)
	if err != nil {
		t.Fatal(err)
	}
	if info.PaneID != pane {
		t.Errorf("pane id = %q, want %q", info.PaneID, pane)
	}
	if info.WorkspaceID == "" || info.TabID == "" {
		t.Errorf("expected workspace/tab ids, got %+v", info)
	}
	// /tmp is a symlink on macOS (/private/tmp); compare resolved paths.
	wantCwd, _ := filepath.EvalSymlinks("/tmp")
	gotCwd, _ := filepath.EvalSymlinks(info.Cwd)
	if gotCwd != wantCwd {
		t.Errorf("cwd = %q, want /tmp (resolved %q)", info.Cwd, wantCwd)
	}
	// The AGE reset on pane-id recycling (issue #158) hangs off this field —
	// surface herdr dropping/renaming it. Skip (never fail) so a herdr
	// predating terminal_id still runs the suite clean.
	if info.TerminalID == "" {
		t.Skipf("herdr reported no terminal_id (pre-terminal_id herdr, or the field was renamed): %+v", info)
	}
}

// TestRealConfirmDeliversMenuDigit is the end-to-end regression for the send
// bug: an operator confirming an approval whose learned reply is the option
// LABEL ("Yes") must actually select the numbered menu — i.e. the plugin
// delivers the digit "1", not the ignored literal "Yes".
//
// Since 0.8.0 that delivery is the DAEMON's, so proving it needs one: the App
// queues an agent_actions row and waits for the owning node's daemon to type it.
// This test therefore runs its own daemon over its own temp store (see
// testDaemon.App for why every field of that wiring is load-bearing) rather than
// borrowing the operator's live one — which would mean writing the suite's
// scratch rows into the real store, and under the turso engine pushing them to
// the operator's cloud database. Issue #396.
func TestRealConfirmDeliversMenuDigit(t *testing.T) {
	requireHerdr(t)
	cli := herdr.NewCLI()
	marker := filepath.Join(t.TempDir(), "picked")
	pane := startMenuAgent(t, marker)
	waitForMenu(t, cli, pane)

	h := newTestDaemon(t, cli, "")
	ctx, cancel := context.WithCancel(context.Background())
	runDaemon(t, ctx, cancel, h.Daemon)
	app := h.App()

	id, err := h.Store.AppendAudit(ctx, domain.AuditRecord{
		AgentID: pane, SituationType: domain.SituationApproval, Trigger: "t",
		Action: "escalated", Status: "escalated",
		Suggestion: "LLM suggested: Yes", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Confirm(ctx, id, true); err != nil {
		t.Fatal(err)
	}

	// The menu should have recorded the picked option.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(marker); err == nil {
			if got := strings.TrimSpace(string(b)); got == "Yes" {
				return // option 1 selected → digit was delivered correctly
			} else {
				t.Fatalf("menu picked %q, want Yes (digit 1)", got)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("confirm did not drive the menu selection (send did not land)")
}

// startRemoteEnvAgent spawns a scratch agent that renders Claude's "Select
// remote environment" picker in the CARET binding (a digit moves ❯, Enter
// commits — the stricter of the two possible protocols) and returns its pane
// id. The committed environment label is written to markerPath.
func startRemoteEnvAgent(t *testing.T, markerPath string) string {
	t.Helper()
	body := `#!/bin/bash
caret=1
render() {
  printf '\033[2J\033[H'
  echo '   Select remote environment'
  echo
  echo '   Configure environments at: https://claude.ai/code'
  echo
  for i in 1 2 3 4; do
    mark='  '; [ "$i" -eq "$caret" ] && mark='❯ '
    suffix=''; [ "$i" -eq 1 ] && suffix=' ✔'
    echo "   ${mark}${i}. Env-${i} (env_0${i}ABCDEFGHIJKLMNOPQRSTUVWX)${suffix}"
  done
  echo
  echo '   Enter to select · Esc to cancel'
}
render
while IFS= read -r -s -n1 key; do
  case "$key" in
    [1-4]) caret=$key; render ;;
    '') echo "Env-${caret}" > 'MARKER'; printf '\033[2J\033[H'; echo 'Environment selected.'; break ;;
  esac
done
sleep 60
`
	return startScriptAgent(t, "hapitest-remote-env",
		strings.ReplaceAll(body, "MARKER", markerPath))
}

// TestRealConfirmDeliversRemoteEnvSelection drives the remote-environment
// picker end to end against a real herdr: an operator confirming the learned
// environment LABEL must land the selection via the adaptive keystroke
// deliverer (digit moves the caret, Enter commits) — a plain text send would
// leave the picker standing.
func TestRealConfirmDeliversRemoteEnvSelection(t *testing.T) {
	requireHerdr(t)
	cli := herdr.NewCLI()
	marker := filepath.Join(t.TempDir(), "picked")
	pane := startRemoteEnvAgent(t, marker)

	// Wait for the picker to render; fail loudly if it never does — falling
	// through would produce a far less diagnosable Confirm error (or even a
	// stray text send into the pane).
	rendered := false
	lastRead := ""
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if content, err := cli.ReadPaneVisible(context.Background(), pane, 20); err == nil {
			lastRead = content
			if _, ok := domain.ClaudeRemoteEnvForm(content); ok {
				rendered = true
				break
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !rendered {
		t.Fatalf("picker never rendered; last read %q", lastRead)
	}

	// A daemon of its own for the same reason the menu-digit case has one: the
	// confirm is queued, and only a daemon over THIS store will type it.
	h := newTestDaemon(t, cli, "")
	dctx, cancel := context.WithCancel(context.Background())
	runDaemon(t, dctx, cancel, h.Daemon)
	app := h.App()

	ctx := context.Background()
	id, err := h.Store.AppendAudit(ctx, domain.AuditRecord{
		AgentID: pane, AgentType: "claude", SituationType: domain.SituationApproval,
		Trigger: "t", Action: "escalated", Status: "escalated",
		Suggestion: "LLM suggested: Env-3 (env_03ABCDEFGHIJKLMNOPQRSTUVWX)", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Confirm(ctx, id, true); err != nil {
		t.Fatal(err)
	}

	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(marker); err == nil {
			if got := strings.TrimSpace(string(b)); got == "Env-3" {
				return // caret reached option 3 and Enter committed it
			} else {
				t.Fatalf("picker committed %q, want Env-3", got)
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("confirm did not commit the environment selection")
}

// claudeModel is the model alias the real-claude cases run with; haiku keeps
// responses fast. Override with HAP_ITEST_CLAUDE_MODEL.
func claudeModel() string {
	if m := os.Getenv("HAP_ITEST_CLAUDE_MODEL"); m != "" {
		return m
	}
	return "haiku"
}

// startClaudeAgent launches an interactive Claude Code session in a herdr
// pane, with permission prompting on so a Bash tool call raises an approval
// menu, and returns its pane id. It also answers the first-run folder-trust
// dialog "Yes, I trust this folder" so the REPL is ready for input. extra is
// appended to claude's own argv.
func startClaudeAgent(t *testing.T, cli *herdr.CLI, cwd string, extra ...string) string {
	t.Helper()
	// herdr 0.7.5: `agent start` names a KIND and an EXISTING pane, and the
	// agent's own argv follows `--`. `--timeout` is generous because a cold
	// claude can take a while to reach its REPL, and herdr waits for that
	// rather than returning a pane that is not accepting input yet.
	// Unique per test: herdr agent names must not collide, and a pane closed
	// by a previous test's cleanup is not necessarily deregistered yet — a
	// shared "hapclaude" made whichever case ran second fail to start.
	name := sanitizeAgentName(t.Name())
	pane := newScratchPane(t, cwd, name)
	startAgentInPane(t, pane, name, "claude",
		append([]string{"--", "--model", claudeModel(), "--permission-mode", "default"}, extra...)...)

	// Claude asks to trust a new folder on first start. It is answered BY LABEL:
	// the caret starts on "No, exit" in 2.1.301 (it was on the trust row in
	// 2.1.206), so the bare Enter this used to press would quit claude. Wait for
	// the REPL prompt.
	deadline := time.Now().Add(40 * time.Second)
	for time.Now().Before(deadline) {
		content, _ := cli.ReadPaneVisible(context.Background(), pane, 30)
		if _, ok := domain.ClaudeFolderTrust(content); ok {
			if err := mcqdeliver.ClaudeFolderTrust(context.Background(), folderTrustKeys(cli, pane),
				content, "Yes, I trust this folder"); err != nil {
				t.Logf("answering the folder-trust dialog: %v", err)
			}
			time.Sleep(3 * time.Second)
			continue
		}
		// Ready REPL = the input caret plus the status bar's context-window
		// percentage (e.g. "(0%)") — model-independent, unlike the model
		// name, so a full-id HAP_ITEST_CLAUDE_MODEL still matches. Both can
		// flash mid-boot before input is accepted, so settle first.
		// (Screen shapes verified against Claude Code 2.1.206.)
		if strings.Contains(content, "❯") && strings.Contains(content, "%)") {
			time.Sleep(4 * time.Second)
			return pane
		}
		time.Sleep(1 * time.Second)
	}
	t.Skip("claude REPL did not become ready within 40s (slow start or unauthenticated claude)")
	return pane
}

// driveToApproval sends prompt to claude and waits for an approval menu,
// re-sending once if the first attempt does not surface a prompt (a keystroke
// lost to a still-initializing REPL is the common flake).
func driveToApproval(t *testing.T, cli *herdr.CLI, pane, prompt string) (domain.Situation, bool) {
	t.Helper()
	for attempt := 0; attempt < 2; attempt++ {
		if err := cli.Send(context.Background(), pane, prompt); err != nil {
			t.Fatalf("send prompt to claude: %v", err)
		}
		if sit, ok := waitForApproval(t, cli, pane, 45*time.Second); ok {
			return sit, true
		}
	}
	return domain.Situation{}, false
}

// waitForApproval polls the pane's visible screen until the classifier sees
// an approval/choice with a numbered option set, and returns that situation.
// It returns ok=false if no approval menu appears within the deadline (e.g.
// claude auto-approved or never called the tool) so the caller can skip.
func waitForApproval(t *testing.T, cli *herdr.CLI, pane string, within time.Duration) (domain.Situation, bool) {
	t.Helper()
	cls := classify.New(nil)
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		content, err := cli.ReadPaneVisible(context.Background(), pane, 60)
		if err == nil {
			s := cls.Classify("claude", "blocked", content)
			if (s.Type == domain.SituationApproval || s.Type == domain.SituationChoice) &&
				len(domain.ParseNumberedOptions(content)) > 0 {
				return s, true
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	return domain.Situation{}, false
}

// TestRealClaudeConsult drives a REAL Claude Code session end to end: it
// makes claude raise an approval menu, then confirms it through the plugin's
// send path and verifies the menu digit actually reached claude (the command
// runs). Gated behind HAP_ITEST_CLAUDE=1 — it needs an authenticated claude
// and spends tokens. Skips (never fails) if it cannot elicit a prompt.
func TestRealClaudeConsult(t *testing.T) {
	if os.Getenv("HAP_ITEST_CLAUDE") != "1" {
		t.Skip("set HAP_ITEST_CLAUDE=1 to run the real Claude consult test")
	}
	requireHerdr(t)
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skipf("claude CLI not found: %v", err)
	}

	cli := herdr.NewCLI()
	work := t.TempDir()

	// The marker must live OUTSIDE claude's auto-approved directories
	// (/tmp, /workspaces, ~/.claude and the trusted cwd) so touching it
	// actually raises a permission prompt. A dotfile in $HOME's root
	// qualifies and is cross-platform.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("cannot resolve home dir: %v", err)
	}
	// Per-PID name so concurrent runs don't collide, and a SIGKILL leaves at
	// most one identifiable stray file.
	marker := filepath.Join(home, fmt.Sprintf(".hap-claude-itest-marker-%d", os.Getpid()))
	_ = os.Remove(marker)
	t.Cleanup(func() { _ = os.Remove(marker) })

	pane := startClaudeAgent(t, cli, work)

	// Ask claude to run a Bash command it must request permission for; it
	// renders a numbered "Do you want to proceed?" menu — exactly the shape
	// the send fix targets.
	prompt := "Use the Bash tool to run exactly this one command and nothing else: touch " + marker
	sit, ok := driveToApproval(t, cli, pane, prompt)
	if !ok {
		t.Skip("claude did not raise an approval menu (auto-approved or slow); nothing to assert")
	}
	t.Logf("claude approval detected; options=%v", sit.Options)

	// Confirm through the plugin, exactly as an operator pressing Enter in
	// the Escalations tab would: the learned reply is the LABEL "Yes"; the
	// send fix must deliver the menu digit so claude proceeds.
	//
	// Its own daemon, like the two script-stand-in cases: this construction is
	// what hid #396 behind HAP_ITEST_CLAUDE — an App with no DaemonInfo and a
	// throwaway store cannot deliver anything since 0.8.0, so anyone enabling the
	// real-claude cases to check something else met the same refusal with no clue
	// why.
	//
	// Note what starting it HERE means: the approval is already standing, so the
	// daemon's startup reconcile captures that pane and raises its own escalation
	// for it before the confirm below lands. Harmless only because the store is
	// fresh — with no graduated rule, that pass can escalate and never send, so it
	// cannot answer the menu out from under this test. A fixture that ever seeded
	// a rule into this store would break that, not this test's own logic.
	h := newTestDaemon(t, cli, "")
	dctx, cancel := context.WithCancel(context.Background())
	runDaemon(t, dctx, cancel, h.Daemon)
	app := h.App()
	ctx := context.Background()
	id, err := h.Store.AppendAudit(ctx, domain.AuditRecord{
		AgentID: pane, SituationType: domain.SituationApproval, Trigger: "t",
		Action: "escalated", Status: "escalated",
		Suggestion: "LLM suggested: Yes", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Confirm(ctx, id, true); err != nil {
		t.Fatal(err)
	}

	// If the digit reached claude, the approval clears and the Bash command
	// runs, creating the marker file.
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(marker); err == nil {
			return // claude proceeded — the digit landed
		}
		time.Sleep(500 * time.Millisecond)
	}
	pane1, _ := cli.ReadPaneVisible(ctx, pane, 40)
	t.Fatalf("claude did not proceed after confirm; the menu digit did not land.\npane:\n%s", pane1)
}

// formStanding reports whether an AskUserQuestion form is on screen and still
// owes an answer: a tab header whose live row marks a question unanswered. It
// reads the header through the PRODUCTION parser
// (domain.MCQTabHeaderUnanswered) so a header-syntax drift can not silently
// disagree with it — testing for a literal ☐ here made every case below SKIP
// once Claude Code v2.1.339 stopped drawing the box. The only thing it
// deliberately bypasses is MultiTabForm's live-form corroboration, which is
// the regression surface the test below must be able to fail on rather than
// skip past. Answered/submitted forms mark every question answered, so a
// header left rendered in the transcript does not read as standing.
func formStanding(content string) bool {
	n, ok := domain.MCQTabHeaderUnanswered(content)
	return ok && n > 0
}

// TestRealClaudeOneQuestionMultiSelectMCQDelivery drives a REAL Claude
// AskUserQuestion form with exactly ONE multi-select question and asserts the
// plugin toggles the choice, advances to Submit, and commits it.
//
// This is the shape that shipped broken: a one-question form has no sibling
// question to switch to, so Claude renders the plain selection footer instead
// of the tab-navigation one. MultiTabForm required that footer, so the form
// read as a plain menu and the daemon sent a bare digit — which on a checkbox
// question only TOGGLES the option. Nothing was committed, the Submit tab was
// never reached, and the agent stayed blocked while the audit row said the
// action was delivered (audit #41-#44, 2026-07-20; the retry toggled it back
// off, so the screen looked untouched).
//
// The unit suite pins the parser and the deliverer against a fake form; only
// this proves the real render still matches. Skips (never fails) when it cannot
// elicit the form.
func TestRealClaudeOneQuestionMultiSelectMCQDelivery(t *testing.T) {
	if os.Getenv("HAP_ITEST_CLAUDE") != "1" {
		t.Skip("set HAP_ITEST_CLAUDE=1 to run the real Claude one-question MCQ test")
	}
	requireHerdr(t)
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skipf("claude CLI not found: %v", err)
	}

	cli := herdr.NewCLI()
	pane := startClaudeAgent(t, cli, t.TempDir())

	// ONE question (so the footer carries no tab hint) whose options are
	// multi-select (so they render `[ ]` checkboxes a digit toggles).
	prompt := "Use the AskUserQuestion tool right now and nothing else. Ask exactly ONE " +
		"question, header 'Shape', question 'Which shapes do you like?', and allow MULTIPLE " +
		"answers to be selected (multiSelect true) with options Circle, Square and Triangle. " +
		"Do not give the options a preview."

	var form string
	ctx := t.Context()
	for attempt := 0; attempt < 2 && form == ""; attempt++ {
		if attempt > 0 {
			// Never type a prompt into a standing menu: its characters would be
			// consumed as selection keys and could commit a random answer.
			if content, err := cli.ReadPaneVisible(ctx, pane, 60); err == nil && formStanding(content) {
				t.Skip("claude rendered a form that is not one-question multi-select; nothing to assert")
			}
		}
		if err := cli.Send(ctx, pane, prompt); err != nil {
			t.Fatalf("send prompt to claude: %v", err)
		}
		tryHerdr("pane", "send-keys", pane, "enter")
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			content, err := cli.ReadPaneVisible(ctx, pane, 60)
			if err == nil && formStanding(content) &&
				domain.MultiSelectTab(domain.ExtractMCQForm(content)) {
				form = content
				break
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	if form == "" {
		t.Skip("claude did not render a one-question multi-select form; nothing to assert")
	}

	// The form IS on screen (header + checkbox options). From here a detection
	// miss is a failure, not a skip: that is precisely the bug.
	tabs, ok := domain.MultiTabForm(form)
	if !ok {
		t.Fatalf("a one-question form is standing but MultiTabForm did not detect it; "+
			"it would be answered as a plain menu.\npane:\n%s", form)
	}
	if tabs != 2 {
		t.Fatalf("tabs = %d, want 2 (one question + Submit).\npane:\n%s", tabs, form)
	}
	state, ok := domain.ClaudeTabForm(form)
	if !ok || state.Unanswered != 1 {
		t.Fatalf("ClaudeTabForm = %+v (ok=%v), want one unanswered tab.\npane:\n%s", state, ok, form)
	}
	t.Logf("one-question multi-select form is up: %d tabs, question %q", tabs, state.Question)

	// Toggle option 1 on the question tab, then Submit — what the daemon
	// delivers for the answer series "1 1" with tab 1 marked multi-select.
	err := mcqdeliver.ClaudeTabs(ctx, mcqdeliver.Config{
		Keys: cli, Read: cli.ReadPaneVisible, PaneID: pane,
		ReadLines: 60, KeyDelay: 250 * time.Millisecond,
	}, [][]string{{"1"}, {"1"}}, []bool{true, false})
	if err != nil {
		t.Fatalf("delivering the one-question multi-select form failed: %v", err)
	}

	// The form must be COMMITTED, not merely toggled: nothing still owes an
	// answer, AND the chosen option shows up in claude's answer. The second
	// half is what pins the toggle — the multi-select branch presses digits
	// without verifying them, so a delivery that toggled nothing (or toggled
	// on and back off, the audit #41-#44 behaviour) would still reach Submit,
	// commit an empty answer, and clear the form.
	var last string
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		content, err := cli.ReadPaneVisible(ctx, pane, 60)
		if err != nil {
			time.Sleep(500 * time.Millisecond)
			continue
		}
		last = content
		if !formStanding(content) && strings.Contains(content, "Circle") {
			return // committed — the toggled option is in the answer
		}
		time.Sleep(500 * time.Millisecond)
	}
	if formStanding(last) {
		t.Fatalf("the one-question form is still standing; the answer did not commit.\npane:\n%s", last)
	}
	t.Fatalf("the form was submitted but the chosen option never appears in the answer; "+
		"the digit did not toggle it.\npane:\n%s", last)
}

// TestRealClaudeMultiTabMCQDelivery drives a REAL Claude AskUserQuestion form
// with two plain single-select questions and asserts the plugin detects it as a
// multi-tab form and answers every tab through mcqdeliver.ClaudeTabs.
//
// This is the most common shape, and the one that shipped broken on Claude
// Code v2.1.339 (escalation #23): the tab header lost its arrows and boxes
// ("Ask  Shape   Speed   Submit"), so every tab read as a one-answer choice,
// no sweep ran, and a learned digit would have answered one tab and left the
// agent blocked. The other real-Claude MCQ cases did not catch it: they needed
// a layout (previews, a one-question tab row) v2.1.339 no longer draws, and
// skipped.
//
// The form is recognised WITHOUT the parser under test (its question and its
// Submit tab on screen), so a detection regression fails here rather than
// skipping. Skips (never fails) when it cannot elicit the form.
func TestRealClaudeMultiTabMCQDelivery(t *testing.T) {
	if os.Getenv("HAP_ITEST_CLAUDE") != "1" {
		t.Skip("set HAP_ITEST_CLAUDE=1 to run the real Claude multi-tab MCQ test")
	}
	requireHerdr(t)
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skipf("claude CLI not found: %v", err)
	}

	cli := herdr.NewCLI()
	pane := startClaudeAgent(t, cli, t.TempDir())
	quietOperatorDaemon(t, pane)
	ctx := t.Context()

	prompt := "Use the AskUserQuestion tool right now and nothing else. Ask exactly two " +
		"single-select questions with no previews: (1) header 'Shape', question 'Which shape?', " +
		"options Circle and Square; (2) header 'Speed', question 'Which speed?', options Fast and Slow."
	if err := cli.Send(ctx, pane, prompt); err != nil {
		t.Fatalf("send prompt to claude: %v", err)
	}
	tryHerdr("pane", "send-keys", pane, "enter")

	var form string
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		content, err := cli.ReadPaneVisible(ctx, pane, 60)
		if err == nil && strings.Contains(content, "Which shape?") &&
			!strings.Contains(content, "Which shape? →") &&
			strings.Contains(content, "Submit") && strings.Contains(content, "Esc to cancel") {
			form = content
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if form == "" {
		last, _ := cli.ReadPaneVisible(ctx, pane, 40)
		t.Skipf("claude did not draw the two-question form; nothing to assert.\npane:\n%s", last)
	}

	tabs, ok := domain.MultiTabForm(form)
	if !ok || tabs != 3 {
		t.Fatalf("a two-question form is standing but MultiTabForm = (%d,%v), want (3,true); "+
			"it would be answered as a plain menu.\npane:\n%s", tabs, ok, form)
	}
	state, ok := domain.ClaudeTabForm(form)
	if !ok || state.Unanswered != 2 || state.Question != "Which shape?" {
		t.Fatalf("ClaudeTabForm = %+v (ok=%v), want two unanswered tabs on %q.\npane:\n%s",
			state, ok, "Which shape?", form)
	}

	// "1 2 1": Circle, Slow, Submit — what the daemon delivers for that series.
	err := mcqdeliver.ClaudeTabs(ctx, mcqdeliver.Config{
		Keys: cli, Read: cli.ReadPaneVisible, PaneID: pane,
		ReadLines: 60, KeyDelay: 250 * time.Millisecond,
	}, [][]string{{"1"}, {"2"}, {"1"}}, []bool{false, false, false})
	if err != nil {
		last, _ := cli.ReadPaneVisible(ctx, pane, 60)
		t.Fatalf("delivering the two-question form failed: %v\npane:\n%s", err, last)
	}

	var last string
	deadline = time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		content, err := cli.ReadPaneVisible(ctx, pane, 60)
		if err == nil {
			last = content
			if _, standing := domain.MultiTabForm(content); !standing &&
				strings.Contains(content, "Which shape? → Circle") &&
				strings.Contains(content, "Which speed? → Slow") {
				return
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("the form was not submitted with Circle/Slow.\npane:\n%s", last)
}

// TestRealClaudePreviewMCQDelivery drives a REAL Claude AskUserQuestion form
// whose options carry PREVIEWS, and asserts the plugin actually answers it.
//
// This is the case the unit suite structurally cannot catch and that shipped
// broken: Claude binds digits differently depending on the rendering. On plain
// options the digit commits; on preview options it only moves the caret and
// ENTER commits. The old blind digit-per-tab delivery was therefore a silent
// no-op here — every tab stayed unanswered and the agent stayed blocked
// forever (audit #671/#672, reproduced as #676/#677 on 2026-07-16).
//
// Skips (never fails) when it cannot elicit the form, so it stays safe to run
// anywhere.
func TestRealClaudePreviewMCQDelivery(t *testing.T) {
	if os.Getenv("HAP_ITEST_CLAUDE") != "1" {
		t.Skip("set HAP_ITEST_CLAUDE=1 to run the real Claude preview-MCQ test")
	}
	requireHerdr(t)
	if _, err := exec.LookPath("claude"); err != nil {
		t.Skipf("claude CLI not found: %v", err)
	}

	cli := herdr.NewCLI()
	pane := startClaudeAgent(t, cli, t.TempDir())

	// EVERY option must carry a preview — that is what selects the
	// side-by-side rendering whose digits only move the caret.
	prompt := "Use the AskUserQuestion tool right now and nothing else. Ask exactly two " +
		"multiple-choice questions, and give EVERY option a multi-line 'preview' field " +
		"containing some ASCII art: (1) header 'Shape', question 'Which shape?', options " +
		"Circle and Square; (2) header 'Speed', question 'Which speed?', options Fast and Slow."

	var tabs int
	var form string
	ctx := context.Background()
	for attempt := 0; attempt < 2 && tabs == 0; attempt++ {
		if err := cli.Send(ctx, pane, prompt); err != nil {
			t.Fatalf("send prompt to claude: %v", err)
		}
		tryHerdr("pane", "send-keys", pane, "enter")
		deadline := time.Now().Add(60 * time.Second)
		for time.Now().Before(deadline) {
			content, err := cli.ReadPaneVisible(ctx, pane, 60)
			if err == nil {
				if n, ok := domain.MultiTabForm(content); ok && n >= 2 {
					tabs, form = n, content
					break
				}
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	if tabs == 0 {
		t.Skip("claude did not render a multi-tab question form; nothing to assert")
	}
	// Confirm we really got the PREVIEW rendering; a plain form would pass on
	// the old code too and prove nothing about this regression.
	if !strings.Contains(form, "Notes: press n to add notes") {
		t.Skipf("claude rendered a form without previews (%d tabs); this case needs the preview layout", tabs)
	}
	t.Logf("preview multi-tab form is up with %d tabs", tabs)

	// Answer option 1 on every tab, Submit included — exactly what the daemon
	// delivers for "1 1 1".
	groups := make([][]string, tabs)
	multi := make([]bool, tabs)
	for i := range groups {
		groups[i] = []string{"1"}
	}
	err := mcqdeliver.ClaudeTabs(ctx, mcqdeliver.Config{
		Keys: cli, Read: cli.ReadPaneVisible, PaneID: pane,
		ReadLines: 60, KeyDelay: 250 * time.Millisecond,
	}, groups, multi)
	if err != nil {
		t.Fatalf("delivering the preview form failed: %v", err)
	}

	// The form must be GONE: submitted, not merely nudged. The old code left
	// it standing with every tab still unanswered.
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		content, err := cli.ReadPaneVisible(ctx, pane, 60)
		if err == nil {
			if _, ok := domain.MultiTabForm(content); !ok {
				return // submitted — the answers landed
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
	last, _ := cli.ReadPaneVisible(ctx, pane, 60)
	t.Fatalf("the preview form is still standing; the answers did not land.\npane:\n%s", last)
}
