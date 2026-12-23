package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsql"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsqlreplica"
)

// importLegacyStore copies this machine's local sqlite database into the shared
// store the first time the turso engine starts. Implemented in
// internal/store/importer; a no-op when there is nothing to import or it has
// been done already.
func importLegacyStore(ctx context.Context, paths config.Paths, cfg config.Config, st *store.Store) error {
	return store.ImportLegacy(ctx, st, store.LegacyImport{Path: paths.DBPath(), DestLabel: cfg.Database.TursoDatabaseURL,
		MarkerPath: filepath.Join(paths.TursoDir(), "imported-from-sqlite")})
}

const (
	// importOwedFile holds, beside the replica, since when (Unix ms) this
	// machine's import has been due without completing.
	importOwedFile = "import-from-sqlite-owed"
	// replicaServerFile holds a digest of the server URL the replica was last
	// known to mirror. After database.libsql_url changes, everything the replica
	// says about "the shared store" is about the old one until the first pull.
	replicaServerFile = "server"
	// importPullBudget is how long a start waits for the pull an import needs
	// before it defers the import: nothing is monitored until it gives up.
	importPullBudget = 10 * time.Second
)

// importIntoReplica is importLegacyStore for the libsql engine: the first time
// a machine with a local sqlite history starts on a libsql server, that history
// joins the shared store.
//
// It goes into the local REPLICA, in one local transaction, and the ordinary
// push carries it to the server: small batches, each its own server
// transaction, resumed where they stopped if the server drops out. Writing to
// the server directly would be one transaction paying a round trip per row,
// which sqld ends after about five seconds. The record that the import is done
// (legacy_imports) is the last row pushed, so a server that has it has
// everything.
//
// The replica must be CURRENT when this is decided — the record may be on the
// server and not here yet, or be another server's — so one that was not seeded
// in this start is pulled first, and a server that does not answer in
// importPullBudget defers the import to a later start.
//
// It never stops the daemon. A deferred or failed import leaves a marker, and
// the next start tries again even though this node will have made history in
// the meantime: the copied rows keep the place in time they were written at
// (store.importIDs), so they do not displace anything newer.
func importIntoReplica(ctx context.Context, paths config.Paths, cfg config.Config, db *libsqlreplica.DB,
	st *store.Store, seededNow bool) {
	owedPath := filepath.Join(paths.LibSQLDir(), importOwedFile)
	due := importDueSince(owedPath)
	settled := func() {
		if err := os.Remove(owedPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("libsql: could not remove the import marker; the next start checks again", "path", owedPath, "error", err)
		}
	}
	owe := func() {
		if due != 0 {
			return
		}
		due = time.Now().UnixMilli()
		if err := os.WriteFile(owedPath, []byte(strconv.FormatInt(due, 10)+"\n"), 0o600); err != nil {
			slog.Warn("libsql: could not mark the import as owed; if it does not finish now, run `hap migrate --to libsql`",
				"path", owedPath, "error", err)
		}
	}
	read := func() (state store.LegacyState, ok bool) {
		state, err := store.ReadLegacyState(ctx, paths.DBPath(), st)
		if err != nil {
			if state.Exists {
				owe()
			}
			slog.Error("libsql: could not compare this machine's local sqlite database with the shared store, so its "+
				"history was NOT imported", "local_db", paths.DBPath(), "error", err)
		}
		return state, err == nil
	}
	// wanted settles whatever needs no import.
	wanted := func(state store.LegacyState) bool {
		if state.Wanted(due) {
			return true
		}
		settled()
		if state.Exists && !state.Recorded {
			slog.Info("libsql: this machine already has its own history in the shared store, so its local sqlite database "+
				"was not imported into it; to add it, stop the daemon and run `hap migrate --to libsql`",
				"local_db", paths.DBPath())
		}
		return false
	}
	// Under a URL that was just changed (or mistyped) the replica still describes
	// the old server, so nothing is settled by it.
	sameServer := seededNow || replicaMirrors(paths, cfg)
	if sameServer {
		noteReplicaServer(paths, cfg)
	}
	state, ok := read()
	if !ok || !state.Exists || sameServer && !wanted(state) {
		return
	}
	owe()
	if !seededNow {
		if cfg.Database.SyncPaused {
			slog.Info("libsql: importing the local sqlite database waits until database.sync_paused is off and the daemon " +
				"restarts: whether it was already imported is only certain once the server has been read")
			return
		}
		if err := pullForImport(ctx, db, st); err != nil {
			slog.Warn("libsql: importing the local sqlite database is deferred to the next start: the server could not "+
				"be read to check whether it was already imported", "error", err)
			return
		}
		noteReplicaServer(paths, cfg)
		if state, ok = read(); !ok || !wanted(state) {
			return
		}
	}
	slog.Info("libsql: importing this machine's local sqlite database into the shared store", "local_db", paths.DBPath())
	deleted, err := db.DeletedRules(ctx)
	if err == nil {
		err = db.ImportRows(ctx, true, func() error {
			return store.ImportLegacy(ctx, st, store.LegacyImport{Path: paths.DBPath(), Deleted: deleted,
				DestLabel: libsql.NormalizeURL(cfg.Database.LibSQLURL)})
		})
	}
	if err != nil {
		slog.Error("libsql: importing the local sqlite database failed; the file is "+
			"intact and the next start tries again", "local_db", paths.DBPath(), "error", err)
		return
	}
	settled()
	if n, err := db.Pending(ctx); err == nil {
		slog.Info("libsql: the import is in the local replica and is being uploaded in the background; "+
			"`hap status` shows how many changes are still unpushed", "unpushed", n)
	}
}

