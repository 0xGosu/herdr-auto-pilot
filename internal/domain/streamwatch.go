package domain

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// StreamKinds lists every event kind `hap stream orchestrator` can carry. A
// kind filter is checked against it, so a kind missing here is one a reader
// cannot ask for (TestStreamKindsListsEveryKind).
func StreamKinds() []string {
	return []string{
		StreamConfigChanged,
		StreamTaskSourceAdded, StreamTaskSourceRemoved, StreamTaskSourceUpdated,
		StreamTaskCreated, StreamTaskUpdated, StreamTaskDeleted, StreamTaskMoved,
		StreamTaskListCreated, StreamTaskListDeleted,
		StreamEscalation, StreamEscalationDismissed,
		StreamCorrection, StreamCorrectionWithdrawn,
		StreamPauseOn, StreamPauseOff, StreamFSPOn, StreamFSPOff,
		StreamRuleStreak, StreamRuleReset, StreamRuleDeleted,
		StreamDaemonStarted, StreamAgentMode,
	}
}

// StreamFilter decides which events a reader of the orchestrator stream is
// shown. The zero value is the default: everything except an agent.mode line
// that asks for nothing (no promote=), which is most of them and never
// something to act on.
//
// It exists in hap because it cannot live behind it: a shell filter on the
// stream holds lines back in its own buffer, and one that hides an event looks
// exactly like a quiet herd.
type StreamFilter struct{ patterns []string }

// ParseStreamFilter reads a comma-separated list of kinds. An entry is a kind,
// `*` for every kind, or `<prefix>.*` for a family — which includes the bare
// prefix where that is a kind itself, so `escalation.*` covers both
// `escalation` and `escalation.dismissed`. A list REPLACES the default filter:
// naming agent.mode shows all of them.
//
// An entry that names no kind is refused rather than ignored: a typo would
// leave a watch that never fires.
func ParseStreamFilter(spec string) (StreamFilter, error) {
	var f StreamFilter
	for p := range strings.SplitSeq(spec, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !slices.ContainsFunc(StreamKinds(), func(kind string) bool { return streamKindMatches(p, kind) }) {
			return StreamFilter{}, fmt.Errorf("%q names no event kind (kinds: %s; `task.*` takes a family, `*` everything)",
				p, strings.Join(StreamKinds(), ", "))
		}
		f.patterns = append(f.patterns, p)
	}
	if len(f.patterns) == 0 {
		return StreamFilter{}, fmt.Errorf("the list of event kinds is empty (kinds: %s)", strings.Join(StreamKinds(), ", "))
	}
	return f, nil
}

// Shows reports whether ev is one the reader wants.
func (f StreamFilter) Shows(ev StreamEvent) bool {
	if len(f.patterns) == 0 {
		return ev.Kind != StreamAgentMode || ev.asksForPromotion()
	}
	return slices.ContainsFunc(f.patterns, func(p string) bool { return streamKindMatches(p, ev.Kind) })
}

func streamKindMatches(pattern, kind string) bool {
	if pattern == "*" || pattern == kind {
		return true
	}
	family, ok := strings.CutSuffix(pattern, ".*")
	return ok && family != "" && (kind == family || strings.HasPrefix(kind, family+"."))
}

// asksForPromotion reports whether an agent.mode event carries promote=. An
// event read from the log has only its rendered fields. A quoted value holding
// " promote=" would match too, which errs toward showing the line.
func (e StreamEvent) asksForPromotion() bool {
	fields := e.Rendered
	if fields == "" {
		fields = RenderStreamFields(e.Fields)
	}
	return strings.Contains(" "+fields, " promote=")
}

// StreamWatch is how an orchestrator session should watch its stream next.
type StreamWatch string

const (
	// StreamWatchMonitor keeps one stream open and is woken by each line. It
	// costs the host's re-arm (twice an hour on Claude Code) and nothing per
	// event.
	StreamWatchMonitor StreamWatch = "monitor"
	// StreamWatchBackground is a background `--once` command: free while the
	// herd is quiet, a read and a restart for every event.
	StreamWatchBackground StreamWatch = "background"
)

const (
	// StreamBusyReturns one-shot watches returning within StreamBusyWindow make
	// a herd busy enough that a Monitor is the cheaper watch. An estimate: the
	// break-even is at roughly 2-4 events an hour (#641).
	StreamBusyReturns = 3
	StreamBusyWindow  = time.Hour
)

// NextStreamWatch recommends the next watch after a one-shot one returned,
// given how many returned within StreamBusyWindow (this one included).
//
// It counts RETURNS, not events: a burst is one wake-up however many lines it
// holds, and events an earlier Monitor delivered cost no return at all.
func NextStreamWatch(returns int) StreamWatch {
	if returns >= StreamBusyReturns {
		return StreamWatchMonitor
	}
	return StreamWatchBackground
}
