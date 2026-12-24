//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/cli"
	"github.com/0xGosu/herdr-auto-pilot/internal/config"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemonhealth"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/libsqlreplica"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/sqlbridge"
)

func startingPaths(t *testing.T) config.Paths {
	t.Helper()
	paths := config.Paths{ConfigDir: t.TempDir(), StateDir: t.TempDir()}
	if err := os.WriteFile(paths.File(), []byte("[database]\nengine = \"libsql\"\nlibsql_url = \"http://127.0.0.1:1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return paths
}

func waitForStartup(t *testing.T, paths config.Paths, what string, ok func(daemonhealth.Health) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h, found := daemonhealth.Read(paths.StateDir)
		if found && ok(h) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never reached the health file: %+v", what, h)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestAStartingDaemonSaysHowFarItIs: until its store is served, every other hap
// process can only be told to wait — and used to be told to start the daemon
// that was already starting.
func TestAStartingDaemonSaysHowFarItIs(t *testing.T) {
	paths := startingPaths(t)
	ask := func() error {
		t.Helper()
		st, err := openProcessStore(paths)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		return st.Ping(t.Context())
	}
	var starting *sqlbridge.StartingError
	if err := ask(); !errors.Is(err, sqlbridge.ErrStoreUnavailable) || errors.As(err, &starting) {
		t.Fatalf("with no daemon: %v, want the plain ErrStoreUnavailable", err)
	}

	holdDaemonLock(t, paths, fmt.Sprintf("%d\nv1\n/bin/hap\n", os.Getpid()))
	if err := ask(); !errors.As(err, &starting) {
		t.Fatalf("before its first record: %v, want a StartingError", err)
	}

	r := newStartupReporter(paths, "libsql")
	t.Cleanup(r.close)
	r.seed(libsqlreplica.SeedProgress{Phase: libsqlreplica.SeedCopying, Done: 450, Total: 1000})
	waitForStartup(t, paths, "the copy", func(h daemonhealth.Health) bool { return h.Startup != nil && h.Startup.Done == 450 })
	err := ask()
	if !errors.As(err, &starting) || !strings.Contains(err.Error(), "45%") {
		t.Fatalf("mid-copy: %v, want a StartingError with the progress", err)
	}
	if !errors.Is(err, sqlbridge.ErrStoreUnavailable) {
		t.Error("a StartingError is no longer an ErrStoreUnavailable")
	}

	// Up, by its own record, and still not reachable: that one is a fault.
	r.release()
	if err := daemonhealth.Write(paths.StateDir, daemonhealth.Health{PID: os.Getpid(), HeartbeatAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := ask(); errors.As(err, &starting) {
		t.Fatalf("a daemon that is up reads as starting: %v", err)
	}
}

// TestAFailingStartKeepsItsError: each retry begins by connecting again, which
// must not hide why the last one failed or restart the clock that turns a cold
// start into a broken install.
func TestAFailingStartKeepsItsError(t *testing.T) {
	paths := startingPaths(t)
	r := newStartupReporter(paths, "libsql")
	t.Cleanup(r.close)
	r.fail(errors.New("no route to host"))
	r.seed(libsqlreplica.SeedProgress{Phase: libsqlreplica.SeedConnecting})
	var first time.Time
	waitForStartup(t, paths, "the failure", func(h daemonhealth.Health) bool {
		if h.FleetSync == nil || h.Startup == nil {
			return false
		}
		first = h.FleetSync.FirstFailureAt
		return h.FleetSync.LastError == "no route to host" && !h.FleetSync.Bootstrapped
	})
	r.seed(libsqlreplica.SeedProgress{Phase: libsqlreplica.SeedSaving, Total: 10})
	waitForStartup(t, paths, "the retry", func(h daemonhealth.Health) bool {
		return h.Startup != nil && h.Startup.Step == daemonhealth.StartupSaving && h.FleetSync != nil
	})
	r.step(daemonhealth.StartupProgress{Step: daemonhealth.StartupImporting})
	waitForStartup(t, paths, "the recovery", func(h daemonhealth.Health) bool { return h.FleetSync == nil })
	r.fail(errors.New("again"))
	waitForStartup(t, paths, "the second failure", func(h daemonhealth.Health) bool {
		return h.FleetSync != nil && h.FleetSync.ConsecutiveFailures == 2 && h.FleetSync.FirstFailureAt.Equal(first)
	})
}

// TestReleasingTheRecordLeavesItStarting: the daemon is not built yet when its
// store is served, and one that then fails must not have read as healthy.
func TestReleasingTheRecordLeavesItStarting(t *testing.T) {
	paths := startingPaths(t)
	r := newStartupReporter(paths, "libsql")
	r.release()
	if h, ok := daemonhealth.Read(paths.StateDir); !ok || h.Startup == nil {
		t.Fatalf("after release: %+v, %v; want the start still on record", h, ok)
	}
	r.step(daemonhealth.StartupProgress{Step: daemonhealth.StartupCopying, Total: 9}) // a later re-seed
	time.Sleep(2 * startupWriteEvery)
	if h, _ := daemonhealth.Read(paths.StateDir); h.Startup == nil || h.Startup.Total != 0 {
		t.Fatalf("a released reporter still writes: %+v", h.Startup)
	}
	r.close()
	if _, ok := daemonhealth.Read(paths.StateDir); ok {
		t.Fatal("close left the record of a start that is over")
	}
}

// TestRestartWaitsForAStartThatMoves: a first start on a shared database
// outlasts the confirmation wait, and was reported as a failure for it.
func TestRestartWaitsForAStartThatMoves(t *testing.T) {
	paths := startingPaths(t)
	holdDaemonLock(t, paths, "5150\nv1\n/bin/hap\n")
	since := time.Now().Add(-time.Second)
	write := func(p *daemonhealth.StartupProgress) {
		if err := daemonhealth.Write(paths.StateDir, daemonhealth.Health{PID: 5150, HeartbeatAt: time.Now(), Startup: p}); err != nil {
			t.Error(err)
		}
	}
	const wait = 1500 * time.Millisecond
	write(&daemonhealth.StartupProgress{Step: daemonhealth.StartupCopying, Total: 6})

	begun := time.Now()
	if _, ok := awaitDaemonHealth(t.Context(), paths, 0, since, wait, noProgress); ok {
		t.Fatal("a daemon that is still starting was confirmed healthy")
	}
	if took := time.Since(begun); took > 4*wait {
		t.Fatalf("a start that does not move was waited for %v", took)
	}

	go func() {
		for i := range int64(6) {
			time.Sleep(wait / 3)
			write(&daemonhealth.StartupProgress{Step: daemonhealth.StartupCopying, Done: i + 1, Total: 6})
		}
		write(nil)
	}()
	var out strings.Builder
	if pid, ok := awaitDaemonHealth(t.Context(), paths, 0, since, wait, startupPrinter(&out)); !ok || pid != 5150 {
		t.Fatalf("a start that kept moving was given up on (%d, %v):\n%s", pid, ok, out.String())
	}
	if n := strings.Count(out.String(), "starting: step 2 of 4"); n < 2 || n > 5 {
		t.Errorf("printed %d progress lines, want one per quarter:\n%s", n, out.String())
	}
}

func TestRestartNamesAStuckStart(t *testing.T) {
	paths := startingPaths(t)
	var out strings.Builder
	err := restartWith(t.Context(), paths, &out, func(int) error { return nil }, func() error {
		holdDaemonLock(t, paths, "5150\nv1\n/bin/hap\n")
		return daemonhealth.Write(paths.StateDir, daemonhealth.Health{PID: 5150, HeartbeatAt: time.Now(),
			Startup:   &daemonhealth.StartupProgress{Step: daemonhealth.StartupConnecting},
			FleetSync: &daemonhealth.FleetSyncHealth{Engine: "libsql", LastError: "HTTP 401"}})
	}, func(int, time.Time) (int, bool) { return 0, false })
	if !errors.Is(err, cli.ErrUnhealthy) {
		t.Fatalf("err = %v, want ErrUnhealthy", err)
	}
	for _, want := range []string{"still starting", "HTTP 401", "in the background"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
}

// TestRestartStopsWaitingWhenInterrupted: the wait has no bound of its own while
// a start keeps moving, and Ctrl+C reaches it only through the context.
func TestRestartStopsWaitingWhenInterrupted(t *testing.T) {
	paths := startingPaths(t)
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(100*time.Millisecond, cancel)
	var out strings.Builder
	err := restartWith(ctx, paths, &out, func(int) error { return nil }, func() error { return nil },
		func(pid int, since time.Time) (int, bool) {
			return awaitDaemonHealth(ctx, paths, pid, since, time.Minute, noProgress)
		})
	if !errors.Is(err, cli.ErrUnhealthy) || !strings.Contains(out.String(), "carries on in the background") {
		t.Fatalf("err = %v, printed:\n%s", err, out.String())
	}
}

// TestRestartGivesUpOnAStartThatFailsInCircles: each attempt moves, so progress
// alone would keep the wait going forever.
func TestRestartGivesUpOnAStartThatFailsInCircles(t *testing.T) {
	paths := startingPaths(t)
	holdDaemonLock(t, paths, "5150\nv1\n/bin/hap\n")
	since := time.Now().Add(-time.Second)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for i := int64(0); ctx.Err() == nil; i++ {
			if err := daemonhealth.Write(paths.StateDir, daemonhealth.Health{PID: 5150, HeartbeatAt: time.Now(),
				Startup:   &daemonhealth.StartupProgress{Step: daemonhealth.StartupCopying, Done: i % 3, Total: 6},
				FleetSync: &daemonhealth.FleetSyncHealth{Engine: "libsql", LastError: "HTTP 500"}}); err != nil {
				t.Error(err)
			}
			time.Sleep(250 * time.Millisecond)
		}
	}()
	if _, ok := awaitDaemonHealth(ctx, paths, 0, since, 1500*time.Millisecond, noProgress); ok || ctx.Err() != nil {
		t.Errorf("confirmed %v, interrupted %v; want it to give up by itself", ok, ctx.Err())
	}
	cancel()
	<-stopped
}

// TestRestartOutwaitsASilentStep: a step may have nothing to report for longer
// than the confirmation wait, and only a failure makes that a bad sign.
func TestRestartOutwaitsASilentStep(t *testing.T) {
	const wait = time.Second
	for _, tc := range []struct {
		name string
		sync *daemonhealth.FleetSyncHealth
		want bool
	}{
		{"nothing wrong", nil, true},
		{"failing", &daemonhealth.FleetSyncHealth{Engine: "libsql", LastError: "HTTP 401"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			paths := startingPaths(t)
			holdDaemonLock(t, paths, "5150\nv1\n/bin/hap\n")
			since := time.Now().Add(-time.Second)
			if err := daemonhealth.Write(paths.StateDir, daemonhealth.Health{PID: 5150, HeartbeatAt: time.Now(),
				Startup: &daemonhealth.StartupProgress{Step: daemonhealth.StartupConnecting}, FleetSync: tc.sync}); err != nil {
				t.Fatal(err)
			}
			up := time.AfterFunc(2*wait, func() {
				_ = daemonhealth.Write(paths.StateDir, daemonhealth.Health{PID: 5150, HeartbeatAt: time.Now()})
			})
			defer up.Stop()
			if _, ok := awaitDaemonHealth(t.Context(), paths, 0, since, wait, noProgress); ok != tc.want {
				t.Errorf("confirmed = %v, want %v", ok, tc.want)
			}
		})
	}
}
