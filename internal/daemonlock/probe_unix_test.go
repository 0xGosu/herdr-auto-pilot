//go:build !windows

package daemonlock

import (
	"os"
	"syscall"
	"testing"

	"github.com/0xGosu/herdr-auto-pilot/internal/config"
)

// TestAProbeIsNotTakenForADaemon: a front end probes from several reads at once,
// and one that met another used to report the pid the last daemon left behind.
func TestAProbeIsNotTakenForADaemon(t *testing.T) {
	paths := config.Paths{StateDir: t.TempDir()}
	l, err := Acquire(paths)
	if err != nil {
		t.Fatal(err)
	}
	if running, pid, _ := Info(paths); !running || pid != os.Getpid() {
		t.Fatalf("a held lock reads as %v, pid %d", running, pid)
	}
	l.Release()

	probe, err := os.Open(lockPath(paths))
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	if err := syscall.Flock(int(probe.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if running, pid, _ := Info(paths); running {
		t.Errorf("another probe reads as a running daemon (pid %d)", pid)
	}
}
