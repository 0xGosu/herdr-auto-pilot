// Package store implements StorePort on embedded SQLite (WAL mode,
// busy_timeout, transactional writes). Write ownership is partitioned per
// the solution's Concurrency & Durability Model: the daemon exclusively
// writes hot-path rows (signatures, agent_rate, error_retries, decisions,
// its audit rows, signature_embeddings); front-ends write
// corrections/kill_events; the mcp process writes llm_decisions only. One
// maintenance exception: `hap signatures reembed` rewrites
// signature_embeddings from the CLI process when no daemon is running
// (verified via the daemon lock).
package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	_ "modernc.org/sqlite"

	"github.com/0xGosu/herdr-auto-pilot/internal/ports"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/sqlbridge"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
)

// walSizeLimit caps the write-ahead log after each checkpoint. SQLite's default
// (-1) never shrinks the WAL, so it stays at whatever peak any one transaction
// reached for the life of the file.
const walSizeLimit = 64 << 20 // 64 MiB

// Engine names the database engine behind a Store.
type Engine string

const (
	// EngineSQLite is the default: one local file, every hap process opens it.
	EngineSQLite Engine = "sqlite"
	// EngineTurso is the opt-in central database: a Turso sync database the
	// daemon alone opens and syncs, which every other process reaches through
	// the daemon. It changes two things in here — ids are allocated (never
	// AUTOINCREMENT, whose values collide across machines) and the schema is
	// created without AUTOINCREMENT — and nothing else: every statement is the
	// same, node-scoped, on both engines.
	EngineTurso Engine = "turso"
	// EngineLibSQL is the opt-in central database on a libsql server (Turso
	// Cloud, a self-hosted sqld, any Hrana provider). The daemon's store is a
	// LOCAL REPLICA it alone opens, synced with the server by logical row
	// replay (internal/store/libsqlreplica); the same engine names a handle
	// straight onto the server over Hrana (internal/store/libsql), which the
	// replica's schema preparation and `hap migrate` use. SHARED in the same
	// two ways as turso, which is what makes a replayed INSERT collision-free.
	EngineLibSQL Engine = "libsql"
)

// Shared reports whether the engine is one several machines write into —
// turso or libsql. Both allocate ids (never AUTOINCREMENT) and create the
// schema without AUTOINCREMENT, so one remote database can be served by either
// engine and a `hap migrate` round trip holds across them.
func (e Engine) Shared() bool { return e == EngineTurso || e == EngineLibSQL }

// Store is the implementation of ports.StorePort over a SQLite-shaped
// database — the embedded SQLite file or a Turso sync database.
//
// Every row a node owns carries its node id (self), and every OPERATIONAL
// statement — anything that leads to acting on a pane, claiming work, rate
// limiting, reclaiming at startup, picking a pending LLM request — is scoped
// to it. Under one machine that scope is the whole database; under a shared
// one it is what keeps two machines' identical pane ids apart. Fleet reads
// (the operator listings) span nodes and return each row's node id.
type Store struct {
	db           *sql.DB
	agentLockDir string
	// self is this installation's node id (LoadNodeID). Never empty.
	self string
	// engine decides only how ids are minted and how the schema is created.
	engine Engine
	// ids allocates INTEGER PRIMARY KEYs; nil leaves that to the database.
	ids IDAllocator
	// onWrite is called after every committed write (nil-safe). The daemon's
	// sync loop uses it to debounce a push.
	onWrite func()
	// path is the sqlite file, when the store was opened from one; Revision
	// stats it. Empty for a handle passed to OpenDB.
	path string
	// actorColumn latches once audit_log.actor is known to exist (see
	// auditActorColumn). Only a POSITIVE answer is cached.
	actorColumn atomic.Bool
}

// Options configures OpenDB.
type Options struct {
	// NodeID is this installation's node id. Required.
	NodeID string
	// Engine defaults to EngineSQLite.
	Engine Engine
	// IDs allocates INTEGER PRIMARY KEYs. Required under EngineTurso (rows
	// from different machines must never share an id); leave nil under
	// EngineSQLite to keep AUTOINCREMENT.
	IDs IDAllocator
	// Migrate runs the schema migration on open. Every process does under
	// sqlite; under turso only the daemon may (the front ends hold a proxy).
	Migrate bool
	// OnWrite is called after every committed write.
	OnWrite func()
	// AgentLockDir holds the per-agent automation flocks (see
	// WithAgentAutomation). Defaults to a sibling of the state dir the node id
	// lives in when empty; callers under turso pass the state dir's.
	AgentLockDir string
}

// NodeID returns this store's node id.
func (s *Store) NodeID() string { return s.self }

// Engine returns the engine this store runs on.
func (s *Store) Engine() Engine { return s.engine }

// Open opens (creating if needed) the database at path with WAL mode and a
// busy timeout, and applies migrations.
// escapeSQLiteURIPath percent-encodes the three characters that mean something
// to SQLite's URI filename parser.
//
// The DSN is built as "file:<path>?<pragmas>", so a path containing '?' or '#'
// is silently TRUNCATED there and a different database is opened — with no
// error, and with every caller under that path sharing one file. A '%' has to
// be escaped first, or escaping the other two would corrupt a literal one.
//
// Not hypothetical: Go's t.TempDir() derives its directory from the test name,
// and a subtest whose name repeats gets a "#01" suffix — so every such test
// opened one shared database in /tmp, persisting across runs, which is how a
// newly added column read as "no such column" in a supposedly fresh store.
func escapeSQLiteURIPath(path string) string {
	path = strings.ReplaceAll(path, "%", "%25")
	path = strings.ReplaceAll(path, "?", "%3f")
	return strings.ReplaceAll(path, "#", "%23")
}

// sqliteDSN builds the modernc DSN for a database file: WAL, busy timeout,
// the WAL size cap and an IMMEDIATE transaction lock. Shared with the test
// doubles so both open the same way.
func sqliteDSN(path string) string {
	return "file:" + escapeSQLiteURIPath(path) + "?" + url.Values{
		// Every transaction this package opens WRITES, so each one takes the
		// write lock at BEGIN rather than upgrading to it later.
		//
		// The default (deferred) starts a transaction as a reader and asks for
		// the write lock at the first write. If any other connection committed
		// in between, the reader's snapshot is stale and SQLite answers
		// SQLITE_BUSY_SNAPSHOT (517) — which busy_timeout deliberately does
		// NOT retry, because waiting cannot make an outdated snapshot current.
		// So the transaction fails outright, and callers that treat a store
		// error as "log it and carry on" silently lose the write. Verified as
		// `reconcile: terminal-id sync failed agent=pA error="database is
		// locked (517)"`, which left an agent's FirstSeen unreset after its
		// pane was recycled.
		//
		// Taking the lock up front turns that hard failure into a bounded wait
		// under busy_timeout. It costs no concurrency: WAL admits exactly one
		// writer at a time either way, so this only moves WHERE the wait
		// happens. The hazard is as old as the mixed read-then-write
		// transactions here; what made it routine was the roster publisher
		// writing on the daemon's own cadence, which is why the publish has
		// also moved off the select loop.
		//
		// Deliberately NOT covered by a test: every version that reproduced
		// the 517 did so by saturating the write lock, which then times the
		// other writer out at busy_timeout under BOTH modes — so the test
		// passed either way and would have been a guard proving nothing. This
		// stands on the observed failure above.
		"_txlock": []string{"immediate"},
		"_pragma": []string{
			"busy_timeout(5000)",
			"journal_mode(WAL)",
			"synchronous(NORMAL)",
			"foreign_keys(ON)",
			// Truncate the WAL back to this after a checkpoint instead of
			// leaving it at its high-water mark forever (the default, -1, is
			// unbounded). A live state directory carried a 4 MiB WAL beside an
			// 8 MiB database; PruneAuditExcerpts rewrites hundreds of rows in
			// one transaction and would push that mark higher still.
			"journal_size_limit(" + strconv.Itoa(walSizeLimit) + ")",
		},
	}.Encode()
}

// SQLiteDSN is sqliteDSN for another package that opens a SQLite file the way
// this one does — the libsql engine's local replica.
func SQLiteDSN(path string) string { return sqliteDSN(path) }

// Open opens (creating if needed) the SQLite database at path with WAL mode
// and a busy timeout, resolves the node id from the file beside it, and applies
// migrations. This is the sqlite engine; every hap process may call it.
func Open(path string) (*Store, error) {
	dir := filepath.Dir(path)
	nodeID, err := LoadNodeID(dir)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// WAL admits ONE writer plus many concurrent readers, so the pool is sized
	// for the readers; the writers serialize on SQLite's own lock either way.
	//
	// It used to be 2, which meant one writer and ONE reader for the whole
	// process — every other reader queued behind them in database/sql, a
	// bottleneck WAL does not require and SQLite never asked for. The daemon
	// runs its select loop, the session-name sync, the action drain and the
	// roster publisher against this pool at once; at 2 they took each other's
	// turns, and a read waiting on an unrelated write is how a 3-second
	// deadline is missed by a goroutine doing almost nothing.
	//
	// The old comment justified the cap as avoiding "needless SQLITE_BUSY",
	// which the _txlock in sqliteDSN now handles properly: a writer waits at
	// BEGIN under busy_timeout instead of failing mid-transaction, so extra
	// connections cost queueing rather than errors.
	db.SetMaxOpenConns(sqlitePoolSize)
	st, err := OpenDB(db, Options{
		NodeID:       nodeID,
		Engine:       EngineSQLite,
		Migrate:      true,
		AgentLockDir: filepath.Join(dir, "agent-automation-locks"),
	})
	if err != nil {
		return nil, err
	}
	st.path = path
	return st, nil
}

// sqlitePoolSize is the modernc connection pool for every sqlite-engine open
// (see Open for why it is sized for readers).
const sqlitePoolSize = 8

// OpenAs opens the SQLite database at path AS the given node, without
// migrating — the way a second machine sharing a store sees the same rows.
// It is what the importer and the multi-node tests use; production processes
// open with Open, whose node id comes from the file beside the database.
func OpenAs(path, nodeID string) (*Store, error) {
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	db.SetMaxOpenConns(sqlitePoolSize)
	st, err := OpenDB(db, Options{
		NodeID:       nodeID,
		Engine:       EngineSQLite,
		AgentLockDir: filepath.Join(filepath.Dir(path), "agent-automation-locks-"+nodeID),
	})
	if err != nil {
		return nil, err
	}
	st.path = path
	return st, nil
}

// OpenDB wraps an already-open database handle. It is how the turso engine is
// wired — the daemon passes the sync database's handle, the front ends a proxy
// to the daemon — and how the sqlite engine's Open finishes. Closing the Store
// closes db.
func OpenDB(db *sql.DB, opts Options) (*Store, error) {
	if !ValidNodeID(opts.NodeID) {
		db.Close()
		return nil, fmt.Errorf("open store: node id %q is malformed", opts.NodeID)
	}
	engine := opts.Engine
	if engine == "" {
		engine = EngineSQLite
	}
	if engine.Shared() && opts.IDs == nil {
		db.Close()
		return nil, errors.New("open store: a shared engine needs an id allocator — " +
			"AUTOINCREMENT ids collide across machines")
	}
	lockDir := opts.AgentLockDir
	if lockDir == "" {
		lockDir = filepath.Join(os.TempDir(), "hap-agent-automation-locks-"+opts.NodeID)
	}
	s := &Store{db: db, agentLockDir: lockDir, self: opts.NodeID, engine: engine,
		ids: opts.IDs, onWrite: opts.OnWrite}
	if opts.Migrate {
		if err := s.migrate(nil); err != nil {
			db.Close()
			return nil, err
		}
		s.actorColumn.Store(true)
	}
	return s, nil
}

// Migrate applies the schema migration now. OpenDB runs it when Options.Migrate
// is set; the turso daemon runs it here instead, AFTER its first pull and only
// when it holds the schema lead (see turso.PrepareSharedSchema).
func (s *Store) Migrate() error { return s.MigrateWith(nil) }

// MigrateWith is Migrate with a hook called BEFORE every step that issues DDL
// or rewrites rows. Under a shared database the hook re-proves that this node
// still holds the schema lease (turso.PrepareSharedSchema): each step is a
// bounded transaction, so ownership is checked between them and a migration
// whose lease lapsed stops before its next DDL rather than racing another node.
func (s *Store) MigrateWith(between func() error) error {
	if err := s.migrate(between); err != nil {
		return err
	}
	s.actorColumn.Store(true)
	return nil
}

// Ping reports whether the database answers — for a proxied store, whether the
// daemon serving it is reachable.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// SetPoolSize caps how many connections this handle may hold at once — for a
// proxied handle, how many daemon sessions. A front end that issues its reads
// concurrently (the TUI's refresh) gains nothing from a fan-out wider than
// its pool.
func (s *Store) SetPoolSize(n int) {
	s.db.SetMaxOpenConns(n)
	s.db.SetMaxIdleConns(n)
}

// ErrNoRevision: this store cannot report a change token (see Revision).
var ErrNoRevision = errors.New("store: no revision for this handle")

// Revision returns an opaque token that changes whenever a read of this store
// could return something different, so a front end can skip re-reading data
// that has not moved. Under turso it is the daemon's executor counter
// (sqlbridge.Executor.Revision) — over the socket for a front end, in-process
// for the daemon. Under sqlite it is the database file's and its WAL's size
// and modification time: every committing process appends to the WAL, and a
// checkpoint rewrites the file. Reads touch neither (only -shm). ErrNoRevision
// when neither applies; callers then re-read as they always did.
func (s *Store) Revision(ctx context.Context) (string, error) {
	rev, err := sqlbridge.Revision(ctx, s.db)
	if !errors.Is(err, sqlbridge.ErrNoRevision) {
		return rev, err
	}
	if s.path == "" {
		return "", ErrNoRevision
	}
	var b strings.Builder
	for _, p := range []string{s.path, s.path + "-wal"} {
		fi, err := os.Stat(p)
		switch {
		case errors.Is(err, os.ErrNotExist):
			b.WriteString("-;")
		case err != nil:
			return "", err
		default:
			fmt.Fprintf(&b, "%d:%d;", fi.ModTime().UnixNano(), fi.Size())
		}
	}
	return b.String(), nil
}

// noteWrite reports a committed write to the sync hook.
func (s *Store) noteWrite() {
	if s.onWrite != nil {
		s.onWrite()
	}
}

// Close closes the underlying database.
func (s *Store) Close() error { return s.db.Close() }

// tx runs fn inside a transaction, honoring busy_timeout.
func (s *Store) tx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.noteWrite()
	return nil
}

func unix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromUnix(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return time.UnixMilli(ms)
}

// --- Daemon-exclusive writes ---

// UpsertSignature stores per-signature learning state (daemon-owned).
//
// decay_anchor_at is the one column an update may DECLINE to write: a zero
// DecayAnchor is "unknown" (domain.SignatureState), never an instruction to
// forget the anchor the row already has. Without the CASE, any caller that
// built its state from scratch rather than from GetSignature would blank the
// column, and the daemon's next sweep would then stamp it with the current time
// (StampDecayAnchors) — renewing the rule's confidence with no operator having
// vouched for it. The only way to move an anchor is to pass a real one, which
// is domain.RestartDecay's job.
//
// zero_since_at has no such guard, because there zero is a real value ("not at
// zero") that RestartDecay must be able to write. Every caller upserts a state
// it read with GetSignature, so the column round-trips; a caller racing the
// sweep can at worst clear a stamp the sweep puts back on its next pass, which
// only ever DELAYS a removal.
func (s *Store) UpsertSignature(ctx context.Context, sig domain.SignatureState) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO signatures (signature, situation_type, agent_type, mode,
				consecutive_confirmations, cached_confidence, decision_floor_id, guard_state, updated_at,
				decay_anchor_at, zero_since_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(signature) DO UPDATE SET
				agent_type=excluded.agent_type,
				mode=excluded.mode,
				consecutive_confirmations=excluded.consecutive_confirmations,
				cached_confidence=excluded.cached_confidence,
				decision_floor_id=excluded.decision_floor_id,
				guard_state=excluded.guard_state,
				updated_at=excluded.updated_at,
				decay_anchor_at=CASE WHEN excluded.decay_anchor_at != 0
					THEN excluded.decay_anchor_at ELSE signatures.decay_anchor_at END,
				zero_since_at=excluded.zero_since_at`,
			sig.Signature, string(sig.SituationType), sig.AgentType, string(sig.Mode),
			sig.ConsecutiveConfirmations, sig.CachedConfidence, sig.DecisionFloorID, sig.GuardState, unix(sig.UpdatedAt),
			unix(sig.DecayAnchor), unix(sig.ZeroSince))
		return err
	})
}

// EnsureSignature creates a fresh signatures state row when none exists, as a
// single atomic INSERT OR IGNORE — an existing row's mode, streak, floor, and
// confidence are never touched. The daemon calls it after recording an LLM
// decision so the learned rule is CLI-addressable (#175); a read-then-upsert
// here would race the correction/reset writers and could clobber their state
// with a fresh shadow row. Learning-state fields are forced to their fresh
// zero values: only identity fields (signature, types, mode, timestamp) come
// from the caller.
//
// The row's decay clock starts at its creation (decay_anchor_at = updated_at):
// a rule nobody has vouched for yet ages from the moment it was learned.
func (s *Store) EnsureSignature(ctx context.Context, sig domain.SignatureState) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT OR IGNORE INTO signatures (signature, situation_type, agent_type,
			mode, consecutive_confirmations, cached_confidence, decision_floor_id,
			guard_state, updated_at, decay_anchor_at)
		VALUES (?, ?, ?, ?, 0, 0, 0, '', ?, ?)`,
		sig.Signature, string(sig.SituationType), sig.AgentType, string(sig.Mode), unix(sig.UpdatedAt),
		unix(sig.UpdatedAt))
	if err == nil {
		s.noteWrite()
	}
	return err
}

