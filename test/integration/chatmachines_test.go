//go:build integration

package integration

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/fakeherdr"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsql"
	"github.com/0xGosu/herdr-auto-pilot/internal/testutil"
)

// hapNode is one whole machine: the real binary with directories of its own,
// and a FAKE herdr, so the operator's own agents are never in reach.
type hapNode struct {
	t      *testing.T
	bin    string
	env    []string
	herdr  *fakeherdr.FakeCLI
	daemon *exec.Cmd
	log    string
}

func newHapNode(t *testing.T, bin, label string) *hapNode {
	t.Helper()
	dir, sock := t.TempDir(), testutil.SocketDir(t)
	srv, err := fakeherdr.NewServer(sock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	cli, err := fakeherdr.NewFakeCLI(dir)
	if err != nil {
		t.Fatal(err)
	}
	rule := strings.Repeat("─", 40)
	for _, err := range []error{
		cli.SetPaneContent("● Done.\n\n" + rule + "\n❯ \n" + rule + "\n  ⏸ manual mode on\n"),
		cli.SetAgentList(`{"result":{"agents":[{"agent":"claude","agent_status":"idle","pane_id":"w1:p1","workspace_id":"w1","terminal_id":"term-` + label + `"}]}}`),
		os.Mkdir(filepath.Join(dir, "config"), 0o700), os.Mkdir(filepath.Join(sock, "s"), 0o700),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	n := &hapNode{t: t, bin: bin, herdr: cli, log: filepath.Join(dir, "daemon.log")}
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "HERDR_") && !strings.HasPrefix(kv, "HAP_") && !strings.HasPrefix(kv, "XDG_") {
			n.env = append(n.env, kv)
		}
	}
	n.env = append(n.env, "HOME="+dir, "HERDR_PLUGIN_CONFIG_DIR="+filepath.Join(dir, "config"),
		"HERDR_PLUGIN_STATE_DIR="+filepath.Join(sock, "s"), "HERDR_SOCKET_PATH="+srv.SocketPath, "HERDR_BIN_PATH="+cli.BinPath)
	n.hap("config", "set", "database.node_label", label)
	return n
}

