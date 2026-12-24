package libsqlreplica

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsql"
)

const (
	// pushBatch is how many outbox entries one push transaction covers. Each
	// becomes one statement in a single pipeline, so the bound is on the
	// request size and on how long the server's write lock is held.
	pushBatch = 200
	// pushBytes is about how much row data one push transaction carries. Rows
	// run from a hundred bytes to a pane excerpt or a whole task list, and a
	// push sends each value more than once and reads it back, all inside one
	// request timeout: a batch too big for the link fails the same way on every
	// retry, and nothing behind it is ever sent. A single larger row still goes,
	// alone.
	pushBytes = 512 << 10
	// pushProgressEvery is how many batches of one drain pass between progress
	// lines: an ordinary push is one batch and says nothing, an imported
	// history is hundreds.
	pushProgressEvery = 50
	// pushBudget is how long one Push keeps sending. It holds the sync
	// lock throughout, so a backlog that takes minutes is sent in slices: the
	// daemon pulls, honours a pause and refreshes its counters in between.
	pushBudget = 10 * time.Second
	// pullBatch is how many change-log entries one pull round reads.
	pullBatch = 1000
	// maxPullRounds bounds one Pull, so a node catching up on a large backlog
	// still returns to the daemon's loop (the next tick continues).
	maxPullRounds = 20
	// seedPage is the page size of a bootstrap's table copy.
	seedPage = 1000
	// seedWorkers is how many tables a seed downloads at once. Most of a page is
	// the wait for a far server, and more at once would mostly share the link.
	seedWorkers = 4
	// cursorPublishEvery throttles this node's cursor on the server: every
	// publish is a write, and each write moves the replication index an
	// online libsql node polls.
	cursorPublishEvery = 10 * time.Minute
	// pruneEvery throttles change-log retention.
	pruneEvery = time.Hour
	// ChangelogRetention is how long a change-log entry is kept for a node
	// that has not caught up. A node offline longer re-seeds from the tables.
	ChangelogRetention = 7 * 24 * time.Hour
)

// Push sends every local change the outbox holds. With nothing to send it
// still makes one round trip: the daemon counts a successful push as proof
// the node is on the wire, and a no-op success would clear an outage banner
// while the server is down.
func (d *DB) Push() error {
	d.syncMu.Lock()
	defer d.syncMu.Unlock()
	ctx := context.Background()
	r, tables, err := d.remoteDB(ctx)
	if err != nil {
		return err
	}
	if ok, err := d.Bootstrapped(ctx); err != nil {
		return err
	} else if !ok {
		// Seed before pushing anything into a server this replica has not
		// been seeded from (the seed pushes what is unpushed first).
		if err := d.reseed(ctx, r, tables); err != nil {
			return err
		}
		d.exec.NoteChanged()
	}
	sent, more, err := d.pushAll(ctx, r, tables, time.Now().Add(d.pushBudget))
	d.backlog.Store(more)
	if err != nil {
		return err
	}
	if sent == 0 {
		if _, err := r.Batch(ctx, []libsql.Statement{{SQL: "SELECT 1"}}); err != nil {
			return err
		}
	}
	d.mu.Lock()
	d.lastPush = d.now()
	d.mu.Unlock()
	return nil
}

// Backlog reports that the last Push used up its budget with changes still to
// send (ports.PushBacklogPort), so another one is due at once.
func (d *DB) Backlog() bool { return d.backlog.Load() }

// pushAll drains the outbox batch by batch, stopping after the batch that
// passes until (zero = never). more reports that it stopped early. Caller holds
// syncMu.
func (d *DB) pushAll(ctx context.Context, r *libsql.DB, tables map[string]*table, until time.Time) (sent int, more bool, err error) {
	if err := d.liftImported(ctx, r); err != nil {
		return 0, false, err
	}
	for batch := 1; ; batch++ {
		n, more, err := d.pushOnce(ctx, r, tables)
		sent += n
		if err != nil {
			return sent, false, err
		}
		if !more {
			return sent, false, d.importPushed(ctx)
		}
		if batch%pushProgressEvery == 0 {
			if left, err := d.Pending(ctx); err == nil {
				slog.Info("libsql: uploading a large backlog of local changes", "sent", sent, "left", left)
			}
		}
		if !until.IsZero() && !time.Now().Before(until) {
			return sent, true, nil
		}
	}
}

// pushOnce replays up to pushBatch outbox entries, or about pushBytes of rows,
// in one server transaction (pushItems), merges back what the server kept, and
// drops the entries. more reports that entries may remain.
func (d *DB) pushOnce(ctx context.Context, r *libsql.DB, tables map[string]*table) (n int, more bool, err error) {
	var (
		maxSeq int64
		items  []pushItem
		seen   = map[string]bool{}
	)
	// Entries for a table the server does not have yet are HELD, never read
	// and never cleared: dropping them would lose the change for good. They
	// go once the server has the table (refreshRemote).
	held := heldTables(tables)
	notHeld, heldArgs := "", make([]any, 0, len(held))
	if len(held) > 0 {
		notHeld = ` WHERE tbl NOT IN (` + placeholders(len(held)) + `)`
		for _, h := range held {
			heldArgs = append(heldArgs, h)
		}
	}
	floor, _, err := d.state(ctx, d.raw, stateFloor)
	if err != nil {
		return 0, false, err
	}
	// Read the entries, the rows and their clocks in ONE local transaction,
	// so the images pushed together are a consistent state (two rows swapping
	// a UNIQUE value must not be pushed half-swapped).
	err = d.readTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `SELECT seq, tbl, pk FROM hap_outbox`+notHeld+` ORDER BY seq LIMIT ?`,
			append(append([]any{}, heldArgs...), pushBatch)...)
		if err != nil {
			return err
		}
		type entry struct {
			seq int64
			at  int // its position in the window
			t   *table
			pk  string
			key []any
		}
		var entries []entry
		for rows.Next() {
			var seq int64
			var tbl, pk string
			if err := rows.Scan(&seq, &tbl, &pk); err != nil {
				rows.Close()
				return err
			}
			n++
			maxSeq = seq
			t := tables[tbl]
			if t == nil {
				// A table this build no longer has: nothing to replay it
				// from. Dropped with the batch.
				continue
			}
			key, err := decodeKey(pk)
			if err != nil || len(key) != len(t.pk) {
				slog.Warn("libsql: dropping a malformed outbox entry", "table", tbl, "key", pk, "error", err)
				continue
			}
			ck := canonKey(tbl, key)
			if seen[ck] {
				continue
			}
			seen[ck] = true
			entries = append(entries, entry{seq, n - 1, t, pk, key})
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
		more = n == pushBatch
		size := 0
		for _, e := range entries {
			row, err := readRow(ctx, tx, e.t, e.key)
			if err != nil {
				return err
			}
			if size += rowBytes(row); size > pushBytes && len(items) > 0 {
				// The rest waits for the next batch, this entry included.
				maxSeq, n, more = e.seq-1, e.at, true
				return nil
			}
			c, err := localClocks(ctx, tx, e.t.name, e.pk)
			if err != nil {
				return err
			}
			items = append(items, pushItem{t: e.t, key: e.key, row: row, clocks: c})
		}
		return nil
	})
	if err != nil {
		return 0, false, fmt.Errorf("libsql: read the outbox: %w", err)
	}
	if n == 0 {
		return 0, false, nil
	}
	if err := d.pushItems(ctx, r, items, floor); err != nil {
		return 0, false, err
	}
	if _, err := d.raw.ExecContext(ctx, `DELETE FROM hap_outbox WHERE seq <= ?`+strings.Replace(notHeld, "WHERE", "AND", 1),
		append([]any{maxSeq}, heldArgs...)...); err != nil {
		// The server has the rows; the next push replays them again, which
		// the clock comparison makes harmless.
		return 0, false, fmt.Errorf("libsql: clear the pushed outbox: %w", err)
	}
	return n, more, nil
}

