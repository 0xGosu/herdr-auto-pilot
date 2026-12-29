//go:build integration

package integration

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/herdr"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
)

// onePane is the real adapter for exactly one pane. Every daemon this suite runs
// gets it: the daemon has an empty state but the REAL herdr, so with the plain
// adapter its reconcile lists every agent on the machine and its automation acts
// on them — a task source without a name typed a test's task into the
// operator's live orchestrator.
//
// The adapter is not embedded on purpose. A capability added to herdr.CLI must
// not reach other panes by promotion; TestOnePaneCoversTheAdapter fails until it
// is fenced here.
type onePane struct {
	cli  *herdr.CLI
	pane string
}

var (
	_ ports.HerdrPort               = onePane{}
	_ ports.KeystrokeSender         = onePane{}
	_ ports.KeystrokeSequenceSender = onePane{}
)

func (o onePane) only(paneID string) error {
	if paneID != o.pane {
		return fmt.Errorf("integration test: pane %s is not this test's pane %s", paneID, o.pane)
	}
	return nil
}

func (o onePane) SetClaudeTypedInput(on bool) { o.cli.SetClaudeTypedInput(on) }
func (o onePane) WaitSubmitRetries()          { o.cli.WaitSubmitRetries() }

func (o onePane) Send(ctx context.Context, paneID, input string) error {
	if err := o.only(paneID); err != nil {
		return err
	}
	return o.cli.Send(ctx, paneID, input)
}

func (o onePane) SendToAgent(ctx context.Context, paneID, agentType, input string) error {
	if err := o.only(paneID); err != nil {
		return err
	}
	return o.cli.SendToAgent(ctx, paneID, agentType, input)
}

func (o onePane) SendKey(ctx context.Context, paneID, key string) error {
	if err := o.only(paneID); err != nil {
		return err
	}
	return o.cli.SendKey(ctx, paneID, key)
}

func (o onePane) SendKeys(ctx context.Context, paneID string, keys ...string) error {
	if err := o.only(paneID); err != nil {
		return err
	}
	return o.cli.SendKeys(ctx, paneID, keys...)
}

func (o onePane) SendChord(ctx context.Context, paneID, chord string) error {
	if err := o.only(paneID); err != nil {
		return err
	}
	return o.cli.SendChord(ctx, paneID, chord)
}

func (o onePane) ReadPane(ctx context.Context, paneID string, lines int) (string, error) {
	if err := o.only(paneID); err != nil {
		return "", err
	}
	return o.cli.ReadPane(ctx, paneID, lines)
}

func (o onePane) ReadPaneVisible(ctx context.Context, paneID string, lines int) (string, error) {
	if err := o.only(paneID); err != nil {
		return "", err
	}
	return o.cli.ReadPaneVisible(ctx, paneID, lines)
}

func (o onePane) PaneInfo(ctx context.Context, paneID string) (domain.PaneInfo, error) {
	if err := o.only(paneID); err != nil {
		return domain.PaneInfo{}, err
	}
	return o.cli.PaneInfo(ctx, paneID)
}

// Notify is dropped: a test's escalations are nothing the operator can act on.
func (o onePane) Notify(context.Context, string, string) error { return nil }

func (o onePane) FocusPane(context.Context, string, string) error {
	return fmt.Errorf("integration test: the operator's focus is not moved")
}

func (o onePane) NewPaneInWorkspace(context.Context, string, string, string, []string) (string, error) {
	return "", fmt.Errorf("integration test: a daemon opens no panes")
}

func (o onePane) StartAgent(context.Context, string, string, string, []string) error {
	return fmt.Errorf("integration test: a daemon starts no agents")
}

func (o onePane) ClosePane(context.Context, string) error {
	return fmt.Errorf("integration test: a daemon closes no panes")
}

func (o onePane) ListAgents(ctx context.Context) ([]domain.AgentTransition, error) {
	all, err := o.cli.ListAgents(ctx)
	var mine []domain.AgentTransition
	for _, a := range all {
		if a.PaneID == o.pane {
			mine = append(mine, a)
		}
	}
	return mine, err
}

func (o onePane) AgentByName(ctx context.Context, name string) (domain.AgentTransition, bool, error) {
	a, ok, err := o.cli.AgentByName(ctx, name)
	if err != nil || !ok || a.PaneID != o.pane {
		return domain.AgentTransition{}, false, err
	}
	return a, true, nil
}

func (o onePane) ListPanes(ctx context.Context) ([]domain.PaneRecord, error) {
	all, err := o.cli.ListPanes(ctx)
	var mine []domain.PaneRecord
	for _, p := range all {
		if p.PaneID == o.pane {
			mine = append(mine, p)
		}
	}
	return mine, err
}

func (o onePane) ListWorkspaces(ctx context.Context) ([]domain.WorkspaceInfo, error) {
	return o.cli.ListWorkspaces(ctx)
}

func (o onePane) ListTabs(ctx context.Context) ([]domain.TabInfo, error) {
	return o.cli.ListTabs(ctx)
}

// TestOnePaneCoversTheAdapter needs no herdr. A capability missing here is
// silently off in every daemon of this suite, so it must be added — fenced.
func TestOnePaneCoversTheAdapter(t *testing.T) {
	real, fenced := reflect.TypeOf(&herdr.CLI{}), reflect.TypeOf(onePane{})
	for i := range real.NumMethod() {
		m := real.Method(i)
		f, ok := fenced.MethodByName(m.Name)
		if !ok {
			t.Errorf("herdr.CLI.%s is not on onePane", m.Name)
			continue
		}
		if m.Type.NumIn() != f.Type.NumIn() || m.Type.NumOut() != f.Type.NumOut() {
			t.Errorf("onePane.%s has another signature than herdr.CLI's, so it satisfies no port", m.Name)
		}
	}
}

func TestOnePaneRefusesEveryOtherPane(t *testing.T) {
	o, ctx := onePane{pane: "w0:mine"}, context.Background() // no adapter: a call that got through panics
	_, readErr := o.ReadPane(ctx, "w0:other", 10)
	_, visErr := o.ReadPaneVisible(ctx, "w0:other", 10)
	_, infoErr := o.PaneInfo(ctx, "w0:other")
	for name, err := range map[string]error{
		"Send":        o.Send(ctx, "w0:other", "x"),
		"SendToAgent": o.SendToAgent(ctx, "w0:other", "claude", "x"),
		"SendKey":     o.SendKey(ctx, "w0:other", "1"),
		"SendKeys":    o.SendKeys(ctx, "w0:other", "1", "2"),
		"SendChord":   o.SendChord(ctx, "w0:other", "x"),
		"ReadPane":    readErr, "ReadPaneVisible": visErr, "PaneInfo": infoErr,
	} {
		if err == nil {
			t.Errorf("%s reached another pane", name)
		}
	}
}
