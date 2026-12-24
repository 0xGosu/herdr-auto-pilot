package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

// LegacyImport is what ImportLegacy imports.
type LegacyImport struct {
	// Path is the local sqlite database.
	Path string
	// MarkerPath, when set, is a file whose presence says it is already done.
	MarkerPath string
	// DestLabel is what `hap migrate --to sqlite` would have recorded had the
	// file been copied down from dst.
	DestLabel string
	// Deleted are the rules the fleet deleted, which stay deleted.
	Deleted DeletedRules
}

// ImportLegacy copies this machine's local sqlite database into dst — the
// shared store — once: the first time the turso engine starts on a machine that
// already has history. A missing legacy file is a no-op.
//
// "Once" is recorded in the shared store ITSELF, inside the import's
// transaction (legacy_imports), so a crash between the commit and any
// bookkeeping cannot cause a second import — which would duplicate every audit
// and decision row under fresh ids. markerPath is only a local cache of that
// fact: present, it saves opening the legacy file; absent, the row decides. ""
// keeps no marker (the libsql engine: the marker is per state dir, not per
// database, so pointing the node at another server would skip the import).
//
// Ids are derived from each row's own timestamp (importIDs), in ascending old-id
// order per table, so relative order (and every "newest by id" query) survives
// here AND against the rows other nodes wrote meanwhile, and a repeated import
// recognizes its own rows. Every cross reference is remapped through the old→new maps: decisions ←
// signatures.decision_floor_id; audit_log ← corrections, llm_retries,
// task_reservations, audit_log.corrects_audit_id; corrections ←
// agent_actions.correction_id. Content-keyed knowledge merges into what the
// remote already holds (INSERT OR IGNORE: the fleet's copy wins), as does a
// database-backed checklist (task_lists) already present under its (node, name).
//
// Deliberately NOT imported: pending LLM requests and decisions (in-flight IPC
// of a daemon that no longer exists), pending or running agent actions (an
// operator's answer decided against a screen from before the switch), and the
// roster (republished within a minute). A daemon's in-flight
// auto_accepting claim becomes escalated, as the startup reclaim would make it.
func ImportLegacy(ctx context.Context, dst *Store, from LegacyImport) error {
	legacyPath, markerPath := from.Path, from.MarkerPath
	if dst.ids == nil {
		return errors.New("import: the destination store needs an id allocator")
	}
	if markerPath != "" {
		if _, err := os.Stat(markerPath); err == nil {
			return nil
		}
	}
	if _, err := os.Stat(legacyPath); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	src, err := Open(legacyPath) // migrates the legacy file in place first
	if err != nil {
		return fmt.Errorf("import: open %s: %w", legacyPath, err)
	}
	defer src.Close()

	imp := newImporter(ctx, src, dst)
	imp.legacyPath = legacyPath
	imp.deleted, imp.destLabel = from.Deleted, from.DestLabel
	err = imp.copyInto(imp.run)
	switch {
	case errors.Is(err, errAlreadyImported):
		slog.Info("the local sqlite database was already imported into the shared store", "from", legacyPath)
	case err != nil:
		return fmt.Errorf("import: %w", err)
	default:
		slog.Info("imported the local sqlite database into the shared store",
			"from", legacyPath, "decisions", len(imp.decisions), "audit_rows", len(imp.audits))
	}
	if markerPath == "" {
		return nil
	}
	// Best effort: the row above is the record; this only spares the next
	// start the legacy open.
	if err := os.WriteFile(markerPath, []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0o600); err != nil {
		slog.Warn("import: marker file not written; the shared store still records the import", "path", markerPath, "error", err)
	}
	return nil
}

// errAlreadyImported is the importer's own signal that legacy_imports already
// holds this node's row: the transaction rolls back untouched.
var errAlreadyImported = errors.New("already imported")