// RecordDecision appends a decision record (daemon-owned).
func (s *Store) RecordDecision(ctx context.Context, d domain.DecisionRecord) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
				INSERT INTO decisions (id, node_id, signature, situation_type, agent_type, chosen_action,
					source, confidence_at_decision, is_correction, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			s.nextID(), s.self, d.Signature, string(d.SituationType), d.AgentType, d.ChosenAction,
			string(d.Source), d.Confidence, boolInt(d.IsCorrection), unix(d.CreatedAt))
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// AppendAudit appends an audit record (append-only, FR-020).
func (s *Store) AppendAudit(ctx context.Context, a domain.AuditRecord) (int64, error) {
	withActor := s.auditActorColumn(ctx)
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		args := []any{s.nextID(), s.self, a.DecisionID, a.AgentID, a.AgentType, a.Signature, a.Trigger, string(a.SituationType),
			a.Action, a.Input, a.Confidence, llmConfArg(a.LLMConfidence), a.Rationale, a.LLMOutput,
			a.CorrectsAuditID, a.Status, a.Suggestion, a.PaneExcerpt,
			string(a.MatchMethod), a.MatchScore, a.EmbedError,
			a.SigRaw, a.SigSalient, string(a.SigVerdict), a.SigSalientChars,
			a.LLMSessionID, a.WhileFSPModeOn}
		var res sql.Result
		var err error
		if withActor {
			res, err = tx.ExecContext(ctx, `
			INSERT INTO audit_log (id, node_id, decision_id, agent_id, agent_type, signature, trigger, situation_type,
					action_or_escalation, input, confidence, llm_confidence, rationale, llm_output,
					corrects_audit_id, status, suggestion, pane_excerpt, match_method, match_score, embed_error,
					sig_raw, sig_salient, sig_verdict, sig_salient_chars, llm_session_id,
					while_fsp_mode_on, actor, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				append(args, a.Actor, unix(a.CreatedAt))...)
		} else {
			// A schema before audit_log.actor (auditActorColumn): the row is
			// written unattributed rather than failing.
			res, err = tx.ExecContext(ctx, `
			INSERT INTO audit_log (id, node_id, decision_id, agent_id, agent_type, signature, trigger, situation_type,
					action_or_escalation, input, confidence, llm_confidence, rationale, llm_output,
					corrects_audit_id, status, suggestion, pane_excerpt, match_method, match_score, embed_error,
					sig_raw, sig_salient, sig_verdict, sig_salient_chars, llm_session_id,
					while_fsp_mode_on, created_at)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				append(args, unix(a.CreatedAt))...)
		}
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// UpdateAuditStatus updates an audit row's status (e.g. escalated → resolved),
// clearing its actor: a status nobody is named for is not attributable.
func (s *Store) UpdateAuditStatus(ctx context.Context, auditID int64, status string) error {
	return s.UpdateAuditStatusBy(ctx, auditID, status, "")
}

// UpdateAuditStatusBy is UpdateAuditStatus naming who set the status
// (ports.AuditActorWriter). The actor moves WITH the status, so a row returned
// to "escalated" never keeps the name of whoever settled it before. Every *By
// writer settles unattributed on a schema before the column
// (auditActorColumn) rather than failing.
func (s *Store) UpdateAuditStatusBy(ctx context.Context, auditID int64, status, actor string) error {
	withActor := s.auditActorColumn(ctx)
	return s.tx(ctx, func(tx *sql.Tx) error {
		if !withActor {
			_, err := tx.ExecContext(ctx,
				`UPDATE audit_log SET status = ? WHERE id = ?`, status, auditID)
			return err
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE audit_log SET status = ?, actor = ? WHERE id = ?`, status, actor, auditID)
		return err
	})
}

// EscalateAudit flips an audit row to escalated and records WHY, plus the
// suggestion the operator can confirm. A row demoted from "auto" still carries
// the rule's own rationale and (because the autonomous path had nothing to
// suggest) an empty suggestion, so flipping the status alone puts an entry in
// the operator's queue that neither explains itself nor can be confirmed.
func (s *Store) EscalateAudit(ctx context.Context, auditID int64, rationale, suggestion string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE audit_log SET status = 'escalated', rationale = ?, suggestion = ? WHERE id = ?`,
			rationale, suggestion, auditID)
		return err
	})
}

// UpdateAgentRate stores the per-agent runaway counters (daemon-owned).
func (s *Store) UpdateAgentRate(ctx context.Context, r domain.AgentRate) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO agent_rate (node_id, agent_id, consecutive_auto, window_start, count_in_window, paused)
				VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(node_id, agent_id) DO UPDATE SET
				consecutive_auto=excluded.consecutive_auto,
				window_start=excluded.window_start,
				count_in_window=excluded.count_in_window,
				paused=excluded.paused`,
			s.self, r.AgentID, r.ConsecutiveAuto, unix(r.WindowStart), r.CountInWindow, boolInt(r.Paused))
		return err
	})
}

// UpsertErrorRetry stores the per-error-signature retry counter (daemon-owned).
func (s *Store) UpsertErrorRetry(ctx context.Context, e domain.ErrorRetry) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO error_retries (node_id, error_signature, agent_id, retry_count, updated_at)
				VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(node_id, error_signature) DO UPDATE SET
				agent_id=excluded.agent_id,
				retry_count=excluded.retry_count,
				updated_at=excluded.updated_at`,
			s.self, e.ErrorSignature, e.AgentID, e.RetryCount, unix(e.UpdatedAt))
		return err
	})
}

// ResetErrorRetry clears the retry counter after resolution/correction.
func (s *Store) ResetErrorRetry(ctx context.Context, errorSignature string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`DELETE FROM error_retries WHERE node_id = ? AND error_signature = ?`, s.self, errorSignature)
		return err
	})
}

// MarkCorrectionProcessed marks a correction consumed by the daemon.
func (s *Store) MarkCorrectionProcessed(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE corrections SET processed = 1 WHERE id = ?`, id)
		return err
	})
}

// MarkCorrectionSent flags a recorded correction as delivered to the agent
// (front-ends record it first, then flip this once the send succeeds), so the
// daemon arms the post-action unblock self-check only for delivered corrections.
func (s *Store) MarkCorrectionSent(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE corrections SET sent = 1 WHERE id = ?`, id)
		return err
	})
}

// StageLLMRequest stores the context for one LLM consultation (daemon-owned).
func (s *Store) StageLLMRequest(ctx context.Context, r domain.LLMRequest) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO llm_requests (id, node_id, request_id, signature, situation_type, agent_type, agent_id, context_json, status, created_at, session_id)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			s.nextID(), s.self, r.RequestID, r.Signature, string(r.SituationType), r.AgentType,
			r.AgentID, r.ContextJSON, orDefault(r.Status, "pending"), unix(r.CreatedAt),
			r.SessionID)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// UpdateLLMRequestStatus transitions a staged request (pending → done/expired).
func (s *Store) UpdateLLMRequestStatus(ctx context.Context, requestID, status string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE llm_requests SET status = ? WHERE request_id = ?`, status, requestID)
		return err
	})
}

// UpdateLLMRequestContext fills in the context_json of an already-staged
// request. It lets a caller stage the pending row synchronously (to hold the
// in-flight guard) and populate the context — which needs off-loop pane reads —
// afterwards, before the MCP get_context tool reads it.
func (s *Store) UpdateLLMRequestContext(ctx context.Context, requestID, contextJSON string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE llm_requests SET context_json = ? WHERE request_id = ?`, contextJSON, requestID)
		return err
	})
}

// HasPendingLLMConsult reports whether a consult is still in flight for an
// agent — a staged llm_requests row that has not yet resolved to done/expired.
// It is the durable "is the LLM still running?" guard for retry: consultLLM
// stages the row as pending, handleLLMOutcome marks it done, and
// expireStaleLLMWork expires abandoned ones after 2×timeout.
func (s *Store) HasPendingLLMConsult(ctx context.Context, agentID string) (bool, error) {
	return s.HasPendingLLMConsultOn(ctx, s.self, agentID)
}

// HasPendingLLMConsultOn is HasPendingLLMConsult for an agent on any node — the
// unified view's "retry LLM" gate reads it for an escalation another machine
// owns. Fleet-scoped by argument, never implicitly.
func (s *Store) HasPendingLLMConsultOn(ctx context.Context, nodeID, agentID string) (bool, error) {
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT count(*) FROM llm_requests WHERE node_id = ? AND agent_id = ? AND status = 'pending'`,
		nodeID, agentID).Scan(&count)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// ExpireStalePendingLLMRequests marks pending consult requests older than
// cutoff expired. handleLLMOutcome normally resolves a request to "done", but
// a consult whose outcome was never delivered (daemon restart/upgrade,
// cancelled context) would otherwise leave a "pending" row forever — and that
// row is the retry guard, so it must be reclaimed. Returns the number expired.
func (s *Store) ExpireStalePendingLLMRequests(ctx context.Context, cutoff time.Time) (int64, error) {
	var n int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE llm_requests SET status = 'expired' WHERE node_id = ? AND status = 'pending' AND created_at < ?`,
			s.self, unix(cutoff))
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

// UpdateLLMDecisionStatus transitions a staged decision (pending → accepted/rejected/expired).
func (s *Store) UpdateLLMDecisionStatus(ctx context.Context, id int64, status string) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE llm_decisions SET status = ? WHERE id = ?`, status, id)
		return err
	})
}

// --- Front-end writes (operator-owned) ---

// InsertCorrection appends a front-end-written correction record.
func (s *Store) InsertCorrection(ctx context.Context, c domain.CorrectionRecord) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		nodeID, err := s.auditNodeTx(ctx, tx, c.AuditID)
		if err != nil {
			return err
		}
		id, err = s.insertCorrectionTx(ctx, tx, nodeID, c)
		return err
	})
	return id, err
}

// auditNodeTx returns the node that owns an audit row — the node whose daemon
// must act on anything filed against it (a correction to deliver, an LLM
// retry). A row that does not exist yields this node, so a caller writing
// bookkeeping for a vanished audit id still files it somewhere it can be seen.
func (s *Store) auditNodeTx(ctx context.Context, tx *sql.Tx, auditID int64) (string, error) {
	var nodeID string
	err := tx.QueryRowContext(ctx, `SELECT node_id FROM audit_log WHERE id = ?`, auditID).Scan(&nodeID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && nodeID == "") {
		return s.self, nil
	}
	return nodeID, err
}

// insertCorrectionTx is the insert itself, factored out so InsertCorrectionWithDelivery
// can write a correction and its delivery request in ONE transaction. nodeID is
// the AUDIT row's node: the correction is drained by the daemon that owns the
// escalation, wherever the operator typed it.
func (s *Store) insertCorrectionTx(ctx context.Context, tx *sql.Tx, nodeID string, c domain.CorrectionRecord) (int64, error) {
	sent := 0
	if c.Sent {
		sent = 1
	}
	res, err := tx.ExecContext(ctx, `
		INSERT INTO corrections (id, node_id, audit_id, corrected_action, author, processed, sent, created_at)
		VALUES (?, ?, ?, ?, ?, 0, ?, ?)`,
		s.nextID(), nodeID, c.AuditID, c.CorrectedAction, orDefault(c.Author, "operator"), sent, unix(c.CreatedAt))
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// InsertLLMRetry queues a front-end request to re-invoke the LLM on an
// escalation; the daemon drains it on the next reload nudge.
func (s *Store) InsertLLMRetry(ctx context.Context, auditID int64, now time.Time) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		nodeID, err := s.auditNodeTx(ctx, tx, auditID)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO llm_retries (id, node_id, audit_id, processed, created_at)
			VALUES (?, ?, ?, 0, ?)`, s.nextID(), nodeID, auditID, unix(now))
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// InsertKillEvent appends a pause/kill/resume toggle, or a full self-prompting
// toggle under domain.KillScopeFSP (append-only, FR-017).
func (s *Store) InsertKillEvent(ctx context.Context, e domain.KillEvent) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO kill_events (id, node_id, state, scope, author, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			s.nextID(), orDefault(e.NodeID, s.self), e.State, orDefault(e.Scope, domain.KillScopeGlobal),
			orDefault(e.Author, "operator"), unix(e.CreatedAt))
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// ClearLearnedData resets learned history and audit data (DR-004).
//
// This node's operational rows (its audit log, corrections, rate and retry
// counters, LLM queues) are cleared by node; the learned KNOWLEDGE tables —
// signatures, decisions, embeddings, snapshots — are content-keyed and shared,
// so they are cleared outright. Under one machine the two are the same
// database; under a shared one the knowledge wipe reaches every node, which is
// what "forget what was learned" means, and the callers say so.
func (s *Store) ClearLearnedData(ctx context.Context) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"audit_log", "corrections",
			"agent_rate", "error_retries", "llm_requests", "llm_decisions", "llm_retries"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE node_id = ?", s.self); err != nil {
				return err
			}
		}
		for _, table := range []string{"signatures", "decisions", "signature_embeddings", "signature_snapshots"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table); err != nil {
				return err
			}
		}
		if !s.engine.Shared() {
			return nil
		}
		// A shared store with no history for this node and no record of an
		// import looks exactly like a machine that has just joined, and the
		// next start would bring the erased rows back from the local file.
		_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO legacy_imports (node_id, legacy_path, imported_at)
			VALUES (?, '(cleared)', ?)`, s.self, unix(time.Now()))
		return err
	})
}

// UpsertSignatureEmbedding stores the semantic identity (salient text +
// vector) a signature was minted from (daemon-owned).
func (s *Store) UpsertSignatureEmbedding(ctx context.Context, e domain.SignatureEmbedding) error {
	blob, err := encodeVector(e.Vector)
	if err != nil {
		return err
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO signature_embeddings (signature, situation_type, agent_type,
				model, dims, vector, salient, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(signature) DO UPDATE SET
				model=excluded.model,
				dims=excluded.dims,
				vector=excluded.vector,
				salient=excluded.salient`,
			e.Signature, string(e.SituationType), e.AgentType,
			e.Model, e.Dims, blob, e.Salient, unix(e.CreatedAt))
		return err
	})
}

