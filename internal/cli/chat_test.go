package cli_test

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/cli"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
)

// chatApp is testApp with chat on, a "laptop" label, and an agent "otter" live
// in pane w1:p1. The command runs as the operator until HERDR_PANE_ID is set.
func chatApp(t *testing.T) (*frontend.App, *store.Store) {
	t.Helper()
	app, st := testApp(t)
	log := chatlog.InStateDir(app.StateDir)
	t.Cleanup(func() { log.Close() })
	app.Chat = log
	t.Setenv("HERDR_PANE_ID", "")
	t.Setenv("HERDR_ENV", "")
	for _, marker := range []string{"CLAUDECODE", "AI_AGENT", "CODEX_THREAD_ID", "CODEX_CI", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Setenv(marker, "") // coding agents run these tests too
	}
	runCLI(t, app, "config", "set", "chat.enabled", "true")
	runCLI(t, app, "config", "set", "database.node_label", "laptop")
	if err := st.PublishRoster(context.Background(), []domain.RosterAgent{{
		AgentID: "w1:p1", PaneID: "w1:p1", AgentType: "claude", Status: "idle"}}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := st.AssignAgentName(context.Background(), "w1:p1", "otter"); err != nil {
		t.Fatal(err)
	}
	return app, st
}

func runCLI(t *testing.T, app *frontend.App, verb string, args ...string) string {
	t.Helper()
	out, err := tryCLI(app, verb, args...)
	if err != nil {
		t.Fatalf("hap %s %q: %v", verb, args, err)
	}
	return out
}

func tryCLI(app *frontend.App, verb string, args ...string) (string, error) {
	var out bytes.Buffer
	err := cli.Run(context.Background(), app, &out, verb, append(args, "--no-hints"))
	return out.String(), err
}

func wantRefusal(t *testing.T, app *frontend.App, want string, args ...string) {
	t.Helper()
	if out, err := tryCLI(app, "chat", args...); err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("hap chat %q = %q, %v; want a refusal naming %q", args, out, err, want)
	}
}

func TestChatIsOffByDefault(t *testing.T) {
	app, _ := testApp(t)
	app.Chat = chatlog.InStateDir(app.StateDir)
	for _, args := range [][]string{
		{"channel", "create", "#general"}, {"channel", "list"}, {"channel", "read", "#general"},
		{"channel", "stream", "#general"}, {"message", "send", "to:#general", "hi"},
	} {
		wantRefusal(t, app, "chat.enabled true", args...)
	}
	if _, err := os.Stat(app.Chat.(*chatlog.Log).Path()); !os.IsNotExist(err) {
		t.Errorf("a refused command created the chat log: %v", err)
	}
}

func TestChatRoundTrip(t *testing.T) {
	app, _ := chatApp(t)
	if out := runCLI(t, app, "chat", "channel", "create", "#general"); !strings.Contains(out, "created #general") {
		t.Errorf("create: %q", out)
	}
	if out := runCLI(t, app, "chat", "channel", "create", "general"); !strings.Contains(out, "already exists") {
		t.Errorf("a second create: %q", out)
	}
	runCLI(t, app, "chat", "message", "send", "to:#general", "from the operator")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	runCLI(t, app, "chat", "message", "send", "from:otter@laptop;to:#general", "from an agent")

	out := runCLI(t, app, "chat", "channel", "read", "#general")
	for _, want := range []string{"operator@laptop: from the operator", "otter@laptop: from an agent"} {
		if !strings.Contains(out, want) {
			t.Errorf("read does not show %q:\n%s", want, out)
		}
	}
	if out := runCLI(t, app, "chat", "channel", "read", "general", "--limit", "1"); strings.Count(out, "\n") != 2 ||
		!strings.Contains(out, "from an agent") {
		t.Errorf("read --limit 1:\n%s", out)
	}
	if out := runCLI(t, app, "chat", "channel", "list"); !strings.HasPrefix(out, "#general\t2 message(s)\toperator@laptop\t") {
		t.Errorf("list: %q", out)
	}
}