// rowBytes is about how much a row weighs on the wire.
func rowBytes(row []any) int {
	n := 0
	for _, v := range row {
		switch v := v.(type) {
		case string:
			n += len(v)
		case []byte:
			n += len(v)
		default:
			n += 8
		}
	}
	return n
}

// pushedKey is one key a push replays.
type pushedKey struct {
	t   *table
	key []any
}

// tagged wraps a push's statements so the change-log entries they cause carry
// this node's id, which is what lets its pull skip its own writes. A marker
// entry records where this transaction's entries start, and the tail tags
// the entries after it — but ONLY those naming a key this push sent
// (hap_push_keys, rendered by the server's own json_array so the text matches
// the triggers' exactly). A bare "every entry after my marker" relies
// on the server serializing the whole transaction; a server that let another
// node's writes commit inside that range would have them tagged as this
// node's, and that node would then skip them on its own pull — rows lost for
// good, with nothing to correct it. The narrowing costs nothing where the
// range is exclusive; where it is not, the worst case is this node fetching a
// row it pushed itself (a conflict-delete of a key outside the batch goes
// untagged the same way), which is the safe direction.
//
// The marker INSERT stays the FIRST statement after Tx's BEGIN, so the write
// lock is taken there (a read ahead of it would start the transaction as a
// reader and could fail with SQLITE_BUSY_SNAPSHOT; see store.sqliteDSN).
//
// The push's bookkeeping lives in ORDINARY tables (hap_push_marks,
// hap_push_keys) under a token unique to this push, written and deleted
// inside its own transaction — never TEMP tables: sqld classifies every
// statement before SQLite sees it and refuses CREATE TEMP TABLE outright
// ("unsupported statement"), which failed every push in production while an
// in-process SQLite accepted it (hranafake now refuses it too). Nothing else
// ever observes these rows: they commit and vanish in the same transaction,
// and a failed one rolls them back.
func (d *DB) tagged(stmts []libsql.Statement, keys []pushedKey) []libsql.Statement {
	tok := d.nodeID + ":" + strconv.FormatInt(d.now().UnixNano(), 36) + ":" + strconv.FormatUint(d.pushSeq.Add(1), 36)
	out := make([]libsql.Statement, 0, len(stmts)+len(keys)+8)
	out = append(out,
		libsql.Statement{SQL: `INSERT INTO hap_changelog (tbl, pk, origin, at) VALUES ('', '', ?, 0)`, Args: []any{d.nodeID}},
		libsql.Statement{SQL: `INSERT INTO hap_push_marks (tok, seq) VALUES (?, last_insert_rowid())`, Args: []any{tok}},
		// The server's own clock stamping stands aside while a push writes:
		// the push records the EDIT's clocks itself (pushStmts).
		libsql.Statement{SQL: `INSERT INTO hap_sync_pushing (x) VALUES (1)`},
	)
	for _, k := range keys {
		out = append(out, libsql.Statement{
			SQL:  `INSERT INTO hap_push_keys (tok, tbl, pk) VALUES (?, ?, json_array(` + placeholders(len(k.key)) + `))`,
			Args: append([]any{tok, k.t.name}, k.key...),
		})
	}
	out = append(out, stmts...)
	return append(out,
		libsql.Statement{SQL: `UPDATE hap_changelog SET origin = ? WHERE seq > (SELECT seq FROM hap_push_marks WHERE tok = ?)
			AND (tbl, pk) IN (SELECT tbl, pk FROM hap_push_keys WHERE tok = ?)`, Args: []any{d.nodeID, tok, tok}},
		libsql.Statement{SQL: `DELETE FROM hap_changelog WHERE seq = (SELECT seq FROM hap_push_marks WHERE tok = ?)`, Args: []any{tok}},
		libsql.Statement{SQL: `DELETE FROM hap_push_keys WHERE tok = ?`, Args: []any{tok}},
		libsql.Statement{SQL: `DELETE FROM hap_push_marks WHERE tok = ?`, Args: []any{tok}},
		libsql.Statement{SQL: `DELETE FROM hap_sync_pushing`},
	)
}

// Pull applies the other nodes' changes since this node's cursor. changed is
// true when any row was applied — the daemon re-reads its rules on it.
func (d *DB) Pull() (changed bool, err error) {
	changed, err = d.pull()
	if err != nil {
		return changed, err // a caller that got an error acts on nothing else
	}
	return d.carried.Swap(false) || changed, nil
}

// CarryChange makes the next Pull report a change: rows arrived by a pull whose
// caller had nobody to tell.
func (d *DB) CarryChange() { d.carried.Store(true) }

func (d *DB) pull() (changed bool, err error) {
	d.syncMu.Lock()
	defer d.syncMu.Unlock()
	ctx := context.Background()
	r, tables, err := d.remoteDB(ctx)
	if err != nil {
		return false, err
	}
	if ok, err := d.Bootstrapped(ctx); err != nil {
		return false, err
	} else if !ok {
		// Not seeded — a fresh replica, or one whose sync state was dropped
		// on meeting a different server (checkServerIdentity). Seed now.
		if err := d.reseed(ctx, r, tables); err != nil {
			return false, err
		}
		d.exec.NoteChanged()
		return true, nil
	}
	if unseeded, err := d.unseededTables(ctx, tables); err != nil {
		return false, err
	} else if len(unseeded) > 0 {
		// A table this replica holds that it was never seeded with — one its
		// build did not have when the log carried its rows past this node's
		// cursor, or one the server did not have yet. Its existing rows are
		// in no entry this node will read again; only the tables can say.
		slog.Info("libsql: re-seeding for tables this replica was never seeded with", "tables", unseeded)
		if err := d.reseed(ctx, r, tables); err != nil {
			return false, err
		}
		changed = true
	}
	for round := 0; round < maxPullRounds; round++ {
		applied, more, err := d.pullOnce(ctx, r, tables)
		if err != nil {
			return changed, err
		}
		changed = changed || applied
		if !more {
			break
		}
	}
	d.mu.Lock()
	d.lastPull = d.now()
	d.mu.Unlock()
	d.housekeep(ctx, r)
	if changed {
		d.exec.NoteChanged()
	}
	return changed, nil
}

