package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/chatlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/chatmesh/webrtc"
	"github.com/0xGosu/herdr-auto-pilot/internal/control"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsql"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsql/hranafake"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsqlreplica"
)

// newChatNode is a whole daemon on its own replica of srv, with an idle claude
// agent named otter in #general.
func newChatNode(t *testing.T, srv *hranafake.Server, id, label string) *chatHarness {
	t.Helper()
	ctx, dir := t.Context(), t.TempDir()
	path := filepath.Join(dir, "hap.db")
	opts := store.Options{NodeID: id, Engine: store.EngineLibSQL, Migrate: true, AgentLockDir: dir,
		IDs: store.NewTimeOrderedIDs(store.NodeBits(id), nil)}
	writes := make(chan struct{}, 1)
	remote := libsql.Options{URL: "https://fake.invalid", Transport: srv}
	r, err := libsqlreplica.Open(ctx, libsqlreplica.Options{Path: path, DSN: store.SQLiteDSN(path), NodeID: id, Remote: remote,
		OnWrite: func() {
			select {
			case writes <- struct{}{}:
			default:
			}
		},
		PrepareServer: func(_ context.Context, remote *libsql.DB) error {
			_, err := store.OpenDB(remote.DB(), opts)
			return err
		}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenDB(r.DB(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close(); r.Close() })
	if err := r.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	log := chatlog.InStateDir(dir)
	t.Cleanup(func() { _ = log.Close() })
	if err := st.AssignAgentName(ctx, "p1", "otter"); err != nil {
		t.Fatal(err)
	}
	if err := log.Join(ctx, "general", "p1", "t-p1", false); err != nil {
		t.Fatal(err)
	}
	fl := &fakeLLM{}
	h := newHarnessCore(t, "[chat]\nenabled = true\nstun_urls = []\n[database]\nnode_label = \""+label+"\"\n",
		func(f *fakeHerdr) ports.HerdrPort {
			f.setPane(claudeModePane("⏸ manual mode on"))
			f.setAgents([]domain.AgentTransition{{AgentID: "p1", PaneID: "p1", TerminalID: "t-p1", AgentType: "claude", Status: "idle"}})
			return f
		}, fl, fl, func(ports.StorePort) ports.StorePort { return st }, func(o *Options) {
			o.Chat, o.ChatTransport, o.NodeLabel = log, webrtc.New(), label
			o.FleetSync, o.FleetWrites, o.FleetSyncInterval = r, writes, 200*time.Millisecond
		})
	h.raw = st
	return &chatHarness{harness: h, log: log}
}

func (h *chatHarness) post(body string) {
	h.t.Helper()
	cfg, _, _ := h.daemon.snapshot()
	if _, err := h.log.Append(h.t.Context(), domain.ChatMessage{ID: chatlog.NewID(), Channel: "general", Agent: "otter",
		Machine: cfg.Database.NodeLabel, NodeID: h.raw.NodeID(), SentAt: time.Now(), Body: body}); err != nil {
		h.t.Fatal(err)
	}
	if err := control.Nudge(h.t.Context(), h.ctlPath, control.KindChat); err != nil {
		h.t.Fatal(err)
	}
}

// Two whole daemons that share nothing but a libsql server: they find each
// other through it, talk directly, and a mention made on one machine wakes an
// agent on the other.
func TestTwoDaemonsChatAcrossMachines(t *testing.T) {
	srv, err := hranafake.New(filepath.Join(t.TempDir(), "server.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	a := newChatNode(t, srv, "aaaaaaaaaaaaaaaa", "laptop")
	b := newChatNode(t, srv, "bbbbbbbbbbbbbbbb", "server")

	b.post("@otter@laptop please review")
	waitFor(t, 20*time.Second, func() bool { m, _ := a.log.Latest(t.Context(), "general", 9); return len(m) == 1 })
	waitFor(t, 5*time.Second, func() bool { return len(a.herdr.sentInputs()) == 1 })
	if got := a.herdr.sentInputs()[0]; !strings.Contains(got, "#general by otter@server") || strings.Contains(got, "review") {
		t.Errorf("the wake reads %q", got)
	}
	a.post("done")
	waitFor(t, 5*time.Second, func() bool { m, _ := b.log.Latest(t.Context(), "general", 9); return len(m) == 2 })
	if got := b.herdr.sentInputs(); len(got) != 0 {
		t.Errorf("the other machine's otter was woken too: %q", got)
	}

	want := "server: connected (direct)"
	waitFor(t, 5*time.Second, func() bool { l := a.daemon.chatHealth().Lines(); return len(l) == 1 && l[0] == want })

	// Bodies went straight across: none was left with the server.
	if held, err := a.raw.HeldChat(t.Context(), 9); err != nil || len(held) != 0 {
		t.Errorf("in the database: %v %v", held, err)
	}
}

func TestChatStatusSaysHowToReachOtherMachines(t *testing.T) {
	h := newChatHarness(t, chatCfg)
	got := strings.Join(h.daemon.chatHealth().Lines(), "\n")
	for _, want := range []string{"this machine only", `database.engine is "sqlite"`, "hap config set database.engine libsql", "libsql_url"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing from:\n%s", want, got)
		}
	}
	h = newChatHarness(t, "")
	if l := h.daemon.chatHealth().Lines(); l != nil {
		t.Errorf("chat is off, yet status says %q", l)
	}
}
