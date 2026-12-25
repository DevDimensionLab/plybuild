// Package workspacedef reads and updates the workspace definitions file
// ply-workspace.json under the workspace's projects.lock. Identifier, path
// and Git rules belong to the caller's check.
package workspacedef

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/canonicaljson"
	"github.com/devdimensionlab/plybuild/internal/filelock"
)

// File lives beside .ply, independently of disposable runtime data.
const File = "ply-workspace.json"

// Absent is the basis digest of a missing definitions file.
const Absent = "absent"

type Definitions struct {
	extensions
	FormatVersion int       `json:"format_version"`
	Projects      []Project `json:"projects"`
}
type Agent struct {
	extensions
	Name     string        `json:"name"`
	Role     string        `json:"role"`
	Repo     string        `json:"repo"`
	Work     string        `json:"work"`
	Provider string        `json:"provider,omitempty"`
	Model    string        `json:"model,omitempty"`
	Handoff  *AgentHandoff `json:"handoff,omitempty"`
	Read     []string      `json:"read"`
	Prompt   string        `json:"prompt"`
	Enabled  bool          `json:"enabled"`
}
type AgentHandoff struct {
	extensions
	File string `json:"file"`
	Form string `json:"form"`
}

type Project struct {
	extensions
	Agents     []Agent     `json:"agents,omitempty"`
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Wrapper    string      `json:"wrapper"`
	Repos      []Repo      `json:"repos"`
	Companions []Companion `json:"companions,omitempty"`
	Knowledge  *Knowledge  `json:"knowledge,omitempty"` // curated knowledge source; absent when not set
	// GoToolchain is the Go version target of the Project's repositories, as
	// the toolchain line of go.mod writes it; absent when not set.
	GoToolchain string `json:"go_toolchain,omitempty"`
}
type Repo struct {
	extensions
	ID      string `json:"id"`
	Path    string `json:"path"`
	Remote  string `json:"remote,omitempty"`  // clone URL; absent when the repository has none
	Wrapper string `json:"wrapper,omitempty"` // directory enclosing the repository; absent when not set
}

// Equal compares the known fields of two repository definitions.
func (r Repo) Equal(other Repo) bool {
	r.extensions, other.extensions = extensions{}, extensions{}
	return r == other
}

// Companion is a directory with a role in a Project: planning, docs or other.
// It may also be one of the Project's repositories; a planning repository is
// both a repository and a companion with role planning.
type Companion struct {
	extensions
	Role string `json:"role"`
	Path string `json:"path"`
}

// Equal compares the known fields of two companion definitions.
func (c Companion) Equal(other Companion) bool {
	c.extensions, other.extensions = extensions{}, extensions{}
	return c == other
}

// Knowledge points to a Project's curated knowledge: the directory Path,
// relative to the worktree of the Project repository Repo. Only the knowledge
// command checks it, so a bad pointer never stops reading the workspace.
type Knowledge struct {
	extensions
	Repo string `json:"repo"`
	Path string `json:"path"`
}

// Effect is what an Update did to the definitions file.
type Effect string

const (
	NotAttempted Effect = "not_attempted"
	Completed    Effect = "completed"
	NoEffect     Effect = "no_effect"
	Unknown      Effect = "unknown"
)

type Result struct {
	Effect  Effect
	Changed bool
}

type Kind string

const (
	KindUsage      Kind = "usage"
	KindNotRegular Kind = "not_regular"
	KindInvalid    Kind = "invalid"
	KindSchema     Kind = "schema"
	KindFormat     Kind = "format"
	KindMissing    Kind = "missing"
	KindNotFound   Kind = "not_found"
	KindConflict   Kind = "conflict"
	KindPublish    Kind = "publish"
	KindReadback   Kind = "readback"
)

type Error struct {
	Kind   Kind
	Path   string
	Detail string
	Err    error
}

func (e *Error) Error() string {
	message := string(e.Kind)
	if e.Path != "" {
		message += " " + e.Path
	}
	if e.Detail != "" {
		message += ": " + e.Detail
	}
	if e.Err != nil {
		message += ": " + e.Err.Error()
	}
	return message
}

func (e *Error) Unwrap() error { return e.Err }

