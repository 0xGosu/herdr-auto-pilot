package cli_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/cli"
	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
	"github.com/0xGosu/herdr-auto-pilot/internal/streamlog"
	"github.com/0xGosu/herdr-auto-pilot/internal/testutil"
)

// orchestratorStreamApp is streamApp for a command the orchestrator runs: the
// only author whose watches move the acknowledged position.
func orchestratorStreamApp(t *testing.T) (*frontend.App, *streamlog.Log) {
	t.Helper()
	app, log := streamApp(t)
	app.Author = domain.OrchestratorAuthor
	return app, log
}

// appendMode appends an agent.mode event, asking for a promotion or not.
func appendMode(t *testing.T, log *streamlog.Log, asks bool) int64 {
	t.Helper()
	fields := []domain.StreamField{domain.StreamStr("agent", "calm-pika"), domain.StreamStr("mode", "manual")}
	if asks {
		fields = append(fields, domain.StreamStr("promote", "auto"))
	}
	seq, err := log.Append(t.Context(), domain.StreamEvent{
		Kind: domain.StreamAgentMode, Author: "daemon", At: time.Now(), Fields: fields})
	if err != nil {
		t.Fatal(err)
	}
	return seq
}

// onceRun is a --once watch running in the background.
type onceRun struct {
	out    *syncBuffer
	cancel context.CancelFunc
	done   chan error
}

func startOnce(t *testing.T, app *frontend.App, args ...string) *onceRun {
	t.Helper()
	t.Cleanup(cli.SetStreamPollInterval(5 * time.Millisecond))
	ctx, cancel := context.WithCancel(t.Context())
	r := &onceRun{out: &syncBuffer{}, cancel: cancel, done: make(chan error, 1)}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		r.done <- cli.Run(ctx, app, r.out, "stream", append([]string{"orchestrator", "--once"}, args...))
	}()
	// Before the poll interval is restored, which the run still reads.
	t.Cleanup(func() { cancel(); <-finished })
	return r
}

func (r *onceRun) wait(t *testing.T) (string, error) {
	t.Helper()
	select {
	case err := <-r.done:
		return r.out.String(), err
	case <-time.After(testutil.Scale(5 * time.Second)):
		t.Fatalf("the --once watch never returned; output:\n%s", r.out.String())
		return "", nil
	}
}

// returnsWith runs a --once watch to its end and returns its output.
func returnsWith(t *testing.T, app *frontend.App, args ...string) string {
	t.Helper()
	got, err := startOnce(t, app, args...).wait(t)
	if err != nil {
		t.Fatalf("--once %v returned %v:\n%s", args, err, got)
	}
	return got
}

// waitForStart waits until a watch the orchestrator started at the head has
// recorded that head. With --quiet nothing else shows it is up, and an event
// appended before that is one it rightly never prints.
func waitForStart(t *testing.T, log *streamlog.Log) {
	t.Helper()
	deadline := time.Now().Add(testutil.Scale(5 * time.Second))
	for {
		if _, ok, err := log.Acknowledged(t.Context()); err == nil && ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the watch recorded no starting position")
		}
		time.Sleep(time.Millisecond)
	}
}

func shortBurst(t *testing.T) {
	t.Helper()
	t.Cleanup(cli.SetStreamBurst(40*time.Millisecond, time.Minute))
}

func TestStreamOnceReturnsAfterASingleEvent(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	r := startOnce(t, app)
	waitForOutput(t, r.out, "# hap stream orchestrator head=0 floor=0\n")
	time.Sleep(100 * time.Millisecond) // longer than the burst window
	select {
	case err := <-r.done:
		t.Fatalf("the opening line alone ended the watch (%v)", err)
	default:
	}
	appendEvent(t, log, domain.StreamFSPOn, time.Now())
	got, err := r.wait(t)
	if err != nil {
		t.Fatal(err)
	}
	if lines := eventLines(got); len(lines) != 1 || !strings.HasPrefix(lines[0], "1 ") {
		t.Fatalf("events = %q, want just seq 1", lines)
	}
	if !strings.HasSuffix(got, "# next resume=1 events_last_hour=1 watch=background\n") {
		t.Fatalf("the last line does not say how to go on:\n%s", got)
	}
}

