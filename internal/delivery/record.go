// Package delivery carries an approved Epic to its target branch as one
// operation: squash-integrate, install, check what runs, push, and keep one
// record per delivery.
package delivery

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/deliveryid"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

const (
	RecordKind = "PlyDelivery@1"
	ListKind   = "PlyDeliveryList@1"
)

// Basis says what authorized a delivery: an answered review question or the
// caller's standing mandate, which Ply records but does not check.
type Basis string

const (
	BasisApproval Basis = "approval"
	BasisMandate  Basis = "mandate"
)

type Status string

const (
	StatusIntegrated    Status = "integrated"
	StatusInstalled     Status = "installed"
	StatusInstallFailed Status = "install_failed"
	StatusReverted      Status = "reverted"
)

// Record is one delivery of one Epic repository binding, written only for a
// confirmed outcome. PushedOID is the commit this delivery last pushed.
type Record struct {
	ID              string        `json:"id"`
	ProjectID       string        `json:"project_id"`
	RepoID          string        `json:"repo_id"`
	EpicID          string        `json:"epic_id"`
	Title           *string       `json:"title"`
	TargetRef       string        `json:"target_ref"`
	QuestionID      *string       `json:"question_id"`
	PublicationKey  *string       `json:"publication_key"`
	Basis           Basis         `json:"basis"`
	ApprovedOID     string        `json:"approved_oid"`
	CheckedOID      string        `json:"checked_oid"`
	IntegratedOID   string        `json:"integrated_oid"`
	InstalledCommit *string       `json:"installed_commit"`
	RevertIntent    *RevertIntent `json:"revert_intent"`
	RevertOID       *string       `json:"revert_oid"`
	PushedOID       *string       `json:"pushed_oid"`
	Status          Status        `json:"status"`
	Failure         *string       `json:"failure"`
	BacklogItems    []string      `json:"backlog_items"`
	HeldOpen        []HeldOpen    `json:"held_open,omitempty"`
	IntegratedAt    string        `json:"integrated_at"`
	InstalledAt     *string       `json:"installed_at"`
	RevertedAt      *string       `json:"reverted_at"`
	UpdatedAt       string        `json:"updated_at"`
}

// HeldOpen is a backlog item the delivery left open because note Note (1-based)
// by Author, "" when it has none, came after the work started.
type HeldOpen struct {
	Item   string `json:"item"`
	Note   int    `json:"note"`
	Author string `json:"author"`
}

// AuthorName is Author, or "an unknown author" for a note without one.
func (h HeldOpen) AuthorName() string {
	if h.Author == "" {
		return "an unknown author"
	}
	return h.Author
}

type storedRecord struct {
	Kind          string `json:"kind"`
	SchemaVersion int    `json:"schema_version"`
	Record
}

// Error classes of the delivery operation; approval errors keep the classes
// of the workspace approval check.
const (
	ClassInvalidArguments = "delivery_invalid_arguments"
	ClassNotFound         = "delivery_not_found"
	ClassState            = "delivery_state"
	ClassRecipe           = "delivery_recipe_invalid"
	ClassGit              = "delivery_git"
	ClassConflict         = "delivery_conflict"
	ClassTargetMoved      = "delivery_target_moved"
	ClassCheckFailed      = "delivery_check_failed"
	ClassCheckTimeout     = "delivery_check_timeout"
	ClassCheckInterrupted = "delivery_check_interrupted"
	ClassInstallFailed    = "delivery_install_failed"
	ClassIO               = "delivery_io"
)

type Error struct{ Class, Detail string }

func (e *Error) Error() string { return e.Class + ": " + e.Detail }

func fail(class, format string, args ...any) error {
	return &Error{Class: class, Detail: fmt.Sprintf(format, args...)}
}

// RecordID names the delivery of an Epic to one repository.
func RecordID(epic, repo string) (string, error) {
	id, ok := deliveryid.Of(epic, repo)
	if !ok {
		return "", fail(ClassInvalidArguments, "Epic %q and repository %q must be plain IDs", epic, repo)
	}
	return id, nil
}

// Load reads one record from the Project's delivery directory.
func Load(dir, id string) (Record, error) {
	if !deliveryid.Valid(id) {
		return Record{}, fail(ClassInvalidArguments, "%q is not a delivery ID (<epic>.<repo>)", id)
	}
	rec, found, err := load(dir, id)
	if err == nil && !found {
		err = fail(ClassNotFound, "delivery %s is not recorded", id)
	}
	return rec, err
}

func load(dir, id string) (Record, bool, error) {
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if errors.Is(err, fs.ErrNotExist) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, fail(ClassIO, "read delivery %s: %v", id, err)
	}
	var stored storedRecord
	if err := json.Unmarshal(data, &stored); err != nil || stored.Kind != RecordKind || stored.ID != id {
		return Record{}, false, fail(ClassIO, "delivery %s is not a valid %s record", id, RecordKind)
	}
	if stored.CheckedOID == "" {
		return Record{}, false, fail(ClassIO, "delivery %s has no checked_oid; a record written before checked_oid existed needs checked_oid set to its approved_oid", id)
	}
	return stored.Record, true, nil
}

func save(dir string, rec *Record, now time.Time) error {
	rec.UpdatedAt = stamp(now)
	data, err := json.MarshalIndent(storedRecord{RecordKind, 1, *rec}, "", "  ")
	if err != nil {
		return fail(ClassIO, "encode delivery %s: %v", rec.ID, err)
	}
	if err := atomicfile.Replace(filepath.Join(dir, rec.ID+".json"), append(data, '\n'), 0o600); err != nil {
		return fail(ClassIO, "write delivery %s: %v", rec.ID, err)
	}
	return nil
}

// List returns every record in the directory, oldest integration first.
func List(dir string) ([]Record, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []Record{}, nil
	}
	if err != nil {
		return nil, fail(ClassIO, "read deliveries: %v", err)
	}
	out := []Record{}
	for _, entry := range entries {
		id, ok := strings.CutSuffix(entry.Name(), ".json")
		if !ok || !entry.Type().IsRegular() {
			continue
		}
		rec, _, err := load(dir, id)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IntegratedAt != out[j].IntegratedAt {
			return out[i].IntegratedAt < out[j].IntegratedAt
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// lock holds the repository's lock file for the whole operation, so two
// deliveries or reverts to the same repository never run at once.
func lock(dir, repo string) (func(), error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fail(ClassIO, "create delivery directory: %v", err)
	}
	l, err := filelock.Acquire(filepath.Join(dir, repo+".lock"), filelock.Options{})
	if err != nil {
		return nil, fail(ClassIO, "lock deliveries to %s: %v", repo, err)
	}
	return func() { _ = l.Release() }, nil
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func ptr(s string) *string { return &s }
