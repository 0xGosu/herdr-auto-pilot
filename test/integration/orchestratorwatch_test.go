//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/herdr"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
	"github.com/0xGosu/herdr-auto-pilot/internal/streamlog"
)

// TestRealClaudeBackgroundStreamWatch proves the two things the quiet half of
// the orchestrator's watch rests on, and which only a real claude can show:
//
//   - while `hap stream orchestrator --once` runs in the background, the parked
//     session still reads as one hap may type into — herdr reports it idle or
//     done, and its composer is proven empty. If not, neither the go-dormant
//     message nor a chat mention could reach an orchestrator on a quiet herd;
//   - the command's exit wakes the session, which reads the event.
//
// Spends a few tokens.
func TestRealClaudeBackgroundStreamWatch(t *testing.T) {
	requireHerdr(t)
	if os.Getenv("HAP_ITEST_CLAUDE") != "1" {
		t.Skip("set HAP_ITEST_CLAUDE=1 to start a real claude")
	}
	ctx := context.Background()
	dir := t.TempDir()
	hap := filepath.Join(dir, "hap")
	if out, err := exec.Command("go", "build", "-tags", "vectors cpu", "-o", hap, "../../cmd/hap").CombinedOutput(); err != nil {
		t.Skipf("could not build hap: %v\n%s", err, out)
	}
	state, config := filepath.Join(dir, "state"), filepath.Join(dir, "config")
	log := streamlog.InStateDir(state)
	t.Cleanup(func() { _ = log.Close() })

	cli := herdr.NewCLI()
	name := sanitizeAgentName("bgwatch-" + strconv.FormatInt(time.Now().UnixNano()%1_000_000, 36))
	pane := newScratchPane(t, "/tmp", name) // pre-trusted: no first-run dialog
	if err := cli.StartAgent(ctx, name, "claude", pane, []string{"--model", "sonnet", "--allowedTools", "Bash", "Read"}); err != nil {
		t.Skipf("could not start claude in pane %s: %v", pane, err)
	}
	quietOperatorDaemon(t, pane)

	var screen, status string
	until := func(what string, limit time.Duration, ok func() bool) {
		t.Helper()
		for deadline := time.Now().Add(limit); !ok(); time.Sleep(500 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("%s: never happened (status %q); last screen:\n%s", what, status, screen)
			}
		}
	}
	// What hap asks before it types into the orchestrator (nudgeOrchestrator,
	// chatWakeHeld, chatComposerRefusal).
	reachable := func() bool {
		var err error
		if screen, err = cli.ReadPaneVisible(ctx, pane, 400); err != nil {
			return false
		}
		status = ""
		if a, found, err := cli.AgentByName(ctx, name); err == nil && found {
			status = a.Status
		}
		s, ok := domain.ClaudeSessionFromPane(screen)
		return ok && s.ComposerEmpty && slices.Contains([]string{"idle", "done"}, status)
	}
	until("a free composer after the start", 30*time.Second, reachable)

	command := fmt.Sprintf("HAP_ACTOR=orchestrator HERDR_PLUGIN_STATE_DIR=%s HERDR_PLUGIN_CONFIG_DIR=%s %s stream orchestrator --quiet --once",
		state, config, hap)
	if err := ports.SendToAgent(ctx, cli, pane, "claude", "Run exactly this command with the Bash tool and run_in_background set to true, "+
		"then end your turn without waiting for it: "+command+"\nIt exits later, which wakes you. Then read its output and reply with one line: "+
		"the word WOKE, a colon, and the number after resume= in the output's last line. Do nothing else."); err != nil {
		t.Fatal(err)
	}
	until("the watch recording its start", 90*time.Second, func() bool {
		screen, _ = cli.ReadPaneVisible(ctx, pane, 400)
		_, ok, err := log.Acknowledged(ctx)
		return err == nil && ok
	})
	until("a reachable session while the background watch runs", 60*time.Second, reachable)
	time.Sleep(3 * time.Second) // it must STAY that way, not pass through it
	if !reachable() {
		t.Fatalf("hap could not reach the session while its background watch runs (status %q):\n%s", status, screen)
	}
	t.Logf("with the watch running: status %q, screen:\n%s", status, screen)

	seq, err := log.Append(ctx, domain.StreamEvent{Kind: domain.StreamDaemonStarted, Author: "daemon", At: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	until("the exit waking the session", 90*time.Second, func() bool {
		screen, _ = cli.ReadPaneVisible(ctx, pane, 400)
		return strings.Contains(strings.ReplaceAll(screen, " ", ""), fmt.Sprintf("WOKE:%d", seq))
	})
}