// Read returns the definitions and the digest of their raw bytes, or
// (nil, Absent, nil) when the file does not exist. OS errors are returned as is.
func Read(root string) (*Definitions, string, error) {
	path := filepath.Join(root, File)
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, Absent, nil
	}
	if err != nil {
		return nil, "", err
	}
	if !info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0 {
		return nil, "", &Error{Kind: KindNotRegular, Path: path, Detail: "definitions must be a regular file"}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	defs, err := decode(path, raw)
	if err != nil {
		return nil, "", err
	}
	return defs, digest(raw), nil
}

func decode(path string, raw []byte) (*Definitions, error) {
	if _, err := canonicaljson.DecodeStrict(raw); err != nil {
		return nil, &Error{Kind: KindInvalid, Path: path, Detail: "invalid definitions", Err: err}
	}
	var out Definitions
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, &Error{Kind: KindSchema, Path: path, Detail: err.Error()}
	}
	if out.FormatVersion != 1 || out.Projects == nil {
		return nil, &Error{Kind: KindFormat, Path: path, Detail: "expected format_version 1 and projects array"}
	}
	for _, p := range out.Projects {
		if p.GoToolchain != "" && !goToolchain.MatchString(p.GoToolchain) {
			return nil, &Error{Kind: KindSchema, Path: path, Detail: fmt.Sprintf("go_toolchain of Project %s must be a Go version like go1.27.4", p.ID)}
		}
		for _, r := range p.Repos {
			if len(r.Remote) > maxRemoteBytes || strings.IndexFunc(r.Remote, unicode.IsSpace) >= 0 || strings.IndexFunc(r.Remote, unicode.IsControl) >= 0 {
				return nil, &Error{Kind: KindSchema, Path: path, Detail: fmt.Sprintf("remote of repository %s in Project %s must be one URL without spaces", r.ID, p.ID)}
			}
		}
	}
	if _, err := transferExtensions(raw, &out, false); err != nil {
		return nil, &Error{Kind: KindSchema, Path: path, Detail: err.Error()}
	}
	return &out, nil
}

func digest(raw []byte) string {
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// maxRemoteBytes bounds a remote URL.
const maxRemoteBytes = 1024

// AddRepo appends {id, path, remote} to project's repos. An identical member
// is no change, and an empty remote matches any; a member without remote gets
// the remote. The same id with another path or remote is a conflict.
func AddRepo(d *Definitions, project, id, path, remote string) (bool, error) {
	for i := range d.Projects {
		p := &d.Projects[i]
		if p.ID != project {
			continue
		}
		for j, r := range p.Repos {
			if r.ID == id && r.Path != path {
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("repository %s of Project %s is already defined with path %s", id, project, r.Path)}
			}
			if r.ID != id {
				continue
			}
			switch {
			case remote == "" || r.Remote == remote:
				return false, nil
			case r.Remote == "":
				p.Repos[j].Remote = remote
				return true, nil
			}
			return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("repository %s of Project %s is already defined with remote %s", id, project, r.Remote)}
		}
		p.Repos = append(p.Repos, Repo{ID: id, Path: path, Remote: remote})
		return true, nil
	}
	return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// RemoveRepo removes the member {id, path} from project's repos; its
// companions stay. An absent id is no change; the same id with another path is
// a conflict.
func RemoveRepo(d *Definitions, project, id, path string) (bool, error) {
	for i := range d.Projects {
		p := &d.Projects[i]
		if p.ID != project {
			continue
		}
		for j, r := range p.Repos {
			if r.ID == id && r.Path != path {
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("repository %s of Project %s is defined with path %s, not %s", id, project, r.Path, path)}
			}
			if r.ID == id {
				p.Repos = append(append([]Repo{}, p.Repos[:j]...), p.Repos[j+1:]...)
				return true, nil
			}
		}
		return false, nil
	}
	return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// RemoveCompanions removes the companions of project with path, whatever their
// role, into a new slice, and reports whether there were any.
func RemoveCompanions(d *Definitions, project, path string) bool {
	for i := range d.Projects {
		p := &d.Projects[i]
		if p.ID != project {
			continue
		}
		var kept []Companion
		for _, c := range p.Companions {
			if c.Path != path {
				kept = append(kept, c)
			}
		}
		if len(kept) == len(p.Companions) {
			return false
		}
		p.Companions = kept
		return true
	}
	return false
}