func TestStreamOnceCollectsABurst(t *testing.T) {
	t.Cleanup(cli.SetStreamBurst(testutil.Scale(time.Second), time.Minute))
	app, log := orchestratorStreamApp(t)
	r := startOnce(t, app, "--quiet")
	waitForStart(t, log)
	for i := range 3 {
		appendEvent(t, log, domain.StreamTaskUpdated, time.Now())
		waitForOutput(t, r.out, fmt.Sprintf("%d ", i+1))
		time.Sleep(20 * time.Millisecond) // separate reads, one burst
	}
	got, err := r.wait(t)
	if err != nil {
		t.Fatal(err)
	}
	if lines := eventLines(got); len(lines) != 3 {
		t.Fatalf("a burst of 3 came back as %q", lines)
	}
	if strings.Count(got, "# next ") != 1 || !strings.Contains(got, "resume=3 events_last_hour=3 watch=background") {
		t.Fatalf("one burst is one return:\n%s", got)
	}
}

// TestStreamOnceBoundsATrickle: events that keep coming inside the window must
// not hold the wake-up back for as long as they last. They must KEEP coming
// here: with a single event, a bound that restarted on every line would pass.
func TestStreamOnceBoundsATrickle(t *testing.T) {
	t.Cleanup(cli.SetStreamBurst(time.Hour, testutil.Scale(600*time.Millisecond)))
	app, log := orchestratorStreamApp(t)
	r := startOnce(t, app, "--quiet")
	waitForStart(t, log)
	deadline := time.After(testutil.Scale(5 * time.Second))
	for {
		select {
		case err := <-r.done:
			if lines := eventLines(r.out.String()); err != nil || len(lines) < 2 {
				t.Fatalf("err = %v, events = %q; want a burst cut off while it went on", err, lines)
			}
			return
		case <-deadline:
			t.Fatal("a steady trickle held the wake-up back")
		case <-time.After(10 * time.Millisecond):
			appendEvent(t, log, domain.StreamTaskUpdated, time.Now())
		}
	}
}

// unreadableLog fails every read of new events while failing is set.
type unreadableLog struct {
	*streamlog.Log
	failing atomic.Bool
	reads   atomic.Int32
}

func (l *unreadableLog) Since(ctx context.Context, after int64, limit int) ([]domain.StreamEvent, error) {
	l.reads.Add(1)
	if l.failing.Load() {
		return nil, errors.New("induced read failure")
	}
	return l.Log.Since(ctx, after, limit)
}

// TestStreamOnceGivesUpOnALogItCannotRead: only the exit wakes the reader of a
// --once watch, so one that retried for ever would be deaf and look alive. Not
// ErrStreamNoEvent: "just start it again" is the wrong answer to this one.
func TestStreamOnceGivesUpOnALogItCannotRead(t *testing.T) {
	shortBurst(t)
	t.Cleanup(cli.SetStreamOnceFailLimit(50 * time.Millisecond))
	app, log := orchestratorStreamApp(t)
	broken := &unreadableLog{Log: log}
	broken.failing.Store(true)
	app.Stream = broken
	_, err := startOnce(t, app, "--quiet").wait(t)
	if err == nil || errors.Is(err, cli.ErrStreamNoEvent) || !strings.Contains(err.Error(), "induced read failure") {
		t.Fatalf("err = %v, want the read failure", err)
	}
}

