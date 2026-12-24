//go:build integration

package integration

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/control"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemon"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/herdr"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
	"github.com/0xGosu/herdr-auto-pilot/internal/testutil"
)

// onePane is the real adapter with every other pane hidden from the listing, so
// a daemon with automation on cannot reach the operator's own agents.
type onePane struct {
	*herdr.CLI
	pane string
}

func (o onePane) ListAgents(ctx context.Context) ([]domain.AgentTransition, error) {
	all, err := o.CLI.ListAgents(ctx)
	var mine []domain.AgentTransition
	for _, a := range all {
		if a.PaneID == o.pane {
			mine = append(mine, a)
		}
	}
	return mine, err
}

// TestRealClaudeChatMentionWake proves on a live Claude what the unit suite
// fakes: the composer check passes on a real idle screen, and the wake line is
// submitted as a prompt.
func TestRealClaudeChatMentionWake(t *testing.T) {
	requireHerdr(t)
	if os.Getenv("HAP_ITEST_CLAUDE") != "1" {
		t.Skip("set HAP_ITEST_CLAUDE=1 to run the real-claude cases")
	}
	cli := herdr.NewCLI()
	since := time.Now()
	// HAP_ITEST_CLAUDE_CWD names a folder Claude already trusts, for a Claude
	// whose trust dialog startClaudeAgent cannot answer (2.1.357 redrew it).
	cwd := os.Getenv("HAP_ITEST_CLAUDE_CWD")
	if cwd == "" {
		cwd = t.TempDir()
	}
	pane := startClaudeAgent(t, cli, cwd)
	quietOperatorDaemon(t, pane)
	waitForAgentIdle(t, cli, pane)
	agents, err := (onePane{cli, pane}).ListAgents(t.Context())
	if err != nil || len(agents) != 1 {
		t.Fatalf("the scratch agent is not listed: %+v, %v", agents, err)
	}

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(cfgPath, []byte("[chat]\nenabled = true\n"+tinyCaptureDelayTOML), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(dir, "hap.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log := chatlog.InStateDir(dir)
	t.Cleanup(func() { log.Close() })
	if err := st.AssignAgentName(t.Context(), agents[0].AgentID, "otter"); err != nil {
		t.Fatal(err)
	}
	if err := log.Join(t.Context(), "itest", agents[0].AgentID, agents[0].TerminalID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Append(t.Context(), domain.ChatMessage{ID: chatlog.NewID(), Channel: "itest", Agent: "crow",
		Machine: "elsewhere", NodeID: st.NodeID(), SentAt: time.Now(), Body: "@otter SECRETBODY"}); err != nil {
		t.Fatal(err)
	}
	ctl := filepath.Join(testutil.SocketDir(t), "ctl.sock")
	d, err := daemon.New(daemon.Options{ConfigPath: cfgPath, Store: st, Herdr: onePane{cli, pane},
		ControlSocketPath: ctl,
		Events:            newManualEvents(), LLM: &capturingLLM{}, StateDir: dir, Chat: log})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runDaemon(t, ctx, cancel, d)
	// What `hap chat message send` does after storing the message.
	deadline := time.Now().Add(5 * time.Second)
	for control.Nudge(ctx, ctl, control.KindChat) != nil && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}

	got := waitForTranscriptPrompt(t, since, "You were mentioned in #itest")
	if !strings.Contains(got, "crow@elsewhere") || strings.Contains(got, "SECRETBODY") {
		t.Fatalf("the wake Claude received: %q", got)
	}
}