// MoveRepo gives the member id of project the ID newID, the path and the
// remote, keeping its wrapper. newID may be id; another member's ID is a
// conflict. An identical member is no change.
func MoveRepo(d *Definitions, project, id, newID, path, remote string) (bool, error) {
	for i := range d.Projects {
		p := &d.Projects[i]
		if p.ID != project {
			continue
		}
		member := -1
		for j, r := range p.Repos {
			if r.ID == newID && newID != id {
				return false, &Error{Kind: KindConflict, Detail: fmt.Sprintf("repository %s of Project %s is already defined", newID, project)}
			}
			if r.ID == id {
				member = j
			}
		}
		if member < 0 {
			return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("repository %s is not a member of Project %s", id, project)}
		}
		r := &p.Repos[member]
		if r.ID == newID && r.Path == path && r.Remote == remote {
			return false, nil
		}
		r.ID, r.Path, r.Remote = newID, path, remote
		for i := range p.Agents {
			if p.Agents[i].Repo == id {
				p.Agents[i].Repo = newID
			}
		}
		return true, nil
	}
	return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// goToolchain is a released Go version as the toolchain line of go.mod names it.
var goToolchain = regexp.MustCompile(`^go[0-9]+\.[0-9]+\.[0-9]+$`)

// SetGoToolchain sets the Go version target of project. The same value is no
// change; a value that is not a released Go version is a usage error.
func SetGoToolchain(d *Definitions, project, toolchain string) (bool, error) {
	if !goToolchain.MatchString(toolchain) {
		return false, &Error{Kind: KindUsage, Detail: fmt.Sprintf("Go version %q must look like go1.27.4", toolchain)}
	}
	for i := range d.Projects {
		if d.Projects[i].ID != project {
			continue
		}
		changed := d.Projects[i].GoToolchain != toolchain
		d.Projects[i].GoToolchain = toolchain
		return changed, nil
	}
	return false, &Error{Kind: KindNotFound, Detail: fmt.Sprintf("Project %s is not defined", project)}
}

// hooks is a private, per-call test seam; production has no mutable hooks.
type hooks struct {
	beforeFresh func()
	replace     func(string, []byte, fs.FileMode) error
}

func systemHooks() hooks {
	return hooks{beforeFresh: func() {}, replace: atomicfile.Replace}
}

// Create writes definitions without Projects when root has none, while
// holding <root>/.ply/projects.lock. Existing definitions are left unchanged.
func Create(root string) error {
	return WithLock(root, func() error {
		path := filepath.Join(root, File)
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		raw, err := json.MarshalIndent(Definitions{FormatVersion: 1, Projects: []Project{}}, "", "  ")
		if err != nil {
			return err
		}
		return atomicfile.Replace(path, append(raw, '\n'), 0o644)
	})
}

// Update applies mutate to a copy of the definitions whose digest is basis
// while holding <root>/.ply/projects.lock. check runs on the current
// definitions and on a changed candidate before anything is written; it must
// not take projects.lock. Lock and release failures are filelock errors.
func Update(root, basis string, mutate func(*Definitions) (bool, error), check func(Definitions) error) (Result, error) {
	return update(root, basis, mutate, check, systemHooks())
}

func update(root, basis string, mutate func(*Definitions) (bool, error), check func(Definitions) error, h hooks) (Result, error) {
	if mutate == nil || check == nil {
		return Result{Effect: NotAttempted}, &Error{Kind: KindUsage, Detail: "mutate and check are required"}
	}
	result := Result{Effect: NotAttempted}
	err := WithLock(root, func() error {
		var err error
		result, err = updateLocked(root, basis, mutate, check, h)
		return err
	})
	return result, err
}

// Apply is Update against the definitions as they are under the lock, so
// concurrent Applies serialize instead of conflicting.
func Apply(root string, mutate func(*Definitions) (bool, error), check func(Definitions) error) (Result, error) {
	if mutate == nil || check == nil {
		return Result{Effect: NotAttempted}, &Error{Kind: KindUsage, Detail: "mutate and check are required"}
	}
	result := Result{Effect: NotAttempted}
	err := WithLock(root, func() error {
		_, basis, err := Read(root)
		if err != nil {
			return err
		}
		result, err = updateLocked(root, basis, mutate, check, systemHooks())
		return err
	})
	return result, err
}

