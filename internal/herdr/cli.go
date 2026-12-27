package herdr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/logging"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

var (
	_ ports.InspectorPort           = (*CLI)(nil)
	_ ports.VisiblePaneReader       = (*CLI)(nil)
	_ ports.KeystrokeSender         = (*CLI)(nil)
	_ ports.KeystrokeSequenceSender = (*CLI)(nil)
	_ ports.ChordSender             = (*CLI)(nil)
	_ ports.AgentAwareSender        = (*CLI)(nil)
	_ ports.SubmitRetryWaiter       = (*CLI)(nil)
	_ ports.ClaudeTypedInputSetter  = (*CLI)(nil)
)

const (
	codexSecondEnterDelay = 300 * time.Millisecond
	// submitRetryBaseDelay is the first status-gated retry-Enter delay;
	// each subsequent retry doubles it (300, 600, 1200, 2400ms).
	submitRetryBaseDelay = 300 * time.Millisecond
	// submitRetryMax caps the status-gated retry Enters per send.
	submitRetryMax = 4
	// statusProbeTimeout bounds each retry-loop herdr query (status poll,
	// pane read) so a wedged herdr costs at most ~2s per probe instead of
	// the full CLI timeout, keeping the caller's worst-case stall bounded.
	statusProbeTimeout = 2 * time.Second
)

// CLI issues one-shot Herdr control actions through the herdr binary
// (HERDR_BIN_PATH), which stays portable across Unix sockets and Windows
// named pipes (IR-002/IR-003).
type CLI struct {
	BinPath string
	Timeout time.Duration
	// retryBaseDelay overrides submitRetryBaseDelay in tests (0 = default).
	retryBaseDelay time.Duration
	// startBusyDelay overrides agentStartBusyDelay in tests (0 = default).
	startBusyDelay time.Duration

	// SocketPath is herdr's control socket, the transport for TYPED input
	// (see typed.go); empty means type through the CLI.
	SocketPath string
	// dialSocket overrides the typed-input socket transport in tests.
	dialSocket func(ctx context.Context) (net.Conn, error)
	// typedGap / typedSettle override the typed-input pacing in tests
	// (0 = default).
	typedGap, typedSettle time.Duration
	// typeClaude is [agents] claude_typed_input, pushed in by the daemon on
	// every config (re)load (SetClaudeTypedInput). Atomic: sends to different
	// panes run concurrently with a reload.
	typeClaude atomic.Bool
	typedSeq   atomic.Uint64

	// sendShape caches which text-submission CLI shape this herdr supports
	// (see submitText). Atomic: concurrent sends to different panes share it.
	sendShape atomic.Int32

	// Submit-retry workers run detached from the send call (the daemon's
	// monitor loop must never absorb their backoff sleeps); a newer send to
	// the same pane supersedes the previous worker.
	retryMu      sync.Mutex
	retryCancels map[string]context.CancelFunc
	retryWG      sync.WaitGroup
}

// NewCLI resolves the herdr binary from HERDR_BIN_PATH (falling back to
// "herdr" on PATH for standalone use).
func NewCLI() *CLI {
	bin := os.Getenv("HERDR_BIN_PATH")
	if bin == "" {
		bin = "herdr"
	}
	return &CLI{BinPath: bin, Timeout: 15 * time.Second, SocketPath: SocketPath()}
}

// SetClaudeTypedInput switches how text reaches a claude agent
// (ports.ClaudeTypedInputSetter): on, a message Claude would receive as a
// PASTE is typed in paced keystroke bursts instead (see typed.go).
func (c *CLI) SetClaudeTypedInput(on bool) {
	c.typeClaude.Store(on)
}

func (c *CLI) run(ctx context.Context, args ...string) (string, error) {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	return c.runFor(ctx, timeout, args...)
}

