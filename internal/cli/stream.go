package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/0xGosu/herdr-auto-pilot/internal/domain"
	"github.com/0xGosu/herdr-auto-pilot/internal/frontend"
)

// streamPollInterval is how often a stream looks for new events while they are
// arriving. A variable so tests can shorten it.
var streamPollInterval = 500 * time.Millisecond

// streamIdlePollInterval is the cadence once nothing has arrived for
// streamIdleAfter: an idle orchestrator stream is the common state, and it
// used to poll at the fast rate forever. The first event read snaps the poll
// back to fast, so at most one event per quiet spell waits the slower tick.
// Variables so tests can shorten them.
var (
	streamIdlePollInterval = 2 * time.Second
	streamIdleAfter        = 30 * time.Second
)

// streamGapRecheck bounds how long a caught-up stream goes without re-asking
// for the retained floor (see the settled flag in streamOrchestrator).
var streamGapRecheck = time.Minute

// streamBatch is how many events one read returns; a full batch is followed by
// another read at once rather than a poll wait, so a long replay is not paced.
const streamBatch = 500

// streamBurstWindow is how long a --once watch waits after a line for another
// one, so a burst is one wake-up; streamBurstMax bounds the wait, or a steady
// trickle of events would hold back the wake-up for as long as it lasted.
// Variables so tests can shorten them.
var (
	streamBurstWindow = 2 * time.Second
	streamBurstMax    = 15 * time.Second
)

// streamOnceFailLimit is how long a --once watch keeps retrying a log it cannot
// read before it gives up. Its reader is woken only by the exit, so a watch that
// retried for ever would be a deaf one that still looks alive; an open stream
// has its host's timeout for that. A variable so tests can shorten it.
var streamOnceFailLimit = time.Minute

// ErrStreamNoEvent is what a --once watch returns when it was stopped before
// anything arrived. Its own error, and its own exit code (cmd/hap), so a
// session woken by the exit can tell "nothing happened, start it again" from
// an event, and both from a command that could not run.
var ErrStreamNoEvent = errors.New("the watch was stopped before an event arrived")

const streamUsage = "hap stream orchestrator [--resume N|last] [--once] [--quiet] [--kinds LIST] [--include-self]"

// resumeLast is the --resume value that continues after the last acknowledged
// seq.
const resumeLast = "last"