type importer struct {
	src, dst *Store
	ctx      context.Context
	// read is where the source is read from: one transaction over a local
	// sqlite file (copyInto), else the source's own handle.
	read        rowQueryer
	legacyPath  string
	decisions   map[int64]int64
	audits      map[int64]int64
	corrections map[int64]int64

	// srcNode, when non-empty, restricts every NODE-SCOPED table to that
	// node's rows. Empty means "take the table whole", which is what
	// ImportLegacy does (a legacy file is one machine's by construction) and
	// what `hap migrate --all-nodes` asks for.
	srcNode string
	// derived assigns the ids of a copy into a SHARED store. Nil when the
	// destination has no allocator (the sqlite engine), where seq is used.
	derived *importIDs
	// seq holds a per-table id counter, used ONLY when the destination has no
	// allocator — the sqlite engine, where ids are normally AUTOINCREMENT.
	// See nextID for why an explicit id is still assigned there.
	seq map[string]int64
	// table and at are the table being copied and the time the current row
	// counts as written at (importTimes), which is what nextID assigns from.
	table string
	at    int64
	// held is what a shared destination already has of that table, and have the
	// id it holds the current row under (0 = it does not).
	held *heldRows
	have int64
	// since makes this a TOP-UP of a copy that completed then (Unix ms; 0 =
	// copy everything). Rows from before it are mapped, so later rows still
	// find what they refer to, but not written: one that is missing over there
	// was deleted there, and writing it would bring it back on every node.
	since int64
	// started is when the copy began, which is what it is recorded as: a row
	// written to the local file while it ran is newer than that, not covered.
	started time.Time
	// destLabel names the destination as a copy down from it records it, and
	// cameDown says this file is one (copiedDown). It may then hold other nodes'
	// rows (--all-nodes), which are looked for under whoever wrote them.
	destLabel string
	cameDown  bool
	// deleted are the rules the fleet deleted, and dead the rules of this file
	// that stay deleted: neither they nor their decisions are copied.
	deleted DeletedRules
	dead    map[string]bool
	// rules are the signatures this copy took, whose embeddings and snapshots
	// come with them whatever their own age.
	rules map[string]bool
	// counts records rows written per table, in copy order, for the migrate
	// report. Nil for ImportLegacy, which reports through the log instead.
	counts map[string]int
	order  []string
}

// newImporter builds a copier from src into dst with empty remap tables. The
// caller sets legacyPath, srcNode and counts for what it needs.
func newImporter(ctx context.Context, src, dst *Store) *importer {
	im := &importer{
		src: src, dst: dst, ctx: ctx, read: src.db,
		decisions: map[int64]int64{}, audits: map[int64]int64{}, corrections: map[int64]int64{},
		seq: map[string]int64{}, started: time.Now(), rules: map[string]bool{},
	}
	if dst.ids != nil {
		im.derived = newImportIDs(NodeBits(dst.self))
	}
	return im
}

// rowQueryer is the read half of a *sql.DB or *sql.Tx.
type rowQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// copyInto runs fn in one transaction on the destination. When the source is a
// local sqlite file it is read in ONE transaction too: a TUI left open from
// before the engine switch still writes to it, and a correction read after its
// audit row was missed would arrive pointing at nothing. It is also checked for
// damage first — a copy into a shared store hands whatever it reads to every
// node, and the time to find a corrupt page is before that.
func (im *importer) copyInto(fn func(tx *sql.Tx) error) error {
	if im.src.engine == EngineSQLite && im.dst.ids != nil {
		// Begun by hand: BeginTx takes the WRITE lock (sqliteDSN's _txlock),
		// and that same TUI's writes would fail for as long as the copy runs.
		conn, err := im.src.db.Conn(im.ctx)
		if err != nil {
			return fmt.Errorf("read the local database: %w", err)
		}
		defer conn.Close()
		if _, err := conn.ExecContext(im.ctx, `BEGIN DEFERRED`); err != nil {
			return fmt.Errorf("read the local database: %w", err)
		}
		defer func() { _, _ = conn.ExecContext(context.WithoutCancel(im.ctx), `ROLLBACK`) }()
		var verdict string
		if err := conn.QueryRowContext(im.ctx, `PRAGMA quick_check(1)`).Scan(&verdict); err != nil {
			return fmt.Errorf("check the local database: %w", err)
		}
		if verdict != "ok" {
			return fmt.Errorf("the local database is damaged, so nothing was copied: %s", verdict)
		}
		im.read = conn
	}
	return im.dst.tx(im.ctx, fn)
}

