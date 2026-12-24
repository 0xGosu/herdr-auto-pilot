package libsqlreplica_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsql"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsqlreplica"
)

// legacySize is how much history seedLegacy writes.
type legacySize struct {
	audits, rules int
	excerptBytes  int
	listBytes     int
}

// seedLegacy writes a machine's local sqlite database, as it stands before the
// engine is switched: rules with embeddings, one decision and one audit row
// per step, every tenth a corrected escalation, and a database task list. It
// returns the file's path.
func seedLegacy(t *testing.T, id string, size legacySize) string {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, store.NodeIDFile), []byte(id+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "herd-auto-prompter.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().Add(-30 * 24 * time.Hour)
	vec := make([]float32, 384)
	for i := range vec {
		vec[i] = float32(i) / 384
	}
	for i := range size.rules {
		sig := fmt.Sprintf("sig-%d", i)
		must(st.UpsertSignature(ctx, domain.SignatureState{Signature: sig, SituationType: domain.SituationApproval,
			AgentType: "claude", Mode: domain.ModeShadow, ConsecutiveConfirmations: 1, UpdatedAt: start}))
		must(st.UpsertSignatureEmbedding(ctx, domain.SignatureEmbedding{Signature: sig, SituationType: domain.SituationApproval,
			AgentType: "claude", Model: "m", Dims: len(vec), Vector: vec, Salient: "salient " + sig, CreatedAt: start}))
	}
	excerpt := strings.Repeat("│ é\x1b[1m> \"quoted\" ", size.excerptBytes/20+1)
	for i := range size.audits {
		at := start.Add(time.Duration(i) * time.Second)
		sig := fmt.Sprintf("sig-%d", i%max(size.rules, 1))
		d, err := st.RecordDecision(ctx, domain.DecisionRecord{Signature: sig, SituationType: domain.SituationApproval,
			AgentType: "claude", ChosenAction: "yes", Source: domain.SourceOperator, CreatedAt: at})
		must(err)
		a, err := st.AppendAudit(ctx, domain.AuditRecord{DecisionID: d, AgentID: "1", AgentType: "claude", Signature: sig,
			Trigger: "t", SituationType: domain.SituationApproval, Action: domain.AuditActionEscalated, Status: "resolved",
			PaneExcerpt: excerpt, MatchScore: float64(float32(0.8731) + float32(i)/1e6), CreatedAt: at})
		must(err)
		if i%10 == 0 {
			_, err = st.InsertCorrection(ctx, domain.CorrectionRecord{AuditID: a, CorrectedAction: "yes", CreatedAt: at})
			must(err)
		}
	}
	if size.listBytes > 0 {
		_, err := st.EnsureTaskList(ctx, id, "list-1", "agent-1",
			"# Tasks\n"+strings.Repeat("- [ ] é task\n", size.listBytes/14), start)
		must(err)
	}
	return path
}