// ListSignatureEmbeddings returns every stored semantic identity row.
func (s *Store) ListSignatureEmbeddings(ctx context.Context) ([]domain.SignatureEmbedding, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT signature, situation_type, agent_type, model, dims, vector, salient, created_at
		FROM signature_embeddings ORDER BY created_at, signature`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.SignatureEmbedding
	for rows.Next() {
		var e domain.SignatureEmbedding
		var st string
		var blob []byte
		var created int64
		if err := rows.Scan(&e.Signature, &st, &e.AgentType, &e.Model, &e.Dims,
			&blob, &e.Salient, &created); err != nil {
			return nil, err
		}
		e.SituationType = domain.SituationType(st)
		e.CreatedAt = fromUnix(created)
		if e.Vector, err = decodeVector(blob, e.Dims); err != nil {
			// A corrupt vector must not poison the whole load: surface the
			// row without it so it behaves like a BM25-era row.
			e.Vector, e.Dims, e.Model = nil, 0, ""
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SignatureEmbeddingsFingerprint digests every column of every row the
// semantic index is built from, so the daemon can tell a fleet pull that moved
// a rule apart from one that only moved bookkeeping (see
// ports.KnowledgeFingerprinter).
//
// A vector contributes its length and its first 16 bytes (four float32s), not
// its whole body. Reading every vector on every pull was measured at ~40% of
// an idle turso daemon's CPU (1.2MB through the SDK every 5s for 785 rules),
// and the whole body buys nothing the prefix does not: a row is only ever
// re-embedded under a different model or dims — both in the digest — and a
// vector that differs at all, even in float rounding between two machines'
// builds, differs in its leading components.
//
// Each field is length-prefixed so no two different rows can serialize to the
// same bytes, and the order is by signature, the primary key, so the digest
// does not depend on insertion order.
func (s *Store) SignatureEmbeddingsFingerprint(ctx context.Context) (string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT signature, situation_type, agent_type, model, dims,
			substr(vector, 1, 16), length(vector), salient, created_at
		FROM signature_embeddings ORDER BY signature`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	d := newFieldDigest()
	for rows.Next() {
		var sig, st, agent, model, salient string
		var dims, created int64
		var head []byte
		var size sql.NullInt64
		if err := rows.Scan(&sig, &st, &agent, &model, &dims, &head, &size, &salient, &created); err != nil {
			return "", err
		}
		d.str(sig)
		d.str(st)
		d.str(agent)
		d.str(model)
		d.int(dims)
		d.bytes(head)
		if size.Valid {
			d.int(size.Int64)
		} else {
			d.int(-1) // NULL, distinct from an empty blob
		}
		d.str(salient)
		d.int(created)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return d.sum(), nil
}

// RuleStateFingerprint digests the learned STATE the re-rank judge is shown
// about each rule: its mode, decision floor and decay anchor (signatures) and
// the decision history its listed confidence is computed from. The anchor is
// in because a renewal (`hap signatures confirm`) restores an aged score
// without writing a decision row, so nothing else here would see it. With
// SignatureEmbeddingsFingerprint it covers everything the rendered candidate
// listing reads, so the daemon can keep in-flight verdicts across a fleet pull
// that moved none of it (see ports.RuleStateFingerprinter).
//
// Decisions are summarized by count and highest id rather than hashed row by
// row. The table is append-only — a rule's rows leave only with the rule
// itself, which the signatures half sees — and it is never swept, so it is the
// one table here that grows without bound. Count catches a delete or a peer's
// row carrying a lower id; the maximum catches an insert that a delete in the
// same pull would otherwise cancel out.
func (s *Store) RuleStateFingerprint(ctx context.Context) (string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT signature, mode, decision_floor_id, decay_anchor_at FROM signatures ORDER BY signature`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	d := newFieldDigest()
	for rows.Next() {
		var sig, mode string
		var floor, anchor int64
		if err := rows.Scan(&sig, &mode, &floor, &anchor); err != nil {
			return "", err
		}
		d.str(sig)
		d.str(mode)
		d.int(floor)
		d.int(anchor)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	var n, maxID int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(MAX(id), 0) FROM decisions`).Scan(&n, &maxID); err != nil {
		return "", err
	}
	d.int(n)
	d.int(maxID)
	return d.sum(), nil
}

// fieldDigest hashes a sequence of length-prefixed fields, so no two different
// sequences serialize to the same bytes.
type fieldDigest struct {
	h hash.Hash
	n [binary.MaxVarintLen64]byte
}

func newFieldDigest() *fieldDigest { return &fieldDigest{h: sha256.New()} }

func (d *fieldDigest) bytes(b []byte) {
	d.h.Write(d.n[:binary.PutUvarint(d.n[:], uint64(len(b)))])
	d.h.Write(b)
}

func (d *fieldDigest) str(s string) { d.bytes([]byte(s)) }

func (d *fieldDigest) int(v int64) { d.bytes(binary.AppendVarint(nil, v)) }

func (d *fieldDigest) sum() string { return fmt.Sprintf("%x", d.h.Sum(nil)) }

// CountSignatureEmbeddings reports how many semantic identity rows exist.
func (s *Store) CountSignatureEmbeddings(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM signature_embeddings`).Scan(&n)
	return n, err
}

// CountSignaturesByMode reports how many learned rules are in the given mode
// (e.g. domain.ModeAutonomous for graduated rules).
func (s *Store) CountSignaturesByMode(ctx context.Context, mode string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM signatures WHERE mode = ?`, mode).Scan(&n)
	return n, err
}

// CountStaleSignatureEmbeddings counts semantic identity rows whose vector
// was not produced by the given model — including text-only rows (no
// vector) — i.e. rows a re-embed pass would rewrite.
//
// Rows below the embedding floor are NOT stale: being vectorless is their
// intended terminal state, not a failure to retry (see domain.EmbeddableSalient
// — they are excluded from vector search on purpose). Counting them would leave
// `hap status` reporting embedding drift forever, with `hap signatures reembed`
// unable to clear it. minSalientChars <= 0 uses domain.DefaultMinSalientChars.
//
// The predicate MIRRORS domain.EmbeddableSalient and must be kept in step with
// it: a STRUCTURED salient is exempt from the floor at any length (they are
// short by construction), so the prefixes below track
// domain.StructuredSalient's markers. SQLite's length() counts characters on a
// TEXT value, matching the rune-based floor.
//
// GLOB, not LIKE: SQLite's LIKE is case-INSENSITIVE for ASCII, while
// domain.StructuredSalient uses a case-sensitive prefix test. With LIKE, a
// pane-tail salient that happens to start with "ERROR:" (raw screen text — a
// build log line, say) would read as structured here and as unstructured there.
// A short one would then be stripped of its vector by reembed.Reconcile yet
// still counted stale by this query, reinstating the exact permanent-drift bug
// the exclusion exists to prevent. GLOB compares case-sensitively, so the two
// agree.
func (s *Store) CountStaleSignatureEmbeddings(ctx context.Context, model string, minSalientChars int) (int64, error) {
	if minSalientChars <= 0 {
		minSalientChars = domain.DefaultMinSalientChars
	}
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM signature_embeddings
		 WHERE (model <> ? OR vector IS NULL OR dims <= 0)
		   AND (length(salient) >= ?
		        OR salient GLOB 'permission:*'
		        OR salient GLOB 'options:*'
		        OR salient GLOB 'error:*')`, model, minSalientChars).Scan(&n)
	return n, err
}

// encodeVector packs float32s as a little-endian blob (nil for no vector).
func encodeVector(v []float32) ([]byte, error) {
	if len(v) == 0 {
		return nil, nil
	}
	buf := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(buf[4*i:], math.Float32bits(f))
	}
	return buf, nil
}

// decodeVector unpacks a little-endian float32 blob, validating length.
func decodeVector(blob []byte, dims int) ([]float32, error) {
	if len(blob) == 0 {
		return nil, nil
	}
	if dims <= 0 || len(blob) != 4*dims {
		return nil, fmt.Errorf("vector blob length %d does not match dims %d", len(blob), dims)
	}
	v := make([]float32, dims)
	for i := range v {
		v[i] = math.Float32frombits(binary.LittleEndian.Uint32(blob[4*i:]))
	}
	return v, nil
}

// --- mcp writes (staged) ---

// InsertLLMDecision stages an LLM submission (mcp-owned, consumed by daemon).
func (s *Store) InsertLLMDecision(ctx context.Context, d domain.LLMDecision) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		// A pre-delivery task review's whole submission rides on these two
		// columns: the DB row IS the transport between the MCP process and the
		// daemon, so anything the review decided must land here or be lost.
		taskActions := ""
		if len(d.TaskActions) > 0 {
			blob, merr := json.Marshal(d.TaskActions)
			if merr != nil {
				return fmt.Errorf("encoding task_actions: %w", merr)
			}
			taskActions = string(blob)
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO llm_decisions (id, node_id, request_id, signature, situation_type, agent_type,
					action, option_id, rationale, confident_score, captured_output, status, created_at,
					task_actions_json, send_task)
				VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			s.nextID(), s.self, d.RequestID, d.Signature, string(d.SituationType), d.AgentType,
			d.Action, d.OptionID, d.Rationale, d.ConfidentScore, d.CapturedOutput,
			orDefault(d.Status, "pending"), unix(d.CreatedAt),
			taskActions, d.SendTask)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	return id, err
}

// --- Shared reads ---

// GetSignature returns the learning state for a signature, or nil.
func (s *Store) GetSignature(ctx context.Context, signature string) (*domain.SignatureState, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT signature, situation_type, agent_type, mode, consecutive_confirmations,
			cached_confidence, decision_floor_id, guard_state, updated_at, decay_anchor_at, zero_since_at
		FROM signatures WHERE signature = ?`, signature)
	var st domain.SignatureState
	var situationType, mode string
	var updated, anchor, zeroSince int64
	err := row.Scan(&st.Signature, &situationType, &st.AgentType, &mode,
		&st.ConsecutiveConfirmations, &st.CachedConfidence, &st.DecisionFloorID, &st.GuardState, &updated,
		&anchor, &zeroSince)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	st.SituationType = domain.SituationType(situationType)
	st.Mode = domain.Mode(mode)
	st.UpdatedAt = fromUnix(updated)
	st.DecayAnchor = fromUnix(anchor)
	st.ZeroSince = fromUnix(zeroSince)
	return &st, nil
}

// CountDecisionsForSignature returns how many decision rows a signature holds —
// ALL of them, unbounded, unlike DecisionsForSignature's capped window.
//
// The delete prompts quote this. DeleteSignature erases every row with one
// unfiltered DELETE and nothing prunes the table, so a rule's history grows past
// any read window: counting a windowed slice would tell the operator "and its 50
// decision(s)" and then destroy hundreds, understating the loss in the very
// confirmation meant to prevent it.
func (s *Store) CountDecisionsForSignature(ctx context.Context, signature string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM decisions WHERE signature = ?`, signature).Scan(&n); err != nil {
		return 0, err
	}
	return n, nil
}

// decisionCols is the column list every decision read selects, in scanDecision's
// scan order. Shared so the single and batched forms cannot drift apart.
const decisionCols = `id, node_id, signature, situation_type, agent_type, chosen_action, source,
	confidence_at_decision, is_correction, created_at`

// scanDecision reads one decisions row selected as decisionCols.
func scanDecision(rows *sql.Rows) (domain.DecisionRecord, error) {
	var d domain.DecisionRecord
	var situationType, source string
	var isCorrection int
	var created int64
	if err := rows.Scan(&d.ID, &d.NodeID, &d.Signature, &situationType, &d.AgentType,
		&d.ChosenAction, &source, &d.Confidence, &isCorrection, &created); err != nil {
		return d, err
	}
	d.SituationType = domain.SituationType(situationType)
	d.Source = domain.Source(source)
	d.IsCorrection = isCorrection != 0
	d.CreatedAt = fromUnix(created)
	return d, nil
}

// DecisionsForSignature returns decision history newest first.
func (s *Store) DecisionsForSignature(ctx context.Context, signature string, limit int) ([]domain.DecisionRecord, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+decisionCols+`
		FROM decisions WHERE signature = ? ORDER BY id DESC LIMIT ?`, signature, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.DecisionRecord
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// sqlChunk bounds how many signatures go into one IN (...) list. SQLite's
// parameter ceiling is far higher; a fixed chunk just keeps the statement (and
// the prepared-plan cache) a predictable size however many rules accumulate.
// A var, not a const, so tests can lower it and actually cross a chunk boundary
// — the multi-chunk merge is the only behavior that differs from one query.
var sqlChunk = 400

// inPlaceholders renders "?,?,?" for n bound values.
func inPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// uniqueSignatures drops duplicates, preserving first-seen order. Required
// before chunking: IN (...) dedupes WITHIN a chunk, but a signature repeated
// across two chunks would run two queries whose rows collectDecisions APPENDS,
// returning the same history twice and double-counting every decision in the
// confidence the caller computes from it.
func uniqueSignatures(signatures []string) []string {
	seen := make(map[string]bool, len(signatures))
	out := make([]string, 0, len(signatures))
	for _, sig := range signatures {
		if seen[sig] {
			continue
		}
		seen[sig] = true
		out = append(out, sig)
	}
	return out
}

// DecisionsForSignatures returns the newest limitPerSignature decisions for EACH
// of the given signatures, keyed by signature and newest first within each — the
// bulk form of DecisionsForSignature.
//
// The Rules list enriches every rule with its history on a 2s TUI refresh, so
// the per-signature form made that O(signatures) round trips: at ~200 learned
// rules it was ~400 queries every 2 seconds while nothing was happening.
//
// signatures is REQUIRED, not a convenience. Ranking the whole table instead
// would make the window function's cost grow with total history — and nothing
// prunes decisions (see CountDecisionsForSignature) — whereas the per-signature
// form it replaces was bounded at limitPerSignature rows per LISTED rule. It
// also confines the work to the rules a filtered listing actually asked for.
// An empty slice yields an empty map without touching the database.
func (s *Store) DecisionsForSignatures(ctx context.Context, signatures []string, limitPerSignature int) (map[string][]domain.DecisionRecord, error) {
	if limitPerSignature <= 0 {
		limitPerSignature = 50
	}
	out := map[string][]domain.DecisionRecord{}
	for chunk := range slices.Chunk(uniqueSignatures(signatures), sqlChunk) {
		args := make([]any, 0, len(chunk)+1)
		for _, sig := range chunk {
			args = append(args, sig)
		}
		args = append(args, limitPerSignature)
		// _rn, not rn: the alias sits beside d.* in the subquery's output, so a
		// column literally named rn on decisions would shadow it and the outer
		// predicate would silently filter on the table's column instead.
		rows, err := s.db.QueryContext(ctx, `
			SELECT `+decisionCols+` FROM (
				SELECT d.*, ROW_NUMBER() OVER (PARTITION BY signature ORDER BY id DESC) AS _rn
				FROM decisions d WHERE signature IN (`+inPlaceholders(len(chunk))+`)
			) WHERE _rn <= ?
			ORDER BY signature ASC, id DESC`, args...)
		if err != nil {
			return nil, err
		}
		if err := collectDecisions(rows, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// collectDecisions drains rows into out, closing them. Separate so the chunk
// loop above cannot leak a Rows by deferring inside the loop body.
func collectDecisions(rows *sql.Rows, out map[string][]domain.DecisionRecord) error {
	defer rows.Close()
	for rows.Next() {
		d, err := scanDecision(rows)
		if err != nil {
			return err
		}
		out[d.Signature] = append(out[d.Signature], d)
	}
	return rows.Err()
}

// CountDecisionsForSignatures returns the EXACT decision total for each given
// signature — the bulk form of CountDecisionsForSignature, and exact for the
// same reason: the totals feed delete prompts, which erase every row, not just
// the window above. Signatures with no decisions are absent from the map. An
// empty slice yields an empty map without touching the database.
func (s *Store) CountDecisionsForSignatures(ctx context.Context, signatures []string) (map[string]int, error) {
	out := map[string]int{}
	for chunk := range slices.Chunk(uniqueSignatures(signatures), sqlChunk) {
		args := make([]any, 0, len(chunk))
		for _, sig := range chunk {
			args = append(args, sig)
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT signature, COUNT(*) FROM decisions WHERE signature IN (`+
				inPlaceholders(len(chunk))+`) GROUP BY signature`, args...)
		if err != nil {
			return nil, err
		}
		if err := collectCounts(rows, out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// collectCounts drains rows into out, closing them (see collectDecisions).
func collectCounts(rows *sql.Rows, out map[string]int) error {
	defer rows.Close()
	for rows.Next() {
		var sig string
		var n int
		if err := rows.Scan(&sig, &n); err != nil {
			return err
		}
		out[sig] = n
	}
	return rows.Err()
}

// ListSignatures returns learning state rows, newest-updated first.
// Zero-valued filter fields are ignored, and so is MinConfidence — it filters
// the live score, which only the listing front-end can compute (see
// domain.SignatureFilter and ports.SignaturePort).
func (s *Store) ListSignatures(ctx context.Context, f domain.SignatureFilter) ([]domain.SignatureState, error) {
	query := `
		SELECT signature, situation_type, agent_type, mode, consecutive_confirmations,
			cached_confidence, decision_floor_id, guard_state, updated_at, decay_anchor_at, zero_since_at
		FROM signatures WHERE 1=1`
	var args []any
	if f.SituationType != "" {
		query += ` AND situation_type = ?`
		args = append(args, string(f.SituationType))
	}
	if f.AgentType != "" {
		query += ` AND agent_type = ?`
		args = append(args, f.AgentType)
	}
	if f.Mode != "" {
		query += ` AND mode = ?`
		args = append(args, string(f.Mode))
	}
	// f.MinConfidence is intentionally NOT filtered here: the only confidence
	// this table holds is the stale cached_confidence snapshot. The listing
	// front-end applies it to the live score (see domain.SignatureFilter).
	query += ` ORDER BY updated_at DESC, signature ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.SignatureState
	for rows.Next() {
		var st domain.SignatureState
		var situationType, mode string
		var updated, anchor, zeroSince int64
		if err := rows.Scan(&st.Signature, &situationType, &st.AgentType, &mode,
			&st.ConsecutiveConfirmations, &st.CachedConfidence, &st.DecisionFloorID, &st.GuardState, &updated,
			&anchor, &zeroSince); err != nil {
			return nil, err
		}
		st.SituationType = domain.SituationType(situationType)
		st.Mode = domain.Mode(mode)
		st.UpdatedAt = fromUnix(updated)
		st.DecayAnchor = fromUnix(anchor)
		st.ZeroSince = fromUnix(zeroSince)
		out = append(out, st)
	}
	return out, rows.Err()
}

// ResolveSignature expands a unique signature prefix to the full key,
// git-style; the full key always resolves to itself. Errors on no match or
// on an ambiguous prefix (listing the candidates).
func (s *Store) ResolveSignature(ctx context.Context, prefix string) (string, error) {
	if prefix == "" {
		return "", fmt.Errorf("empty signature prefix")
	}
	// ESCAPE guards the LIKE wildcards; signatures are hex-ish but a prefix
	// typed by the operator could contain % or _.
	escaped := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(prefix)
	rows, err := s.db.QueryContext(ctx,
		`SELECT signature FROM signatures WHERE signature LIKE ? ESCAPE '\' ORDER BY signature LIMIT 11`,
		escaped+"%")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var matches []string
	for rows.Next() {
		var sig string
		if err := rows.Scan(&sig); err != nil {
			return "", err
		}
		matches = append(matches, sig)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no signature matches %q", prefix)
	case 1:
		return matches[0], nil
	default:
		// An exact key that is also a prefix of others still resolves.
		for _, m := range matches {
			if m == prefix {
				return m, nil
			}
		}
		list := matches
		suffix := ""
		if len(list) > 10 {
			list, suffix = list[:10], ", …"
		}
		return "", fmt.Errorf("signature prefix %q is ambiguous: %s%s",
			prefix, strings.Join(list, ", "), suffix)
	}
}

