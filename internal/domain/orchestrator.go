package domain

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
)

// The orchestrator is a dedicated interactive agent session the daemon keeps
// alive under full self-prompting (full_self_prompting.orchestrator_agent_command):
// it watches `hap stream orchestrator` and keeps the herd moving toward goals
// the operator types into it. hap itself never classifies, answers or hands
// work to it.
const (
	// OrchestratorAgentName is the herdr agent name — and the hap short name —
	// the session runs under. Exact: never generated, never suffixed.
	OrchestratorAgentName = "orchestrator"
	// OrchestratorWorkspaceLabel labels the herdr workspace the session is
	// created in, and is how an existing one is found again.
	OrchestratorWorkspaceLabel = "hap-orchestrator"
	// OrchestratorAuthor is the author a hap command carries when the
	// orchestrator session runs it. Its actions are an LLM's, so the daemon
	// screens them like its own unattended sends and refuses them while the
	// herd is paused, where an operator's are neither.
	OrchestratorAuthor = "orchestrator"
	// OrchestratorAgentKind is the only agent kind supported so far.
	OrchestratorAgentKind = "claude"
)

// OrchestratorMode is whether a machine's orchestrator has work to do. A session
// outlives the mode that started it, so "it is running" does not answer this.
type OrchestratorMode string

const (
	// OrchestratorModeUnknown is a machine that never said: it has only run
	// builds older than this. (One rolled back to such a build keeps its last.)
	OrchestratorModeUnknown OrchestratorMode = ""
	// OrchestratorWatching: full self-prompting is on and the session runs the herd.
	OrchestratorWatching OrchestratorMode = "watching"
	// OrchestratorDormant: full self-prompting is off (or no orchestrator is
	// configured any more). A session left open rests until it is on again.
	OrchestratorDormant OrchestratorMode = "dormant"
)

// OrchestratorModeOf names the mode a machine's switches amount to.
func OrchestratorModeOf(on bool) OrchestratorMode {
	if on {
		return OrchestratorWatching
	}
	return OrchestratorDormant
}

// OrchestratorLaunch splits the configured command into the herdr agent kind
// and the arguments passed to it.
//
// argv[0] is a KIND ASSERTION, not an executable: `herdr agent start --kind
// claude` always runs claude's canonical executable, so a path such as
// /usr/local/bin/claude contributes only its base name, which must be claude.
// Saying so here is what keeps an operator from believing a wrapper script
// named in argv[0] is what runs.
func OrchestratorLaunch(argv []string) (kind string, args []string, err error) {
	if len(argv) == 0 {
		return "", nil, fmt.Errorf("no orchestrator command configured")
	}
	if base := filepath.Base(argv[0]); base != OrchestratorAgentKind {
		return "", nil, fmt.Errorf("the orchestrator command must start with %q (got %q): herdr starts the agent "+
			"by KIND and always runs its own executable, so the first word names the kind and only the words after "+
			"it are passed on", OrchestratorAgentKind, argv[0])
	}
	return OrchestratorAgentKind, append([]string(nil), argv[1:]...), nil
}

// OrchestratorEnv is the environment ("KEY=VALUE" each) an orchestrator session
// of this kind is started with.
//
// Claude Code stops an idle session's background shell commands when the
// machine runs low on memory. An orchestrator waiting for an event is idle by
// design, so its watch — one small `hap stream` process, which frees next to
// nothing — is the typical victim. Only the environment that STARTS claude
// counts, hence the pane's. Only the orchestrator gets it: the background
// commands of an agent that builds and tests are what that protection is for.
func OrchestratorEnv(kind string) []string {
	if kind != OrchestratorAgentKind {
		return nil
	}
	return []string{"CLAUDE_CODE_DISABLE_BG_SHELL_PRESSURE_REAP=1"}
}

