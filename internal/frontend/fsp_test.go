package frontend_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
	"github.com/0xGosu/herdr-auto-pilot/internal/taskfile"
)

func setLLMCommand(t *testing.T, app *frontend.App) {
	t.Helper()
	if _, err := app.SetField(context.Background(), "llm.command", `claude -p "decide"`); err != nil {
		t.Fatal(err)
	}
}

// TestSetFullSelfPromptingRefusesWithoutPreconditions: enabling names EVERY unmet
// requirement and its remedy in one error, so the operator fixes everything
// in one round trip.
func TestSetFullSelfPromptingRefusesWithoutPreconditions(t *testing.T) {
	app, _ := testApp(t)
	ctx := context.Background()

	err := app.SetFullSelfPrompting(ctx, true)
	if err == nil {
		t.Fatal("enable succeeded with no llm.command")
	}
	for _, want := range []string{
		"cannot enable full self-prompting",
		"llm.command is not configured",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not name %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "graduated") {
		t.Errorf("refusal %q names a learned-rule minimum; the mode needs none", err)
	}
	cfg, err2 := app.Config()
	if err2 != nil {
		t.Fatal(err2)
	}
	if cfg.FullSelfPrompting.Enabled {
		t.Fatal("refused enable still persisted enabled=true")
	}
}

// TestSetFullSelfPromptingEnablesWithNoLearnedRules: the mode may be enabled
// from day one — an llm.command on a database that has learned nothing is
// enough, and status reports it active.
func TestSetFullSelfPromptingEnablesWithNoLearnedRules(t *testing.T) {
	app, st := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)
	if n, err := st.CountSignaturesByMode(ctx, string(domain.ModeAutonomous)); err != nil || n != 0 {
		t.Fatalf("fixture must hold no graduated rules: n=%d err=%v", n, err)
	}

	if err := app.SetFullSelfPrompting(ctx, true); err != nil {
		t.Fatalf("enable refused on a fresh database: %v", err)
	}
	status, err := app.GetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !status.FullSelfPrompting || status.FullSelfPromptingBlocked != "" {
		t.Errorf("status = on:%v blocked:%q, want on and active",
			status.FullSelfPrompting, status.FullSelfPromptingBlocked)
	}
}

// TestSetFullSelfPromptingRefusesWhilePaused: the kill switch blocks enabling on every
// surface, not just the TUI's local check.
func TestSetFullSelfPromptingRefusesWhilePaused(t *testing.T) {
	app, _ := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)
	if _, err := app.Pause(ctx); err != nil {
		t.Fatal(err)
	}

	err := app.SetFullSelfPrompting(ctx, true)
	if err == nil {
		t.Fatal("enable succeeded while paused")
	}
	if !strings.Contains(err.Error(), "paused") || !strings.Contains(err.Error(), "hap resume") {
		t.Errorf("refusal %q does not name the pause and its remedy", err)
	}
}

// TestSetFullSelfPromptingEnablesWhenPreconditionsHold, and shows up in status.
func TestSetFullSelfPromptingEnablesWhenPreconditionsHold(t *testing.T) {
	app, _ := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)

	if err := app.SetFullSelfPrompting(ctx, true); err != nil {
		t.Fatalf("enable refused with preconditions met: %v", err)
	}
	cfg, err := app.Config()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.FullSelfPrompting.Enabled {
		t.Fatal("enable did not persist")
	}
	status, err := app.GetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !status.FullSelfPrompting {
		t.Error("Status.FullSelfPrompting = false after enabling")
	}
	if status.FullSelfPromptingBlocked != "" {
		t.Errorf("Status.FullSelfPromptingBlocked = %q with preconditions met", status.FullSelfPromptingBlocked)
	}
}

// TestSetFullSelfPromptingDisableAlwaysSucceeds: turning autonomy OFF must never be
// refusable — not by the pause, not by a store that lost its rules, not by a
// cleared llm.command.
func TestSetFullSelfPromptingDisableAlwaysSucceeds(t *testing.T) {
	app, st := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)
	if err := app.SetFullSelfPrompting(ctx, true); err != nil {
		t.Fatal(err)
	}
	// Worst plausible moment: paused, the rules gone, the LLM unconfigured.
	if _, err := app.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	if err := st.ClearLearnedData(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := app.SetField(ctx, "llm.command", ""); err != nil {
		t.Fatal(err)
	}
	if err := app.SetFullSelfPrompting(ctx, false); err != nil {
		t.Fatalf("disable refused: %v", err)
	}
	cfg, err := app.Config()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FullSelfPrompting.Enabled {
		t.Fatal("disable did not persist")
	}
}

