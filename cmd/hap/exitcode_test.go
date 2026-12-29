package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/0xGosu/herdr-auto-pilot/internal/cli"
)

func TestExitCodeTellsAnEmptyWatchFromAFailure(t *testing.T) {
	if got := exitCode(fmt.Errorf("%w; start it again", cli.ErrStreamNoEvent)); got != 3 {
		t.Errorf("exitCode(no event) = %d, want 3", got)
	}
	if got := exitCode(errors.New("boom")); got != 1 {
		t.Errorf("exitCode(failure) = %d, want 1", got)
	}
}
