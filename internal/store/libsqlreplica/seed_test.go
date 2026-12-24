package libsqlreplica_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/store"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsql"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsql/hranafake"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsqlreplica"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/turso"
)

// farServer is a server whose every answer takes delay, watching what a seed
// asks of it.
type farServer struct {
	*hranafake.Server
	delay time.Duration
	// alone refuses a page asked for while another is being answered.
	alone bool

	mu       sync.Mutex
	inFlight int
	most     int
	before   []string // requests before the first page
	pages    []string // page requests in the order they were asked
}

func (f *farServer) Pipeline(ctx context.Context, base string, req libsql.PipelineRequest) (libsql.PipelineResponse, error) {
	sql := ""
	if len(req.Requests) > 0 && req.Requests[0].Stmt != nil {
		sql = req.Requests[0].Stmt.SQL
	}
	page := strings.Contains(sql, "WHERE rowid > ?")
	f.mu.Lock()
	crowded := false
	if page {
		f.pages = append(f.pages, sql)
		crowded = f.alone && f.inFlight > 0
		f.inFlight++
		f.most = max(f.most, f.inFlight)
	} else if len(f.pages) == 0 {
		f.before = append(f.before, sql)
	}
	f.mu.Unlock()
	if page {
		defer func() {
			f.mu.Lock()
			f.inFlight--
			f.mu.Unlock()
		}()
	}
	time.Sleep(f.delay)
	if crowded {
		return libsql.PipelineResponse{}, errors.New("request timed out")
	}
	return f.Server.Pipeline(ctx, base, req)
}

// seedFrom seeds a new replica over far the way the daemon does, and returns
// it with the progress it reported.
func seedFrom(t *testing.T, far *farServer) (*libsqlreplica.DB, []libsqlreplica.SeedProgress) {
	t.Helper()
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "hap.db")
	opts := store.Options{NodeID: nodeB, Engine: store.EngineLibSQL, IDs: store.NewTimeOrderedIDs(store.NodeBits(nodeB), nil)}
	var got []libsqlreplica.SeedProgress
	r, err := libsqlreplica.Open(ctx, libsqlreplica.Options{Path: path, DSN: store.SQLiteDSN(path), NodeID: nodeB,
		Remote:   libsql.Options{URL: "https://fake.invalid", Transport: far},
		Progress: func(p libsqlreplica.SeedProgress) { got = append(got, p) },
		PrepareServer: func(ctx context.Context, remote *libsql.DB) error {
			st, err := store.OpenDB(remote.DB(), opts)
			if err != nil {
				return err
			}
			return turso.PrepareSharedSchema(ctx, remote, st, time.Now)
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	local := opts
	local.Migrate = true
	if _, err := store.OpenDB(r.DB(), local); err != nil {
		t.Fatal(err)
	}
	if err := r.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	if err := r.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	return r, got
}

const seededOperators = 2500 // more than two pages

func fleetWithRows(t *testing.T) *hranafake.Server {
	t.Helper()
	srv := newServer(t)
	newNode(t, srv, nodeA) // creates the schema
	if _, err := onlineHandle(t, srv).DB().Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO operator (id, label) SELECT 'op' || i, 'l' || i FROM n`, seededOperators); err != nil {
		t.Fatal(err)
	}
	return srv
}

func countOperators(t *testing.T, r *libsqlreplica.DB) (n int) {
	t.Helper()
	if err := r.DB().QueryRow(`SELECT COUNT(*) FROM operator WHERE id GLOB 'op[0-9]*'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestASeedOverAFarServerAsksLittleAndReportsItsProgress: a round trip to a far
// server is a quarter of a second, so what a first start asks one request at a
// time is what an operator waits for. A schema check that asked per column took
// 57 of them, unseen against a server next door.
func TestASeedOverAFarServerAsksLittleAndReportsItsProgress(t *testing.T) {
	far := &farServer{Server: fleetWithRows(t), delay: 5 * time.Millisecond}
	r, got := seedFrom(t, far)
	if n := countOperators(t, r); n != seededOperators {
		t.Fatalf("seeded %d rows, want %d", n, seededOperators)
	}
	if len(far.before) > 12 {
		t.Errorf("%d requests before the first row, want at most 12:\n%s", len(far.before), strings.Join(far.before, "\n"))
	}
	if far.most < 2 {
		t.Error("the tables were downloaded one at a time")
	}
	// A clock read before its row would call a stale row current.
	for i, q := range far.pages {
		if !strings.Contains(q, "hap_clock") {
			continue
		}
		for _, later := range far.pages[i:] {
			if !strings.Contains(later, "hap_clock") {
				t.Fatalf("a table was read after the clocks: %s", later)
			}
		}
		break
	}
	last := map[libsqlreplica.SeedPhase]libsqlreplica.SeedProgress{}
	var order []libsqlreplica.SeedPhase
	for _, p := range got {
		prev, seen := last[p.Phase]
		if !seen {
			order = append(order, p.Phase)
		}
		if p.Done < prev.Done || p.Done > p.Total {
			t.Fatalf("progress went from %+v to %+v", prev, p)
		}
		last[p.Phase] = p
	}
	if fmt.Sprint(order) != "[connecting copying saving]" {
		t.Errorf("phases = %v", order)
	}
	for _, phase := range []libsqlreplica.SeedPhase{libsqlreplica.SeedCopying, libsqlreplica.SeedSaving} {
		if p := last[phase]; p.Total < seededOperators || p.Done != p.Total {
			t.Errorf("%s ended at %d of %d", phase, p.Done, p.Total)
		}
	}
}

// TestASeedFallsBackToOneTableAtATime: downloads sharing a slow link can each
// outlast the request timeout, and would again on every retry.
func TestASeedFallsBackToOneTableAtATime(t *testing.T) {
	far := &farServer{Server: fleetWithRows(t), delay: 5 * time.Millisecond, alone: true}
	r, _ := seedFrom(t, far)
	if far.most < 2 {
		t.Fatal("nothing was refused, so nothing was tested")
	}
	if n := countOperators(t, r); n != seededOperators {
		t.Fatalf("seeded %d rows, want %d", n, seededOperators)
	}
}
