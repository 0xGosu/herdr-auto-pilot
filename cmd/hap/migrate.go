package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemonlock"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsql"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/turso"
)

// runMigrate implements `hap migrate --to <engine>`: it copies this install's
// hap data between the local sqlite file and a shared database (turso or
// libsql), in either direction, so switching engines is reversible.
//
// It lives in cmd/hap, not internal/cli, for one reason: it is the only package
// that may open BOTH store handles. Under turso every other process talks to
// the daemon over a proxy (the sync engine allows one process per file), and a
// proxy is exactly what is unavailable here — the daemon must be stopped before
// this runs. The copy itself is store.Migrate; everything below is the
// preconditions, the backup and the report.
func runMigrate(ctx context.Context, paths config.Paths, out io.Writer, args []string) error {
	opt, err := parseMigrateArgs(args)
	if err != nil {
		return err
	}
	cfg, err := config.Load(paths.File())
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	// A live daemon is writing into one side or holding the other's only
	// handle, so this is a refusal rather than a warning. Named with the
	// command that fixes it: there is no `hap daemon --stop`, and an operator
	// told only "stop the daemon" has to work out how.
	if running, pid, version := daemonlock.Info(paths); running {
		return fmt.Errorf("a daemon is running (pid %d, %s) and would be writing into the database being copied.\n"+
			"Stop it first — `hap pause --all` does not stop the process, so send it a signal:\n"+
			"    kill %d      # then re-run this command\n"+
			"and start it again with `hap daemon --ensure` when the migration is done",
			pid, daemonlock.VersionLabel(version), pid)
	}
	if opt.shared, err = resolveMigrateShared(opt, cfg); err != nil {
		return err
	}
	if opt.shared == config.EngineLibSQL {
		return runMigrateLibSQL(ctx, paths, cfg, out, opt)
	}
	if cfg.Database.TursoDatabaseURL == "" {
		return errors.New("database.turso_database_url is not set, so there is no shared database to copy to or from.\n" +
			"Run `hap config set database.turso_database_url <url>` (and the auth token) first")
	}

	// The backup comes FIRST, before either database is opened. A file copied
	// out from under an open handle catches whatever the write-ahead log had
	// not folded in yet; taken here, with the daemon stopped and nothing of
	// ours attached, it is the file as it stands.
	dstPath := paths.DBPath()
	if !opt.toSQLite {
		dstPath = paths.TursoDBPath()
	}
	backup, err := backupBeforeMigrate(dstPath)
	if err != nil {
		return err
	}
	if backup != "" {
		if opt.toSQLite {
			fmt.Fprintf(out, "backed up the destination to %s\n", backup)
		} else {
			// The shared database's LOCAL replica, not Turso Cloud: saying
			// "the destination" here reads as a way back from a copy the push
			// below publishes to every node.
			fmt.Fprintf(out, "backed up this machine's local replica of the shared database to %s\n"+
				"(Turso Cloud itself is not backed up: what is pushed there reaches every node)\n", backup)
		}
	}

	// The turso side is opened directly, not through the daemon's proxy: the
	// daemon is stopped by the precondition above, so this process may hold the
	// sync database's only handle. One attempt, unlike the daemon's unbounded
	// bootstrap retry — a migration that cannot reach the remote should say so
	// and stop, not sit there.
	tdb, err := turso.Open(ctx, turso.Options{
		Path:       paths.TursoDBPath(),
		RemoteURL:  cfg.Database.TursoDatabaseURL,
		AuthToken:  cfg.Database.AuthToken(),
		ClientName: "hap-migrate",
	})
	if err != nil {
		return fmt.Errorf("open the shared database: %w", err)
	}
	defer tdb.Close()
	nodeID, err := store.LoadNodeID(paths.StateDir)
	if err != nil {
		return err
	}
	tursoStore, err := store.OpenDB(tdb.DB(), store.Options{
		NodeID: nodeID, Engine: store.EngineTurso,
		IDs: store.NewTimeOrderedIDs(store.NodeBits(nodeID), nil),
		// Migrate: false, then PrepareSharedSchema — exactly as the daemon
		// does. DDL on a shared database is issued only by the schema lease
		// holder; two nodes running the same ALTER wedge the loser silently,
		// and a migration is precisely the moment a second machine might be
		// starting up.
		Migrate: false, AgentLockDir: filepath.Join(paths.StateDir, "agent-automation-locks"),
	})
	if err != nil {
		return err
	}
	defer tursoStore.Close()
	if err := turso.PrepareSharedSchema(ctx, tdb, tursoStore, time.Now); err != nil {
		return fmt.Errorf("prepare the shared database's schema: %w", err)
	}
	if err := refuseNodeBitsCollision(ctx, tursoStore, opt, paths.StateDir); err != nil {
		return err
	}

	// Honours database.sync_paused for the COPY's own round trips — the pull
	// that frames a copy out and the push that publishes a copy in. An operator
	// who has taken this machine off the wire has said what they want from
	// Turso Cloud, and the copy itself is not an exception they asked for.
	//
	// It does NOT make the command silent on the wire, and nothing may claim
	// so: PrepareSharedSchema above pulls unconditionally (and pushes when this
	// node has to lead a schema migration), and opening a replica that does not
	// exist yet bootstraps it from the cloud. That pull is kept on purpose — it
	// is what refuseNodeBitsCollision reads its peers from, and a schema step
	// skipping it under the pause would let a paused node pass that check
	// against a replica that never saw the colliding node. DDL on a shared
	// database needs the lease, which needs a push, so a pause-aware schema
	// step could only refuse anyway.
	paused := cfg.Database.SyncPaused
	if opt.toSQLite && !paused {
		// Pull first, or the copy out is whatever this machine last saw, which
		// on a node that has been down is not the fleet's current state.
		if _, err := tdb.Pull(); err != nil {
			return fmt.Errorf("pull the shared database before copying out of it: %w", err)
		}
	}

	rep, err := copyBetween(ctx, paths, tursoStore, cfg.Database.TursoDatabaseURL, opt, nil)
	if err != nil {
		return err
	}

	if !opt.toSQLite && !paused {
		// Push, or the rows sit in the local replica and the other nodes never
		// see the history that was just migrated in.
		if err := tdb.Push(); err != nil {
			return fmt.Errorf("the copy succeeded but pushing it to Turso Cloud failed: %w\n"+
				"Start the daemon (`hap daemon --ensure`) and it will push on its next write", err)
		}
	}
	printMigrateReport(out, rep, opt, paused)
	return nil
}

