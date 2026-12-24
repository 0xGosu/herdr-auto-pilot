package tui

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"context"
	"path/filepath"

	"github.com/0xGosu/herdr-auto-pilot/internal/buildinfo"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemonhealth"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
)

func testModel(t *testing.T) Model {
	t.Helper()
	// ctx is load-bearing now that a keypress reaching a live agent goes
	// through the store: database/sql calls ctx.Done() on the way to a
	// connection, which on a nil context is a nil-pointer dereference, so a
	// model built without one panics inside the store rather than failing on
	// anything that names the real problem.
	m := Model{width: 100, height: 30, ctx: context.Background()}
	longRationale := strings.Repeat("the operator always answers yes here because the diff was reviewed upstream ", 3)
	upd, _ := m.Update(refreshMsg{
		status: frontend.Status{
			MonitoredAgents: []domain.AgentTransition{
				{AgentID: "w6:p1", AgentType: "claude", PaneID: "w6:p1", TabID: "w6:t1", WorkspaceID: "w6",
					Status: "blocked", At: time.Date(2026, 7, 9, 10, 0, 0, 0, time.UTC)},
			},
			AgentNames: map[string]string{"w6:p1": "brave-otter"},
			AgentCwds:  map[string]string{"w6:p1": "/workspaces/herdr-auto-pilot"},
			Workspaces: map[string]domain.WorkspaceInfo{
				"w6": {ID: "w6", Label: "v013-check", Number: 6},
			},
			Tabs: map[string]domain.TabInfo{
				"w6:t1": {ID: "w6:t1", Label: "1", Number: 1, WorkspaceID: "w6"},
			},
		},
		escalations: []domain.AuditRecord{
			{ID: 41, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationApproval,
				Status: "escalated", Confidence: 0.42,
				Trigger:    "Do you want to apply this edit to internal/store/store.go?\n1. Yes\n2. No",
				Suggestion: "1", Rationale: longRationale,
				Signature:   "approval:1234abcd5678efab", // matches the shadow rule below
				MatchMethod: domain.MatchCosine, MatchScore: 0.93,
				CreatedAt: time.Date(2026, 7, 9, 11, 0, 0, 0, time.UTC)},
		},
		audit: []domain.AuditRecord{
			{ID: 7, AgentID: "w6:p1", SituationType: domain.SituationChoice,
				Status: "auto", Action: "2", Confidence: 0.91,
				Rationale: "learned from 6 confirmations", LLMOutput: "model said pick option two",
				Signature: "choice|claude|abc123", DecisionID: 3,
				CreatedAt: time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)},
		},
		signatures: []frontend.SignatureRow{
			{SignatureState: domain.SignatureState{
				Signature: "choice:ffff0000eeee1111", SituationType: domain.SituationChoice,
				AgentType: "codex", Mode: domain.ModeAutonomous,
				ConsecutiveConfirmations: 5,
				UpdatedAt:                time.Date(2026, 7, 9, 12, 30, 0, 0, time.UTC)},
				Confidence: 0.93, TopAction: "2", Decisions: 6},
			{SignatureState: domain.SignatureState{
				Signature: "approval:1234abcd5678efab", SituationType: domain.SituationApproval,
				AgentType: "claude", Mode: domain.ModeShadow,
				ConsecutiveConfirmations: 3,
				UpdatedAt:                time.Date(2026, 7, 9, 12, 0, 0, 0, time.UTC)},
				Confidence: 0.71, TopAction: "1", Decisions: 4},
		},
		cfg: func() config.Config { c := config.Default(); c.Learning.GraduationN = 5; return c }(),
	})
	return upd.(Model)
}

func pressKeyMsg(k string) tea.KeyMsg {
	switch k {
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "tab":
		return tea.KeyMsg{Type: tea.KeyTab}
	case "ctrl+j":
		return tea.KeyMsg{Type: tea.KeyCtrlJ}
	case "down":
		return tea.KeyMsg{Type: tea.KeyDown}
	case "up":
		return tea.KeyMsg{Type: tea.KeyUp}
	default:
		return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
	}
}

func press(t *testing.T, m Model, keys ...string) Model {
	t.Helper()
	for _, k := range keys {
		upd, _ := m.Update(pressKeyMsg(k))
		m = upd.(Model)
	}
	return m
}

func TestDetailViewAgents(t *testing.T) {
	m := testModel(t)
	m.data.cfg.TaskSources = []config.TaskSource{{Agent: "brave-otter", Path: "/work/tasks.md"}}
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v on Agents tab should open the detail view")
	}
	view := m.View()
	// Location shows workspace/tab number+label with ids, plus the pane.
	for _, want := range []string{"Agent w6:p1", "brave-otter",
		`#6 "v013-check" (w6)`, `#1 "1" (w6:t1)`, "Pane", "w6:p1",
		"blocked", "Task source", "/work/tasks.md", "2026-07-09T10:00:00Z"} {
		if !strings.Contains(view, want) {
			t.Errorf("agent detail view missing %q:\n%s", want, view)
		}
	}
	// The counters read in the same order as the Agents list columns
	// (ESCA → AUTO → CONF → CORR), so the two surfaces agree. Asserted over
	// the full field list, not the rendered viewport: the overlay scrolls, so
	// the trailing counters need not both fit on the first screen.
	detail := strings.Join(m.agentDetailLines(m.localRow(m.data.status.MonitoredAgents[0]), m.width), "\n")
	esc, auto := strings.Index(detail, "Escalations"), strings.Index(detail, "Auto-sends")
	if esc < 0 || auto < 0 {
		t.Fatalf("detail should show both counters, got Escalations=%d Auto-sends=%d:\n%s", esc, auto, view)
	}
	if esc > auto {
		t.Errorf("detail view should list Escalations before Auto-sends, matching the list columns:\n%s", view)
	}
}

// TestDetailViewAgentShowsWorkingDir: the agent detail view names the
// directory the agent is running in — the fastest way to tell two agents on
// the same repo (main checkout vs worktree) apart. It is best-effort data, so
// the row must simply disappear when herdr could not report one, never render
// an empty or misleading value.
func TestDetailViewAgentShowsWorkingDir(t *testing.T) {
	m := press(t, testModel(t), "v")
	view := m.View()
	if !strings.Contains(view, "Working dir") || !strings.Contains(view, "/workspaces/herdr-auto-pilot") {
		t.Errorf("agent detail view missing the working directory:\n%s", view)
	}

	// Same model without a cwd for this agent: no row at all.
	m2 := testModel(t)
	m2.data.status.AgentCwds = nil
	m2 = press(t, m2, "v")
	if strings.Contains(m2.View(), "Working dir") {
		t.Errorf("working-dir row should be omitted when unknown:\n%s", m2.View())
	}
}

func TestDetailViewAgentWithoutMatchingTaskSourceShowsNA(t *testing.T) {
	m := testModel(t)
	m.data.cfg.TaskSources = []config.TaskSource{{Agent: "somebody-else", Path: "/work/tasks.md"}}
	m = press(t, m, "v")
	view := m.View()
	if !strings.Contains(view, "Task source") || !strings.Contains(view, "N/A") {
		t.Errorf("agent detail should show N/A without a matching task source:\n%s", view)
	}
}

// agentTaskSourceDetailModel seeds the given task sources and their loaded
// task lists, then opens the Agents detail view for the single monitored
// agent ("w6:p1", type "claude", named "brave-otter") — the fixture behind
// the detail view's "t: see tasks" jump.
func agentTaskSourceDetailModel(t *testing.T, sources []config.TaskSource, groups []frontend.TaskGroup) Model {
	t.Helper()
	m := testModel(t)
	m.data.cfg.TaskSources = sources
	m.data.tasks = groups
	m.tab = tabAgents
	m.cursors[m.tab] = 0
	m = press(t, m, "v")
	if m.detail == nil || m.detail.agent == nil {
		t.Fatal("v on Agents tab should open an agent detail view")
	}
	return m
}

// taskGroupsFor builds one loaded, single-item task group per source, so each
// gets a header row on the Tasks tab.
func taskGroupsFor(sources []config.TaskSource) []frontend.TaskGroup {
	groups := make([]frontend.TaskGroup, len(sources))
	for i, src := range sources {
		groups[i] = frontend.TaskGroup{Source: src, Index: i, Items: []domain.ChecklistItem{
			{Index: 1, Mark: " ", Text: "task in " + src.Path},
		}}
	}
	return groups
}

func TestSeeAgentTasksSelectsTheAgentsSource(t *testing.T) {
	// The matching entry sits at index 1, behind an unrelated one at index 0
	// — pins that the jump lands on the agent's own source, not on row 0.
	sources := []config.TaskSource{
		{Agent: "somebody-else", Path: "/other.md"},
		{Agent: "brave-otter", Path: "/work/tasks.md"},
	}
	m := agentTaskSourceDetailModel(t, sources, taskGroupsFor(sources))
	upd, cmd := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if cmd != nil {
		t.Fatal("t on an agent detail must not run any mutation — it only navigates")
	}
	if m.tab != tabTasks {
		t.Errorf("t should switch to the Tasks tab, got %v", m.tab)
	}
	if m.detail != nil {
		t.Error("the detail overlay should close on the jump to Tasks")
	}
	rows := m.visibleTaskRows()
	if m.cursors[m.tab] >= len(rows) {
		t.Fatalf("cursor %d out of range (%d rows)", m.cursors[m.tab], len(rows))
	}
	if r := rows[m.cursors[m.tab]]; !r.header || r.group != 1 {
		t.Errorf("cursor should sit on the header row of task source #1, got %+v", r)
	}
	if !strings.Contains(m.View(), "/work/tasks.md") {
		t.Errorf("the selected source should be visible on the Tasks tab:\n%s", m.View())
	}
}

func TestSeeAgentTasksClearsAFilterHidingTheSource(t *testing.T) {
	sources := []config.TaskSource{
		{Agent: "somebody-else", Path: "/other.md"},
		{Agent: "brave-otter", Path: "/work/tasks.md"},
	}
	m := agentTaskSourceDetailModel(t, sources, taskGroupsFor(sources))
	// A stale Tasks filter that matches only the unrelated source would hide
	// the jump target; landing beats keeping the filter.
	m.query[tabTasks] = "/other.md"
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.query[tabTasks] != "" {
		t.Errorf("a filter hiding the target source should be cleared, got %q", m.query[tabTasks])
	}
	rows := m.visibleTaskRows()
	if m.cursors[m.tab] >= len(rows) || rows[m.cursors[m.tab]].group != 1 || !rows[m.cursors[m.tab]].header {
		t.Errorf("cursor should sit on task source #1's header after the filter clears, got %+v (cursor %d)",
			rows, m.cursors[m.tab])
	}
}

func TestSeeAgentTasksKeepsAFilterThatShowsTheSource(t *testing.T) {
	sources := []config.TaskSource{
		{Agent: "somebody-else", Path: "/other.md"},
		{Agent: "brave-otter", Path: "/work/tasks.md"},
	}
	m := agentTaskSourceDetailModel(t, sources, taskGroupsFor(sources))
	m.query[tabTasks] = "/work/tasks.md"
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.query[tabTasks] != "/work/tasks.md" {
		t.Errorf("a filter that still shows the target must be left alone, got %q", m.query[tabTasks])
	}
	rows := m.visibleTaskRows()
	if m.cursors[m.tab] >= len(rows) || rows[m.cursors[m.tab]].group != 1 {
		t.Errorf("cursor should sit on task source #1's header, got cursor %d of %d rows", m.cursors[m.tab], len(rows))
	}
}

func TestSeeAgentTasksNoMatchIsNoop(t *testing.T) {
	sources := []config.TaskSource{{Agent: "somebody-else", Path: "/work/tasks.md"}}
	m := agentTaskSourceDetailModel(t, sources, taskGroupsFor(sources))
	upd, cmd := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if cmd != nil {
		t.Fatal("t with no matching task source must not run a command")
	}
	if m.tab != tabAgents {
		t.Errorf("t with no matching task source should stay on the Agents tab, got %v", m.tab)
	}
	if m.detail == nil {
		t.Fatal("the detail overlay should remain open")
	}
	if !strings.Contains(m.View(), "no task source configured") {
		t.Errorf("the no-match hint must actually render in the overlay, got:\n%s", m.View())
	}
}

func TestSeeAgentTasksMultipleMatchesShowsTheFirst(t *testing.T) {
	sources := []config.TaskSource{
		{Agent: "brave-otter", Path: "/work/a.md"},
		{Agent: "claude", Path: "/work/b.md"}, // matches by AgentType too
	}
	m := agentTaskSourceDetailModel(t, sources, taskGroupsFor(sources))
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.tab != tabTasks {
		t.Fatalf("t should switch to the Tasks tab, got %v", m.tab)
	}
	rows := m.visibleTaskRows()
	if m.cursors[m.tab] >= len(rows) || rows[m.cursors[m.tab]].group != 0 {
		t.Errorf("an ambiguous match should select the first source, got cursor %d of %d rows", m.cursors[m.tab], len(rows))
	}
	// The banner names what was skipped, so the pick isn't silently arbitrary.
	if !strings.Contains(m.message, "matches 2 task sources") || !strings.Contains(m.message, "/work/b.md") {
		t.Errorf("expected a banner naming the other source, got %q", m.message)
	}
	// "showing the first" appears only in the banner — /work/b.md alone would
	// also match group 1's header row, passing even if the banner vanished.
	if !strings.Contains(m.View(), "showing the first") {
		t.Errorf("the banner must actually render on the Tasks tab, got:\n%s", m.View())
	}
}

func TestSeeAgentTasksSourceNotLoadedYet(t *testing.T) {
	// cfg lists the source but the task poll hasn't reported it yet: switch
	// anyway and say why, rather than land on an unrelated source's row.
	m := agentTaskSourceDetailModel(t, []config.TaskSource{{Agent: "brave-otter", Path: "/work/tasks.md"}}, nil)
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.tab != tabTasks {
		t.Errorf("t should still switch to the Tasks tab, got %v", m.tab)
	}
	if m.cursors[m.tab] != 0 {
		t.Errorf("cursor should stay at 0 when the source has no rows, got %d", m.cursors[m.tab])
	}
	if !strings.Contains(m.message, "isn't loaded yet") || !strings.Contains(m.message, "/work/tasks.md") {
		t.Errorf("expected a not-loaded-yet hint naming the source, got %q", m.message)
	}
	if !strings.Contains(m.View(), "isn't loaded yet") {
		t.Errorf("the not-loaded-yet hint must actually render, got:\n%s", m.View())
	}
}