// DeleteSignature removes the signature row, its decision history, and its
// error-retry row in one transaction, returning the number of decision rows
// removed. Audit rows are kept (DR-005 lineage). The daemon may recreate
// the signature from an in-flight event or pending correction immediately
// afterwards; that recreated state starts from zero, which is exactly what
// deletion means, so the race is accepted.
func (s *Store) DeleteSignature(ctx context.Context, signature string) (int64, error) {
	var decisions int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM signatures WHERE signature = ?`, signature)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("no signature %q", signature)
		}
		decisions, err = deleteSignatureCascade(ctx, tx, signature)
		return err
	})
	if err != nil {
		return 0, err
	}
	return decisions, nil
}

// deleteSignatureCascade removes everything keyed on a signature whose state
// row the caller has just deleted in tx — its decision history, every node's
// error-retry row, its embedding and its snapshot — and returns the number of
// decision rows removed. Shared by the operator's delete and the expiry sweep
// so the two can never disagree about what "the rule is gone" leaves behind:
// a stray decision row is not just litter, the #175 backfill in migrate
// re-creates a signatures row from it on the next open.
func deleteSignatureCascade(ctx context.Context, tx *sql.Tx, signature string) (int64, error) {
	res, err := tx.ExecContext(ctx, `DELETE FROM decisions WHERE signature = ?`, signature)
	if err != nil {
		return 0, err
	}
	decisions, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM error_retries WHERE error_signature = ?`, signature); err != nil {
		return 0, err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM signature_embeddings WHERE signature = ?`, signature); err != nil {
		return 0, err
	}
	// Snapshot goes too: a re-learned rule re-captures its situation.
	if _, err = tx.ExecContext(ctx, `DELETE FROM signature_snapshots WHERE signature = ?`, signature); err != nil {
		return 0, err
	}
	return decisions, nil
}

// DeleteStaleSignature is the expiry sweep's delete: DeleteSignature's cascade,
// but only if the rule is STILL in the state the sweep judged it by — the same
// decay anchor and the same unbroken stay at zero. It reports whether the rule
// was removed and how many decision rows went with it; a rule that is gone
// already, or that moved, is (false, 0, nil).
//
// The compare is the freshness re-check, made inside the deleting transaction
// because the sweep's verdict is a history read old by the time it gets here
// and, on a shared database, another machine's operator may have confirmed the
// rule in between. Every operator act that vouches for a rule moves the anchor
// and clears the stamp (domain.RestartDecay), so "both unchanged" is exactly
// "nobody has vouched for this rule since I read it" — the one fact that would
// make deleting it wrong. A decision recorded in that window by anything else
// (an LLM answer) does not renew a rule and is deleted with it, the same
// accepted race DeleteSignature documents.
//
// A zero zeroSince never matches anything: a rule not seen at zero has no
// removal window to have outlived (domain.ConfidenceDecay.RemovalDue).
func (s *Store) DeleteStaleSignature(ctx context.Context, state domain.SignatureState) (bool, int64, error) {
	if state.ZeroSince.IsZero() {
		return false, 0, nil
	}
	var (
		deleted   bool
		decisions int64
	)
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`DELETE FROM signatures WHERE signature = ? AND decay_anchor_at = ? AND zero_since_at = ?`,
			state.Signature, unix(state.DecayAnchor), unix(state.ZeroSince))
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil || n == 0 {
			return err
		}
		deleted = true
		decisions, err = deleteSignatureCascade(ctx, tx, state.Signature)
		return err
	})
	if err != nil {
		return false, 0, err
	}
	return deleted, decisions, nil
}

// SetSignatureZeroSince records the expiry sweep's observation of one rule:
// at, the moment it was first seen at zero confidence, or the zero time to say
// it is no longer there. It reports whether the row changed.
//
// was is the value the sweep read, and the write happens only while the row
// still holds it. That makes the stamp first-writer-wins across the daemons of
// a shared database (each would otherwise push the start of the window forward
// to its own clock), and keeps a sweep that read the row before an operator
// renewed the rule from re-stamping it afterwards on stale evidence.
func (s *Store) SetSignatureZeroSince(ctx context.Context, signature string, was, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE signatures SET zero_since_at = ? WHERE signature = ? AND zero_since_at = ?`,
		unix(at), signature, unix(was))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n > 0 {
		s.noteWrite()
	}
	return n > 0, nil
}

// ClearZeroSinceStamps forgets every recorded stay at zero and returns how many
// rules it cleared. The expiry sweep calls it whenever no removal window is
// running (aging off, or removal off).
//
// A stamp left in place across such a period would lie when the window came
// back: with aging off a rule scores its raw agreement and fires again, so it
// is NOT at zero, yet its stamp keeps getting older — and the first sweep after
// aging was switched back on would find a stamp past the window and delete a
// working rule that was never shown at zero under the policy now in force.
//
// Conditional, and silent when nothing changed, like StampDecayAnchors: it runs
// on every sweep while the feature is off.
func (s *Store) ClearZeroSinceStamps(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE signatures SET zero_since_at = 0 WHERE zero_since_at != 0`)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n > 0 {
		s.noteWrite()
	}
	return n, nil
}

// StampDecayAnchors starts the decay clock, at now, for every rule that has
// none, and returns how many it stamped.
//
// Such rows come from a build that predates confidence aging (the column is
// added with DEFAULT 0) or from an older node writing to a shared database.
// Stamping them with the time they were first SEEN rather than back-dating
// them from updated_at is the point: on upgrade day a year-old rule would
// otherwise be scored — and, past the removal window, deleted — against an age
// nobody was tracking, wiping out a working rule set in the first sweep.
//
// Conditional by construction (WHERE decay_anchor_at = 0), and it only reports
// a write when a row actually changed: this runs on every retention sweep, and
// an unconditional write would arm a sync push each time for nothing.
func (s *Store) StampDecayAnchors(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		return 0, nil
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE signatures SET decay_anchor_at = ? WHERE decay_anchor_at = 0`, unix(now))
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if n > 0 {
		s.noteWrite()
	}
	return n, nil
}

// DismissEscalation flips one pending escalation to "dismissed" (front-end
// write). The audit row is kept (append-only, FR-020); no correction is
// recorded, so nothing is learned. The status guard in the WHERE clause
// makes a concurrent resolve/confirm win over the dismiss.
func (s *Store) DismissEscalation(ctx context.Context, auditID int64) error {
	return s.DismissEscalationBy(ctx, auditID, "")
}

// DismissEscalationBy is DismissEscalation naming who dismissed it
// (ports.AuditActorWriter), in the same guarded statement.
func (s *Store) DismissEscalationBy(ctx context.Context, auditID int64, actor string) error {
	withActor := s.auditActorColumn(ctx)
	return s.tx(ctx, func(tx *sql.Tx) error {
		var res sql.Result
		var err error
		if withActor {
			res, err = tx.ExecContext(ctx,
				`UPDATE audit_log SET status = 'dismissed', actor = ? WHERE id = ? AND status = 'escalated'`,
				actor, auditID)
		} else {
			res, err = tx.ExecContext(ctx,
				`UPDATE audit_log SET status = 'dismissed' WHERE id = ? AND status = 'escalated'`, auditID)
		}
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return fmt.Errorf("audit record %d is not a pending escalation", auditID)
		}
		return nil
	})
}

// ResolveEscalation atomically flips one pending escalation to "resolved",
// returning whether it CLAIMED the row (false when it was already resolved/
// dismissed, or another writer won the race). The status guard in the WHERE
// clause makes the claim safe against a double-confirm, so a caller can apply
// one-time side effects (writing a file, appending config, sending) only when
// it actually claimed the escalation.
func (s *Store) ResolveEscalation(ctx context.Context, auditID int64) (bool, error) {
	return s.ResolveEscalationBy(ctx, auditID, "")
}

// ResolveEscalationBy is ResolveEscalation naming who resolved it
// (ports.AuditActorWriter). One statement, so the claim stays atomic and the
// name can never land on a row another writer won.
func (s *Store) ResolveEscalationBy(ctx context.Context, auditID int64, actor string) (bool, error) {
	withActor := s.auditActorColumn(ctx)
	var claimed bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var res sql.Result
		var err error
		if withActor {
			res, err = tx.ExecContext(ctx,
				`UPDATE audit_log SET status = 'resolved', actor = ? WHERE id = ? AND status = 'escalated'`,
				actor, auditID)
		} else {
			res, err = tx.ExecContext(ctx,
				`UPDATE audit_log SET status = 'resolved' WHERE id = ? AND status = 'escalated'`, auditID)
		}
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		claimed = n > 0
		return nil
	})
	return claimed, err
}

// ---- Auto-accept lifecycle (daemon writes) --------------------------------
//
// Every transition below is an atomic, STATUS-GUARDED update returning whether
// it claimed the row, mirroring ResolveEscalation. That guard is what makes the
// lifecycle safe against a concurrent operator: exactly one writer wins, so an
// operator confirming the same escalation the daemon is auto-accepting cannot
// produce a double send. Zero rows affected is "not claimed", never an error.

// AutoAcceptableEscalations returns pending escalations whose situation type is
// in types and whose created_at is at or before that type's cutoff — the aged
// candidates for auto-accept.
//
// It narrows on status, created_at and situation_type ONLY. Reason exclusion,
// suggestion presence and baseline presence are all judgement-bearing and stay
// in Go: the reason is a text tag on a free-text rationale, and LIKE-matching
// free text fails OPEN, which is the wrong direction for a safety exclusion.
//
// Oldest first, so the caller's one-per-agent-per-tick rule takes the
// longest-waiting escalation for each agent. Bounded by the caller's cutoffs
// rather than loading the whole pending queue; the hard limit is a backstop.
func (s *Store) AutoAcceptableEscalations(ctx context.Context, cutoffs map[domain.SituationType]time.Time) ([]domain.AuditRecord, error) {
	if len(cutoffs) == 0 {
		return nil, nil
	}
	// One OR-group per enabled type: each has its OWN cutoff, so a single
	// created_at bound could not express them.
	clauses := make([]string, 0, len(cutoffs))
	args := make([]any, 0, len(cutoffs)*2)
	// Deterministic parameter order (map iteration is randomized), so the
	// prepared statement and any query log stay stable across calls.
	types := make([]string, 0, len(cutoffs))
	for t := range cutoffs {
		types = append(types, string(t))
	}
	sort.Strings(types)
	for _, t := range types {
		clauses = append(clauses, "(situation_type = ? AND created_at <= ?)")
		args = append(args, t, unix(cutoffs[domain.SituationType(t)]))
	}
	// sig_raw / suggestion presence ARE pushed down, unlike every other
	// eligibility rule. They are mechanical presence checks with no judgement in
	// them (the caller re-checks both), and leaving them out starves the query:
	// the fetch is oldest-first and capped, pre-migration rows carry no baseline
	// and are never backfilled, so an upgrade with more aged escalations than
	// the cap would return a window that is 100% ineligible on every tick,
	// forever. The REASON exclusion deliberately stays in Go — LIKE-matching a
	// free-text rationale fails open, which is the wrong direction for a safety
	// exclusion.
	q := `SELECT ` + s.auditColumns(ctx) + ` FROM audit_log WHERE node_id = ? AND status = 'escalated'
		AND sig_raw != '' AND suggestion != '' AND (` +
		strings.Join(clauses, " OR ") + `) ORDER BY created_at ASC, id ASC LIMIT ?`
	args = append([]any{s.self}, args...)
	args = append(args, autoAcceptCandidateLimit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	return s.scanAudits(rows)
}

// EscalationsAwaitingAttention returns up to limit of this node's escalations
// still awaiting an answer, with id above afterID, in ascending id order — a
// keyset page, so a caller walks a backlog of any size and any age in full.
// Unlike AutoAcceptableEscalations it pushes NO eligibility filter down: a row
// with no suggestion or no baseline is exactly one only a human can answer.
// The transient 'auto_accepting' status is included (Status says which) so a
// caller remembering what it announced does not forget a row mid-claim.
//
// Only the fields the orchestrator stream reads are selected (ID, AgentID,
// Status, SituationType, CreatedAt, and whether SigRaw and Suggestion are
// present): a full audit row carries the pane excerpt and the LLM output.
func (s *Store) EscalationsAwaitingAttention(ctx context.Context, afterID int64, limit int) ([]domain.AuditRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, agent_id, status, situation_type, created_at,
		sig_raw != '', suggestion != '' FROM audit_log
		WHERE node_id = ? AND status IN ('escalated', 'auto_accepting') AND id > ?
		ORDER BY id LIMIT ?`, s.self, afterID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.AuditRecord
	for rows.Next() {
		var a domain.AuditRecord
		var situation string
		var created int64
		var hasSig, hasSuggestion bool
		if err := rows.Scan(&a.ID, &a.AgentID, &a.Status, &situation, &created, &hasSig, &hasSuggestion); err != nil {
			return nil, err
		}
		a.NodeID = s.self
		a.SituationType = domain.SituationType(situation)
		a.CreatedAt = fromUnix(created)
		// Presence only: a placeholder the caller reads as "has one".
		if hasSig {
			a.SigRaw = "present"
		}
		if hasSuggestion {
			a.Suggestion = "present"
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// autoAcceptCandidateLimit bounds one sweep's candidate fetch. Each row can
// carry a multi-KB pane excerpt and the pass runs on the daemon's select loop,
// so the fetch is capped to keep that work constant no matter how large an
// unresolved backlog grows (NFR-001/NFR-002). Being oldest-first, a truncated
// fetch still returns the longest-waiting escalations, and the rest are simply
// considered on a later tick — the pass takes at most one per agent per tick
// anyway, so this is far above what a single tick can act on.
const autoAcceptCandidateLimit = 256

// ClaimForAutoAccept atomically moves a pending escalation to 'auto_accepting',
// returning whether it claimed the row. The claim happens BEFORE delivery, so
// only the winner ever sends.
func (s *Store) ClaimForAutoAccept(ctx context.Context, auditID int64) (bool, error) {
	return s.guardedStatus(ctx, auditID, "escalated", domain.AuditStatusAutoAccepting)
}

// MarkAutoAccepted finalizes a delivered auto-accept. Guarded on
// 'auto_accepting' so it can only ever advance the daemon's OWN claim and can
// never clobber another writer's terminal state.
//
// whileFSP records whether full self-prompting caused this delivery, written in
// the SAME guarded UPDATE as the status so the two can never disagree. It is a
// required argument rather than a second method precisely so every caller has
// to answer the question — an FSP delivery that silently recorded false would
// be indistinguishable from the timed auto-accept it is not.
//
// It only ever sets the flag: a false never clears a true. The finalize retry
// (daemon.retryAutoAcceptFinalize) replays this call on a later tick, and a
// replay that had lost the flag must not erase what the first attempt recorded.
func (s *Store) MarkAutoAccepted(ctx context.Context, auditID int64, whileFSP bool) (bool, error) {
	var claimed bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE audit_log SET status = ?, while_fsp_mode_on = (while_fsp_mode_on OR ?)
			 WHERE id = ? AND status = ?`,
			domain.AuditStatusAutoAccepted, whileFSP, auditID, domain.AuditStatusAutoAccepting)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		claimed = n > 0
		return nil
	})
	return claimed, err
}

