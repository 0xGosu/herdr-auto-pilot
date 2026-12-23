package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

// TestMigrateScopeListsMatchTheGuard pins migrate.go's two table lists to the
// ones TestEveryNodeOwnedStatementIsNodeScoped enforces the store against.
//
// The hazard is silent in both directions. A table that gains a node_id
// elsewhere and is not added to migrateNodeScoped comes over WHOLE, so an
// --all-nodes-worth of some other machine's rows lands in one machine's file
// with no sign that it happened; and one that stops being node-scoped but stays
// here is filtered on a column that no longer means what the filter assumes.
// migrateExplicitID is the same shape: a table dropped from it silently stops
// being given an id by the copy.
func TestMigrateScopeListsMatchTheGuard(t *testing.T) {
	copied := map[string]bool{}
	for _, st := range (&importer{dst: &Store{self: "node"}}).copySteps() {
		copied[st.table] = true
	}
	if len(copied) == 0 {
		t.Fatal("the copy list is empty; this test would prove nothing")
	}
	for table := range copied {
		if nodeScopedTables[table] != migrateNodeScoped[table] {
			t.Errorf("%s: nodeScopedTables=%v but migrateNodeScoped=%v — a copied table's node scope "+
				"must agree with the guard's, or a migration filters on the wrong thing",
				table, nodeScopedTables[table], migrateNodeScoped[table])
		}
		if explicitIDTables[table] != migrateExplicitID[table] {
			t.Errorf("%s: explicitIDTables=%v but migrateExplicitID=%v — a copied table's id scheme "+
				"must agree with the guard's, or the copy leaves its id to the database",
				table, explicitIDTables[table], migrateExplicitID[table])
		}
	}
	// Every table the guard knows as node-scoped or explicit-id must be either
	// copied or deliberately left behind. Iterating only the copy list above
	// cannot see a table missing from BOTH lists — which is exactly how
	// task_lists, the whole content of the sqlite task provider, was dropped.
	for _, guard := range []map[string]bool{nodeScopedTables, explicitIDTables} {
		for table := range guard {
			if copied[table] == (migrateNotCopied[table] != "") {
				t.Errorf("%s: copied=%v, deliberately-not-copied=%q — a table the guard knows must be exactly one",
					table, copied[table], migrateNotCopied[table])
			}
		}
	}
	// And the same over the REAL schema, so a new table that never made it
	// into the guard's lists is not invisible either.
	s, err := Open(filepath.Join(t.TempDir(), "herd-auto-prompter.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, err := s.db.Query(`SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`)
	if err != nil {
		t.Fatal(err)
	}
	var schema []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		schema = append(schema, name)
	}
	rows.Close()
	if len(schema) == 0 {
		t.Fatal("the schema listed no tables; this half would prove nothing")
	}
	inSchema := map[string]bool{}
	for _, table := range schema {
		inSchema[table] = true
		if copied[table] == (migrateNotCopied[table] != "") {
			t.Errorf("schema table %s: copied=%v, deliberately-not-copied=%q — decide which, or a migration "+
				"silently drops it", table, copied[table], migrateNotCopied[table])
		}
	}
	for table := range migrateNotCopied {
		if !inSchema[table] {
			t.Errorf("migrateNotCopied names %s, which the schema does not have", table)
		}
	}
	// And neither list may name a table the copy does not touch: an entry that
	// is never consulted reads as coverage it does not provide.
	for table := range migrateNodeScoped {
		if !copied[table] {
			t.Errorf("migrateNodeScoped names %s, which the copy list does not touch", table)
		}
	}
	for table := range migrateExplicitID {
		if !copied[table] {
			t.Errorf("migrateExplicitID names %s, which the copy list does not touch", table)
		}
	}
}

// migrateNotCopied names every table the copy list deliberately leaves behind,
// with why. TestMigrateScopeListsMatchTheGuard requires each schema table to be
// either copied or named here, so dropping a table is a decision, never an
// omission.
var migrateNotCopied = map[string]string{
	"agent_roster":            "republished from herdr's live listing within a minute",
	"agent_roster_tombstones": "retired roster rows' guards; the roster itself is not copied",
	"herdr_locations":         "machine-local herdr bookkeeping, re-derived by the daemon",
	"roster_meta":             "the roster's publish stamp, rewritten by the next publish",
	"nodes":                   "each node's heartbeat row, rewritten by its own daemon",
	"chat_signals":            "a connection attempt between two running daemons, dead within minutes",
	"chat_held":               "exists only on a shared store; the sender still has the message in chat.db",
	"legacy_imports":          "written by Migrate itself as the record of this copy",
}

// Node ids are 16 lowercase hex characters (store.nodeIDRE) — a readable
// label is REFUSED by OpenDB, which is the right call: the id is the key every
// row a node ever wrote is filed under.
const (
	nodeMine      = "aaaaaaaaaaaaaaaa"
	nodeTheirs    = "bbbbbbbbbbbbbbbb"
	nodeSource    = "cccccccccccccccc"
	nodeElsewhere = "dddddddddddddddd"
)

// sharedShapedStore opens a store with the SHARED database's shape — an id
// allocator and EngineTurso — on a plain sqlite file. It is the turso side of
// every test here: the sync engine is what makes a database remote, while what
// the copier sees is the allocator and the engine, both of which this has.
func sharedShapedStore(t *testing.T, path, nodeID string, node uint16) *Store {
	t.Helper()
	db, err := openRawSQLite(t, path)
	if err != nil {
		t.Fatal(err)
	}
	st, err := OpenDB(db, Options{NodeID: nodeID, Engine: EngineTurso, IDs: NewTimeOrderedIDs(node, nil),
		Migrate: true, AgentLockDir: filepath.Join(filepath.Dir(path), "locks-"+nodeID)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// seedHistory writes one of everything the copy list carries, plus the cross
// references that make the remapping observable, and returns the escalation's
// id so a caller can follow it.
func seedHistory(t *testing.T, s *Store, agentID string) (escalation int64) {
	t.Helper()
	ctx := context.Background()
	now := time.Now()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	d, err := s.RecordDecision(ctx, domain.DecisionRecord{Signature: "sig-" + agentID, SituationType: domain.SituationApproval,
		AgentType: "claude", ChosenAction: "yes", Source: domain.SourceOperator, CreatedAt: now})
	must(err)
	must(s.UpsertSignature(ctx, domain.SignatureState{Signature: "sig-" + agentID, SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, ConsecutiveConfirmations: 2, DecisionFloorID: d, UpdatedAt: now}))
	_, err = s.EnsureAgentName(ctx, agentID)
	must(err)
	esc, err := s.AppendAudit(ctx, domain.AuditRecord{DecisionID: d, AgentID: agentID, Trigger: "t",
		SituationType: domain.SituationApproval, Action: domain.AuditActionEscalated, Status: "escalated", CreatedAt: now})
	must(err)
	cID, err := s.InsertCorrection(ctx, domain.CorrectionRecord{AuditID: esc, CorrectedAction: "yes", CreatedAt: now})
	must(err)
	act, err := s.EnqueueAgentAction(ctx, domain.AgentAction{Kind: domain.AgentActionDeliverReply, Target: agentID,
		CorrectionID: cID, CreatedAt: now})
	must(err)
	if ok, _ := s.ClaimAgentAction(ctx, act, now); !ok {
		t.Fatal("claim")
	}
	if ok, _ := s.FinishAgentAction(ctx, act, domain.AgentActionDone, "", "", now); !ok {
		t.Fatal("finish")
	}
	_, err = s.RecordTaskReservation(ctx, domain.TaskReservation{SourcePath: "/l", TaskText: "task-" + agentID,
		AgentID: agentID, PaneID: agentID, AuditID: esc, ReservedAt: now})
	must(err)
	_, err = s.InsertKillEvent(ctx, domain.KillEvent{State: domain.KillStateActiveValue, CreatedAt: now})
	must(err)
	_, err = s.EnsureTaskList(ctx, s.self, "list-"+agentID, "agent-"+agentID, "# Tasks\n- [ ] task-"+agentID+"\n", now)
	must(err)
	return esc
}

// TestMigrateRoundTripPreservesRowsAndReferences is the feature's central
// claim: sqlite → shared → sqlite, and the history that comes home is the one
// that left, cross references included.
//
// The round trip is what discriminates. Either leg alone can pass on a copier
// that only works in the direction the automatic import already went — the
// return leg is the one with no allocator, where ids are assigned by the copy
// counting up from the destination's maximum rather than by an allocator.
func TestMigrateRoundTripPreservesRowsAndReferences(t *testing.T) {
	skipUnlessSQLite(t)
	ctx := context.Background()
	// Leg 1: this machine's local file into the shared database.
	homeDir := t.TempDir()
	home, err := Open(filepath.Join(homeDir, "herd-auto-prompter.db"))
	if err != nil {
		t.Fatal(err)
	}
	seedHistory(t, home, "1")
	self := home.self

	shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), self, 3)
	up, err := Migrate(ctx, MigrateOptions{Src: home, Dst: shared, SourceLabel: "local"})
	if err != nil {
		t.Fatalf("sqlite → turso: %v", err)
	}
	if up.Total == 0 {
		t.Fatal("the first leg copied nothing")
	}
	home.Close()

	// Leg 2: back out into a FRESH local file, as an operator leaving the
	// fleet would have.
	backDir := t.TempDir()
	// The destination file's own node id: Open reads it from beside the
	// database, and a fresh directory would mint a NEW one — under which none
	// of the rows just copied would be this node's.
	if err := os.WriteFile(filepath.Join(backDir, NodeIDFile), []byte(self+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	back, err := Open(filepath.Join(backDir, "herd-auto-prompter.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	down, err := Migrate(ctx, MigrateOptions{Src: shared, Dst: back, SourceLabel: "libsql://example"})
	if err != nil {
		t.Fatalf("turso → sqlite: %v", err)
	}

	// Row counts survive both legs, table by table: a table silently dropped
	// on the way back would otherwise only show up as a missing feature weeks
	// later.
	upBy := map[string]int{}
	for _, tc := range up.Tables {
		upBy[tc.Table] = tc.Rows
	}
	for _, tc := range down.Tables {
		if upBy[tc.Table] != tc.Rows {
			t.Errorf("%s: %d rows went up, %d came back", tc.Table, upBy[tc.Table], tc.Rows)
		}
	}
	if down.Total != up.Total {
		t.Errorf("round trip totals: %d up, %d back", up.Total, down.Total)
	}

	// And the references still point where they did, through TWO id
	// re-allocations.
	pending, err := back.PendingEscalations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 {
		t.Fatalf("pending escalations after the round trip = %d, want 1", len(pending))
	}
	esc := pending[0]
	if esc.NodeID != self {
		t.Errorf("escalation node = %q, want %q", esc.NodeID, self)
	}
	decs, err := back.DecisionsForSignature(ctx, "sig-1", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(decs) != 1 || esc.DecisionID != decs[0].ID {
		t.Errorf("escalation decision link = %d, want the surviving decision %+v", esc.DecisionID, decs)
	}
	sig, err := back.GetSignature(ctx, "sig-1")
	if err != nil || sig == nil {
		t.Fatalf("signature after the round trip = %v, %v", sig, err)
	}
	if sig.DecisionFloorID != decs[0].ID {
		t.Errorf("decision floor = %d, want the remapped %d", sig.DecisionFloorID, decs[0].ID)
	}
	cs, err := back.UnprocessedCorrections(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].AuditID != esc.ID {
		t.Errorf("correction = %+v, want one pointing at the escalation %d", cs, esc.ID)
	}
	rs, err := back.OpenTaskReservations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rs) != 1 || rs[0].AuditID != esc.ID {
		t.Errorf("task reservation = %+v, want one pointing at %d", rs, esc.ID)
	}
	// A database-backed checklist is the whole of the sqlite task provider's
	// state: every [[task_sources]] entry still names db://<node>/list-1, so a
	// copy that leaves the row behind reports success over a lost list.
	list, err := back.ReadTaskList(ctx, self, "list-1")
	if err != nil {
		t.Fatalf("the task list did not survive the round trip: %v", err)
	}
	if list.Content != "# Tasks\n- [ ] task-1\n" || list.AgentName != "agent-1" {
		t.Errorf("task list after the round trip = %+v", list)
	}
	// The returned ids are the plain ascending kind a sqlite file uses, not the
	// allocator's 63-bit ones: the copy assigned them, counting from the
	// destination's (empty) maximum. A leg that had simply carried the source's
	// ids across would fail here.
	if decs[0].ID > 1<<40 {
		t.Errorf("decision id %d looks allocated; a sqlite destination assigns its own", decs[0].ID)
	}
	// AUTOINCREMENT continues after the copied rows rather than colliding.
	next, err := back.RecordDecision(ctx, domain.DecisionRecord{Signature: "sig-1", SituationType: domain.SituationApproval,
		AgentType: "claude", ChosenAction: "yes", Source: domain.SourceOperator, CreatedAt: time.Now()})
	if err != nil {
		t.Fatalf("a write after the migration failed: %v", err)
	}
	if next <= decs[0].ID {
		t.Errorf("the next decision id %d is not above the copied %d — sqlite_sequence was left behind",
			next, decs[0].ID)
	}
}

// TestMigrateTakesThisNodesRowsButAllOfTheKnowledge is the node-scope decision
// from the doc comment, made observable: a shared database holds every node's
// rows, a local file belongs to one machine, and learned knowledge belongs to
// the fleet.
//
// The second node is what discriminates. Without it every scoping bug passes,
// because "this node's rows" and "all rows" are the same set.
func TestMigrateTakesThisNodesRowsButAllOfTheKnowledge(t *testing.T) {
	skipUnlessSQLite(t)
	ctx := context.Background()
	sharedPath := filepath.Join(t.TempDir(), "shared.db")
	mine := sharedShapedStore(t, sharedPath, nodeMine, 3)
	theirs := sharedShapedStore(t, sharedPath, nodeTheirs, 4)
	seedHistory(t, mine, "1")
	seedHistory(t, theirs, "2")

	scoped := migrateInto(t, mine, false)
	esc, err := scoped.PendingEscalations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The COUNT is the assertion. Copied rows are re-stamped as the
	// destination's node (see TestMigrateScopesToTheSourcesNodeNotTheDestinations),
	// so the node on the row proves nothing about which node it came from —
	// only that one of the two escalations in the shared database was left
	// behind does.
	if len(esc) != 1 {
		t.Fatalf("scoped migration brought %d escalations %+v, want only this node's", len(esc), esc)
	}
	// Knowledge is NOT scoped: signatures, embeddings, snapshots and decisions
	// carry no node_id by design, so rules graduate on the fleet's evidence.
	// Scoping them would be a silent downgrade of what the destination knows.
	for _, sig := range []string{"sig-1", "sig-2"} {
		got, err := scoped.GetSignature(ctx, sig)
		if err != nil || got == nil {
			t.Errorf("%s is missing after a scoped migration; learned knowledge is fleet-wide", sig)
		}
	}

	// --all-nodes takes the rest too.
	all := migrateInto(t, mine, true)
	esc, err = all.PendingEscalations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(esc) != 2 {
		t.Errorf("--all-nodes brought %d escalations, want both nodes'", len(esc))
	}
}

// TestMigrateScopesToTheSOURCEsNodeNotTheDestinations is the control that makes
// the scoping test above mean anything.
//
// Everywhere else in these tests the two stores share a node id, so filtering
// on the source's node and filtering on the destination's are the same
// predicate and every version passes. They are NOT the same in the case this
// feature was asked for: a machine that adopted the shared database takes its
// history back into a local file, and the destination is a fresh database whose
// node id need not be the one those rows were stamped with. Filtering on the
// destination's there selects nothing at all, and the migration reports success
// having copied an empty history.
func TestMigrateScopesToTheSourcesNodeNotTheDestinations(t *testing.T) {
	skipUnlessSQLite(t)
	ctx := context.Background()
	shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), nodeSource, 3)
	seedHistory(t, shared, "1")

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, NodeIDFile), []byte(nodeElsewhere+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst, err := Open(filepath.Join(dir, "herd-auto-prompter.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if dst.self == shared.self {
		t.Fatal("this test needs the two node ids to DIFFER, or it proves nothing")
	}
	rep, err := Migrate(ctx, MigrateOptions{Src: shared, Dst: dst, SourceLabel: "libsql://example"})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Total == 0 {
		t.Fatal("nothing was copied — the scope filtered on the destination's node, not the source's")
	}
	// The node-scoped rows specifically: knowledge would come over under
	// either predicate, so a total alone does not discriminate.
	var audits int
	if err := dst.db.QueryRowContext(ctx, `SELECT count(*) FROM audit_log`).Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits == 0 {
		t.Error("no audit rows arrived; the node-scoped tables were filtered on the wrong node")
	}
	// And they arrive stamped as the DESTINATION's node. The two halves are
	// deliberately asymmetric: the source's node says which rows are "mine to
	// take", the destination's says whose they are now. Stamping them with the
	// source's instead would copy a history that every operational query — all
	// of which filter node_id = self — then refuses to show, so the migration
	// would report success and `hap escalations` would be empty.
	var stamped string
	if err := dst.db.QueryRowContext(ctx, `SELECT node_id FROM audit_log LIMIT 1`).Scan(&stamped); err != nil {
		t.Fatal(err)
	}
	if stamped != dst.self {
		t.Errorf("audit row node = %q, want the destination's %q — the copy would be invisible to it",
			stamped, dst.self)
	}
	// The surface an operator actually looks at, not just the table.
	esc, err := dst.PendingEscalations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(esc) != 1 {
		t.Errorf("PendingEscalations = %d after the migration, want the copied escalation", len(esc))
	}
}

// migrateInto copies src into a fresh local database and returns it.
func migrateInto(t *testing.T, src *Store, allNodes bool) *Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, NodeIDFile), []byte(src.self+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dst, err := Open(filepath.Join(dir, "herd-auto-prompter.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dst.Close() })
	if _, err := Migrate(context.Background(), MigrateOptions{
		Src: src, Dst: dst, SourceLabel: "libsql://example", AllNodes: allNodes,
	}); err != nil {
		t.Fatalf("migrate (allNodes=%v): %v", allNodes, err)
	}
	return dst
}

// TestMigrateUpIsRepeatable: a copy into a shared store derives every id from
// the row, so a second run recognizes all of it and a later one adds only what
// the local file gained since. Without that, resuming an interrupted upload
// would duplicate whatever had already arrived — on every node.
func TestMigrateUpIsRepeatable(t *testing.T) {
	skipUnlessSQLite(t)
	ctx := context.Background()
	home, err := Open(filepath.Join(t.TempDir(), "herd-auto-prompter.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	seedHistory(t, home, "1")
	shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), home.self, 3)
	up := func() *MigrateReport {
		t.Helper()
		rep, err := Migrate(ctx, MigrateOptions{Src: home, Dst: shared, SourceLabel: "local"})
		if err != nil {
			t.Fatal(err)
		}
		return rep
	}
	if up().Total == 0 {
		t.Fatal("the first copy wrote nothing")
	}
	if rep := up(); rep.Total != 0 {
		t.Errorf("a repeated copy wrote %d rows again: %+v", rep.Total, rep.Tables)
	}
	// In between: the shared store forgets a rule, its daemon moves an open
	// hand-out's timestamp, and the local file gains one row.
	if _, err := shared.DeleteSignature(ctx, "sig-1"); err != nil {
		t.Fatal(err)
	}
	if err := shared.TouchTaskReservations(ctx, 5, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond) // a later millisecond than the copy began in
	if _, err := home.AppendAudit(ctx, domain.AuditRecord{AgentID: "1", Trigger: "later", SituationType: domain.SituationIdle,
		Action: "noop", Status: "auto", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := home.RecordDecision(ctx, domain.DecisionRecord{Signature: "sig-1", SituationType: domain.SituationApproval,
		AgentType: "claude", ChosenAction: "yes", Source: domain.SourceOperator, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err) // for the rule that is gone there: it stays behind with it
	}
	if rep := up(); rep.Total != 1 {
		t.Errorf("a copy after one new local row wrote %d rows, want 1: %+v", rep.Total, rep.Tables)
	}
	if sig, err := shared.GetSignature(ctx, "sig-1"); err != nil || sig != nil {
		t.Errorf("the repeat brought a deleted rule back: %+v, %v", sig, err)
	}
	// The same after a copy that never got to record itself: the hand-out's
	// moved timestamp must not read as a stranger's row.
	if _, err := shared.db.Exec(`DELETE FROM legacy_imports`); err != nil {
		t.Fatal(err)
	}
	up()
}

// TestMigrateIntoALocalFileWithHistoryIsRefused: its ids are a plain counter,
// so a second copy down would duplicate every row. --force does exactly that,
// which is what the refusal protects from, so the test states it.
func TestMigrateIntoALocalFileWithHistoryIsRefused(t *testing.T) {
	skipUnlessSQLite(t)
	ctx := context.Background()
	shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), "00000000000000aa", 3)
	seedHistory(t, shared, "1")
	home := migrateInto(t, shared, false)
	before := rowCount(t, home, "audit_log")
	if _, err := Migrate(ctx, MigrateOptions{Src: shared, Dst: home, SourceLabel: "x"}); !errors.Is(err, ErrDestinationNotEmpty) {
		t.Fatalf("error = %v, want ErrDestinationNotEmpty", err)
	}
	if n := rowCount(t, home, "audit_log"); n != before {
		t.Errorf("the refused copy still wrote: %d → %d audit rows", before, n)
	}
	if _, err := Migrate(ctx, MigrateOptions{Src: shared, Dst: home, SourceLabel: "x", Force: true}); err != nil {
		t.Fatalf("--force must proceed: %v", err)
	}
	if n := rowCount(t, home, "audit_log"); n != 2*before {
		t.Errorf("--force: %d → %d audit rows, want twice as many", before, n)
	}
}

func rowCount(t *testing.T, s *Store, table string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// TestMigrateUpFindsRowsUnderAnyID: rows are recognized in a shared store by
// what they are, not by the id a copy would give them. The three ways they come
// to be there under another one: the file came down from that store — after the
// node had copied history up and then lived there, so its oldest rows DO have a
// copy's ids; an older hap copied it with ids from the clock; and another node
// brought the fleet's decisions in first.
func TestMigrateUpFindsRowsUnderAnyID(t *testing.T) {
	skipUnlessSQLite(t)
	ctx := context.Background()
	const node = "00000000000000aa"
	openHome := func(t *testing.T) *Store {
		t.Helper()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, NodeIDFile), []byte(node+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		home, err := Open(filepath.Join(dir, "herd-auto-prompter.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { home.Close() })
		return home
	}
	up := func(t *testing.T, src, dst *Store) {
		t.Helper()
		if _, err := Migrate(ctx, MigrateOptions{Src: src, Dst: dst, SourceLabel: "up", DestLabel: "libsql://example"}); err != nil {
			t.Fatal(err)
		}
	}
	tables := []string{"audit_log", "decisions", "corrections", "kill_events", "task_reservations", "signatures", "agent_actions"}
	counts := func(t *testing.T, s *Store) map[string]int {
		out := map[string]int{}
		for _, tbl := range tables {
			out[tbl] = rowCount(t, s, tbl)
		}
		return out
	}
	t.Run("a round trip through a local file", func(t *testing.T) {
		shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), node, 3)
		home := openHome(t)
		seedHistory(t, home, "1")
		up(t, home, shared)
		time.Sleep(5 * time.Millisecond)
		seedHistory(t, shared, "2") // lived there since
		want := counts(t, shared)
		away := migrateInto(t, shared, false)
		time.Sleep(5 * time.Millisecond)
		if _, err := away.AppendAudit(ctx, domain.AuditRecord{AgentID: "1", Trigger: "on sqlite", SituationType: domain.SituationIdle,
			Action: "noop", Status: "auto", CreatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		// Deleted in the shared store while this machine was away on sqlite.
		if _, err := shared.DeleteSignature(ctx, "sig-2"); err != nil {
			t.Fatal(err)
		}
		gone := counts(t, shared)
		if gone["signatures"] >= want["signatures"] {
			t.Fatal("control: the rule was not deleted")
		}
		up(t, away, shared)
		gone["audit_log"]++
		if got := counts(t, shared); !maps.Equal(got, gone) {
			t.Errorf("after the round trip: %v, want %v", got, gone)
		}
	})
	t.Run("a round trip of every node's rows", func(t *testing.T) {
		shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), node, 3)
		seedHistory(t, shared, "1")
		if _, err := shared.db.Exec(`UPDATE audit_log SET node_id = 'other', trigger = 'a peer''s'`); err != nil {
			t.Fatal(err)
		}
		seedHistory(t, shared, "2")
		want := counts(t, shared)
		away := migrateInto(t, shared, true)
		for _, force := range []bool{false, true} {
			if _, err := Migrate(ctx, MigrateOptions{Src: away, Dst: shared, SourceLabel: "up", DestLabel: "libsql://example",
				AllNodes: true, Force: force}); err != nil {
				t.Fatal(err)
			}
			if got := counts(t, shared); !maps.Equal(got, want) {
				t.Errorf("force=%v: %v, want %v", force, got, want)
			}
		}
	})
	// A machine that had no history of its own there took the fleet's rules home;
	// one was deleted while it was away. By hand and on its own.
	for _, automatic := range []bool{false, true} {
		t.Run(fmt.Sprintf("a newcomer's copy of the fleet's rules, automatic=%v", automatic), func(t *testing.T) {
			shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), node, 3)
			seedHistory(t, shared, "1")
			seedHistory(t, shared, "2")
			for _, tbl := range []string{"audit_log", "corrections", "kill_events", "task_reservations", "agent_actions"} {
				if _, err := shared.db.Exec(`UPDATE ` + tbl + ` SET node_id = 'other'`); err != nil {
					t.Fatal(err)
				}
			}
			away := migrateInto(t, shared, false)
			time.Sleep(5 * time.Millisecond)
			if _, err := away.AppendAudit(ctx, domain.AuditRecord{AgentID: "1", Trigger: "on sqlite", SituationType: domain.SituationIdle,
				Action: "noop", Status: "auto", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if _, err := shared.DeleteSignature(ctx, "sig-2"); err != nil {
				t.Fatal(err)
			}
			want := counts(t, shared)
			want["audit_log"]++
			if automatic {
				if err := ImportLegacy(ctx, shared, LegacyImport{Path: away.path, DestLabel: "libsql://example"}); err != nil {
					t.Fatal(err)
				}
			} else {
				up(t, away, shared)
			}
			if got := counts(t, shared); !maps.Equal(got, want) {
				t.Errorf("got %v, want %v", got, want)
			}
		})
	}
	t.Run("a server recreated under the same name", func(t *testing.T) {
		shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), node, 3)
		seedHistory(t, shared, "1")
		want := counts(t, shared)
		away := migrateInto(t, shared, false)
		fresh := sharedShapedStore(t, filepath.Join(t.TempDir(), "fresh.db"), node, 3)
		up(t, away, fresh)
		if got := counts(t, fresh); !maps.Equal(got, want) {
			t.Errorf("the new server got %v, want all of %v", got, want)
		}
	})
	t.Run("over an older hap's copy", func(t *testing.T) {
		shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), node, 3)
		home := openHome(t)
		seedHistory(t, home, "1")
		up(t, home, shared)
		want := counts(t, shared)
		for _, q := range []string{`UPDATE audit_log SET id = id + (3600000 << 22) - 512`,
			`UPDATE decisions SET id = id + (3600000 << 22) - 512`, `DELETE FROM legacy_imports`} {
			if _, err := shared.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		up(t, home, shared)
		if got := counts(t, shared); !maps.Equal(got, want) {
			t.Errorf("after the repeat: %v, want %v", got, want)
		}
	})
	t.Run("another node brought the decisions", func(t *testing.T) {
		shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), node, 3)
		home := openHome(t)
		seedHistory(t, home, "1")
		up(t, home, shared)
		want := counts(t, shared)
		for _, q := range []string{`UPDATE decisions SET node_id = 'other', id = id + 1024`, `DELETE FROM audit_log`,
			`DELETE FROM corrections`, `DELETE FROM kill_events`, `DELETE FROM task_reservations`, `DELETE FROM agent_actions`,
			`DELETE FROM legacy_imports`} {
			if _, err := shared.db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
		up(t, home, shared)
		if got := counts(t, shared); !maps.Equal(got, want) {
			t.Errorf("this node's own rows beside a peer's decisions: %v, want %v", got, want)
		}
		var dangling int
		if err := shared.db.QueryRow(`SELECT count(*) FROM audit_log WHERE decision_id != 0 AND decision_id NOT IN
			(SELECT id FROM decisions)`).Scan(&dangling); err != nil || dangling != 0 {
			t.Errorf("%d audit rows point at no decision (%v)", dangling, err)
		}
	})
}

// TestMigrateUpAgainWithATailFromTheFuture: the last rows of a file whose clock
// ran ahead count as their predecessor's time until something follows them, so a
// repeat would derive other ids for them.
func TestMigrateUpAgainWithATailFromTheFuture(t *testing.T) {
	skipUnlessSQLite(t)
	ctx := context.Background()
	home, err := Open(filepath.Join(t.TempDir(), "herd-auto-prompter.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	add := func(trigger string, at time.Time) {
		t.Helper()
		if _, err := home.AppendAudit(ctx, domain.AuditRecord{AgentID: "1", Trigger: trigger, SituationType: domain.SituationIdle,
			Action: "noop", Status: "auto", CreatedAt: at}); err != nil {
			t.Fatal(err)
		}
	}
	shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), home.self, 3)
	add("past", time.Now().Add(-time.Hour))
	add("ahead", time.Now().Add(time.Hour))
	for range 2 {
		if _, err := Migrate(ctx, MigrateOptions{Src: home, Dst: shared, SourceLabel: "local"}); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
		add("right again", time.Now())
	}
	if n := rowCount(t, shared, "audit_log"); n != 3 {
		t.Errorf("%d audit rows after two copies of 2 and then 3, want 3", n)
	}
}

// TestMigrateDoesNotReuseAnIDHeldByAStranger: INSERT OR IGNORE would drop the
// row and leave every reference to it pointing at whatever holds the id.
func TestMigrateDoesNotReuseAnIDHeldByAStranger(t *testing.T) {
	skipUnlessSQLite(t)
	ctx := context.Background()
	home, err := Open(filepath.Join(t.TempDir(), "herd-auto-prompter.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	seedHistory(t, home, "1")
	shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), home.self, 3)
	up := func() {
		t.Helper()
		if _, err := Migrate(ctx, MigrateOptions{Src: home, Dst: shared, SourceLabel: "local"}); err != nil {
			t.Fatal(err)
		}
	}
	up()
	n := rowCount(t, shared, "decisions")
	// The ids are taken by decisions this file does not have.
	for _, q := range []string{`UPDATE decisions SET chosen_action = 'a stranger'`, `DELETE FROM audit_log`, `DELETE FROM legacy_imports`} {
		if _, err := shared.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	up()
	if got := rowCount(t, shared, "decisions"); got != 2*n {
		t.Errorf("%d decisions, want the strangers' %d and this file's %d", got, n, n)
	}
	var wrong int
	if err := shared.db.QueryRow(`SELECT count(*) FROM audit_log a JOIN decisions d ON d.id = a.decision_id
		WHERE d.chosen_action = 'a stranger'`).Scan(&wrong); err != nil || wrong != 0 {
		t.Errorf("%d audit rows point at a stranger's decision (%v)", wrong, err)
	}
}

// TestMigrateRefusesADamagedLocalDatabase: what a copy into a shared store
// reads, every node gets.
func TestMigrateRefusesADamagedLocalDatabase(t *testing.T) {
	skipUnlessSQLite(t)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "herd-auto-prompter.db")
	home, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	seedHistory(t, home, "1")
	// An index that disagrees with its table: every page reads fine, so only
	// the check finds it.
	for _, q := range []string{`PRAGMA writable_schema = ON`,
		`UPDATE sqlite_master SET rootpage = (SELECT rootpage FROM sqlite_master WHERE name = 'idx_decisions_signature')
			WHERE name = 'idx_audit_status'`} {
		if _, err := home.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	home.Close()
	home, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	shared := sharedShapedStore(t, filepath.Join(t.TempDir(), "shared.db"), home.self, 3)
	if _, err := Migrate(ctx, MigrateOptions{Src: home, Dst: shared, SourceLabel: "local"}); err == nil ||
		!strings.Contains(err.Error(), "local database is damaged") {
		t.Fatalf("err = %v, want the damage named", err)
	}
	if log, err := shared.AuditLog(ctx, 10); err != nil || len(log) != 0 {
		t.Errorf("a damaged database was copied: %d audit rows, %v", len(log), err)
	}
}

// TestMigrateRefusesAStoreOntoItself: source and destination the same handle
// would walk the copy list reading rows it is writing.
func TestMigrateRefusesAStoreOntoItself(t *testing.T) {
	s, _ := openTestStore(t)
	if _, err := Migrate(context.Background(), MigrateOptions{Src: s, Dst: s}); err == nil {
		t.Fatal("migrating a store onto itself must be refused")
	}
	if _, err := Migrate(context.Background(), MigrateOptions{Src: s}); err == nil {
		t.Fatal("a missing destination must be refused")
	}
}
