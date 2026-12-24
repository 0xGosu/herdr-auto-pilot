package cli

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
)

// agentMarkers are what the coding agents hap supports set for the commands they
// run: Claude Code, codex and agy.
var agentMarkers = []string{"CLAUDECODE", "AI_AGENT", "CODEX_THREAD_ID", "CODEX_CI", "ANTIGRAVITY_CONVERSATION_ID"}

// agentMarker names the one that is set, or "". The roster alone cannot rule an
// agent out: it lists a new one only from the daemon's next look at the panes.
func agentMarker() string {
	for _, name := range agentMarkers {
		if os.Getenv(name) != "" {
			return name
		}
	}
	return ""
}

// whoami implements `hap whoami`. It asks what chat asks to sign a message, so
// the name an agent is told here is the one others see it under.
func whoami(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("unexpected argument %q; usage: hap whoami", args[0])
	}
	who, err := app.ChatSelf(ctx)
	if err != nil {
		return err
	}
	if who.AgentID == "" {
		if marker := agentMarker(); marker != "" {
			return fmt.Errorf("a coding agent runs this (%s is set), but hap knows no agent in this pane: one that has just started is listed within a minute, one outside herdr never is (see: hap agents)", marker)
		}
		fmt.Fprintf(out, "you are the human operator on the %s machine\n", who.Machine)
		return nil
	}
	fmt.Fprintf(out, "you are the agent %s on the %s machine (full name %s@%s, pane %s)\n",
		who.Name, who.Machine, who.Name, who.Machine, who.AgentID)
	return nil
}
