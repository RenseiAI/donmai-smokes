package harness

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRemovableTempDirDeletesReadOnlyModuleCache builds the shape Go leaves
// behind (a read-only module cache tree under $HOME/go/pkg/mod) inside a
// subtest's RemovableTempDir, and requires the subtest's own cleanup to delete
// it. With plain t.TempDir the subtest fails with "TempDir RemoveAll cleanup:
// … permission denied" for any non-root user.
func TestRemovableTempDirDeletesReadOnlyModuleCache(t *testing.T) {
	// As root the RemoveAll succeeds regardless, so this only bites for an
	// ordinary user — which is the case it guards.
	var home string
	t.Run("fixture home with a read-only module cache", func(t *testing.T) {
		home = RemovableTempDir(t)
		modDir := filepath.Join(home, "go", "pkg", "mod", "golang.org", "toolchain@v0.0.1-go0.0.0.test")
		if err := os.MkdirAll(modDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(modDir, "README.md"), []byte("read-only module cache file\n"), 0o444); err != nil {
			t.Fatal(err)
		}
		for dir := modDir; dir != home; dir = filepath.Dir(dir) {
			if err := os.Chmod(dir, 0o555); err != nil {
				t.Fatal(err)
			}
		}
	})
	if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Fatalf("fixture home %s was not removed by the subtest cleanup (stat err=%v)", home, err)
	}
}
