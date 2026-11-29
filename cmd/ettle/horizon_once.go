package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/justinstimatze/ettle/internal/transport"
)

// horizonStaleAfter is how old a cached block may be and still be injected. Past it,
// the session gets a one-line notice instead, so an agent never reads months-old
// tangles as current.
const horizonStaleAfter = 7 * 24 * time.Hour

// horizonHookOutput is the additionalContext for a cached block rendered at mtime:
// the block itself while fresh, a one-line age notice once stale, nothing when empty.
func horizonHookOutput(block string, mtime, now time.Time) string {
	if strings.TrimSpace(block) == "" {
		return ""
	}
	if age := now.Sub(mtime); age > horizonStaleAfter {
		return fmt.Sprintf("ettle: the cached horizon is %d days old (rendered %s), so it was not injected; call ettle_horizon or run `ettle horizon` if your work touches coordination.",
			int(age.Hours()/24), mtime.Format("2006-01-02"))
	}
	return block
}

// horizonInjectedPath is the per-session marker written after an injection.
func horizonInjectedPath(sessionID string) (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ettle", "horizon", "injected", transport.SanitizeID(sessionID)), nil
}

// horizonAlreadyInjected reports whether this session already holds the block, so a
// resume skips it. A compact restart may have dropped it, so compact always re-injects.
func horizonAlreadyInjected(sessionID, source string) bool {
	if sessionID == "" || source == "compact" {
		return false
	}
	path, err := horizonInjectedPath(sessionID)
	if err != nil {
		return false
	}
	_, err = os.Stat(path)
	return err == nil
}

// markHorizonInjected records the injection for sessionID and drops markers older
// than a week, which no live session will resume against.
func markHorizonInjected(sessionID string) {
	if sessionID == "" {
		return
	}
	path, err := horizonInjectedPath(sessionID)
	if err != nil {
		return
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	_ = os.WriteFile(path, nil, 0o644)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > horizonStaleAfter {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}