// pullOnce reads one page of the change log. more reports a full page.
func (d *DB) pullOnce(ctx context.Context, r *libsql.DB, tables map[string]*table) (applied, more bool, err error) {
	cursor, _, err := d.state(ctx, d.raw, stateCursor)
	if err != nil {
		return false, false, err
	}
	sent := time.Now()
	res, err := r.Batch(ctx, []libsql.Statement{
		{SQL: `SELECT seq, tbl, pk, origin FROM hap_changelog WHERE seq > ? ORDER BY seq LIMIT ?`,
			Args: []any{cursor, int64(pullBatch)}},
		{SQL: `SELECT v FROM hap_sync_meta WHERE k = 'pruned_through'`},
		{SQL: listTriggersSQL},
		{SQL: `SELECT v FROM hap_sync_meta WHERE k = 'clock_floor'`},
		{SQL: `SELECT ` + wallMsExpr},
	})
	if err != nil {
		return false, false, err
	}
	if err := d.noteServerClock(ctx, res[4], sent, time.Now()); err != nil {
		return false, false, err
	}
	// A logging trigger gone (a table rebuilt by a migration, or created by a
	// node that does not install them) means writes went unlogged. The repair
	// raises the retention floor, so the next round re-seeds — here and on
	// every other replica.
	var present []string
	for _, row := range res[2].Rows {
		if s, ok := row[0].(string); ok {
			present = append(present, s)
		}
	}
	if len(missingTriggers(tables, present)) > 0 {
		// Re-read the server's tables FIRST: a trigger can be missing because
		// its table is gone (dropped by a newer build's migration), and
		// repairing from the cached table set would CREATE TRIGGER on a table
		// that no longer exists — failing every pull, forever. A table the
		// server lacks is simply held until it has it again.
		if err := resolveRemoteColumns(ctx, r, tables); err != nil {
			return false, false, err
		}
		if len(missingTriggers(tables, present)) > 0 {
			if _, err := ensureChangelog(ctx, r, tables); err != nil {
				return false, false, err
			}
			return false, true, nil
		}
	}
	if len(res[1].Rows) == 1 {
		if pruned, ok := res[1].Rows[0][0].(int64); ok && pruned > cursor {
			// Entries this node never read are gone: only the tables
			// themselves can say what changed.
			slog.Warn("libsql: this node fell behind the server's change-log retention; re-seeding",
				"cursor", cursor, "pruned_through", pruned)
			if err := d.reseed(ctx, r, tables); err != nil {
				return false, false, err
			}
			return true, false, nil
		}
	}
	var floor int64
	if len(res[3].Rows) == 1 {
		floor, _ = res[3].Rows[0][0].(int64)
	}
	log := res[0].Rows
	if len(log) == 0 {
		return false, false, d.setFloor(ctx, floor)
	}
	maxSeq := cursor
	type key struct {
		t   *table
		key []any
	}
	var keys []key
	seen := map[string]bool{}
	for _, row := range log {
		seq, _ := row[0].(int64)
		maxSeq = max(maxSeq, seq)
		tbl, _ := row[1].(string)
		pk, _ := row[2].(string)
		origin, _ := row[3].(string)
		t := tables[tbl]
		if tbl == "" || origin == d.nodeID || t == nil || len(t.remote) == 0 {
			continue
		}
		k, err := decodeKey(pk)
		if err != nil || len(k) != len(t.pk) {
			continue
		}
		ck := canonKey(tbl, k)
		if !seen[ck] {
			seen[ck] = true
			keys = append(keys, key{t, k})
		}
	}
	// The CURRENT server row and clocks of every key, in one round trip: the
	// log names keys, never images, so several changes to one row cost one
	// fetch.
	var stmts []libsql.Statement
	for _, k := range keys {
		stmts = append(stmts, fetchStmts(k.t, k.key)...)
	}
	var fetched []libsql.Rows
	if len(stmts) > 0 {
		if fetched, err = r.Batch(ctx, stmts); err != nil {
			return false, false, err
		}
	}
	n := 0
	err = d.applyTx(ctx, func(tx *sql.Tx, pending pendingFunc) error {
		acts := make([]mergeAct, 0, len(keys))
		for i, k := range keys {
			a, err := planMerge(ctx, tx, k.t, k.key, serverRowOf(fetched[2*i], fetched[2*i+1]), floor, false, pending)
			if err != nil {
				return err
			}
			acts = append(acts, a)
		}
		m, err := applyMerges(ctx, tx, acts, pending, nil)
		if err != nil {
			return err
		}
		n = m
		if err := setState(ctx, tx, stateFloor, floor); err != nil {
			return err
		}
		return setState(ctx, tx, stateCursor, maxSeq)
	})
	if err != nil {
		return false, false, fmt.Errorf("libsql: apply pulled rows: %w", err)
	}
	return n > 0, len(log) == pullBatch, nil
}

// noteServerClock measures this machine's clock against the server's (the
// server's reading taken at the midpoint of the round trip) and stores the
// offset every local edit is stamped with. It says so, at most hourly, when
// the two are far apart: the offset corrects the stamps, but a clock that
// wrong is worth fixing (NTP), and an edit made while it could not be
// measured is still stamped by it.
func (d *DB) noteServerClock(ctx context.Context, res libsql.Rows, sent, recv time.Time) error {
	if len(res.Rows) != 1 {
		return nil
	}
	server, ok := res.Rows[0][0].(int64)
	if !ok {
		return nil
	}
	mid := sent.UnixMilli() + recv.Sub(sent).Milliseconds()/2
	off := server - mid
	if off < clockDeadbandMs && off > -clockDeadbandMs {
		// Within the measurement's own noise (up to half a round trip):
		// correcting by it would REORDER edits on machines whose clocks agree.
		off = 0
	}
	if off > clockSkewWarnMs || off < -clockSkewWarnMs {
		d.mu.Lock()
		warn := d.now().Sub(d.lastSkewWarn) >= time.Hour
		if warn {
			d.lastSkewWarn = d.now()
		}
		d.mu.Unlock()
		if warn {
			slog.Warn("libsql: this machine's clock disagrees with the server's; edits are stamped in the server's "+
				"time, but fix the clock (NTP) — an edit made before the next successful pull still uses the old offset",
				"offset", time.Duration(off)*time.Millisecond)
		}
	}
	// And bring the HLC itself back within the bound: a clock that ran ahead
	// before this correction left it there, and it only ever advances. Every
	// later stamp is still after every clock the server stored for this node,
	// since those were bounded by the same lead.
	if _, err := d.raw.ExecContext(ctx, `UPDATE hap_hlc SET off = ?`, off); err != nil {
		return err
	}
	_, err := d.raw.ExecContext(ctx, `UPDATE hap_hlc SET v = MIN(v, `+ceilExpr+`)`)
	return err
}

// clockSkewWarnMs is the clock disagreement past which a pull warns.
const clockSkewWarnMs = 30_000

