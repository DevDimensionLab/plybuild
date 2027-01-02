package workspace

import (
	"fmt"
	"path/filepath"
)

func StorePath(root, path string) string {
	if rel, ok := relativeTo(root, path); ok {
		return rel
	}
	return path
}

func ExpandPath(root, path string) (string, error) {
	if filepath.Clean(path) == path {
		if filepath.IsAbs(path) && StorePath(root, path) == path {
			return path, nil
		}
		if filepath.IsLocal(path) {
			return filepath.Join(root, path), nil
		}
	}
	return "", fmt.Errorf("invalid stored path %q", path)
}

func RebasePath(from, to, path string) (string, error) {
	if !ValidStoredPath(from) || !ValidStoredPath(to) || !ValidStoredPath(path) {
		return "", fmt.Errorf("rebasing requires absolute clean paths")
	}
	if rel, ok := relativeTo(from, path); ok {
		return filepath.Join(to, rel), nil
	}
	return path, nil
}

func relativeTo(root, path string) (string, bool) {
	if root == "" || path == "" {
		return "", false
	}
	rel, err := filepath.Rel(root, path)
	return rel, err == nil && filepath.IsLocal(rel)
}

func PathWithin(root, path string) bool {
	_, ok := relativeTo(root, path)
	return ok
}
