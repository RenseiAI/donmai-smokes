package harness

// tempdir.go — fixture homes that the test can always delete.
//
// Harness lanes run donmai (the daemon, `donmai agent run`, the runner) with
// HOME set to a per-test temp directory and a minimal PATH such as
// /usr/bin:/bin. Any Go command a subprocess runs there (the runner probes
// `go env GOMODCACHE`, for example) uses the default GOPATH, $HOME/go. When the
// Go found on that PATH is older than the go line of the module it runs in,
// GOTOOLCHAIN=auto downloads golang.org/toolchain into $HOME/go/pkg/mod. Go
// creates module cache directories read-only. As root, t.TempDir's RemoveAll
// deletes them anyway. As an ordinary user it fails with "unlinkat …:
// permission denied", and the testing package reports that as a test failure
// even when every assertion passed.
//
// Every fixture HOME handed to a donmai subprocess must come from
// RemovableTempDir, never a bare t.TempDir.

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// RemovableTempDir returns t.TempDir() with a cleanup that restores owner write
// permission on every directory beneath it. Cleanups run last-in-first-out, so
// this runs before t.TempDir's own RemoveAll, which can then delete a read-only
// module cache as an ordinary user.
func RemovableTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { makeDirTreeOwnerWritable(dir) })
	return dir
}

// makeDirTreeOwnerWritable adds owner rwx to every directory under root that
// lacks owner write. It is best effort: an entry it cannot read or change is
// left for RemoveAll to report, so a genuine cleanup problem still surfaces.
func makeDirTreeOwnerWritable(root string) {
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Mode().Perm()&0o200 != 0 {
			return nil
		}
		_ = os.Chmod(path, info.Mode().Perm()|0o700)
		return nil
	})
}
