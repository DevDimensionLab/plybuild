// Package deliveryid names the delivery records of Epics.
package deliveryid

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
)

var part = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

func Of(epic, repo string) (string, bool) {
	if !part.MatchString(epic) || !part.MatchString(repo) {
		return "", false
	}
	return epic + "." + repo, true
}

func Valid(id string) bool {
	epic, repo, ok := strings.Cut(id, ".")
	return ok && part.MatchString(epic) && part.MatchString(repo)
}

func Delivered(dir, epic string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read deliveries: %w", err)
	}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if ok && Valid(id) && strings.HasPrefix(id, epic+".") {
			return true, nil
		}
	}
	return false, nil
}
