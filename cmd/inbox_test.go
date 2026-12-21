package cmd

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/inbox"
	"github.com/devdimensionlab/plybuild/internal/projectdata"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

var updateInboxFixtures = flag.Bool("update-inbox-fixtures", false, "rewrite schemas/ply-inbox-v2/capabilities-excerpt.json")

func decodeInboxJSON(t *testing.T, raw string, target any) {
	t.Helper()
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		t.Fatalf("decode %q: %v", raw, err)
	}
}

// inboxErrorOf decodes an InboxError@2.
func inboxErrorOf(t *testing.T, raw string) inbox.ErrorResult {
	t.Helper()
	var result inbox.ErrorResult
	decodeInboxJSON(t, raw, &result)
	if result.Kind != inbox.ErrorKindV2 || result.SchemaVersion != 2 {
		t.Fatalf("error result %+v", result)
	}
	return result
}

// treeSnapshot is every file below root with its contents.
func treeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		contents, err := os.ReadFile(path)
		files[path] = string(contents)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

// ply inbox has only the v2 commands; the v1 verbs fail and write nothing.
func TestInboxHasOnlyTheV2Commands(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	var names []string
	for _, child := range newInboxCommand(workspace.SystemDependencies()).Commands() {
		names = append(names, child.Name())
	}
	if want := []string{"archive", "changes", "event", "follow", "message", "name"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("children %v, want %v", names, want)
	}
	before := treeSnapshot(t, root)
	request := `{"kind":"InboxPutRequest@1"}`
	ids := []string{"--conversation", fmt.Sprintf("conv_%032x", 1), "--message", fmt.Sprintf("msg_%032x", 1)}
	for _, args := range [][]string{
		{"put", "--file", "-"},
		{"show"},
		{"list"},
		{"mark", "--value", "read"},
	} {
		args = append(append(args, ids...), "--project", "a", "--owner", "owner-1", "--format", "json")
		out, err := runInboxV2(t, root, request, args...)
		if err == nil || ExitCode(err) != 1 {
			t.Fatalf("inbox %v = %q %v, want exit 1", args, out, err)
		}
	}
	if after := treeSnapshot(t, root); !reflect.DeepEqual(after, before) {
		t.Fatalf("v1 verbs wrote files")
	}
}

// capabilities has no inbox_v1 left: no inbox_extensions in json, the v2
// array as the fixture pins it, and no inbox_v1 line in text.
func TestCapabilitiesHaveNoInboxV1(t *testing.T) {
	run := func(format string) string {
		command := newCapabilitiesCommand(func() capabilityBuild { return capabilityBuild{Version: "test"} })
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetArgs([]string{"--format", format})
		if err := command.Execute(); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(run("json")), &raw); err != nil {
		t.Fatal(err)
	}
	if _, found := raw["inbox_extensions"]; found {
		t.Fatal("capabilities json has inbox_extensions")
	}
	var v2 []capabilityOperation
	if err := json.Unmarshal(raw["inbox_v2_extensions"], &v2); err != nil {
		t.Fatal(err)
	}
	var excerpt bytes.Buffer
	if err := inbox.Encode(&excerpt, struct {
		Kind              string                `json:"kind"`
		InboxV2Extensions []capabilityOperation `json:"inbox_v2_extensions"`
	}{"PlyCapabilities@1", v2}); err != nil {
		t.Fatal(err)
	}
	if fixture, err := os.ReadFile(filepath.Join(inboxV2FixtureDirectory, "capabilities-excerpt.json")); err != nil || !bytes.Equal(fixture, excerpt.Bytes()) {
		t.Fatalf("inbox_v2_extensions differ from the fixture (%v):\n%s", err, excerpt.Bytes())
	}
	if text := run("text"); strings.Contains(text, "inbox_v1") || !strings.Contains(text, "inbox_v2") {
		t.Fatalf("capabilities text %q", text)
	}
}

