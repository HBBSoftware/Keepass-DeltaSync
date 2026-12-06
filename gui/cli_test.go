package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeCLI skriver et lille shell-script der printer sine argumenter, én pr.
// linje, så testen kan se præcis hvad GUI'en sender til CLI'en.
func fakeCLI(t *testing.T) *cli {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI er et shell-script")
	}
	p := filepath.Join(t.TempDir(), "keepass-deltasync")
	if err := os.WriteFile(p, []byte("#!/bin/sh\nfor a in \"$@\"; do echo \"$a\"; done\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &cli{path: p}
}

// Uden --yes spørger CLI'en selv om bekræftelse, læser en tom stdin og
// afbryder — sletning fra GUI'en lykkedes aldrig (#6).
func TestDeleteDatabasePassesYes(t *testing.T) {
	r := fakeCLI(t).deleteDatabase(context.Background(), "3f2a")
	if r.Err != nil {
		t.Fatal(r.Err)
	}
	got := strings.Fields(r.Stdout)
	want := []string{"delete-database", "3f2a", "--yes"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("args = %q, want %q", got, want)
	}
}

func TestPullFullPassesFlag(t *testing.T) {
	r := fakeCLI(t).pull(context.Background(), "db", "pw", true)
	if got := strings.Join(strings.Fields(r.Stdout), " "); got != "pull --full --password-stdin db" {
		t.Fatalf("args = %q", got)
	}
}
