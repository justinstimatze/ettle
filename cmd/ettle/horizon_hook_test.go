package main

import (
	"strings"
	"testing"
	"time"
)

func TestHorizonHookOutputFreshBlockPassesThrough(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	block := "# ettle horizon for alice\n- a tangle"
	if got := horizonHookOutput(block, now.Add(-2*24*time.Hour), now); got != block {
		t.Errorf("a two-day-old block should inject unchanged, got %q", got)
	}
	if got := horizonHookOutput("  \n", now, now); got != "" {
		t.Errorf("an empty block should inject nothing, got %q", got)
	}
}

func TestHorizonHookOutputOldBlockBecomesAgeNotice(t *testing.T) {
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	block := "# ettle horizon for alice\n- a tangle with a long explanation"
	got := horizonHookOutput(block, now.Add(-40*24*time.Hour), now)
	if strings.Contains(got, "a tangle") {
		t.Fatalf("a 40-day-old block must not be injected, got %q", got)
	}
	if strings.Count(got, "\n") != 0 || !strings.Contains(got, "40 days old") || !strings.Contains(got, "ettle_horizon") {
		t.Errorf("want a one-line age notice naming the age and ettle_horizon, got %q", got)
	}
}

func TestHorizonInjectedOncePerSessionUntilCompact(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if horizonAlreadyInjected("sess-1", "startup") {
		t.Fatal("a fresh session has had nothing injected")
	}
	markHorizonInjected("sess-1")
	if !horizonAlreadyInjected("sess-1", "resume") {
		t.Error("a resume of a session that already holds the block should skip")
	}
	if horizonAlreadyInjected("sess-1", "compact") {
		t.Error("compaction may drop the block, so a compact restart re-injects")
	}
	if horizonAlreadyInjected("sess-2", "resume") {
		t.Error("another session is independent")
	}
	if horizonAlreadyInjected("", "resume") {
		t.Error("no session id means no marker: inject")
	}
}
