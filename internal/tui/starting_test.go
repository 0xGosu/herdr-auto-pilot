package tui

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/daemonhealth"
	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
)

// startingApp is a front end whose daemon holds the lock, with h as its record.
func startingApp(t *testing.T, h daemonhealth.Health) *frontend.App {
	t.Helper()
	app := loadingApp(t)
	app.DaemonInfo = func() (bool, int, string) { return true, os.Getpid(), "v1" }
	h.PID, h.HeartbeatAt = os.Getpid(), time.Now()
	if h.StartedAt.IsZero() {
		h.StartedAt = time.Now().Add(-8 * time.Second)
	}
	if err := daemonhealth.Write(app.StateDir, h); err != nil {
		t.Fatal(err)
	}
	return app
}

func refreshed(t *testing.T, app *frontend.App) Model {
	t.Helper()
	m := New(context.Background(), app)
	m.width, m.height = 120, 30
	upd, _ := m.Update(m.refresh()())
	return upd.(Model)
}

// TestAStartingDaemonIsAProgressBarNotAnError: a first start copies the whole
// shared database before it serves anything, and `hap tui` opened meanwhile
// showed a store error over tabs that said the herd was empty.
func TestAStartingDaemonIsAProgressBarNotAnError(t *testing.T) {
	app := startingApp(t, daemonhealth.Health{Startup: &daemonhealth.StartupProgress{
		Step: daemonhealth.StartupCopying, Done: 5000, Total: 10000}})
	m := refreshed(t, app)
	view := m.View()
	for _, want := range []string{"hap is starting", "step 2 of 4", "████████████░░░░░░░░░░░░  50%", "5,000 of 10,000 rows", "8s", "press q"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in:\n%s", want, view)
		}
	}
	for _, wrong := range []string{"error:", "no agents detected", "● running"} {
		if strings.Contains(view, wrong) {
			t.Errorf("%q in:\n%s", wrong, view)
		}
	}
	if got := m.refreshInterval(time.Now()); got != startupPollInterval {
		t.Errorf("polls every %v while starting, want %v", got, startupPollInterval)
	}

	// Something open over the lists keeps its place; the progress takes one line.
	m.detail = &detailView{title: "a record", lines: []string{"its text"}}
	if view := m.View(); !strings.Contains(view, "its text") || !strings.Contains(view, "50%") || strings.Contains(view, "error:") {
		t.Errorf("an open detail while starting:\n%s", view)
	}
	m.detail = nil

	// And it opens by itself.
	if err := daemonhealth.Write(app.StateDir, daemonhealth.Health{PID: os.Getpid(), HeartbeatAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	upd, _ := m.Update(m.refresh()())
	if view := upd.(Model).View(); strings.Contains(view, "starting") || !strings.Contains(view, "no agents detected") {
		t.Errorf("once started:\n%s", view)
	}
}

// TestAnErrorOfTheStoreItselfIsNotHiddenByAStart: a daemon with no record yet
// reads as starting under every engine, and a front end that opens the database
// itself does not wait for it.
func TestAnErrorOfTheStoreItselfIsNotHiddenByAStart(t *testing.T) {
	app := loadingApp(t)
	app.DaemonInfo = func() (bool, int, string) { return true, os.Getpid(), "v1" }
	msg := refreshed(t, app).data
	msg.err = errors.New("database disk image is malformed")
	upd, _ := New(context.Background(), app).Update(msg)
	if view := upd.(Model).View(); !strings.Contains(view, "error: database disk image is malformed") {
		t.Errorf("the error is gone:\n%s", view)
	}
}

// TestAFailingStartShowsWhy: a start that is only being retried still has a
// reason, and it is what the operator has to act on.
func TestAFailingStartShowsWhy(t *testing.T) {
	m := refreshed(t, startingApp(t, daemonhealth.Health{
		Startup: &daemonhealth.StartupProgress{Step: daemonhealth.StartupConnecting},
		FleetSync: &daemonhealth.FleetSyncHealth{Engine: "libsql", LastError: "HTTP 401 unauthorized",
			FirstFailureAt: time.Now().Add(-time.Second)}}))
	view := m.View()
	for _, want := range []string{"hap is starting", "HTTP 401 unauthorized", "not monitoring yet"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in:\n%s", want, view)
		}
	}
}

// TestAnErrorFromARunningDaemonStaysAnError: the control.
func TestAnErrorFromARunningDaemonStaysAnError(t *testing.T) {
	m := refreshed(t, startingApp(t, daemonhealth.Health{}))
	msg := m.data
	msg.err = errors.New("disk I/O error")
	upd, _ := m.Update(msg)
	if view := upd.(Model).View(); !strings.Contains(view, "error: disk I/O error") {
		t.Errorf("the error is gone:\n%s", view)
	}
}

func TestALargeUploadIsAProgressBar(t *testing.T) {
	h := daemonhealth.Health{FleetSync: &daemonhealth.FleetSyncHealth{Engine: "libsql", Bootstrapped: true,
		PendingOps: 1500, UploadTotal: 2000}}
	m := refreshed(t, startingApp(t, h))
	if view := m.View(); !strings.Contains(view, "██████░░░░░░░░░░░░░░░░░░ 25%  500 of 2,000") {
		t.Errorf("no upload progress in:\n%s", view)
	}
	with := m.chromeRows()
	m.data.daemonHealth.FleetSyncUpload = nil
	if m.chromeRows() != with-1 {
		t.Error("the upload line is not counted, so the list runs past the pane")
	}
}
