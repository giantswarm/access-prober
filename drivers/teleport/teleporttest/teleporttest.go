// Package teleporttest holds test helpers for the Teleport driver.
package teleporttest

import (
	"os/exec"
	"path/filepath"
	"testing"
)

// BuildFakeTbot builds the fake tbot into a temporary directory and returns
// the path of the binary. The fake is configured through FAKETBOT_*
// environment variables, so tests that use it must not run in parallel.
func BuildFakeTbot(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tbot")
	cmd := exec.Command("go", "build", "-o", path, "github.com/giantswarm/access-prober/drivers/teleport/faketbot")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the fake tbot: %v\n%s", err, out)
	}
	return path
}