// clockDeadbandMs is the disagreement below which no correction is applied:
// a measured offset carries up to half a round trip of noise, and a fleet on
// NTP agrees far better than that.
const clockDeadbandMs = 2_000

// setFloor records the server's clock floor locally.
func (d *DB) setFloor(ctx context.Context, floor int64) error {
	tx, err := d.raw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := setState(ctx, tx, stateFloor, floor); err != nil {
		return err
	}
	return tx.Commit()
}

// Bootstrap seeds the replica from the server: every replicated table copied
// verbatim, and the cursor set to where the change log stood before the copy
// (a change landing during it is pulled again, which is harmless).
func (d *DB) Bootstrap(ctx context.Context) error {
	d.syncMu.Lock()
	defer d.syncMu.Unlock()
	d.progress(SeedProgress{Phase: SeedConnecting})
	r, tables, err := d.remoteDB(ctx)
	if err != nil {
		return err
	}
	return d.reseed(ctx, r, tables)
}

// reseed re-copies the replica from the server, merging every row by its
// clocks (after first trying to push what is unpushed). A key-for-key
// mirror, deliberately not store's importer: that copier re-allocates ids and
// scopes by node for a move BETWEEN engines, where this must reproduce the
// server's rows exactly or every later change-log key misses. Caller holds
// syncMu.
func (d *DB) reseed(ctx context.Context, r *libsql.DB, tables map[string]*table) error {
	if _, _, err := d.pushAll(ctx, r, tables, time.Time{}); err != nil {
		slog.Warn("libsql: pushing before the re-seed failed; the unpushed rows are kept", "error", err)
	}
	// The cursor is never set below pruned_through: retention can empty the
	// log entirely (every live cursor had read it), and a head of 0 under a
	// non-zero floor would read as "fell behind" on every pull — a full
	// re-seed per tick, forever.
	replicated := make([]*table, 0, len(tables))
	for _, t := range sortedTables(tables) {
		if len(t.remote) > 0 {
			replicated = append(replicated, t)
		}
	}
	sent := time.Now()
	head, err := r.Batch(ctx, []libsql.Statement{
		{SQL: `SELECT MAX(
		COALESCE((SELECT MAX(seq) FROM hap_changelog), 0),
		COALESCE((SELECT v FROM hap_sync_meta WHERE k = 'pruned_through'), 0))`},
		{SQL: `SELECT ` + floorExpr},
		{SQL: `SELECT ` + wallMsExpr},
	})
	if err != nil {
		return err
	}
	if err := d.noteServerClock(ctx, head[2], sent, time.Now()); err != nil {
		return err
	}
	cursor, _ := head[0].Rows[0][0].(int64)
	floor, _ := head[1].Rows[0][0].(int64)
	// For the progress report alone, and apart from the reads above: counting
	// takes the server time that would pass for a clock difference.
	ask := []libsql.Statement{{SQL: `SELECT COUNT(*) FROM hap_clock`}}
	for _, t := range replicated {
		ask = append(ask, libsql.Statement{SQL: `SELECT COUNT(*) FROM ` + ident(t.name)})
	}
	counted, err := r.Batch(ctx, ask)
	if err != nil {
		slog.Warn("libsql: counting the shared rows failed; copying without a total", "error", err)
	}
	var total int64
	for _, c := range counted {
		n, _ := c.Rows[0][0].(int64)
		total += n
	}
	slog.Info("libsql: copying the shared database to this machine", "rows", total, "tables", len(replicated))
	copied := &seedCount{report: d.progress, phase: SeedCopying, total: total, passes: 1}
	pages, err := copyTables(ctx, r, replicated, seedWorkers, copied)
	if err != nil && ctx.Err() == nil {
		// Downloads that share a slow link can each outlast the request timeout
		// where one at a time would not.
		slog.Warn("libsql: downloading several tables at once failed; trying one at a time", "error", err)
		copied.reset()
		pages, err = copyTables(ctx, r, replicated, 1, copied)
	}
	if err != nil {
		return err
	}
	// Only after every table: a clock read before its row would call a row that
	// changed in between current when it is not.
	// Every clock the server holds, grouped by key.
	clocks := map[string][][]any{}
	var after int64
	for {
		res, err := r.Batch(ctx, []libsql.Statement{{SQL: `SELECT rowid, tbl, pk, col, hlc, node, alive FROM hap_clock
			WHERE rowid > ? ORDER BY rowid LIMIT ?`, Args: []any{after, int64(seedPage)}}})
		if err != nil {
			return fmt.Errorf("libsql: copy the clocks: %w", err)
		}
		for _, row := range res[0].Rows {
			after, _ = row[0].(int64)
			tbl, _ := row[1].(string)
			pk, _ := row[2].(string)
			clocks[tbl+"\x00"+pk] = append(clocks[tbl+"\x00"+pk], row[3:])
		}
		copied.add(len(res[0].Rows))
		if len(res[0].Rows) < seedPage {
			break
		}
	}
	// Only now, with every row in hand, is the local file touched — in one
	// transaction, so a failed copy leaves the replica as it was. Each row is
	// MERGED by its clocks, exactly as a pull merges one: a later local edit
	// survives, and a row the server no longer has goes unless the replica
	// edited it after the server's delete.
	err = d.applyTx(ctx, func(tx *sql.Tx, pending pendingFunc) error {
		var acts []mergeAct
		onServer := map[string]bool{}
		// Every row is planned, written and has its clocks recorded.
		saved := &seedCount{report: d.progress, phase: SeedSaving, total: rowCount(pages), passes: 3}
		saved.reset()
		for _, p := range pages {
			for _, row := range p.rows {
				saved.add(1)
				key := keyOf(p.t, p.t.shared(), row)
				onServer[canonKey(p.t.name, key)] = true
				pk, err := localKeyText(ctx, tx, key)
				if err != nil {
					return err
				}
				a, err := planMerge(ctx, tx, p.t, key, serverRow{row: row, clocks: clocksFromRows(clocks[p.t.name+"\x00"+pk])}, floor, false, pending)
				if err != nil {
					return err
				}
				acts = append(acts, a)
			}
		}
		for _, t := range sortedTables(tables) {
			if len(t.remote) == 0 {
				continue
			}
			local, err := localKeys(ctx, tx, t)
			if err != nil {
				return err
			}
			for _, key := range local {
				if onServer[canonKey(t.name, key)] {
					continue
				}
				pk, err := localKeyText(ctx, tx, key)
				if err != nil {
					return err
				}
				a, err := planMerge(ctx, tx, t, key, serverRow{clocks: clocksFromRows(clocks[t.name+"\x00"+pk])}, floor, false, pending)
				if err != nil {
					return err
				}
				acts = append(acts, a)
			}
		}
		if _, err := applyMerges(ctx, tx, acts, pending, saved.add); err != nil {
			return err
		}
		for _, t := range sortedTables(tables) {
			if len(t.remote) == 0 {
				continue
			}
			if err := setState(ctx, tx, seededKey(t.name), 1); err != nil {
				return err
			}
		}
		if err := setState(ctx, tx, stateFloor, floor); err != nil {
			return err
		}
		if err := setState(ctx, tx, stateCursor, cursor); err != nil {
			return err
		}
		d.mu.Lock()
		id := d.serverID
		d.mu.Unlock()
		if err := setState(ctx, tx, stateServerID, id); err != nil {
			return err
		}
		return setState(ctx, tx, stateBootstrapped, 1)
	})
	if err != nil {
		return err
	}
	// Register the cursor at once. Retention prunes below the cursors it can
	// SEE, so a node that had not published one yet would have the entries it
	// still needs pruned by the first other node to tidy up — and re-seed.
	if err := d.publishCursor(ctx, r, d.now()); err != nil {
		slog.Warn("libsql: publishing this node's change-log cursor failed", "error", err)
	}
	return nil
}