// Control: a failure that passes is ridden out, and an open stream — whose host
// ends it anyway — never gives up.
func TestStreamRidesOutAPassingReadFailure(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	broken := &unreadableLog{Log: log}
	broken.failing.Store(true)
	app.Stream = broken
	r := startOnce(t, app, "--quiet")
	waitForCount(t, &broken.reads, 5)
	appendEvent(t, log, domain.StreamFSPOn, time.Now())
	broken.failing.Store(false)
	if got, err := r.wait(t); err != nil || len(eventLines(got)) != 1 {
		t.Fatalf("err = %v, output:\n%s", err, got)
	}

	t.Cleanup(cli.SetStreamOnceFailLimit(time.Millisecond))
	broken.failing.Store(true)
	out, _ := startStream(t, app, "--quiet", "--resume", "1")
	waitForCount(t, &broken.reads, broken.reads.Load()+10)
	appendEvent(t, log, domain.StreamFSPOff, time.Now())
	broken.failing.Store(false)
	waitForOutput(t, out, "fsp.off")
}

// TestStreamOnceReturnsOnAGapFoundWhileReading: events pruned under a running
// watch are lost just like those pruned before it, and wake the reader too.
func TestStreamOnceReturnsOnAGapFoundWhileReading(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	old := time.Now().Add(-30 * 24 * time.Hour)
	appendEvent(t, log, domain.StreamPauseOn, old)
	appendEvent(t, log, domain.StreamPauseOff, old)
	app.Stream = &pruningLog{Log: log}
	got := returnsWith(t, app, "--quiet", "--resume", "0")
	if !strings.HasPrefix(got, "# gap missed=1..2 ") || !strings.Contains(got, "# next resume=2 ") {
		t.Fatalf("output:\n%s", got)
	}
}

func TestStreamOnceStoppedWithoutAnEventSaysSo(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	rec := &cursorRecordingLog{Log: log}
	app.Stream = rec
	r := startOnce(t, app, "--quiet")
	waitForStart(t, log)
	// Work the reader is never shown moves the cursor and nothing else.
	appendSelfEvent(t, log, domain.StreamTaskUpdated, time.Now())
	waitForCursor(t, rec, appendMode(t, log, false))
	r.cancel()
	got, err := r.wait(t)
	if !errors.Is(err, cli.ErrStreamNoEvent) || !strings.Contains(err.Error(), "--resume 2") {
		t.Fatalf("err = %v, want ErrStreamNoEvent naming where to resume", err)
	}
	if got != "" {
		t.Fatalf("a watch that saw nothing printed:\n%s", got)
	}
}

func TestStreamOnceStoppedMidBurstStillReturnsIt(t *testing.T) {
	t.Cleanup(cli.SetStreamBurst(time.Hour, time.Hour))
	app, log := orchestratorStreamApp(t)
	r := startOnce(t, app, "--quiet")
	waitForStart(t, log)
	appendEvent(t, log, domain.StreamFSPOn, time.Now())
	waitForOutput(t, r.out, "fsp.on")
	r.cancel()
	got, err := r.wait(t)
	if err != nil || !strings.Contains(got, "# next resume=1 ") {
		t.Fatalf("err = %v, output:\n%s", err, got)
	}
}

// TestStreamOnceMissesNothingBetweenTwoRuns: what arrives while no watch runs
// is the next one's first burst, and nothing is handed over twice.
func TestStreamOnceMissesNothingBetweenTwoRuns(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	appendEvent(t, log, domain.StreamPauseOn, time.Now())
	if got := returnsWith(t, app, "--quiet", "--resume", "0"); !strings.Contains(got, "# next resume=1 ") {
		t.Fatalf("first run:\n%s", got)
	}
	appendEvent(t, log, domain.StreamPauseOff, time.Now())
	appendEvent(t, log, domain.StreamFSPOn, time.Now())
	lines := eventLines(returnsWith(t, app, "--quiet", "--resume", "1"))
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "2 ") || !strings.HasPrefix(lines[1], "3 ") {
		t.Fatalf("second run = %q, want seqs 2 and 3", lines)
	}
}