// RevertAutoAccept returns a claimed escalation to the pending queue after a
// failed delivery, so the claim guard is satisfiable again on the next tick —
// the retry loop closes through the database rather than in-memory bookkeeping.
func (s *Store) RevertAutoAccept(ctx context.Context, auditID int64) (bool, error) {
	return s.guardedStatus(ctx, auditID, domain.AuditStatusAutoAccepting, "escalated")
}

// ReclaimAbandonedAutoAccepts returns every row still holding the transient
// 'auto_accepting' status to 'escalated', reporting how many. Any such row is
// by definition abandoned: the status lives only for the duration of one
// delivery attempt, so a daemon that finds one at startup crashed (or was
// replaced) mid-delivery.
//
// Reclaiming is safe even when the delivery had actually landed before the
// crash: the row must clear the whole guard chain again, and the staleness
// guard is the backstop — a delivered reply changes the pane, so the freshly
// classified signature no longer matches the persisted baseline and the
// escalation is dismissed as stale rather than answered twice.
func (s *Store) ReclaimAbandonedAutoAccepts(ctx context.Context) (int64, error) {
	var n int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE audit_log SET status = 'escalated' WHERE node_id = ? AND status = ?`,
			s.self, domain.AuditStatusAutoAccepting)
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	return n, err
}

// DismissEscalationWithReason is the daemon-side counterpart of
// DismissEscalation: it retires an escalation and records WHY in the rationale.
//
// It differs from the front-end method in two deliberate ways. It accepts a row
// in either non-terminal state ('escalated' or 'auto_accepting'), because
// attempt exhaustion retires a row the daemon currently holds. And it reports
// zero rows as "not claimed" rather than erroring, matching ResolveEscalation —
// losing the race to an operator is an ordinary outcome here, not a fault.
//
// The reason is APPENDED to the existing rationale rather than replacing it, so
// the original escalation reason survives alongside the machine's (the same
// shape escalate() uses for its agent_not_live / agent_disabled dismissals).
func (s *Store) DismissEscalationWithReason(ctx context.Context, auditID int64, reason string) (bool, error) {
	var claimed bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			UPDATE audit_log
			SET status = 'dismissed',
			    rationale = CASE WHEN rationale = '' THEN ? ELSE rationale || ' ' || ? END
			WHERE id = ? AND status IN ('escalated', ?)`,
			reason, reason, auditID, domain.AuditStatusAutoAccepting)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		claimed = n > 0
		return nil
	})
	return claimed, err
}

// guardedStatus is the shared claim primitive: move a row from `from` to `to`
// only while it still holds `from`, reporting whether it claimed it.
func (s *Store) guardedStatus(ctx context.Context, auditID int64, from, to string) (bool, error) {
	var claimed bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE audit_log SET status = ? WHERE id = ? AND status = ? AND node_id = ?`, to, auditID, from, s.self)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		claimed = n > 0
		return nil
	})
	return claimed, err
}

// DismissEscalationsBefore dismisses every pending escalation created before
// cutoff, on EVERY node, returning how many were dismissed (the front-end
// prune).
//
// It spans nodes because the queue it prunes does: PendingEscalations is a
// fleet read, the TUI's Escalations tab and `hap escalations` render another
// machine's rows as name@node, and dismissing one by id already works on any
// node's escalation. A node-scoped prune under a fleet list dismissed a
// fraction of what the operator was looking at and reported the count as if it
// had pruned all of it.
//
// Nothing here reaches a pane or needs the owning node's config, so this is a
// direct write rather than an agent_actions request: the case that most wants a
// fleet prune is aged rows left behind by a machine whose daemon is gone, and a
// queued action would need that daemon alive to run.
//
// Use DismissEscalationsBeforeOn for one node. The two statements are written
// out separately on purpose — a single query with an optional predicate
// (`WHERE (? = ” OR node_id = ?)`) would put node_id in the text that
// TestEveryNodeOwnedStatementIsNodeScoped flattens, so a statement spanning
// nodes would pass the guard silently.
func (s *Store) DismissEscalationsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	return s.DismissEscalationsBeforeBy(ctx, cutoff, "")
}

// DismissEscalationsBeforeBy is DismissEscalationsBefore naming who pruned
// (ports.AuditActorWriter).
func (s *Store) DismissEscalationsBeforeBy(ctx context.Context, cutoff time.Time, actor string) (int64, error) {
	withActor := s.auditActorColumn(ctx)
	var dismissed int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var res sql.Result
		var err error
		if withActor {
			res, err = tx.ExecContext(ctx,
				`UPDATE audit_log SET status = 'dismissed', actor = ? WHERE status = 'escalated' AND created_at < ?`,
				actor, unix(cutoff))
		} else {
			res, err = tx.ExecContext(ctx,
				`UPDATE audit_log SET status = 'dismissed' WHERE status = 'escalated' AND created_at < ?`, unix(cutoff))
		}
		if err != nil {
			return err
		}
		dismissed, err = res.RowsAffected()
		return err
	})
	return dismissed, err
}

// DismissEscalationsBeforeOn is DismissEscalationsBefore for ONE node — the
// `--node` prune, and the shape the daemon would need if it ever pruned its own
// queue.
//
// The status guard is what keeps it off a row another writer holds: an
// auto_accepting row is mid-claim on its own machine, and only an escalated one
// is the operator's to retire.
func (s *Store) DismissEscalationsBeforeOn(ctx context.Context, cutoff time.Time, nodeID string) (int64, error) {
	return s.DismissEscalationsBeforeOnBy(ctx, cutoff, nodeID, "")
}

// DismissEscalationsBeforeOnBy is DismissEscalationsBeforeOn naming who pruned
// (ports.AuditActorWriter).
func (s *Store) DismissEscalationsBeforeOnBy(ctx context.Context, cutoff time.Time, nodeID, actor string) (int64, error) {
	withActor := s.auditActorColumn(ctx)
	var dismissed int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var res sql.Result
		var err error
		if withActor {
			res, err = tx.ExecContext(ctx,
				`UPDATE audit_log SET status = 'dismissed', actor = ? WHERE node_id = ? AND status = 'escalated' AND created_at < ?`,
				actor, nodeID, unix(cutoff))
		} else {
			res, err = tx.ExecContext(ctx,
				`UPDATE audit_log SET status = 'dismissed' WHERE node_id = ? AND status = 'escalated' AND created_at < ?`,
				nodeID, unix(cutoff))
		}
		if err != nil {
			return err
		}
		dismissed, err = res.RowsAffected()
		return err
	})
	return dismissed, err
}

// SaveSignatureSnapshot records the pane excerpt a signature was first
// minted from — rule provenance for the detail views. First sighting wins
// (INSERT OR IGNORE): the ORIGINAL situation stays on display even as later
// semantically-matched sightings reuse the signature.
func (s *Store) SaveSignatureSnapshot(ctx context.Context, signature, excerpt string, at time.Time) error {
	if signature == "" || excerpt == "" {
		return nil
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO signature_snapshots (signature, pane_excerpt, created_at)
			VALUES (?, ?, ?)`, signature, excerpt, unix(at))
		return err
	})
}

// GetSignatureSnapshot returns the stored pane excerpt for a signature, or
// "" when none was captured (rules learned before snapshots existed).
func (s *Store) GetSignatureSnapshot(ctx context.Context, signature string) (string, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT pane_excerpt FROM signature_snapshots WHERE signature = ?`, signature)
	var excerpt string
	if err := row.Scan(&excerpt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return excerpt, nil
}

// ListSignatureSnapshots returns every stored pane excerpt, oldest first.
//
// It mirrors ListSignatureEmbeddings deliberately: the caller already loads the
// embeddings table whole and matches in Go, so a screen search intersects two
// in-memory maps rather than pushing a LIKE into SQL. That keeps the matching
// semantics (AND-of-terms, case-insensitive, rune-safe excerpting) in one place
// and out of a dialect that has to work identically on sqlite, through the
// sqlbridge socket proxy, and on the turso engine.
//
// signature_snapshots carries no node_id on purpose — a signature is a
// fleet-unique content hash — so this needs no node scoping and no exemption.
func (s *Store) ListSignatureSnapshots(ctx context.Context) ([]domain.SignatureSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT signature, pane_excerpt, created_at
		FROM signature_snapshots ORDER BY created_at, signature`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.SignatureSnapshot
	for rows.Next() {
		var snap domain.SignatureSnapshot
		var created int64
		if err := rows.Scan(&snap.Signature, &snap.Excerpt, &created); err != nil {
			return nil, err
		}
		snap.CreatedAt = fromUnix(created)
		out = append(out, snap)
	}
	return out, rows.Err()
}

// LatestAuditForSignature returns the newest audit row for a signature
// (nil when none) — display context for list/detail views.
func (s *Store) LatestAuditForSignature(ctx context.Context, signature string) (*domain.AuditRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+s.auditColumns(ctx)+` FROM audit_log WHERE signature = ? ORDER BY id DESC LIMIT 1`, signature)
	if err != nil {
		return nil, err
	}
	audits, err := s.scanAudits(rows)
	if err != nil || len(audits) == 0 {
		return nil, err
	}
	return &audits[0], nil
}

// LatestAuditsForSignatures returns the newest audit row per signature, keyed
// by signature, for every signature that has any audit history. It collapses
// the N per-signature LatestAuditForSignature calls the Rules list would
// otherwise make on each ~2s refresh into one grouped query. The inner
// MAX(id)-per-signature scan is index-served by idx_audit_signature.
func (s *Store) LatestAuditsForSignatures(ctx context.Context) (map[string]*domain.AuditRecord, error) {
	// A LISTING's columns only, never auditCols: the rest of a row — the pane
	// excerpt, the LLM's output, the salient — is most of audit_log's bytes,
	// and this runs for EVERY learned rule on each TUI refresh. Selecting the
	// whole row moved ~30MB through the store proxy per refresh on a
	// 787-rule store and was over half the TUI's CPU and most of the daemon's
	// while a TUI was open. A view needing the full row reads it with
	// LatestAuditForSignature, as the signature detail does.
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, node_id, signature, status, action_or_escalation, created_at FROM audit_log
		 WHERE id IN (SELECT MAX(id) FROM audit_log WHERE signature <> '' GROUP BY signature)`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*domain.AuditRecord{}
	for rows.Next() {
		var a domain.AuditRecord
		var created int64
		if err := rows.Scan(&a.ID, &a.NodeID, &a.Signature, &a.Status, &a.Action, &created); err != nil {
			return nil, err
		}
		a.CreatedAt = fromUnix(created)
		out[a.Signature] = &a
	}
	return out, rows.Err()
}

// LatestKillEvent returns the newest GLOBAL kill event row, or nil (read every
// tick).
//
// The scope filter is a safety control, not tidiness: kill_events also carries
// full self-prompting toggles, and every caller here derives "is automation
// halted" from the row it gets back. Without the filter, pausing and then
// switching full self-prompting off makes the fsp_off row the newest one,
// domain.KillStateActive reads false, and automation silently resumes while the
// operator believes the kill switch is still down. Legacy rows predate the FSP
// stream and all carry the 'global' default, so no backfill is needed.
func (s *Store) LatestKillEvent(ctx context.Context) (*domain.KillEvent, error) {
	return s.LatestKillEventOn(ctx, s.self)
}

// LatestKillEventOn is LatestKillEvent for any node: the unified view shows
// which machines are paused, and `hap pause --node` targets one.
func (s *Store) LatestKillEventOn(ctx context.Context, nodeID string) (*domain.KillEvent, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, node_id, state, scope, author, created_at FROM kill_events
		 WHERE node_id = ? AND scope = ? ORDER BY id DESC LIMIT 1`, nodeID, domain.KillScopeGlobal)
	var e domain.KillEvent
	var created int64
	err := row.Scan(&e.ID, &e.NodeID, &e.State, &e.Scope, &e.Author, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.CreatedAt = fromUnix(created)
	return &e, nil
}