// seedReportEvery is how many rows pass between progress reports.
const seedReportEvery = 100

// seedRows is one downloaded page of a table.
type seedRows struct {
	t    *table
	rows [][]any
}

func rowCount(pages []seedRows) (n int64) {
	for _, p := range pages {
		n += int64(len(p.rows))
	}
	return n
}

// seedCount adds up one phase's rows and reports the sum. A phase that goes over
// its rows more than once counts each of the passes.
type seedCount struct {
	report func(SeedProgress)
	phase  SeedPhase
	total  int64 // 0 when unknown
	passes int64

	mu       sync.Mutex
	counted  int64
	reported int64 // counted, at the last report
}

func (c *seedCount) add(n int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counted += int64(n)
	last := c.counted-int64(n) < c.total*c.passes && c.counted >= c.total*c.passes
	if !last && c.counted-c.reported < seedReportEvery {
		return
	}
	c.reported = c.counted
	done := c.counted / c.passes
	if c.total > 0 {
		done = min(done, c.total) // rows written since they were counted
	}
	c.report(SeedProgress{Phase: c.phase, Done: done, Total: c.total})
}

func (c *seedCount) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.counted, c.reported = 0, 0
	c.report(SeedProgress{Phase: c.phase, Total: c.total})
}

// copyTables downloads tables whole, workers of them at a time, and returns
// their pages in the order the tables were given. The first failure stops the
// rest and is returned once they have stopped.
func copyTables(ctx context.Context, r *libsql.DB, tables []*table, workers int, count *seedCount) ([]seedRows, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	pages := make([][]seedRows, len(tables))
	next := make(chan int)
	var wg sync.WaitGroup
	for range min(workers, len(tables)) {
		wg.Go(func() {
			for i := range next {
				p, err := copyTable(ctx, r, tables[i], count)
				if err != nil {
					cancel(fmt.Errorf("libsql: copy %s: %w", tables[i].name, err))
					return
				}
				pages[i] = p
			}
		})
	}
feed:
	for i := range tables {
		select {
		case next <- i:
		case <-ctx.Done():
			break feed
		}
	}
	close(next)
	wg.Wait()
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	return slices.Concat(pages...), nil
}

// copyTable downloads one table page by page.
func copyTable(ctx context.Context, r *libsql.DB, t *table, count *seedCount) (pages []seedRows, err error) {
	q := `SELECT rowid AS "hap_rowid", ` + identList(t.shared()) + ` FROM ` + ident(t.name) +
		` WHERE rowid > ? ORDER BY rowid LIMIT ?`
	var after int64
	for {
		res, err := r.Batch(ctx, []libsql.Statement{{SQL: q, Args: []any{after, int64(seedPage)}}})
		if err != nil {
			return nil, err
		}
		rows := res[0].Rows
		for i, row := range rows {
			after, _ = row[0].(int64)
			rows[i] = row[1:]
		}
		if len(rows) > 0 {
			pages = append(pages, seedRows{t, rows})
			count.add(len(rows))
		}
		if len(rows) < seedPage {
			return pages, nil
		}
	}
}

// refreshRemote re-resolves the server's columns and logs any table that has
// just appeared there. Caller holds syncMu, which every reader of t.remote
// also holds. Best effort: the previous answer stands on failure.
func (d *DB) refreshRemote(ctx context.Context, r *libsql.DB) {
	d.mu.Lock()
	tables := d.tables
	d.mu.Unlock()
	if err := resolveRemoteColumns(ctx, r, tables); err != nil {
		slog.Warn("libsql: re-reading the server's columns failed", "error", err)
		return
	}
	if _, err := ensureChangelog(ctx, r, tables); err != nil {
		slog.Warn("libsql: extending the server's change log failed", "error", err)
	}
}

// publishCursor records this node's cursor on the server.
func (d *DB) publishCursor(ctx context.Context, r *libsql.DB, now time.Time) error {
	cursor, _, err := d.state(ctx, d.raw, stateCursor)
	if err != nil {
		return err
	}
	if _, err := r.Batch(ctx, []libsql.Statement{{SQL: `INSERT INTO hap_sync_cursors (node_id, seq, at)
		VALUES (?, ?, ?) ON CONFLICT (node_id) DO UPDATE SET seq = excluded.seq, at = excluded.at`,
		Args: []any{d.nodeID, cursor, now.Unix()}}}); err != nil {
		return err
	}
	d.mu.Lock()
	d.lastCursor = now
	d.mu.Unlock()
	return nil
}

// housekeep publishes this node's cursor and prunes the change log, each on
// its own throttle. Best effort: a failure is logged and retried next time.
func (d *DB) housekeep(ctx context.Context, r *libsql.DB) {
	now := d.now()
	d.mu.Lock()
	publish := now.Sub(d.lastCursor) >= cursorPublishEvery
	prune := now.Sub(d.lastPrune) >= pruneEvery
	d.mu.Unlock()
	if !publish && !prune {
		return
	}
	// On the same throttle, re-read the server's tables and columns: another
	// node's migration may have added a table this node holds changes for
	// (released from the outbox now) or a column it can now replay.
	d.refreshRemote(ctx, r)
	// A prune always publishes first: it prunes below the cursors it can see,
	// and this node's must be among them.
	if err := d.publishCursor(ctx, r, now); err != nil {
		slog.Warn("libsql: publishing this node's change-log cursor failed", "error", err)
		return
	}
	if !prune {
		return
	}
	if err := PruneChangelog(ctx, r, now); err != nil {
		slog.Warn("libsql: change-log retention failed", "error", err)
		return
	}
	if err := d.pruneLocalClocks(ctx); err != nil {
		slog.Warn("libsql: pruning the replica's clocks failed", "error", err)
	}
	d.mu.Lock()
	d.lastPrune = now
	d.mu.Unlock()
}

// pruneLocalClocks drops the replica's clocks below the server's floor: a
// missing clock already reads as the floor, so they can decide nothing. A
// key still waiting in the outbox keeps its clocks — they are what its push
// is judged by.
func (d *DB) pruneLocalClocks(ctx context.Context) error {
	f, _, err := d.state(ctx, d.raw, stateFloor)
	if err != nil || f == 0 {
		return err
	}
	_, err = d.raw.ExecContext(ctx, `DELETE FROM hap_clock WHERE hlc < ? AND NOT EXISTS
		(SELECT 1 FROM hap_outbox o WHERE o.tbl = hap_clock.tbl AND o.pk = hap_clock.pk)`, f)
	return err
}