// TestStreamResumeLastRepeatsWhatWasOnlyPrinted: a printed event can be lost on
// its way to the reader, so only a start that names a seq settles it.
func TestStreamResumeLastRepeatsWhatWasOnlyPrinted(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	appendEvent(t, log, domain.StreamPauseOn, time.Now())
	returnsWith(t, app, "--quiet", "--resume", "0")
	for range 2 {
		if lines := eventLines(returnsWith(t, app, "--quiet", "--resume", "last")); len(lines) != 1 || !strings.HasPrefix(lines[0], "1 ") {
			t.Fatalf("--resume last = %q, want the unacknowledged seq 1 again", lines)
		}
	}
	appendEvent(t, log, domain.StreamPauseOff, time.Now())
	returnsWith(t, app, "--quiet", "--resume", "1")
	if lines := eventLines(returnsWith(t, app, "--quiet", "--resume", "last")); len(lines) != 1 || !strings.HasPrefix(lines[0], "2 ") {
		t.Fatalf("after --resume 1, --resume last = %q, want seq 2 alone", lines)
	}
}

// TestStreamResumeLastAfterAnEmptyFirstWatch: the first Monitor starts at the
// head and, with --quiet, never tells the session a seq. `last` must continue
// from that head: not from before it, and not from a later one.
func TestStreamResumeLastAfterAnEmptyFirstWatch(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	appendEvent(t, log, domain.StreamPauseOn, time.Now())
	rec := &cursorRecordingLog{Log: log}
	app.Stream = rec
	out, stop := startStream(t, app, "--quiet")
	waitForCursor(t, rec, 1)
	if err := stop(); err != nil || out.String() != "" {
		t.Fatalf("an empty quiet watch returned %v and printed %q", err, out.String())
	}
	appendEvent(t, log, domain.StreamFSPOn, time.Now())
	if lines := eventLines(returnsWith(t, app, "--quiet", "--resume", "last")); len(lines) != 1 || !strings.HasPrefix(lines[0], "2 ") {
		t.Fatalf("--resume last = %q, want seq 2 alone", lines)
	}
}

// TestStreamOnlyTheOrchestratorAcknowledges: an operator looking at the stream
// must not skip events for the orchestrator.
func TestStreamOnlyTheOrchestratorAcknowledges(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	appendEvent(t, log, domain.StreamPauseOn, time.Now())
	returnsWith(t, app, "--resume", "0")
	appendEvent(t, log, domain.StreamPauseOff, time.Now())
	app.Author = domain.OperatorAuthor
	got := returnsWith(t, app, "--resume", "1")
	if strings.Contains(got, "watch=") {
		t.Errorf("an operator's run was advised on a count it is not part of:\n%s", got)
	}
	// Reading at the head: past the point where a position would be recorded.
	rec := &cursorRecordingLog{Log: log}
	app.Stream = rec
	_, stop := startStream(t, app)
	waitForCursor(t, rec, 2)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if seq, ok, err := log.Acknowledged(t.Context()); err != nil || !ok || seq != 0 {
		t.Fatalf("acknowledged = %d, %v, %v; want the orchestrator's 0", seq, ok, err)
	}
}

// TestStreamResumeLastWithNoPositionSaysSoOnce: the reader is told once and
// surveys; the head is its position from then on. Unrecorded, every `last`
// would reset again and skip what came in between — and an open stream, whose
// output names no seq to resume from, would never get out of it.
func TestStreamResumeLastWithNoPositionSaysSoOnce(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	appendEvent(t, log, domain.StreamPauseOn, time.Now())
	out, stop := startStream(t, app, "--quiet", "--resume", "last")
	waitForOutput(t, out, "# reset resume=last head=1 ")
	waitForStart(t, log)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	appendEvent(t, log, domain.StreamPauseOff, time.Now())
	got := returnsWith(t, app, "--quiet", "--resume", "last")
	if lines := eventLines(got); strings.Contains(got, "# reset") || len(lines) != 1 || !strings.HasPrefix(lines[0], "2 ") {
		t.Fatalf("the second --resume last must continue from the first one's head:\n%s", got)
	}
}