// KillEvents returns the automation history, newest first — pause/resume AND
// full self-prompting toggles, deliberately unfiltered: the merged stream is
// what the Pause/Kill tab and `hap kill-history` show.
func (s *Store) KillEvents(ctx context.Context, limit int) ([]domain.KillEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, node_id, state, scope, author, created_at FROM kill_events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.KillEvent
	for rows.Next() {
		var e domain.KillEvent
		var created int64
		if err := rows.Scan(&e.ID, &e.NodeID, &e.State, &e.Scope, &e.Author, &created); err != nil {
			return nil, err
		}
		e.CreatedAt = fromUnix(created)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) scanAudits(rows *sql.Rows) ([]domain.AuditRecord, error) {
	defer rows.Close()
	var out []domain.AuditRecord
	for rows.Next() {
		var a domain.AuditRecord
		var situationType string
		var matchMethod string
		var sigVerdict string
		var created int64
		var llmConf sql.NullInt64
		if err := rows.Scan(&a.ID, &a.NodeID, &a.DecisionID, &a.AgentID, &a.AgentType, &a.Signature, &a.Trigger,
			&situationType, &a.Action, &a.Input, &a.Confidence, &llmConf, &a.Rationale,
			&a.LLMOutput, &a.CorrectsAuditID, &a.Status, &a.Suggestion, &a.PaneExcerpt,
			&matchMethod, &a.MatchScore, &a.EmbedError,
			&a.SigRaw, &a.SigSalient, &sigVerdict, &a.SigSalientChars,
			&a.LLMSessionID, &a.WhileFSPModeOn, &a.Actor, &created); err != nil {
			return nil, err
		}
		a.MatchMethod = domain.MatchMethod(matchMethod)
		a.SigVerdict = domain.GuardVerdict(sigVerdict)
		if llmConf.Valid {
			v := int(llmConf.Int64)
			a.LLMConfidence = &v
		}
		a.SituationType = domain.SituationType(situationType)
		a.CreatedAt = fromUnix(created)
		out = append(out, a)
	}
	return out, rows.Err()
}

// auditCols is the column list every audit query selects. It is POSITIONALLY
// coupled to scanAudits and to AppendAudit's INSERT — change all three together.
const auditCols = `id, node_id, decision_id, agent_id, agent_type, signature, trigger, situation_type,
	action_or_escalation, input, confidence, llm_confidence, rationale, llm_output,
	corrects_audit_id, status, suggestion, pane_excerpt, match_method, match_score, embed_error,
	sig_raw, sig_salient, sig_verdict, sig_salient_chars, llm_session_id,
	while_fsp_mode_on, actor, created_at`

// auditColsNoActor is auditCols for a schema that predates audit_log.actor:
// the same positions, with the column read as an empty string. Derived rather than
// spelled out so the two lists cannot drift.
var auditColsNoActor = strings.Replace(auditCols, " actor,", " '' AS actor,", 1)

// auditColumns is the column list for this store's audit reads (see
// auditActorColumn).
func (s *Store) auditColumns(ctx context.Context) string {
	if s.auditActorColumn(ctx) {
		return auditCols
	}
	return auditColsNoActor
}

// auditActorColumn reports whether audit_log carries the actor column.
//
// Usually it does: every process that migrates adds it. But a front end under
// turso never migrates — it reads the schema of the DAEMON it is connected to,
// and during an upgrade handoff (a new binary on disk, the old daemon not yet
// replaced) that daemon still serves the schema before the column. Naming the
// column there fails every audit read and every escalation settle with "no
// such column: actor", so instead the attribution degrades: reads see none and
// the *By writers settle unattributed, both safe because the actor is
// display-only.
//
// Only a positive answer is cached, so a front end that outlives the handoff
// (a TUI left open) starts attributing as soon as the new daemon has
// migrated. A failed probe answers false — the no-actor statements are valid
// against either schema.
func (s *Store) auditActorColumn(ctx context.Context) bool {
	if s.actorColumn.Load() {
		return true
	}
	has, err := s.hasColumn(ctx, "audit_log", "actor")
	if err != nil {
		slog.Debug("store: could not inspect audit_log; settling unattributed", "error", err)
		return false
	}
	if has {
		s.actorColumn.Store(true)
	}
	return has
}

// llmConfArg maps the optional LLM confidence to a SQL argument: nil stores
// NULL (no LLM score), a value stores the 0-100 score.
func llmConfArg(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

// AuditLog returns recent audit records, newest first.
func (s *Store) AuditLog(ctx context.Context, limit int) ([]domain.AuditRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+s.auditColumns(ctx)+` FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	return s.scanAudits(rows)
}

// GetAudit returns one audit record by id, or nil.
func (s *Store) GetAudit(ctx context.Context, id int64) (*domain.AuditRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+s.auditColumns(ctx)+` FROM audit_log WHERE id = ?`, id)
	if err != nil {
		return nil, err
	}
	audits, err := s.scanAudits(rows)
	if err != nil || len(audits) == 0 {
		return nil, err
	}
	return &audits[0], nil
}

// CountPendingEscalations reports how many escalations are pending without
// fetching the rows (each can carry a multi-KB pane excerpt).
func (s *Store) CountPendingEscalations(ctx context.Context) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_log WHERE status = 'escalated'`).Scan(&n)
	return n, err
}

// CountPendingEscalationsOn counts one node's pending escalations.
func (s *Store) CountPendingEscalationsOn(ctx context.Context, nodeID string) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_log WHERE node_id = ? AND status = 'escalated'`, nodeID).Scan(&n)
	return n, err
}

// HasOpenEscalation reports whether one of THIS node's agents has a pending
// escalation. It is the daemon's reconcile guard, and it is node-scoped for a
// reason that is easy to miss: an agent id is a herdr pane id, and pane "1" on
// this machine and pane "1" on another are different agents. A fleet-wide read
// filtered by agent id in Go would suppress this node's reconcile because of
// the other machine's open question.
func (s *Store) HasOpenEscalation(ctx context.Context, agentID string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx,
		`SELECT 1 FROM audit_log WHERE node_id = ? AND agent_id = ? AND status = 'escalated' LIMIT 1`,
		s.self, agentID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// PendingEscalations returns unresolved escalations, newest first.
func (s *Store) PendingEscalations(ctx context.Context) ([]domain.AuditRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+s.auditColumns(ctx)+` FROM audit_log WHERE status = 'escalated' ORDER BY id DESC LIMIT 200`)
	if err != nil {
		return nil, err
	}
	return s.scanAudits(rows)
}

// AuditExcerptDedupMargin is how far back PruneAuditExcerpts spares a row whose
// reply was delivered recently, and the floor it clamps its own cutoff to.
//
// It MUST stay >= the daemon's escalationDedupWindow, which is what group 2 of
// PendingEscalationExcerpts is measured against. The relationship cannot be
// expressed in the type system (store cannot import daemon — daemon imports
// store), so TestEscalationDedupWindowFitsAuditExcerptMargin asserts it instead.
// The margin is deliberately far larger than that window: the cost of sparing a
// row is a few KB, and the cost of blanking a live one is a broken dedup.
const AuditExcerptDedupMargin = time.Hour

// PruneAuditExcerpts blanks pane_excerpt on audit rows older than cutoff,
// returning how many rows it cleared. Rows are KEPT — only the column is
// emptied, so `hap audit` history, rationales and statuses all survive while the
// table sheds the bulk of its bytes (a live database measured 3.8 KB of excerpt
// per 5.0 KB row: 76% of the table).
//
// Blanking is safe only for rows nothing reads again, and TWO live paths still
// read this column. Both exclusions below are safety controls, not tidiness:
//
//   - status 'escalated' AND 'auto_accepting', at ANY age. The first is what
//     AutoAcceptableEscalations selects and what group 1 of
//     PendingEscalationExcerpts reads, both unbounded in time; the second is
//     the SAME row mid-delivery (ClaimForAutoAccept moves it there and
//     RevertAutoAccept moves it back), so excluding only 'escalated' would let
//     a claimed row be blanked and then returned to the pending queue with no
//     excerpt. autoAcceptDeliver passes rec.PaneExcerpt into deliver.Request,
//     where an unreadable pane refuses delivery ONLY when that excerpt proves a
//     menu was standing; with no such evidence the literal send still stands,
//     and a literal reply typed at a live menu commits option 1. Auto-accept
//     fires on AGED escalations by design, so age is precisely the wrong thing
//     to blank here.
//
//   - rows with a correction delivered within AuditExcerptDedupMargin, and rows
//     with an unprocessed llm_retries row. These mirror group 2 and the retry
//     exclusion of PendingEscalationExcerpts. A correction is written when the
//     OPERATOR answers, which can be days after the audit row was created — so
//     an old row can enter the dedup set at any moment, and the cutoff alone
//     cannot rule it out.
//
// The cutoff is clamped to at least AuditExcerptDedupMargin in the past, so a
// misconfigured retention of "0 days" cannot reach rows the daemon is still
// comparing against this second.
//
// ACCEPTED TRADE-OFF, for the one reader not excluded above: frontend.Resolve
// (`hap resolve --send`, the TUI confirm, MCP submit_decision) also passes a
// stored excerpt into deliver.Request, and it works on terminal rows — exactly
// what this blanks. The exposure is narrow, because the excerpt is consulted
// ONLY when the LIVE pane read fails (deliver.go): correcting a blanked row
// against a readable pane is unaffected. When the read DOES fail, a blanked row
// behaves like a pre-migration row that never captured an excerpt, which
// deliver already treats as "send the literal" by design. Correcting a row
// older than the retention window is rare enough to accept that; keeping every
// terminal row's excerpt forever to cover it is what made the table unbounded.
func (s *Store) PruneAuditExcerpts(ctx context.Context, now, cutoff time.Time) (int64, error) {
	if latest := now.Add(-AuditExcerptDedupMargin); cutoff.After(latest) {
		cutoff = latest
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE audit_log SET pane_excerpt = ''
			WHERE node_id = ?
			  AND pane_excerpt != ''
			  AND created_at < ?
			  AND status NOT IN ('escalated', ?)
			  AND NOT EXISTS (SELECT 1 FROM llm_retries r
					WHERE r.audit_id = audit_log.id AND r.processed = 0)
			  AND NOT EXISTS (SELECT 1 FROM corrections c
					WHERE c.audit_id = audit_log.id AND c.sent = 1
					  AND c.created_at >= ?)`,
		s.self, unix(cutoff), domain.AuditStatusAutoAccepting, unix(now.Add(-AuditExcerptDedupMargin)))
	if err != nil {
		return 0, fmt.Errorf("prune audit excerpts: %w", err)
	}
	s.noteWrite()
	return res.RowsAffected()
}

// FreelistPages reports how many pages the database has freed but not returned
// to the filesystem. PruneAuditExcerpts empties a column in place, so the bytes
// become free pages INSIDE the file and `du` does not move until a VACUUM runs
// (the database is auto_vacuum=0, where deletes never shrink the file).
func (s *Store) FreelistPages(ctx context.Context) (int64, error) {
	var n int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&n); err != nil {
		return 0, fmt.Errorf("read freelist: %w", err)
	}
	return n, nil
}

// Vacuum rebuilds the database, returning the freed pages to the filesystem.
//
// It takes a write lock for the whole rebuild, so it must never run on the
// daemon's select loop (CLAUDE.md: don't stall the main loop) — callers run it
// from a goroutine, and only when FreelistPages says there is something to
// reclaim.
func (s *Store) Vacuum(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
		return fmt.Errorf("vacuum: %w", err)
	}
	// Fold the WAL back into the database and truncate it. Without this the
	// rebuild VACUUM just wrote through the WAL stays there, and the state
	// directory measures BIGGER right after a reclaim — the pages are freed in
	// the database while an equally large WAL sits beside it. journal_size_limit
	// caps the WAL only at a checkpoint, and nothing else forces one here.
	if _, err := s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		return fmt.Errorf("checkpoint after vacuum: %w", err)
	}
	return nil
}

// PendingEscalationDedupLimit bounds how many pending escalations the daemon
// pulls per duplicate-ask check. The check runs on the synchronous event loop
// and normalizes each returned excerpt (up to snapshotMaxRunes) in Go, so the
// fetch is capped to keep that work constant regardless of how large an agent's
// unresolved-escalation backlog grows (NFR-001/NFR-002). Correctness holds in
// practice: an agent shows one screen at a time and the dedup itself stops
// identical escalations from stacking, so a re-delivery always matches a RECENT
// escalation — well inside this newest-first window. The limit is generous
// (~100× a realistic agent's pending count); should it ever be exceeded, the
// worst case is one redundant operator ask, never a silent drop.
const PendingEscalationDedupLimit = 128

// PendingEscalationExcerpts returns the pane excerpts of the escalations that
// dedup a re-fire for this agent + agent type — the candidate set for the
// daemon's duplicate-ask check. Two groups qualify, fetched as SEPARATE queries
// so a burst of recent resolved rows can never crowd the still-pending rows out
// of a single shared LIMIT:
//   - every still-pending ('escalated') escalation, ANY age — a menu awaiting
//     the operator from an hour ago must still dedup its re-delivery;
//   - every recently-DELIVERED, originally-escalated ask: an audit whose action
//     is AuditActionEscalated (a genuine escalation, not a corrected autonomous
//     action) that is now 'resolved' and carries a correction delivered
//     (sent=1) at or after resolvedSince. Once the operator answers and the
//     keystroke lands, the agent is unblocked, so herdr's re-delivered event
//     (the same screen replayed after the pane was read) is a stale duplicate;
//     without this window it would raise a second, duplicate ask.
//
// Three predicates on the resolved group are each load-bearing:
//   - sent=1: a LEARN-ONLY shadow confirmation (`hap confirm`, send=false) also
//     resolves the escalation but delivers NOTHING, so the agent stays blocked
//     and MUST re-escalate to graduate (TestConfirmDrivenShadowToAutoPromotion).
//   - the window is measured from the correction's delivery time, NOT the
//     audit's raise time: an escalation can sit pending far longer than the
//     window before the operator answers, so keying on raise time would exclude
//     it the instant it resolved and defeat the fix exactly in the away-operator
//     case this exists for.
//   - action = AuditActionEscalated: `hap resolve --send` can post-hoc correct
//     an AUTONOMOUS action, which also lands at status='resolved' with a sent
//     correction; without this filter such a never-escalated row would suppress
//     a later genuine escalation (a silent drop). Delivery-failed escalations
//     (an auto row flipped to 'escalated', so action stays "auto:…") fall out of
//     this filter too and simply re-escalate a redundant ask — the safe direction.
//
// Neither group is scoped by situation_type: that field is DERIVED from the
// agent status (the classifier gates approval/choice on herdr reporting
// "blocked"), so one standing screen re-fired as idle reclassifies, and scoping
// by it would miss the very re-delivery this dedups. The excerpt comparison,
// the real key, happens in domain.DuplicatesPendingEscalation.
//
// The agent_id filter is served by idx_audit_agent and each newest-first LIMIT
// caps the returned rows and the Go-side normalization. The resolved query's
// window and per-row corrections EXISTS are not index-served (matching the
// pre-existing llm_retries EXISTS), but one agent's rows are few and corrections
// is small, so the scan stays cheap.
//
// Escalations with an unprocessed LLM retry are excluded from both groups: the
// retry explicitly asks to re-evaluate this exact content, so its source row
// must not suppress the recapture (mirrors the pre-existing dedup query).
func (s *Store) PendingEscalationExcerpts(ctx context.Context, agentID, agentType string, resolvedSince time.Time) ([]domain.PendingEscalation, error) {
	// Group 1: all still-pending escalations, unbounded in time.
	pending, err := s.scanEscalationExcerpts(ctx,
		`SELECT situation_type, pane_excerpt FROM audit_log a
			WHERE a.node_id = ? AND a.agent_id = ? AND a.agent_type = ? AND a.status = 'escalated'
			  AND NOT EXISTS (SELECT 1 FROM llm_retries r
					WHERE r.audit_id = a.id AND r.processed = 0)
			ORDER BY a.id DESC LIMIT ?`,
		s.self, agentID, agentType, PendingEscalationDedupLimit)
	if err != nil {
		return nil, err
	}
	// Group 2: recently-delivered, originally-escalated resolved asks.
	resolved, err := s.scanEscalationExcerpts(ctx,
		`SELECT a.situation_type, a.pane_excerpt FROM audit_log a
			WHERE a.node_id = ? AND a.agent_id = ? AND a.agent_type = ? AND a.status = 'resolved'
			  AND a.action_or_escalation = ?
			  AND EXISTS (SELECT 1 FROM corrections c
					WHERE c.audit_id = a.id AND c.sent = 1 AND c.created_at >= ?)
			  AND NOT EXISTS (SELECT 1 FROM llm_retries r
					WHERE r.audit_id = a.id AND r.processed = 0)
			ORDER BY a.id DESC LIMIT ?`,
		s.self, agentID, agentType, domain.AuditActionEscalated, unix(resolvedSince), PendingEscalationDedupLimit)
	if err != nil {
		return nil, err
	}
	return append(pending, resolved...), nil
}

// scanEscalationExcerpts runs a (situation_type, pane_excerpt) query and maps the
// rows to PendingEscalation — the shared body of the two PendingEscalationExcerpts
// candidate queries.
func (s *Store) scanEscalationExcerpts(ctx context.Context, query string, args ...any) ([]domain.PendingEscalation, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.PendingEscalation
	for rows.Next() {
		var sit, excerpt string
		if err := rows.Scan(&sit, &excerpt); err != nil {
			return nil, err
		}
		out = append(out, domain.PendingEscalation{
			SituationType: domain.SituationType(sit), PaneExcerpt: excerpt,
		})
	}
	return out, rows.Err()
}

// UnprocessedCorrections returns corrections the daemon has not consumed.
//
// A correction whose delivery is still QUEUED is deliberately withheld from
// this listing. applyCorrection reads the correction's Sent flag to arm the
// post-action unblock self-check and then marks the row processed FOR GOOD, so
// a correction drained while its delivery is still pending is learned from and
// then never verified — the flag flips a moment later with nothing left to read
// it. Withholding is only ever temporary: a delivery that fails permanently
// goes terminal, and the correction is then processed with sent=0, which is the
// long-standing contract that a learning event survives a failed send.
func (s *Store) UnprocessedCorrections(ctx context.Context) ([]domain.CorrectionRecord, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, node_id, audit_id, corrected_action, author, processed, sent, created_at
		FROM corrections c
		WHERE c.node_id = ? AND c.processed = 0
		  AND NOT EXISTS (
			SELECT 1 FROM agent_actions a
			WHERE a.correction_id = c.id AND a.status IN ('pending', 'running')
		  )
		ORDER BY c.id ASC`, s.self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.CorrectionRecord
	for rows.Next() {
		var c domain.CorrectionRecord
		var processed, sent int
		var created int64
		if err := rows.Scan(&c.ID, &c.NodeID, &c.AuditID, &c.CorrectedAction, &c.Author, &processed, &sent, &created); err != nil {
			return nil, err
		}
		c.Processed = processed != 0
		c.Sent = sent != 0
		c.CreatedAt = fromUnix(created)
		out = append(out, c)
	}
	return out, rows.Err()
}

// UnprocessedLLMRetries returns queued LLM-retry requests in insertion order.
func (s *Store) UnprocessedLLMRetries(ctx context.Context) ([]domain.LLMRetry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, node_id, audit_id, processed, created_at
		FROM llm_retries WHERE node_id = ? AND processed = 0 ORDER BY id ASC`, s.self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.LLMRetry
	for rows.Next() {
		var r domain.LLMRetry
		var processed int
		var created int64
		if err := rows.Scan(&r.ID, &r.NodeID, &r.AuditID, &processed, &created); err != nil {
			return nil, err
		}
		r.Processed = processed != 0
		r.CreatedAt = fromUnix(created)
		out = append(out, r)
	}
	return out, rows.Err()
}

