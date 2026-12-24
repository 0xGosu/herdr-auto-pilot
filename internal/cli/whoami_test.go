package cli_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

func TestWhoami(t *testing.T) {
	app, _ := chatApp(t)
	runCLI(t, app, "config", "set", "chat.enabled", "false") // who you are does not depend on chat
	expect := func(want string) {
		t.Helper()
		if out := runCLI(t, app, "whoami"); out != want+"\n" {
			t.Errorf("whoami = %q, want %q", out, want)
		}
	}
	expect("you are the human operator on the laptop machine")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p7") // a shell pane with no agent in it
	expect("you are the human operator on the laptop machine")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	expect("you are the agent otter on the laptop machine (full name otter@laptop, pane w1:p1)")

	runCLI(t, app, "config", "set", "database.node_label", "")
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	expect("you are the agent otter on the " + host + " machine (full name otter@" + host + ", pane w1:p1)")

	app.InOrchestratorPane = true
	expect("you are the agent " + domain.OrchestratorAgentName + " on the " + host + " machine (full name " +
		domain.OrchestratorAgentName + "@" + host + ", pane w1:p1)")
}

// An agent told that it is the human operator would act on it, so whoever
// cannot be identified is told that instead.
func TestWhoamiDoesNotGuess(t *testing.T) {
	app, _ := chatApp(t)
	refused := func(want string) {
		t.Helper()
		if out, err := tryCLI(app, "whoami"); err == nil || !strings.Contains(err.Error(), want) || out != "" {
			t.Errorf("whoami = %q, %v; want an error with %q", out, err, want)
		}
	}
	t.Setenv("CLAUDECODE", "1")
	if out := runCLI(t, app, "whoami"); !strings.Contains(out, "human operator") {
		t.Errorf("an agent outside herdr: %q", out)
	}
	t.Setenv("HERDR_ENV", "1")
	refused("without HERDR_PANE_ID")
	t.Setenv("HERDR_PANE_ID", "w1:p7") // a fresh roster that does not list it
	refused("CLAUDECODE")
	t.Setenv("HERDR_PANE_ID", "w1:p9")
	app.Clock = func() time.Time { return time.Now().Add(time.Hour) } // the roster is stale
	refused("cannot tell which agent")
}