// TestStreamResetRecordsAPositionOnlyWhenThereIsNone: past the head on a fresh
// log is a restarted log; past the head with a position recorded may be a typo,
// and must not skip what the orchestrator has not handled.
func TestStreamResetRecordsAPositionOnlyWhenThereIsNone(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	appendEvent(t, log, domain.StreamPauseOn, time.Now())
	app.Author = domain.OperatorAuthor
	returnsWith(t, app, "--resume", "99")
	if _, ok, _ := log.Acknowledged(t.Context()); ok {
		t.Fatal("an operator's run recorded a position")
	}
	app.Author = domain.OrchestratorAuthor
	for range 2 {
		returnsWith(t, app, "--resume", "99")
		if seq, ok, err := log.Acknowledged(t.Context()); err != nil || !ok || seq != 1 {
			t.Fatalf("acknowledged = %d, %v, %v; want the first reset's head, 1", seq, ok, err)
		}
		appendEvent(t, log, domain.StreamPauseOff, time.Now())
	}
}

// TestStreamEndsWhenItsLogIsReplaced: the old file still reads fine, so nothing
// else would ever end the watch. The control half is every other test here: a
// log left alone is never reported.
func TestStreamEndsWhenItsLogIsReplaced(t *testing.T) {
	for name, once := range map[string]bool{"once": true, "open": false} {
		for _, recreated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/recreated=%v", name, recreated), func(t *testing.T) {
				t.Cleanup(cli.SetStreamGapRecheck(20 * time.Millisecond))
				t.Cleanup(cli.SetStreamPollInterval(5 * time.Millisecond))
				app, log := orchestratorStreamApp(t)
				args := []string{"orchestrator", "--quiet"}
				if once {
					args = append(args, "--once")
				}
				ctx, cancel := context.WithTimeout(t.Context(), testutil.Scale(5*time.Second))
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- cli.Run(ctx, app, &syncBuffer{}, "stream", args) }()
				waitForStart(t, log)
				time.Sleep(100 * time.Millisecond) // several checks of an untouched file
				select {
				case err := <-done:
					t.Fatalf("a log nobody touched ended the watch: %v", err)
				default:
				}
				// All three files: a new database that found the old -shm would
				// truncate it under the watch, which has it mapped (SIGBUS).
				for _, suffix := range []string{"", "-wal", "-shm"} {
					err := os.Rename(log.Path()+suffix, log.Path()+".old"+suffix)
					if err != nil && (suffix == "" || !errors.Is(err, os.ErrNotExist)) {
						t.Fatal(err)
					}
				}
				if recreated {
					fresh := streamlog.InStateDir(app.StateDir)
					t.Cleanup(func() { _ = fresh.Close() })
					appendEvent(t, fresh, domain.StreamFSPOn, time.Now())
				}
				err := <-done
				if err == nil || errors.Is(err, cli.ErrStreamNoEvent) || !strings.Contains(err.Error(), "deleted or replaced") {
					t.Fatalf("err = %v, want the replaced log reported", err)
				}
			})
		}
	}
}

// TestStreamOnceIgnoresFilteredEvents: they neither end the wait nor count as
// a busy herd — and the seq to resume from is past them.
func TestStreamOnceIgnoresFilteredEvents(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	rec := &cursorRecordingLog{Log: log}
	app.Stream = rec
	r := startOnce(t, app, "--quiet")
	waitForStart(t, log)
	waitForCursor(t, rec, appendMode(t, log, false))
	time.Sleep(100 * time.Millisecond)
	if got := r.out.String(); got != "" {
		t.Fatalf("a mode line that asks for nothing woke the reader:\n%s", got)
	}
	appendMode(t, log, true)
	got, err := r.wait(t)
	if err != nil {
		t.Fatal(err)
	}
	if lines := eventLines(got); len(lines) != 1 || !strings.Contains(lines[0], "promote=auto") {
		t.Fatalf("events = %q, want the one asking for a promotion", lines)
	}
	if !strings.Contains(got, "# next resume=2 events_last_hour=1 ") {
		t.Fatalf("the filtered event was counted:\n%s", got)
	}
}

