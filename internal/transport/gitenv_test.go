package transport

import (
	"os"
	"strings"
	"testing"
)

// TestMain drops every GIT_* variable before the tests run. Inside a git hook
// (pre-push runs make ci) git exports GIT_DIR and friends, and every git call
// these tests make in a temp dir would otherwise commit into, and rewrite the
// config of, the repository being pushed.
func TestMain(m *testing.M) {
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "GIT_") {
			_ = os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}