// WithLock runs fn while holding <root>/.ply/projects.lock, the lock Update
// takes. fn must not take projects.lock. Lock and release failures are
// filelock errors; a release failure after fn failed is errors.Join(fnErr, releaseErr).
// fn's own error is returned unchanged.
func WithLock(root string, fn func() error) error {
	if fn == nil {
		return &Error{Kind: KindUsage, Detail: "fn is required"}
	}
	lock, err := filelock.Acquire(filepath.Join(root, ".ply", "projects.lock"), filelock.Options{})
	if err != nil {
		return err
	}
	err = fn()
	if releaseErr := lock.Release(); releaseErr != nil {
		if err != nil {
			return errors.Join(err, releaseErr)
		}
		return releaseErr
	}
	return err
}

func updateLocked(root, basis string, mutate func(*Definitions) (bool, error), check func(Definitions) error, h hooks) (Result, error) {
	path := filepath.Join(root, File)
	notAttempted := Result{Effect: NotAttempted}
	current, currentDigest, err := Read(root)
	if err != nil {
		return notAttempted, err
	}
	if current == nil {
		return notAttempted, &Error{Kind: KindMissing, Path: path, Detail: "definitions do not exist"}
	}
	if currentDigest != basis {
		return notAttempted, &Error{Kind: KindConflict, Path: path, Detail: "definitions changed since they were read"}
	}
	if err := check(clone(*current)); err != nil {
		return notAttempted, err
	}
	candidate := clone(*current)
	changed, err := mutate(&candidate)
	if err != nil {
		return notAttempted, err
	}
	if !changed {
		return Result{Effect: Completed}, nil
	}
	if err := check(clone(candidate)); err != nil {
		return notAttempted, err
	}
	raw, err := marshalDefinitions(&candidate)
	if err != nil {
		return notAttempted, err
	}
	raw = append(raw, '\n')

	// A fresh raw read narrows the window against editors that ignore the lock;
	// it is not an atomic compare-and-swap.
	h.beforeFresh()
	info, err := os.Lstat(path)
	if err != nil {
		return notAttempted, err
	}
	fresh, err := os.ReadFile(path)
	if err != nil {
		return notAttempted, err
	}
	if digest(fresh) != basis {
		return notAttempted, &Error{Kind: KindConflict, Path: path, Detail: "definitions changed before they were replaced"}
	}
	replaced := h.replace(path, raw, info.Mode().Perm())
	_, after, readErr := Read(root)
	switch {
	case readErr == nil && after == digest(raw):
		return Result{Effect: Completed, Changed: true}, nil
	case readErr == nil && after == basis:
		return Result{Effect: NoEffect}, &Error{Kind: KindPublish, Path: path, Detail: "definitions were not replaced", Err: replaced}
	default:
		cause := replaced
		if cause == nil {
			cause = readErr
		} else if readErr != nil {
			cause = errors.Join(replaced, readErr)
		}
		return Result{Effect: Unknown}, &Error{Kind: KindReadback, Path: path, Detail: "definitions hold unexpected content after replacement", Err: cause}
	}
}

func clone(d Definitions) Definitions {
	out := d
	out.Projects = make([]Project, len(d.Projects))
	for i, p := range d.Projects {
		// Keep nil and empty slices apart: they marshal as null and [].
		if p.Repos != nil {
			p.Repos = append([]Repo{}, p.Repos...)
		}
		if p.Companions != nil {
			p.Companions = append([]Companion{}, p.Companions...)
		}
		if p.Knowledge != nil {
			knowledge := *p.Knowledge
			p.Knowledge = &knowledge
		}
		if p.Agents != nil {
			p.Agents = append([]Agent{}, p.Agents...)
			for j := range p.Agents {
				a := &p.Agents[j]
				if a.Read != nil {
					a.Read = append([]string{}, a.Read...)
				}
				if a.Handoff != nil {
					h := *a.Handoff
					a.Handoff = &h
				}
			}
		}
		out.Projects[i] = p
	}
	return out
}