// TestFSPStatusReportsBlockedReason: configured on, then the world
// regresses — status carries the reason while the config stays untouched.
func TestFSPStatusReportsBlockedReason(t *testing.T) {
	app, _ := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)
	if err := app.SetFullSelfPrompting(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := app.SetField(ctx, "llm.command", ""); err != nil {
		t.Fatal(err)
	}
	status, err := app.GetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !status.FullSelfPrompting {
		t.Error("Status.FullSelfPrompting flipped off; the operator's config did not change")
	}
	if !strings.Contains(status.FullSelfPromptingBlocked, "llm.command is no longer configured") {
		t.Errorf("Status.FullSelfPromptingBlocked = %q, want the missing llm.command", status.FullSelfPromptingBlocked)
	}
}

// fspHistory returns the full self-prompting rows of the automation history,
// newest first.
func fspHistory(t *testing.T, app *frontend.App) []domain.KillEvent {
	t.Helper()
	events, err := app.KillHistory(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []domain.KillEvent
	for _, e := range events {
		if e.Scope == domain.KillScopeFSP {
			out = append(out, e)
		}
	}
	return out
}

// TestFSPToggleRecordsAKillEvent: granting the daemon blanket autonomy is the
// change an operator most needs a trail of, so each flip lands in the same
// history the Pause/Kill tab renders — scoped so it can never be read as a
// kill-switch row.
func TestFSPToggleRecordsAKillEvent(t *testing.T) {
	app, st := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)

	if err := app.SetFullSelfPrompting(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := app.SetFullSelfPrompting(ctx, false); err != nil {
		t.Fatal(err)
	}

	rows := fspHistory(t, app)
	if len(rows) != 2 {
		t.Fatalf("full self-prompting history = %d rows, want 2 (on, off)", len(rows))
	}
	if rows[0].State != domain.KillStateFSPOff || rows[1].State != domain.KillStateFSPOn {
		t.Fatalf("history states = %q, %q; want fsp_off newest then fsp_on", rows[0].State, rows[1].State)
	}
	for _, r := range rows {
		if r.Author == "" {
			t.Errorf("row %d recorded no author", r.ID)
		}
	}
	// The kill switch was never touched, so it must still read as running.
	latest, err := st.LatestKillEvent(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if latest != nil {
		t.Fatalf("a full self-prompting toggle wrote into the kill-switch stream: %+v", latest)
	}
}

// TestFSPSetToSameValueRecordsNothing mirrors Pause/Resume's no-flood rule: a
// write that changes nothing is not history. Without it, every TUI config-tab
// save of the unchanged field would add a row.
func TestFSPSetToSameValueRecordsNothing(t *testing.T) {
	app, _ := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)

	// Off → off, twice: neither is a change.
	if err := app.SetFullSelfPrompting(ctx, false); err != nil {
		t.Fatal(err)
	}
	if err := app.SetFullSelfPrompting(ctx, false); err != nil {
		t.Fatal(err)
	}
	if rows := fspHistory(t, app); len(rows) != 0 {
		t.Fatalf("a no-op write recorded %d history row(s)", len(rows))
	}

	// On, then on again: only the first is a change.
	if err := app.SetFullSelfPrompting(ctx, true); err != nil {
		t.Fatal(err)
	}
	if err := app.SetFullSelfPrompting(ctx, true); err != nil {
		t.Fatal(err)
	}
	if rows := fspHistory(t, app); len(rows) != 1 {
		t.Fatalf("full self-prompting history = %d rows, want 1 (the re-enable is a no-op)", len(rows))
	}
}

// TestFSPToggleThroughConfigSetIsRecorded is the reason recording lives in
// SetField rather than in SetFullSelfPrompting: `hap config set` and the TUI
// Config tab both reach the key WITHOUT the wrapper, and a trail that misses
// them is worse than none — it reads as "nobody turned this on".
func TestFSPToggleThroughConfigSetIsRecorded(t *testing.T) {
	app, _ := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)

	if _, err := app.SetField(ctx, frontend.FSPFieldKey, "true"); err != nil {
		t.Fatal(err)
	}
	rows := fspHistory(t, app)
	if len(rows) != 1 || rows[0].State != domain.KillStateFSPOn {
		t.Fatalf("config-set toggle history = %+v, want one fsp_on row", rows)
	}
}

