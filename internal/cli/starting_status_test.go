package cli_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/buildinfo"
	"github.com/0xGosu/herdr-auto-pilot/internal/cli"
	"github.com/0xGosu/herdr-auto-pilot/internal/daemonhealth"
	"github.com/0xGosu/herdr-auto-pilot/internal/store"
	"github.com/0xGosu/herdr-auto-pilot/internal/store/sqlbridge"
)

// TestStatusOfAStartingDaemon: `hap status` is where every message about a slow
// start sends the operator, and it used to print only the store's error.
func TestStatusOfAStartingDaemon(t *testing.T) {
	app, _ := testApp(t)
	st, err := store.OpenDB(sqlbridge.OpenDB(&sqlbridge.DialConnector{Path: filepath.Join(t.TempDir(), "none.sock")}),
		store.Options{NodeID: "aaaaaaaaaaaaaaaa", Engine: store.EngineLibSQL, IDs: store.NewTimeOrderedIDs(1, nil)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	app.Store = st // nothing is served yet
	app.DaemonInfo = func() (bool, int, string) { return true, os.Getpid(), buildinfo.Version }
	write := func(h daemonhealth.Health) {
		h.PID, h.HeartbeatAt, h.StartedAt = os.Getpid(), time.Now(), time.Now().Add(-8*time.Second)
		if err := daemonhealth.Write(app.StateDir, h); err != nil {
			t.Fatal(err)
		}
	}
	write(daemonhealth.Health{Startup: &daemonhealth.StartupProgress{Step: daemonhealth.StartupCopying, Done: 1, Total: 4}})
	out, err := run(t, app, "status")
	if !errors.Is(err, cli.ErrUnhealthy) {
		t.Fatalf("err = %v, want ErrUnhealthy: nothing is watched yet", err)
	}
	for _, want := range []string{"starting", "8s so far", "step 2 of 4", "25% (1 of 4 rows)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// The control: a daemon that is up has no such excuse.
	write(daemonhealth.Health{})
	if _, err := run(t, app, "status"); err == nil || errors.Is(err, cli.ErrUnhealthy) {
		t.Errorf("a store error under a running daemon came out as %v", err)
	}
}
