package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
)

const importNode = "0123456789abcdef"

func addAudit(t *testing.T, st *store.Store, trigger string, at time.Time) {
	t.Helper()
	if _, err := st.AppendAudit(context.Background(), domain.AuditRecord{AgentID: "1", Trigger: trigger,
		SituationType: domain.SituationIdle, Action: "noop", Status: "auto", CreatedAt: at}); err != nil {
		t.Fatal(err)
	}
}

// seedLocal gives a machine a local sqlite history of n audit rows.
func seedLocal(t *testing.T, p config.Paths, n int) {
	t.Helper()
	st, err := store.Open(p.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for i := range n {
		addAudit(t, st, "local", time.Now().Add(-time.Hour+time.Duration(i)*time.Second))
	}
}

// startNode does what the daemon's boot does to the libsql store, up to the
// import, then runs during, pushes when the server is there, and stops. It
// returns how many audit rows of each trigger the node then has.
func startNode(t *testing.T, p config.Paths, during func(st *store.Store)) map[string]int {
	t.Helper()
	ctx := context.Background()
	cfg, err := config.Load(p.File())
	if err != nil {
		t.Fatal(err)
	}
	nodeID, err := store.LoadNodeID(p.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	db, err := openLibSQL(ctx, p, cfg, nodeID, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	st, err := store.OpenDB(db.DB(), store.Options{NodeID: nodeID, Engine: store.EngineLibSQL,
		IDs: store.NewTimeOrderedIDs(store.NodeBits(nodeID), nil), AgentLockDir: filepath.Join(p.StateDir, "locks")})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	seeded, err := prepareLibSQL(ctx, p, cfg, db, st, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	importIntoReplica(ctx, p, cfg, db, st, seeded)
	if during != nil {
		during(st)
	}
	if !cfg.Database.SyncPaused {
		_ = db.Push() // fails while the server is down, as the daemon's would
	}
	log, err := st.AuditLog(ctx, 1000)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int{}
	for _, a := range log {
		got[a.Trigger]++
	}
	return got
}

func setLibSQL(t *testing.T, p config.Paths, edit func(d *config.Database)) {
	t.Helper()
	cfg, err := config.Load(p.File())
	if err != nil {
		t.Fatal(err)
	}
	edit(&cfg.Database)
	if err := config.Save(p.File(), cfg); err != nil {
		t.Fatal(err)
	}
}

func owedPath(p config.Paths) string { return filepath.Join(p.LibSQLDir(), importOwedFile) }

// TestFirstLibSQLStartImportsTheLocalHistoryOnce: the machine's history is in
// the shared store after its first start, for a rebuilt replica as for the
// original, and no later start adds it again.
func TestFirstLibSQLStartImportsTheLocalHistoryOnce(t *testing.T) {
	url := serveHrana(t)
	p := migratePaths(t, url, importNode)
	seedLocal(t, p, 20)
	for _, step := range []string{"first start", "restart"} {
		if got := startNode(t, p, nil); got["local"] != 20 {
			t.Fatalf("%s: %d local rows in the shared store, want 20", step, got["local"])
		}
	}
	if err := os.RemoveAll(p.LibSQLDir()); err != nil {
		t.Fatal(err)
	}
	if got := startNode(t, p, nil); got["local"] != 20 {
		t.Fatalf("after losing the replica: %d local rows, want 20", got["local"])
	}
	if _, err := os.Stat(owedPath(p)); !os.IsNotExist(err) {
		t.Errorf("a finished import is still marked as owed (%v)", err)
	}
}

// TestANodeWithItsOwnSharedHistoryIsNotImportedUnasked: someone who has been
// running on libsql, with an old local file still lying there, does not get its
// escalations back by upgrading. `hap migrate` adds it when they ask, once.
func TestANodeWithItsOwnSharedHistoryIsNotImportedUnasked(t *testing.T) {
	ctx := context.Background()
	url := serveHrana(t)
	p := migratePaths(t, url, importNode)
	startNode(t, p, func(st *store.Store) { addAudit(t, st, "live", time.Now()) })
	seedLocal(t, p, 20)
	if got := startNode(t, p, nil); got["local"] != 0 || got["live"] != 1 {
		t.Fatalf("rows after a start: %v, want only the live one", got)
	}
	for range 2 {
		var out bytes.Buffer
		if err := runMigrate(ctx, p, &out, []string{"--to", "libsql"}); err != nil {
			t.Fatalf("migrate: %v\n%s", err, out.String())
		}
	}
	if got := startNode(t, p, nil); got["local"] != 20 || got["live"] != 1 {
		t.Errorf("rows after asking twice: %v, want 20 local and 1 live", got)
	}
}

// TestADeferredImportStillHappens: the import could not run on the start that
// decided on it, and by the next one the node has made history of its own —
// which on its own reads as "not a newcomer, do not import".
func TestADeferredImportStillHappens(t *testing.T) {
	live := func(st *store.Store) { addAudit(t, st, "live", time.Now()) }
	for _, tc := range []struct {
		name        string
		break_, fix func(t *testing.T, p config.Paths, url string)
	}{
		{"server unreachable",
			func(t *testing.T, p config.Paths, _ string) {
				setLibSQL(t, p, func(d *config.Database) { d.LibSQLURL = "http://127.0.0.1:1" })
			},
			func(t *testing.T, p config.Paths, url string) {
				setLibSQL(t, p, func(d *config.Database) { d.LibSQLURL = url })
			}},
		{"sync paused",
			func(t *testing.T, p config.Paths, _ string) {
				setLibSQL(t, p, func(d *config.Database) { d.SyncPaused = true })
			},
			func(t *testing.T, p config.Paths, _ string) {
				setLibSQL(t, p, func(d *config.Database) { d.SyncPaused = false })
			}},
		{"unreadable local file",
			func(t *testing.T, p config.Paths, _ string) {
				if err := os.Rename(p.DBPath(), p.DBPath()+".good"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p.DBPath(), bytes.Repeat([]byte("not a database "), 100), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			func(t *testing.T, p config.Paths, _ string) {
				if err := os.Rename(p.DBPath()+".good", p.DBPath()); err != nil {
					t.Fatal(err)
				}
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url := serveHrana(t)
			p := migratePaths(t, url, importNode)
			startNode(t, p, nil) // seeds the replica, with nothing to import yet
			seedLocal(t, p, 20)
			tc.break_(t, p, url)
			if got := startNode(t, p, live); got["local"] != 0 || got["live"] != 1 {
				t.Fatalf("while deferred: %v, want only the live row", got)
			}
			tc.fix(t, p, url)
			if got := startNode(t, p, nil); got["local"] != 20 || got["live"] != 1 {
				t.Errorf("afterwards: %v, want 20 local and 1 live", got)
			}
		})
	}
}

// TestAStaleReplicaDoesNotImportTwice: the import is on the server — made from
// another state dir of the same node — and this replica was seeded before it.
func TestAStaleReplicaDoesNotImportTwice(t *testing.T) {
	url := serveHrana(t)
	p := migratePaths(t, url, importNode)
	startNode(t, p, nil)
	seedLocal(t, p, 20)
	other := migratePaths(t, url, importNode)
	b, err := os.ReadFile(p.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(other.DBPath(), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := startNode(t, other, nil); got["local"] != 20 {
		t.Fatalf("the other state dir imported %v", got)
	}
	if got := startNode(t, p, nil); got["local"] != 20 {
		t.Errorf("rows after the stale replica started: %v, want 20", got)
	}
}

// TestAnotherServerGetsTheHistoryToo: the replica still says "imported" after
// database.libsql_url moves, but it is the old server that was. The new one gets
// the local history on the first start there — unless this node already lives in
// it, which takes the operator's word as anywhere else.
func TestAnotherServerGetsTheHistoryToo(t *testing.T) {
	first, second, lived := serveHrana(t), serveHrana(t), serveHrana(t)
	p := migratePaths(t, first, importNode)
	seedLocal(t, p, 20)
	if got := startNode(t, p, nil); got["local"] != 20 {
		t.Fatalf("control: %v", got)
	}
	startNode(t, migratePaths(t, lived, importNode), func(st *store.Store) { addAudit(t, st, "live", time.Now()) })

	setLibSQL(t, p, func(d *config.Database) { d.LibSQLURL = second })
	for _, step := range []string{"first start", "restart"} {
		if got := startNode(t, p, nil); got["local"] != 20 {
			t.Errorf("%s on the new server: %v, want 20 local", step, got)
		}
	}
	setLibSQL(t, p, func(d *config.Database) { d.LibSQLURL = lived })
	if got := startNode(t, p, nil); got["local"] != 0 || got["live"] != 1 {
		t.Errorf("on a server this node already lives in: %v, want only its live row", got)
	}
}

// TestAMistypedServerDoesNotAskForTheImport: a node that lives in the shared
// store kept its old local file out of it. A start under a wrong URL cannot tell
// yet, and must not leave a mark that the next start takes for a decision.
func TestAMistypedServerDoesNotAskForTheImport(t *testing.T) {
	url := serveHrana(t)
	p := migratePaths(t, url, importNode)
	startNode(t, p, func(st *store.Store) { addAudit(t, st, "live", time.Now()) })
	seedLocal(t, p, 20)
	for _, u := range []string{url, "http://127.0.0.1:1", url} {
		setLibSQL(t, p, func(d *config.Database) { d.LibSQLURL = u })
		if got := startNode(t, p, nil); got["local"] != 0 || got["live"] != 1 {
			t.Errorf("under %s: %v, want only the live row", u, got)
		}
	}
}

// TestMigrateForceRestoresADeletedRule: a repeated `hap migrate --to libsql`
// leaves a rule deleted since the first copy alone, and --force brings it back
// to the SERVER, which is where the other machines look.
func TestMigrateForceRestoresADeletedRule(t *testing.T) {
	ctx := context.Background()
	url := serveHrana(t)
	p := migratePaths(t, url, importNode)
	local, err := store.Open(p.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	if err := local.UpsertSignature(ctx, domain.SignatureState{Signature: "sig-1", SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, UpdatedAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	local.Close()
	onServer := func() bool {
		found := false
		startNode(t, migratePaths(t, url, "0000000000000b0b"), func(st *store.Store) {
			sig, err := st.GetSignature(ctx, "sig-1")
			if err != nil {
				t.Fatal(err)
			}
			found = sig != nil
		})
		return found
	}
	for _, step := range []struct {
		args []string
		want bool
	}{{[]string{"--to", "libsql"}, true}, {[]string{"--to", "libsql"}, false}, {[]string{"--to", "libsql", "--force"}, true}} {
		var out bytes.Buffer
		if err := runMigrate(ctx, p, &out, step.args); err != nil {
			t.Fatalf("%v: %v\n%s", step.args, err, out.String())
		}
		if got := onServer(); got != step.want {
			t.Errorf("after %v: rule on the server = %v, want %v", step.args, got, step.want)
		}
		startNode(t, p, func(st *store.Store) {
			if sig, err := st.GetSignature(ctx, "sig-1"); err != nil {
				t.Fatal(err)
			} else if sig == nil {
				return
			}
			if _, err := st.DeleteSignature(ctx, "sig-1"); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// TestAServerChangeWhileTheNewOneIsDown: the history was imported into the old
// server. The new one is down on the first start there, and by the time it
// answers this node has made history of its own.
func TestAServerChangeWhileTheNewOneIsDown(t *testing.T) {
	first, second := serveHrana(t), serveHrana(t)
	p := migratePaths(t, first, importNode)
	seedLocal(t, p, 20)
	if got := startNode(t, p, nil); got["local"] != 20 {
		t.Fatalf("control: %v", got)
	}
	setLibSQL(t, p, func(d *config.Database) { d.LibSQLURL, d.SyncPaused = second, true })
	startNode(t, p, nil)
	// The daemon that ran meanwhile, once the server was back.
	startNode(t, migratePaths(t, second, importNode), func(st *store.Store) { addAudit(t, st, "live", time.Now()) })
	setLibSQL(t, p, func(d *config.Database) { d.SyncPaused = false })
	if got := startNode(t, p, nil); got["local"] != 20 || got["live"] != 1 {
		t.Errorf("on the new server: %v, want 20 local and 1 live", got)
	}
}