// copyBetween runs the copy between the local sqlite file and an opened
// shared store, in the direction opt names. sharedLabel identifies the shared
// side in the record the copy leaves (legacy_imports).
func copyBetween(ctx context.Context, paths config.Paths, shared *store.Store, sharedLabel string,
	opt migrateArgs, deleted store.DeletedRules) (*store.MigrateReport, error) {
	sqliteStore, err := store.Open(paths.DBPath())
	if err != nil {
		return nil, fmt.Errorf("open the local database: %w", err)
	}
	defer sqliteStore.Close()

	mo := store.MigrateOptions{AllNodes: opt.allNodes, Force: opt.force, Deleted: deleted}
	if opt.toSQLite {
		mo.Src, mo.Dst = shared, sqliteStore
		mo.SourceLabel = sharedLabel
	} else {
		mo.Src, mo.Dst = sqliteStore, shared
		mo.SourceLabel, mo.DestLabel = paths.DBPath(), sharedLabel
	}
	rep, err := store.Migrate(ctx, mo)
	if err != nil {
		if errors.Is(err, store.ErrDestinationNotEmpty) {
			return nil, destinationNotEmptyError(err)
		}
		return nil, err
	}
	return rep, nil
}

// resolveMigrateShared names the shared engine on the other side of the copy.
// Going up it is the target. Going to sqlite it is --from when given, else the
// configured engine when that is shared, else whichever shared engine has a URL
// — and refuses rather than guesses when both do.
func resolveMigrateShared(opt migrateArgs, cfg config.Config) (string, error) {
	if !opt.toSQLite || opt.shared != "" {
		return opt.shared, nil
	}
	if cfg.Database.IsShared() {
		return cfg.Database.Engine, nil
	}
	turso, lib := cfg.Database.TursoDatabaseURL != "", cfg.Database.LibSQLURL != ""
	switch {
	case turso && lib:
		return "", errors.New("both database.turso_database_url and database.libsql_url are set, so it is not clear " +
			"which shared database to copy out of: pass --from turso or --from libsql")
	case lib:
		return config.EngineLibSQL, nil
	default:
		// turso, or neither — the turso path reports the missing URL.
		return config.EngineTurso, nil
	}
}