// v1 files beside v2 (valid or not) are neither read nor changed by v2.
func TestInboxV2WorksBesideV1FilesAndLeavesThemAlone(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	owner := filepath.Join(root, "a", "data", "inbox", "owner-1")
	v1 := map[string]string{
		filepath.Join(owner, "messages", "20261111T140100.000000000Z_"+fmt.Sprintf("conv_%032x_msg_%032x", 1, 1)+".json"): `{"kind":"InboxMessage@1"}`,
		filepath.Join(owner, "messages", "not-a-message.json"):                                                            "not json",
		filepath.Join(owner, "read", fmt.Sprintf("conv_%032x_msg_%032x", 1, 1)+".json"):                                   `{"kind":"InboxReadMark@1"}`,
		filepath.Join(owner, "read", "broken"):                                                                            "\x00",
	}
	for path, contents := range v1 {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var put inbox.MessagePutResult
	inboxV2JSON(t, root, messageV2Request(1, 1, "agent", "2026-12-10T14:00:00Z", "Svar"), &put, "message", "put", "--file", "-")
	var list inbox.ConversationList
	inboxV2JSON(t, root, "", &list, "message", "list")
	if list.TotalCount != 1 || len(list.Invalid) != 0 {
		t.Fatalf("list %+v", list)
	}
	var changes inbox.Changes
	inboxV2JSON(t, root, "", &changes, "changes")
	if len(changes.Changes) != 1 || len(changes.Invalid) != 0 {
		t.Fatalf("changes %+v", changes)
	}
	var archived inbox.ArchiveResult
	inboxV2JSON(t, root, "", &archived, "archive", "--before", "2026-12-10T15:00:00Z")
	if archived.Archived != 1 {
		t.Fatalf("archive %+v", archived)
	}
	for path, contents := range v1 {
		if after, err := os.ReadFile(path); err != nil || string(after) != contents {
			t.Fatalf("%s changed: %q %v", path, after, err)
		}
	}
}

// json errors are InboxError@2 on stdout; details carry no input or paths.
func TestInboxErrorsAreTypedAndLeakNothing(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	var put inbox.MessagePutResult
	inboxV2JSON(t, root, messageV2Request(1, 1, "agent", "2026-12-10T14:00:00Z", "Original"), &put, "message", "put", "--file", "-")
	scope := []string{"--project", "a", "--owner", "owner-1"}
	with := func(args ...string) []string { return append(append([]string{}, args...), scope...) }
	out, err := runInboxV2(t, root, messageV2Request(1, 1, "agent", "2026-12-10T14:00:00Z", "Hemmelig endring"), with("message", "put", "--file", "-", "--format", "json")...)
	result := inboxErrorOf(t, out)
	if err == nil || ExitCode(err) != 1 || !strings.HasPrefix(err.Error(), "inbox_conflict: ") || result.Class != inbox.ClassConflict || result.Retryable ||
		!reflect.DeepEqual(result.ConflictingFields, []string{"text"}) || result.ExistingPayloadSHA256 == "" || result.SubmittedPayloadSHA256 == "" || strings.Contains(out, "Hemmelig") {
		t.Fatalf("conflict %v %q", err, out)
	}
	if out, err := runInboxV2(t, root, messageV2Request(1, 1, "agent", "2026-12-10T14:00:00Z", "Hemmelig endring"), with("message", "put", "--file", "-")...); err == nil || out != "" {
		t.Fatalf("text error wrote stdout %q", out)
	}

	ids := []string{"--conversation", fmt.Sprintf("conv_%032x", 1), "--message", fmt.Sprintf("msg_%032x", 1)}
	cases := []struct {
		name  string
		args  []string
		class string
	}{
		{"flag error", with("message", "list", "--format", "json", "--limit", "secret-limit"), inbox.ClassInvalidArguments},
		{"unknown flag", with("message", "list", "--format", "json", "--secret-flag=x"), inbox.ClassInvalidArguments},
		{"missing owner", []string{"message", "list", "--format", "json", "--project", "a"}, inbox.ClassInvalidArguments},
		{"missing project", []string{"message", "list", "--format", "json", "--owner", "owner-1"}, inbox.ClassInvalidArguments},
		{"dot owner", []string{"message", "list", "--format", "json", "--project", "a", "--owner", ".."}, inbox.ClassInvalidArguments},
		{"owner checked before project", []string{"message", "list", "--format", "json", "--project", "unregistered", "--owner", ".."}, inbox.ClassInvalidArguments},
		{"limit range", with("message", "list", "--format", "json", "--limit", "51"), inbox.ClassInvalidArguments},
		{"bad cursor", with("message", "list", "--format", "json", "--cursor", "secret-cursor"), inbox.ClassInvalidArguments},
		{"bad value", with(append([]string{"message", "mark", "--format", "json", "--value", "secret-value"}, ids...)...), inbox.ClassInvalidArguments},
		{"not found", with("message", "show", "--format", "json", "--conversation", fmt.Sprintf("conv_%032x", 9), "--message", fmt.Sprintf("msg_%032x", 9)), inbox.ClassItemNotFound},
		{"positional", with("message", "list", "--format", "json", "secret-arg"), inbox.ClassInvalidArguments},
		{"unknown project", []string{"message", "list", "--format", "json", "--project", "secret-project", "--owner", "owner-1"}, string(workspace.ErrorProjectNotFound)},
		{"missing file flag", with("message", "put", "--format", "json"), inbox.ClassInvalidArguments},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, err := runInboxV2(t, root, "", c.args...)
			if err == nil || ExitCode(err) != 1 || !strings.HasPrefix(err.Error(), c.class+": ") {
				t.Fatalf("error %v", err)
			}
			result := inboxErrorOf(t, out)
			if result.Class != c.class || result.Retryable || result.ConflictingFields != nil {
				t.Fatalf("result %+v", result)
			}
			if c.class != string(workspace.ErrorProjectNotFound) && strings.Contains(out+err.Error(), "secret") {
				t.Fatalf("raw input leaked: %q %v", out, err)
			}
			if strings.Contains(out+err.Error(), root) {
				t.Fatalf("path leaked: %q", out)
			}
		})
	}
}

