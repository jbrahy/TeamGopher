package gate

import (
	"os"
	"path/filepath"
	"testing"
)

// repoFile returns the path of a file under the repo root (examples/..., library/...). Test binaries run on the
// box from another directory, where BURROW_EXAMPLES_DIR (the examples dir) locates the repo root as its parent;
// otherwise the root is the parent of the package directory. A missing file is fatal, never a silent skip.
func repoFile(t *testing.T, parts ...string) string {
	t.Helper()
	root := ".."
	if d := os.Getenv("BURROW_EXAMPLES_DIR"); d != "" {
		root = filepath.Dir(filepath.Clean(d))
	}
	p := filepath.Join(append([]string{root}, parts...)...)
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("fixture %s: %v (set BURROW_EXAMPLES_DIR to the examples directory of a checkout)", p, err)
	}
	return p
}
