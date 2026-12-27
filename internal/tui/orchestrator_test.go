package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
)

// The orchestrator's row is set apart from the herd: an operator must never
// mistake the session hap ignores for one of the agents it drives.
func TestOrchestratorRowIsHighlighted(t *testing.T) {
	for name, p := range themes {
		st := newStyles(p)
		if !st.orchestrator.GetBold() || st.orchestrator.GetForeground() != lipgloss.TerminalColor(p.title) {
			t.Errorf("theme %s: the orchestrator style is not the bold title colour", name)
		}
	}

	m := Model{width: 140, height: 30}
	msg := refreshMsg{cfg: config.Default()}
	msg.status.AgentNames = map[string]string{"wO:p1": domain.OrchestratorAgentName, "w1:p1": "otter"}
	msg.status.AgentStats = map[string]domain.AgentStats{}
	msg.status.MonitoredAgents = []domain.AgentTransition{
		{AgentID: "wO:p1", PaneID: "wO:p1", AgentType: "claude", Status: "idle"},
		{AgentID: "w1:p1", PaneID: "w1:p1", AgentType: "claude", Status: "idle"},
	}
	upd, _ := m.Update(msg)
	m = upd.(Model)
	m.tab = tabAgents
	if view := m.View(); !strings.Contains(view, domain.OrchestratorAgentName) || !strings.Contains(view, "otter") {
		t.Fatalf("the Agents tab lost a row:\n%s", view)
	}
}

// The daemon disables the orchestrator's pane, and DISABLED in place of its
// status read as "the orchestrator is not running". It says instead whether it
// watches or rests, by the switches of the machine it runs on.
func TestTheOrchestratorSaysWhetherItWatches(t *testing.T) {
	for _, tc := range []struct {
		name          string
		local, remote domain.OrchestratorMode
		status        string
		stale         bool
		wantLocal     string
		wantRemote    string
	}{
		{name: "on here, off there", local: domain.OrchestratorWatching, remote: domain.OrchestratorDormant,
			status: "idle", wantLocal: "WATCHING", wantRemote: "DORMANT"},
		{name: "off here, on there", local: domain.OrchestratorDormant, remote: domain.OrchestratorWatching,
			status: "working", stale: true, wantLocal: "DORMANT", wantRemote: "WATCHING*"},
		{name: "an older build does not say", local: domain.OrchestratorWatching,
			status: "idle", wantLocal: "WATCHING", wantRemote: "idle"},
		{name: "a prompt nobody answers for it", local: domain.OrchestratorWatching, remote: domain.OrchestratorWatching,
			status: "blocked", wantLocal: "blocked", wantRemote: "blocked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := Model{width: 140, height: 30}
			upd, _ := m.Update(refreshMsg{status: frontend.Status{
				NodeID: "here", Orchestrator: tc.local, OrchestratorIdentity: domain.OrchestratorIdentity{PaneID: "w1:p1"},
				Nodes: []domain.NodeInfo{{ID: "here"}, {ID: "peer", Orchestrator: tc.remote, OrchestratorPane: "w1:p1"}},
				MonitoredAgents: []domain.AgentTransition{
					{AgentID: "w1:p1", PaneID: "w1:p1", AgentType: "claude", Status: tc.status},
					{AgentID: "w1:p2", PaneID: "w1:p2", AgentType: "claude", Status: tc.status},
				},
				AgentNames:     map[string]string{"w1:p1": domain.OrchestratorAgentName, "w1:p2": "otter"},
				DisabledAgents: map[string]bool{"w1:p1": true, "w1:p2": true},
				RemoteAgents: []frontend.RemoteAgent{{RosterAgent: domain.RosterAgent{NodeID: "peer", AgentID: "w1:p1", PaneID: "w1:p1",
					AgentType: "claude", Status: tc.status}, Name: domain.OrchestratorAgentName, Disabled: true,
					Stale: tc.stale, NodeLabel: "laptop"}},
			}})
			m = upd.(Model)
			m.tab = tabAgents
			rows := m.agentRows()
			if len(rows) != 3 {
				t.Fatalf("%d rows, want 3", len(rows))
			}
			want := []string{tc.wantLocal, "DISABLED", tc.wantRemote}
			for i, r := range rows {
				if got := agentRowStatus(r); got != want[i] {
					t.Errorf("row %d (%s) reads %q, want %q", i, r.Name, got, want[i])
				}
				if !r.IsOrchestrator {
					continue
				}
				// The detail keeps the session's own status beside the mode.
				detail := strings.Join(m.agentDetailLines(r, 140), "\n")
				if strings.Contains(detail, "DISABLED") || !strings.Contains(detail, tc.status+orchestratorModeNote(r.Orchestrator)) {
					t.Errorf("row %d detail:\n%s", i, detail)
				}
				for _, press := range []func(agentRow) (tea.Model, tea.Cmd){m.disableAgentPrompt, m.enableAgent} {
					got, cmd := press(r)
					if gm := got.(Model); cmd != nil || gm.confirm != nil || gm.message != orchestratorSwitchNote {
						t.Errorf("a disable/enable key acts on the orchestrator: message %q", gm.message)
					}
				}
			}
			m.query[tabAgents] = "disabled"
			for _, r := range m.visibleAgents() {
				if r.IsOrchestrator {
					t.Error("searching for disabled agents finds the orchestrator")
				}
			}
		})
	}
}

// Any agent can be named "orchestrator". hap answers that one like every other,
// so its row keeps its own state and the operator can still switch it off.
func TestAnAgentNamedOrchestratorIsAnOrdinaryRow(t *testing.T) {
	m := Model{width: 140, height: 30}
	upd, _ := m.Update(refreshMsg{status: frontend.Status{
		NodeID: "here", Orchestrator: domain.OrchestratorDormant,
		Nodes:           []domain.NodeInfo{{ID: "peer", Orchestrator: domain.OrchestratorDormant}},
		MonitoredAgents: []domain.AgentTransition{{AgentID: "w1:p2", PaneID: "w1:p2", AgentType: "claude", Status: "idle"}},
		AgentNames:      map[string]string{"w1:p2": domain.OrchestratorAgentName},
		RemoteAgents: []frontend.RemoteAgent{{RosterAgent: domain.RosterAgent{NodeID: "peer", AgentID: "w1:p2", PaneID: "w1:p2",
			AgentType: "claude", Status: "idle"}, Name: domain.OrchestratorAgentName, Disabled: true}},
	}})
	m = upd.(Model)
	rows := m.agentRows()
	if len(rows) != 2 || agentRowStatus(rows[0]) != "idle" || agentRowStatus(rows[1]) != "DISABLED" {
		t.Fatalf("rows = %+v; want an idle and a DISABLED one", rows)
	}
	got, _ := m.disableAgentPrompt(rows[0])
	if got.(Model).confirm == nil {
		t.Errorf("the operator cannot disable it: %q", got.(Model).message)
	}
}