// A channel is read in pages from the newest back: ten messages unless told
// otherwise, a first line when there is more, and the command for the next page.
func TestChatReadPages(t *testing.T) {
	app, _ := chatApp(t)
	read := func(t *testing.T, args ...string) string {
		t.Helper()
		out, err := run(t, app, "chat", append([]string{"channel", "read", "#general"}, args...)...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	runCLI(t, app, "chat", "channel", "create", "#general")
	send := func(n int) { // past `message send`, which takes 30 a minute
		t.Helper()
		if _, err := app.Chat.Append(t.Context(), domain.ChatMessage{ID: fmt.Sprint(n), Channel: "general",
			Agent: "otter", Machine: "laptop", SentAt: time.Now(), Body: fmt.Sprintf("body-%02d.", n)}); err != nil {
			t.Fatal(err)
		}
	}
	for n := 1; n <= 10; n++ {
		send(n)
	}
	if out := read(t); strings.HasPrefix(out, "#") || strings.Contains(out, "--offset") ||
		!strings.Contains(out, "body-01.") {
		t.Errorf("a channel shown whole says there is more:\n%s", out)
	}
	for n := 11; n <= 35; n++ {
		send(n)
	}
	for _, tc := range []struct {
		name        string
		args        []string
		top, next   string
		first, last int
	}{
		{name: "default", top: "25 older message(s)", next: "--offset 10 --limit 20", first: 26, last: 35},
		{name: "next page", args: []string{"--offset", "10", "--limit", "20"},
			top: "5 older and 10 newer message(s)", next: "--offset 30 --limit 20", first: 6, last: 25},
		{name: "last page", args: []string{"--offset", "30", "--limit", "20"},
			top: "30 newer message(s)", first: 1, last: 5},
		{name: "own limit is kept", args: []string{"--limit", "3"},
			top: "32 older message(s)", next: "--offset 3 --limit 3", first: 33, last: 35},
		{name: "past the end", args: []string{"--offset", "99"}, top: "35 newer message(s)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := read(t, tc.args...)
			top, rest, _ := strings.Cut(out, "\n")
			if !strings.HasPrefix(top, "# #general has "+tc.top+" from the last 7 days") {
				t.Errorf("first line = %q, want it to name %q", top, tc.top)
			}
			body, steps, _ := strings.Cut(rest, "Next steps:")
			for n := 1; n <= 35; n++ {
				if got, want := strings.Contains(body, fmt.Sprintf("body-%02d.", n)), n >= tc.first && n <= tc.last; got != want {
					t.Errorf("message %d shown = %v, want %v", n, got, want)
				}
			}
			if tc.next == "" {
				if strings.Contains(steps, "--offset") {
					t.Errorf("offers a page that does not exist:\n%s", steps)
				}
			} else if !strings.Contains(steps, "`hap chat channel read \"#general\" "+tc.next+"`") {
				t.Errorf("no next page %q in:\n%s", tc.next, steps)
			}
			if tc.first == 0 && !strings.Contains(body, "that far back") {
				t.Errorf("an empty page does not say so:\n%s", body)
			}
		})
	}
	wantRefusal(t, app, "--offset takes", "channel", "read", "#general", "--offset", "-1")
	wantRefusal(t, app, "--limit takes", "channel", "read", "#general", "--limit", "0")

	// The line at the top is output, not a hint.
	if out := runCLI(t, app, "chat", "channel", "read", "#general"); !strings.HasPrefix(out, "# #general has 25 older") ||
		strings.Contains(out, "Next steps:") {
		t.Errorf("without hints:\n%s", out)
	}
}

func TestChatRefusesAnotherSender(t *testing.T) {
	app, _ := chatApp(t)
	runCLI(t, app, "chat", "channel", "create", "#general")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	for _, from := range []string{"beaver@laptop", "otter@desktop", "operator@laptop"} {
		wantRefusal(t, app, "runs as otter@laptop", "message", "send", "from:"+from+";to:#general", "hi")
	}
	wantRefusal(t, app, "no direct messages", "message", "send", "to:beaver@laptop", "hi")
	wantRefusal(t, app, "there is no channel #ops", "message", "send", "to:#ops", "hi")
	wantRefusal(t, app, "there is no channel #ops", "channel", "read", "#ops")
	wantRefusal(t, app, "starts a shell comment", "channel", "read")
	if out := runCLI(t, app, "chat", "channel", "read", "#general"); !strings.Contains(out, "no messages") {
		t.Errorf("a refused message was stored:\n%s", out)
	}
}

// A pane nobody can vouch for must not be signed as the operator: a reader
// would act on that.
func TestChatRefusesAnUnidentifiablePane(t *testing.T) {
	app, st := chatApp(t)
	runCLI(t, app, "chat", "channel", "create", "#general")
	// A plain shell pane, on a fresh roster, IS the operator — even when a dead
	// agent's name is still filed under the pane id herdr has reused.
	if _, err := st.EnsureAgentName(context.Background(), "w1:p7"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p7")
	if out := runCLI(t, app, "chat", "message", "send", "to:#general", "hi"); !strings.Contains(out, "as operator@laptop") {
		t.Errorf("a shell pane was signed as: %q", out)
	}
	app.Clock = func() time.Time { return time.Now().Add(time.Hour) } // the roster is stale
	t.Setenv("HERDR_PANE_ID", "w1:p9")
	wantRefusal(t, app, "cannot tell which agent", "message", "send", "to:#general", "hi")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if out := runCLI(t, app, "chat", "message", "send", "to:#general", "hi"); !strings.Contains(out, "as otter@laptop") {
		t.Errorf("a named agent on a stale roster was signed as: %q", out)
	}
}

// An agent that has just started is missing from a fresh roster, exactly like a
// plain shell. Outside herdr there is no roster to wait for, and it may post as
// the operator.
func TestChatDoesNotSignAnUnlistedAgentAsTheOperator(t *testing.T) {
	app, _ := chatApp(t)
	runCLI(t, app, "chat", "channel", "create", "#general")
	for _, marker := range []string{"CLAUDECODE", "CODEX_THREAD_ID", "ANTIGRAVITY_CONVERSATION_ID"} {
		t.Run(marker, func(t *testing.T) {
			t.Setenv(marker, "1")
			send := []string{"message", "send", "to:#general", "hi"}
			if out := runCLI(t, app, "chat", send...); !strings.Contains(out, "as operator@laptop") {
				t.Errorf("an agent outside herdr was signed as: %q", out)
			}
			t.Setenv("HERDR_ENV", "1")
			t.Setenv("HERDR_PANE_ID", "w1:p7")
			wantRefusal(t, app, marker, send...)
			wantRefusal(t, app, marker, "channel", "stream", "#general")
			if out := runCLI(t, app, "chat", "channel", "read", "#general"); !strings.Contains(out, "hi") {
				t.Errorf("reading needs no name, yet: %q", out)
			}
			t.Setenv("HERDR_PANE_ID", "w1:p1")
			if out := runCLI(t, app, "chat", send...); !strings.Contains(out, "as otter@laptop") {
				t.Errorf("a listed agent was signed as: %q", out)
			}
		})
	}
}

// The orchestrator's is the voice other agents follow. HAP_ACTOR sets Author in
// any pane; only the pane the daemon recorded may sign with it.
func TestOnlyTheOrchestratorsPanePostsAsTheOrchestrator(t *testing.T) {
	app, _ := chatApp(t)
	runCLI(t, app, "chat", "channel", "create", "#general")
	send := []string{"message", "send", "to:#general", "hi"}

	app.Author = domain.OrchestratorAuthor // what HAP_ACTOR=orchestrator does
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if out := runCLI(t, app, "chat", send...); !strings.Contains(out, "as otter@laptop") {
		t.Errorf("an agent claiming to be the orchestrator was signed as: %q", out)
	}
	for _, pane := range []string{"", "w1:p7"} {
		t.Setenv("HERDR_PANE_ID", pane)
		wantRefusal(t, app, "HAP_ACTOR", send...)
	}

	app.InOrchestratorPane = true
	t.Setenv("HERDR_PANE_ID", "w1:p9") // not in the roster, on purpose
	if out := runCLI(t, app, "chat", send...); !strings.Contains(out, "as "+domain.OrchestratorAgentName+"@laptop") {
		t.Errorf("the orchestrator was signed as: %q", out)
	}
}

// `env -u HERDR_PANE_ID` in an agent's pane is not the operator's terminal.
func TestDroppingThePaneIDDoesNotMakeAnAgentTheOperator(t *testing.T) {
	app, _ := chatApp(t)
	runCLI(t, app, "chat", "channel", "create", "#general")
	t.Setenv("HERDR_ENV", "1")
	wantRefusal(t, app, "without HERDR_PANE_ID", "message", "send", "to:#general", "hi")
}

func TestASenderInALoopIsStopped(t *testing.T) {
	app, st := chatApp(t)
	runCLI(t, app, "chat", "channel", "create", "#general")
	for i := range 30 {
		if _, err := app.Chat.Append(context.Background(), domain.ChatMessage{ID: fmt.Sprint(i), Channel: "general",
			Agent: "otter", Machine: "laptop", NodeID: st.NodeID(), SentAt: time.Now(), Body: "again"}); err != nil {
			t.Fatal(err)
		}
	}
	runCLI(t, app, "chat", "message", "send", "to:#general", "somebody else may")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	wantRefusal(t, app, "in the last minute", "message", "send", "to:#general", "again")
}

func TestChatStreamResumesAndSkipsTheReadersOwnMessages(t *testing.T) {
	app, _ := chatApp(t)
	runCLI(t, app, "chat", "channel", "create", "#general")
	runCLI(t, app, "chat", "channel", "create", "#ops")
	runCLI(t, app, "chat", "message", "send", "to:#general", "old")
	runCLI(t, app, "chat", "message", "send", "to:#ops", "elsewhere")
	runCLI(t, app, "chat", "message", "send", "to:#general", "one\ntwo")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	runCLI(t, app, "chat", "message", "send", "to:#general", "mine")

	stream := func(args ...string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		var out bytes.Buffer
		if err := cli.Run(ctx, app, &out, "chat", append([]string{"channel", "stream", "#general"}, args...)); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	if out := stream(); out != "# hap chat channel stream #general head=4\n" {
		t.Errorf("a fresh stream replayed something:\n%s", out)
	}
	out := stream("--resume", "1")
	if !strings.Contains(out, `: one\ntwo`+"\n") {
		t.Errorf("resume did not replay the message on one line:\n%s", out)
	}
	for _, not := range []string{": old", "elsewhere", "mine"} {
		if strings.Contains(out, not) {
			t.Errorf("stream printed %q:\n%s", not, out)
		}
	}
	if out := stream("--resume", "1", "--include-self"); !strings.Contains(out, "mine") {
		t.Errorf("--include-self left the reader's message out:\n%s", out)
	}
	if out := stream("--resume", "99"); !strings.Contains(out, "# reset resume=99 head=4") {
		t.Errorf("a cursor past the head was waited on:\n%s", out)
	}
}

// Using a channel is joining it; leaving is remembered until the agent posts.
func TestChatMembershipFollowsUse(t *testing.T) {
	app, _ := chatApp(t)
	ctx := context.Background()
	runCLI(t, app, "chat", "channel", "create", "#general")
	in := func() bool {
		m, err := app.Chat.Members(ctx, "general")
		if err != nil {
			t.Fatal(err)
		}
		_, ok := m["w1:p1"]
		return ok
	}
	if m, _ := app.Chat.Members(ctx, "general"); len(m) != 0 {
		t.Errorf("the operator joined a channel: %v", m)
	}
	wantRefusal(t, app, "only an agent is in a channel", "channel", "leave", "#general")

	t.Setenv("HERDR_PANE_ID", "w1:p1")
	if out := runCLI(t, app, "chat", "channel", "leave", "#general"); !strings.Contains(out, "you were not in") {
		t.Errorf("leave before joining = %q", out)
	}
	runCLI(t, app, "chat", "channel", "read", "#general")
	if in() {
		t.Error("reading undid a leave")
	}
	runCLI(t, app, "chat", "message", "send", "to:#general", "back")
	if !in() {
		t.Error("posting did not join")
	}
	if out := runCLI(t, app, "chat", "channel", "leave", "general"); !strings.Contains(out, "left #general") || in() {
		t.Errorf("leave = %q, still in = %v", out, in())
	}
}

// An agent that read the channel by itself needs no wake for what it saw.
func TestChatReadDropsTheWakesItShows(t *testing.T) {
	app, _ := chatApp(t)
	ctx := context.Background()
	runCLI(t, app, "chat", "channel", "create", "#general")
	runCLI(t, app, "chat", "message", "send", "to:#general", "@otter one")
	runCLI(t, app, "chat", "message", "send", "to:#general", "@otter two")
	pend := func() (n int) {
		w, err := app.Chat.PendingWakes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(w)
	}
	if err := app.Chat.RecordScan(ctx, 2, []domain.ChatWake{
		{Seq: 1, Channel: "general", AgentID: "w1:p1"}, {Seq: 2, Channel: "general", AgentID: "w1:p1"}}); err != nil {
		t.Fatal(err)
	}
	runCLI(t, app, "chat", "channel", "read", "#general") // the operator
	if pend() != 2 {
		t.Fatal("somebody else's read dropped the agent's wakes")
	}
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	runCLI(t, app, "chat", "channel", "read", "#general", "--limit", "1")
	if pend() != 1 {
		t.Errorf("%d wakes left after seeing one of two messages, want 1", pend())
	}
}

// Paging back settles what the page showed, not the newer mentions it skipped.
func TestChatReadOfAnOlderPageKeepsNewerWakes(t *testing.T) {
	app, _ := chatApp(t)
	runCLI(t, app, "chat", "channel", "create", "#general")
	runCLI(t, app, "chat", "message", "send", "to:#general", "@otter one")
	runCLI(t, app, "chat", "message", "send", "to:#general", "@otter two")
	if err := app.Chat.RecordScan(t.Context(), 2, []domain.ChatWake{
		{Seq: 1, Channel: "general", AgentID: "w1:p1"}, {Seq: 2, Channel: "general", AgentID: "w1:p1"}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	runCLI(t, app, "chat", "channel", "read", "#general", "--offset", "1", "--limit", "1")
	if w, err := app.Chat.PendingWakes(t.Context()); err != nil || len(w) != 1 || w[0].Seq != 2 {
		t.Errorf("wakes left = %+v, %v; want only the newer one", w, err)
	}
}

// The orchestrator's wakes are kept under its name; one from before hap adopted
// the session waits under its pane until the daemon next looks.
func TestTheOrchestratorsReadDropsItsWakes(t *testing.T) {
	app, _ := chatApp(t)
	runCLI(t, app, "chat", "channel", "create", "#general")
	runCLI(t, app, "chat", "message", "send", "to:#general", "@orchestrator@laptop")
	if err := app.Chat.RecordScan(t.Context(), 1, []domain.ChatWake{
		{Seq: 1, Channel: "general", AgentID: domain.OrchestratorAgentName},
		{Seq: 1, Channel: "general", AgentID: "w1:p9"}}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_PANE_ID", "w1:p9")
	app.InOrchestratorPane = true
	runCLI(t, app, "chat", "channel", "read", "#general")
	if w, err := app.Chat.PendingWakes(t.Context()); err != nil || len(w) != 0 {
		t.Errorf("wakes left after its own read: %+v, %v", w, err)
	}
}

func TestTheRelayPasswordIsNeverPrinted(t *testing.T) {
	app, _ := chatApp(t)
	runCLI(t, app, "config", "set", "database.libsql_url", "libsql://hap.example.com")
	runCLI(t, app, "config", "set", "database.engine", "libsql")
	out := runCLI(t, app, "config", "set", "chat.turn_password", "hunter2") + runCLI(t, app, "config", "fields")
	if strings.Contains(out, "hunter2") {
		t.Errorf("printed:\n%s", out)
	}
}

// The operator learns what leaves the machine from whichever command starts it.
func TestTurningChatOnSaysWhatItSends(t *testing.T) {
	app, _ := chatApp(t) // chat is on, the database local
	var notes bytes.Buffer
	defer cli.SetDeprecationOutput(&notes)()
	said := func(args ...string) bool {
		notes.Reset()
		runCLI(t, app, "config", append([]string{"set"}, args...)...)
		return strings.Contains(notes.String(), config.DefaultChatStunURL)
	}
	if said("chat.enabled", "true") {
		t.Errorf("a local chat announced: %s", notes.String())
	}
	runCLI(t, app, "config", "set", "database.libsql_url", "libsql://hap.example.com")
	if !said("database.engine", "libsql") {
		t.Errorf("sharing the database with chat on said only: %s", notes.String())
	}
	if !said("chat.enabled", "true") {
		t.Errorf("turning chat on said only: %s", notes.String())
	}
	if said("chat.enabled", "false") {
		t.Errorf("turning chat off announced: %s", notes.String())
	}
}