// ruleTables are the fleet-wide tables keyed by content, where an imported row
// and another node's can be the same row. Every other imported key is this
// node's alone.
var ruleTables = []string{"signatures", "signature_embeddings", "signature_snapshots"}

const (
	// importAge is the oldest an imported rule's stamp is made. A stamp the server
	// has pruned past reads as older than anything, and its row is refused.
	importAge = ChangelogRetention - 24*time.Hour
	// liftAge is how old an imported row's stamp may get while it waits to be
	// pushed: short of the retention by enough for a prune to run between the
	// check and the push, and for clocks that disagree.
	liftAge = ChangelogRetention - 12*time.Hour
)

// importClocks are the clock values importAge and liftAge stand for now, on the
// server's time (off being how far that is from this machine's). Both stay above
// the server's floor: a peer whose clock runs ahead prunes earlier than it
// should, and the floor it leaves never comes back down.
func (d *DB) importClocks(ctx context.Context) (oldest, lift, off int64, err error) {
	if err := d.raw.QueryRowContext(ctx, `SELECT COALESCE((SELECT off FROM hap_hlc), 0)`).Scan(&off); err != nil {
		return 0, 0, 0, fmt.Errorf("libsql: read the clock offset: %w", err)
	}
	floor, _, err := d.state(ctx, d.raw, stateFloor)
	if err != nil {
		return 0, 0, 0, err
	}
	at := func(age time.Duration) int64 { return (d.now().Add(-age).UnixMilli() + off) * 65536 }
	margin := int64(time.Hour/time.Millisecond) * 65536
	return max(at(importAge), floor+margin), max(at(liftAge), floor+1), off, nil
}

// ImportRows runs fn, which writes another database's history into the replica,
// and records which rows it wrote: they alone are exempt from being too old to
// push (liftImported).
//
// With backdate, rules are restamped with the time they were last changed. The
// capture triggers stamped them "now", which would beat an edit another node
// made before the import and has not pushed yet. A rule's embedding and snapshot
// take the rule's own time, or the three could meet different fates.
func (d *DB) ImportRows(ctx context.Context, backdate bool, fn func() error) error {
	var before int64
	if err := d.raw.QueryRowContext(ctx, `SELECT v FROM hap_hlc`).Scan(&before); err != nil {
		return fmt.Errorf("libsql: read the clock: %w", err)
	}
	if err := fn(); err != nil {
		return err
	}
	oldest, _, off, err := d.importClocks(ctx)
	if err != nil {
		return err
	}
	tx, err := d.raw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO hap_imported (tbl, pk) SELECT tbl, pk FROM hap_clock
		WHERE hlc > ? AND col = '' AND alive = 1 AND pushed = 0 AND node = ?`, before, d.nodeID); err != nil {
		return fmt.Errorf("libsql: record the imported rows: %w", err)
	}
	for _, t := range ruleTables {
		if !backdate {
			break
		}
		if _, err := tx.ExecContext(ctx, `UPDATE hap_clock SET hlc = MIN(hlc, MAX((r.updated_at + ?) * 65536, ?))
			FROM signatures r WHERE hap_clock.tbl = ? AND hap_clock.pk = json_array(r.signature) AND hap_clock.col = ''
				AND hap_clock.hlc > ? AND hap_clock.alive = 1 AND hap_clock.pushed = 0 AND hap_clock.node = ?`,
			off, oldest, t, before, d.nodeID); err != nil {
			return fmt.Errorf("libsql: backdate imported %s: %w", t, err)
		}
	}
	return tx.Commit()
}

// liftImported keeps imported rows above the server's clock floor for as long as
// the server is away or sync is paused. Below it they would be refused, and then
// deleted here to match, with the import on record as complete.
//
// A rule the server has meanwhile got, or deleted, is left to lose: the other
// node's edit is the later one. Any other edit that old loses too, by design —
// only an import has nobody to notice what became of it.
func (d *DB) liftImported(ctx context.Context, r *libsql.DB) error {
	var waiting bool
	if err := d.raw.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM hap_imported)`).Scan(&waiting); err != nil || !waiting {
		return err
	}
	target, limit, _, err := d.importClocks(ctx)
	if err != nil {
		return err
	}
	const overdue = ` FROM hap_clock WHERE hlc < ? AND col = '' AND alive = 1 AND pushed = 0 AND node = ?
		AND EXISTS (SELECT 1 FROM hap_imported i WHERE i.tbl = hap_clock.tbl AND i.pk = hap_clock.pk)`
	if err := d.raw.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1`+overdue+`)`, limit, d.nodeID).Scan(&waiting); err != nil || !waiting {
		return err
	}
	var stmts []libsql.Statement
	for _, t := range ruleTables {
		stmts = append(stmts,
			libsql.Statement{SQL: `SELECT json_array(signature) FROM ` + t},
			libsql.Statement{SQL: `SELECT pk FROM hap_clock WHERE tbl = ? AND col = '' AND alive = 0`, Args: []any{t}})
	}
	res, err := r.Batch(ctx, stmts)
	if err != nil {
		return fmt.Errorf("libsql: read the server's rules: %w", err)
	}
	tx, err := d.raw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for i, rs := range res {
		for _, row := range rs.Rows {
			if _, err := tx.ExecContext(ctx, `DELETE FROM hap_imported WHERE tbl = ? AND pk = ?`, ruleTables[i/2], row[0]); err != nil {
				return err
			}
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE hap_clock SET hlc = ? WHERE rowid IN (SELECT rowid`+overdue+`)`,
		target, limit, d.nodeID); err != nil {
		return fmt.Errorf("libsql: keep imported rows current: %w", err)
	}
	return tx.Commit()
}