// ruleJumpModel puts three escalations (and the same three as audit rows) on
// the model: one whose rule exists, one with no signature at all, and one whose
// signature has no learned rule. The target rule sits at index 1 of two, so a
// jump that ignored the signature and landed on row 0 would be caught.
func ruleJumpModel(t *testing.T) Model {
	t.Helper()
	const wanted = "approval:1234abcd5678efab"
	recs := []domain.AuditRecord{
		{ID: 41, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationApproval,
			Status: "escalated", Signature: wanted, Rationale: "has-a-rule",
			CreatedAt: time.Date(2026, 7, 9, 11, 0, 0, 0, time.UTC)},
		{ID: 42, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationUnclassifiable,
			Status: "escalated", Signature: "", Rationale: "over-masked",
			CreatedAt: time.Date(2026, 7, 9, 11, 1, 0, 0, time.UTC)},
		{ID: 43, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationApproval,
			Status: "escalated", Signature: "approval:notlearnedyet00", Rationale: "no-rule-yet",
			CreatedAt: time.Date(2026, 7, 9, 11, 2, 0, 0, time.UTC)},
		// A second record on the same rule, parked at a non-zero row so a test
		// can prove the jump leaves the departing tab's remembered row alone
		// (row 0 would be indistinguishable from the zero value).
		{ID: 44, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationApproval,
			Status: "escalated", Signature: wanted, Rationale: "has-a-rule-too",
			CreatedAt: time.Date(2026, 7, 9, 11, 3, 0, 0, time.UTC)},
	}
	m := Model{width: 140, height: 30}
	upd, _ := m.Update(refreshMsg{
		cfg:         config.Default(),
		escalations: recs,
		audit:       recs,
		status: frontend.Status{
			MonitoredAgents: []domain.AgentTransition{
				{AgentID: "w6:p1", AgentType: "claude", PaneID: "w6:p1", Status: "blocked"},
			},
			AgentNames: map[string]string{"w6:p1": "brave-otter"},
		},
		signatures: []frontend.SignatureRow{
			{SignatureState: domain.SignatureState{
				Signature: "choice:ffff0000eeee1111", SituationType: domain.SituationChoice,
				AgentType: "codex", Mode: domain.ModeAutonomous}, TopAction: "2"},
			{SignatureState: domain.SignatureState{
				Signature: wanted, SituationType: domain.SituationApproval,
				AgentType: "claude", Mode: domain.ModeShadow}, TopAction: "1"},
		},
	})
	m = upd.(Model)
	m.tab = tabEscalations
	m.cursors[tabEscalations] = 0
	return m
}

func TestSeeRuleFromEscalationsList(t *testing.T) {
	m := ruleJumpModel(t)
	if !strings.Contains(m.helpLine(), "t: see rule") {
		t.Errorf("the Escalations help should advertise t, got %q", m.helpLine())
	}
	upd, cmd := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if cmd != nil {
		t.Fatal("t must not run any mutation — it only navigates")
	}
	if m.tab != tabSignatures {
		t.Fatalf("t should switch to the Rules tab, got %v", m.tab)
	}
	sigs := m.visibleSignatures()
	if m.cursors[m.tab] >= len(sigs) {
		t.Fatalf("cursor %d out of range (%d rules)", m.cursors[m.tab], len(sigs))
	}
	if got := sigs[m.cursors[m.tab]].Signature; got != "approval:1234abcd5678efab" {
		t.Errorf("cursor should sit on the escalation's own rule, got %q", got)
	}
}

// TestSeeRuleLeavesDepartingTabMemory pins the seam between the two features: a
// jump writes only the DESTINATION tab's row. An implementation that also wrote
// the departing tab's slot would pass every other see-rule test while quietly
// losing the operator's place on Escalations.
func TestSeeRuleLeavesDepartingTabMemory(t *testing.T) {
	m := ruleJumpModel(t)
	m.cursors[tabEscalations] = 3 // the second record keyed to the same rule
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.tab != tabSignatures {
		t.Fatalf("t should switch to the Rules tab, got %v", m.tab)
	}
	if m.cursors[tabSignatures] != 1 {
		t.Fatalf("precondition: the rule sits at Rules row 1, got %d", m.cursors[tabSignatures])
	}
	if m.cursors[tabEscalations] != 3 {
		t.Errorf("the jump should leave Escalations' remembered row (3) alone, got %d",
			m.cursors[tabEscalations])
	}
	// And it survives the round trip back.
	m = press(t, m, "shift+tab") // Chat
	m = press(t, m, "shift+tab") // Audit
	m = press(t, m, "shift+tab") // Escalations
	if m.tab != tabEscalations || m.cursors[m.tab] != 3 {
		t.Errorf("returning to Escalations should restore row 3, got tab=%v cursor=%d", m.tab, m.cursors[m.tab])
	}
}

func TestSeeRuleFromAuditList(t *testing.T) {
	// Audit rows carry the same signature, so t works there identically.
	m := ruleJumpModel(t)
	m.tab = tabAudit
	m.cursors[tabAudit] = 0
	if !strings.Contains(m.helpLine(), "t: see rule") {
		t.Errorf("the Audit help should advertise t, got %q", m.helpLine())
	}
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.tab != tabSignatures {
		t.Fatalf("t on Audit should switch to the Rules tab, got %v", m.tab)
	}
	if got := m.visibleSignatures()[m.cursors[m.tab]].Signature; got != "approval:1234abcd5678efab" {
		t.Errorf("cursor should sit on the audited record's rule, got %q", got)
	}
}

// Both overlay kinds are rule-bearing. Table-driven so the audit detail can't
// silently drift from the escalation one: only an escalation carries a
// confirmID, so help derived from that would leave `t` working-but-unadvertised
// on the Audit tab.
func TestSeeRuleFromDetailOverlay(t *testing.T) {
	for _, tc := range []struct {
		name string
		tab  tab
	}{
		{"escalation", tabEscalations},
		{"audit", tabAudit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ruleJumpModel(t)
			m.tab = tc.tab
			m.cursors[tc.tab] = 0
			m = press(t, m, "v")
			if m.detail == nil || !m.detail.ruleDetail {
				t.Fatalf("v on a %s should open a rule-bearing detail", tc.name)
			}
			if !strings.Contains(m.helpLine(), "t: see rule") {
				t.Errorf("the %s detail help should advertise t, got %q", tc.name, m.helpLine())
			}
			upd, _ := m.Update(pressKeyMsg("t"))
			m = upd.(Model)
			if m.detail != nil {
				t.Error("the overlay should close on the jump")
			}
			if m.tab != tabSignatures {
				t.Fatalf("t should switch to the Rules tab, got %v", m.tab)
			}
			if got := m.visibleSignatures()[m.cursors[m.tab]].Signature; got != "approval:1234abcd5678efab" {
				t.Errorf("cursor should sit on the rule, got %q", got)
			}
		})
	}
}

func TestSeeRuleClearsBothRulesFilters(t *testing.T) {
	// The Rules tab composes a search query AND the f mode filter; either can
	// bury the target, and both must give way so the jump lands.
	m := ruleJumpModel(t)
	m.query[tabSignatures] = "choice" // matches only the OTHER rule
	m.sigMode = domain.ModeAutonomous // the target is shadow
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.query[tabSignatures] != "" || m.sigMode != "" {
		t.Errorf("both filters should be cleared, got query=%q sigMode=%q", m.query[tabSignatures], m.sigMode)
	}
	if got := m.visibleSignatures()[m.cursors[m.tab]].Signature; got != "approval:1234abcd5678efab" {
		t.Errorf("cursor should sit on the rule once the filters clear, got %q", got)
	}
}

func TestSeeRuleKeepsFiltersThatShowTheRule(t *testing.T) {
	m := ruleJumpModel(t)
	m.query[tabSignatures] = "approval" // already shows the target
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.query[tabSignatures] != "approval" {
		t.Errorf("a filter that still shows the target must be left alone, got %q", m.query[tabSignatures])
	}
	if got := m.visibleSignatures()[m.cursors[m.tab]].Signature; got != "approval:1234abcd5678efab" {
		t.Errorf("cursor should sit on the rule, got %q", got)
	}
}

func TestSeeRuleNoSignatureAndNoRuleYetDiffer(t *testing.T) {
	// Two different truths: an over-masked record can NEVER have a rule, while
	// a signature with no rule just hasn't been confirmed yet.
	for _, tc := range []struct {
		name, want string
		cursor     int
	}{
		{"over-masked", "no signature on this record", 1},
		{"not learned yet", "no rule learned for", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := ruleJumpModel(t)
			m.cursors[tabEscalations] = tc.cursor
			upd, cmd := m.Update(pressKeyMsg("t"))
			m = upd.(Model)
			if cmd != nil {
				t.Fatal("a refused jump must not run a command")
			}
			if m.tab != tabEscalations {
				t.Errorf("a refused jump should stay on Escalations, got %v", m.tab)
			}
			if !strings.Contains(m.View(), tc.want) {
				t.Errorf("expected %q to render, got:\n%s", tc.want, m.View())
			}
		})
	}
}

func TestSeeRuleFromDetailOfRecordWithNoSignature(t *testing.T) {
	// The detail of an over-masked record must explain itself exactly like the
	// list does. Gating the binding on a non-empty signature (rather than on
	// the ruleDetail marker) would make this key silently do nothing.
	m := ruleJumpModel(t)
	m.cursors[tabEscalations] = 1 // the record with no signature
	m = press(t, m, "v")
	if m.detail == nil || !m.detail.ruleDetail || m.detail.ruleSignature != "" {
		t.Fatalf("precondition: expected a rule-bearing detail with an empty signature, got %+v", m.detail)
	}
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.tab != tabEscalations {
		t.Errorf("a refused jump should not navigate, got %v", m.tab)
	}
	if !strings.Contains(m.View(), "no signature on this record") {
		t.Errorf("the overlay should say why it can't jump, got:\n%s", m.View())
	}
}

func TestSeeRuleIgnoredOnUnrelatedDetail(t *testing.T) {
	// A signature detail also leaves detail.agent nil — t must not fire the
	// "no rule" path there.
	m := ruleJumpModel(t)
	m.detail = &detailView{title: "Signature approval:x", lines: []string{"unrelated overlay"}}
	upd, cmd := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if cmd != nil {
		t.Fatal("t on an unrelated overlay must not run a command")
	}
	if m.detail == nil {
		t.Error("t on an unrelated overlay should leave it open")
	}
	if m.tab != tabEscalations {
		t.Errorf("t on an unrelated overlay must not navigate, got %v", m.tab)
	}
	if m.message != "" {
		t.Errorf("t on an unrelated overlay should say nothing, got %q", m.message)
	}
}

func TestAgentsListTaskColumn(t *testing.T) {
	// "<total> (<pending>)" for the agent's own source; agents with no source
	// read "-", and an unreadable source must not render a truthful-looking
	// "0 (0)".
	cfg := localFSCfg()
	cfg.TaskSources = []config.TaskSource{
		{Agent: "brave-otter", Path: "/work/tasks.md"},
		{Agent: "swift-hawk", Path: "/work/broken.md"},
	}
	m := Model{width: 120, height: 30}
	upd, _ := m.Update(refreshMsg{
		cfg: cfg,
		status: frontend.Status{
			MonitoredAgents: []domain.AgentTransition{
				{AgentID: "w1:p1", AgentType: "claude", PaneID: "w1:p1", Status: "idle"},
				{AgentID: "w1:p2", AgentType: "codex", PaneID: "w1:p2", Status: "idle"},
				{AgentID: "w1:p3", AgentType: "codex", PaneID: "w1:p3", Status: "idle"},
			},
			AgentNames: map[string]string{"w1:p1": "brave-otter", "w1:p2": "swift-hawk", "w1:p3": "lone-wolf"},
		},
		tasks: []frontend.TaskGroup{
			{Source: cfg.TaskSources[0], Index: 0, Items: []domain.ChecklistItem{
				{Index: 1, Mark: " ", Text: "pending one"},
				{Index: 2, Mark: " ", Text: "pending two"},
				{Index: 3, Mark: "x", Done: true, Text: "done one"},
				{Index: 4, Mark: "x", Done: true, Text: "done two"},
				{Index: 5, Mark: "-", Done: true, Text: "in progress"},
			}},
			{Source: cfg.TaskSources[1], Index: 1, Err: "open /work/broken.md: no such file or directory"},
		},
	})
	m = upd.(Model)
	m.tab = tabAgents

	rows := map[string][]string{}
	for _, ln := range strings.Split(m.View(), "\n") {
		if f := strings.Fields(ln); len(f) > 5 {
			rows[f[0]] = f
		}
	}
	// Whole rows, not field offsets: TASK's "5 (2)" splits into two fields, so
	// indexing a single column silently reads the wrong one as soon as the
	// layout shifts. LOCATION and AGE are "-" (no workspace metadata, no
	// stats), and the four counters are all 0.
	for _, tc := range []struct {
		agent string
		want  []string
	}{
		// 5 items: 2 pending, 2 done, 1 in-progress (which counts as done).
		{"brave-otter", []string{"brave-otter", "-", "claude", "idle", "5", "(2)", "0", "0", "0", "0", "-"}},
		// Source configured but unreadable — never a truthful-looking "0 (0)".
		{"swift-hawk", []string{"swift-hawk", "-", "codex", "idle", "err", "0", "0", "0", "0", "-"}},
		// No task source matches this agent at all.
		{"lone-wolf", []string{"lone-wolf", "-", "codex", "idle", "-", "0", "0", "0", "0", "-"}},
	} {
		got, ok := rows[tc.agent]
		if !ok {
			t.Fatalf("row for %s not rendered:\n%s", tc.agent, m.View())
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s row = %v, want %v", tc.agent, got, tc.want)
		}
	}
}

func TestSeeAgentTasksFromAgentsList(t *testing.T) {
	// The same jump without opening the detail overlay first: t on the Agents
	// list acts on the agent under the cursor.
	sources := []config.TaskSource{
		{Agent: "somebody-else", Path: "/other.md"},
		{Agent: "brave-otter", Path: "/work/tasks.md"},
	}
	m := agentTaskSourceDetailModel(t, sources, taskGroupsFor(sources))
	m.detail = nil // back to the list
	m.tab = tabAgents
	m.cursors[m.tab] = 0
	// Checked before the jump: afterwards helpLine() describes the Tasks tab.
	if !strings.Contains(m.helpLine(), "t: see tasks") {
		t.Errorf("the Agents list help should advertise t, got %q", m.helpLine())
	}
	upd, cmd := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if cmd != nil {
		t.Fatal("t on the Agents list must not run any mutation — it only navigates")
	}
	if m.tab != tabTasks {
		t.Fatalf("t on the Agents list should switch to the Tasks tab, got %v", m.tab)
	}
	rows := m.visibleTaskRows()
	if m.cursors[m.tab] >= len(rows) || !rows[m.cursors[m.tab]].header || rows[m.cursors[m.tab]].group != 1 {
		t.Errorf("cursor should sit on the header row of task source #1, got cursor %d of %d rows",
			m.cursors[m.tab], len(rows))
	}
}

func TestSeeAgentTasksFromAgentsListNoMatchIsNoop(t *testing.T) {
	sources := []config.TaskSource{{Agent: "somebody-else", Path: "/work/tasks.md"}}
	m := agentTaskSourceDetailModel(t, sources, taskGroupsFor(sources))
	m.detail = nil
	m.tab = tabAgents
	m.cursors[m.tab] = 0
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.tab != tabAgents {
		t.Errorf("t with no matching task source should stay on the Agents tab, got %v", m.tab)
	}
	if !strings.Contains(m.View(), "no task source configured") {
		t.Errorf("the no-match hint must render on the Agents list, got:\n%s", m.View())
	}
}