// runFor is run with an explicit deadline, for the one call (agent start)
// that legitimately waits far longer than a control action.
func (c *CLI) runFor(ctx context.Context, timeout time.Duration, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.BinPath, args...)
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("herdr %s: %w (stderr: %s)",
			strings.Join(args[:min(2, len(args))], " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// Send delivers input text to the target agent pane and submits it — see
// submitText for the two herdr CLI shapes this spans.
func (c *CLI) Send(ctx context.Context, paneID, input string) error {
	return c.send(ctx, paneID, input, sendBehavior{})
}

// sendBehavior selects the per-agent-type submit hardening applied by send.
type sendBehavior struct {
	codexDoubleEnter bool // delayed extra Enter, only after an explicit one
	retrySubmit      bool // status-gated exponential retry Enters
	typeClaude       bool // type what claude would read as a paste (typed.go)
}

// SendToAgent hardens submission per agent type. Codex treats rapidly injected
// text as a paste burst and interprets the first immediate Enter as a newline,
// so a send that pressed Enter ITSELF gets a delayed second one; a multi-line
// send goes out through `agent prompt`, whose Enter is encoded into the same
// request and is not swallowed, so it gets none (see send). Codex and Claude
// additionally get status-gated retry Enters: when the agent was idle/done
// before the send and its status has not moved afterwards, Enter is pressed
// again with exponential backoff until the status changes (submitRetryMax
// attempts max). With [agents] claude_typed_input on, Claude also gets text it
// would read as a paste TYPED instead (see submitText).
func (c *CLI) SendToAgent(ctx context.Context, paneID, agentType, input string) error {
	kind := strings.ToLower(strings.TrimSpace(agentType))
	return c.send(ctx, paneID, input, sendBehavior{
		codexDoubleEnter: kind == "codex",
		retrySubmit:      kind == "codex" || kind == "claude",
		typeClaude:       kind == "claude" && c.typeClaude.Load(),
	})
}

func (c *CLI) send(ctx context.Context, paneID, input string, b sendBehavior) error {
	// Snapshot BEFORE the send; only a cleanly idle/done agent arms the
	// retry loop — a blocked agent's standing menu must never receive stray
	// Enters (they could commit a default option).
	// snapshot is the raw status (any value), which the typed route compares
	// against before its own Enter; preStatus is the retry loop's baseline.
	preStatus, snapshot, retry := "", "", false
	if b.retrySubmit {
		if st, ok := c.probeAgentStatus(ctx, paneID); ok {
			snapshot = st
			if st != "" && !domain.AgentBusy(st) {
				preStatus, retry = st, true
			}
		}
	}
	explicitEnter, err := c.submitText(ctx, paneID, input, b.typeClaude, snapshot)
	if err != nil {
		return err
	}
	// The codex second Enter repairs ONE failure mode: codex reads rapidly
	// injected text as a paste burst and swallows the immediately following
	// Enter as a newline. That only happens when the Enter is a separate
	// keystroke we sent ourselves. `agent prompt` encodes the submit inside the
	// same bracketed-paste-aware request, so there is nothing to repair — and
	// firing it anyway lands a bare Enter 300ms later on whatever codex has put
	// on screen by then, which can submit a blank turn or accept a focused
	// control. Gate it on having actually pressed Enter.
	if b.codexDoubleEnter && explicitEnter {
		if err := sleepCtx(ctx, codexSecondEnterDelay); err != nil {
			return err
		}
		if _, err := c.run(ctx, "pane", "send-keys", paneID, "enter"); err != nil {
			return err
		}
	}
	if retry {
		c.spawnSubmitRetry(ctx, paneID, preStatus)
	}
	return nil
}

// `agent prompt` spans two herdr CLI generations, so the paste route resolves
// the verb once and remembers it: a herdr that does not know it makes every
// multi-line send pay a doomed probe otherwise. The typed route deliberately
// does NOT cache — `pane send-text` is an old pane primitive present in every
// supported herdr, so its fallback is a safety net that should never fire.
const (
	sendShapeUnresolved int32 = iota
	sendShapeAgentPrompt
	sendShapeLegacySend
)

// submitText delivers input to the agent pane AND submits it.
//
// herdr 0.7.5 removed `agent send` — the whole verb, not a flag — so every send
// failed with exit status 2 and a usage banner, which reached operators as
// "nothing can be handed to an agent any more". Nothing replaces it one-for-one,
// because `agent send` quietly did TWO things and the survivors split them:
//
//   - `pane send-text` writes the text as literal terminal input. A digit
//     therefore reaches a numbered menu as the KEY it is, which is how an
//     approval gets answered — hap maps the chosen option to its digit
//     (domain.MenuKeystroke) and sends that. But it is not paste-aware, so an
//     embedded newline is a literal Enter: a multi-line hand-out submits its
//     first line and types the rest into the next prompt.
//   - `agent prompt` writes the text AND its Enter in one request, honoring the
//     pane's live bracketed-paste mode, so multi-line arrives as ONE message.
//     But bracketed paste is exactly what stops a digit from acting as a key:
//     verified live (2026-07-31) against a real Claude question form, `agent
//     prompt "2"` pastes "2" as text and its Enter commits whichever option the
//     caret was already on — answering "Apple" when hap chose "Banana",
//     silently and with a success exit code.
//
// So route on the content: multi-line needs paste, single-line needs keys.
// Together these reproduce what `agent send` + `pane send-keys enter` did.
//
// The `agent send` fallback keeps herdr 0.7.0–0.7.4 (min_herdr_version is
// 0.7.0) working. Only exit status 2 — herdr rejecting the verb itself —
// demotes to it; a pane-level failure exits 1 with a JSON error and is returned
// as-is, so a real delivery error is never retried as a second send.
// It reports whether the submit was a SEPARATE `pane send-keys enter` that it
// issued itself (the typed route and the legacy fallback) rather than an Enter
// herdr encoded into the same request. Callers that harden submission — the
// codex second Enter — must only act when an explicit Enter was pressed.
//
// typeClaude adds a third route AHEAD of the other two, for a claude agent under
// [agents] claude_typed_input: a body Claude would receive as a paste — any
// multi-line body, or a single line long enough to trip its paste heuristic —
// is typed in paced bursts instead (claudeTypedBody decides; anything it
// declines keeps the route below).
//
// snapshot is the agent status send() read before anything was written ("" when
// unknown); the typed route compares against it before its Enter.
func (c *CLI) submitText(ctx context.Context, paneID, input string, typeClaude bool, snapshot string) (explicitEnter bool, err error) {
	// Route on the BODY, not the raw string. A trailing newline is not
	// multi-line content — it is the submit this function performs itself — and
	// nothing upstream trims it: domain.DeliverOutbound returns the chosen
	// action unchanged when no menu is parsed, and an action can come from an
	// LLM or `hap resolve --action`. Routing on it would send a one-line answer
	// (including a menu digit) down the paste route, which is exactly the
	// silent wrong-answer this split exists to prevent.
	body := strings.TrimRight(input, "\r\n")
	if typeClaude {
		if text, ok := claudeTypedBody(body); ok {
			return c.submitKeystrokes(ctx, paneID, text, snapshot)
		}
	}
	if strings.Contains(body, "\n") {
		return c.submitPasted(ctx, paneID, body)
	}
	return c.submitTyped(ctx, paneID, body)
}

// submitTyped writes single-line input as literal terminal input, then submits
// it with an explicit Enter. A menu digit must arrive this way or it selects
// nothing.
func (c *CLI) submitTyped(ctx context.Context, paneID, input string) (bool, error) {
	if _, err := c.run(ctx, "pane", "send-text", paneID, input); err != nil {
		if !unsupportedSubcommand(err) {
			return false, err
		}
		if _, err := c.run(ctx, "agent", "send", paneID, input); err != nil {
			return false, err
		}
	}
	if _, err := c.run(ctx, "pane", "send-keys", paneID, "enter"); err != nil {
		return false, err
	}
	return true, nil
}

// submitPasted delivers multi-line input as one message. `agent prompt` submits
// it itself, so no separate Enter follows — one here would be a SECOND submit.
func (c *CLI) submitPasted(ctx context.Context, paneID, input string) (bool, error) {
	if c.sendShape.Load() != sendShapeLegacySend {
		_, err := c.run(ctx, "agent", "prompt", paneID, input)
		if err == nil {
			c.sendShape.Store(sendShapeAgentPrompt)
			return false, nil // herdr encoded the Enter; we pressed nothing
		}
		if !unsupportedSubcommand(err) {
			return false, err
		}
		slog.Warn("herdr does not support `agent prompt`; falling back to `agent send` + Enter",
			"pane", paneID)
	}
	if _, err := c.run(ctx, "agent", "send", paneID, input); err != nil {
		// On herdr 0.7.5 BOTH verbs are unknown, so latching legacy here would
		// route every later multi-line send to a command that cannot work —
		// turning one bad probe into a process-lifetime outage. Only a fallback
		// that actually delivered earns the latch; anything else re-probes.
		c.sendShape.Store(sendShapeUnresolved)
		return false, err
	}
	c.sendShape.Store(sendShapeLegacySend)
	if _, err := c.run(ctx, "pane", "send-keys", paneID, "enter"); err != nil {
		return false, err
	}
	return true, nil
}

// unsupportedSubcommand reports whether herdr rejected the VERB rather than
// failing the operation. herdr exits 2 and prints its usage banner for a
// command it does not know, and exits 1 with a JSON error body for one it
// understood but could not carry out (`pane_not_found`, and so on) — so the
// exit status alone separates "this herdr is older/newer than expected" from
// "this send failed".
func unsupportedSubcommand(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && exit.ExitCode() == 2
}

// spawnSubmitRetry runs the retry loop in its own guarded goroutine so the
// caller — notably the daemon's monitor select loop — never absorbs the
// backoff sleeps and probe subprocess calls (same no-stall pattern as the
// daemon's post-action unblock self-check). The worker inherits the caller's
// ctx, so daemon shutdown cancels it; a newer send to the same pane cancels
// the previous worker to keep at most one Enter-presser per pane. One-shot
// processes drain workers via WaitSubmitRetries before exiting.
func (c *CLI) spawnSubmitRetry(ctx context.Context, paneID, preStatus string) {
	rctx, cancel := context.WithCancel(ctx)
	c.retryMu.Lock()
	if c.retryCancels == nil {
		c.retryCancels = make(map[string]context.CancelFunc)
	}
	if prev, ok := c.retryCancels[paneID]; ok {
		prev()
	}
	c.retryCancels[paneID] = cancel
	c.retryMu.Unlock()
	c.retryWG.Add(1)
	go func() {
		defer c.retryWG.Done()
		defer cancel()
		_ = logging.Guard("submit-retry", func() error {
			c.retrySubmitEnter(rctx, paneID, preStatus)
			return nil
		})
	}()
}

// WaitSubmitRetries blocks until every in-flight submit-retry worker has
// finished (ports.SubmitRetryWaiter). One-shot commands call it before the
// process exits so pending retries are not silently lost; long-lived callers
// (the daemon, the TUI while running) never need to.
func (c *CLI) WaitSubmitRetries() {
	c.retryWG.Wait()
}

// retrySubmitEnter is the best-effort submit self-heal: while the agent's
// status has not moved off its pre-send value, press Enter again with
// exponential backoff. It never returns an error — the primary delivery
// already succeeded, and failing the whole send here would falsely mark a
// delivered action as escalated. A status-read failure or a vanished pane
// stops the loop (fail safe).
func (c *CLI) retrySubmitEnter(ctx context.Context, paneID, preStatus string) {
	delay := c.retryBaseDelay
	if delay <= 0 {
		delay = submitRetryBaseDelay
	}
	for attempt := 0; attempt < submitRetryMax; attempt++ {
		if err := sleepCtx(ctx, delay); err != nil {
			return
		}
		st, ok := c.probeAgentStatus(ctx, paneID)
		if !ok || st != preStatus {
			return
		}
		// Some approval modals park at idle/done (Claude's remote-env
		// picker, Codex's Plan approval), so the status gate alone cannot
		// prove the pane is safe: a stray Enter into such a modal commits
		// its highlighted option. Re-check the visible pane before every
		// press and stop the moment a standing form appears.
		if c.paneShowsStandingForm(ctx, paneID) {
			return
		}
		if _, err := c.run(ctx, "pane", "send-keys", paneID, "enter"); err != nil {
			slog.Warn("submit-retry enter failed", "pane", paneID, "error", err)
			return
		}
		delay *= 2
	}
}

// probeAgentStatus returns the pane's current agent status via `agent list`
// under statusProbeTimeout; ok=false when the list fails or the pane is
// absent.
func (c *CLI) probeAgentStatus(ctx context.Context, paneID string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, statusProbeTimeout)
	defer cancel()
	agents, err := c.ListAgents(ctx)
	if err != nil {
		return "", false
	}
	for _, a := range agents {
		if a.PaneID == paneID {
			return a.Status, true
		}
	}
	return "", false
}

// paneShowsStandingForm reports whether the visible pane renders a structural
// approval form that a bare Enter could commit. An unreadable pane counts as
// a form (fail safe: skip the retry rather than press blind). Only the
// end-anchored structural detectors are used — a generic numbered-list match
// would false-positive on ordinary agent output in scrollback.
func (c *CLI) paneShowsStandingForm(ctx context.Context, paneID string) bool {
	ctx, cancel := context.WithTimeout(ctx, statusProbeTimeout)
	defer cancel()
	content, err := c.ReadPaneVisible(ctx, paneID, 60)
	if err != nil {
		return true
	}
	if _, ok := domain.ClaudeRemoteEnvForm(content); ok {
		return true
	}
	// Claude's folder-trust dialog: a retried Enter commits the row under the
	// caret — "No, exit" on current builds, the trust row on older ones.
	if _, ok := domain.ClaudeFolderTrust(content); ok {
		return true
	}
	if domain.CodexPlanApprovalForm(content) || domain.ClaudeQuestionStanding(content) {
		return true
	}
	if _, ok := domain.MultiTabForm(content); ok {
		return true
	}
	return false
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// SendKey presses a single key in the pane (`pane send-keys`) without
// submitting any text (ports.KeystrokeSender): arrow keys sweep a multi-tab
// question form, digit keys answer numbered menus in place.
func (c *CLI) SendKey(ctx context.Context, paneID, key string) error {
	_, err := c.run(ctx, "pane", "send-keys", paneID, key)
	return err
}

// SendKeys presses a sequence in one Herdr request. Codex navigation resets
// use this instead of spawning one CLI process per arrow: its TUI reliably
// handles the ordered key list as one terminal input operation.
func (c *CLI) SendKeys(ctx context.Context, paneID string, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	args := append([]string{"pane", "send-keys", paneID}, keys...)
	_, err := c.run(ctx, args...)
	return err
}

// SendChord writes a raw terminal escape sequence to the pane as literal input
// (ports.ChordSender), submitting nothing. It exists because herdr's key
// vocabulary cannot express every chord an agent TUI binds.
//
// Shift+Tab is the motivating case, and it fails in the WORST possible way.
// Verified live (2026-08-09, herdr 0.7.5): `pane send-keys <pane> shift+tab` is
// accepted — herdr validates the key name and exits 0 — but writes a bare TAB
// (0x09), silently dropping the shift modifier. Sent to a pane running `cat -v`,
// `shift+tab` and `tab` produce byte-identical output, and both Claude Code and
// Codex ignore it across repeated presses while every send reports success. The
// three bytes of CSI Z, written as literal terminal input, do reach them.
//
// `pane send-text` is the right transport precisely because it is NOT
// bracketed-paste aware (see submitText's routing note): it writes the bytes
// through untouched, where `agent prompt` would wrap them as pasted text. No
// Enter follows — a chord is not a submission.
func (c *CLI) SendChord(ctx context.Context, paneID, chord string) error {
	if chord == "" {
		return nil
	}
	_, err := c.run(ctx, "pane", "send-text", paneID, chord)
	return err
}

// ReadPane returns recent pane content (`pane read --source recent`).
func (c *CLI) ReadPane(ctx context.Context, paneID string, lines int) (string, error) {
	if lines <= 0 {
		lines = 80
	}
	return c.run(ctx, "pane", "read", paneID,
		"--source", "recent", "--lines", strconv.Itoa(lines), "--format", "text")
}

// ReadPaneVisible returns the pane's CURRENT screen (`pane read --source
// visible`). Unlike --source recent (a consuming delta that a prior read can
// empty), visible always reflects what is on screen now — needed to recover
// a standing numbered menu at confirm time (ports.VisiblePaneReader).
func (c *CLI) ReadPaneVisible(ctx context.Context, paneID string, lines int) (string, error) {
	if lines <= 0 {
		lines = 80
	}
	return c.run(ctx, "pane", "read", paneID,
		"--source", "visible", "--lines", strconv.Itoa(lines), "--format", "text")
}

// Notify surfaces an operator notification (`notification show`).
func (c *CLI) Notify(ctx context.Context, title, body string) error {
	_, err := c.run(ctx, "notification", "show", title, "--body", body, "--sound", "request")
	return err
}

// FocusPane brings the agent's tab forward, then zooms its exact pane
// (`tab focus` + `pane zoom --on`). herdr has no absolute pane-focus
// command, so zooming is the only way to land on one pane among siblings.
func (c *CLI) FocusPane(ctx context.Context, tabID, paneID string) error {
	if _, err := c.run(ctx, "tab", "focus", tabID); err != nil {
		return err
	}
	_, err := c.run(ctx, "pane", "zoom", paneID, "--on")
	return err
}

// agentListResponse is the JSON envelope `herdr agent list` prints
// (verified against herdr 0.7).
type agentListResponse struct {
	Result struct {
		Agents []struct {
			Agent       string `json:"agent"`
			AgentStatus string `json:"agent_status"`
			PaneID      string `json:"pane_id"`
			TabID       string `json:"tab_id"`
			WorkspaceID string `json:"workspace_id"`
			TerminalID  string `json:"terminal_id"`
		} `json:"agents"`
	} `json:"result"`
}

// ListAgents returns the current agent set (`agent list`).
func (c *CLI) ListAgents(ctx context.Context) ([]domain.AgentTransition, error) {
	out, err := c.run(ctx, "agent", "list")
	if err != nil {
		return nil, err
	}
	var resp agentListResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		return nil, fmt.Errorf("parse agent list output: %w", err)
	}
	var agents []domain.AgentTransition
	for _, a := range resp.Result.Agents {
		// Herdr can expose non-agent plugin/side-panel panes as placeholder
		// rows (for example agent=undefined, agent_status=unknown). They are
		// not monitorable agents and must not leak into the HAP TUI.
		if domain.IsPlaceholderAgent(a.Agent, a.AgentStatus) {
			continue
		}
		agents = append(agents, domain.AgentTransition{
			AgentID:     a.PaneID,
			PaneID:      a.PaneID,
			TabID:       a.TabID,
			AgentType:   domain.CanonicalAgentType(a.Agent),
			WorkspaceID: a.WorkspaceID,
			Status:      a.AgentStatus,
			TerminalID:  a.TerminalID,
		})
	}
	return agents, nil
}

// paneGetResponse is the JSON envelope `herdr pane get <pane_id>` prints
// (verified against herdr 0.7). cwd may carry a literal " (deleted)"
// suffix; foreground_cwd is absent on some panes.
type paneGetResponse struct {
	Result struct {
		Pane struct {
			PaneID        string `json:"pane_id"`
			TabID         string `json:"tab_id"`
			WorkspaceID   string `json:"workspace_id"`
			Cwd           string `json:"cwd"`
			ForegroundCwd string `json:"foreground_cwd"`
			TerminalID    string `json:"terminal_id"`
			// agent_session is a read-only object herdr attaches when it has a
			// stored native session reference; its "value" is the agent's
			// session id. Absent when no session is stored.
			AgentSession struct {
				Value string `json:"value"`
			} `json:"agent_session"`
		} `json:"pane"`
	} `json:"result"`
}

// PaneInfo returns per-pane metadata (`pane get`), including the pane's
// working directory (ports.InspectorPort).
func (c *CLI) PaneInfo(ctx context.Context, paneID string) (domain.PaneInfo, error) {
	out, err := c.run(ctx, "pane", "get", paneID)
	if err != nil {
		return domain.PaneInfo{}, err
	}
	var resp paneGetResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		return domain.PaneInfo{}, fmt.Errorf("parse pane get output: %w", err)
	}
	p := resp.Result.Pane
	return domain.PaneInfo{
		PaneID:         p.PaneID,
		TabID:          p.TabID,
		WorkspaceID:    p.WorkspaceID,
		Cwd:            p.Cwd,
		ForegroundCwd:  p.ForegroundCwd,
		AgentSessionID: p.AgentSession.Value,
		TerminalID:     p.TerminalID,
	}, nil
}