// streamOrchestrator is `hap stream orchestrator` (streamUsage).
//
// It reads the machine-local event log only (app.Stream), so it needs no
// running daemon and never touches herdr.
//
// The stream's reader is normally the orchestrator itself, and its OWN actions
// are in the log beside everyone else's — so without a filter every task it
// marks done, every escalation it answers and every config key it sets comes
// straight back at it as an event it must recognize and ignore. That is pure
// noise on the one surface whose whole job is to say what the orchestrator has
// not yet seen, so events it authored (domain.OrchestratorAuthor, the author a
// hap command carries under HAP_ACTOR=orchestrator) are suppressed by default.
// --include-self prints them, for debugging the emitters.
//
// A domain.StreamFilter leaves out what is never worth a wake-up, and --once
// ends the stream after the first burst, for a host that wakes its session when
// a background command exits. Every line is one write to out, never buffered:
// a line held back looks exactly like a quiet herd.
//
// The orchestrator's own runs also record its position. Starting from N says
// "everything up to N is handled"; starting at the head says the same of the
// head, since the reader surveys the herd AFTER starting instead of replaying. What was only
// PRINTED is never recorded: a line can still be lost on its way to the reader,
// and `--resume last` must then print it again. Nobody else's run moves the
// position, or an operator looking at the stream would skip events for the
// orchestrator.
func streamOrchestrator(ctx context.Context, app *frontend.App, out io.Writer, args []string) error {
	const usage = "usage: " + streamUsage
	fs := flag.NewFlagSet("stream orchestrator", flag.ContinueOnError)
	resumeArg := fs.String("resume", "", "replay every event after N, or after the last acknowledged one (`last`), then keep following")
	once := fs.Bool("once", false, "wait for the first event, collect what follows it closely, print and exit")
	quiet := fs.Bool("quiet", false, "leave out the opening head/floor line")
	kinds := fs.String("kinds", "", "print only these event kinds (comma-separated; `task.*` takes a family)")
	includeSelf := fs.Bool("include-self", false,
		"also print the events the orchestrator itself authored (suppressed by default)")
	fs.SetOutput(out)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q (%s)", fs.Arg(0), usage)
	}
	resuming, fromLast := isFlagPassed(fs, "resume"), *resumeArg == resumeLast
	var resume int64
	if resuming && !fromLast {
		n, err := strconv.ParseInt(*resumeArg, 10, 64)
		if err != nil || n < 0 {
			return fmt.Errorf("--resume takes the last seq you handled, 0 or more, or `last` (%s)", usage)
		}
		resume = n
	}
	var filter domain.StreamFilter
	if isFlagPassed(fs, "kinds") {
		f, err := domain.ParseStreamFilter(*kinds)
		if err != nil {
			return fmt.Errorf("--kinds: %w", err)
		}
		filter = f
	}
	if app.Stream == nil {
		return fmt.Errorf("the orchestrator event log is not available in this process")
	}
	head, err := app.Stream.Head(ctx)
	if err != nil {
		return fmt.Errorf("read the orchestrator event log: %w", err)
	}
	floor, err := app.Stream.Floor(ctx)
	if err != nil {
		return fmt.Errorf("read the orchestrator event log: %w", err)
	}
	if !*quiet {
		fmt.Fprintf(out, "# hap stream orchestrator head=%d floor=%d\n", head, floor)
	}
	ownRun := app.Author == domain.OrchestratorAuthor

	// noticed is set when a line below already told the reader something it has
	// to act on, which ends a --once watch the way an event does.
	noticed := false
	cursor, handled, reset := head, true, false
	if resuming {
		if fromLast {
			acked, ok, err := app.Stream.Acknowledged(ctx)
			if err != nil {
				return fmt.Errorf("read the acknowledged position: %w", err)
			}
			if !ok {
				fmt.Fprintf(out, "# reset resume=last head=%d (no acknowledged position is recorded; following from the head — re-survey with hap)\n",
					head)
				noticed, reset = true, true
				acked = head
			}
			resume = acked
		}
		// `last` only repeats what is already recorded.
		handled = !fromLast
		cursor = resume
		oldest := floor
		if oldest == 0 {
			oldest = head + 1 // everything ever written has been pruned
		}
		switch {
		case cursor > head:
			// Never wait for a seq that is not coming: the log was reset
			// underneath the reader's cursor. Nor is that seq a position in
			// THIS log, so it is not recorded as one.
			fmt.Fprintf(out, "# reset resume=%d head=%d (the log restarted below your cursor; following from the head — re-survey with hap)\n",
				cursor, head)
			cursor, handled, noticed, reset = head, false, true, true
		case cursor+1 < oldest:
			fmt.Fprintf(out, "# gap missed=%d..%d (pruned before you resumed — re-survey with hap)\n", cursor+1, oldest-1)
			cursor, noticed = oldest-1, true
		}
	}
	if ownRun && reset {
		// A "# reset" asks for a survey, the promise a start at the head makes.
		// With no position recorded the head becomes it, or every `--resume last`
		// would reset again and skip what came in between. One that IS recorded
		// stands: the seq that ran past the head may just have been mistyped.
		if _, ok, err := app.Stream.Acknowledged(ctx); err == nil && !ok {
			handled, resume = true, head
		}
	}
	if ownRun && handled {
		position := head
		if resuming {
			position = resume
		}
		if err := app.Stream.Acknowledge(ctx, position); err != nil {
			fmt.Fprintf(os.Stderr, "hap stream: could not record seq %d as handled; `--resume last` may repeat events: %v\n", position, err)
		}
	}
	if ownRun && !*once {
		// The one-shot watches counted so far led to this stream, or were given
		// up for it: the next one starts its own count.
		if err := app.Stream.ForgetWatchReturns(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "hap stream: could not reset the count of one-shot watches: %v\n", err)
		}
	}
	shows := func(ev domain.StreamEvent) bool {
		return (*includeSelf || ev.Author != domain.OrchestratorAuthor) && filter.Shows(ev)
	}

	var lastErr string
	// Self-authored events produce NO output — no event line, and no notice
	// that any were skipped. Every line of output wakes the reader, and a line
	// announcing only the reader's own work is exactly the echo the filter
	// exists to remove: a "# suppressed" notice used to ride ahead of the next
	// event and end a stopped stream, and the orchestrator spent a turn on it
	// each time. Nothing is lost without it: the cursor still steps over a
	// suppressed event (below), a resume filters the same events again, and
	// every printed line carries its own seq.
	//
	// Accepted cost: a reader that resumes from its last PRINTED seq after a
	// stretch of nothing but its own work longer than streamlog.Retention (7
	// days) is told "# gap" for events that were all its own. It re-surveys
	// once; the notice that could have spared it cost a turn on every action.
	//
	// And: a write is the only way this loop learns its reader went away (a
	// closed pipe answers with EPIPE, or SIGPIPE on stdout), so a stream whose
	// Monitor died while only the orchestrator was acting follows the log until
	// the next event someone else writes — the limit a genuinely idle stream
	// always had, and closing it would mean a heartbeat on every quiet one.
	//
	// Everything above holds for an event the filter leaves out, too.
	//
	// burstStart and lastLine time the burst a --once watch collects. Only what
	// was PRINTED moves them: a filtered event neither ends the wait for the
	// first line nor extends the one after it.
	var burstStart, lastLine time.Time
	printed := func() {
		lastLine = time.Now()
		if burstStart.IsZero() {
			burstStart = lastLine
		}
	}
	if noticed {
		printed()
	}
	write := func(text string) bool {
		_, err := io.WriteString(out, text)
		if err == nil {
			printed()
		}
		return err == nil
	}
	// stopped ends the stream when its context does.
	stopped := func() error {
		switch {
		case !*once:
			return nil
		case burstStart.IsZero():
			return fmt.Errorf("%w; start it again with --resume %d", ErrStreamNoEvent, cursor)
		}
		return finishOnce(ctx, app, out, cursor, shows, ownRun)
	}
	// settled means the previous read came back empty AND its gap check found
	// nothing, so the cursor had reached the head. From there an empty read
	// cannot hide a gap — only an event appended AND aged past the retention
	// window between two polls could — so the floor query, a second statement
	// on every idle tick, is skipped until a batch arrives, a read fails, or
	// streamGapRecheck passes.
	settled := false
	var checkedAt, failingSince time.Time
	lastEventAt := time.Now()
	fileCheckedAt := lastEventAt
	for {
		evs, err := app.Stream.Since(ctx, cursor, streamBatch)
		if err == nil && (!settled || len(evs) > 0 || time.Since(checkedAt) >= streamGapRecheck) {
			// Asked AFTER the read: a prune landing between the floor above
			// (or the previous batch) and this read removes events the cursor
			// had not reached, and they must be reported, never skipped.
			last, gap, checkErr := prunedUnder(ctx, app, cursor, evs)
			if gap {
				if !write(fmt.Sprintf("# gap missed=%d..%d (pruned while you were reading — re-survey with hap)\n",
					cursor+1, last)) {
					return nil // the reader went away
				}
				cursor = last
			}
			checkedAt = time.Now()
			settled = checkErr == nil && !gap && len(evs) == 0
		}
		if err != nil {
			settled = false
			if ctx.Err() != nil {
				return stopped()
			}
			// A transient read failure (a busy database) must not end a stream
			// an agent is watching; say it once per distinct error and retry.
			if msg := err.Error(); msg != lastErr {
				fmt.Fprintf(os.Stderr, "hap stream: reading the event log failed, retrying: %v\n", err)
				lastErr = msg
			}
			if failingSince.IsZero() {
				failingSince = time.Now()
			}
			if *once && burstStart.IsZero() && time.Since(failingSince) >= streamOnceFailLimit {
				return fmt.Errorf("read the orchestrator event log (gave up after %s; start again with --resume %d): %w",
					streamOnceFailLimit, cursor, err)
			}
		} else {
			lastErr, failingSince = "", time.Time{}
		}
		// The cursor advances over a SUPPRESSED event exactly as it does over a
		// printed one, so a self-authored event is never re-delivered on the
		// next resume and never reads as a gap. Everything else in this loop is
		// accounted on the RAW batch — prunedUnder's batch[0].Seq, settled,
		// lastEventAt and the full-batch continue above — because each answers a
		// question about the LOG, not about what was printed: counting only
		// printed events would re-query the floor forever on a log the
		// orchestrator alone wrote, and would end the no-wait replay mid-stream
		// on a full batch it happened to author.
		for _, ev := range evs {
			if shows(ev) {
				if !write(ev.Line() + "\n") {
					return nil // the reader went away
				}
			}
			cursor = ev.Seq
		}
		// How long a --once watch still waits for the burst to go on.
		var left time.Duration
		if *once && !burstStart.IsZero() {
			left = min(streamBurstWindow-time.Since(lastLine), streamBurstMax-time.Since(burstStart))
			if left <= 0 {
				return finishOnce(ctx, app, out, cursor, shows, ownRun)
			}
		}
		if len(evs) == streamBatch {
			continue
		}
		// A log deleted or replaced under the watch still reads fine, as a log
		// that never gets another event: a deaf watch, for as long as a --once
		// one waits. `last` and not the cursor, which is a seq of the OLD log.
		if left == 0 && time.Since(fileCheckedAt) >= streamGapRecheck {
			fileCheckedAt = time.Now()
			if replaced, err := app.Stream.Replaced(); err == nil && replaced {
				return errors.New("the event log was deleted or replaced while it was being watched: " +
					"run `hap daemon --restart`, so the daemon writes to the new one, then start again with --resume last")
			}
		}
		wait := streamPollInterval
		if len(evs) > 0 {
			lastEventAt = time.Now()
		} else if time.Since(lastEventAt) >= streamIdleAfter {
			wait = streamIdlePollInterval
		}
		if left > 0 {
			wait = min(wait, left)
		}
		select {
		case <-ctx.Done():
			return stopped()
		case <-time.After(wait):
		}
	}
}