// importDueSince reads importOwedFile; 0 when no import is due.
func importDueSince(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	ms, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return ms
}

// pullForImport is catchUp within importPullBudget. One that takes longer is
// left running rather than cancelled: the sync loop queues behind it.
func pullForImport(ctx context.Context, db *libsqlreplica.DB, st *store.Store) error {
	done := make(chan error, 1)
	go func() { done <- catchUp(ctx, db, st) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(importPullBudget):
		return fmt.Errorf("no answer within %s", importPullBudget)
	}
}

// catchUp makes the replica agree with the server on what this node has already
// uploaded. A pull alone does not: it skips the rows this node pushed, so a
// replica restored from a backup never learns of an import made since, and
// importing again from it would undo what became of those rows. When only the
// server has the record, the replica is copied afresh.
func catchUp(ctx context.Context, db *libsqlreplica.DB, st *store.Store) error {
	changed, err := db.Pull()
	if changed {
		// The daemon reacts to what ITS pulls report. This one may finish after
		// it has built its rule index, so the news is passed on.
		db.CarryChange()
	}
	if err != nil {
		return err
	}
	here, err := st.ImportRecorded(ctx)
	if err != nil || here {
		return err
	}
	res, err := db.Remote().Batch(ctx, []libsql.Statement{
		{SQL: `SELECT 1 FROM legacy_imports WHERE node_id = ?`, Args: []any{st.NodeID()}}})
	if err != nil || len(res[0].Rows) == 0 {
		return err
	}
	db.CarryChange()
	return db.Bootstrap(context.WithoutCancel(ctx))
}

func serverDigest(cfg config.Config) string {
	sum := sha256.Sum256([]byte(libsql.NormalizeURL(cfg.Database.LibSQLURL)))
	return hex.EncodeToString(sum[:])
}

// replicaMirrors reports whether the replica belongs to the configured server.
// One with no note predates it and is taken at its word.
func replicaMirrors(paths config.Paths, cfg config.Config) bool {
	b, err := os.ReadFile(filepath.Join(paths.LibSQLDir(), replicaServerFile))
	return err != nil || strings.TrimSpace(string(b)) == serverDigest(cfg)
}

func noteReplicaServer(paths config.Paths, cfg config.Config) {
	path := filepath.Join(paths.LibSQLDir(), replicaServerFile)
	if err := os.WriteFile(path, []byte(serverDigest(cfg)+"\n"), 0o600); err != nil {
		slog.Warn("libsql: could not note which server the replica mirrors", "path", path, "error", err)
	}
}
