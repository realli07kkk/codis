package main

import (
	"testing"
)

func TestCLIListHelpVersionAndValidation(t *testing.T) {
	if code := run([]string{"--list"}); code != 0 {
		t.Fatalf("--list exited %d want 0", code)
	}
	if code := run([]string{"--list", "--all"}); code != 0 {
		t.Fatalf("--list --all exited %d want 0", code)
	}
	if code := run([]string{"--help"}); code != 0 {
		t.Fatalf("--help exited %d want 0", code)
	}
	if code := run([]string{"--version"}); code != 0 {
		t.Fatalf("--version exited %d want 0", code)
	}
	if code := run([]string{"--only", "does-not-exist"}); code != 2 {
		t.Fatalf("unknown case exited %d want 2", code)
	}
	if code := run([]string{}); code != 2 {
		t.Fatalf("missing target/cluster exited %d want 2", code)
	}
}