// TestFSPRefusedEnableRecordsNothing: a refused enable changed nothing, so it
// must not leave a row claiming the mode was turned on.
func TestFSPRefusedEnableRecordsNothing(t *testing.T) {
	app, _ := testApp(t)
	ctx := context.Background()

	if err := app.SetFullSelfPrompting(ctx, true); err == nil {
		t.Fatal("enable succeeded with no preconditions met")
	}
	if rows := fspHistory(t, app); len(rows) != 0 {
		t.Fatalf("a refused enable recorded %d history row(s)", len(rows))
	}
}

// TestPausedKillSwitchSurvivesAnFSPToggle is the end-to-end shape of the store's
// scope filter, at the layer the operator actually drives: pause, then switch
// full self-prompting off, and automation must still report itself paused.
func TestPausedKillSwitchSurvivesAnFSPToggle(t *testing.T) {
	app, _ := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)
	if err := app.SetFullSelfPrompting(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err := app.Pause(ctx); err != nil {
		t.Fatal(err)
	}
	if err := app.SetFullSelfPrompting(ctx, false); err != nil {
		t.Fatal(err)
	}

	status, err := app.GetStatus(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !status.Paused {
		t.Fatal("switching full self-prompting off resumed a paused daemon")
	}
}

// lockObservingStore records whether the config lock was held at the moment the
// history row was inserted. It probes with a bounded wait on a SECOND file
// descriptor for the same lock file: flock is per open-file-description, so an
// in-process probe conflicts with the writer's lock exactly as another process
// would.
type lockObservingStore struct {
	ports.FrontendStore
	lockPath    string
	lockWasHeld bool
	sawAnInsert bool
	inserts     int
}

func (s *lockObservingStore) InsertKillEvent(ctx context.Context, e domain.KillEvent) (int64, error) {
	if e.Scope == domain.KillScopeFSP {
		s.sawAnInsert = true
		s.inserts++
		if unlock, err := taskfile.LockWithin(s.lockPath, 50*time.Millisecond); err != nil {
			s.lockWasHeld = true
		} else {
			unlock()
		}
	}
	return s.FrontendStore.InsertKillEvent(ctx, e)
}

// TestFSPToggleIsRecordedUnderTheConfigLock pins the ordering fix. Recording
// after the lock is released lets two concurrent writers persist ON → OFF while
// inserting the history rows OFF → ON: the first writer saves and releases, the
// second saves and inserts, then the first inserts. KillEvents orders by
// insertion id, so the newest FSP row would claim the mode is ON while the
// config says OFF — precisely backwards, in the audit trail for autonomy.
//
// Asserting the lock is HELD at insert time is the deterministic form of that
// invariant: it needs no goroutine interleaving to reproduce, so it cannot go
// flaky and cannot pass by luck.
func TestFSPToggleIsRecordedUnderTheConfigLock(t *testing.T) {
	app, st := testApp(t)
	ctx := context.Background()
	setLLMCommand(t, app)

	obs := &lockObservingStore{FrontendStore: st, lockPath: app.ConfigPath + ".lock"}
	app.Store = obs

	if err := app.SetFullSelfPrompting(ctx, true); err != nil {
		t.Fatal(err)
	}
	if !obs.sawAnInsert {
		t.Fatal("the toggle recorded no history row at all")
	}
	if !obs.lockWasHeld {
		t.Fatal("the full self-prompting history row was inserted with the config lock released — " +
			"concurrent toggles can order the history against the transitions it describes")
	}
}

// TestFSPRecordingIsSkippedWhenTheWriteIsRefused: the hook runs after Save, so
// a refusal must leave no row. Guards the other half of the ordering fix — a
// hook that fired before the write would record a transition that never
// persisted.
func TestFSPRecordingIsSkippedWhenTheWriteIsRefused(t *testing.T) {
	app, st := testApp(t)
	ctx := context.Background()

	obs := &lockObservingStore{FrontendStore: st, lockPath: app.ConfigPath + ".lock"}
	app.Store = obs

	// No llm.command: the enable gate refuses.
	if err := app.SetFullSelfPrompting(ctx, true); err == nil {
		t.Fatal("enable succeeded with no preconditions met")
	}
	if obs.inserts != 0 {
		t.Fatalf("a refused enable recorded %d history row(s)", obs.inserts)
	}
}

// Which row is an orchestrator, and what it is for, comes from the recorded
// session: this machine's own, or the one the other machine published.
func TestStatusFindsEachOrchestratorByItsSession(t *testing.T) {
	st := frontend.Status{NodeID: "here", Orchestrator: domain.OrchestratorDormant,
		OrchestratorIdentity: domain.OrchestratorIdentity{PaneID: "w1:p1", TerminalID: "t1"},
		Nodes:                []domain.NodeInfo{{ID: "peer", Orchestrator: domain.OrchestratorWatching, OrchestratorPane: "w9:p9"}, {ID: "old"}}}
	for _, tc := range []struct {
		pane, terminal string
		is             bool
	}{{"w1:p1", "t1", true}, {"w1:p1", "t2", false}, {"w9:p9", "t9", false}} {
		mode, is := st.LocalOrchestrator(domain.AgentTransition{AgentID: tc.pane, PaneID: tc.pane, TerminalID: tc.terminal})
		if is != tc.is || is && mode != domain.OrchestratorDormant {
			t.Errorf("local %s/%s = %q, %v; want %v", tc.pane, tc.terminal, mode, is, tc.is)
		}
	}
	for _, tc := range []struct {
		node, pane, name string
		disabled, is     bool
		mode             domain.OrchestratorMode
	}{
		{"peer", "w9:p9", "renamed", true, true, domain.OrchestratorWatching},
		{"peer", "w1:p1", domain.OrchestratorAgentName, true, false, domain.OrchestratorWatching},
		{"old", "w1:p1", domain.OrchestratorAgentName, true, true, domain.OrchestratorModeUnknown},
		{"old", "w1:p1", domain.OrchestratorAgentName, false, false, domain.OrchestratorModeUnknown},
	} {
		mode, is := st.RemoteOrchestrator(frontend.RemoteAgent{Name: tc.name, Disabled: tc.disabled,
			RosterAgent: domain.RosterAgent{NodeID: tc.node, AgentID: tc.pane, PaneID: tc.pane}})
		if is != tc.is || mode != tc.mode {
			t.Errorf("remote %+v = %q, %v", tc, mode, is)
		}
	}
}

// The operator's own row reads the config, not what the daemon last published.
func TestStatusReadsTheLocalOrchestratorModeFromTheConfig(t *testing.T) {
	app, _ := testApp(t)
	setLLMCommand(t, app)
	app.RecordedOrchestrator = func() domain.OrchestratorIdentity { return domain.OrchestratorIdentity{PaneID: "w1:p1"} }
	check := func(when string, want domain.OrchestratorMode) {
		t.Helper()
		st, err := app.GetStatus(t.Context())
		if err != nil || st.Orchestrator != want || st.OrchestratorIdentity.PaneID != "w1:p1" {
			t.Errorf("%s: %q in %+v, %v; want %q", when, st.Orchestrator, st.OrchestratorIdentity, err, want)
		}
	}
	set := func(on bool) {
		t.Helper()
		if err := app.SetFullSelfPrompting(t.Context(), on); err != nil {
			t.Fatal(err)
		}
	}
	set(true)
	check("on without an orchestrator command", domain.OrchestratorDormant)
	if _, err := app.SetField(t.Context(), "full_self_prompting.orchestrator_agent_command", "claude"); err != nil {
		t.Fatal(err)
	}
	check("on", domain.OrchestratorWatching)
	set(false)
	check("off", domain.OrchestratorDormant)
}
