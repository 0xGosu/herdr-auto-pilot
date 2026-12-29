package cli

import (
	"io"
	"time"
)

// SetStreamPollInterval shortens how often `hap stream` polls, returning a
// function restoring the previous interval.
func SetStreamPollInterval(d time.Duration) func() {
	prev := streamPollInterval
	streamPollInterval = d
	return func() { streamPollInterval = prev }
}

// SetStreamBurst shortens how long a --once watch collects a burst, returning
// a function restoring the previous values.
func SetStreamBurst(window, limit time.Duration) func() {
	prevWindow, prevLimit := streamBurstWindow, streamBurstMax
	streamBurstWindow, streamBurstMax = window, limit
	return func() { streamBurstWindow, streamBurstMax = prevWindow, prevLimit }
}

// SetStreamOnceFailLimit shortens how long a --once watch retries a log it
// cannot read, returning a function restoring the previous value.
func SetStreamOnceFailLimit(d time.Duration) func() {
	prev := streamOnceFailLimit
	streamOnceFailLimit = d
	return func() { streamOnceFailLimit = prev }
}

// SetDeprecationOutput redirects the "this verb moved" note, which normally
// goes to stderr so it cannot corrupt the tab-separated listings these verbs
// print. It returns a function restoring the previous writer.
func SetDeprecationOutput(w io.Writer) func() {
	prev := deprecationOut
	deprecationOut = w
	return func() { deprecationOut = prev }
}