// MarkLLMRetryProcessed marks a queued LLM-retry request as consumed.
func (s *Store) MarkLLMRetryProcessed(ctx context.Context, id int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE llm_retries SET processed = 1 WHERE id = ?`, id)
		return err
	})
}

// RetireEscalationForRetry removes an accepted retry's source escalation from
// the pending set without deleting its audit history. The guarded transition
// prevents a late retry from overwriting a concurrent confirm or dismissal.
func (s *Store) RetireEscalationForRetry(ctx context.Context, auditID int64) (bool, error) {
	var retired bool
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE audit_log SET status = 'retried' WHERE id = ? AND status = 'escalated'`,
			auditID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		retired = n == 1
		return nil
	})
	return retired, err
}

// GetAgentRate returns runaway counters for an agent (zero value when absent).
func (s *Store) GetAgentRate(ctx context.Context, agentID string) (*domain.AgentRate, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT agent_id, consecutive_auto, window_start, count_in_window, paused
		FROM agent_rate WHERE node_id = ? AND agent_id = ?`, s.self, agentID)
	var r domain.AgentRate
	var windowStart int64
	var paused int
	err := row.Scan(&r.AgentID, &r.ConsecutiveAuto, &windowStart, &r.CountInWindow, &paused)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.AgentRate{AgentID: agentID}, nil
	}
	if err != nil {
		return nil, err
	}
	r.WindowStart = fromUnix(windowStart)
	r.Paused = paused != 0
	return &r, nil
}

// --- Unattended task hand-out ledger (auto_send_when_idle) ---

// RecordTaskReservation logs one unattended hand-out and bumps that item's
// attempt counter, as a single transaction: the counter is what stops an item
// that can never be delivered from being reclaimed and resent forever, so it
// must not be able to drift from the reservations it counts.
func (s *Store) RecordTaskReservation(ctx context.Context, r domain.TaskReservation) (int64, error) {
	var id int64
	err := s.tx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO task_reservations
				(id, node_id, source_path, task_text, item_index, agent_id, pane_id, terminal_id, audit_id,
				 reserved_at, restamps, confirmed_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0)`,
			s.nextID(), s.self, r.SourcePath, r.TaskText, r.ItemIndex, r.AgentID, r.PaneID, r.TerminalID,
			r.AuditID, unix(r.ReservedAt))
		if err != nil {
			return err
		}
		if id, err = res.LastInsertId(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO task_handouts (node_id, source_path, task_text, attempts, updated_at)
			VALUES (?, ?, ?, 1, ?)
			ON CONFLICT(node_id, source_path, task_text)
			DO UPDATE SET attempts = attempts + 1, updated_at = excluded.updated_at`,
			s.self, r.SourcePath, r.TaskText, unix(r.ReservedAt))
		return err
	})
	return id, err
}

// RecordTaskHandoutAttempt bumps an item's attempt counter without opening a
// reservation, for a delivery that never reached the agent.
//
// The counter and the reservations are separate tables precisely so this can
// exist: a failed send rolls its "[-]" back to "[ ]" itself, leaving no row for
// the reclaim sweep to age toward the maxTaskHandouts ceiling. Counting the
// attempt here is what lets that same ceiling bound a pane that cannot be
// written to at all — otherwise the item returns to the pending pool every
// sweep and is offered again, forever.
// It returns the item's attempt count AFTER the bump, so the caller can apply
// the ceiling without a second, racy read.
func (s *Store) RecordTaskHandoutAttempt(ctx context.Context, sourcePath, taskText string, at time.Time) (int, error) {
	var attempts int
	err := s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO task_handouts (node_id, source_path, task_text, attempts, updated_at)
			VALUES (?, ?, ?, 1, ?)
			ON CONFLICT(node_id, source_path, task_text)
			DO UPDATE SET attempts = attempts + 1, updated_at = excluded.updated_at`,
			s.self, sourcePath, taskText, unix(at)); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `
			SELECT attempts FROM task_handouts WHERE node_id = ? AND source_path = ? AND task_text = ?`,
			s.self, sourcePath, taskText).Scan(&attempts)
	})
	return attempts, err
}

// OpenTaskReservations returns every recorded hand-out, oldest first. Rows are
// retired by the reclaim sweep, so this stays small (one row per in-flight
// hand-out); no LIMIT is needed and none is wanted — a dropped row would strand
// the "[-]" it describes.
func (s *Store) OpenTaskReservations(ctx context.Context) ([]domain.TaskReservation, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, node_id, source_path, task_text, item_index, agent_id, pane_id, terminal_id, audit_id,
		       reserved_at, restamps, confirmed_at
		FROM task_reservations WHERE node_id = ? ORDER BY id`, s.self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.TaskReservation
	for rows.Next() {
		var r domain.TaskReservation
		var reserved, confirmed int64
		if err := rows.Scan(&r.ID, &r.NodeID, &r.SourcePath, &r.TaskText, &r.ItemIndex, &r.AgentID, &r.PaneID,
			&r.TerminalID, &r.AuditID, &reserved, &r.Restamps, &confirmed); err != nil {
			return nil, err
		}
		r.ReservedAt, r.ConfirmedAt = fromUnix(reserved), fromUnix(confirmed)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ConfirmTaskReservations stamps an agent's still-unconfirmed hand-outs as
// taken up. Its caller is the "agent is working again" transition, which is the
// only evidence the keystrokes actually reached the agent — a successful
// `agent send` only proves herdr accepted them.
//
// terminalID scopes it to the SAME tenant the hand-out was made to. herdr
// reuses compact pane ids, and an agent id is a pane id: without this, a fresh
// agent recycled onto that id would confirm — and so permanently strand — the
// previous tenant's untaken task the first time it did any work. Rows and
// transitions that carry no terminal id (older herdr, event-socket transitions)
// match anything, so this can never block confirmation on a herdr that does not
// report terminal identity — the same fail-open rule as paneRecycled.
func (s *Store) ConfirmTaskReservations(ctx context.Context, agentID, terminalID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE task_reservations SET confirmed_at = ?
		WHERE node_id = ? AND agent_id = ? AND confirmed_at = 0
		  AND (terminal_id = '' OR ? = '' OR terminal_id = ?)`,
		unix(at), s.self, agentID, terminalID, terminalID)
	if err == nil {
		s.noteWrite()
	}
	return err
}

// DeleteTaskReservation retires one ledger row (confirmed, reclaimed, or gone
// from the file).
func (s *Store) DeleteTaskReservation(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM task_reservations WHERE node_id = ? AND id = ?`, s.self, id)
	if err == nil {
		s.noteWrite()
	}
	return err
}

// TouchTaskReservations re-stamps unconfirmed hand-outs' reserved_at, giving
// each a full grace window again. The daemon calls it at startup: confirmation
// is an in-flight "agent went working" observation, so a restart loses it for
// hand-outs that WERE taken up, and reclaiming immediately would re-open work an
// agent is doing right now.
//
// maxRestamps bounds it, because the grace window is the ONLY thing that ages a
// hand-out toward being reclaimed: an unbounded re-stamp means a crash-looping
// or frequently-restarted daemon renews the window forever and the task is
// stranded silently, with the attempt counter never advancing to the escalation.
// Past the bound a row keeps its original timestamp and ages normally.
func (s *Store) TouchTaskReservations(ctx context.Context, maxRestamps int, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE task_reservations SET reserved_at = ?, restamps = restamps + 1
		WHERE node_id = ? AND confirmed_at = 0 AND restamps < ?`, unix(at), s.self, maxRestamps)
	if err == nil {
		s.noteWrite()
	}
	return err
}

// TaskHandoutAttempts reports how many times an item has been handed out
// (0 when never).
func (s *Store) TaskHandoutAttempts(ctx context.Context, sourcePath, taskText string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT attempts FROM task_handouts WHERE node_id = ? AND source_path = ? AND task_text = ?`,
		s.self, sourcePath, taskText).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// ClearTaskHandouts forgets an item's attempt counter, so a task that is picked
// up (or completed, or edited) starts from zero if it is ever handed out again.
func (s *Store) ClearTaskHandouts(ctx context.Context, sourcePath, taskText string) error {
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM task_handouts WHERE node_id = ? AND source_path = ? AND task_text = ?`, s.self, sourcePath, taskText)
	if err == nil {
		s.noteWrite()
	}
	return err
}

// GetErrorRetry returns the retry counter for an error signature (zero when absent).
func (s *Store) GetErrorRetry(ctx context.Context, errorSignature string) (*domain.ErrorRetry, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT error_signature, agent_id, retry_count, updated_at
		FROM error_retries WHERE node_id = ? AND error_signature = ?`, s.self, errorSignature)
	var e domain.ErrorRetry
	var updated int64
	err := row.Scan(&e.ErrorSignature, &e.AgentID, &e.RetryCount, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return &domain.ErrorRetry{ErrorSignature: errorSignature}, nil
	}
	if err != nil {
		return nil, err
	}
	e.UpdatedAt = fromUnix(updated)
	return &e, nil
}

// GetLLMRequest returns a staged LLM request by request id, or nil.
func (s *Store) GetLLMRequest(ctx context.Context, requestID string) (*domain.LLMRequest, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, node_id, request_id, signature, situation_type, agent_type, agent_id, context_json, status, created_at
		FROM llm_requests WHERE request_id = ?`, requestID)
	var r domain.LLMRequest
	var situationType string
	var created int64
	err := row.Scan(&r.ID, &r.NodeID, &r.RequestID, &r.Signature, &situationType, &r.AgentType,
		&r.AgentID, &r.ContextJSON, &r.Status, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.SituationType = domain.SituationType(situationType)
	r.CreatedAt = fromUnix(created)
	return &r, nil
}

// --- Agent short names ---

// agentNameRE constrains operator-chosen agent names: short, lowercase,
// shell- and TOML-friendly. It delegates to domain.AgentNameRE rather than
// restating the pattern, so the WRITER here and the two producers there
// (GenerateAgentName, NormalizeAgentName) can never disagree about what is
// storable — a normalizer emitting a name this rejected would be retried, and
// refused, on every single pane capture.
var agentNameRE = domain.AgentNameRE

// EnsureAgentName returns the agent's short name, generating and persisting
// one on first sight. Insert-if-absent, callable by the daemon and by
// front-ends (existing rows are never updated here, so operator renames
// are preserved; concurrent callers converge via INSERT OR IGNORE).
func (s *Store) EnsureAgentName(ctx context.Context, agentID string) (string, error) {
	if name, err := s.agentNameByID(ctx, agentID); err != nil || name != "" {
		return name, err
	}
	// Two attempts: a concurrent rename can steal the generated name between
	// the probe and the insert (INSERT OR IGNORE swallows the UNIQUE
	// violation); the second attempt regenerates against the fresh state.
	for attempt := 0; attempt < 2; attempt++ {
		var probeErr error
		taken := func(name string) bool {
			if probeErr != nil {
				return false // stop probing; the error aborts below
			}
			var n int
			if err := s.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM agent_names WHERE node_id = ? AND name = ?`, s.self, name).Scan(&n); err != nil {
				probeErr = err
				return false
			}
			return n > 0
		}
		name := domain.GenerateAgentName(agentID, taken)
		if probeErr != nil {
			return "", fmt.Errorf("probe agent names: %w", probeErr)
		}
		err := s.tx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO agent_names (node_id, agent_id, name, created_at) VALUES (?, ?, ?, ?)`,
				s.self, agentID, name, time.Now().UnixMilli())
			return err
		})
		if err != nil {
			return "", err
		}
		// Re-read: a concurrent insert for this agent may have won instead.
		got, err := s.agentNameByID(ctx, agentID)
		if err != nil || got != "" {
			return got, err
		}
	}
	return "", fmt.Errorf("could not assign a unique name to agent %s", agentID)
}

// SyncAgentTerminalID reconciles the stored herdr terminal id for an agent
// row. Herdr reuses compact pane ids after panes close, so a differing
// terminal id means the row now describes a brand-new terminal: created_at
// is reset so AGE reflects the current session, while the name, disabled
// flag, and audit history survive (issue #158); the previous tenant's declared
// wait does not. Returns reset=true when the
// timestamp was reset. Empty terminalID (older herdr) and unknown agentID
// (row not created yet — EnsureAgentName owns creation) are no-ops.
func (s *Store) SyncAgentTerminalID(ctx context.Context, agentID, terminalID string) (bool, error) {
	if terminalID == "" {
		return false, nil
	}
	// Set inside the tx but only trusted after it commits, so a commit
	// failure cannot report a reset that never became durable.
	wantReset := false
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var stored string
		err := tx.QueryRowContext(ctx,
			`SELECT terminal_id FROM agent_names WHERE node_id = ? AND agent_id = ?`, s.self, agentID).Scan(&stored)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		switch stored {
		case terminalID:
			return nil
		case "":
			// First observation for a pre-existing row: adopt the id without
			// touching created_at (no evidence the terminal changed).
			_, err = tx.ExecContext(ctx,
				`UPDATE agent_names SET terminal_id = ? WHERE node_id = ? AND agent_id = ?`,
				terminalID, s.self, agentID)
			return err
		default:
			// A declared wait (domain.AgentWait) is the PREVIOUS tenant's own
			// word about its own work, so unlike the operator's name and
			// disable it must not carry over to the new terminal: left in
			// place it would withhold hand-outs and queue notices from a
			// fresh agent for up to domain.MaxDeclaredWait.
			_, err = tx.ExecContext(ctx,
				`UPDATE agent_names SET terminal_id = ?, created_at = ?, wait_until = 0, wait_reason = ''
				 WHERE node_id = ? AND agent_id = ?`,
				terminalID, time.Now().UnixMilli(), s.self, agentID)
			if err == nil {
				wantReset = true
			}
			return err
		}
	})
	if err != nil {
		return false, err
	}
	return wantReset, nil
}

func (s *Store) agentNameByID(ctx context.Context, agentID string) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx,
		`SELECT name FROM agent_names WHERE node_id = ? AND agent_id = ?`, s.self, agentID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return name, err
}

// RenameAgent gives the agent a new operator-chosen short name (front-end
// write). target may be the current short name or the agent/pane id.
// Returns ErrUnknownAgent when no name row exists for the target — a bogus
// target must not silently invent a mapping.
func (s *Store) RenameAgent(ctx context.Context, target, newName string) error {
	agentID, err := s.ResolveAgent(ctx, target)
	if err != nil {
		return err
	}
	if existing, err := s.agentNameByID(ctx, agentID); err != nil {
		return err
	} else if existing == "" {
		return fmt.Errorf("no agent known as %q: %w", target, ports.ErrUnknownAgent)
	}
	return s.AssignAgentName(ctx, agentID, newName)
}

// AssignAgentName upserts the short name for a known-live agent id. Used by
// RenameAgent for already-named agents, and directly by front-ends after
// verifying the agent exists in Herdr's live agent list (an agent that has
// not transitioned since daemon start has no auto-generated row yet). Safe
// against the daemon's concurrent INSERT OR IGNORE: either order converges
// to the operator's name.
func (s *Store) AssignAgentName(ctx context.Context, agentID, name string) error {
	if !agentNameRE.MatchString(name) {
		return fmt.Errorf("invalid name %q: use 1-32 lowercase letters, digits, - or _", name)
	}
	return s.tx(ctx, func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM agent_names WHERE node_id = ? AND name = ? AND agent_id != ?`,
			s.self, name, agentID).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("name %q is already taken", name)
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO agent_names (node_id, agent_id, name, created_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(node_id, agent_id) DO UPDATE SET name = excluded.name`,
			s.self, agentID, name, time.Now().UnixMilli())
		return err
	})
}