// finishOnce ends a --once watch that printed something, with a line saying
// where to resume and how to watch next, so the session has to work out
// neither. Only the orchestrator's own returns are counted (a "# gap" is one
// too: it wakes the session all the same), so only it is told how to watch.
//
// resume is the CURSOR, past any event that was left out, not the last printed
// seq. The counts are advice: a log that cannot be read for them still yields
// the line, since the seq is what the reader cannot do without.
func finishOnce(ctx context.Context, app *frontend.App, out io.Writer, cursor int64,
	shows func(domain.StreamEvent) bool, ownRun bool) error {
	ctx = context.WithoutCancel(ctx) // the watch may be ending because it was stopped
	now := time.Now()
	since := now.Add(-domain.StreamBusyWindow)
	watch := ""
	if ownRun {
		n, err := app.Stream.NoteWatchReturn(ctx, now, since)
		if err != nil {
			fmt.Fprintf(os.Stderr, "hap stream: could not count this watch: %v\n", err)
		}
		watch = " watch=" + string(domain.NextStreamWatch(n))
	}
	recent, err := app.Stream.RecordedSince(ctx, since)
	if err != nil {
		fmt.Fprintf(os.Stderr, "hap stream: could not count the last hour's events: %v\n", err)
	}
	events := 0
	for _, ev := range recent {
		if ev.Seq <= cursor && shows(ev) {
			events++
		}
	}
	fmt.Fprintf(out, "# next resume=%d events_last_hour=%d%s\n", cursor, events, watch)
	return nil
}

// prunedUnder reports the last seq of events pruned beneath the cursor that
// the reader never saw: everything from cursor+1 up to (not including) the
// retained floor, and never past the first event the batch did return. gap is
// false when nothing was lost — and when the floor could not be read (err),
// since a failed read is not evidence of a gap; nor is it evidence of NONE,
// which is why the caller keeps checking until a read succeeds.
//
// The head is read BEFORE the floor. The other order races an append on an
// empty log: floor reads 0, an event lands, head reads 1, and that event —
// never pruned — is reported as a gap and skipped. Read first, the head can
// only be older than the floor, and an append after it makes the floor
// non-zero.
func prunedUnder(ctx context.Context, app *frontend.App, cursor int64, batch []domain.StreamEvent) (last int64, gap bool, err error) {
	head, err := app.Stream.Head(ctx)
	if err != nil {
		return 0, false, err
	}
	floor, err := app.Stream.Floor(ctx)
	if err != nil {
		return 0, false, err
	}
	if floor == 0 { // nothing retained: everything up to the head is gone
		floor = head + 1
	}
	last = floor - 1
	if len(batch) > 0 && batch[0].Seq-1 < last {
		last = batch[0].Seq - 1
	}
	return last, last > cursor, nil
}