// paneListResponse is the `herdr pane list` envelope (verified live against
// herdr 0.8.2). The CLI is a client of the socket's pane.list method — the
// envelope it prints is byte-identical to the one the socket answers — so
// these are the same rows the event subscriber used to decode itself.
//
// Error is populated when herdr answers a protocol error. herdr exits
// NON-ZERO for those (verified: `server_not_running` exits 1 with the
// envelope on stderr), so run() already fails first; the field is the guard
// for an error answered with a zero exit, where the alternative is decoding
// an absent "panes" as an EMPTY herd. For this listing that is the dangerous
// direction: the subscriber would read it as "no panes to watch" and wait
// silently instead of reconnecting.
type paneListResponse struct {
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
	Result struct {
		Panes []struct {
			PaneID      string `json:"pane_id"`
			TabID       string `json:"tab_id"`
			WorkspaceID string `json:"workspace_id"`
			Agent       string `json:"agent"`
			AgentStatus string `json:"agent_status"`
		} `json:"panes"`
	} `json:"result"`
}

// ListPanes returns herdr's live pane listing (`pane list`), EVERY pane and
// not just agent panes — see domain.PaneRecord. It is the subscriber's
// pane-set source (PaneLister).
func (c *CLI) ListPanes(ctx context.Context) ([]domain.PaneRecord, error) {
	out, err := c.run(ctx, "pane", "list")
	if err != nil {
		return nil, err
	}
	var resp paneListResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		return nil, fmt.Errorf("parse pane list output: %w", err)
	}
	if resp.Error != nil {
		return nil, fmt.Errorf("herdr pane list: %s: %s", resp.Error.Code, resp.Error.Message)
	}
	panes := make([]domain.PaneRecord, 0, len(resp.Result.Panes))
	for _, p := range resp.Result.Panes {
		panes = append(panes, domain.PaneRecord{
			PaneID:      p.PaneID,
			TabID:       p.TabID,
			WorkspaceID: p.WorkspaceID,
			Agent:       p.Agent,
			AgentStatus: p.AgentStatus,
		})
	}
	return panes, nil
}