// multiAgentTasksModel puts three agents on the Agents list, each with its own
// task source, so a jump can only land correctly by resolving the agent under
// the cursor — a one-agent fixture would pass even if the cursor were ignored.
func multiAgentTasksModel(t *testing.T) Model {
	t.Helper()
	cfg := localFSCfg()
	cfg.TaskSources = []config.TaskSource{
		{Agent: "alpha", Path: "/work/alpha.md"},
		{Agent: "beta", Path: "/work/beta.md"},
		{Agent: "gamma", Path: "/work/gamma.md"},
	}
	m := Model{width: 100, height: 30}
	upd, _ := m.Update(refreshMsg{
		cfg: cfg,
		status: frontend.Status{
			MonitoredAgents: []domain.AgentTransition{
				{AgentID: "w1:p1", AgentType: "claude", PaneID: "w1:p1", Status: "idle"},
				{AgentID: "w1:p2", AgentType: "codex", PaneID: "w1:p2", Status: "idle"},
				{AgentID: "w1:p3", AgentType: "claude", PaneID: "w1:p3", Status: "idle"},
			},
			AgentNames: map[string]string{"w1:p1": "alpha", "w1:p2": "beta", "w1:p3": "gamma"},
		},
		tasks: taskGroupsFor(cfg.TaskSources),
	})
	m = upd.(Model)
	m.tab = tabAgents
	return m
}

func TestSeeAgentTasksFromAgentsListUsesCursorAgent(t *testing.T) {
	// Cursor on the SECOND agent must select the second agent's source.
	m := multiAgentTasksModel(t)
	m.cursors[m.tab] = 1
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.tab != tabTasks {
		t.Fatalf("t should switch to the Tasks tab, got %v", m.tab)
	}
	rows := m.visibleTaskRows()
	if m.cursors[m.tab] >= len(rows) || rows[m.cursors[m.tab]].group != 1 || rows[m.cursors[m.tab]].path != "/work/beta.md" {
		t.Errorf("cursor on agent #1 (beta) should select /work/beta.md, got %+v", rows[m.cursors[m.tab]])
	}
}

func TestSeeAgentTasksFromAgentsListUsesFilteredList(t *testing.T) {
	// With an Agents filter active, cursor 0 means the first VISIBLE agent —
	// reading the raw MonitoredAgents slice here would land on alpha instead.
	m := multiAgentTasksModel(t)
	m.query[tabAgents] = "gamma"
	if agents := m.visibleAgents(); len(agents) != 1 || m.data.status.AgentName(agents[0].AgentID) != "gamma" {
		t.Fatalf("fixture: the filter should leave only gamma, got %v", agents)
	}
	m.cursors[m.tab] = 0
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	rows := m.visibleTaskRows()
	if m.cursors[m.tab] >= len(rows) || rows[m.cursors[m.tab]].path != "/work/gamma.md" {
		t.Errorf("cursor 0 of the filtered list should select gamma's source, got %+v", rows[m.cursors[m.tab]])
	}
}

func TestSeeAgentTasksNoMatchKeepsAgentsCursorVisible(t *testing.T) {
	// The no-match hint is a rendered line, so it shrinks the page by 2. A
	// bottom-edge cursor must be scrolled back into the visible window rather
	// than silently dropping off it.
	m := Model{width: 100, height: 30}
	agents := make([]domain.AgentTransition, 0, 23)
	names := map[string]string{}
	for i := range 23 {
		id := fmt.Sprintf("w1:p%d", i)
		agents = append(agents, domain.AgentTransition{
			AgentID: id, AgentType: "claude", PaneID: id, Status: "idle",
		})
		names[id] = fmt.Sprintf("agent-%02d", i)
	}
	upd, _ := m.Update(refreshMsg{
		cfg:    config.Default(), // no task sources → every agent is a no-match
		status: frontend.Status{MonitoredAgents: agents, AgentNames: names},
	})
	m = upd.(Model)
	m.tab = tabAgents
	m.cursors[m.tab] = 22 // last row, at the bottom edge of the page
	m.offsets[tabAgents] = 0

	upd, _ = m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if m.tab != tabAgents {
		t.Fatalf("a no-match t must not navigate, got %v", m.tab)
	}
	start, end := m.window(len(m.visibleAgents()))
	if m.cursors[m.tab] < start || m.cursors[m.tab] >= end {
		t.Errorf("cursor %d fell outside the rendered window [%d,%d) once the hint shrank the page",
			m.cursors[m.tab], start, end)
	}
	if !strings.Contains(m.View(), "agent-22") {
		t.Errorf("the selected agent must still be on screen alongside the hint:\n%s", m.View())
	}
}

func TestSeeAgentTasksFromEmptyAgentsListIsNoop(t *testing.T) {
	// An empty (or filtered-to-nothing) list leaves the cursor pointing at no
	// agent — t must not panic or navigate.
	m := testModel(t)
	m.data.status.MonitoredAgents = nil
	m.tab = tabAgents
	m.cursors[m.tab] = 0
	upd, cmd := m.Update(pressKeyMsg("t"))
	m = upd.(Model)
	if cmd != nil {
		t.Fatal("t on an empty Agents list must not run a command")
	}
	if m.tab != tabAgents {
		t.Errorf("t on an empty Agents list should not navigate, got %v", m.tab)
	}
}

func TestSeeAgentTasksScrollsTheTargetIntoView(t *testing.T) {
	// A source far down the list must be scrolled to, not just pointed at.
	// The multi-match banner is the trap: it shrinks the page by 2, so an
	// offset computed before it is set leaves the cursor below the fold.
	sources := make([]config.TaskSource, 0, 22)
	for i := range 20 {
		sources = append(sources, config.TaskSource{
			Agent: "somebody-else", Path: fmt.Sprintf("/other%d.md", i),
		})
	}
	sources = append(sources,
		config.TaskSource{Agent: "brave-otter", Path: "/work/a.md"},
		config.TaskSource{Agent: "claude", Path: "/work/b.md"}) // a second match → banner
	m := agentTaskSourceDetailModel(t, sources, taskGroupsFor(sources))
	upd, _ := m.Update(pressKeyMsg("t"))
	m = upd.(Model)

	rows := m.visibleTaskRows()
	if m.cursors[m.tab] >= len(rows) || rows[m.cursors[m.tab]].group != 20 {
		t.Fatalf("cursor should sit on task source #20's header, got cursor %d of %d rows", m.cursors[m.tab], len(rows))
	}
	// window() is the accounting renderTasks itself uses, so this pins what is
	// actually on screen rather than re-deriving the page size.
	start, end := m.window(len(rows))
	if m.cursors[m.tab] < start || m.cursors[m.tab] >= end {
		t.Errorf("cursor %d is outside the rendered window [%d,%d) — the jump landed off screen",
			m.cursors[m.tab], start, end)
	}
	if !strings.Contains(m.View(), "/work/a.md") {
		t.Errorf("the selected source must be on screen after the jump:\n%s", m.View())
	}
}

func TestDetailViewAgentLocationFallsBackToIDs(t *testing.T) {
	m := testModel(t)
	m.data.status.Workspaces = nil
	m.data.status.Tabs = nil
	m = press(t, m, "v")
	view := m.View()
	if !strings.Contains(view, "w6:t1") || !strings.Contains(view, "w6") {
		t.Errorf("without metadata the raw ids must still show:\n%s", view)
	}
}

func TestDetailViewTabSwitches(t *testing.T) {
	m := press(t, testModel(t), "v")
	if m.detail == nil {
		t.Fatal("detail should be open")
	}
	// tab inside the overlay closes it AND moves to the next tab.
	m = press(t, m, "tab")
	if m.detail != nil {
		t.Error("tab should close the detail view")
	}
	if m.tab != tabTasks {
		t.Errorf("tab should advance to Tasks, got %v", m.tab)
	}
	// shift+tab goes backwards from an open detail too.
	m.tab = tabAudit
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("detail should be open on Audit")
	}
	upd, _ := m.Update(tea.KeyMsg{Type: tea.KeyShiftTab})
	m = upd.(Model)
	if m.detail != nil || m.tab != tabEscalations {
		t.Errorf("shift+tab should close the detail and go back, got tab=%v detail=%v", m.tab, m.detail != nil)
	}
}

func TestDetailViewEscalationShowsFullText(t *testing.T) {
	m := testModel(t)
	m.tab = tabEscalations
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v on Escalations tab should open the detail view")
	}
	view := m.View()
	// The list truncates trigger/rationale; the detail must show them in full.
	for _, want := range []string{"Escalation #41", "apply this edit to internal/store/store.go", "reviewed upstream", "Suggestion", "0.42"} {
		if !strings.Contains(view, want) {
			t.Errorf("escalation detail missing %q:\n%s", want, view)
		}
	}
}

func TestDetailViewAudit(t *testing.T) {
	m := testModel(t)
	m.height = 40 // the detail gained fields (agent type, matched rule); keep every asserted line on screen
	m.tab = tabAudit
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v on Audit tab should open the detail view")
	}
	view := m.View()
	for _, want := range []string{"Audit record #7", "model said pick option two", "choice|claude|abc123", "Decision id", "Matched rule"} {
		if !strings.Contains(view, want) {
			t.Errorf("audit detail missing %q:\n%s", want, view)
		}
	}
}

func TestDetailViewCloseKeys(t *testing.T) {
	for _, key := range []string{"esc", "q", "v", "enter"} {
		m := press(t, testModel(t), "v")
		if m.detail == nil {
			t.Fatal("detail should be open")
		}
		upd, cmd := m.Update(pressKeyMsg(key))
		m = upd.(Model)
		if m.detail != nil {
			t.Errorf("%q should close the detail view", key)
		}
		if cmd != nil {
			t.Errorf("%q inside the detail view must not run a command (e.g. quit)", key)
		}
	}
}

func TestDetailViewScrolls(t *testing.T) {
	m := testModel(t)
	m.height = 12 // small pane: page size 4
	m.tab = tabEscalations
	m = press(t, m, "v")
	if len(m.detail.lines) <= m.detailPageSize() {
		t.Fatalf("test record should overflow the page (lines=%d page=%d)", len(m.detail.lines), m.detailPageSize())
	}
	if !strings.Contains(m.View(), "more line") {
		t.Error("overflowing detail should show a more-lines indicator")
	}
	m = press(t, m, "down", "down")
	if m.detail.offset != 2 {
		t.Errorf("offset = %d after two downs, want 2", m.detail.offset)
	}
	m = press(t, m, "up", "up", "up")
	if m.detail.offset != 0 {
		t.Errorf("offset = %d, must clamp at 0", m.detail.offset)
	}
	// Scrolling past the end clamps.
	for range 100 {
		m = press(t, m, "down")
	}
	if want := len(m.detail.lines) - m.detailPageSize(); m.detail.offset != want {
		t.Errorf("offset = %d after over-scroll, want %d", m.detail.offset, want)
	}
}

func TestDetailViewIgnoredWithoutRows(t *testing.T) {
	var m Model
	m = press(t, m, "v")
	if m.detail != nil {
		t.Error("v with no rows should not open a detail view")
	}
	m = testModel(t)
	m.tab = tabConfig
	m = press(t, m, "v")
	if m.detail != nil {
		t.Error("v on the Config tab should not open a detail view")
	}
}

func TestDetailViewSurvivesRefresh(t *testing.T) {
	m := testModel(t)
	m.tab = tabEscalations
	m = press(t, m, "v")
	// A background refresh replacing the record must not close the overlay
	// or swap its snapshot.
	upd, _ := m.Update(refreshMsg{
		status:      m.data.status,
		escalations: []domain.AuditRecord{{ID: 99, Rationale: "different record"}},
	})
	m = upd.(Model)
	if m.detail == nil {
		t.Fatal("refresh must not close an open detail view")
	}
	view := m.View()
	if !strings.Contains(view, "reviewed upstream") || strings.Contains(view, "different record") {
		t.Errorf("open detail must keep its snapshot across refreshes:\n%s", view)
	}
}

func TestDetailViewFitsPane(t *testing.T) {
	m := testModel(t)
	m.height = 12
	m.tab = tabEscalations
	m = press(t, m, "v")
	if rows := strings.Count(m.View(), "\n") + 1; rows > m.height {
		t.Errorf("detail view renders %d rows in a %d-row pane (help line would be clipped)", rows, m.height)
	}
}

func TestDetailViewRewrapsOnResize(t *testing.T) {
	m := testModel(t)
	m.tab = tabEscalations
	m = press(t, m, "v")
	wide := len(m.detail.lines)
	upd, _ := m.Update(tea.WindowSizeMsg{Width: 50, Height: 30})
	m = upd.(Model)
	if len(m.detail.lines) <= wide {
		t.Errorf("narrowing the pane should re-wrap into more lines (was %d, now %d)", wide, len(m.detail.lines))
	}
	for _, ln := range m.detail.lines {
		if n := len([]rune(ln)); n > m.wrapWidth()+2 { // +2 for the field indent
			t.Errorf("line exceeds pane width after resize (%d runes): %q", n, ln)
		}
	}
}

