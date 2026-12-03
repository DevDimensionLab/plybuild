package issuesources

import (
	"bytes"
	"encoding/json"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/devdimensionlab/plybuild/internal/testutil"
)

func TestMain(m *testing.M) { os.Exit(testutil.Isolate(m)) }

const validIssue = `{"key":"DEMO-1","title":"Fix","url":"https://example.test/1","status":"In Review","status_category":"in_progress","updated_at":"2026-12-02T14:30:00Z"}`
const successHeader = `{"kind":"PlyIssueSource@1","schema_version":1,"status":"ok","truncated":false`
const errorHeader = `{"kind":"PlyIssueSource@1","schema_version":1,"status":"error","error":`

func TestSourceDocumentOutput(t *testing.T) {
	input := successHeader + `,"unknown":"hidden","issues":[` +
		strings.TrimSuffix(validIssue, "}") + `,"project":"DEMO","type":"Task","priority":"High","created_at":"2026-11-20T09:00:00Z","due_date":"2026-12-10","pull_requests":[{"url":"https://example.test/pull/7","title":"Review","extra":"hidden"},{"url":"https://example.test/pull/8"}],"TITLE":"hidden","source":"hidden"},` +
		strings.Replace(validIssue, "DEMO-1", "DEMO-2", 1) + `]}`
	doc, err := decodeSource([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(doc.Issues)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"title":"Fix"`, `"project":"DEMO"`, `"type":"Task"`, `"priority":"High"`, `"created_at":"2026-11-20T09:00:00Z"`, `"due_date":"2026-12-10"`, `"title":"Review"`, `"title":null`, `"project":null`, `"type":null`, `"priority":null`, `"created_at":null`, `"due_date":null`, `"pull_requests":[]`} {
		if !bytes.Contains(got, []byte(want)) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if bytes.Contains(got, []byte("hidden")) {
		t.Fatalf("forwarded unknown field: %s", got)
	}

	input = errorHeader + `{"code":"future_code","description":"` + strings.Repeat("å", 501) + `","unknown":"hidden"}}`
	doc, err = decodeSource([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	got, err = json.Marshal(doc.Error)
	if err != nil || string(got) != `{"code":"future_code","description":"`+strings.Repeat("å", 500)+`","retry_after":null}` {
		t.Fatalf("error payload %s, %v", got, err)
	}
}

func TestSourceDocumentValidation(t *testing.T) {
	document := func(issues string) string { return successHeader + `,"issues":[` + issues + `]}` }
	var many []string
	for i := range 201 {
		many = append(many, strings.Replace(validIssue, "DEMO-1", "DEMO-"+strconv.Itoa(i), 1))
	}
	cases := map[string]string{
		"not JSON":            "garbage",
		"null":                "null",
		"trailing JSON":       document(validIssue) + " {}",
		"wrong kind":          strings.Replace(document(validIssue), "PlyIssueSource@1", "Different", 1),
		"wrong schema":        strings.Replace(document(validIssue), `"schema_version":1`, `"schema_version":2`, 1),
		"wrong status":        strings.Replace(document(validIssue), `"status":"ok"`, `"status":"other"`, 1),
		"invalid truncated":   strings.Replace(document(validIssue), `"truncated":false`, `"truncated":null`, 1),
		"missing issues":      successHeader + "}",
		"invalid issues":      successHeader + `,"issues":null}`,
		"null issue":          document("null"),
		"duplicate":           document(validIssue + "," + validIssue),
		"too many":            document(strings.Join(many, ",")),
		"invalid url":         document(strings.Replace(validIssue, "https:", "http:", 1)),
		"missing host":        document(strings.Replace(validIssue, "https://example.test/1", "https:///1", 1)),
		"invalid category":    document(strings.Replace(validIssue, "in_progress", "review", 1)),
		"invalid updated":     document(strings.Replace(validIssue, "2026-12-02T14:30:00Z", "yesterday", 1)),
		"invalid project":     document(strings.TrimSuffix(validIssue, "}") + `,"project":10}`),
		"invalid type":        document(strings.TrimSuffix(validIssue, "}") + `,"type":false}`),
		"invalid priority":    document(strings.TrimSuffix(validIssue, "}") + `,"priority":[]}`),
		"invalid created":     document(strings.TrimSuffix(validIssue, "}") + `,"created_at":"2026-12-10"}`),
		"invalid due":         document(strings.TrimSuffix(validIssue, "}") + `,"due_date":"2026-12-32"}`),
		"invalid PR list":     document(strings.TrimSuffix(validIssue, "}") + `,"pull_requests":{}}`),
		"invalid PR":          document(strings.TrimSuffix(validIssue, "}") + `,"pull_requests":[null]}`),
		"invalid PR url":      document(strings.TrimSuffix(validIssue, "}") + `,"pull_requests":[{"url":"http://example.test"}]}`),
		"missing PR url":      document(strings.TrimSuffix(validIssue, "}") + `,"pull_requests":[{"title":"Fix"}]}`),
		"invalid PR title":    document(strings.TrimSuffix(validIssue, "}") + `,"pull_requests":[{"url":"https://example.test","title":5}]}`),
		"missing error":       `{"kind":"PlyIssueSource@1","schema_version":1,"status":"error"}`,
		"null error":          errorHeader + `null}`,
		"invalid code":        errorHeader + `{"code":"not-a-code","description":"x"}}`,
		"long code":           errorHeader + `{"code":"` + strings.Repeat("a", 41) + `","description":"x"}}`,
		"missing description": errorHeader + `{"code":"failed"}}`,
		"invalid description": errorHeader + `{"code":"failed","description":null}}`,
		"invalid retry":       errorHeader + `{"code":"failed","description":"x","retry_after":"tomorrow"}}`,
	}
	for _, key := range []string{"key", "title", "url", "status", "status_category", "updated_at"} {
		var issue map[string]any
		if err := json.Unmarshal([]byte(validIssue), &issue); err != nil {
			t.Fatal(err)
		}
		issue[key] = ""
		cases["empty "+key] = document(string(mustJSON(t, issue)))
		delete(issue, key)
		cases["missing "+key] = document(string(mustJSON(t, issue)))
	}
	if _, err := decodeSource([]byte(document(strings.Join(many[:200], ",")))); err != nil {
		t.Fatalf("valid 200-issue fixture: %v", err)
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeSource([]byte(input)); err == nil {
				t.Fatal("accepted invalid document")
			}
		})
	}
}

func mustJSON(t *testing.T, value any) []byte {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
