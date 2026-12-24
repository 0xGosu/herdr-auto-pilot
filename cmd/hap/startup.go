package main

import (
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/buildinfo"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemonhealth"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemonlock"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsqlreplica"
)

const (
	// startupWriteEvery is how often a changed progress reaches the health file.
	startupWriteEvery = 300 * time.Millisecond
	// startupBeatEvery is how often an unchanged one is written again, so a slow
	// request does not read as a hung daemon (daemonhealth.StaleAfter).
	startupBeatEvery = 5 * time.Second
)

// startupReporter owns the health record from the moment the daemon holds the
// lock until its store is served: opening a shared database can take minutes,
// and without a record every front end could only say the daemon is unreachable.
// It is written by one goroutine, which has stopped when release or close
// returns, so the daemon's own heartbeat never competes with it.
//
// A nil reporter reports nothing (tests).
type startupReporter struct {
	stateDir string
	engine   string

	mu           sync.Mutex
	health       daemonhealth.Health
	firstFailure time.Time
	attempts     int
	changed      bool

	once    sync.Once
	stop    chan struct{}
	stopped chan struct{}
}

func newStartupReporter(paths config.Paths, engine string) *startupReporter {
	r := &startupReporter{stateDir: paths.StateDir, engine: engine,
		stop: make(chan struct{}), stopped: make(chan struct{}),
		health: daemonhealth.Health{PID: os.Getpid(), Version: buildinfo.Version, StartedAt: time.Now(),
			Embedder: daemonhealth.EmbedderStarting,
			Startup:  &daemonhealth.StartupProgress{Step: daemonhealth.StartupConnecting}}}
	r.write()
	go r.run()
	return r
}

func (r *startupReporter) run() {
	defer close(r.stopped)
	tick := time.NewTicker(startupWriteEvery)
	defer tick.Stop()
	last := time.Now()
	for {
		select {
		case <-r.stop:
			return
		case now := <-tick.C:
			r.mu.Lock()
			due := r.changed || now.Sub(last) >= startupBeatEvery
			r.mu.Unlock()
			if due {
				last = now
				r.write()
			}
		}
	}
}

func (r *startupReporter) write() {
	r.mu.Lock()
	r.changed = false
	r.health.HeartbeatAt = time.Now()
	h := r.health
	r.mu.Unlock()
	if err := daemonhealth.Write(r.stateDir, h); err != nil {
		slog.Debug("startup progress write failed", "error", err)
	}
}

// step records progress. A failure stays on record until the copy is in: an
// attempt that always fails near its end would otherwise look healthy for most
// of every retry.
func (r *startupReporter) step(p daemonhealth.StartupProgress) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if p.Step == daemonhealth.StartupImporting {
		r.health.FleetSync = nil
	}
	r.health.Startup = &p
	r.changed = true
}

// seed is step for the libsql replica's progress.
func (r *startupReporter) seed(p libsqlreplica.SeedProgress) {
	steps := map[libsqlreplica.SeedPhase]daemonhealth.StartupStep{
		libsqlreplica.SeedConnecting: daemonhealth.StartupConnecting,
		libsqlreplica.SeedCopying:    daemonhealth.StartupCopying,
		libsqlreplica.SeedSaving:     daemonhealth.StartupSaving,
	}
	r.step(daemonhealth.StartupProgress{Step: steps[p.Phase], Done: p.Done, Total: p.Total})
}

// fail records a failed attempt that will be retried, and says since when they
// have been failing. The wait is unbounded and nothing is monitored during it,
// so the front ends must be able to tell a cold start from an install that will
// never come up (frontend.DaemonHealth).
func (r *startupReporter) fail(err error) (waiting time.Duration) {
	if r == nil {
		return 0
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.firstFailure.IsZero() {
		r.firstFailure = now
	}
	r.attempts++
	r.health.Startup = &daemonhealth.StartupProgress{Step: daemonhealth.StartupConnecting}
	r.health.FleetSync = &daemonhealth.FleetSyncHealth{Engine: r.engine, LastError: err.Error(), LastErrorAt: now,
		FirstFailureAt: r.firstFailure, ConsecutiveFailures: r.attempts}
	r.changed = true
	return now.Sub(r.firstFailure).Round(time.Second)
}

// release hands the record over to the daemon, whose first heartbeat replaces
// it. Until then it still says "starting": a daemon that fails to build must not
// have been reported healthy.
func (r *startupReporter) release() {
	r.once.Do(func() { close(r.stop) })
	<-r.stopped
}

// close withdraws the record, for a start that never got that far.
func (r *startupReporter) close() {
	r.release()
	_ = daemonhealth.Remove(r.stateDir)
}

// startingStatus says what the running daemon is still doing before it serves
// the store, or "" when it is not starting. A daemon that has written no record
// yet, or is on its way out, holds the lock too: it is starting as far as a
// caller who should try again is concerned.
func startingStatus(paths config.Paths) string {
	running, pid, _ := daemonlock.Info(paths)
	if !running {
		return ""
	}
	h, ok := daemonhealth.Read(paths.StateDir)
	if !ok || h.PID != pid {
		return daemonhealth.StartupProgress{}.Line()
	}
	if h.Startup == nil {
		return ""
	}
	line := h.Startup.Line()
	if h.FleetSync != nil && h.FleetSync.LastError != "" {
		line += "; the last attempt failed and is being retried: " + h.FleetSync.LastError
	}
	return line
}
