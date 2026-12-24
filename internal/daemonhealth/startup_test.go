package daemonhealth

import (
	"strings"
	"testing"
	"time"
)

func TestStartupProgressLine(t *testing.T) {
	for _, tc := range []struct {
		p    StartupProgress
		want string
	}{
		{StartupProgress{Step: StartupConnecting}, "step 1 of 4, checking the shared database"},
		{StartupProgress{Step: StartupCopying, Done: 12300, Total: 27412},
			"step 2 of 4, copying the shared database to this machine: 44% (12,300 of 27,412 rows)"},
		{StartupProgress{Step: "a later build's step"}, "getting ready"},
		{StartupProgress{}, "getting ready"},
	} {
		if got := tc.p.Line(); got != tc.want {
			t.Errorf("Line(%+v) = %q, want %q", tc.p, got, tc.want)
		}
	}
}

func TestUploadIsShownOnlyWhileALargeBacklogMoves(t *testing.T) {
	base := FleetSyncHealth{Engine: EngineLibSQL, Bootstrapped: true, PendingOps: 600, UploadTotal: 2400}
	for _, tc := range []struct {
		name string
		edit func(*FleetSyncHealth)
		want bool
	}{
		{"moving", func(*FleetSyncHealth) {}, true},
		{"done", func(f *FleetSyncHealth) { f.PendingOps = 0 }, false},
		{"everyday changes", func(f *FleetSyncHealth) { f.PendingOps, f.UploadTotal = 5, 30 }, false},
		{"paused", func(f *FleetSyncHealth) { f.Paused = true }, false},
		{"failing", func(f *FleetSyncHealth) { f.LastError = "HTTP 503" }, false},
	} {
		f := base
		tc.edit(&f)
		sent, total, ok := f.Upload()
		if ok != tc.want || ok && (sent != 1800 || total != 2400) {
			t.Errorf("%s: Upload = %d of %d, %v; want %v", tc.name, sent, total, ok, tc.want)
		}
		if got := strings.Contains(f.Line(time.Now()), "uploading: 75%"); got != tc.want {
			t.Errorf("%s: Line = %q", tc.name, f.Line(time.Now()))
		}
	}
}

func TestGroupDigits(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -1000: "-1,000"} {
		if got := GroupDigits(n); got != want {
			t.Errorf("GroupDigits(%d) = %q, want %q", n, got, want)
		}
	}
}
