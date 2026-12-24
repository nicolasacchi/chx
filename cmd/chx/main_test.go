package main

import (
	"errors"
	"fmt"
	"testing"

	"github.com/nicolasacchi/chx/internal/client"
)

func TestExitCode(t *testing.T) {
	denied := &client.CHException{Code: 497}
	if got := exitCode(fmt.Errorf("dump data for db.t: %w", denied)); got != 2 {
		t.Errorf("wrapped ACCESS_DENIED: exit code %d, want 2", got)
	}
	if got := exitCode(errors.New("other")); got != 1 {
		t.Errorf("plain error: exit code %d, want 1", got)
	}
}
