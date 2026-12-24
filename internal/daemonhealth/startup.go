package daemonhealth

import (
	"fmt"
	"strconv"
	"strings"
)

// StartupStep is what a daemon on a shared database is doing before it can
// watch anything.
type StartupStep string

// The steps, in order.
const (
	StartupConnecting StartupStep = "connecting"
	StartupCopying    StartupStep = "copying"
	StartupSaving     StartupStep = "saving"
	StartupImporting  StartupStep = "importing"
)

var startupSteps = []struct {
	step  StartupStep
	label string
}{
	{StartupConnecting, "checking the shared database"},
	{StartupCopying, "copying the shared database to this machine"},
	{StartupSaving, "saving the copy"},
	{StartupImporting, "adding this machine's own history"},
}

// StartupProgress is how far that is. Its absence from a health record means
// the daemon is up, so a reader waiting for one must look for it.
type StartupProgress struct {
	Step StartupStep `json:"step"`
	// Done and Total count rows; Total is 0 when the step has nothing to count.
	Done  int64 `json:"done,omitempty"`
	Total int64 `json:"total,omitempty"`
}

// StepNumber is the step's place among steps; 0 for one this build does not know.
func (p StartupProgress) StepNumber() (n, steps int) {
	for i, s := range startupSteps {
		if s.step == p.Step {
			return i + 1, len(startupSteps)
		}
	}
	return 0, len(startupSteps)
}

// After reports that p is further along than o.
func (p StartupProgress) After(o StartupProgress) bool {
	pn, _ := p.StepNumber()
	on, _ := o.StepNumber()
	return pn > on || pn == on && p.Done > o.Done
}

// Label says what the step does.
func (p StartupProgress) Label() string {
	if n, _ := p.StepNumber(); n > 0 {
		return startupSteps[n-1].label
	}
	return "getting ready"
}

// Percent is how much of the step is done; ok is false when that is not known.
func (p StartupProgress) Percent() (percent int, ok bool) {
	return percentOf(p.Done, p.Total)
}

// Rows renders the counts, or "" without any.
func (p StartupProgress) Rows() string {
	if p.Total <= 0 {
		return ""
	}
	return GroupDigits(p.Done) + " of " + GroupDigits(p.Total) + " rows"
}

// Line renders the progress as one line.
func (p StartupProgress) Line() string {
	line := p.Label()
	if n, steps := p.StepNumber(); n > 0 {
		line = fmt.Sprintf("step %d of %d, %s", n, steps, line)
	}
	if percent, ok := p.Percent(); ok {
		line += fmt.Sprintf(": %d%% (%s)", percent, p.Rows())
	}
	return line
}

// uploadShownFrom is the backlog from which an upload is worth a progress bar.
// Everyday changes go in far smaller lots.
const uploadShownFrom = 200

// Upload is how much of a large backlog of local changes has been sent; ok is
// false when there is none, or when it is not moving (paused or failing), which
// the state line covers.
func (f *FleetSyncHealth) Upload() (sent, total int64, ok bool) {
	if f == nil || f.Paused || f.Degraded() || f.PendingOps <= 0 || f.UploadTotal < uploadShownFrom {
		return 0, 0, false
	}
	return max(0, f.UploadTotal-f.PendingOps), f.UploadTotal, true
}

func percentOf(done, total int64) (percent int, ok bool) {
	if total <= 0 {
		return 0, false
	}
	return int(min(100, max(0, done)*100/total)), true
}

// GroupDigits renders n with thousands separators.
func GroupDigits(n int64) string {
	s := strconv.FormatInt(n, 10)
	sign := ""
	if n < 0 {
		sign, s = "-", s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return sign + b.String()
}