// row is one legacy row, by column name.
type row map[string]any

// copyStep is one table's copy: which rows come over, and how each is rewritten
// before it is inserted.
type copyStep struct {
	table string
	cols  string
	order string
	// keep decides whether a row is imported; xform rewrites it (ids,
	// references, node) before the insert.
	keep  func(r row) bool
	xform func(r row)
}

func (im *importer) run(tx *sql.Tx) error {
	var done int
	if err := tx.QueryRowContext(im.ctx, `SELECT count(*) FROM legacy_imports WHERE node_id = ?`, im.dst.self).Scan(&done); err != nil {
		return err
	}
	if done > 0 {
		return errAlreadyImported
	}
	// A file that came down from this store lacks nothing from before then but
	// what was deleted here since.
	var err error
	if im.since, err = im.copiedDown(tx); err != nil {
		return fmt.Errorf("legacy_imports: %w", err)
	}
	if err := im.copyAll(tx); err != nil {
		return err
	}
	_, err = tx.ExecContext(im.ctx, `INSERT INTO legacy_imports (node_id, legacy_path, imported_at) VALUES (?, ?, ?)`,
		im.dst.self, im.legacyPath, unix(im.started))
	return err
}

// copyAll runs every step of the copy list against tx. It is the whole of the
// data movement, shared by ImportLegacy and Migrate so the two can never drift
// — the id re-allocation, the reference remapping and the deliberate omissions
// are the hard part, and a second implementation of them would be the worst
// outcome for a database this one writes into.
func (im *importer) copyAll(tx *sql.Tx) error {
	if im.dst.engine.Shared() {
		down, err := im.copiedDown(tx)
		if err != nil {
			return fmt.Errorf("legacy_imports: %w", err)
		}
		im.cameDown = down != 0
	}
	if err := im.findDead(tx); err != nil {
		return fmt.Errorf("signatures: %w", err)
	}
	for _, st := range im.copySteps() {
		if err := im.copyTable(tx, st.table, st.cols, st.order, st.keep, st.xform); err != nil {
			return fmt.Errorf("%s: %w", st.table, err)
		}
	}
	return nil
}

// DeletedRules says when each rule the fleet deleted was deleted (Unix ms), as
// far back as the shared store remembers. nil where it keeps no such record.
type DeletedRules map[string]int64

// ruleTables are a rule and what is deleted with it (deleteSignatureCascade).
var ruleTables = map[string]bool{
	"decisions": true, "signatures": true, "signature_embeddings": true, "signature_snapshots": true,
}