func TestCapturedPanePreviewKeepsTail(t *testing.T) {
	m := testModel(t)
	m.data.cfg.TUI.MaxContentHeight = 4
	rec := domain.AuditRecord{
		Signature:   "choice:test",
		LLMOutput:   "llm-top\nllm-middle\nllm-tail-1\nllm-tail-2\nllm-tail-3",
		PaneExcerpt: "pane-top\npane-middle\npane-tail-1\npane-tail-2\npane-tail-3",
	}
	snapshot := "original-top\noriginal-middle\noriginal-tail-1\noriginal-tail-2\noriginal-tail-3"
	collapsedOpts := auditDetailOptions{collapseLLMOutput: true, currentSituationLines: 3}
	lines := m.auditDetailLines(rec, snapshot, 80, collapsedOpts)
	got := strings.Join(lines, "\n")
	for _, want := range []string{
		"LLM output (preview: last 3 of 5 lines", "llm-tail-1", "llm-tail-2", "llm-tail-3",
		"Current situation (preview: last 3 of 5 lines", "pane-tail-1", "pane-tail-2", "pane-tail-3",
		"Original situation (preview: last 3 of 5 lines", "original-tail-1", "original-tail-2", "original-tail-3",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("collapsed preview missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "llm-top") || strings.Contains(got, "llm-middle") ||
		strings.Contains(got, "pane-top") || strings.Contains(got, "pane-middle") ||
		strings.Contains(got, "original-top") || strings.Contains(got, "original-middle") {
		t.Errorf("collapsed preview retained old top lines:\n%s", got)
	}
	rule := frontend.SignatureRow{PaneExcerpt: snapshot}
	ruleLines := strings.Join(m.signatureDetailLines(rule, nil, 5, 80, false), "\n")
	if !strings.Contains(ruleLines, "original-tail-3") || strings.Contains(ruleLines, "original-top") {
		t.Errorf("Rules detail must apply the same collapsed-tail behavior:\n%s", ruleLines)
	}

	// Expanding reveals more context but still honors the configured cap and
	// retains the bottom of the capture.
	expandedOpts := collapsedOpts
	expandedOpts.expanded = true
	got = strings.Join(m.auditDetailLines(rec, snapshot, 80, expandedOpts), "\n")
	if !strings.Contains(got, "pane-middle") || !strings.Contains(got, "pane-tail-3") ||
		strings.Contains(got, "pane-top") || !strings.Contains(got, "llm-middle") ||
		strings.Contains(got, "llm-top") {
		t.Errorf("expanded preview should retain the capped four-line tail:\n%s", got)
	}

	// Zero is genuinely unlimited in expanded mode: no captured lines are discarded.
	m.data.cfg.TUI.MaxContentHeight = 0
	got = strings.Join(m.auditDetailLines(rec, snapshot, 80, expandedOpts), "\n")
	if !strings.Contains(got, "pane-top") || !strings.Contains(got, "pane-tail-3") ||
		!strings.Contains(got, "llm-top") {
		t.Errorf("unlimited preview should keep the entire capture:\n%s", got)
	}
}

func TestAuditDetailShowsInputForDeliveredRow(t *testing.T) {
	// A delivered auto row always carries the sent text: the detail view
	// must render its Input section (empty fields are hidden, so this pins
	// that Input is never empty-hidden on a delivered row — including a
	// rewritten one, where Input and LLM output both carry real content).
	m := testModel(t)
	rec := domain.AuditRecord{
		Status:    "auto",
		Action:    "auto: REWRITTEN: please do step two",
		Input:     "REWRITTEN: please do step two",
		LLMOutput: "REWRITTEN: please do step two",
		Rationale: "learned reply; rewritten by llm.command (rewrite action) (original: \"step two\")",
	}
	got := strings.Join(m.auditDetailLines(rec, "", 80, auditDetailOptions{}), "\n")
	for _, want := range []string{"Input", "REWRITTEN: please do step two", "LLM output"} {
		if !strings.Contains(got, want) {
			t.Errorf("delivered auto row detail missing %q:\n%s", want, got)
		}
	}

	// A noop row sends nothing — Input is genuinely empty and the section
	// is hidden by design, not missing.
	noop := domain.AuditRecord{
		Status: "auto", Action: "noop", Input: "",
		Rationale: "llm review declined to send (@noop)",
	}
	got = strings.Join(m.auditDetailLines(noop, "", 80, auditDetailOptions{}), "\n")
	if strings.Contains(got, "Input") {
		t.Errorf("empty Input must stay hidden on a noop row:\n%s", got)
	}
}

func TestEscalationCurrentSituationPreviewUsesTenLines(t *testing.T) {
	m := testModel(t)
	var pane strings.Builder
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&pane, "escalation-line-%02d\n", i)
	}
	rec := domain.AuditRecord{PaneExcerpt: strings.TrimRight(pane.String(), "\n")}
	got := strings.Join(m.auditDetailLines(rec, "", 80, auditDetailOptions{
		currentSituationLines: 10,
	}), "\n")
	if !strings.Contains(got, "Current situation (preview: last 10 of 12 lines") ||
		!strings.Contains(got, "escalation-line-03") || !strings.Contains(got, "escalation-line-12") ||
		strings.Contains(got, "escalation-line-02") {
		t.Errorf("Escalation Current situation should show its last ten lines:\n%s", got)
	}

	// Pin the tab-specific wiring, not just the shared renderer option.
	m.tab = tabEscalations
	m.data.escalations[0].PaneExcerpt = rec.PaneExcerpt
	m = press(t, m, "v")
	detail := strings.Join(m.detail.lines, "\n")
	if !strings.Contains(detail, "last 10 of 12 lines") || strings.Contains(detail, "escalation-line-02") {
		t.Errorf("Escalations detail did not select the ten-line Current situation preview:\n%s", detail)
	}
}

func TestCapturedPaneDetailStartsAtTopAndTogglesPreview(t *testing.T) {
	m := testModel(t)
	m.height = 12
	m.tab = tabAudit
	m.data.cfg.TUI.MaxContentHeight = 5
	var pane strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&pane, "capture-line-%02d\n", i)
	}
	m.data.audit[0].PaneExcerpt = strings.TrimRight(pane.String(), "\n")
	m.data.audit[0].LLMOutput = strings.ReplaceAll(strings.TrimRight(pane.String(), "\n"), "capture-", "llm-")
	m = press(t, m, "v")
	if m.detail == nil || m.detail.offset != 0 {
		t.Fatal("a captured-pane detail must always open at the top")
	}
	collapsed := strings.Join(m.detail.lines, "\n")
	if !strings.Contains(collapsed, "capture-line-18") || !strings.Contains(collapsed, "capture-line-20") ||
		strings.Contains(collapsed, "capture-line-17") || !strings.Contains(collapsed, "llm-line-18") ||
		strings.Contains(collapsed, "llm-line-17") {
		t.Errorf("initial detail should contain only the last three captured lines:\n%s", collapsed)
	}
	if !strings.Contains(m.helpLine(), "v: expand previews") {
		t.Errorf("collapsed detail help should advertise expansion: %s", m.helpLine())
	}

	m = press(t, m, "v")
	if m.detail == nil || !m.detail.previewExpanded || m.detail.offset != 0 {
		t.Fatal("v inside a captured detail should expand it and reset to the top")
	}
	expanded := strings.Join(m.detail.lines, "\n")
	if !strings.Contains(expanded, "capture-line-16") || !strings.Contains(expanded, "capture-line-20") ||
		strings.Contains(expanded, "capture-line-15") || !strings.Contains(expanded, "llm-line-16") ||
		strings.Contains(expanded, "llm-line-15") {
		t.Errorf("expanded detail should contain the configured five-line tail:\n%s", expanded)
	}
	if !strings.Contains(m.helpLine(), "v: collapse previews") {
		t.Errorf("expanded detail help should advertise collapse: %s", m.helpLine())
	}
	m = press(t, m, "v")
	if m.detail == nil || m.detail.previewExpanded || m.detail.offset != 0 {
		t.Fatal("a second v should collapse the situations without closing the detail")
	}

	// Rules details load asynchronously but follow the same collapsed mode and
	// top-start invariant.
	ruleModel := testModel(t)
	ruleModel.height = 12
	upd, _ := ruleModel.Update(sigDetailMsg{row: frontend.SignatureRow{
		SignatureState: domain.SignatureState{Signature: "choice:tail-test"},
		PaneExcerpt:    strings.ReplaceAll(pane.String(), "capture-", "rule-"),
	}})
	ruleModel = upd.(Model)
	ruleLines := strings.Join(ruleModel.detail.lines, "\n")
	if ruleModel.detail.offset != 0 || !strings.Contains(ruleLines, "rule-line-20") ||
		strings.Contains(ruleLines, "rule-line-17") {
		t.Errorf("Rules detail must start at top with a three-line Original situation preview:\n%s", ruleLines)
	}
}

func TestWrapText(t *testing.T) {
	got := wrapText("abcdefgh\nij", 3)
	want := []string{"abc", "def", "gh", "ij"}
	if len(got) != len(want) {
		t.Fatalf("wrapText = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("wrapText = %q, want %q", got, want)
		}
	}
	// Raw subprocess output: ANSI styling, carriage-return progress lines,
	// and tabs must not leak into the pane.
	got = wrapText("\x1b[31mred\x1b[0m\rdone\tok", 80)
	if len(got) != 2 || got[0] != "red" || got[1] != "done    ok" {
		t.Errorf("wrapText should sanitize control sequences, got %q", got)
	}
	// Charset designators and stray C0 controls must not reach the screen.
	if got := wrapText("\x1b(Bhello\x08!", 80); len(got) != 1 || got[0] != "hello!" {
		t.Errorf("wrapText should strip charset designators and C0 controls, got %q", got)
	}
	// Wide runes wrap by display cells, not rune count: four 2-cell runes
	// at width 4 give two lines of two runes each.
	if got := wrapText("你好世界", 4); len(got) != 2 || got[0] != "你好" || got[1] != "世界" {
		t.Errorf("wrapText should wrap by display width, got %q", got)
	}
	// A degenerate width must not loop forever or panic.
	if got := wrapText("abc", 0); len(got) != 3 {
		t.Errorf("wrapText width guard failed: %q", got)
	}
}

// appModel is a Model wired to a real store-backed App for action tests.
func appModel(t *testing.T) (Model, *frontend.App, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	app := &frontend.App{Store: st, ConfigPath: seedLocalFSConfigIn(t, dir), Author: "operator"}
	ctx := context.Background()
	now := time.Now()
	st.UpsertSignature(ctx, domain.SignatureState{
		Signature: "approval:deadbeef00112233", SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow,
		ConsecutiveConfirmations: 2, CachedConfidence: 0.66, UpdatedAt: now,
	})
	st.RecordDecision(ctx, domain.DecisionRecord{Signature: "approval:deadbeef00112233",
		SituationType: domain.SituationApproval, AgentType: "claude",
		ChosenAction: "1", Source: domain.SourceOperator, CreatedAt: now})
	st.AppendAudit(ctx, domain.AuditRecord{Signature: "approval:deadbeef00112233",
		Trigger: "apply?", SituationType: domain.SituationApproval, Action: "escalated",
		Rationale: "shadow mode suggestion", Status: "escalated",
		PaneExcerpt: "Bash(kubectl apply -f svc.yaml)\nDo you want to proceed?", CreatedAt: now})
	st.SaveSignatureSnapshot(ctx, "approval:deadbeef00112233",
		"Bash(kubectl apply -f deploy.yaml)\nDo you want to proceed?", now)

	m := New(ctx, app)
	m.width, m.height = 100, 44
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabSignatures
	return m, app, st
}

func TestEscalationsAndAuditTabsRenderDashForUnscoredRows(t *testing.T) {
	// End-to-end through both tabs' renderers. The fixture deliberately fills
	// every OTHER column that can emit a dash (agent type, LLM score, and a
	// matched rule), so the dash following "shadow" can only be CONF — a bare
	// Contains(view, "-") would pass on orDash'd columns, llmConfShort, or even
	// the audit timestamp's own hyphens, and would keep passing if CONF
	// regressed to "" or "0.0".
	score := 85
	sig := "idle:known"
	at := time.Date(2026, 7, 9, 11, 0, 0, 0, time.UTC)
	m := Model{width: 140, height: 30}
	upd, _ := m.Update(refreshMsg{
		status: frontend.Status{AgentNames: map[string]string{"w6:p1": "brave-otter"}},
		escalations: []domain.AuditRecord{
			{ID: 51, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationIdle,
				Status: "escalated", Confidence: 0, LLMConfidence: &score,
				Rationale: "unscored", Signature: sig, CreatedAt: at},
			{ID: 52, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationIdle,
				Status: "escalated", Confidence: 0.45, LLMConfidence: &score,
				Rationale: "measured", Signature: sig, CreatedAt: at},
		},
		audit: []domain.AuditRecord{
			{ID: 53, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationIdle,
				Status: "escalated", Confidence: 0, LLMConfidence: &score, Action: "esc",
				Rationale: "unscored", Signature: sig, CreatedAt: at},
			{ID: 54, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationIdle,
				Status: "escalated", Confidence: 0.45, LLMConfidence: &score, Action: "esc",
				Rationale: "measured", Signature: sig, CreatedAt: at},
		},
		signatures: []frontend.SignatureRow{
			{SignatureState: domain.SignatureState{
				Signature: sig, SituationType: domain.SituationIdle,
				Mode: domain.ModeShadow, UpdatedAt: at},
				Confidence: 0.45, TopAction: "1", Decisions: 2},
		},
		cfg: config.Default(),
	})
	m = upd.(Model)

	// Escalations: CONF is the field between the RULE marker and the rationale.
	m.tab = tabEscalations
	esc := m.View()
	assertLineOrder(t, esc, "#51", "#51", "idle", "claude", "brave-otter", "85", "shadow", "-", "unscored")
	assertLineOrder(t, esc, "#52", "#52", "idle", "claude", "brave-otter", "85", "shadow", "0.45", "measured")
	if strings.Contains(esc, "0.00") {
		t.Errorf("an unscored escalation must never render CONF as 0.00:\n%s", esc)
	}

	// Audit: CONF sits between the RULE marker and STATUS.
	m.tab = tabAudit
	audit := m.View()
	assertLineOrder(t, audit, "#53", "#53", "idle", "claude", "brave-otter", "85", "shadow", "-", "escalated")
	assertLineOrder(t, audit, "#54", "#54", "idle", "claude", "brave-otter", "85", "shadow", "0.45", "escalated")
	if strings.Contains(audit, "0.00") {
		t.Errorf("an unscored audit row must never render CONF as 0.00:\n%s", audit)
	}
}

func TestSignaturesTabRendersRows(t *testing.T) {
	m := testModel(t)
	m.tab = tabSignatures
	view := m.View()
	// CR-032: the Rules list renders the FULL signature id, not shortSig.
	for _, want := range []string{"SIGNATURE", "LAST", "TYPE", "CONF", "MODE", "CONFIRM", "TOP ACTION",
		"choice:ffff0000eeee1111", "approval:1234abcd5678efab", "autonomous", "shadow", "5/5", "3/5", "0.93"} {
		if !strings.Contains(view, want) {
			t.Errorf("signatures tab missing %q:\n%s", want, view)
		}
	}
	if !strings.Contains(m.helpLine(), "x: delete") {
		t.Errorf("help line should document signature keys: %s", m.helpLine())
	}

	// Empty state.
	var empty Model
	empty.tab = tabSignatures
	if !strings.Contains(empty.View(), "no learned signatures yet") {
		t.Error("empty state missing")
	}
}

func TestSignaturesModeFilterCycles(t *testing.T) {
	m := testModel(t)
	m.tab = tabSignatures
	m = press(t, m, "f") // all → shadow
	if m.sigMode != domain.ModeShadow || len(m.visibleSignatures()) != 1 ||
		m.visibleSignatures()[0].Mode != domain.ModeShadow {
		t.Fatalf("first f should filter to shadow, got %q %d", m.sigMode, len(m.visibleSignatures()))
	}
	view := m.View()
	if strings.Contains(view, "autonomous") && !strings.Contains(view, "filter: mode=shadow") {
		t.Errorf("shadow filter not applied:\n%s", view)
	}
	m = press(t, m, "f") // shadow → autonomous
	if m.sigMode != domain.ModeAutonomous || len(m.visibleSignatures()) != 1 {
		t.Fatalf("second f should filter to autonomous")
	}
	m = press(t, m, "f") // autonomous → all
	if m.sigMode != "" || len(m.visibleSignatures()) != 2 {
		t.Fatalf("third f should clear the filter")
	}
}

func TestSignatureDetailOverlay(t *testing.T) {
	m, _, _ := appModel(t)
	// enter (or v) triggers an async load; run the returned command and
	// feed its message back, as Bubble Tea's runtime would.
	upd, cmd := m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	if cmd == nil {
		t.Fatal("enter on a signature row should load the detail")
	}
	upd, _ = m.Update(cmd())
	m = upd.(Model)
	if m.detail == nil {
		t.Fatal("sigDetailMsg should open the detail overlay")
	}
	view := m.View()
	for _, want := range []string{"approval:deadbeef00112233", "Streak", "Original situation",
		"kubectl apply -f deploy.yaml", "Recent decisions", "shadow mode suggestion"} {
		if !strings.Contains(view, want) {
			t.Errorf("signature detail missing %q:\n%s", want, view)
		}
	}
	m = press(t, m, "esc")
	if m.detail != nil {
		t.Error("esc should close the signature detail")
	}
}