// importPushed forgets the imported keys once nothing is left to push.
func (d *DB) importPushed(ctx context.Context) error {
	var done bool
	if err := d.raw.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM hap_imported)
		AND NOT EXISTS (SELECT 1 FROM hap_outbox)`).Scan(&done); err != nil || !done {
		return err
	}
	_, err := d.raw.ExecContext(ctx, `DELETE FROM hap_imported WHERE NOT EXISTS (SELECT 1 FROM hap_outbox)`)
	return err
}

// DeletedRules says when (Unix ms) each deleted rule was deleted, by any node,
// back to importAge: an older deletion no longer beats an imported rule. It
// asks the server, because seeding a replica copies the rows there are and says
// nothing of the ones there were, and adds what this node deleted and has not
// pushed.
func (d *DB) DeletedRules(ctx context.Context) (map[string]int64, error) {
	oldest, _, off, err := d.importClocks(ctx)
	if err != nil {
		return nil, err
	}
	r, _, err := d.remoteDB(ctx)
	if err != nil {
		return nil, err
	}
	const q = `SELECT pk, hlc FROM hap_clock WHERE tbl = 'signatures' AND col = '' AND alive = 0 AND hlc >= ?`
	res, err := r.Batch(ctx, []libsql.Statement{{SQL: q, Args: []any{oldest}}})
	if err != nil {
		return nil, fmt.Errorf("libsql: read the deleted rules: %w", err)
	}
	out := map[string]int64{}
	note := func(pk string, hlc int64) {
		key, err := decodeKey(pk)
		if err != nil || len(key) != 1 {
			return
		}
		if sig, ok := key[0].(string); ok {
			out[sig] = max(out[sig], hlc/65536-off)
		}
	}
	for _, row := range res[0].Rows {
		pk, _ := row[0].(string)
		hlc, _ := row[1].(int64)
		note(pk, hlc)
	}
	rows, err := d.raw.QueryContext(ctx, q, oldest)
	if err != nil {
		return nil, fmt.Errorf("libsql: read the deleted rules: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var pk string
		var hlc int64
		if err := rows.Scan(&pk, &hlc); err != nil {
			return nil, err
		}
		note(pk, hlc)
	}
	return out, rows.Err()
}

// PruneChangelog deletes the change-log entries every live replica has read,
// and every entry older than ChangelogRetention whoever has read it — the
// bound on the log's size, whatever the fleet does. It records how far it
// pruned, which is what tells a node whose cursor is below that to re-seed.
func PruneChangelog(ctx context.Context, r *libsql.DB, now time.Time) error {
	horizon := now.Add(-ChangelogRetention).Unix()
	cond := `tbl != '' AND (seq <= COALESCE((SELECT MIN(seq) FROM hap_sync_cursors WHERE at >= ?), 0) OR at < ?)`
	_, err := r.Tx(ctx, []libsql.Statement{
		{SQL: `INSERT INTO hap_sync_meta (k, v) SELECT 'pruned_through', m FROM
			(SELECT MAX(seq) AS m FROM hap_changelog WHERE ` + cond + `) WHERE m IS NOT NULL
			ON CONFLICT (k) DO UPDATE SET v = MAX(v, excluded.v)`, Args: []any{horizon, horizon}},
		{SQL: `DELETE FROM hap_changelog WHERE ` + cond, Args: []any{horizon, horizon}},
		// Clocks older than the horizon go too; the newest of them becomes the
		// floor, which a missing clock reads as — so an edit that old can
		// never win against anything.
		{SQL: `INSERT INTO hap_sync_meta (k, v) SELECT 'clock_floor', m FROM
			(SELECT MAX(hlc) AS m FROM hap_clock WHERE hlc < ?) WHERE m IS NOT NULL
			ON CONFLICT (k) DO UPDATE SET v = MAX(v, excluded.v)`, Args: []any{horizon * 1000 * 65536}},
		{SQL: `DELETE FROM hap_clock WHERE hlc < ?`, Args: []any{horizon * 1000 * 65536}},
	})
	return err
}

// readTx runs fn in a local transaction that writes nothing.
func (d *DB) readTx(ctx context.Context, fn func(tx *sql.Tx) error) error {
	tx, err := d.raw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	return fn(tx)
}

// pendingFunc reports whether a key still has unpushed changes. It is asked of
// the outbox per key, and only for a row that collides on a UNIQUE value:
// reading every pending key up front made each batch of a long upload pay for
// the whole backlog, under the replica's write lock.
type pendingFunc func(tbl string, key []any) (bool, error)

// applyTx runs fn in a local transaction with capture SUPPRESSED, handing it
// which keys still have unpushed changes (read inside the transaction, so no
// local write can slip between the check and the apply).
func (d *DB) applyTx(ctx context.Context, fn func(tx *sql.Tx, pending pendingFunc) error) error {
	tx, err := d.raw.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `INSERT INTO hap_sync_applying (x) VALUES (1)`); err != nil {
		return err
	}
	if err := fn(tx, func(tbl string, key []any) (bool, error) {
		pk, err := localKeyText(ctx, tx, key)
		if err != nil {
			return false, err
		}
		var has bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM hap_outbox WHERE tbl = ? AND pk = ?)`, tbl, pk).Scan(&has)
		return has, err
	}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM hap_sync_applying`); err != nil {
		return err
	}
	return tx.Commit()
}

// decodeKey parses a key logged by json_array, keeping integers exact (a
// node-scoped id lives past 2^53, where float64 loses it).
func decodeKey(s string) ([]any, error) {
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var raw []any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	for i, v := range raw {
		if n, ok := v.(json.Number); ok {
			if iv, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
				raw[i] = iv
			} else if fv, err := n.Float64(); err == nil {
				raw[i] = fv
			} else {
				return nil, err
			}
		}
	}
	return raw, nil
}

// canonKey is a key's identity for comparison, whichever SQLite rendered it.
func canonKey(tbl string, key []any) string {
	b, _ := json.Marshal(key)
	return tbl + "\x00" + string(b)
}

func identList(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = ident(c)
	}
	return strings.Join(q, ", ")
}

func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

func whereKey(t *table) string {
	parts := make([]string, len(t.pk))
	for i, p := range t.pk {
		parts[i] = ident(p) + " = ?"
	}
	return strings.Join(parts, " AND ")
}

func deleteSQL(t *table) string {
	return `DELETE FROM ` + ident(t.name) + ` WHERE ` + whereKey(t)
}

func selectByKey(t *table, key []any) libsql.Statement {
	return libsql.Statement{SQL: `SELECT ` + identList(t.shared()) + ` FROM ` + ident(t.name) +
		` WHERE ` + whereKey(t), Args: key}
}

// readRow reads a key's shared columns locally; nil when the row is gone.
func readRow(ctx context.Context, tx *sql.Tx, t *table, key []any) ([]any, error) {
	cols := t.shared()
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	err := tx.QueryRowContext(ctx, `SELECT `+identList(cols)+` FROM `+ident(t.name)+` WHERE `+whereKey(t),
		key...).Scan(ptrs...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", t.name, err)
	}
	return vals, nil
}

// upsertSQL inserts a row by key, or updates only cols of the row already
// there.
func upsertSQL(t *table, cols []string) string {
	var set []string
	for _, c := range cols {
		if !t.isPK(c) {
			set = append(set, ident(c)+" = excluded."+ident(c))
		}
	}
	insert := ` INTO ` + ident(t.name) + ` (` + identList(cols) + `) VALUES (` + placeholders(len(cols)) + `)`
	if len(set) == 0 {
		return `INSERT OR IGNORE` + insert
	}
	pk := make([]string, len(t.pk))
	for i, p := range t.pk {
		pk[i] = ident(p)
	}
	return `INSERT` + insert + ` ON CONFLICT (` + strings.Join(pk, ", ") + `) DO UPDATE SET ` + strings.Join(set, ", ")
}

type conflict struct {
	sql  string
	args []any
	// cols is the UNIQUE constraint the statement enforces (conflictDeletes).
	cols []string
}

// parkStmt moves a row that is about to be replayed OUT of the way of its own
// UNIQUE values: each non-key column of each constraint gets a suffix no real
// value carries. A batch that swaps two rows' values (agent_names trading
// names) then applies in any order, and neither row is deleted — a delete and
// re-insert would reset every column the replaying side does not know. The
// replay that follows writes each row's real values back. false when the table
// has no such constraint (or it is all key columns, which cannot collide
// differently).
func parkStmt(t *table, cols []string, key []any) (conflict, bool) {
	have := map[string]bool{}
	for _, c := range cols {
		have[c] = true
	}
	var set []string
	var args []any
	seen := map[string]bool{}
	suffix := "\x00hap-park:" + canonKey(t.name, key)
	for _, u := range t.uniques {
		for _, c := range u {
			if t.isPK(c) || !have[c] || seen[c] {
				continue
			}
			seen[c] = true
			set = append(set, ident(c)+" = CAST("+ident(c)+" AS TEXT) || ?")
			args = append(args, suffix)
		}
	}
	if len(set) == 0 {
		return conflict{}, false
	}
	return conflict{
		sql:  `UPDATE ` + ident(t.name) + ` SET ` + strings.Join(set, ", ") + ` WHERE ` + whereKey(t),
		args: append(args, key...),
	}, true
}

// park runs parkStmt locally.
func park(ctx context.Context, tx *sql.Tx, t *table, cols []string, key []any) error {
	p, ok := parkStmt(t, cols, key)
	if !ok {
		return nil
	}
	if _, err := tx.ExecContext(ctx, p.sql, p.args...); err != nil {
		return fmt.Errorf("apply %s: %w", t.name, err)
	}
	return nil
}

// conflictDeletes are the statements removing every OTHER row that holds one
// of this row's UNIQUE values once the batch's own rows are parked. The side
// replaying the row cannot hold both, so such a row is stale: it moved or went
// on the other side, and is not in this batch. A
// real DELETE, unlike a REPLACE's implicit one, fires the change-log trigger,
// so every replica learns of it. A NULL never conflicts, and a constraint on
// a column the other side does not have is skipped.
func conflictDeletes(t *table, cols []string, row []any) []conflict {
	val := map[string]any{}
	for i, c := range cols {
		val[c] = row[i]
	}
	var out []conflict
	for _, u := range t.uniques {
		var where []string
		var args []any
		ok := true
		for _, c := range u {
			v, has := val[c]
			if !has || v == nil {
				ok = false
				break
			}
			where = append(where, ident(c)+" = ?")
			args = append(args, v)
		}
		if !ok {
			continue
		}
		var notKey []string
		for _, p := range t.pk {
			notKey = append(notKey, ident(p)+" IS ?")
			args = append(args, val[p])
		}
		out = append(out, conflict{
			sql: `DELETE FROM ` + ident(t.name) + ` WHERE ` + strings.Join(where, " AND ") +
				` AND NOT (` + strings.Join(notKey, " AND ") + `)`,
			args: args,
			cols: u,
		})
	}
	return out
}

// applyRow writes a server row locally the same way a push writes one
// remotely (conflict deletes, then an upsert of the shared columns), so the
// columns only this build has keep their values. It declines (false) when a
// conflicting local row has an unpushed change: that change is pushed next
// and the server settles the conflict.
func applyRow(ctx context.Context, tx *sql.Tx, t *table, cols []string, row []any, pending pendingFunc) (bool, error) {
	if blocked, err := blockedByPending(ctx, tx, t, cols, row, pending); err != nil || blocked {
		return false, err
	}
	for _, c := range conflictDeletes(t, cols, row) {
		if _, err := tx.ExecContext(ctx, c.sql, c.args...); err != nil {
			return false, fmt.Errorf("apply %s: %w", t.name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, upsertSQL(t, cols), row...); err != nil {
		return false, fmt.Errorf("apply %s: %w", t.name, err)
	}
	return true, nil
}

// blockedByPending reports whether a local row with an UNPUSHED change holds
// one of row's UNIQUE values. Such a row is never parked or deleted by an
// apply, so the answer is the same before and after any parking — which is
// what lets preparePulled decide it before parking anything.
func blockedByPending(ctx context.Context, tx *sql.Tx, t *table, cols []string, row []any, pending pendingFunc) (bool, error) {
	for _, c := range conflictDeletes(t, cols, row) {
		sel := strings.Replace(c.sql, `DELETE FROM`, `SELECT `+identList(t.pk)+` FROM`, 1)
		keys, err := queryKeys(ctx, tx, sel, c.args...)
		if err != nil {
			return false, fmt.Errorf("apply %s: %w", t.name, err)
		}
		for _, k := range keys {
			if has, err := pending(t.name, k); err != nil {
				return false, err
			} else if has {
				return true, nil
			}
		}
	}
	return false, nil
}

// pulledRow is one server row an apply is about to write.
type pulledRow struct {
	t    *table
	cols []string
	row  []any
	key  []any
}

// preparePulled parks every row that will really be applied and returns
// them; a row whose UNIQUE value is held by another row with an unpushed
// local change is left out untouched (parking it and then declining would strand the park
// suffix in the replica).
func preparePulled(ctx context.Context, tx *sql.Tx, rows []pulledRow, pending pendingFunc) ([]pulledRow, error) {
	var out []pulledRow
	for _, r := range rows {
		blocked, err := blockedByPending(ctx, tx, r.t, r.cols, r.row, pending)
		if err != nil {
			return nil, err
		}
		if blocked {
			continue
		}
		out = append(out, r)
	}
	for _, r := range out {
		if err := park(ctx, tx, r.t, r.cols, r.key); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// keyOf picks a row's key out of its cols.
func keyOf(t *table, cols []string, row []any) []any {
	key := make([]any, len(t.pk))
	for i, pk := range t.pk {
		for j, c := range cols {
			if c == pk {
				key[i] = row[j]
			}
		}
	}
	return key
}

// localKeys lists every local row's key.
func localKeys(ctx context.Context, tx *sql.Tx, t *table) ([][]any, error) {
	return queryKeys(ctx, tx, `SELECT `+identList(t.pk)+` FROM `+ident(t.name))
}

func queryKeys(ctx context.Context, tx *sql.Tx, q string, args ...any) ([][]any, error) {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out [][]any
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		out = append(out, vals)
	}
	return out, rows.Err()
}

// seededKey is the hap_sync_state key recording that a table was seeded.
func seededKey(table string) string { return "seeded:" + table }

// unseededTables lists the replicated tables the server has that this replica
// was never seeded with.
func (d *DB) unseededTables(ctx context.Context, tables map[string]*table) ([]string, error) {
	var out []string
	for _, t := range sortedTables(tables) {
		if len(t.remote) == 0 {
			continue
		}
		_, ok, err := d.state(ctx, d.raw, seededKey(t.name))
		if err != nil {
			return nil, err
		}
		if !ok {
			out = append(out, t.name)
		}
	}
	return out, nil
}

// heldTables are the replicated tables the server does not have yet.
func heldTables(tables map[string]*table) []string {
	var out []string
	for _, t := range sortedTables(tables) {
		if len(t.remote) == 0 {
			out = append(out, t.name)
		}
	}
	return out
}