// workspaceListResponse is the `herdr workspace list` envelope
// (verified against herdr 0.7).
type workspaceListResponse struct {
	Result struct {
		Workspaces []struct {
			WorkspaceID string `json:"workspace_id"`
			Label       string `json:"label"`
			Number      int    `json:"number"`
		} `json:"workspaces"`
	} `json:"result"`
}

// ListWorkspaces returns workspace display metadata (`workspace list`).
func (c *CLI) ListWorkspaces(ctx context.Context) ([]domain.WorkspaceInfo, error) {
	out, err := c.run(ctx, "workspace", "list")
	if err != nil {
		return nil, err
	}
	var resp workspaceListResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		return nil, fmt.Errorf("parse workspace list output: %w", err)
	}
	var out2 []domain.WorkspaceInfo
	for _, w := range resp.Result.Workspaces {
		out2 = append(out2, domain.WorkspaceInfo{ID: w.WorkspaceID, Label: w.Label, Number: w.Number})
	}
	return out2, nil
}

// tabListResponse is the `herdr tab list` envelope (verified against
// herdr 0.7).
type tabListResponse struct {
	Result struct {
		Tabs []struct {
			TabID       string `json:"tab_id"`
			Label       string `json:"label"`
			Number      int    `json:"number"`
			WorkspaceID string `json:"workspace_id"`
		} `json:"tabs"`
	} `json:"result"`
}

// ListTabs returns tab display metadata (`tab list`).
func (c *CLI) ListTabs(ctx context.Context) ([]domain.TabInfo, error) {
	out, err := c.run(ctx, "tab", "list")
	if err != nil {
		return nil, err
	}
	var resp tabListResponse
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &resp); err != nil {
		return nil, fmt.Errorf("parse tab list output: %w", err)
	}
	var tabs []domain.TabInfo
	for _, t := range resp.Result.Tabs {
		tabs = append(tabs, domain.TabInfo{ID: t.TabID, Label: t.Label, Number: t.Number, WorkspaceID: t.WorkspaceID})
	}
	return tabs, nil
}
