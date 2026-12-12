// Package agentregister is the register of agents on this machine: one JSON
// file per session in a directory, written by the agent itself (ply agent
// hello) or by the operation that started it. A post has no expiry; Forget
// removes it. Merge joins the posts with what Herdr sees and the agents' own
// status posts, and computes the deviations.
// Errors are *Error with a fixed Class and a detail without paths or input.
package agentregister

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

// Error classes shared with the CLI contract.
const (
	ClassInvalidArguments = "agent_register_invalid_arguments"
	ClassIOError          = "agent_register_io_error"
)

// Error is one `<class>: <detail>` failure.
type Error struct{ Class, Detail string }

func (e *Error) Error() string { return e.Class + ": " + e.Detail }

// Who wrote a post: the agent itself, or the Ply operation that started it.
const (
	StartedByAgent = "agent"
	StartedByPly   = "ply"
)

// Providers are the agents a session can belong to.
var Providers = []string{"claude", "codex"}

// QuotaOverride records the reason and quota evidence for an explicitly overridden start.
type QuotaOverride struct {
	Reason string            `json:"reason"`
	Code   string            `json:"code"`
	Rates  map[string]string `json:"rates"`
}

// Record is the post of one session. Actor, <provider>:<session>, is the key;
// Name is the identity everything stored uses. Project, Repo, Task and Model
// are empty when they are not set.
type Record struct {
	QuotaOverride *QuotaOverride `json:"quota_override,omitempty"`

	Actor        string `json:"actor"`
	Name         string `json:"name"`
	Role         string `json:"role"`
	Project      string `json:"project"`
	Repo         string `json:"repo"`
	Task         string `json:"task"`
	Cwd          string `json:"cwd"`
	Provider     string `json:"provider"`
	Model        string `json:"model"`
	Effort       string `json:"effort,omitempty"`
	RegisteredAt string `json:"registered_at"`
	StartedBy    string `json:"started_by"`
	// RegisteredPane is the Herdr pane the session registered from, or ""
	// outside Herdr. Bind, and with it Merge, message delivery and agent
	// start, uses it when Herdr shows an older session there.
	RegisteredPane string `json:"registered_pane,omitempty"`
	// HerdrSessionAtRegister is the other actor Herdr showed in that pane at
	// hello, if any. Each hello replaces it.
	HerdrSessionAtRegister string `json:"herdr_session_at_register,omitempty"`
}

// InvalidFile is a file that cannot be read; File is only its name.
type InvalidFile struct {
	File  string `json:"file"`
	Error string `json:"error"`
}

// Store reads and writes the posts of one directory.
type Store struct {
	dir string
	now func() time.Time
}

// Open returns the store for directory, the absolute register directory
// itself, with the clock now. Nothing is created until Put.
func Open(directory string, now func() time.Time) Store {
	return Store{dir: directory, now: now}
}

const (
	fileSuffix    = ".json"
	schemaVersion = 1
	maxFileBytes  = 16 << 10
	maxTextRunes  = 200
	maxCwdRunes   = 1024
	timeLayout    = "2006-01-02T15:04:05Z"
)