// runMigrateLibSQL is runMigrate against a libsql server. The two directions
// take different routes.
//
// Copying OUT reads the server directly, so it takes what the fleet has rather
// than what this node last pulled.
//
// Copying IN goes through this node's local replica (migrateIntoReplica), as
// the daemon's own import does. Written straight to the server it was one
// transaction paying a round trip per row, and sqld ends a transaction after
// about five seconds (TRANSACTION_TIMEOUT): a real history never fitted.
//
// database.sync_paused REFUSES here rather than trimming the command the way it
// does under turso: both directions have to read the server first, to know what
// is already there. The refusal comes before the server is contacted.
func runMigrateLibSQL(ctx context.Context, paths config.Paths, cfg config.Config, out io.Writer, opt migrateArgs) error {
	if cfg.Database.LibSQLURL == "" {
		return errors.New("database.libsql_url is not set, so there is no shared database to copy to or from.\n" +
			"Run `hap config set database.libsql_url <url>` (and the auth token) first")
	}
	if cfg.Database.SyncPaused {
		return errors.New("database.sync_paused is on, and a libsql migration IS a conversation with the server:\n" +
			"it has to read what is already there before it copies, in either direction, so there is no\n" +
			"local-only part to do while paused. Nothing was copied and the server was not contacted.\n" +
			"Lift the pause for the migration, then set it again if you want:\n" +
			"    hap config set database.sync_paused false")
	}
	if !opt.toSQLite {
		return migrateIntoReplica(ctx, paths, cfg, out, opt)
	}
	if cfg.Database.IsLibSQL() {
		fmt.Fprintln(out, "note: this copies the libsql SERVER's rows. Changes this node made while it could not "+
			"reach the server, and has not pushed yet, are only in its local replica — start the daemon and let it "+
			"sync first if there may be any")
	}
	backup, err := backupBeforeMigrate(paths.DBPath())
	if err != nil {
		return err
	}
	if backup != "" {
		fmt.Fprintf(out, "backed up the destination to %s\n", backup)
	}
	ldb, err := libsql.Open(ctx, libsql.Options{URL: cfg.Database.LibSQLURL, AuthToken: cfg.Database.LibSQLToken()})
	if err != nil {
		return fmt.Errorf("open the shared database: %w", err)
	}
	defer ldb.Close()
	nodeID, err := store.LoadNodeID(paths.StateDir)
	if err != nil {
		return err
	}
	shared, err := store.OpenDB(ldb.DB(), store.Options{
		NodeID: nodeID, Engine: store.EngineLibSQL,
		IDs: store.NewTimeOrderedIDs(store.NodeBits(nodeID), nil),
		// As the daemon does: DDL on a shared database only under the lease.
		Migrate: false, AgentLockDir: filepath.Join(paths.StateDir, "agent-automation-locks"),
	})
	if err != nil {
		return err
	}
	defer shared.Close()
	if err := turso.PrepareSharedSchema(ctx, ldb, shared, time.Now); err != nil {
		return fmt.Errorf("prepare the shared database's schema: %w", err)
	}
	rep, err := copyBetween(ctx, paths, shared, libsql.NormalizeURL(cfg.Database.LibSQLURL), opt, nil)
	var expired *libsql.StreamClosedError
	if errors.As(err, &expired) {
		// The copy is one transaction; the server dropped its stream (sqld
		// expires one left idle ~10s) and rolled it back. Nothing was copied.
		return fmt.Errorf("%w\nThe server dropped the copy's transaction before it committed, so NOTHING was "+
			"copied and the destination is as it was. It is safe to run the command again; if it keeps "+
			"happening, the link to the server is stalling — run it from a machine nearer the server", err)
	}
	if err != nil {
		return err
	}
	// A paused config never reaches here (refused above), so there is no
	// skipped round trip for the report to account for.
	printMigrateReport(out, rep, opt, false)
	return nil
}

