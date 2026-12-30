package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/SREsAreHumanToo/ARTEX-CC/config"
	"github.com/SREsAreHumanToo/ARTEX-CC/tools"
)

func TestParseSignalArgs(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	ok := []struct {
		args  []string
		level string
		util  float64
		reset int64
	}{
		{[]string{"--window", "five_hour", "--utilization", "0.93", "--resets-at", "1795881600"}, "", 0.93, 1795881600},
		{[]string{"--window", "seven_day", "--used-percentage", "41.2"}, "", 0.412, 0},
		{[]string{"--window", "spend", "--used-percentage", "130"}, "", 1, 0},
		{[]string{"--window", "budget", "--level", "hard"}, "hard", -1, 0},
		{[]string{"--window", "five_hour", "--level", "none", "--resets-at", "2026-11-28T15:00:00Z"}, "none", -1, 1795878000},
		{[]string{"--window", "seven_day", "--level", "soft", "--resets-at", "2026-12-29T12:00:00Z"}, "soft", -1, 1798545600},
		{[]string{"--window", "five_hour", "--level", "soft", "--resets-at", "1738425600"}, "soft", -1, -1},
	}
	for _, c := range ok {
		var stderr bytes.Buffer
		req, code, parsed := parseSignalArgs(c.args, now, &stderr)
		if !parsed {
			t.Fatalf("%v: code %d, %s", c.args, code, stderr.String())
		}
		if req.level != c.level {
			t.Errorf("%v: level %q, want %q", c.args, req.level, c.level)
		}
		switch {
		case c.util < 0 && req.utilization != nil:
			t.Errorf("%v: utilization %v, want none", c.args, *req.utilization)
		case c.util >= 0 && (req.utilization == nil || *req.utilization < c.util-1e-9 || *req.utilization > c.util+1e-9):
			t.Errorf("%v: utilization %v, want %v", c.args, req.utilization, c.util)
		}
		switch {
		case c.reset < 0 && req.resetsAt != nil:
			t.Errorf("%v: past resets_at kept as %v, want none", c.args, req.resetsAt)
		case c.reset > 0 && (req.resetsAt == nil || req.resetsAt.Unix() != c.reset):
			t.Errorf("%v: resets_at %v, want %d", c.args, req.resetsAt, c.reset)
		}
	}

	bad := [][]string{
		{"--utilization", "0.5"},
		{"--window", "manual", "--level", "soft"},
		{"--window", "hourly", "--utilization", "0.5"},
		{"--window", "five_hour"},
		{"--window", "five_hour", "--utilization", "93"},
		{"--window", "five_hour", "--utilization", "-0.1"},
		{"--window", "five_hour", "--used-percentage", "-1"},
		{"--window", "five_hour", "--utilization", "0.5", "--used-percentage", "50"},
		{"--window", "five_hour", "--level", "medium"},
		{"--window", "five_hour", "--level", "soft", "--resets-at", "tomorrow"},
		{"--window", "five_hour", "--level", "soft", "--resets-at", "0"},
		{"--window", "five_hour", "--level", "soft", "--resets-at", "2026-12-29T12:00:01Z"},
		{"--window", "five_hour", "--level", "soft", "--resets-at", "1795881600000"},
		{"--window", "five_hour", "--utilization", "NaN"},
		{"--window", "five_hour", "--utilization", "Inf"},
		{"--window", "five_hour", "--used-percentage", "NaN"},
		{"--window", "five_hour", "--used-percentage", "+Inf"},
		{"--window", "five_hour", "--used-percentage", "-Inf"},
		{"--window", "five_hour", "--level", "soft", "extra"},
		{"--nope"},
	}
	for _, args := range bad {
		var stderr bytes.Buffer
		if _, code, parsed := parseSignalArgs(args, now, &stderr); parsed || code != 2 {
			t.Errorf("%v: parsed %v code %d, want a usage error", args, parsed, code)
		}
	}
}