func TestSignatureDeletePromptFlow(t *testing.T) {
	m, _, st := appModel(t)
	ctx := context.Background()

	// x opens the type-yes prompt.
	m = press(t, m, "x")
	if m.prompt == nil || !strings.Contains(m.prompt.label, "type 'yes' to delete approval:deadbee…") {
		t.Fatalf("x should open the delete prompt, got %+v", m.prompt)
	}
	// Any other input aborts.
	m = press(t, m, "n", "o")
	upd, cmd := m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	if msg, ok := cmd().(actionResultMsg); !ok || msg.message != "delete aborted" {
		t.Fatalf("non-yes input must abort, got %+v", msg)
	}
	if sig, _ := st.GetSignature(ctx, "approval:deadbeef00112233"); sig == nil {
		t.Fatal("aborted delete must not remove the signature")
	}

	// Typing yes deletes signature + decisions, keeps audit rows.
	m = press(t, m, "x", "y", "e", "s")
	upd, cmd = m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	msg, ok := cmd().(actionResultMsg)
	if !ok || msg.err != nil || !strings.Contains(msg.message, "deleted approval:deadbee…") {
		t.Fatalf("yes should delete, got %+v", msg)
	}
	if sig, _ := st.GetSignature(ctx, "approval:deadbeef00112233"); sig != nil {
		t.Error("signature should be deleted")
	}
	if recs, _ := st.DecisionsForSignature(ctx, "approval:deadbeef00112233", 10); len(recs) != 0 {
		t.Error("decisions should be deleted")
	}
	if log, _ := st.AuditLog(ctx, 10); len(log) != 1 {
		t.Error("audit rows must be kept")
	}
}

func TestSignatureResetPromptFlow(t *testing.T) {
	m, _, st := appModel(t)
	ctx := context.Background()

	// 0 opens the type-yes reset prompt.
	m = press(t, m, "0")
	if m.prompt == nil || !strings.Contains(m.prompt.label, "type 'yes' to reset approval:deadbee…") {
		t.Fatalf("0 should open the reset prompt, got %+v", m.prompt)
	}
	// Any other input aborts, leaving the signature untouched.
	m = press(t, m, "n", "o")
	upd, cmd := m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	if msg, ok := cmd().(actionResultMsg); !ok || msg.message != "reset aborted" {
		t.Fatalf("non-yes input must abort, got %+v", msg)
	}
	if sig, _ := st.GetSignature(ctx, "approval:deadbeef00112233"); sig.ConsecutiveConfirmations != 2 {
		t.Fatal("aborted reset must not change the streak")
	}

	// Typing yes resets to shadow with a zero streak; decision history kept.
	m = press(t, m, "0", "y", "e", "s")
	upd, cmd = m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	msg, ok := cmd().(actionResultMsg)
	if !ok || msg.err != nil || !strings.Contains(msg.message, "reset approval:deadbee…") {
		t.Fatalf("yes should reset, got %+v", msg)
	}
	sig, _ := st.GetSignature(ctx, "approval:deadbeef00112233")
	if sig == nil || sig.Mode != domain.ModeShadow || sig.ConsecutiveConfirmations != 0 || sig.CachedConfidence != 1.0 {
		t.Errorf("reset must return the signature to a fresh shadow rule (streak 0, confidence 1.0): %+v", sig)
	}
	if recs, _ := st.DecisionsForSignature(ctx, "approval:deadbeef00112233", 10); len(recs) != 1 {
		t.Error("reset must keep decision history")
	}
}

func TestConfigTabKeepsEditing(t *testing.T) {
	m := testModel(t)
	m.tab = tabConfig
	if len(m.items) == 0 {
		t.Fatal("config items should be built from cfg")
	}
	// Select the row by KEY rather than assuming it is row 0: which field leads
	// the Config tab is a display decision that moves (full self-prompting is
	// pinned there now), and this test is about the edit prompt, not the order.
	// TestConfigTabShowsFullSelfPromptingFirst owns the ordering.
	const key = "confidence_thresholds.minimum"
	m.cursors[tabConfig] = itemIndex(t, m, func(it ruleItem) bool { return it.key == key })
	m = press(t, m, "enter")
	if m.prompt == nil || !strings.Contains(m.prompt.label, "set "+key) {
		t.Fatalf("enter on Config tab should edit the selected field, got %+v", m.prompt)
	}
	if !strings.Contains(testModel(t).View(), "Config") {
		t.Error("Config tab name missing from the tab bar")
	}
}

func TestEscalationsRowWidensWithTerminal(t *testing.T) {
	// The escalation row must use the terminal width, not the old fixed
	// 60-char rationale cap, so a wide monitor shows more text.
	m := testModel(t) // width 100
	m.tab = tabEscalations
	narrow := m.View()

	wide, _ := m.Update(tea.WindowSizeMsg{Width: 200, Height: 30})
	wm := wide.(Model)
	wm.tab = tabEscalations
	wideView := wm.View()

	// Measure the escalation DATA rows (lines behind the mark cell starting
	// with "#"), not the whole View: the static help/header chrome does not
	// scale with terminal width and would mask the row growth this asserts.
	widestRow := func(v string) int {
		max := 0
		for _, ln := range strings.Split(v, "\n") {
			if !strings.HasPrefix(strings.TrimLeft(ln, " ✓"), "#") {
				continue
			}
			if n := len([]rune(ln)); n > max {
				max = n
			}
		}
		return max
	}
	if widestRow(wideView) <= widestRow(narrow) {
		t.Errorf("wide terminal (%d) should render longer rows than narrow (%d)",
			widestRow(wideView), widestRow(narrow))
	}
}

func TestMaxContentWidthCapsRows(t *testing.T) {
	// [tui] max_content_width caps the row width even on a wide terminal.
	m := testModel(t)
	upd, _ := m.Update(tea.WindowSizeMsg{Width: 300, Height: 30})
	m = upd.(Model)
	m.data.cfg.TUI.MaxContentWidth = 90
	m.tab = tabEscalations
	v := m.View()
	rows := 0
	for _, ln := range strings.Split(v, "\n") {
		// Data rows start with "#", behind the Escalations tab's mark cell.
		if !strings.HasPrefix(strings.TrimLeft(ln, " ✓"), "#") {
			continue // not the static help/header lines
		}
		rows++
		if n := len([]rune(ln)); n > 100 { // 90 cap + small prefix slack
			t.Errorf("row exceeds the configured cap: %d cells: %q", n, ln)
		}
	}
	if rows == 0 {
		t.Fatalf("no data rows matched — filter broken?\n%s", v)
	}
}

// captureHerdr records inputs delivered to the agent pane.
// captureHerdr records deliveries and reports the agents it is given. agents
// stays nil by default — a herdr that answers "no agents are running", which
// is what most Tasks-tab tests want; the send path needs a live one, so those
// harnesses populate it.
type captureHerdr struct {
	mu     sync.Mutex
	sent   []string
	agents []domain.AgentTransition
}

func (c *captureHerdr) Send(_ context.Context, _, input string) error {
	c.record(input)
	return nil
}

// record notes a reply that reached the agent. The TUI no longer delivers
// anything itself, so the stand-in drain reports the DAEMON's send here — see
// startStandInDrain.
func (c *captureHerdr) record(input string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, input)
}

func (c *captureHerdr) delivered() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.sent...)
}
func (c *captureHerdr) ReadPane(context.Context, string, int) (string, error) { return "", nil }
func (c *captureHerdr) ListAgents(context.Context) ([]domain.AgentTransition, error) {
	return c.agents, nil
}

func TestEscalationDetailEnterConfirmsAndCloses(t *testing.T) {
	// v opens the escalation detail; enter there must confirm+send and return
	// to the list (detail closed), not merely close the overlay.
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := &captureHerdr{}
	app := &frontend.App{Store: st, Herdr: h, ConfigPath: seedLocalFSConfigIn(t, dir), Author: "op"}
	makeDaemonLive(t, app, dir)
	startStandInDrain(t, st, h.record)
	ctx := context.Background()
	st.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "w1:p1", SituationType: domain.SituationApproval, Trigger: "apply?",
		Action: "escalated", Status: "escalated", Suggestion: "respond: Yes",
		CreatedAt: time.Now(),
	})

	m := New(ctx, app)
	m.width, m.height = 100, 30
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabEscalations
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v on Escalations should open the detail view")
	}

	upd, cmd := m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	if m.detail != nil {
		t.Error("enter in the escalation detail should close it and return to the list")
	}
	if cmd == nil {
		t.Fatal("enter should issue the confirm+send command")
	}
	res, ok := cmd().(actionResultMsg)
	if !ok || res.err != nil {
		t.Fatalf("confirm+send should succeed, got %+v (ok=%v)", res, ok)
	}
	if got := h.delivered(); len(got) != 1 || got[0] != "Yes" {
		t.Errorf("expected the suggestion delivered to the agent, got %v", h.sent)
	}
}

func TestAuditDetailEnterOnlyCloses(t *testing.T) {
	// The send-on-enter shortcut is Escalations-only; the Audit detail's
	// enter must still just close the overlay (no send).
	m := testModel(t)
	m.tab = tabAudit
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v on Audit should open the detail view")
	}
	upd, cmd := m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	if m.detail != nil {
		t.Error("enter should close the audit detail")
	}
	if cmd != nil {
		t.Error("audit detail enter must not trigger a send command")
	}
}

func TestEscalationDetailEnterConfirmsSnapshotNotClampedCursor(t *testing.T) {
	// Safety: if a background refresh shrinks the escalations list and clamps
	// the cursor while the detail overlay is open, enter must confirm the
	// record ON SCREEN (snapshotted at open), never whatever the cursor now
	// points at.
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := &captureHerdr{}
	app := &frontend.App{Store: st, Herdr: h, ConfigPath: seedLocalFSConfigIn(t, dir), Author: "op"}
	makeDaemonLive(t, app, dir)
	startStandInDrain(t, st, h.record)
	ctx := context.Background()
	idA, _ := st.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "w1:pA", SituationType: domain.SituationApproval, Trigger: "a",
		Action: "escalated", Status: "escalated", Suggestion: "respond: Apple", CreatedAt: time.Now(),
	})
	idB, _ := st.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "w1:pB", SituationType: domain.SituationApproval, Trigger: "b",
		Action: "escalated", Status: "escalated", Suggestion: "respond: Banana", CreatedAt: time.Now().Add(time.Second),
	})

	m := New(ctx, app)
	m.width, m.height = 100, 30
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabEscalations

	// Point the cursor at escalation B and open its detail.
	for i := range m.data.escalations {
		if m.data.escalations[i].ID == idB {
			m.cursors[m.tab] = i
		}
	}
	m = press(t, m, "v")
	if m.detail == nil || m.detail.confirmID != idB {
		t.Fatalf("detail should snapshot escalation B (id %d), got confirmID=%d", idB, m.detail.confirmID)
	}

	// Background: B gets resolved elsewhere; a refresh shrinks the list and
	// clamps the cursor onto A.
	st.UpdateAuditStatus(ctx, idB, "resolved")
	upd, _ = m.Update(refreshData(ctx, app))
	m = upd.(Model)
	if len(m.data.escalations) != 1 || m.data.escalations[0].ID != idA {
		t.Fatalf("expected only escalation A pending after resolve, got %+v", m.data.escalations)
	}

	// Enter must act on B (the displayed snapshot), not A (the clamped cursor).
	//
	// B was resolved out from under the operator a moment ago, so the confirm
	// is REFUSED — a closed escalation is no longer answerable, and delivering
	// anyway would type a reply for a question nobody is asking and then
	// overwrite whoever closed it. The refusal is what proves the targeting:
	// it names B. Had the clamped cursor won, A is still open and the confirm
	// would have succeeded.
	upd, cmd := m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	if cmd == nil {
		t.Fatal("enter should issue a confirm command")
	}
	res, ok := cmd().(actionResultMsg)
	if !ok {
		t.Fatalf("expected an action result, got %+v", res)
	}
	if res.err == nil {
		t.Fatalf("enter acted on the clamped cursor (A, still open) instead of the displayed snapshot B: %+v", res)
	}
	if !strings.Contains(res.err.Error(), fmt.Sprintf("%d", idB)) {
		t.Errorf("refusal should name the displayed escalation %d, got %v", idB, res.err)
	}
	if got := h.delivered(); len(got) != 0 {
		t.Errorf("nothing may be delivered for a closed escalation, got %v", got)
	}
	_ = idA
}

