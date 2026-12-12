package inbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 11, 11, 15, 0, 0, 0, time.UTC)

func conversationID(i int) string { return fmt.Sprintf("conv_%032x", i) }
func messageID(i int) string      { return fmt.Sprintf("msg_%032x", i) }

func strPtr(value string) *string { return &value }

func storeRoot(t testing.TB) string { return filepath.Join(t.TempDir(), "inbox") }

func errorClass(t *testing.T, err error) *Error {
	t.Helper()
	var inboxError *Error
	if !errors.As(err, &inboxError) {
		t.Fatalf("expected *Error, got %v", err)
	}
	return inboxError
}

func expectClass(t *testing.T, err error, class string) *Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s, got success", class)
	}
	inboxError := errorClass(t, err)
	if inboxError.Class != class {
		t.Fatalf("expected %s, got %v", class, err)
	}
	return inboxError
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	contents, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return contents
}