// migrateIntoReplica copies the local file into the shared store through this
// node's libsql replica: one local transaction, then the replica's own push —
// small server transactions, resumed where they stopped. Whatever is cut short,
// running the command again (or starting the daemon) finishes it: the copy
// recognizes its own rows, and what was not pushed waits in the replica.
func migrateIntoReplica(ctx context.Context, paths config.Paths, cfg config.Config, out io.Writer, opt migrateArgs) error {
	nodeID, err := store.LoadNodeID(paths.StateDir)
	if err != nil {
		return err
	}
	db, err := openLibSQL(ctx, paths, cfg, nodeID, nil, nil)
	if err != nil {
		return err
	}
	defer db.Close()
	shared, err := store.OpenDB(db.DB(), store.Options{
		NodeID: nodeID, Engine: store.EngineLibSQL,
		IDs:     store.NewTimeOrderedIDs(store.NodeBits(nodeID), nil),
		Migrate: true, AgentLockDir: filepath.Join(paths.StateDir, "agent-automation-locks"),
	})
	if err != nil {
		return err
	}
	defer shared.Close()
	if err := db.Prepare(ctx); err != nil {
		return err
	}
	// Seeds a new replica, or brings an existing one up to date: what is
	// already on the server decides whether the copy may run at all.
	if err := catchUp(ctx, db, shared); err != nil {
		return fmt.Errorf("read the shared database: %w", err)
	}
	noteReplicaServer(paths, cfg)
	if err := refuseNodeBitsCollision(ctx, shared, opt, paths.StateDir); err != nil {
		return err
	}
	url := libsql.NormalizeURL(cfg.Database.LibSQLURL)
	fmt.Fprintf(out, "copying into the libsql server at %s, through this machine's replica\n"+
		"(the rows of your local sqlite database stay as they are; the server is not backed up by this command)\n\n", url)
	deleted, err := db.DeletedRules(ctx)
	if err != nil {
		return err
	}
	// A forced copy is the operator overruling a deletion, which only a rule
	// that counts as written now can do.
	var rep *store.MigrateReport
	if err := db.ImportRows(ctx, !opt.force, func() (err error) {
		rep, err = copyBetween(ctx, paths, shared, url, opt, deleted)
		return err
	}); err != nil {
		return err
	}
	const resume = "Nothing is lost: the rows are in this machine's replica. Run this command again, or start\n" +
		"the daemon (`hap daemon --ensure`) under database.engine libsql, and the upload goes on from there"
	for {
		if err := db.Push(); err != nil {
			return fmt.Errorf("the copy succeeded but uploading it to the server stopped part way: %w\n%s", err, resume)
		}
		if !db.Backlog() {
			break
		}
		if left, err := db.Pending(ctx); err == nil {
			fmt.Fprintf(out, "uploading: %d changes left\n", left)
		}
	}
	left, err := db.Pending(ctx)
	if err != nil {
		return err
	}
	if left > 0 {
		return fmt.Errorf("the server did not take %d of the copied changes (it may lack a table this build has).\n%s", left, resume)
	}
	if err := os.Remove(filepath.Join(paths.LibSQLDir(), importOwedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	printMigrateReport(out, rep, opt, false)
	return nil
}

// migrateArgs is one parsed invocation.
type migrateArgs struct {
	// toSQLite is the DIRECTION: true copies the shared database into this
	// machine's local file, false copies the local file into the shared one.
	toSQLite bool
	// shared names the shared engine on the other side: the target going up,
	// --from going to sqlite ("" = decide from the config).
	shared   string
	allNodes bool
	force    bool
}

func parseMigrateArgs(args []string) (migrateArgs, error) {
	var out migrateArgs
	target, from := "", ""
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "--to" && i+1 < len(args):
			i++
			target = args[i]
		case strings.HasPrefix(a, "--to="):
			target = strings.TrimPrefix(a, "--to=")
		case a == "--from" && i+1 < len(args):
			i++
			from = args[i]
		case strings.HasPrefix(a, "--from="):
			from = strings.TrimPrefix(a, "--from=")
		case a == "--all-nodes":
			out.allNodes = true
		case a == "--force":
			out.force = true
		default:
			return out, fmt.Errorf("unknown argument %q (see: hap help migrate)", a)
		}
	}
	switch target {
	case config.EngineSQLite:
		out.toSQLite = true
	case config.EngineTurso, config.EngineLibSQL:
		out.shared = target
	case "":
		return out, errors.New("usage: hap migrate --to <sqlite|turso|libsql> (see: hap help migrate)")
	default:
		return out, fmt.Errorf("--to must be %s, %s or %s, got %q",
			config.EngineSQLite, config.EngineTurso, config.EngineLibSQL, target)
	}
	switch {
	case from == "":
	case !out.toSQLite:
		return out, errors.New("--from only applies to `--to sqlite`: going up, the source is this machine's local database")
	case from == config.EngineTurso || from == config.EngineLibSQL:
		out.shared = from
	default:
		return out, fmt.Errorf("--from must be %s or %s, got %q", config.EngineTurso, config.EngineLibSQL, from)
	}
	if out.allNodes && !out.toSQLite {
		// Going the other way there is only ever one node's data to send: the
		// local file IS this machine's. Accepting the flag silently would
		// suggest it did something.
		return out, errors.New("--all-nodes only applies to `--to sqlite`: a local database holds one machine's rows")
	}
	return out, nil
}