// AdoptAgentName gives the agent the short name `base`, or the first free
// `base-N` variant when another agent already holds it, and returns the name
// actually assigned. It is the write half of the Claude session-name sync.
//
// The whole probe-and-assign runs in ONE transaction. Split across two
// statements, two agents whose Claude sessions carry the same conversation
// name — two worktrees on one feature, which is ordinary rather than exotic,
// and which Claude itself permits (verified live 2026-09-01: `/rename` accepts
// a duplicate name even in the same directory) — would both probe "free" and
// the loser would get a UNIQUE violation surfaced as a hard error on every
// capture.
//
// It is IDEMPOTENT by construction: an agent already wearing base, or any of
// its suffixed variants, keeps exactly what it has. Without that the collision
// loser would be walked to the next suffix at every capture (`feature-2`,
// `feature-3`, …), renaming a settled agent forever and pushing each new name
// back into its pane.
//
// Returns ErrUnknownAgent when no name row exists: the sync adjusts an
// existing agent's name and must never invent a row for an id herdr has not
// reported — EnsureAgentName owns creation.
func (s *Store) AdoptAgentName(ctx context.Context, agentID, base string) (string, error) {
	if !agentNameRE.MatchString(base) {
		return "", fmt.Errorf("invalid name %q: use 1-32 lowercase letters, digits, - or _", base)
	}
	assigned := ""
	err := s.tx(ctx, func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx,
			`SELECT name FROM agent_names WHERE node_id = ? AND agent_id = ?`, s.self, agentID).Scan(&current)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("no agent known as %q: %w", agentID, ports.ErrUnknownAgent)
		}
		if err != nil {
			return err
		}
		if domain.AgentNameDerivedFrom(current, base) {
			assigned = current // already aligned; nothing to write
			return nil
		}
		for n := 1; n <= domain.MaxAgentNameSuffix; n++ {
			candidate := domain.SuffixedAgentName(base, n)
			var taken int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM agent_names WHERE node_id = ? AND name = ? AND agent_id != ?`,
				s.self, candidate, agentID).Scan(&taken); err != nil {
				return err
			}
			if taken > 0 {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE agent_names SET name = ? WHERE node_id = ? AND agent_id = ?`, candidate, s.self, agentID); err != nil {
				return err
			}
			assigned = candidate
			return nil
		}
		return fmt.Errorf("every variant of %q up to %d is taken", base, domain.MaxAgentNameSuffix)
	})
	if err != nil {
		return "", err
	}
	return assigned, nil
}

// ResolveAgent maps a short name or agent/pane id to the agent id. Targets
// that match no known name pass through as-is (e.g. a pane id seen before
// naming), so naming stays optional.
func (s *Store) ResolveAgent(ctx context.Context, target string) (string, error) {
	var agentID string
	err := s.db.QueryRowContext(ctx,
		`SELECT agent_id FROM agent_names WHERE node_id = ? AND name = ?`, s.self, target).Scan(&agentID)
	if err == nil {
		return agentID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	return target, nil
}

// AgentNames returns every agent id → short name mapping for THIS node's
// agents. It is keyed by agent id, and an agent id is a pane id that repeats
// on every machine, so this map can only ever describe one node; the fleet
// view reads FleetAgentNames.
func (s *Store) AgentNames(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent_id, name FROM agent_names WHERE node_id = ?`, s.self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = name
	}
	return names, rows.Err()
}

// SetAgentDisabled changes the operator-owned automation state for a known
// agent. target may be its short name or pane/agent id. Unknown targets are
// rejected rather than creating invisible state for a typo.
func (s *Store) SetAgentDisabled(ctx context.Context, target string, disabled bool) error {
	agentID, err := s.ResolveAgent(ctx, target)
	if err != nil {
		return err
	}
	unlock, err := s.lockAgentAutomation(ctx, agentID)
	if err != nil {
		return err
	}
	defer unlock()
	value := 0
	if disabled {
		value = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_names SET disabled = ? WHERE node_id = ? AND agent_id = ?`, value, s.self, agentID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("no agent known as %q: %w", target, ports.ErrUnknownAgent)
	}
	s.noteWrite()
	return nil
}

// WithAgentAutomation is the final cross-process lifecycle barrier around an
// autonomous action. The file lock gives SetAgentDisabled and the daemon one
// total order: either disable commits first and fn is skipped, or the action
// completes before disable can commit and return to the operator.
func (s *Store) WithAgentAutomation(ctx context.Context, agentID string,
	fn func()) (bool, error) {
	unlock, err := s.lockAgentAutomation(ctx, agentID)
	if err != nil {
		return false, err
	}
	defer unlock()
	disabled, err := s.AgentDisabled(ctx, agentID)
	if err != nil || disabled {
		return disabled, err
	}
	fn()
	return false, nil
}

func (s *Store) lockAgentAutomation(ctx context.Context, agentID string) (func(), error) {
	if err := os.MkdirAll(s.agentLockDir, 0o700); err != nil {
		return nil, fmt.Errorf("create agent automation lock directory: %w", err)
	}
	sum := sha256.Sum256([]byte(agentID))
	path := filepath.Join(s.agentLockDir, fmt.Sprintf("%x.lock", sum[:16]))
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open agent automation lock: %w", err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
			}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			_ = f.Close()
			return nil, fmt.Errorf("lock agent automation: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// AgentDisabled reports whether automation is disabled for an agent id.
// Unnamed/unknown ids are enabled by default.
func (s *Store) AgentDisabled(ctx context.Context, agentID string) (bool, error) {
	var disabled int
	err := s.db.QueryRowContext(ctx,
		`SELECT disabled FROM agent_names WHERE node_id = ? AND agent_id = ?`, s.self, agentID).Scan(&disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return disabled != 0, err
}

// DisabledAgents returns the disabled agent ids for operator-facing views.
func (s *Store) DisabledAgents(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT agent_id FROM agent_names WHERE node_id = ? AND disabled != 0`, s.self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	disabled := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		disabled[id] = true
	}
	return disabled, rows.Err()
}

// SetAgentSnoozed changes the operator-owned QUIET state for a known agent.
// target may be its short name or pane/agent id.
//
// It is a separate column from disabled, not a second meaning for it, and the
// difference is what #526 asked for: `hap disable` stops hap answering the
// agent AT ALL — escalationAutoDismissReason drops its escalations on the
// floor — so an orchestrator that used it to stop a finished agent's queue
// notices also stopped its approval prompts being answered, and both agents
// needed re-enabling by hand when the operator reused their panes. A snooze
// silences notices about the agent's QUEUE and leaves everything about its
// SCREEN alone.
//
// Deliberately NOT behind lockAgentAutomation, which SetAgentDisabled takes:
// that lock exists so a disable cannot land mid-delivery, and a snooze commits
// to no delivery either way. Taking it would make a quiet switch wait on an
// in-flight keystroke for no gain.
func (s *Store) SetAgentSnoozed(ctx context.Context, target string, snoozed bool) error {
	agentID, err := s.ResolveAgent(ctx, target)
	if err != nil {
		return err
	}
	value := 0
	if snoozed {
		value = 1
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_names SET snoozed = ? WHERE node_id = ? AND agent_id = ?`, value, s.self, agentID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("no agent known as %q: %w", target, ports.ErrUnknownAgent)
	}
	s.noteWrite()
	return nil
}

// AgentSnoozed reports the operator-owned quiet state. An agent with no row is
// not snoozed, the same default SetAgentSnoozed's absence implies.
func (s *Store) AgentSnoozed(ctx context.Context, agentID string) (bool, error) {
	var snoozed int
	err := s.db.QueryRowContext(ctx,
		`SELECT snoozed FROM agent_names WHERE node_id = ? AND agent_id = ?`, s.self, agentID).Scan(&snoozed)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return snoozed != 0, err
}

// ClearAgentSnoozeIfSet lifts a snooze and reports whether one was actually
// lifted, so the daemon can say so exactly once.
//
// The conditional WHERE is the point rather than an optimisation: this runs on
// every transition to working, and an unconditional UPDATE would report a write
// each time — which arms the turso push debounce, so one working agent would
// push a row to the operator's cloud database on every turn boundary forever.
// See the "a periodic write is CONDITIONAL, or it is a leak" rule.
func (s *Store) ClearAgentSnoozeIfSet(ctx context.Context, agentID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_names SET snoozed = 0 WHERE node_id = ? AND agent_id = ? AND snoozed != 0`,
		s.self, agentID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	s.noteWrite()
	return true, nil
}

// SnoozedAgents returns the snoozed agent ids for operator-facing views.
func (s *Store) SnoozedAgents(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT agent_id FROM agent_names WHERE node_id = ? AND snoozed != 0`, s.self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snoozed := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		snoozed[id] = true
	}
	return snoozed, rows.Err()
}

// SetAgentWait records (or clears) an agent's own declared wait.
// target may be its short name or pane/agent id; a zero until clears it.
//
// The deadline is computed by the CALLER on this node's clock — the owning
// daemon's — because every gate that reads it compares against that same
// clock. See domain.DeclareWaitPayload for why the queued form carries a
// duration instead.
//
// Deliberately NOT behind lockAgentAutomation, for SetAgentSnoozed's reason:
// that lock keeps a disable from landing mid-delivery, and a wait commits to
// no delivery in either direction — it decides only what hap will ASK ABOUT
// and what work it will OFFER.
func (s *Store) SetAgentWait(ctx context.Context, target string, until time.Time, reason string) error {
	agentID, err := s.ResolveAgent(ctx, target)
	if err != nil {
		return err
	}
	var unix int64
	if !until.IsZero() {
		unix = until.Unix()
		reason = domain.NormalizeWaitReason(reason)
	} else {
		reason = ""
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_names SET wait_until = ?, wait_reason = ? WHERE node_id = ? AND agent_id = ?`,
		unix, reason, s.self, agentID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("no agent known as %q: %w", target, ports.ErrUnknownAgent)
	}
	s.noteWrite()
	return nil
}

// AgentWaitFor returns an agent's declared wait. An agent with no row has
// none, the same default SetAgentWait's absence implies.
//
// A LAPSED wait is returned as it stands rather than zeroed here: whether it
// still counts is a question about NOW, and the caller owns the clock
// (domain.AgentWait.Active). Answering it in the store would also tempt a
// write on read, which is the periodic-write leak.
func (s *Store) AgentWaitFor(ctx context.Context, agentID string) (domain.AgentWait, error) {
	var (
		until  int64
		reason string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT wait_until, wait_reason FROM agent_names WHERE node_id = ? AND agent_id = ?`,
		s.self, agentID).Scan(&until, &reason)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.AgentWait{}, nil
	}
	if err != nil || until == 0 {
		return domain.AgentWait{}, err
	}
	return domain.AgentWait{Until: time.Unix(until, 0), Reason: reason}, nil
}

// WaitingAgents returns every agent id carrying a declared wait, lapsed ones
// included, for operator-facing views. The caller decides which still stand.
func (s *Store) WaitingAgents(ctx context.Context) (map[string]domain.AgentWait, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT agent_id, wait_until, wait_reason FROM agent_names WHERE node_id = ? AND wait_until != 0`,
		s.self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]domain.AgentWait{}
	for rows.Next() {
		var (
			id     string
			until  int64
			reason string
		)
		if err := rows.Scan(&id, &until, &reason); err != nil {
			return nil, err
		}
		out[id] = domain.AgentWait{Until: time.Unix(until, 0), Reason: reason}
	}
	return out, rows.Err()
}

// AgentStats returns lifetime per-agent counters keyed by agent/pane id.
// It is keyed off agent_names (LEFT JOIN audit_log) so an agent with zero
// events still surfaces, carrying its FirstSeen. The counting rules match the
// daemon write sites: auto-sends are counted by action prefix (a failed send
// leaves the "auto:" action but flips status to escalated, so counting by
// action avoids double counting and excludes the "noop" row); escalations are
// counted by action so they reflect the lifetime total, not just still-pending
// rows; confirmed vs. corrected split on the rationale literal. The literals
// come from domain constants shared with the writer so they cannot drift.
func (s *Store) AgentStats(ctx context.Context) (map[string]domain.AgentStats, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT n.agent_id, n.created_at,
			SUM(CASE WHEN a.action_or_escalation LIKE ? THEN 1 ELSE 0 END),
			SUM(CASE WHEN a.action_or_escalation = ? THEN 1 ELSE 0 END),
			SUM(CASE WHEN a.trigger = ? AND a.rationale = ? THEN 1 ELSE 0 END),
			SUM(CASE WHEN a.trigger = ? AND a.rationale = ? THEN 1 ELSE 0 END)
		FROM agent_names n
		LEFT JOIN audit_log a ON a.node_id = n.node_id AND a.agent_id = n.agent_id
		WHERE n.node_id = ?
		GROUP BY n.agent_id, n.created_at`,
		domain.AuditActionAutoPrefix+"%", domain.AuditActionEscalated,
		domain.TriggerOperatorCorrection, domain.RationaleOperatorConfirmed,
		domain.TriggerOperatorCorrection, domain.RationaleOperatorCorrected, s.self)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stats := map[string]domain.AgentStats{}
	for rows.Next() {
		var id string
		var created int64
		var st domain.AgentStats
		if err := rows.Scan(&id, &created, &st.AutoSends, &st.Escalations,
			&st.Confirmed, &st.Corrections); err != nil {
			return nil, err
		}
		if id == "" {
			continue
		}
		st.FirstSeen = fromUnix(created)
		stats[id] = st
	}
	return stats, rows.Err()
}

// LatestPendingLLMRequest returns the newest pending staged request, or nil.
func (s *Store) LatestPendingLLMRequest(ctx context.Context) (*domain.LLMRequest, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, node_id, request_id, signature, situation_type, agent_type, context_json, status, created_at
		FROM llm_requests WHERE node_id = ? AND status = 'pending' ORDER BY id DESC LIMIT 1`, s.self)
	var r domain.LLMRequest
	var situationType string
	var created int64
	err := row.Scan(&r.ID, &r.NodeID, &r.RequestID, &r.Signature, &situationType, &r.AgentType,
		&r.ContextJSON, &r.Status, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.SituationType = domain.SituationType(situationType)
	r.CreatedAt = fromUnix(created)
	return &r, nil
}

func (s *Store) scanLLMDecisions(rows *sql.Rows) ([]domain.LLMDecision, error) {
	defer rows.Close()
	var out []domain.LLMDecision
	for rows.Next() {
		var d domain.LLMDecision
		var situationType, taskActions string
		var created int64
		if err := rows.Scan(&d.ID, &d.NodeID, &d.RequestID, &d.Signature, &situationType, &d.AgentType,
			&d.Action, &d.OptionID, &d.Rationale, &d.ConfidentScore, &d.CapturedOutput, &d.Status, &created,
			&taskActions, &d.SendTask); err != nil {
			return nil, err
		}
		// A malformed blob degrades to "no actions", never a scan error: the
		// daemon then sees a review that names a task but edits nothing, which
		// its own validation handles. Failing the whole read would instead lose
		// a decision the operator's LLM produced.
		if taskActions != "" {
			if err := json.Unmarshal([]byte(taskActions), &d.TaskActions); err != nil {
				slog.Warn("llm decision has an unreadable task_actions blob; treating it as no edits",
					"decision", d.ID, "error", err)
				d.TaskActions = nil
			}
		}
		d.SituationType = domain.SituationType(situationType)
		d.CreatedAt = fromUnix(created)
		out = append(out, d)
	}
	return out, rows.Err()
}

const llmDecisionCols = `id, node_id, request_id, signature, situation_type, agent_type,
	action, option_id, rationale, confident_score, captured_output, status, created_at,
	task_actions_json, send_task`

// PendingLLMDecisions returns staged decisions awaiting daemon consumption.
func (s *Store) PendingLLMDecisions(ctx context.Context) ([]domain.LLMDecision, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+llmDecisionCols+` FROM llm_decisions WHERE node_id = ? AND status = 'pending' ORDER BY id ASC`, s.self)
	if err != nil {
		return nil, err
	}
	return s.scanLLMDecisions(rows)
}

// LLMDecisionByRequest returns the newest staged decision for a request id, or nil.
func (s *Store) LLMDecisionByRequest(ctx context.Context, requestID string) (*domain.LLMDecision, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+llmDecisionCols+` FROM llm_decisions WHERE request_id = ? ORDER BY id DESC LIMIT 1`, requestID)
	if err != nil {
		return nil, err
	}
	ds, err := s.scanLLMDecisions(rows)
	if err != nil || len(ds) == 0 {
		return nil, err
	}
	return &ds[0], nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func orDefault(v, def string) string {
	if v == "" {
		return def
	}
	return v
}