// escalationsModel builds an app-backed model on the Escalations tab with
// two pending escalations. The list orders newest-first BY ID, so the
// 7-hour-old row (appended second) is the cursor row; appModel's fresh row
// (created now) sits below it. Returns (model, app, store, oldID, freshID).
func escalationsModel(t *testing.T) (Model, *frontend.App, *store.Store, int64, int64) {
	t.Helper()
	m, app, st := appModel(t) // seeds one escalation, created now
	ctx := context.Background()
	oldID, err := st.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "w1:p2", SituationType: domain.SituationChoice, Trigger: "pick one",
		Action: "escalated", Status: "escalated", CreatedAt: time.Now().Add(-7 * time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabEscalations
	m.cursors[m.tab] = 0
	esc := m.data.escalations
	if len(esc) != 2 || esc[0].ID != oldID {
		t.Fatalf("expected the old escalation #%d on top of 2 pending, got %+v", oldID, esc)
	}
	return m, app, st, oldID, esc[1].ID
}

func TestEscalationMarkToggleAndRender(t *testing.T) {
	m, _, _, oldID, freshID := escalationsModel(t)

	// Space marks the cursor row (the old escalation on top) and advances.
	m = press(t, m, " ")
	if !m.marked[oldID] || m.cursors[m.tab] != 1 {
		t.Fatalf("space should mark #%d and advance, got marked=%v cursor=%d", oldID, m.marked, m.cursors[m.tab])
	}
	if !strings.Contains(m.View(), "✓") {
		t.Errorf("marked row should render the ✓ marker:\n%s", m.View())
	}
	if !strings.Contains(m.helpLine(), "space: mark") || !strings.Contains(m.helpLine(), "x: delete") ||
		!strings.Contains(m.helpLine(), "X: prune old") {
		t.Errorf("help line should document mark/delete/prune: %s", m.helpLine())
	}

	// Space again marks the second row; moving back and pressing space unmarks.
	m = press(t, m, " ")
	if !m.marked[freshID] {
		t.Fatalf("second space should mark #%d, got %v", freshID, m.marked)
	}
	m.cursors[m.tab] = 0
	m = press(t, m, " ")
	if m.marked[oldID] || !m.marked[freshID] {
		t.Errorf("space on a marked row should unmark it, got %v", m.marked)
	}

	// A refresh that drops a marked escalation prunes its mark.
	refreshed := m.data
	refreshed.escalations = refreshed.escalations[:1] // fresh row resolved elsewhere
	upd, _ := m.Update(refreshed)
	m = upd.(Model)
	if len(m.marked) != 0 {
		t.Errorf("marks for gone escalations must be pruned, got %v", m.marked)
	}
}

func TestEscalationDeleteImmediate(t *testing.T) {
	m, _, st, oldID, freshID := escalationsModel(t)
	ctx := context.Background()

	// x with nothing marked deletes the cursor row right away — dismissing
	// an escalation is safe, so no confirmation prompt opens.
	upd, cmd := m.Update(pressKeyMsg("x"))
	m = upd.(Model)
	if m.prompt != nil {
		t.Fatalf("x must not open a confirmation prompt, got %+v", m.prompt)
	}
	if cmd == nil {
		t.Fatal("x should return the dismiss command")
	}
	msg, ok := cmd().(actionResultMsg)
	if !ok || msg.err != nil || !strings.Contains(msg.message, fmt.Sprintf("escalation #%d", oldID)) {
		t.Fatalf("x should delete the cursor row immediately, got %+v", msg)
	}
	if rec, _ := st.GetAudit(ctx, oldID); rec == nil || rec.Status != "dismissed" {
		t.Fatalf("audit #%d must be kept as dismissed, got %+v", oldID, rec)
	}
	if esc, _ := st.PendingEscalations(ctx); len(esc) != 1 || esc[0].ID != freshID {
		t.Fatalf("only #%d should remain pending, got %+v", freshID, esc)
	}
}

func TestEscalationBatchDeleteImmediate(t *testing.T) {
	m, _, st, oldID, freshID := escalationsModel(t)
	ctx := context.Background()

	// Mark both rows; x deletes the batch right away — no prompt.
	m = press(t, m, " ", " ")
	upd, cmd := m.Update(pressKeyMsg("x"))
	m = upd.(Model)
	if m.prompt != nil {
		t.Fatalf("batch delete must not open a confirmation prompt, got %+v", m.prompt)
	}
	msg, ok := cmd().(actionResultMsg)
	if !ok || msg.err != nil || !strings.Contains(msg.message, "deleted 2 escalations") {
		t.Fatalf("marked delete should run immediately, got %+v", msg)
	}
	if esc, _ := st.PendingEscalations(ctx); len(esc) != 0 {
		t.Errorf("queue should be empty, got %+v", esc)
	}
	for _, id := range []int64{oldID, freshID} {
		if rec, _ := st.GetAudit(ctx, id); rec == nil || rec.Status != "dismissed" {
			t.Errorf("audit #%d must be kept as dismissed, got %+v", id, rec)
		}
	}
}

func TestAuditTabDeleteRefused(t *testing.T) {
	m, _, st, oldID, _ := escalationsModel(t)
	ctx := context.Background()

	// Move to the Audit tab and press x: nothing may change — the audit
	// log is append-only.
	for m.tab != tabAudit {
		m = press(t, m, "tab")
	}
	m.cursors[m.tab] = 0
	upd, cmd := m.Update(pressKeyMsg("x"))
	m = upd.(Model)
	if cmd != nil {
		t.Fatal("x on the audit tab must not run any mutation")
	}
	if !strings.Contains(m.message, "append-only") {
		t.Errorf("x on the audit tab should explain the log is append-only, got %q", m.message)
	}
	if rec, _ := st.GetAudit(ctx, oldID); rec == nil || rec.Status != "escalated" {
		t.Errorf("audit #%d must be untouched, got %+v", oldID, rec)
	}
}

// TestEscalationPruneNamesItsFleetScope: the prune spans every node the way
// this tab's list does, so on a shared store one keypress can go from retiring
// a dozen rows to retiring hundreds. The prompt and the result say so.
func TestEscalationPruneNamesItsFleetScope(t *testing.T) {
	m, _, _, _, _ := escalationsModel(t)
	m.data.status.Nodes = []domain.NodeInfo{{ID: "aaaaaaaaaaaaaaaa"}, {ID: "bbbbbbbbbbbbbbbb"}}

	m = press(t, m, "X")
	if m.prompt == nil || !strings.Contains(m.prompt.label, "across 2 nodes") {
		t.Fatalf("fleet prune prompt = %+v, want the scope named", m.prompt)
	}
	upd, cmd := m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	msg, ok := cmd().(actionResultMsg)
	if !ok || msg.err != nil || !strings.Contains(msg.message, "across 2 nodes") {
		t.Fatalf("result = %+v, want the scope named there too", msg)
	}
}

func TestEscalationPrunePromptFlow(t *testing.T) {
	m, _, st, oldID, freshID := escalationsModel(t)
	ctx := context.Background()

	// X opens the prune prompt pre-filled with the default age.
	m = press(t, m, "X")
	if m.prompt == nil || m.prompt.input != "360" {
		t.Fatalf("X should open the prune prompt pre-filled with 360, got %+v", m.prompt)
	}
	// On a single-node install the label says nothing about scope.
	if strings.Contains(m.prompt.label, "across") {
		t.Errorf("single-node prune prompt = %q, want no fleet scope", m.prompt.label)
	}
	// Enter with the default prunes only the 7h-old escalation.
	upd, cmd := m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	msg, ok := cmd().(actionResultMsg)
	if !ok || msg.err != nil || !strings.Contains(msg.message, "pruned 1 escalation(s) older than 360 minute(s)") {
		t.Fatalf("default prune should dismiss the old escalation, got %+v", msg)
	}
	if rec, _ := st.GetAudit(ctx, oldID); rec.Status != "dismissed" {
		t.Errorf("old escalation must be dismissed, got %q", rec.Status)
	}
	if rec, _ := st.GetAudit(ctx, freshID); rec.Status != "escalated" {
		t.Errorf("fresh escalation must stay pending, got %q", rec.Status)
	}

	// The pre-filled age is editable; garbage input errors instead of pruning.
	m = press(t, m, "X")
	for range "360" {
		upd, _ := m.Update(tea.KeyMsg{Type: tea.KeyBackspace})
		m = upd.(Model)
	}
	m = press(t, m, "a", "b")
	upd, cmd = m.Update(pressKeyMsg("enter"))
	m = upd.(Model)
	if msg, ok := cmd().(actionResultMsg); !ok || msg.err == nil {
		t.Fatalf("a non-numeric age must error, got %+v", msg)
	}
	if rec, _ := st.GetAudit(ctx, freshID); rec.Status != "escalated" {
		t.Errorf("failed prune must not touch pending escalations, got %q", rec.Status)
	}

	// esc cancels without pruning.
	m = press(t, m, "X", "esc")
	if m.prompt != nil || m.message != "cancelled" {
		t.Errorf("esc should cancel the prune prompt, got prompt=%v message=%q", m.prompt != nil, m.message)
	}
}

func TestEscalationShowsMatchedRule(t *testing.T) {
	// The escalation shares its signature with a learned rule: the detail
	// view names that exact rule (mode, streak, confidence, top action) and
	// the list row carries the compact marker.
	m := testModel(t)
	m.tab = tabEscalations

	list := m.View()
	if !strings.Contains(list, "RULE") || !strings.Contains(list, "shadow") {
		t.Errorf("escalation list should mark the matched rule mode:\n%s", list)
	}

	m.height = 40
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v should open the escalation detail")
	}
	view := m.View()
	want := `shadow — 3/5 confirmations, confidence 0.71, top action "1" over 4 decision(s)`
	if !strings.Contains(view, "Matched rule") || !strings.Contains(view, want) {
		t.Errorf("escalation detail should describe the matched rule %q:\n%s", want, view)
	}
	// The detail also explains HOW it matched, naming the governing knob.
	if !strings.Contains(view, "Matched via") ||
		!strings.Contains(view, "matched by `similarity_threshold` (cosine 0.93)") {
		t.Errorf("escalation detail should explain the match method:\n%s", view)
	}
	if !strings.Contains(view, "Agent type") {
		t.Errorf("escalation detail should show the agent type:\n%s", view)
	}
}

func TestEscalationWithoutRuleShowsNoneYet(t *testing.T) {
	m := testModel(t)
	m.tab = tabAudit // the audit fixture's signature matches no rule
	m.height = 40
	m = press(t, m, "v")
	view := m.View()
	if !strings.Contains(view, "none yet — learned when the operator confirms or resolves this") {
		t.Errorf("unmatched signature should render the none-yet hint:\n%s", view)
	}
	// And its list row shows the dash marker in the RULE column.
	m2 := testModel(t)
	m2.tab = tabAudit
	list := m2.View()
	var fields []string
	for _, line := range strings.Split(list, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#7") {
			fields = strings.Fields(line)
			break
		}
	}
	if !strings.Contains(list, "RULE") || len(fields) < 8 || fields[7] != "-" {
		t.Errorf("audit list should dash-mark rows without a rule:\n%s", list)
	}
}

func TestEscalationShowsEmbeddingFailureWithoutRule(t *testing.T) {
	// The embed-failure indicator is NOT rule-gated: it must show even when
	// nothing matched (a paraphrase that should have matched but embedding was
	// down). Signature "error:nomatch0000" has no learned rule.
	m := Model{width: 100, height: 40}
	upd, _ := m.Update(refreshMsg{
		escalations: []domain.AuditRecord{
			{ID: 9, AgentID: "w6:p1", AgentType: "claude", SituationType: domain.SituationError,
				Status: "escalated", Trigger: "boom", Rationale: "fresh",
				Signature:  "error:nomatch0000",
				EmbedError: "embedder degraded after 3 consecutive failures",
				CreatedAt:  time.Date(2026, 7, 9, 11, 0, 0, 0, time.UTC)},
		},
		cfg: func() config.Config { c := config.Default(); c.Learning.GraduationN = 5; return c }(),
	})
	m = upd.(Model)
	m.tab = tabEscalations
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v should open the escalation detail")
	}
	view := m.View()
	if !strings.Contains(view, "none yet") {
		t.Errorf("no rule should render the none-yet hint:\n%s", view)
	}
	if !strings.Contains(view, "Embedding") ||
		!strings.Contains(view, "failed: embedder degraded after 3 consecutive failures") {
		t.Errorf("embed failure must show even without a matched rule:\n%s", view)
	}
}

func TestEscalationDetailShowsCurrentAndOriginalSituation(t *testing.T) {
	// The Escalations detail view shows the pane content THIS entry was
	// classified from (Current situation) and, below it, the matched
	// rule's first-seen snapshot (Original situation) — which is shared
	// by every entry resolving to that rule.
	m, _, _ := appModel(t)
	m.tab = tabEscalations
	m.cursors[m.tab] = 0
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v should open the escalation detail")
	}
	view := m.View()
	for _, want := range []string{"Current situation", "svc.yaml", "Original situation", "deploy.yaml"} {
		if !strings.Contains(view, want) {
			t.Errorf("escalation detail missing %q:\n%s", want, view)
		}
	}
	if strings.Index(view, "Current situation") > strings.Index(view, "Original situation") {
		t.Error("Current situation must render above Original situation")
	}
}

func TestEscalationDetailCurrentOnlyWithoutRule(t *testing.T) {
	// An entry with a captured excerpt but no signature (no rule to show
	// provenance for) renders only the Current situation block.
	m, app, st := appModel(t)
	ctx := context.Background()
	if _, err := st.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "w6:p1", SituationType: domain.SituationApproval, Trigger: "agent-status: blocked",
		Action: "escalated", Status: "escalated",
		PaneExcerpt: "overwrite scratch.txt? (y/n)", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabEscalations
	m.cursors[m.tab] = 0 // newest first
	m = press(t, m, "v")
	view := m.View()
	if !strings.Contains(view, "Current situation") || !strings.Contains(view, "scratch.txt") {
		t.Errorf("detail must show the per-entry excerpt:\n%s", view)
	}
	if strings.Contains(view, "Original situation") {
		t.Errorf("no signature: the rule-provenance block must be absent:\n%s", view)
	}
}

func TestEscalationDetailSnapshotFallback(t *testing.T) {
	// No snapshot stored yet: the detail shows the not-captured fallback
	// instead of an empty block.
	m := testModel(t)
	m.height = 44
	m.tab = tabEscalations
	m = press(t, m, "v")
	if !strings.Contains(m.View(), "not captured yet") {
		t.Errorf("missing snapshot should render the fallback line:\n%s", m.View())
	}
}

// driftModel builds a model whose refresh carries an embedding-drift report.
func driftModel(t *testing.T, drift frontend.EmbeddingDrift) Model {
	t.Helper()
	m := Model{width: 100, height: 30}
	upd, _ := m.Update(refreshMsg{status: frontend.Status{Drift: drift}})
	return upd.(Model)
}

func TestDriftBannerRenders(t *testing.T) {
	m := driftModel(t, frontend.EmbeddingDrift{
		Detected: true, ModelID: "new-model.gguf", Stale: 3, Total: 5,
	})
	view := m.View()
	if !strings.Contains(view, "embedding model changed") ||
		!strings.Contains(view, "3 of 5 rules need re-compute") ||
		!strings.Contains(view, "hap signatures reembed") {
		t.Errorf("drift banner missing or incomplete:\n%s", view)
	}
	if !strings.Contains(m.helpLine(), "R: re-embed") {
		t.Errorf("help line should advertise R while drifted, got %q", m.helpLine())
	}

	// The banner stays out of the way while the model file is missing (a
	// re-embed cannot run yet) and when there is no drift.
	missing := driftModel(t, frontend.EmbeddingDrift{
		Detected: true, ModelMissing: true, Stale: 3, Total: 5,
	})
	if strings.Contains(missing.View(), "embedding model changed") {
		t.Error("banner must be suppressed while the model file is missing")
	}
	clean := driftModel(t, frontend.EmbeddingDrift{})
	if strings.Contains(clean.View(), "embedding model changed") {
		t.Error("banner must be absent without drift")
	}
	if strings.Contains(clean.helpLine(), "R: re-embed") {
		t.Error("help line must not advertise R without drift")
	}
}

func TestReembedKey(t *testing.T) {
	// Without drift, R is a no-op with a hint.
	m := driftModel(t, frontend.EmbeddingDrift{})
	upd, cmd := m.Update(pressKeyMsg("R"))
	m = upd.(Model)
	if cmd != nil || !strings.Contains(m.message, "no embedding drift") {
		t.Errorf("driftless R should only hint, message=%q cmd=%v", m.message, cmd)
	}

	// Drift with a missing model file: R refuses with the CLI remedy
	// instead of a misleading "requested" toast.
	m = driftModel(t, frontend.EmbeddingDrift{Detected: true, ModelMissing: true, Stale: 1, Total: 1})
	upd, cmd = m.Update(pressKeyMsg("R"))
	m = upd.(Model)
	if cmd != nil || !strings.Contains(m.message, "embedding.model_path") {
		t.Errorf("missing-model R should refuse with the config remedy, message=%q cmd=%v", m.message, cmd)
	}

	// With drift but no daemon, the resulting action surfaces the CLI
	// remedy through the normal action-outcome path.
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	app := &frontend.App{
		Store:      st,
		ConfigPath: seedLocalFSConfigIn(t, dir),
		DaemonInfo: func() (bool, int, string) { return false, 0, "" },
	}
	m = driftModel(t, frontend.EmbeddingDrift{Detected: true, Stale: 1, Total: 1})
	m.app = app
	m.ctx = context.Background()
	upd, cmd = m.Update(pressKeyMsg("R"))
	m = upd.(Model)
	if cmd == nil {
		t.Fatal("drifted R must produce a command")
	}
	// A tea.Cmd is one-shot: invoke it exactly once and assert on the value.
	msg := cmd()
	res, ok := msg.(actionResultMsg)
	if !ok {
		t.Fatalf("command result = %T, want actionResultMsg", msg)
	}
	if res.err == nil || !strings.Contains(res.err.Error(), "hap signatures reembed") {
		t.Errorf("daemon-down R should surface the CLI remedy, got %v", res.err)
	}
}