// backupBeforeMigrate copies the destination aside before anything is written
// to it, and returns where. A destination that does not exist yet needs no
// backup and is not an error — that is the ordinary first migration.
//
// The name follows the .bak convention already used beside the database, with
// a timestamp: an operator who migrates twice must not lose the first backup to
// the second, which is exactly when they would need it.
//
// The WAL and shared-index sidecars are copied too, under the same stamp. A
// SQLite database is those files TOGETHER — a backup of the main file alone can
// be missing every recent transaction, which is precisely the history the
// operator would be restoring it for.
func backupBeforeMigrate(dst string) (string, error) {
	stamp := time.Now().UTC().Format("20060102-150405")
	path := fmt.Sprintf("%s.pre-migrate-%s.bak", dst, stamp)
	copied, err := copyFileIfPresent(dst, path)
	if err != nil || !copied {
		return "", err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if _, err := copyFileIfPresent(dst+suffix,
			fmt.Sprintf("%s.pre-migrate-%s.bak%s", dst, stamp, suffix)); err != nil {
			return "", err
		}
	}
	return path, nil
}

// copyFileIfPresent copies src to dst, reporting false when src does not exist.
func copyFileIfPresent(src, dst string) (bool, error) {
	in, err := os.Open(src)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("open %s to back it up: %w", src, err)
	}
	defer in.Close()
	// O_EXCL: a backup must never overwrite one taken earlier in the same
	// second, which would be a migration destroying its own way back.
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, fmt.Errorf("create the backup %s: %w", dst, err)
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return false, fmt.Errorf("write the backup %s: %w", dst, err)
	}
	// Closed explicitly: a migration must not begin on a backup whose last
	// bytes are still in a buffer.
	if err := out.Close(); err != nil {
		return false, fmt.Errorf("finish the backup %s: %w", dst, err)
	}
	return true, nil
}