// OrchestratorIdentity is the herdr session the daemon started (or adopted) as
// the orchestrator, persisted in the state directory so the daemon recognizes
// it from its very first event after a restart.
//
// It is NOT agent_names.terminal_id: that column is rewritten whenever a pane
// id is recycled, and carries the name and the disable onto the new tenant —
// exactly the record that cannot be trusted to say which terminal was ours.
type OrchestratorIdentity struct {
	PaneID      string    `json:"pane_id"`
	TerminalID  string    `json:"terminal_id"`
	WorkspaceID string    `json:"workspace_id,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	// Briefed is set once the brief was delivered; BriefAttempts bounds the
	// retries of a delivery that keeps failing.
	Briefed       bool `json:"briefed"`
	BriefAttempts int  `json:"brief_attempts,omitempty"`
	// Dormant is which dormancy message was last DELIVERED: true once the
	// session was told to stand its watch and cron down because full
	// self-prompting went off, false again once it was told to wake. Persisted,
	// so a daemon restarted between the two still knows a wake is owed.
	//
	// NudgeUnconfirmed is set by a send herdr reported FAILED, which may still
	// have landed: until a send is confirmed, Dormant is not known to describe
	// the session, so whichever message the mode wants is owed even when Dormant
	// already matches it. NudgeAttempts bounds those failed sends, counted
	// toward NudgeTarget (the state they were trying to reach) — a change of
	// target starts a fresh count.
	Dormant          bool `json:"dormant,omitempty"`
	NudgeUnconfirmed bool `json:"nudge_unconfirmed,omitempty"`
	NudgeTarget      bool `json:"nudge_target,omitempty"`
	NudgeAttempts    int  `json:"nudge_attempts,omitempty"`
	// Reclaimed marks a session hap found by name rather than through this
	// record, but proved to be its own: hap's dormant message, never followed
	// by a wake, was on its screen (OrchestratorDormantOnScreen). It counts as
	// briefed by hap, so the wake it is owed is sent.
	Reclaimed bool `json:"reclaimed,omitempty"`
}

// Known reports whether the identity names a session at all.
func (id OrchestratorIdentity) Known() bool { return id.PaneID != "" }

// HapBriefed reports whether hap itself delivered this session's brief — the
// only sessions it types anything further into, chat mentions aside. An ADOPTED session is recorded
// as Briefed with no attempts (hap never sent it anything), and a delivered
// brief always counts its attempt first, so the pair tells them apart in
// identity files written before this existed too. A Reclaimed session is one
// hap proved, by its screen, it had briefed.
func (id OrchestratorIdentity) HapBriefed() bool {
	return id.Briefed && (id.BriefAttempts > 0 || id.Reclaimed)
}

// Matches reports whether tr comes from the orchestrator session. The terminal
// id decides when both sides carry one; otherwise the pane id does, because
// event-socket transitions carry no terminal id and a strict compare would
// let every one of them through.
func (id OrchestratorIdentity) Matches(tr AgentTransition) bool {
	if !id.Known() {
		return false
	}
	pane := tr.PaneID
	if pane == "" {
		pane = tr.AgentID
	}
	if pane != id.PaneID {
		return false
	}
	return tr.TerminalID == "" || id.TerminalID == "" || tr.TerminalID == id.TerminalID
}

// RecycledBy reports whether tr shows the orchestrator's pane now held by a
// DIFFERENT terminal — the orchestrator is gone and a new agent took its pane
// id. Only positive evidence counts: an unknown terminal on either side is not
// proof of anything.
func (id OrchestratorIdentity) RecycledBy(tr AgentTransition) bool {
	return id.Known() && tr.PaneID == id.PaneID &&
		tr.TerminalID != "" && id.TerminalID != "" && tr.TerminalID != id.TerminalID
}

// The opening words of hap's two dormancy messages. They open the messages so
// a screen read can find them, and they are what proves, on screen, that a
// session hap finds by name is one it was driving (OrchestratorDormantOnScreen).
const (
	OrchestratorDormantMarker = "hap here: full self-prompting is now OFF"
	OrchestratorWakeMarker    = "hap here: full self-prompting is back ON"
)

// OrchestratorDormantOnScreen reports whether pane shows hap's dormant message
// with no wake message after it — a session hap put to sleep and has not woken
// since. A dormant session runs nothing, so that exchange stays the last thing
// on its screen. Whitespace is collapsed first: claude wraps a long message at
// the pane's width and indents the continuation lines, which can split the
// marker across lines.
func OrchestratorDormantOnScreen(pane string) bool {
	flat := strings.Join(strings.Fields(pane), " ")
	at := strings.LastIndex(flat, OrchestratorDormantMarker)
	return at >= 0 && at > strings.LastIndex(flat, OrchestratorWakeMarker)
}
