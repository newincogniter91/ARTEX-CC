package main

import (
	"fmt"
	"os"
	"testing"

	"github.com/SREsAreHumanToo/ARTEX-CC/internal/localpg"
)

// managedPG is the database used when neither --pg nor ARTEX_PG names one. It
// returns "" under go test, so tests never start a server.
func managedPG() string {
	if testing.Testing() {
		return ""
	}
	dsn, err := localpg.DSN()
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return ""
	}
	return dsn
}

func cmdDB(args []string) {
	var run func() error
	switch {
	case len(args) == 1 && args[0] == "stop":
		run = localpg.Stop
	case len(args) == 1 && args[0] == "watch":
		run = localpg.Watch // started by artex-cc itself
	default:
		fmt.Fprintln(os.Stderr, "usage: artex-cc db stop")
		os.Exit(2)
	}
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