func TestSignalRequestLevel(t *testing.T) {
	u := 0.9
	req := signalRequest{window: tools.WindowFiveHour, utilization: &u, source: "statusline"}
	sig := req.signal(tools.DefaultWrapupThresholds)
	if sig.Level != tools.WrapupSoft || sig.Reason != "five_hour usage reached the soft wrap-up threshold" {
		t.Errorf("five_hour 0.9: %+v", sig)
	}
	req.window = tools.WindowSevenDay
	if sig := req.signal(tools.DefaultWrapupThresholds); sig.Level != tools.WrapupNone || sig.Reason != "" {
		t.Errorf("seven_day 0.9: %+v", sig)
	}
	req.level, req.reason = tools.WrapupHard, "budget spent"
	if sig := req.signal(tools.DefaultWrapupThresholds); sig.Level != tools.WrapupHard || sig.Reason != "budget spent" {
		t.Errorf("explicit level: %+v", sig)
	}
}

func TestWrapupSignalOffAndErrors(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	run := func(m map[string]string, args ...string) (int, string) {
		var stderr bytes.Buffer
		code := runWrapup(args, env(m), &stderr)
		return code, stderr.String()
	}

	if code, out := run(map[string]string{"ARTEX_WRAPUP": "off"}, "signal", "--window", "five_hour", "--utilization", "0.99"); code != 0 || out != "" {
		t.Errorf("ARTEX_WRAPUP=off: code %d, stderr %q; want a silent no-op before any database access", code, out)
	}
	if code, _ := run(map[string]string{"ARTEX_WRAPUP": "maybe"}, "signal", "--window", "five_hour", "--utilization", "0.5"); code != 1 {
		t.Errorf("bad ARTEX_WRAPUP: code %d, want 1", code)
	}
	if code, out := run(nil, "signal", "--window", "five_hour", "--utilization", "0.5"); code != 1 || !strings.Contains(out, "ARTEX_PG") {
		t.Errorf("no dsn: code %d, %q", code, out)
	}
	if code, out := run(map[string]string{"ARTEX_PG": "postgres://unused", "ARTEX_WRAPUP_SOFT": "2"}, "signal", "--window", "five_hour", "--utilization", "0.5"); code != 1 || !strings.Contains(out, "ARTEX_WRAPUP_SOFT") {
		t.Errorf("bad threshold: code %d, %q", code, out)
	}
	dir := t.TempDir()
	if code, out := run(map[string]string{"ARTEX_PG": "postgres://unused"}, "signal", "--data", dir, "--window", "five_hour", "--level", "soft"); code != 1 || !strings.Contains(out, "no engagement") {
		t.Errorf("no engagement: code %d, %q", code, out)
	}
	for _, extra := range [][]string{
		{"--reason", strings.Repeat("r", tools.MaxWrapupReason+1)},
		{"--source", strings.Repeat("s", tools.MaxWrapupSource+1)},
	} {
		args := append([]string{"signal", "--data", dir, "--window", "five_hour", "--level", "soft"}, extra...)
		if code, out := run(nil, args...); code != 2 || !strings.Contains(out, tools.ErrInvalidWrapup.Error()) {
			t.Errorf("%s too long: code %d, %q; want exit 2 before any database access", extra[0], code, out)
		}
	}
	engDir := t.TempDir()
	if err := config.SaveEngagement(engDir, config.EngagementConfig{TaskID: 1, ExplorationID: 1}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if code, out := run(map[string]string{"ARTEX_PG": "postgres://qa:qa@127.0.0.1:1/qa?sslmode=disable"}, "signal", "--data", engDir, "--window", "five_hour", "--level", "soft"); code != 1 || !strings.Contains(out, "failed to open store") {
		t.Errorf("unreachable database: code %d, %q", code, out)
	}
	if d := time.Since(start); d > wrapupSignalTimeout {
		t.Errorf("unreachable database took %s", d)
	}
	if code, _ := run(nil, "bogus"); code != 1 {
		t.Errorf("unknown subcommand: code %d", code)
	}
	if code, _ := run(nil); code != 1 {
		t.Errorf("no subcommand: code %d", code)
	}
}

func TestWrapupSignalWritesAndPublishes(t *testing.T) {
	t.Skip("PostgreSQL integration test removed")
}