var (
	// NamePattern is the rule for an agent's name.
	NamePattern  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	actorPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,19}:[A-Za-z0-9._-]{1,80}$`)
	filePattern  = regexp.MustCompile(`^[0-9a-f]{32}\.json$`)
)

// document is the content of one post file.
type document struct {
	SchemaVersion int `json:"schema_version"`
	Record
}

// Put replaces the post of r.Actor with r, registered now, and returns it.
func (s Store) Put(r Record) (Record, error) {
	return s.writeLocked(func() (Record, error) { return s.put(r) })
}

// RegisterStart records a launch, preserving session-reported choices on resume.
func (s Store) RegisterStart(r Record, resume bool) (Record, error) {
	return s.writeLocked(func() (Record, error) {
		if resume {
			if _, err := os.Lstat(s.path(r.Actor)); err == nil {
				old, detail := s.read(fileName(r.Actor))
				if detail != "" {
					return Record{}, ioError("read existing post", errors.New(detail))
				}
				r.Model, r.Effort, r.QuotaOverride = old.Model, old.Effort, old.QuotaOverride
			} else if !errors.Is(err, fs.ErrNotExist) {
				return Record{}, ioError("read existing post", err)
			}
		}
		return s.put(r)
	})
}

// Hello changes only fields supplied by the session, preserving launch metadata.
func (s Store) Hello(r Record, supplied map[string]bool) (Record, error) {
	return s.writeLocked(func() (Record, error) {
		if _, err := os.Lstat(s.path(r.Actor)); err == nil {
			old, detail := s.read(fileName(r.Actor))
			if detail != "" {
				return s.put(r)
			}
			r.Task, r.StartedBy, r.QuotaOverride = old.Task, old.StartedBy, old.QuotaOverride
			if !supplied["project"] {
				r.Project = old.Project
			}
			if !supplied["repo"] {
				r.Repo = old.Repo
			}
			if !supplied["model"] {
				r.Model = old.Model
			}
			if !supplied["effort"] {
				r.Effort = old.Effort
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return Record{}, ioError("read existing post", err)
		}
		return s.put(r)
	})
}

func (s Store) writeLocked(write func() (Record, error)) (r Record, err error) {
	if !filepath.IsAbs(s.dir) {
		return r, invalidArguments("register directory must be absolute")
	}
	if err = os.MkdirAll(filepath.Dir(s.dir), 0755); err != nil {
		return r, ioError("create register parent", err)
	}
	lock, err := filelock.Acquire(s.dir+".lock", filelock.Options{})
	if err != nil {
		return r, ioError("lock register", err)
	}
	defer func() {
		if e := lock.Release(); e != nil {
			err = errors.Join(err, ioError("unlock register", e))
		}
	}()
	return write()
}

func (s Store) put(r Record) (Record, error) {
	if !filepath.IsAbs(s.dir) {
		return Record{}, invalidArguments("register directory must be absolute")
	}
	r.RegisteredAt = s.now().UTC().Format(timeLayout)
	if detail := check(r); detail != "" {
		return Record{}, invalidArguments(detail)
	}
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(document{schemaVersion, r}); err != nil {
		return Record{}, ioError("encode post", err)
	}
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return Record{}, ioError("create register directory", err)
	}
	if err := atomicfile.Replace(s.path(r.Actor), buffer.Bytes(), 0o644); err != nil {
		return Record{}, ioError("write post", err)
	}
	return r, nil
}

// Forget removes the post of actor and reports whether one was removed.
func (s Store) Forget(actor string) (bool, error) {
	if !actorPattern.MatchString(actor) {
		return false, invalidArguments(actorRule)
	}
	err := os.Remove(s.path(actor))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, ioError("remove post", err)
	}
	return true, nil
}

// List returns every readable post sorted by actor, and every file that
// cannot be read.
func (s Store) List() ([]Record, []InvalidFile, error) {
	entries, err := os.ReadDir(s.dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, ioError("read register directory", err)
	}
	var records []Record
	var invalid []InvalidFile
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, fileSuffix) {
			continue
		}
		r, detail := s.read(name)
		if detail != "" {
			invalid = append(invalid, InvalidFile{File: name, Error: detail})
			continue
		}
		records = append(records, r)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Actor < records[j].Actor })
	return records, invalid, nil
}

// read decodes one post. Fields this version does not know are kept out, not
// refused: a later version may write more.
func (s Store) read(name string) (Record, string) {
	if !filePattern.MatchString(name) {
		return Record{}, "invalid file name"
	}
	path := filepath.Join(s.dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return Record{}, "cannot inspect file"
	}
	if !info.Mode().IsRegular() {
		return Record{}, "not a regular file"
	}
	if info.Size() > maxFileBytes {
		return Record{}, "file too large"
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return Record{}, "cannot read file"
	}
	var d document
	if json.Unmarshal(contents, &d) != nil {
		return Record{}, "invalid JSON"
	}
	if d.SchemaVersion != schemaVersion {
		return Record{}, "unknown schema_version"
	}
	if check(d.Record) != "" {
		return Record{}, "invalid post"
	}
	if fileName(d.Actor) != name {
		return Record{}, "actor does not match file name"
	}
	return d.Record, ""
}

const actorRule = "actor must be <provider>:<session> such as claude:<session-id>"

// check returns what is wrong with r, or "".
func check(r Record) string {
	provider, _, _ := strings.Cut(r.Actor, ":")
	_, registeredErr := time.Parse(timeLayout, r.RegisteredAt)
	switch {
	case !actorPattern.MatchString(r.Actor):
		return actorRule
	case provider != r.Provider || (provider != Providers[0] && provider != Providers[1]):
		return "provider must be " + strings.Join(Providers, " or ") + " and start the actor"
	case !NamePattern.MatchString(r.Name):
		return "name must match " + NamePattern.String()
	case !plainText(r.Role):
		return "role must be one line of 1 to 200 characters"
	case r.Project != "" && workspace.ValidateIdentifier("project", r.Project) != nil:
		return "project must be a Project ID"
	case r.Repo != "" && workspace.ValidateIdentifier("repository", r.Repo) != nil:
		return "repo must be a repository ID"
	case r.Task != "" && !plainText(r.Task), r.Model != "" && !plainText(r.Model), r.Effort != "" && !plainText(r.Effort):
		return "task, model and effort must be one line of at most 200 characters"
	case r.RegisteredPane != "" && !plainText(r.RegisteredPane):
		return "registered_pane must be one line of at most 200 characters"
	case r.HerdrSessionAtRegister != "" && !plainText(r.HerdrSessionAtRegister):
		return "herdr_session_at_register must be one line of at most 200 characters"
	case !filepath.IsAbs(r.Cwd):
		return "cwd must be an absolute path"
	case utf8.RuneCountInString(r.Cwd) > maxCwdRunes:
		return "cwd must be at most 1024 characters"
	case !plainTextOf(r.Cwd, maxCwdRunes):
		return "cwd must be one line without control characters"
	case r.StartedBy != StartedByAgent && r.StartedBy != StartedByPly:
		return "started_by must be " + StartedByAgent + " or " + StartedByPly
	case registeredErr != nil:
		return "registered_at must be a UTC time"
	}
	return ""
}

// plainText reports whether s is one non-blank line of at most maxTextRunes
// without control characters and surrounding space.
func plainText(s string) bool { return plainTextOf(s, maxTextRunes) }

// plainTextOf is plainText with the limit max.
func plainTextOf(s string, max int) bool {
	if s == "" || !utf8.ValidString(s) || strings.TrimSpace(s) != s || utf8.RuneCountInString(s) > max {
		return false
	}
	return !strings.ContainsFunc(s, unicode.IsControl)
}

// fileName keeps actor characters such as ':' out of file names.
func fileName(actor string) string {
	sum := sha256.Sum256([]byte(actor))
	return hex.EncodeToString(sum[:16]) + fileSuffix
}

func (s Store) path(actor string) string { return filepath.Join(s.dir, fileName(actor)) }

func invalidArguments(detail string) error {
	return &Error{Class: ClassInvalidArguments, Detail: detail}
}

// ioError keeps only the error kind, never the path inside err.
func ioError(action string, err error) error {
	kind := "failed"
	switch {
	case errors.Is(err, fs.ErrPermission):
		kind = "permission denied"
	case errors.Is(err, fs.ErrNotExist):
		kind = "not found"
	}
	return &Error{Class: ClassIOError, Detail: action + ": " + kind}
}
