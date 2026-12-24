package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
)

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
		fmt.Fprintf(out, "you are the human operator on the %s machine\n", who.Machine)
		return nil
	}
	fmt.Fprintf(out, "you are the agent %s on the %s machine (full name %s@%s, pane %s)\n",
		who.Name, who.Machine, who.Name, who.Machine, who.AgentID)
	return nil
}