// retryAppModel builds a Model backed by a real App/store holding one
// retryable ([llm_timeout]) escalation for agent w1:pA, positioned on the
// Escalations tab. Returns the model, the store, and the escalation id.
func retryAppModel(t *testing.T) (Model, *store.Store, *frontend.App, int64) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	app := &frontend.App{Store: st, Herdr: &captureHerdr{}, ConfigPath: seedLocalFSConfigIn(t, dir), Author: "op"}
	ctx := context.Background()
	id, err := st.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "w1:pA", SituationType: domain.SituationApproval, Trigger: "t",
		Action: "escalated", Rationale: "[llm_timeout] llm timeout after 2m0s without submit_decision",
		Status: "escalated", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	m := New(ctx, app)
	m.width, m.height = 100, 30
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabEscalations
	return m, st, app, id
}

// TestDetailViewRetriesFailedLearnFromUserRunOnAuditTab: a failed
// learn-from-correction run is a RESOLVED audit row, never an escalation — so
// it is reachable only from the Audit tab, and only `l` applies to it. The
// footer must advertise the key (an unadvertised recovery is no recovery), and
// the confirm/correct/dismiss bindings must stay off, since there is nothing
// pending to confirm.
func TestDetailViewRetriesFailedLearnFromUserRunOnAuditTab(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	app := &frontend.App{Store: st, Herdr: &captureHerdr{}, ConfigPath: seedLocalFSConfigIn(t, dir), Author: "op"}
	ctx := context.Background()
	id, err := st.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "w1:pA", AgentType: "claude", SituationType: domain.SituationApproval,
		Trigger: domain.TriggerLLMLearnFromUser, Action: domain.AuditActionLearnFailed,
		Rationale: "learn-from-user run failed: exit 2 — press `l` on this row's detail view to retry",
		LLMOutput: "stderr:\nunknown flag", Input: "No, deny it",
		Status: "resolved", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	m := New(ctx, app)
	m.width, m.height = 100, 30
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabAudit

	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v should open the audit detail")
	}
	if m.detail.retryID != id {
		t.Fatalf("a failed learn run must be retryable from the Audit tab, got retryID=%d want %d", m.detail.retryID, id)
	}
	if m.detail.confirmID != 0 {
		t.Errorf("an audit row is not confirmable; confirmID must stay 0, got %d", m.detail.confirmID)
	}
	if footer := m.helpLine(); !strings.Contains(footer, "l: retry LLM") {
		t.Errorf("the Audit detail footer must advertise retry, got %q", footer)
	}

	_, cmd := m.Update(pressKeyMsg("l"))
	if cmd == nil {
		t.Fatal("l on a failed learn run should issue the retry command")
	}
	res, ok := cmd().(actionResultMsg)
	if !ok || res.err != nil {
		t.Fatalf("retry should succeed, got %+v", res)
	}
	q, _ := st.UnprocessedLLMRetries(ctx)
	if len(q) != 1 || q[0].AuditID != id {
		t.Errorf("retry should queue for audit %d, got %+v", id, q)
	}
}

func TestRetryLLMListQueuesForFailedConsult(t *testing.T) {
	m, st, _, id := retryAppModel(t)
	ctx := context.Background()

	_, cmd := m.Update(pressKeyMsg("l"))
	if cmd == nil {
		t.Fatal("l on a retryable escalation should issue the retry command")
	}
	res, ok := cmd().(actionResultMsg)
	if !ok || res.err != nil {
		t.Fatalf("retry should succeed, got %+v", res)
	}
	q, _ := st.UnprocessedLLMRetries(ctx)
	if len(q) != 1 || q[0].AuditID != id {
		t.Errorf("retry should queue for audit %d, got %+v", id, q)
	}
}

func TestRetryLLMListGatedForNonFailure(t *testing.T) {
	// A non-LLM-failure escalation offers no retry: the key reports why and
	// queues nothing.
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	app := &frontend.App{Store: st, Herdr: &captureHerdr{}, ConfigPath: seedLocalFSConfigIn(t, dir), Author: "op"}
	ctx := context.Background()
	st.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "w1:pA", SituationType: domain.SituationApproval, Trigger: "t",
		Action: "escalated", Rationale: "[shadow_mode]", Status: "escalated", CreatedAt: time.Now(),
	})
	m := New(ctx, app)
	m.width, m.height = 100, 30
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabEscalations

	upd, cmd := m.Update(pressKeyMsg("l"))
	m = upd.(Model)
	if cmd != nil {
		t.Error("l on a non-retryable escalation should not issue a command")
	}
	if !strings.Contains(m.message, "failed or timed-out") {
		t.Errorf("expected an ineligibility hint, got %q", m.message)
	}
	if q, _ := st.UnprocessedLLMRetries(ctx); len(q) != 0 {
		t.Errorf("a gated retry must queue nothing, got %+v", q)
	}
}