func TestStreamKindsFilter(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	appendEvent(t, log, domain.StreamEscalation, time.Now())
	appendEvent(t, log, domain.StreamPauseOn, time.Now())
	appendMode(t, log, false)
	for spec, want := range map[string]int{"escalation": 1, "agent.mode,pause.*": 2, "*": 3} {
		if lines := eventLines(returnsWith(t, app, "--resume", "0", "--kinds", spec)); len(lines) != want {
			t.Errorf("--kinds %s = %q, want %d lines", spec, lines, want)
		}
	}
	for _, args := range [][]string{{"--kinds", "escalations"}, {"--kinds", ""}, {"--resume", "lats"}, {"--resume", ""}} {
		if _, err := run(t, app, "stream", append([]string{"orchestrator", "--once"}, args...)...); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
}

// TestStreamQuietKeepsLossNotices: --quiet drops the opening line, never the
// two that mean events were lost — and each of those ends a --once watch.
func TestStreamQuietKeepsLossNotices(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	appendEvent(t, log, domain.StreamPauseOn, time.Now().Add(-30*24*time.Hour))
	if _, err := log.Prune(t.Context(), time.Now().Add(-streamlog.Retention)); err != nil {
		t.Fatal(err)
	}
	if got := returnsWith(t, app, "--quiet", "--resume", "0"); !strings.HasPrefix(got, "# gap missed=1..1 ") {
		t.Errorf("gap:\n%s", got)
	}
	if got := returnsWith(t, app, "--quiet", "--resume", "99"); !strings.HasPrefix(got, "# reset resume=99 head=1 ") {
		t.Errorf("reset:\n%s", got)
	}
	if seq, _, _ := log.Acknowledged(t.Context()); seq != 0 {
		t.Errorf("acknowledged = %d: a seq from another log is not a position in this one", seq)
	}
}

// TestStreamWatchSwitchesWithTheHerd walks the whole rule at the CLI: an empty
// Monitor, background watches until the third return, the Monitor again — and
// every event is handed over exactly once.
func TestStreamWatchSwitchesWithTheHerd(t *testing.T) {
	shortBurst(t)
	app, log := orchestratorStreamApp(t)
	var seen []string
	resume := "last"
	background := func(want domain.StreamWatch) {
		t.Helper()
		seq := appendEvent(t, log, domain.StreamEscalation, time.Now())
		got := returnsWith(t, app, "--quiet", "--resume", resume)
		if !strings.Contains(got, fmt.Sprintf("# next resume=%d ", seq)) || !strings.HasSuffix(got, " watch="+string(want)+"\n") {
			t.Fatalf("want resume=%d watch=%s:\n%s", seq, want, got)
		}
		seen = append(seen, eventLines(got)...)
		resume = fmt.Sprint(seq)
	}
	monitor := func(args ...string) {
		t.Helper()
		rec := &cursorRecordingLog{Log: log}
		app.Stream = rec
		out, stop := startStream(t, app, append([]string{"--quiet"}, args...)...)
		// Its events must not count towards the next background spell.
		for range 5 {
			seq := appendEvent(t, log, domain.StreamTaskUpdated, time.Now())
			waitForOutput(t, out, fmt.Sprintf("%d ", seq))
			resume = fmt.Sprint(seq)
		}
		if err := stop(); err != nil {
			t.Fatal(err)
		}
		seen = append(seen, eventLines(out.String())...)
	}

	_, stop := startStream(t, app, "--quiet") // the first Monitor, empty
	waitForStart(t, log)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	background(domain.StreamWatchBackground)
	background(domain.StreamWatchBackground)
	background(domain.StreamWatchMonitor)
	monitor("--resume", resume)
	background(domain.StreamWatchBackground)

	if len(seen) != 9 {
		t.Fatalf("%d events reached the reader, want 9: %q", len(seen), seen)
	}
	for i, line := range seen {
		if !strings.HasPrefix(line, fmt.Sprintf("%d ", i+1)) {
			t.Fatalf("event %d is %q: lost or repeated", i+1, line)
		}
	}
}