// A data path outside the wrapper is a typed InboxError@2 without paths.
func TestInboxDataPathOutsideWrapperIsTypedError(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "a", "data")); err != nil {
		t.Fatal(err)
	}
	out, err := runInboxV2(t, root, "", "message", "list", "--project", "a", "--owner", "owner-1", "--format", "json")
	if err == nil || ExitCode(err) != 1 || !strings.HasPrefix(err.Error(), projectdata.ClassPath+": ") {
		t.Fatalf("error %v", err)
	}
	if result := inboxErrorOf(t, out); result.Class != projectdata.ClassPath || strings.Contains(out, outside) || strings.Contains(out, root) {
		t.Fatalf("result %q", out)
	}
}

// message put reads stdin and rejects a request over 512 KiB without creating the store.
func TestInboxMessagePutRequestLimit(t *testing.T) {
	t.Parallel()
	root := createAssignmentWorkspace(t)
	oversize := messageV2Request(1, 1, "agent", "2026-12-10T14:00:00Z", strings.Repeat("x", 512*1024))
	out, err := runInboxV2(t, root, oversize, "message", "put", "--file", "-", "--project", "a", "--owner", "owner-1", "--format", "json")
	if result := inboxErrorOf(t, out); err == nil || result.Class != inbox.ClassInvalidArguments || result.Detail != "request exceeds 512 KiB" {
		t.Fatalf("%v %+v", err, result)
	}
	if _, err := os.Stat(filepath.Join(root, "a", "data", "inbox")); !os.IsNotExist(err) {
		t.Fatal("rejected put created the store")
	}
}