func TestRetryLLMListGatedWhileConsultPending(t *testing.T) {
	// A retryable escalation whose agent still has a consult in flight is
	// disabled: the pending lookup folded into refresh suppresses the key.
	m, st, app, _ := retryAppModel(t)
	ctx := context.Background()
	if _, err := st.StageLLMRequest(ctx, domain.LLMRequest{
		RequestID: "req-w1:pA-1", Signature: "sig", SituationType: domain.SituationApproval,
		AgentType: "claude", AgentID: "w1:pA", ContextJSON: "{}", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	// Re-refresh so pendingConsult reflects the in-flight consult.
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabEscalations

	upd, cmd := m.Update(pressKeyMsg("l"))
	m = upd.(Model)
	if cmd != nil {
		t.Error("l must be inert while a consult is running")
	}
	if !strings.Contains(m.message, "already running") {
		t.Errorf("expected an in-flight hint, got %q", m.message)
	}
	if q, _ := st.UnprocessedLLMRetries(ctx); len(q) != 0 {
		t.Errorf("a gated retry must queue nothing, got %+v", q)
	}
}

func TestDetailViewEscalationActionsAndFooter(t *testing.T) {
	m, st, _, id := retryAppModel(t)
	ctx := context.Background()

	m = press(t, m, "v")
	if m.detail == nil || m.detail.confirmID != id {
		t.Fatalf("v should open the escalation detail snapshotting #%d, got %+v", id, m.detail)
	}
	if m.detail.retryID != id {
		t.Fatalf("a [llm_timeout] escalation detail should be retryable, got retryID=%d", m.detail.retryID)
	}
	// The detail footer mirrors the list's per-entry actions.
	footer := m.helpLine()
	for _, want := range []string{"c: correct", "x: delete", "l: retry LLM"} {
		if !strings.Contains(footer, want) {
			t.Errorf("detail footer missing %q: %q", want, footer)
		}
	}

	// x dismisses the snapshotted escalation.
	upd, cmd := m.Update(pressKeyMsg("x"))
	m = upd.(Model)
	if m.detail != nil {
		t.Error("x should close the detail overlay")
	}
	if cmd == nil {
		t.Fatal("x should issue the dismiss command")
	}
	if res, ok := cmd().(actionResultMsg); !ok || res.err != nil {
		t.Fatalf("dismiss should succeed, got %+v", res)
	}
	if rec, _ := st.GetAudit(ctx, id); rec == nil || rec.Status != "dismissed" {
		t.Errorf("detail x should dismiss #%d, got %+v", id, rec)
	}
}

func TestDetailViewRetryKeyQueuesForSnapshottedID(t *testing.T) {
	m, st, _, id := retryAppModel(t)
	ctx := context.Background()

	m = press(t, m, "v")
	upd, cmd := m.Update(pressKeyMsg("l"))
	m = upd.(Model)
	if m.detail != nil {
		t.Error("l should close the detail overlay")
	}
	if cmd == nil {
		t.Fatal("l on a retryable escalation detail should issue the retry command")
	}
	if res, ok := cmd().(actionResultMsg); !ok || res.err != nil {
		t.Fatalf("retry should succeed, got %+v", res)
	}
	q, _ := st.UnprocessedLLMRetries(ctx)
	if len(q) != 1 || q[0].AuditID != id {
		t.Errorf("detail retry should queue for the snapshotted #%d, got %+v", id, q)
	}
}

func TestDetailViewCorrectTargetsSnapshottedID(t *testing.T) {
	m, _, _, id := retryAppModel(t)
	m = press(t, m, "v")
	upd, _ := m.Update(pressKeyMsg("c"))
	m = upd.(Model)
	if m.detail != nil {
		t.Error("c should close the detail overlay")
	}
	if m.prompt == nil {
		t.Fatal("c should open the correction prompt")
	}
	if !strings.Contains(m.prompt.label, fmt.Sprintf("#%d", id)) {
		t.Errorf("correction prompt should target the snapshotted #%d, got %q", id, m.prompt.label)
	}
}

func TestDetailViewNonRetryableHidesRetryAndStaysOnEscalation(t *testing.T) {
	// The stock escalation (#41) is not an LLM failure: its detail offers no
	// retry, and pressing l reports that without leaking into a tab switch.
	m := testModel(t)
	m.tab = tabEscalations
	m = press(t, m, "v")
	if m.detail == nil || m.detail.retryID != 0 {
		t.Fatalf("non-LLM escalation detail must not be retryable, got %+v", m.detail)
	}
	if strings.Contains(m.helpLine(), "retry LLM") {
		t.Error("footer must not advertise retry for a non-retryable escalation")
	}
	upd, _ := m.Update(pressKeyMsg("l"))
	m = upd.(Model)
	if m.tab != tabEscalations {
		t.Errorf("l on an escalation detail must not switch tabs, got %v", m.tab)
	}
	if !strings.Contains(m.message, "not available") {
		t.Errorf("expected an unavailable hint, got %q", m.message)
	}
}

func TestDetailViewVimLStillSwitchesTabsOffEscalations(t *testing.T) {
	// On a non-escalation detail (Agents), l keeps its vim-right meaning.
	m := press(t, testModel(t), "v") // Agents tab detail
	if m.detail == nil {
		t.Fatal("detail should be open on Agents")
	}
	upd, _ := m.Update(pressKeyMsg("l"))
	m = upd.(Model)
	if m.detail != nil {
		t.Error("l should close the Agents detail (vim-right)")
	}
	if m.tab != tabTasks {
		t.Errorf("l should advance Agents → Tasks, got %v", m.tab)
	}
}

func TestAgentLocation(t *testing.T) {
	tests := []struct {
		name string
		a    domain.AgentTransition
		st   frontend.Status
		want string
	}{
		{
			name: "uses tab label instead of global tab number",
			a:    domain.AgentTransition{WorkspaceID: "w2", TabID: "w2:t3"},
			st: frontend.Status{
				Workspaces: map[string]domain.WorkspaceInfo{"w2": {Number: 2}},
				Tabs:       map[string]domain.TabInfo{"w2:t3": {Label: "3", Number: 7}},
			},
			want: "#2-3",
		},
		{
			name: "falls back to tab number without label",
			a:    domain.AgentTransition{WorkspaceID: "w2", TabID: "w2:t3"},
			st: frontend.Status{
				Workspaces: map[string]domain.WorkspaceInfo{"w2": {Number: 2}},
				Tabs:       map[string]domain.TabInfo{"w2:t3": {Number: 7}},
			},
			want: "#2-7",
		},
		{
			name: "empty WorkspaceID",
			a:    domain.AgentTransition{WorkspaceID: "", TabID: "w1:t1"},
			st:   frontend.Status{},
			want: "-",
		},
		{
			name: "empty TabID",
			a:    domain.AgentTransition{WorkspaceID: "w1", TabID: ""},
			st:   frontend.Status{},
			want: "-",
		},
		{
			name: "workspace not in map",
			a:    domain.AgentTransition{WorkspaceID: "w9", TabID: "w9:t1"},
			st: frontend.Status{
				Workspaces: map[string]domain.WorkspaceInfo{},
				Tabs:       map[string]domain.TabInfo{"w9:t1": {Number: 1}},
			},
			want: "-",
		},
		{
			name: "tab not in map",
			a:    domain.AgentTransition{WorkspaceID: "w1", TabID: "w1:t9"},
			st: frontend.Status{
				Workspaces: map[string]domain.WorkspaceInfo{"w1": {Number: 1}},
				Tabs:       map[string]domain.TabInfo{},
			},
			want: "-",
		},
		{
			name: "multiple workspaces and tabs",
			a:    domain.AgentTransition{WorkspaceID: "w1", TabID: "w1:t2"},
			st: frontend.Status{
				Workspaces: map[string]domain.WorkspaceInfo{
					"w1": {Number: 1},
					"w2": {Number: 2},
				},
				Tabs: map[string]domain.TabInfo{
					"w1:t1": {Number: 1, WorkspaceID: "w1"},
					"w1:t2": {Number: 2, WorkspaceID: "w1"},
					"w2:t1": {Number: 1, WorkspaceID: "w2"},
				},
			},
			want: "#1-2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := agentLocation(tt.a, tt.st)
			if got != tt.want {
				t.Errorf("agentLocation(%+v, ...) = %q, want %q", tt.a, got, tt.want)
			}
		})
	}
}

func TestAgentsTabSearchFilterByLocation(t *testing.T) {
	// Verify that visibleAgents searches the location string, not the raw AgentID.
	m := testModel(t)
	m.tab = tabAgents
	m.data.status.MonitoredAgents = []domain.AgentTransition{
		{AgentID: "w1:p1", WorkspaceID: "w1", TabID: "w1:t1", AgentType: "claude"},
		{AgentID: "w2:p1", WorkspaceID: "w2", TabID: "w2:t1", AgentType: "opus"},
		{AgentID: "w2:p2", WorkspaceID: "w2", TabID: "w2:t2", AgentType: "claude"},
	}
	m.data.status.Workspaces = map[string]domain.WorkspaceInfo{
		"w1": {Number: 1},
		"w2": {Number: 2},
	}
	m.data.status.Tabs = map[string]domain.TabInfo{
		"w1:t1": {Number: 1, WorkspaceID: "w1"},
		"w2:t1": {Number: 1, WorkspaceID: "w2"},
		"w2:t2": {Number: 2, WorkspaceID: "w2"},
	}

	m.query[tabAgents] = "2-"
	visible := m.visibleAgents()
	if len(visible) != 2 {
		t.Errorf("query '2-' should match 2 agents in workspace 2, got %d", len(visible))
	}
	for _, a := range visible {
		if a.WorkspaceID != "w2" {
			t.Errorf("filtered agent should be from workspace 2, got %v", a)
		}
	}
}

func TestFocusAgentKeystrokeOnAgentsList(t *testing.T) {
	// f on Agents tab list should focus the selected agent.
	m := testModel(t)
	m.tab = tabAgents
	app, st := focusApp(t)
	m.app = app
	upd, cmd := m.Update(pressKeyMsg("f"))
	m = upd.(Model)
	if cmd == nil {
		t.Fatal("f on Agents list should issue a focus command")
	}
	// Run the async command and feed its message back, as Bubble Tea's
	// runtime would, before asserting on the resulting status note.
	result := cmd()
	res, ok := result.(actionResultMsg)
	if !ok {
		t.Fatalf("focus should return actionResultMsg, got %T", result)
	}
	if res.err != nil {
		t.Fatalf("focus command should succeed: %v", res.err)
	}
	upd, _ = m.Update(res)
	m = upd.(Model)
	// The wording is deliberately "asked", not "focused": FocusAgent returns
	// once the row is queued, so claiming the pane moved would be a report the
	// front end cannot stand behind.
	if m.status == nil || !strings.Contains(m.status.text, "asked herdr to focus") {
		t.Errorf("focus should show a queued-request status, got %+v", m.status)
	}
	if got := queuedFocuses(t, st); len(got) != 1 || got[0] != (focusCall{tabID: "w6:t1", paneID: "w6:p1"}) {
		t.Fatalf("focus should queue the selected agent's pane for the daemon, got %+v", got)
	}
}

func TestFocusAgentKeystrokeOnEscalationsList(t *testing.T) {
	// f on Escalations focuses the live pane for the selected record's agent.
	m := testModel(t)
	m.tab = tabEscalations
	app, st := focusApp(t)
	m.app = app

	upd, cmd := m.Update(pressKeyMsg("f"))
	m = upd.(Model)
	if cmd == nil {
		t.Fatal("f on Escalations list should issue a focus command")
	}
	res, ok := cmd().(actionResultMsg)
	if !ok || res.err != nil {
		t.Fatalf("focus should succeed, got %+v", res)
	}
	if got := queuedFocuses(t, st); len(got) != 1 || got[0] != (focusCall{tabID: "w6:t1", paneID: "w6:p1"}) {
		t.Fatalf("focus should queue the escalation agent's pane, got %+v", got)
	}
}

func TestFocusAgentKeystrokeOnAgentDetail(t *testing.T) {
	// f on an agent detail overlay should focus the snapshotted agent.
	m := testModel(t)
	app, st := focusApp(t)
	m.app = app
	// Open agent detail.
	m = press(t, m, "v")
	if m.detail == nil {
		t.Fatal("v should open agent detail")
	}
	agent := m.detail.agent
	if agent == nil {
		t.Fatal("agent detail should snapshot the agent")
	}

	// Press f inside the detail.
	upd, cmd := m.Update(pressKeyMsg("f"))
	m = upd.(Model)
	if cmd == nil {
		t.Fatal("f on agent detail should issue a focus command")
	}
	result := cmd()
	res, ok := result.(actionResultMsg)
	if !ok {
		t.Fatalf("focus should return actionResultMsg, got %T", result)
	}
	if res.err != nil {
		t.Fatalf("focus command should succeed: %v", res.err)
	}
	if got := queuedFocuses(t, st); len(got) != 1 || got[0] != (focusCall{tabID: agent.TabID, paneID: agent.PaneID}) {
		t.Fatalf("focus should queue the SNAPSHOTTED agent's pane, got %+v", got)
	}
}

func TestFocusAgentKeystrokeOnEscalationDetail(t *testing.T) {
	// The detail snapshots the escalation's agent, independently of the list
	// cursor, then resolves that agent's current location when f is pressed.
	m := testModel(t)
	m.tab = tabEscalations
	m = press(t, m, "v")
	if m.detail == nil || m.detail.focusAgentID != "w6:p1" {
		t.Fatalf("escalation detail should snapshot its agent, got %+v", m.detail)
	}
	app, st := focusApp(t)
	m.app = app

	upd, cmd := m.Update(pressKeyMsg("f"))
	m = upd.(Model)
	if cmd == nil {
		t.Fatal("f on escalation detail should issue a focus command")
	}
	res, ok := cmd().(actionResultMsg)
	if !ok || res.err != nil {
		t.Fatalf("focus should succeed, got %+v", res)
	}
	if got := queuedFocuses(t, st); len(got) != 1 || got[0] != (focusCall{tabID: "w6:t1", paneID: "w6:p1"}) {
		t.Fatalf("focus should queue the detailed escalation's agent pane, got %+v", got)
	}
	if m.detail == nil {
		t.Fatal("f should leave the escalation detail open")
	}
}

func TestFocusAgentNoLocationKnown(t *testing.T) {
	// focus on an agent with no TabID/PaneID should show an error message, not crash.
	m := testModel(t)
	m.tab = tabAgents
	m.data.status.MonitoredAgents = []domain.AgentTransition{
		{AgentID: "orphan", WorkspaceID: "", TabID: "", AgentType: "claude"},
	}
	upd, cmd := m.Update(pressKeyMsg("f"))
	m = upd.(Model)
	if cmd != nil {
		t.Error("focus with no location should not issue a command")
	}
	if !strings.Contains(m.message, "no location known") {
		t.Errorf("expected 'no location known' message, got %q", m.message)
	}
}

type focusCall struct {
	tabID  string
	paneID string
}

// focusApp builds the App a focus keypress needs now that focusing is the
// DAEMON's to do: a store to queue into, plus a heartbeat that reads as a
// healthy daemon so requireLiveDaemon lets the row through.
//
// There is no herdr fake any more, and that absence is the point — the TUI
// process holds no adapter to focus with, so the only evidence a keypress
// produced anything is the queued row.
func focusApp(t *testing.T) (*frontend.App, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := daemonhealth.Write(dir, daemonhealth.Health{
		PID: os.Getpid(), HeartbeatAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	return &frontend.App{
		Store: st, ConfigPath: seedLocalFSConfigIn(t, dir), Author: "operator",
		StateDir:   dir,
		DaemonInfo: func() (bool, int, string) { return true, os.Getpid(), buildinfo.Version },
	}, st
}

// queuedFocuses reads back the focus requests a keypress left in the queue.
func queuedFocuses(t *testing.T, st *store.Store) []focusCall {
	t.Helper()
	acts, err := st.PendingAgentActions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []focusCall
	for _, a := range acts {
		if a.Kind != domain.AgentActionFocus {
			t.Errorf("queued a %q action for a focus keypress", a.Kind)
			continue
		}
		var p domain.FocusPayload
		if err := json.Unmarshal([]byte(a.Payload), &p); err != nil {
			t.Fatalf("focus payload: %v", err)
		}
		out = append(out, focusCall{p.TabID, p.PaneID})
	}
	return out
}

func TestSignatureStreakKeysAdjustTheCount(t *testing.T) {
	m, _, st := appModel(t)
	ctx := context.Background()

	// The fixture is shadow at streak 2 with one unanimous operator decision,
	// so its LIVE confidence is 1.00 — past the 0.70 approval threshold. With
	// graduation_n defaulting to 1, one `+` both advances the streak and
	// graduates the rule. Unlike `x`/`0` this opens no prompt: it is reversible
	// by the opposite key.
	m, msg := pressAct(t, m, "+")
	if m.prompt != nil {
		t.Fatal("+ must act directly, not open a prompt")
	}
	if !strings.Contains(msg.message, "approval:deadbee…") ||
		!strings.Contains(msg.message, "streak 3/1") ||
		!strings.Contains(msg.message, "graduated to autonomous") {
		t.Fatalf("+ should report the streak and the promotion, got %q", msg.message)
	}
	sig, _ := st.GetSignature(ctx, "approval:deadbeef00112233")
	if sig == nil || sig.ConsecutiveConfirmations != 3 || sig.Mode != domain.ModeAutonomous {
		t.Fatalf("+ must persist the streak and the mode: %+v", sig)
	}

	// `-` walks it back. Still at or above N it stays autonomous; only dropping
	// below N demotes, and the decision history survives either way.
	m, msg = pressAct(t, m, "-")
	if !strings.Contains(msg.message, "streak 2/1") {
		t.Errorf("- should report the lowered streak, got %q", msg.message)
	}
	if sig, _ = st.GetSignature(ctx, "approval:deadbeef00112233"); sig.Mode != domain.ModeAutonomous {
		t.Fatalf("above N must stay autonomous, got %s", sig.Mode)
	}
	m, _ = pressAct(t, m, "-")
	m, msg = pressAct(t, m, "-")
	if !strings.Contains(msg.message, "streak 0/1") || !strings.Contains(msg.message, "demoted to shadow") {
		t.Errorf("- below N should report the demotion, got %q", msg.message)
	}
	sig, _ = st.GetSignature(ctx, "approval:deadbeef00112233")
	if sig.Mode != domain.ModeShadow || sig.ConsecutiveConfirmations != 0 {
		t.Fatalf("dropping below N must demote: %+v", sig)
	}
	// A nudge is not a reset: no fresh 1.0, no decision floor, history kept.
	if sig.CachedConfidence != 0.66 || sig.DecisionFloorID != 0 {
		t.Errorf("a nudge must not clear confidence or stamp a floor: conf=%.2f floor=%d",
			sig.CachedConfidence, sig.DecisionFloorID)
	}
	if recs, _ := st.DecisionsForSignature(ctx, "approval:deadbeef00112233", 10); len(recs) != 1 {
		t.Error("a nudge must keep decision history")
	}

	// The floor holds: another `-` at 0 leaves it there rather than going
	// negative, and the message still reads as the rule's real state.
	m, msg = pressAct(t, m, "-")
	if sig, _ = st.GetSignature(ctx, "approval:deadbeef00112233"); sig.ConsecutiveConfirmations != 0 {
		t.Errorf("the streak must floor at 0, got %d", sig.ConsecutiveConfirmations)
	}
	if !strings.Contains(msg.message, "streak 0/1") {
		t.Errorf("a floored nudge should still report the streak, got %q", msg.message)
	}

	// The keys are Rules-tab only — elsewhere they must not act.
	m.tab = tabAgents
	if _, cmd := m.Update(pressKeyMsg("+")); cmd != nil {
		t.Error("+ must do nothing outside the Rules tab")
	}
}

func TestSignatureStreakKeysAreAdvertised(t *testing.T) {
	m, _, _ := appModel(t)
	if help := m.helpLine(); !strings.Contains(help, "+/-: streak") {
		t.Errorf("the Rules tab footer must advertise the streak keys, got %q", help)
	}
	// chromeRows budgets the help line as a flat single row, so a longer hint
	// must not cost the list body one. Checked at a short pane, the size where
	// an extra row pushes rows the operator is reading off screen.
	for _, size := range []struct{ w, h int }{{40, 12}, {80, 30}, {100, 44}} {
		m.width, m.height = size.w, size.h
		if rows := strings.Count(m.View(), "\n") + 1; rows > m.height {
			t.Errorf("%dx%d: the Rules tab renders %d rows in a %d-row pane",
				size.w, size.h, rows, m.height)
		}
	}
}

// remoteRetryableEscalation files, under another node, a retryable escalation
// for the SAME agent id as the local fixture's — herdr's pane ids repeat across
// machines, which is the whole hazard.
func remoteRetryableEscalation(t *testing.T, app *frontend.App) (nodeID string, id int64) {
	t.Helper()
	nodeID = "bbbbbbbbbbbbbbbb"
	other, err := store.OpenAs(filepath.Join(filepath.Dir(app.ConfigPath), "t.db"), nodeID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	ctx := context.Background()
	if err := other.UpsertNode(ctx, domain.NodeInfo{Label: "laptop", LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	id, err = other.AppendAudit(ctx, domain.AuditRecord{
		AgentID: "w1:pA", SituationType: domain.SituationApproval, Trigger: "t",
		Action: "escalated", Rationale: "[llm_timeout] llm timeout after 2m0s without submit_decision",
		Status: "escalated", CreatedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return nodeID, id
}

// selectEscalation puts the cursor on the row for audit id.
func selectEscalation(t *testing.T, m Model, id int64) Model {
	t.Helper()
	for i, e := range m.data.escalations {
		if e.ID == id {
			m.cursors[tabEscalations] = i
			return m
		}
	}
	t.Fatalf("escalation %d not listed: %+v", id, m.data.escalations)
	return m
}

// TestRetryLLMGateIsKeyedByNode: a consult in flight for THIS node's pane
// "w1:pA" gates the local escalation's retry, not a remote escalation whose
// agent merely shares the id.
func TestRetryLLMGateIsKeyedByNode(t *testing.T) {
	m, st, app, localID := retryAppModel(t)
	ctx := context.Background()
	remoteNode, remoteID := remoteRetryableEscalation(t, app)
	if _, err := st.StageLLMRequest(ctx, domain.LLMRequest{
		RequestID: "req-w1:pA-1", Signature: "sig", SituationType: domain.SituationApproval,
		AgentType: "claude", AgentID: "w1:pA", ContextJSON: "{}", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabEscalations

	m = selectEscalation(t, m, localID)
	upd, cmd := m.Update(pressKeyMsg("l"))
	m = upd.(Model)
	if cmd != nil || !strings.Contains(m.message, "already running") {
		t.Fatalf("the LOCAL escalation must be gated by the local consult, got cmd=%v message=%q", cmd != nil, m.message)
	}

	m = selectEscalation(t, m, remoteID)
	m.message = ""
	_, cmd = m.Update(pressKeyMsg("l"))
	if cmd == nil {
		t.Fatalf("the REMOTE escalation (node %s) must not be gated by this node's consult", remoteNode)
	}
}

// TestFocusOfARemoteEscalationTargetsThatNodesPane: `f` on another node's
// escalation must never focus the local pane that happens to share its agent
// id — and it must still focus SOMETHING.
//
// This case used to be answered by refusing outright ("focus is local-only"),
// which satisfied the first half by giving up on the second. The pair is now
// resolved together: the escalation's (node, agent) names the remote agent's
// own coordinates, and the request is queued for THAT machine's daemon.
//
// The local namesake is the whole fixture. Both a fixed and a node-blind build
// queue a focus here; only the tab id says which agent it was aimed at.
func TestFocusOfARemoteEscalationTargetsThatNodesPane(t *testing.T) {
	m, st, app, _ := retryAppModel(t)
	ctx := context.Background()
	remoteNode, remoteID := remoteRetryableEscalation(t, app)
	// That node has to publish where its agent IS, or nothing on this machine
	// knows which pane the escalation is about.
	other, err := store.OpenAs(filepath.Join(filepath.Dir(app.ConfigPath), "t.db"), remoteNode)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { other.Close() })
	// The fleet block is skipped below two nodes, so this machine has to be on
	// the record as well before any remote agent is resolved at all.
	if err := st.UpsertNode(ctx, domain.NodeInfo{Label: "here", LastSeen: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := other.PublishRoster(ctx, []domain.RosterAgent{{
		AgentID: "w1:pA", PaneID: "w1:pA", TabID: "remote-t9",
		AgentType: "claude", Status: "idle", SeenAt: time.Now(),
	}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	upd, _ := m.Update(refreshData(ctx, app))
	m = upd.(Model)
	m.tab = tabEscalations
	// A live LOCAL pane with the same id, exactly what a blind focus would hit.
	m.data.status.MonitoredAgents = []domain.AgentTransition{
		{AgentID: "w1:pA", PaneID: "w1:pA", TabID: "w1:t1", WorkspaceID: "w1", AgentType: "claude"},
	}
	m = selectEscalation(t, m, remoteID)
	upd, cmd := m.Update(pressKeyMsg("f"))
	m = upd.(Model)
	if cmd == nil {
		t.Fatalf("focus of a remote escalation issued no command; it was refused with %q", m.message)
	}
	cmd() // the queue write happens in the command, not the keypress

	// PendingAgentActions is node-scoped, so these two reads are the assertion:
	// nothing filed for this machine, exactly one filed for the other.
	if got := queuedFocuses(t, st); len(got) != 0 {
		t.Errorf("a focus was queued for the local namesake: %+v", got)
	}
	got := queuedFocuses(t, other)
	if len(got) != 1 {
		t.Fatalf("the owning node's queue = %+v, want one focus", got)
	}
	if got[0].tabID != "remote-t9" {
		t.Errorf("focus aimed at tab %q, want remote-t9 — the LOCAL namesake's coordinates were used",
			got[0].tabID)
	}
}
