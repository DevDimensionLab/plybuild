package inbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOpenConversationsRefusesBadOwnerRootAndProject(t *testing.T) {
	root := storeRoot(t)
	for _, owner := range []string{".", "..", "", "a/b", `a\b`, strings.Repeat("o", 65), "ø"} {
		_, err := OpenConversations(root, "ply", owner)
		expectClass(t, err, ClassInvalidArguments)
	}
	_, err := OpenConversations("relative/inbox", "ply", "owner-a")
	expectClass(t, err, ClassInvalidArguments)
	for _, project := range []string{"", "p\nq"} {
		_, err := OpenConversations(root, project, "owner-a")
		expectClass(t, err, ClassInvalidArguments)
	}
	if _, err := OpenConversations(root, "ply", "owner-a"); err != nil {
		t.Fatal(err)
	}
}

// A symlinked owner directory is refused by writes and reads, and nothing is
// written through it.
func TestSymlinkedOwnerDirectoryIsRefused(t *testing.T) {
	root := storeRoot(t)
	outside := t.TempDir()
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "owner-1")); err != nil {
		t.Fatal(err)
	}
	c := newTestConversations(t, root, "owner-1")
	_, err := c.PutMessage(agentMessage(1, 1))
	expectClass(t, err, ClassItemInvalid)
	_, err = c.ListMessages(20, "")
	expectClass(t, err, ClassItemInvalid)
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Fatalf("written through the symlink: %v %v", entries, err)
	}
}
