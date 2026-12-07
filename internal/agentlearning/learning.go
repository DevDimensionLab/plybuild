// Package agentlearning stores immutable learning records for one agent.
// The caller owns workspace/project/name resolution and definition checks.
package agentlearning

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

const (
	recordKind     = "PlyAgentLearning@1"
	listKind       = "PlyAgentLearningList@1"
	maxRecordBytes = 32 * 1024
)

var idPattern = regexp.MustCompile(`^lrn-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// Record is one stored learning event. Its directory identifies the agent.
type Record struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	ID            string `json:"id"`
	RecordedAt    string `json:"recorded_at"`
	What          string `json:"what"`
	Evidence      string `json:"evidence"`
	Next          string `json:"next"`
}

type InvalidFile struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

type ListResult struct {
	Kind          string        `json:"kind"`
	SchemaVersion int           `json:"schema_version"`
	Items         []Record      `json:"items"`
	Invalid       []InvalidFile `json:"invalid"`
}

type Store struct {
	dir string
	now func() time.Time
}

// Open selects an absolute learning directory without creating it.
func Open(directory string, now func() time.Time) Store {
	return Store{dir: directory, now: now}
}

// Add assigns a fresh UUID and atomically writes a complete record. There is no
// update or delete operation; subsequent adds leave existing records untouched.
func (s Store) Add(what, evidence, next string) (Record, error) {
	if !filepath.IsAbs(s.dir) {
		return Record{}, fmt.Errorf("learning directory must be absolute")
	}
	var id [16]byte
	_, _ = rand.Read(id[:])
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	r := Record{Kind: recordKind, SchemaVersion: 1,
		ID:         fmt.Sprintf("lrn-%x-%x-%x-%x-%x", id[:4], id[4:6], id[6:8], id[8:10], id[10:]),
		RecordedAt: s.now().UTC().Format(time.RFC3339Nano), What: what, Evidence: evidence, Next: next}
	if err := r.validate(); err != nil {
		return Record{}, err
	}
	raw, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return Record{}, err
	}
	raw = append(raw, '\n')
	if len(raw) > maxRecordBytes {
		return Record{}, fmt.Errorf("learning record exceeds 32 KiB")
	}
	if err := os.MkdirAll(s.dir, 0755); err != nil {
		return Record{}, err
	}
	path := filepath.Join(s.dir, r.ID+".json")
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		if err != nil {
			return Record{}, err
		}
		return Record{}, fmt.Errorf("learning record already exists: %s", r.ID)
	}
	if err := atomicfile.Replace(path, raw, 0644); err != nil {
		return Record{}, err
	}
	return r, nil
}

// List returns the newest records and all unreadable files, including those
// outside the requested limit. Reading never creates the directory.
func (s Store) List(limit int) (ListResult, error) {
	result := ListResult{Kind: listKind, SchemaVersion: 1, Items: []Record{}, Invalid: []InvalidFile{}}
	if !filepath.IsAbs(s.dir) {
		return result, fmt.Errorf("learning directory must be absolute")
	}
	if limit < 1 {
		return result, fmt.Errorf("--limit must be positive")
	}
	entries, err := os.ReadDir(s.dir)
	if os.IsNotExist(err) {
		return result, nil
	}
	if err != nil {
		return result, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		record, err := s.read(name)
		if err != nil {
			result.Invalid = append(result.Invalid, InvalidFile{File: name, Error: err.Error()})
		} else {
			result.Items = append(result.Items, record)
		}
	}
	sort.Slice(result.Items, func(i, j int) bool {
		a, b := result.Items[i], result.Items[j]
		ta, _ := time.Parse(time.RFC3339Nano, a.RecordedAt)
		tb, _ := time.Parse(time.RFC3339Nano, b.RecordedAt)
		if ta.Equal(tb) {
			return a.ID < b.ID
		}
		return ta.After(tb)
	})
	if len(result.Items) > limit {
		result.Items = result.Items[:limit]
	}
	return result, nil
}

func (s Store) read(name string) (Record, error) {
	var r Record
	path := filepath.Join(s.dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return r, fmt.Errorf("cannot inspect file")
	}
	if !info.Mode().IsRegular() {
		return r, fmt.Errorf("not a regular file")
	}
	if info.Size() > maxRecordBytes {
		return r, fmt.Errorf("record exceeds 32 KiB")
	}
	f, err := os.Open(path)
	if err != nil {
		return r, fmt.Errorf("cannot read file")
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxRecordBytes+1))
	if err != nil {
		return r, fmt.Errorf("cannot read file")
	}
	if len(raw) > maxRecordBytes {
		return r, fmt.Errorf("record exceeds 32 KiB")
	}
	// Unmarshal tolerates unknown fields, but rejects trailing JSON or garbage.
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, fmt.Errorf("invalid JSON")
	}
	if err := r.validate(); err != nil {
		return r, err
	}
	if name != r.ID+".json" {
		return r, fmt.Errorf("id does not match file name")
	}
	return r, nil
}

func (r Record) validate() error {
	if r.Kind != recordKind || r.SchemaVersion != 1 {
		return fmt.Errorf("unsupported learning record schema")
	}
	if !idPattern.MatchString(r.ID) {
		return fmt.Errorf("id must be lrn-<uuid>")
	}
	if _, err := time.Parse(time.RFC3339Nano, r.RecordedAt); err != nil {
		return fmt.Errorf("invalid recorded_at")
	}
	for _, field := range []struct{ name, value string }{{"what", r.What}, {"evidence", r.Evidence}, {"next", r.Next}} {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%s must not be empty", field.name)
		}
	}
	return nil
}