// importInto runs the import as the daemon does under libsql: no marker file.
func importInto(t *testing.T, n *node, legacy string) {
	t.Helper()
	deleted, err := n.r.DeletedRules(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := n.r.ImportRows(context.Background(), true, func() error {
		return store.ImportLegacy(context.Background(), n.st, store.LegacyImport{Path: legacy, Deleted: deleted})
	}); err != nil {
		t.Fatalf("%s import: %v", n.id, err)
	}
}

// importedTables are the tables compared row for row after an import, with the
// columns that identify a row's content.
var importedTables = map[string]string{
	"decisions":            "id, signature, chosen_action, created_at",
	"audit_log":            "id, node_id, decision_id, signature, status, pane_excerpt, match_score, created_at",
	"corrections":          "id, node_id, audit_id, corrected_action, created_at",
	"signatures":           "signature, mode, consecutive_confirmations, decision_floor_id",
	"signature_embeddings": "signature, model, hex(vector), salient",
	"task_lists":           "node_id, name, content",
	"legacy_imports":       "node_id, legacy_path",
}

// dump renders a node's imported tables, one string per row.
func (n *node) dump(t *testing.T) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	for tbl, cols := range importedTables {
		parts := strings.Split(cols, ", ")
		for i, c := range parts {
			parts[i] = "quote(" + c + ")"
		}
		rows, err := n.r.DB().Query(`SELECT ` + strings.Join(parts, ` || '|' || `) + ` FROM ` + tbl + ` ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		out[tbl] = []string{}
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out[tbl] = append(out[tbl], s)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		rows.Close()
	}
	return out
}

func sameDump(t *testing.T, what string, got, want map[string][]string) {
	t.Helper()
	for tbl := range importedTables {
		g, w := got[tbl], want[tbl]
		if len(g) != len(w) {
			t.Errorf("%s: %s has %d rows, want %d", what, tbl, len(g), len(w))
			continue
		}
		for i := range g {
			if g[i] != w[i] {
				t.Errorf("%s: %s row %d differs:\n got %.200s\nwant %.200s", what, tbl, i, g[i], w[i])
				break
			}
		}
	}
}

func (n *node) count(t *testing.T, q string, args ...any) int {
	t.Helper()
	var c int
	if err := n.r.DB().QueryRow(q, args...).Scan(&c); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return c
}

// TestAnImportReachesTheFleetWhole is the feature end to end: a machine with a
// local history joins, imports into its replica, and the ordinary push and pull
// give another machine exactly the same rows, references included.
func TestAnImportReachesTheFleetWhole(t *testing.T) {
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 130, rules: 8, excerptBytes: 400, listBytes: 200})
	a, b := newNode(t, srv, nodeA), newNode(t, srv, nodeB)
	importInto(t, a, legacy)
	a.push(t)
	if p := a.pending(t); p != 0 {
		t.Errorf("%d changes left unpushed", p)
	}
	b.pull(t)
	want := a.dump(t)
	if len(want["audit_log"]) != 130 || len(want["task_lists"]) != 1 {
		t.Fatalf("the import is short: %d audit rows, %d lists", len(want["audit_log"]), len(want["task_lists"]))
	}
	sameDump(t, "the second machine", b.dump(t), want)
	for what, q := range map[string]string{
		"audit rows without their decision":    `SELECT count(*) FROM audit_log WHERE decision_id NOT IN (SELECT id FROM decisions)`,
		"corrections without their escalation": `SELECT count(*) FROM corrections WHERE audit_id NOT IN (SELECT id FROM audit_log)`,
		"audit rows on another rule's decision": `SELECT count(*) FROM audit_log a JOIN decisions d ON d.id = a.decision_id
			WHERE a.signature != d.signature`,
	} {
		if n := b.count(t, q); n != 0 {
			t.Errorf("%d %s", n, what)
		}
	}
	// And a pull on the importer brings back nothing and changes nothing.
	a.pull(t)
	sameDump(t, "the importer after a pull", a.dump(t), want)
}

// TestAnInterruptedUploadResumesWithoutDuplicates: the server drops out half
// way, then the REPLICA is lost too — the one copy of what was still unpushed.
// A fresh replica sees part of the history and no record of a finished import,
// so the import runs again and only adds what is missing.
func TestAnInterruptedUploadResumesWithoutDuplicates(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 130, rules: 5, excerptBytes: 40})
	a := newNode(t, srv, nodeA)
	importInto(t, a, legacy)
	want := a.dump(t)
	srv.FailAfter(3) // one whole batch, and a second that never commits
	// A slow machine can spend the whole budget on the first batch, and Push then
	// stops, satisfied, before the outage.
	a.r.SetPushBudget(time.Hour)
	if err := a.r.Push(); err == nil {
		t.Fatal("the push was meant to be cut short")
	}
	srv.SetDown(false)
	srv.ExpireStreams() // as sqld rolls back the transaction the outage left open

	again := newNode(t, srv, nodeA)
	got := again.count(t, `SELECT count(*) FROM audit_log`)
	if got == 0 || got == 130 {
		t.Fatalf("the server holds %d of 130 audit rows; the cut proves nothing", got)
	}
	st, err := store.ReadLegacyState(ctx, legacy, again.st)
	if err != nil {
		t.Fatal(err)
	}
	if st.Recorded || !st.History || !st.Automatic() {
		t.Fatalf("a cut-short import is not resumed: %+v", st)
	}
	importInto(t, again, legacy)
	again.push(t)
	sameDump(t, "after resuming", again.dump(t), want)
	b := newNode(t, srv, nodeB)
	sameDump(t, "a machine joining afterwards", b.dump(t), want)

	st, err = store.ReadLegacyState(ctx, legacy, newNode(t, srv, nodeA).st)
	if err != nil || !st.Recorded || st.Automatic() {
		t.Errorf("a finished import would run again on a rebuilt replica: %+v, %v", st, err)
	}
}

// TestAnImportCannotOutrankTheFleet: rows older than what the fleet has done
// since must stay older. The fleet reset a rule and paused; the machine that
// joins brings decisions and a resume from before both.
func TestAnImportCannotOutrankTheFleet(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 5, rules: 1})
	b := newNode(t, srv, nodeB)
	d, err := b.st.RecordDecision(ctx, domain.DecisionRecord{Signature: "sig-0", SituationType: domain.SituationApproval,
		AgentType: "claude", ChosenAction: "no", Source: domain.SourceOperator, CreatedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if err := b.st.UpsertSignature(ctx, domain.SignatureState{Signature: "sig-0", SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, DecisionFloorID: d, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	b.push(t)

	a := newNode(t, srv, nodeA)
	importInto(t, a, legacy)
	a.push(t)
	b.pull(t)
	for _, n := range []*node{a, b} {
		sig, err := n.st.GetSignature(ctx, "sig-0")
		if err != nil || sig == nil {
			t.Fatalf("%s: %v %v", n.id, sig, err)
		}
		if sig.DecisionFloorID != d {
			t.Errorf("%s: the import replaced the fleet's rule: floor %d, want %d", n.id, sig.DecisionFloorID, d)
		}
		hist, err := n.st.DecisionsForSignature(ctx, "sig-0", 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(hist) != 6 || hist[0].ID != d {
			t.Errorf("%s: newest of %d decisions is %d, want the fleet's %d", n.id, len(hist), hist[0].ID, d)
		}
		if fresh := domain.DecisionsSince(hist, sig.DecisionFloorID); len(fresh) != 0 {
			t.Errorf("%s: %d decisions from before the reset count as evidence after it", n.id, len(fresh))
		}
	}
}

// TestAnImportDoesNotBeatAnUnpushedNewerEdit: another machine changed the rule
// before this one imported its older copy, but was offline until after. The
// newer edit wins on every node; a rule only the import has still arrives.
func TestAnImportDoesNotBeatAnUnpushedNewerEdit(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 5, rules: 2})
	b := newNode(t, srv, nodeB)
	if err := b.st.UpsertSignature(ctx, domain.SignatureState{Signature: "sig-0", SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, DecisionFloorID: 42, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Millisecond)
	a := newNode(t, srv, nodeA)
	importInto(t, a, legacy)
	a.push(t)
	b.push(t)
	a.pull(t)
	b.pull(t)
	for _, n := range []*node{a, b} {
		sig, err := n.st.GetSignature(ctx, "sig-0")
		if err != nil || sig == nil || sig.DecisionFloorID != 42 {
			t.Errorf("%s: the older imported rule won: %+v, %v", n.id, sig, err)
		}
		if other, err := n.st.GetSignature(ctx, "sig-1"); err != nil || other == nil {
			t.Errorf("%s: the import's own rule is missing: %v", n.id, err)
		}
	}
}

// TestClearedDataIsNotImportedBack: `hap clear-data` leaves a node with no
// history and no record of an import — what a machine that just joined looks
// like — and the local file still holds everything that was erased.
func TestClearedDataIsNotImportedBack(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 3, rules: 1})
	a := newNode(t, srv, nodeA)
	if st, err := store.ReadLegacyState(ctx, legacy, a.st); err != nil || !st.Automatic() {
		t.Fatalf("control: a new machine does not import: %+v, %v", st, err)
	}
	if err := a.st.ClearLearnedData(ctx); err != nil {
		t.Fatal(err)
	}
	if st, err := store.ReadLegacyState(ctx, legacy, a.st); err != nil || st.Automatic() {
		t.Errorf("erased history would be imported back: %+v, %v", st, err)
	}
}

// TestALargeBacklogIsPushedInBoundedBatches: rows far over the per-push byte
// bound, one of them on its own, still all arrive — in several transactions,
// with a key edited twice on both sides of a cut.
func TestALargeBacklogIsPushedInBoundedBatches(t *testing.T) {
	srv := newServer(t)
	a, b := newNode(t, srv, nodeA), newNode(t, srv, nodeB)
	put := func(name string, bytes int) {
		a.exec(t, `INSERT INTO task_lists (node_id, name, agent_name, content, revision, updated_at)
			VALUES (?, ?, 'x', ?, 1, 1)`, nodeA, name, strings.Repeat("x", bytes))
	}
	for i := range 6 {
		put(fmt.Sprintf("l%d", i), 200<<10)
	}
	put("huge", 2<<20)
	a.exec(t, `UPDATE task_lists SET agent_name = 'y' WHERE name = 'l0'`)
	before := srv.Pipelines()
	a.push(t)
	// 200 KiB rows go two to a batch, and the huge one alone; a batch is two
	// round trips.
	if n := srv.Pipelines() - before; n < 8 {
		t.Errorf("%d round trips for 3.2 MiB; the byte bound did not split it", n)
	}
	if p := a.pending(t); p != 0 {
		t.Errorf("%d changes left unpushed", p)
	}
	b.pull(t)
	if n := b.count(t, `SELECT count(*) FROM task_lists WHERE length(content) >= 204800`); n != 7 {
		t.Errorf("%d of 7 lists arrived whole", n)
	}
	if n := b.count(t, `SELECT count(*) FROM task_lists WHERE name = 'l0' AND agent_name = 'y'`); n != 1 {
		t.Error("the later edit of a key pushed twice was lost")
	}
}

// TestAFileCopiedDownAddsNothingComingBack: a machine with no history of its own
// copied the shared store down, then returns to it. The file holds every node's
// decisions, and importing them would double each rule's evidence fleet-wide.
func TestAFileCopiedDownAddsNothingComingBack(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	b := newNode(t, srv, nodeB)
	if _, err := b.st.RecordDecision(ctx, domain.DecisionRecord{Signature: "s", SituationType: domain.SituationApproval,
		AgentType: "claude", ChosenAction: "yes", Source: domain.SourceOperator, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	b.push(t)
	a := newNode(t, srv, nodeA)
	path := seedLegacy(t, nodeA, legacySize{})
	down, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Migrate(ctx, store.MigrateOptions{Src: a.st, Dst: down, SourceLabel: "x"}); err != nil {
		t.Fatal(err)
	}
	down.Close()
	importInto(t, a, path)
	a.push(t)
	b.pull(t)
	for _, n := range []*node{a, b} {
		if got := n.count(t, `SELECT count(*) FROM decisions`); got != 1 {
			t.Errorf("%s: %d decisions, want the fleet's 1", n.id, got)
		}
	}
}

// waitOut makes n's unpushed changes older than the server keeps clocks, with
// the server's floor moved past them, and what peer pushed meanwhile old too:
// later than n's changes, but earlier than the time an import is lifted to.
func waitOut(t *testing.T, n, peer *node) {
	t.Helper()
	const day = int64(24*time.Hour/time.Millisecond) * 65536
	n.exec(t, `UPDATE hap_clock SET hlc = hlc - ? WHERE pushed = 0`, 9*day)
	peer.exec(t, `UPDATE hap_clock SET hlc = hlc - ?`, 6*day+day/3)
	if _, err := n.r.Remote().Batch(context.Background(), []libsql.Statement{{
		SQL: `UPDATE hap_clock SET hlc = hlc - ?`, Args: []any{6*day + day/3}}, {
		SQL:  `INSERT OR REPLACE INTO hap_sync_meta (k, v) VALUES ('clock_floor', ?)`,
		Args: []any{time.Now().Add(-libsqlreplica.ChangelogRetention).UnixMilli() * 65536}}}); err != nil {
		t.Fatal(err)
	}
}

// TestAnImportThatWaitedOutTheClockRetentionStillArrives: the upload was held
// back for longer than the server keeps clocks, and another node's prune has
// moved the floor past the import. Arriving below it the rows would be refused,
// and then deleted here to match. A rule the fleet has got meanwhile is the
// fleet's.
func TestAnImportThatWaitedOutTheClockRetentionStillArrives(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 12, rules: 3, listBytes: 100})
	a := newNode(t, srv, nodeA)
	importInto(t, a, legacy)
	want := a.dump(t)
	b := newNode(t, srv, nodeB)
	if err := b.st.UpsertSignature(ctx, domain.SignatureState{Signature: "sig-0", SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, DecisionFloorID: 42, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	b.push(t)
	waitOut(t, a, b)
	a.push(t)
	a.pull(t)
	b.pull(t)
	for _, n := range []*node{a, b} {
		got := n.dump(t)
		for tbl := range importedTables {
			if tbl != "signatures" && !slices.Equal(got[tbl], want[tbl]) {
				t.Errorf("%s: %s: %d of %d imported rows", n.id, tbl, len(got[tbl]), len(want[tbl]))
			}
		}
		if c := n.count(t, `SELECT count(*) FROM signatures`); c != 3 {
			t.Errorf("%s: %d rules, want 3", n.id, c)
		}
		if c := n.count(t, `SELECT count(*) FROM legacy_imports`); c != 1 {
			t.Errorf("%s: %d import records, want 1", n.id, c)
		}
		if sig, err := n.st.GetSignature(ctx, "sig-0"); err != nil || sig == nil || sig.DecisionFloorID != 42 {
			t.Errorf("%s: the import replaced the rule the fleet learned meanwhile: %+v, %v", n.id, sig, err)
		}
	}
	if c := a.count(t, `SELECT count(*) FROM hap_imported`); c != 0 {
		t.Errorf("%d keys still count as imported after the upload", c)
	}
}

// TestAnImportSurvivesAFloorPrunedTooHigh: a peer whose clock ran days ahead
// pruned the server, so its floor is well above where it should be.
func TestAnImportSurvivesAFloorPrunedTooHigh(t *testing.T) {
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 6, rules: 3})
	b := newNode(t, srv, nodeB)
	if _, err := b.r.Remote().Batch(context.Background(), []libsql.Statement{{
		SQL:  `INSERT OR REPLACE INTO hap_sync_meta (k, v) VALUES ('clock_floor', ?)`,
		Args: []any{time.Now().Add(-4*24*time.Hour).UnixMilli() * 65536}}}); err != nil {
		t.Fatal(err)
	}
	a := newNode(t, srv, nodeA)
	importInto(t, a, legacy)
	a.push(t)
	a.pull(t)
	b.pull(t)
	for _, n := range []*node{a, b} {
		if c := n.count(t, `SELECT count(*) FROM signatures`); c != 3 {
			t.Errorf("%s: %d of 3 imported rules", n.id, c)
		}
	}
}

// TestAnOrdinaryRuleOlderThanTheRetentionStillLoses is the control: waiting that
// long is excused for an import, not for a rule this node learned.
func TestAnOrdinaryRuleOlderThanTheRetentionStillLoses(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	a, b := newNode(t, srv, nodeA), newNode(t, srv, nodeB)
	rule := func(n *node, floor int64) {
		t.Helper()
		if err := n.st.UpsertSignature(ctx, domain.SignatureState{Signature: "s", SituationType: domain.SituationApproval,
			AgentType: "claude", Mode: domain.ModeShadow, DecisionFloorID: floor, UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	rule(a, 1)
	rule(b, 2)
	b.push(t)
	waitOut(t, a, b)
	a.push(t)
	a.pull(t)
	b.pull(t)
	for _, n := range []*node{a, b} {
		if sig, err := n.st.GetSignature(ctx, "s"); err != nil || sig == nil || sig.DecisionFloorID != 2 {
			t.Errorf("%s: %+v, %v; want the later rule", n.id, sig, err)
		}
	}
}

// TestAnImportRespectsARuleDeletedHereWhileOffline: the import waited for the
// server, and meanwhile the operator deleted a rule on this machine.
func TestAnImportRespectsARuleDeletedHereWhileOffline(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 6, rules: 2})
	b := newNode(t, srv, nodeB)
	if err := b.st.UpsertSignature(ctx, domain.SignatureState{Signature: "sig-0", SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	b.push(t)
	a := newNode(t, srv, nodeA)
	if _, err := a.st.DeleteSignature(ctx, "sig-0"); err != nil {
		t.Fatal(err)
	}
	importInto(t, a, legacy)
	a.push(t)
	b.pull(t)
	for _, n := range []*node{a, b} {
		if r, d := rulesAndEvidence(t, n, "sig-0"); r != 0 || d != 0 {
			t.Errorf("%s: the import undid the deletion: %d rule, %d decisions", n.id, r, d)
		}
	}
}

// TestAnImportedRuleKeepsItsEmbedding: the rule changed after the fleet deleted
// it, its embedding is from long before. They arrive together.
func TestAnImportedRuleKeepsItsEmbedding(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 1, rules: 1})
	b := newNode(t, srv, nodeB)
	if err := b.st.UpsertSignature(ctx, domain.SignatureState{Signature: "sig-0", SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := b.st.UpsertSignatureEmbedding(ctx, domain.SignatureEmbedding{Signature: "sig-0", SituationType: domain.SituationApproval,
		AgentType: "claude", Model: "m", Dims: 1, Vector: []float32{1}, Salient: "s", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	b.push(t)
	if _, err := b.st.DeleteSignature(ctx, "sig-0"); err != nil {
		t.Fatal(err)
	}
	b.push(t)
	time.Sleep(5 * time.Millisecond)
	src, err := store.Open(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := src.UpsertSignature(ctx, domain.SignatureState{Signature: "sig-0", SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	src.Close()
	a := newNode(t, srv, nodeA)
	importInto(t, a, legacy)
	a.push(t)
	a.pull(t)
	b.pull(t)
	for _, n := range []*node{a, b} {
		if r, e := n.count(t, `SELECT count(*) FROM signatures`), n.count(t, `SELECT count(*) FROM signature_embeddings`); r != 1 || e != 1 {
			t.Errorf("%s: %d rule, %d embeddings, want 1 and 1", n.id, r, e)
		}
	}
}

// TestACarriedChangeIsReportedOnce: the news of a pull made on the daemon's
// behalf reaches its own next pull, and only that one.
func TestACarriedChangeIsReportedOnce(t *testing.T) {
	a := newNode(t, newServer(t), nodeA)
	a.pull(t)
	a.r.CarryChange()
	for i, want := range []bool{true, false} {
		if changed, err := a.r.Pull(); err != nil || changed != want {
			t.Errorf("pull %d: changed = %v, %v; want %v", i+1, changed, err, want)
		}
	}
}

// rulesAndEvidence counts sig's rows, reopening the store first: that runs the
// schema's backfill, which makes a rule of any decision without one.
func rulesAndEvidence(t *testing.T, n *node, sig string) (rules, decisions int) {
	t.Helper()
	if _, err := store.OpenDB(n.r.DB(), store.Options{NodeID: n.id, Engine: store.EngineLibSQL,
		IDs: store.NewTimeOrderedIDs(store.NodeBits(n.id), nil), Migrate: true}); err != nil {
		t.Fatal(err)
	}
	return n.count(t, `SELECT count(*) FROM signatures WHERE signature = ?`, sig),
		n.count(t, `SELECT count(*) FROM decisions WHERE signature = ?`, sig)
}

// TestAnImportDoesNotReviveADeletedRule: the fleet had the rule and deleted it;
// the machine that joins still has it, with the decisions behind it. A rule
// leaves with its evidence, or the evidence brings it back.
func TestAnImportDoesNotReviveADeletedRule(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 6, rules: 2})
	b := newNode(t, srv, nodeB)
	if err := b.st.UpsertSignature(ctx, domain.SignatureState{Signature: "sig-0", SituationType: domain.SituationApproval,
		AgentType: "claude", Mode: domain.ModeShadow, UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	b.push(t)
	if _, err := b.st.DeleteSignature(ctx, "sig-0"); err != nil {
		t.Fatal(err)
	}
	b.push(t)
	a := newNode(t, srv, nodeA)
	importInto(t, a, legacy)
	a.push(t)
	a.pull(t)
	b.pull(t)
	for _, n := range []*node{a, b} {
		if r, d := rulesAndEvidence(t, n, "sig-0"); r != 0 || d != 0 {
			t.Errorf("%s: the deleted rule is back: %d rule, %d decisions", n.id, r, d)
		}
		if r, d := rulesAndEvidence(t, n, "sig-1"); r != 1 || d != 3 {
			t.Errorf("%s: the other rule: %d rule, %d decisions, want 1 and 3", n.id, r, d)
		}
	}
}

// TestAForcedCopyPutsADeletedRuleBack is what --force promises, on every node.
func TestAForcedCopyPutsADeletedRuleBack(t *testing.T) {
	ctx := context.Background()
	srv := newServer(t)
	legacy := seedLegacy(t, nodeA, legacySize{audits: 6, rules: 2})
	a, b := newNode(t, srv, nodeA), newNode(t, srv, nodeB)
	copyUp := func(force bool) {
		t.Helper()
		src, err := store.Open(legacy)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		deleted, err := a.r.DeletedRules(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.r.ImportRows(ctx, !force, func() error {
			_, err := store.Migrate(ctx, store.MigrateOptions{Src: src, Dst: a.st, SourceLabel: "x", Force: force, Deleted: deleted})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		a.push(t)
		a.pull(t)
		b.pull(t)
	}
	copyUp(false)
	if _, err := b.st.DeleteSignature(ctx, "sig-0"); err != nil {
		t.Fatal(err)
	}
	b.push(t)
	a.pull(t)
	for _, step := range []struct {
		force            bool
		rules, decisions int
	}{{false, 0, 0}, {true, 1, 3}} {
		copyUp(step.force)
		for _, n := range []*node{a, b} {
			if r, d := rulesAndEvidence(t, n, "sig-0"); r != step.rules || d != step.decisions {
				t.Errorf("%s, force=%v: %d rule, %d decisions, want %d and %d", n.id, step.force, r, d, step.rules, step.decisions)
			}
		}
	}
}

// TestAPushIsSlicedByItsBudget: a backlog longer than the budget is sent over
// several Pushes, each reporting there is more, and none of it is lost.
func TestAPushIsSlicedByItsBudget(t *testing.T) {
	srv := newServer(t)
	a, b := newNode(t, srv, nodeA), newNode(t, srv, nodeB)
	a.r.SetPushBudget(time.Nanosecond)
	for i := range 450 {
		a.exec(t, `INSERT INTO operator (id, label) VALUES (?, 'x')`, fmt.Sprintf("op-%d", i))
	}
	total, slices := a.pending(t), 0
	for more := true; more; more = a.r.Backlog() {
		if err := a.r.Push(); err != nil {
			t.Fatal(err)
		}
		if slices++; slices == 1 && (!a.r.Backlog() || a.pending(t) == 0 || a.pending(t) == total) {
			t.Fatalf("the first push left %d of %d and reports backlog=%v", a.pending(t), total, a.r.Backlog())
		}
	}
	if slices < 3 {
		t.Errorf("sent in %d pushes, want one per batch", slices)
	}
	b.pull(t)
	if n := b.count(t, `SELECT count(*) FROM operator WHERE label = 'x'`); n != 450 {
		t.Errorf("%d of 450 rows arrived", n)
	}
}

// TestLiveImportOnAScratchServer runs the import against a real libsql server:
// the request sizes, timeouts and statement rules hranafake does not have. It
// WRITES hap tables, unlike the other live tests, so it takes its own variable,
// naming a server that can be thrown away:
//
//	docker run --rm -p 127.0.0.1:8080:8080 ghcr.io/tursodatabase/libsql-server
//	HAP_LIBSQL_SCRATCH_URL=http://127.0.0.1:8080 go test ./internal/store/libsqlreplica/ -run LiveImport -v
func TestLiveImportOnAScratchServer(t *testing.T) {
	url := os.Getenv("HAP_LIBSQL_SCRATCH_URL")
	if url == "" {
		t.Skip("HAP_LIBSQL_SCRATCH_URL not set (a DISPOSABLE server: this test writes hap's tables)")
	}
	// Ids of its own per run, so a server used twice does not already hold them.
	run := fmt.Sprintf("%015x", time.Now().UnixNano())[:15]
	idA, idB := run+"a", run+"b"
	legacy := seedLegacy(t, idA, legacySize{audits: 3000, rules: 300, excerptBytes: 4000, listBytes: 1 << 20})
	remote := libsql.Options{URL: url, AuthToken: os.Getenv("HAP_LIBSQL_SCRATCH_TOKEN")}
	a := openNodeOn(t, remote, idA)
	if err := a.r.Bootstrap(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	importInto(t, a, legacy)
	t.Logf("import into the replica: %s, %d changes to push", time.Since(start).Round(time.Millisecond), a.pending(t))
	start = time.Now()
	a.push(t)
	t.Logf("push: %s", time.Since(start).Round(time.Millisecond))
	b := openNodeOn(t, remote, idB)
	if err := b.r.Bootstrap(context.Background()); err != nil {
		t.Fatal(err)
	}
	sameDump(t, "the second machine", b.dump(t), a.dump(t))
}