// findDead settles which rules stay deleted: a deletion beats a rule last
// changed before it, as it does between two nodes, and in a top-up a rule the
// shared store no longer has was deleted there. It is decided here and not
// left to the merge because the merge judges row by row — it would drop the
// rule and keep its decisions, which no rule owns and which count as evidence
// again the day the rule is re-learned.
func (im *importer) findDead(tx *sql.Tx) error {
	im.dead = map[string]bool{}
	if len(im.deleted) == 0 && im.since == 0 {
		return nil
	}
	there := map[string]bool{}
	if im.since != 0 {
		rows, err := tx.QueryContext(im.ctx, `SELECT signature FROM signatures`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sig string
			if err := rows.Scan(&sig); err != nil {
				return err
			}
			there[sig] = true
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	rows, err := im.read.QueryContext(im.ctx, `SELECT signature, updated_at FROM signatures`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sig string
		var at int64
		if err := rows.Scan(&sig, &at); err != nil {
			return err
		}
		gone, deleted := im.deleted[sig]
		im.dead[sig] = deleted && at <= gone || im.since != 0 && at <= im.since && !there[sig]
	}
	return rows.Err()
}

// copySteps is the copy list, in dependency order: a table that is remapped
// THROUGH another (audit_log through decisions, corrections through audit_log,
// agent_actions through corrections) is copied after it, because the old→new
// map is built as the referenced table is written.
func (im *importer) copySteps() []copyStep {
	self := im.dst.self
	return []copyStep{
		{"operator", "id, label", "id", nil, nil},
		{"decisions", decisionCols, "id", nil, func(r row) {
			old := r["id"].(int64)
			id := im.nextID()
			im.decisions[old] = id
			r["id"], r["node_id"] = id, self
		}},
		{"signatures", `signature, situation_type, agent_type, mode, consecutive_confirmations,
			cached_confidence, decision_floor_id, guard_state, updated_at, decay_anchor_at, zero_since_at`, "signature", nil, func(r row) {
			r["decision_floor_id"] = remapFloor(im.decisions, r["decision_floor_id"].(int64))
		}},
		{"signature_embeddings", "signature, situation_type, agent_type, model, dims, vector, salient, created_at", "signature", nil, nil},
		{"signature_snapshots", "signature, pane_excerpt, created_at", "signature", nil, nil},
		{"agent_names", "node_id, agent_id, name, disabled, snoozed, wait_until, wait_reason, terminal_id, created_at", "agent_id", nil, stampNode(self)},
		{"agent_rate", "node_id, agent_id, consecutive_auto, window_start, count_in_window, paused", "agent_id", nil, stampNode(self)},
		{"error_retries", "node_id, error_signature, agent_id, retry_count, updated_at", "error_signature", nil, stampNode(self)},
		{"task_handouts", "node_id, source_path, task_text, attempts, updated_at", "source_path, task_text", nil, stampNode(self)},
		// The WHOLE content of the database task-source provider, not bookkeeping:
		// every [[task_sources]] entry on this machine names db://<node>/<name>,
		// and a copy without these rows reports success over checklists that
		// ReadTaskList can no longer find. Stamped like every node-owned row, so
		// the locator's node still resolves on the machine that owns the config.
		{"task_lists", "node_id, name, agent_name, content, revision, updated_at", "node_id, name", nil, stampNode(self)},
		{"chat_channels", "name, created_by, created_at", "name", nil, nil},
		{"audit_log", auditCols, "id", nil, func(r row) {
			old := r["id"].(int64)
			id := im.nextID()
			im.audits[old] = id
			r["id"], r["node_id"] = id, self
			r["decision_id"] = remap(im.decisions, r["decision_id"].(int64))
			r["corrects_audit_id"] = remap(im.audits, r["corrects_audit_id"].(int64))
			if r["status"] == domain.AuditStatusAutoAccepting {
				r["status"] = "escalated"
			}
		}},
		{"corrections", "id, node_id, audit_id, corrected_action, author, processed, sent, created_at", "id", nil, func(r row) {
			old := r["id"].(int64)
			id := im.nextID()
			im.corrections[old] = id
			r["id"], r["node_id"] = id, self
			r["audit_id"] = remap(im.audits, r["audit_id"].(int64))
		}},
		{"llm_retries", "id, node_id, audit_id, processed, created_at", "id",
			func(r row) bool { return r["processed"].(int64) != 0 }, func(r row) {
				r["id"], r["node_id"] = im.nextID(), self
				r["audit_id"] = remap(im.audits, r["audit_id"].(int64))
			}},
		{"task_reservations", `id, node_id, source_path, task_text, item_index, agent_id, pane_id, terminal_id,
			audit_id, reserved_at, restamps, confirmed_at`, "id", nil, func(r row) {
			r["id"], r["node_id"] = im.nextID(), self
			r["audit_id"] = remap(im.audits, r["audit_id"].(int64))
		}},
		{"kill_events", "id, node_id, state, scope, author, created_at", "id", nil, func(r row) {
			r["id"], r["node_id"] = im.nextID(), self
		}},
		{"agent_actions", agentActionColumns, "id",
			func(r row) bool {
				st := domain.AgentActionStatus(r["status"].(string))
				return st != domain.AgentActionPending && st != domain.AgentActionRunning
			}, func(r row) {
				r["id"], r["node_id"] = im.nextID(), self
				r["correction_id"] = remap(im.corrections, r["correction_id"].(int64))
			}},
		{"llm_requests", "id, node_id, request_id, signature, situation_type, agent_type, agent_id, context_json, status, created_at, session_id", "id",
			func(r row) bool { return r["status"].(string) != "pending" }, func(r row) {
				r["id"], r["node_id"] = im.nextID(), self
			}},
		{"llm_decisions", llmDecisionCols, "id",
			func(r row) bool { return r["status"].(string) != "pending" }, func(r row) {
				r["id"], r["node_id"] = im.nextID(), self
			}},
	}
}

// nextID assigns the current row's id. Into a shared store that is the id the
// row already has there, or else one derived from the row (importIDs).
//
// A destination with no allocator is the sqlite engine, whose INTEGER PRIMARY
// KEYs are normally AUTOINCREMENT. The copy still assigns them EXPLICITLY,
// counting up from the table's current MAX(id): the copy list is walked in
// ascending old-id order precisely so relative order — and every "newest by
// id" query — survives, and letting the database assign would put that
// property at the mercy of insert order while giving nothing back. SQLite
// advances sqlite_sequence for an explicit rowid above the current maximum, so
// ordinary AUTOINCREMENT inserts continue after the copied rows rather than
// colliding with them.
func (im *importer) nextID() int64 {
	if im.derived == nil {
		im.seq[im.table]++
		return im.seq[im.table]
	}
	// Drawn even for a row that is already there: it keeps the place a row
	// written in the same millisecond is told apart by.
	id := im.derived.next(im.table, im.at)
	for im.have == 0 && im.held.ids[id] {
		id = im.derived.next(im.table, im.at)
	}
	return cmp.Or(im.have, id)
}

// importTimeCol is the column holding when a row was written, for the tables
// whose ids the copy assigns.
func importTimeCol(table string) string {
	if table == "task_reservations" {
		return "reserved_at"
	}
	return "created_at"
}

func stampNode(self string) func(r row) { return func(r row) { r["node_id"] = self } }

// remap follows an id through a map; 0 ("none") stays 0, and a reference to a
// row that was not imported also becomes 0 rather than pointing at a stranger.
func remap(m map[int64]int64, old int64) int64 {
	if old == 0 {
		return 0
	}
	return m[old]
}

// remapFloor maps a decision-id floor ("exclude ids <= this"). The floor's own
// decision may be gone (DeleteSignature), so the nearest surviving OLD id at or
// below it carries the intent; none below means no floor.
func remapFloor(decisions map[int64]int64, oldFloor int64) int64 {
	if oldFloor == 0 {
		return 0
	}
	if id, ok := decisions[oldFloor]; ok {
		return id
	}
	best := int64(0)
	var bestOld int64 = -1
	for old, id := range decisions {
		if old <= oldFloor && old > bestOld {
			best, bestOld = id, old
		}
	}
	return best
}

// copyTable streams one table from src into tx.
//
// The node filter is applied to the SOURCE read, not to the write: a shared
// turso database holds every node's rows, and a local sqlite file belongs to
// one machine, so a copy out of the fleet has to choose. It is a predicate on
// the read rather than a `keep` func because a fleet-sized audit_log should not
// cross the process boundary only to be discarded.
//
// (This statement is invisible to TestEveryNodeOwnedStatementIsNodeScoped — the
// guard flattens a call's SQL argument, and every part of this one, the table
// name included, is a variable. That is pre-existing and unavoidable for a
// generic copier; the scoping is enforced here by migrateNodeScoped, which a
// test pins against the guard's own list.)
func (im *importer) copyTable(tx *sql.Tx, table, cols, order string, keep func(row) bool, xform func(row)) error {
	im.table = table
	names := splitCols(cols)
	query := `SELECT ` + cols + ` FROM ` + table + ` ORDER BY ` + order
	var args []any
	if im.srcNode != "" && migrateNodeScoped[table] {
		query = `SELECT ` + cols + ` FROM ` + table + ` WHERE node_id = ? ORDER BY ` + order
		args = []any{im.srcNode}
	}
	// Seeded before the first insert, from the DESTINATION: an explicit id
	// counting up from a stale maximum would collide with rows already there.
	if im.dst.ids == nil && migrateExplicitID[table] {
		var maxID int64
		if err := tx.QueryRowContext(im.ctx, `SELECT COALESCE(MAX(id), 0) FROM `+table).Scan(&maxID); err != nil {
			return err
		}
		im.seq[table] = maxID
	}
	rows, err := im.read.QueryContext(im.ctx, query, args...)
	if err != nil {
		return err
	}
	var batch []row
	for rows.Next() {
		vals := make([]any, len(names))
		ptrs := make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			rows.Close()
			return err
		}
		r := row{}
		for i, n := range names {
			r[n] = vals[i]
		}
		batch = append(batch, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// The whole table is read before the first insert: the source and the
	// destination may be one and the same engine in tests, and an open reader
	// blocks a writer on Turso.
	var times []int64
	if migrateExplicitID[table] {
		stamps := make([]int64, len(batch))
		for i, r := range batch {
			stamps[i], _ = r[importTimeCol(table)].(int64)
		}
		times = importTimes(stamps, im.started)
	}
	im.held = nil
	if im.derived != nil && migrateExplicitID[table] {
		if im.held, err = im.loadHeld(tx, table); err != nil {
			return err
		}
	}
	insert := `INSERT OR IGNORE INTO ` + table + ` (` + cols + `) VALUES (` + inPlaceholders(len(names)) + `)`
	written := 0
	for i, r := range batch {
		if keep != nil && !keep(r) {
			continue
		}
		if sig, _ := r["signature"].(string); im.dead[sig] && ruleTables[table] {
			continue
		}
		skip := im.since != 0 && !im.addsTo(table, r)
		im.have = 0
		if migrateExplicitID[table] {
			im.at = times[i]
			if im.held != nil {
				im.have = im.held.take(table, r)
			}
			skip = skip || im.have != 0
		}
		if xform != nil {
			xform(r)
		}
		if skip {
			continue
		}
		vals := make([]any, len(names))
		for i, n := range names {
			vals[i] = r[n]
		}
		res, err := tx.ExecContext(im.ctx, insert, vals...)
		if err != nil {
			return err
		}
		// RowsAffected, not the loop count: content-keyed knowledge merges
		// into what the destination already holds (INSERT OR IGNORE), so a row
		// the destination already had is offered and not written — and a
		// report that counted it would tell the operator their rules were
		// copied when they were skipped. An engine that cannot answer is
		// counted optimistically rather than dropping the table from the
		// report altogether.
		n, err := res.RowsAffected()
		if err != nil || n > 0 {
			written++
			continue
		}
		// Its id is free and its content is not there, so a constraint nobody
		// expected swallowed it: history lost without a word, and every later
		// reference to it left dangling. The copy is one transaction; fail it.
		// (A request_id is unique across the fleet and nothing refers to the
		// row's id: one already there is there.)
		if migrateExplicitID[table] && table != "llm_requests" {
			return fmt.Errorf("the destination refused the row of id %d", r["id"])
		}
	}
	if im.counts != nil {
		if _, seen := im.counts[table]; !seen {
			im.order = append(im.order, table)
		}
		im.counts[table] += written
	}
	return nil
}

// importIdentity are the columns that tell one row from another and that
// nothing rewrites afterwards. A copy into a shared store looks for the row
// there by these, whatever id it is held under: this copy may have run before,
// an older hap may have copied it with ids from the clock, or the local file may
// itself have been copied down from that store. (task_reservations.reserved_at
// does not qualify: every daemon start moves it.)
var importIdentity = map[string][]string{
	"decisions":         {"signature", "chosen_action", "source", "created_at"},
	"audit_log":         {"agent_id", "trigger", "situation_type", "created_at"},
	"corrections":       {"corrected_action", "created_at"},
	"llm_retries":       {"created_at"},
	"task_reservations": {"source_path", "task_text", "agent_id"},
	"kill_events":       {"state", "scope", "created_at"},
	"agent_actions":     {"kind", "created_at"},
	"llm_requests":      {"request_id"},
	"llm_decisions":     {"request_id", "created_at"},
}

// heldRows are the rows of one table a shared destination had before the copy.
type heldRows struct {
	// byKey lists the ids holding each content, oldest first. Two rows alike
	// are two rows: each match is handed out once (take).
	byKey map[string][]int64
	ids   map[int64]bool
}

// rowKey renders a row's identity columns. Drivers differ on whether TEXT
// arrives as a string or as bytes.
func rowKey(vals []any) string {
	var b strings.Builder
	for _, v := range vals {
		if raw, ok := v.([]byte); ok {
			v = string(raw)
		}
		fmt.Fprintf(&b, "%q\x00", fmt.Sprint(v))
	}
	return b.String()
}

// loadHeld reads what the destination holds of table. Decisions are the fleet's,
// so a copied-down one is found under whichever node made it; everything else
// is looked for among this node's own, unless the file came down from this store.
func (im *importer) loadHeld(tx *sql.Tx, table string) (*heldRows, error) {
	cols := importIdentity[table]
	query := `SELECT id, ` + strings.Join(cols, ", ") + ` FROM ` + table
	var args []any
	if migrateNodeScoped[table] && !im.cameDown {
		query, args = query+` WHERE node_id = ?`, []any{im.dst.self}
	}
	rows, err := tx.QueryContext(im.ctx, query+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	h := &heldRows{byKey: map[string][]int64{}, ids: map[int64]bool{}}
	for rows.Next() {
		var id int64
		vals, ptrs := make([]any, len(cols)), []any{&id}
		for i := range vals {
			ptrs = append(ptrs, &vals[i])
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		k := rowKey(vals)
		h.byKey[k] = append(h.byKey[k], id)
		h.ids[id] = true
	}
	return h, rows.Err()
}

// take returns the id the destination holds r under, 0 for none.
func (h *heldRows) take(table string, r row) int64 {
	var vals []any
	for _, c := range importIdentity[table] {
		vals = append(vals, r[c])
	}
	k := rowKey(vals)
	ids := h.byKey[k]
	if len(ids) == 0 {
		return 0
	}
	h.byKey[k] = ids[1:]
	return ids[0]
}

// importChangedCol is when a row of a table keyed by its CONTENT last changed.
// A copied table in neither this nor migrateExplicitID — rate counters, retry
// counts, hand-outs — is live state that a top-up leaves as the shared store
// has it, and so are task_reservations, the ledger of hand-outs in flight.
var importChangedCol = map[string]string{
	"signatures": "updated_at", "signature_embeddings": "created_at", "signature_snapshots": "created_at",
	"agent_names": "created_at", "task_lists": "updated_at",
}

// addsTo reports whether a top-up writes this row, one the shared store does
// not hold: only what the local file gained after the copy it adds to.
func (im *importer) addsTo(table string, r row) bool {
	sig, _ := r["signature"].(string)
	col := importChangedCol[table]
	switch {
	case table == "task_reservations":
		return false
	case migrateExplicitID[table]:
		col = importTimeCol(table)
	case col == "":
		return false
	case (table == "signature_embeddings" || table == "signature_snapshots") && im.rules[sig]:
		return true
	}
	at, _ := r[col].(int64)
	fresh := at > im.since
	if fresh && table == "signatures" {
		im.rules[sig] = true
	}
	return fresh
}

func splitCols(cols string) []string {
	parts := strings.Split(cols, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