func printMigrateReport(out io.Writer, rep *store.MigrateReport, opt migrateArgs, paused bool) {
	dst, next := "the local sqlite database", config.EngineSQLite
	if !opt.toSQLite {
		next = opt.shared
		if next == "" {
			next = config.EngineTurso
		}
		dst = "the shared " + next + " database"
	}
	scope := "this node's rows"
	if opt.allNodes {
		scope = "every node's rows"
	}
	fmt.Fprintf(out, "copied %s into %s\n\n", scope, dst)
	for _, t := range rep.Tables {
		fmt.Fprintf(out, "  %-22s %d\n", t.Table, t.Rows)
	}
	fmt.Fprintf(out, "  %-22s %d\n\n", "TOTAL", rep.Total)
	// Not imported, and said plainly: an operator who counts escalations
	// afterwards must not read the difference as data loss.
	fmt.Fprintln(out, "In-flight rows were deliberately left behind: pending LLM requests and decisions,")
	fmt.Fprintln(out, "queued agent actions, and the agent roster (republished within a minute).")
	if paused {
		fmt.Fprint(out, pausedMigrateNote(opt))
	}
	fmt.Fprintf(out, "\nNothing switched engines. To start using it:\n")
	fmt.Fprintf(out, "    hap config set database.engine %s\n", next)
	fmt.Fprintf(out, "    hap daemon --ensure\n")
}

// refuseNodeBitsCollision is the daemon's startup check (cmd/hap/main.go),
// asked before a copy INTO the shared database writes anything. Ids carry 12
// bits of the node id, so a node sharing them shares an id space; the daemon
// refuses to start on that, and a migration that went ahead would both write a
// whole history into the colliding id space and make this machine a writer —
// which is what the daemon's remedy (regenerate the id on the machine that has
// never written) depends on it not being.
//
// Only the upward direction asks. Going to sqlite the destination is a local
// file with no allocator and nothing is written to the shared database, and
// refusing there would block the one route home a colliding node has.
//
// The remedy is NOT the daemon's verbatim. Regenerating THIS machine's id and
// re-running would copy nothing: the local file's rows stay stamped with the
// old id, the copy is scoped to the new one, and the migration would report
// success over an empty history. A read error passes, as it does for the
// daemon.
func refuseNodeBitsCollision(ctx context.Context, st *store.Store, opt migrateArgs, stateDir string) error {
	if opt.toSQLite {
		return nil
	}
	other, clash, err := st.NodeBitsCollision(ctx)
	if err != nil || !clash {
		return nil
	}
	label := other.Label
	if label == "" {
		label = other.ID
	}
	return fmt.Errorf("this node's id bits collide with node %s (%s) in the shared database, so ids minted here "+
		"could equal that machine's; nothing was copied, and the daemon would refuse to start here too.\n"+
		"Do not simply move %s aside and re-run: this machine's local history stays filed under its current id, "+
		"so the migration would copy none of it. Regenerate the id on a machine with no history to lose instead",
		label, other.ID, filepath.Join(stateDir, store.NodeIDFile))
}

// destinationNotEmptyError explains a copy refused because the local file it
// goes into already has history.
func destinationNotEmptyError(err error) error {
	return fmt.Errorf("%w.\nThe copy re-allocates every id, so running it twice would duplicate every row\n"+
		"rather than merging. Start from an empty destination, or pass --force if you\n"+
		"have decided the duplication is acceptable (the backup above is the way back)", err)
}

// pausedMigrateNote is the report's account of what database.sync_paused
// did and did not keep off the wire. It names the schema check's pull because
// that pull happens whatever the pause says (see runMigrate), and an operator on
// a metered link told "nothing was pulled or pushed" would be told something
// untrue.
func pausedMigrateNote(opt migrateArgs) string {
	skipped := "the pull before copying out of the shared database was skipped, so the copy used\n" +
		"the local replica as it stands"
	if !opt.toSQLite {
		skipped = "the push after copying in was skipped, so the copy sits in the local replica\n" +
			"until the first push after the pause is lifted"
	}
	return "\ndatabase.sync_paused is on: " + skipped + ".\n" +
		"The command still reached Turso Cloud for its schema check, which pulls once (and\n" +
		"pushes if this node had to migrate the shared schema).\n"
}
