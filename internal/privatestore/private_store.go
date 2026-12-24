package privatestore

import (
	"io"
	"os"
	"path/filepath"
	"strings"
)

// PrivateWriteOnce publishes complete synced bytes once; identical bytes are a
// no-op and different bytes conflict. Missing parents are created private.
func PrivateWriteOnce(path string, b []byte) error { return writeOnce(path, b) }

// PrivateRead reads a bounded private regular file without following symlinks.
func PrivateRead(path string, max int) ([]byte, error) { return readFile(path, max, true) }

// PhysicalPath rejects relative, unclean or symlinked paths. A missing path is
// an os.IsNotExist error; nothing is created.
func PhysicalPath(path string) error { return physical(path, false) }

// StrictDecode rejects duplicate, unknown or missing members (including
// explicit nulls), noncanonical numbers, lone surrogates and trailing values.
func StrictDecode(b []byte, max int, out any) error { return decode(b, max, out) }

// WithPrivateLock creates the private directory and holds dir/store.lock
// exclusively while fn runs.
func WithPrivateLock(dir string, fn func() error) (err error) {
	if e := privateDir(dir); e != nil {
		return e
	}
	f, e := lockFile(filepath.Join(dir, "store.lock"))
	if e != nil {
		return e
	}
	defer func() {
		if unlockErr := unlockFile(f); err == nil {
			err = unlockErr
		}
	}()
	return fn()
}

// OpenPhysicalDir opens each physical component and pins the directory for a scan.
// The caller closes the root after listing and reading its children.
func OpenPhysicalDir(path string) (*os.Root, error) { return physicalRoot(path, false) }

// PrivateReadAt reads one direct child from the verified scan directory.
func PrivateReadAt(root *os.Root, name string, max int) ([]byte, error) {
	if !filepath.IsLocal(name) || filepath.Base(name) != name || name == "." || strings.ContainsRune(name, 0) {
		return nil, invalid("expected a single file name")
	}
	path := filepath.Join(root.Name(), name)
	return readCheckedFile(path, "private file", max, ownerOnlyAccess, io.ReadAll, root, name)
}