// try runs hap as the agent in pane w1:p1.
func (n *hapNode) try(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, n.bin, args...)
	cmd.Env = append(n.env, "HERDR_PANE_ID=w1:p1")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (n *hapNode) hap(args ...string) string {
	n.t.Helper()
	out, err := n.try(args...)
	if err != nil {
		n.t.Fatalf("hap %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (n *hapNode) start() {
	n.t.Helper()
	f, err := os.OpenFile(n.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		n.t.Fatal(err)
	}
	defer f.Close()
	n.daemon = exec.Command(n.bin, "daemon")
	n.daemon.Env, n.daemon.Stdout, n.daemon.Stderr = n.env, f, f
	if err := n.daemon.Start(); err != nil {
		n.t.Fatal(err)
	}
	n.t.Cleanup(n.stop)
}

func (n *hapNode) stop() {
	if n.daemon == nil {
		return
	}
	_ = n.daemon.Process.Signal(os.Interrupt)
	_ = n.daemon.Wait()
	n.daemon = nil
}

// until polls hap's output for a line matching re.
func (n *hapNode) until(within time.Duration, re string, args ...string) []string {
	n.t.Helper()
	want, start := regexp.MustCompile(re), time.Now()
	var out string
	for time.Since(start) < within {
		out, _ = n.try(args...)
		if m := want.FindStringSubmatch(out); m != nil {
			n.t.Logf("%-28s after %4.1fs", re, time.Since(start).Seconds())
			return m
		}
		time.Sleep(500 * time.Millisecond)
	}
	logged, _ := os.ReadFile(n.log)
	n.t.Fatalf("hap %s never showed %q within %s:\n%s\ndaemon log:\n%s", strings.Join(args, " "), re, within, out, lastLines(string(logged), 25))
	return nil
}

// TestRealChatBetweenTwoMachines runs two real hap daemons that share nothing
// but a libsql server, and drives them through the CLI alone. The server must
// be DISPOSABLE — starting a daemon on it migrates its schema:
//
//	docker run --rm -p 127.0.0.1:8080:8080 ghcr.io/tursodatabase/libsql-server
//	HAP_LIBSQL_SCRATCH_URL=http://127.0.0.1:8080 go test -tags integration ./test/integration/ -run ChatBetween -v
//
// HAP_TEST_TURN_URL, _USERNAME and _PASSWORD add a relay. Both ends are on one
// host, so this cannot prove that two networks can reach each other.
func TestRealChatBetweenTwoMachines(t *testing.T) {
	url := os.Getenv("HAP_LIBSQL_SCRATCH_URL")
	if url == "" {
		t.Skip("HAP_LIBSQL_SCRATCH_URL not set (a DISPOSABLE server: this test writes hap's tables)")
	}
	bin := filepath.Join(t.TempDir(), "hap")
	if out, err := exec.Command("go", "build", "-tags", "vectors cpu", "-o", bin, "../../cmd/hap").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	run := fmt.Sprintf("%x", time.Now().Unix())
	a, b := newHapNode(t, bin, "laptop-"+run), newHapNode(t, bin, "server-"+run)
	channel := "#e2e-" + run

	// On the default local database: chat works here, and says what it lacks.
	if out := a.hap("config", "set", "chat.enabled", "true"); !strings.Contains(out, "database.engine libsql") {
		t.Errorf("turning chat on does not say how to reach other machines:\n%s", out)
	}
	if out, err := a.try("config", "set", "chat.turn_url", "turn:relay.example.com:3478"); err == nil || !strings.Contains(out, "database.libsql_url") {
		t.Errorf("a relay without a shared database: %v\n%s", err, out)
	}
	for _, n := range []*hapNode{a, b} {
		n.hap("config", "set", "database.libsql_url", url)
		if tok := os.Getenv("HAP_LIBSQL_SCRATCH_TOKEN"); tok != "" {
			n.hap("config", "set", "database.libsql_auth_token", tok)
		}
		n.hap("config", "set", "database.engine", "libsql")
		n.hap("config", "set", "chat.enabled", "true")
		for _, k := range []string{"url", "username", "password"} {
			if v := os.Getenv("HAP_TEST_TURN_" + strings.ToUpper(k)); v != "" {
				n.hap("config", "set", "chat.turn_"+k, v)
			}
		}
		n.start()
	}
	a.until(time.Minute, `server-`+run+`: connected \(\w+\)`, "status")

	a.until(30*time.Second, `ready|created|exists`, "chat", "channel", "create", channel)
	b.until(time.Minute, regexp.QuoteMeta(channel), "chat", "channel", "list")
	b.hap("chat", "message", "send", "to:"+channel, "hello from b")
	who := a.until(20*time.Second, `(\S+)@server-`+run+`: hello from b`, "chat", "channel", "read", channel)[1]

	a.hap("chat", "message", "send", "to:"+channel, "@"+who+"@server-"+run+" SECRETBODY please look")
	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(strings.Join(b.herdr.Calls(), "\n"), "You were mentioned in "+channel) {
		if time.Now().After(deadline) {
			t.Fatalf("b's agent was never woken; herdr calls:\n%s", strings.Join(b.herdr.Calls(), "\n"))
		}
		time.Sleep(200 * time.Millisecond)
	}
	if strings.Contains(strings.Join(b.herdr.Calls(), "\n"), "SECRETBODY") {
		t.Error("the message itself was typed into the pane")
	}

	// b is away; then a goes too, so only the database can hand the message on.
	server, err := libsql.Open(context.Background(), libsql.Options{URL: url, AuthToken: os.Getenv("HAP_LIBSQL_SCRATCH_TOKEN")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { server.Close() })
	held := func(want int) {
		t.Helper()
		start, n := time.Now(), -1
		for time.Since(start) < 100*time.Second {
			if err := server.DB().QueryRow(`SELECT count(*) FROM chat_held WHERE channel = ?`, channel[1:]).Scan(&n); err == nil && n == want {
				t.Logf("%d held on the server            after %4.1fs", want, time.Since(start).Seconds())
				return
			}
			time.Sleep(time.Second)
		}
		t.Fatalf("%d message(s) held on the server, want %d", n, want)
	}
	held(0)
	b.stop()
	a.hap("chat", "message", "send", "to:"+channel, "while you were away")
	held(1)
	a.stop()
	b.start()
	b.until(time.Minute, `while you were away`, "chat", "channel", "read", channel)
	held(0)

	// Past the hold window (by a's setting) the database no longer has it.
	b.stop()
	a.start()
	a.until(time.Minute, `chat:`, "status")
	a.hap("chat", "message", "send", "to:"+channel, "kept off the server")
	held(1)
	a.hap("config", "set", "chat.offline_hold_days", "0")
	a.stop()
	a.start()
	held(0)

	// Both back: a still has it and hands it over directly, and nothing arrives twice.
	b.start()
	b.until(2*time.Minute, `kept off the server`, "chat", "channel", "read", channel)
	b.hap("chat", "message", "send", "to:"+channel, "all caught up")
	a.until(20*time.Second, `all caught up`, "chat", "channel", "read", channel)
	for _, n := range []*hapNode{a, b} {
		out := n.hap("chat", "channel", "read", channel)
		if got := strings.Count(out, " "+channel+" "); got != 5 {
			t.Errorf("%d messages, want 5:\n%s", got, out)
		}
	}
	held(0)
}
