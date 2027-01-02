package workmeasure

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

const (
	UsageReadInterval   = 5 * time.Minute
	RestingCheckedRound = 20
	WorkingCopyKept     = 7 * 24 * time.Hour
	FollowedUnchanged   = 24 * time.Hour
	BindingsOverlap     = 10 * time.Minute
)

func SessionRef(actor string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(actor))) }

type WorkingCopy struct {
	Path       string     `json:"path"`
	Items      []string   `json:"items"`
	NamedSince time.Time  `json:"named_since"`
	GoneAt     *time.Time `json:"gone_at,omitempty"`
}

type Start struct {
	ID         string    `json:"id"`
	At         time.Time `json:"at"`
	Assignment string    `json:"assignment"`
}

type StartedSession struct {
	Actor   string
	Settled bool
}

type Assignments interface {
	Starts(day string, afterLine int) (starts []Start, lines int, err error)
	Started(assignment string) (StartedSession, error)
}

type StartBinding struct {
	Start  string
	Actor  string
	At     time.Time
	Unread bool
}

type Bindings interface {
	Since(after time.Time, also []string) ([]StartBinding, error)
}

type TokenObservation struct {
	At     time.Time
	Root   string
	Copies []WorkingCopy
}

type SessionTokens struct {
	Actor      string       `json:"actor"`
	Items      []string     `json:"items"`
	Tokens     *int64       `json:"tokens"`
	Amounts    TokenAmounts `json:"amounts,omitzero"`
	AtRest     bool         `json:"at_rest,omitempty"`
	UsageError UsageError   `json:"usage_error,omitempty"`
}

type ItemTokens struct {
	Sessions    []SessionTokens `json:"sessions"`
	NamedBefore bool            `json:"named_before_measurement,omitempty"`
}

type TokenReading struct {
	Since         time.Time
	MissingStarts []time.Time
	UnlistedSince time.Time
	Items         map[string]ItemTokens
}

type tokenState struct {
	Since          time.Time            `json:"since"`
	LogDay         string               `json:"log_day"`
	LogLines       int                  `json:"log_lines"`
	Pending        []Start              `json:"pending"`
	Unresolved     map[string]time.Time `json:"unresolved"`
	Checked        string               `json:"checked"`
	Bindings       time.Time            `json:"bindings"`
	BindingsRead   map[string]time.Time `json:"bindings_read"`
	BindingsUnread map[string]time.Time `json:"bindings_unread"`
	UnlistedSince  *time.Time           `json:"bindings_unlisted_since,omitempty"`
}

type tokenSession struct {
	SessionTokens
	Assignment  string     `json:"assignment"`
	LogLine     string     `json:"log_line,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	Copy        string     `json:"copy,omitempty"`
	NamedSince  time.Time  `json:"named_since"`
	Outside     bool       `json:"outside,omitempty"`
	SettledAt   *time.Time `json:"settled_at,omitempty"`
	FilesGone   bool       `json:"files_gone,omitempty"`
	Located     []string   `json:"located,omitempty"`
	Files       []string   `json:"files,omitempty"`
	Signature   string     `json:"signature,omitempty"`
	AttemptedAt *time.Time `json:"attempted_at,omitempty"`
}

const (
	tokenStateFile = "tokens/state.json"
	tokenCopies    = "tokens/copies.json"
	tokenItems     = "tokens/items"
	tokenSessions  = "tokens/sessions"
	tokenOpen      = "tokens/open"
)

func tokenItemPath(id string) string { return filepath.Join(tokenItems, id+".json") }

func tokenSessionPath(ref string) string { return filepath.Join(tokenSessions, ref+".json") }

type tokenRound struct {
	store       Store
	at          time.Time
	assignments Assignments
	bindings    Bindings
	sessions    Sessions
	state       tokenState
	root        string
	copies      map[string]WorkingCopy
	active      []WorkingCopy
	items       map[string]*storedTokens
	changed     map[string]*storedSession
	followed    map[string]bool
	failures    []error
}

type storedTokens struct {
	raw   []byte
	value ItemTokens
}

type storedSession struct {
	raw     []byte
	value   tokenSession
	open    bool
	wasOpen bool
	dropped bool
}

func (s Store) RecordTokens(o TokenObservation, assignments Assignments, bindings Bindings, sessions Sessions) error {
	for _, dir := range []string{tokenItems, tokenSessions, tokenOpen} {
		if err := os.MkdirAll(filepath.Join(s.dir, dir), 0o700); err != nil {
			return err
		}
	}
	return s.locked(func() error {
		r := tokenRound{store: s, at: o.At.UTC().Truncate(time.Second), assignments: assignments, bindings: bindings, sessions: sessions, root: o.Root, active: o.Copies,
			copies: map[string]WorkingCopy{}, items: map[string]*storedTokens{}, changed: map[string]*storedSession{}}
		rawState, err := s.read(tokenStateFile, &r.state)
		if err != nil {
			return err
		}
		rawCopies, err := s.read(tokenCopies, &r.copies)
		if err != nil {
			return err
		}
		if r.state.Since.IsZero() {
			r.state.Since, r.state.LogDay = r.at, r.at.Format(time.DateOnly)
		}
		if r.state.Unresolved == nil {
			r.state.Unresolved = map[string]time.Time{}
		}
		r.remember()
		r.readBindings()
		r.readStartLog()
		r.resolvePending()
		r.resumeUnresolved()
		open, err := os.ReadDir(filepath.Join(s.dir, tokenOpen))
		if err != nil {
			return err
		}
		r.followed = map[string]bool{}
		for _, marker := range open {
			if session := r.sessionOf(marker.Name()); session != nil {
				r.followed[marker.Name()] = true
				r.follow(session)
			}
		}
		for started := true; started; {
			started = false
			for ref, session := range r.changed {
				if session.open && !r.followed[ref] {
					r.followed[ref], started = true, true
					r.follow(session)
				}
			}
		}
		r.checkResting()
		for id, item := range r.items {
			r.fail(s.write(tokenItemPath(id), item.raw, item.value))
		}
		for ref, session := range r.changed {
			marker := filepath.Join(s.dir, tokenOpen, ref)
			if session.dropped {
				if session.raw != nil {
					r.fail(os.Remove(filepath.Join(s.dir, tokenSessionPath(ref))))
				}
				if session.wasOpen {
					r.fail(os.Remove(marker))
				}
				continue
			}
			r.fail(r.store.write(tokenSessionPath(ref), session.raw, session.value))
			switch {
			case session.open && !session.wasOpen:
				r.fail(os.WriteFile(marker, nil, 0o600))
			case !session.open && session.wasOpen:
				r.fail(os.Remove(marker))
			}
		}
		return errors.Join(append(r.failures, s.write(tokenCopies, rawCopies, r.copies), s.write(tokenStateFile, rawState, r.state))...)
	})
}

func (r *tokenRound) fail(err error) {
	if err != nil {
		r.failures = append(r.failures, err)
	}
}

func (r *tokenRound) item(id string) *ItemTokens {
	if item, found := r.items[id]; found {
		return &item.value
	}
	if !itemFilePattern.MatchString(id) {
		r.fail(fmt.Errorf("tokens of item %q: invalid ID", id))
		return nil
	}
	item := &storedTokens{}
	var err error
	if item.raw, err = r.store.read(tokenItemPath(id), &item.value); err != nil {
		r.fail(err)
		return nil
	}
	r.items[id] = item
	return &item.value
}

func (r *tokenRound) session(actor string) *storedSession {
	ref := SessionRef(actor)
	if session, found := r.changed[ref]; found {
		return session
	}
	session := &storedSession{}
	var err error
	if session.raw, err = r.store.read(tokenSessionPath(ref), &session.value); err != nil {
		r.fail(err)
		return nil
	}
	_, statErr := os.Stat(filepath.Join(r.store.dir, tokenOpen, ref))
	session.open, session.wasOpen = statErr == nil, statErr == nil
	session.value.Actor = actor
	r.changed[ref] = session
	return session
}

func (r *tokenRound) remember() {
	seen := map[string]bool{}
	for _, c := range r.active {
		c.Path, c.NamedSince, c.GoneAt = workspace.StorePath(r.root, c.Path), c.NamedSince.UTC(), nil
		seen[c.Path] = true
		r.copies[c.Path] = c
		if c.NamedSince.Before(r.state.Since) {
			for _, id := range c.Items {
				if item := r.item(id); item != nil {
					item.NamedBefore = true
				}
			}
		}
	}
	for path, c := range r.copies {
		switch {
		case seen[path]:
		case c.GoneAt == nil:
			c.GoneAt = &r.at
			r.copies[path] = c
		case r.at.Sub(*c.GoneAt) > WorkingCopyKept:
			delete(r.copies, path)
		}
	}
}

func (r *tokenRound) readBindings() {
	if r.state.Bindings.IsZero() {
		r.state.Bindings = r.state.Since
	}
	if r.state.BindingsRead == nil {
		r.state.BindingsRead, r.state.BindingsUnread = map[string]time.Time{}, map[string]time.Time{}
	}
	bindings, err := r.bindings.Since(r.state.Bindings.Add(-BindingsOverlap), slices.Collect(maps.Keys(r.state.BindingsUnread)))
	if err != nil {
		r.fail(err)
		if r.state.UnlistedSince == nil {
			r.state.UnlistedSince = new(r.state.Bindings)
		}
		return
	}
	r.state.UnlistedSince = nil
	for _, binding := range bindings {
		at := binding.At.UTC()
		_, read := r.state.BindingsRead[binding.Start]
		switch {
		case at.Before(r.state.Since) || read:
		case binding.Unread:
			r.state.BindingsUnread[binding.Start] = at
		default:
			delete(r.state.BindingsUnread, binding.Start)
			r.state.BindingsRead[binding.Start] = at
			if at.After(r.state.Bindings) {
				r.state.Bindings = at
			}
			r.bound(binding.Actor, at)
		}
	}
	for start, at := range r.state.BindingsRead {
		if at.Before(r.state.Bindings.Add(-BindingsOverlap)) {
			delete(r.state.BindingsRead, start)
		}
	}
}

func (r *tokenRound) bound(actor string, at time.Time) {
	session := r.session(actor)
	switch {
	case session == nil:
		if _, known := r.state.Unresolved[actor]; !known {
			r.state.Unresolved[actor] = at
		}
	case session.value.StartedAt.IsZero():
		session.value.StartedAt, session.open = at, true
		r.state.Unresolved[actor] = at
	}
}

func (r *tokenRound) resumeUnresolved() {
	for key, at := range r.state.Unresolved {
		if strings.ContainsRune(key, ' ') {
			continue
		}
		if session := r.session(key); session != nil && session.value.StartedAt.IsZero() {
			session.value.StartedAt, session.open = at, true
		}
	}
}

func (r *tokenRound) readStartLog() {
	today := r.at.Format(time.DateOnly)
	for {
		starts, lines, err := r.assignments.Starts(r.state.LogDay, r.state.LogLines)
		if err != nil {
			r.fail(err)
			return
		}
		for _, start := range starts {
			if start.Assignment == "" {
				start.At = r.at
			}
			if !start.At.Before(r.state.Since) {
				r.state.Pending = append(r.state.Pending, start)
			}
		}
		r.state.LogLines = lines
		if r.state.LogDay >= today {
			return
		}
		day, err := time.Parse(time.DateOnly, r.state.LogDay)
		if err != nil {
			r.fail(err)
			return
		}
		r.state.LogDay, r.state.LogLines = day.AddDate(0, 0, 1).Format(time.DateOnly), 0
	}
}

func (r *tokenRound) resolvePending() {
	var waiting []Start
	for _, start := range r.state.Pending {
		var started StartedSession
		if start.Assignment != "" {
			var err error
			if started, err = r.assignments.Started(start.Assignment); err != nil {
				r.fail(err)
				waiting = append(waiting, start)
				continue
			}
		}
		switch {
		case started.Actor != "" && r.claim(started.Actor, start):
		case start.Assignment != "" && !started.Settled:
			waiting = append(waiting, start)
		default:
			r.state.Unresolved["start "+start.ID+" "+start.At.Format(time.RFC3339)] = start.At
		}
	}
	r.state.Pending = waiting
}

func (r *tokenRound) claim(actor string, start Start) bool {
	session := r.session(actor)
	if session == nil {
		return false
	}
	s := &session.value
	if s.Assignment == start.Assignment && s.LogLine != "" && s.LogLine != start.ID {
		return false
	}
	r.ensure(actor, start.Assignment, start.At)
	s.LogLine = start.ID
	if start.At.Before(s.StartedAt) {
		s.StartedAt = start.At
	}
	return true
}

func (r *tokenRound) ensure(actor, assignment string, at time.Time) *storedSession {
	session := r.session(actor)
	if session == nil || session.value.Assignment == assignment {
		return session
	}
	s := &session.value
	s.Assignment, s.SettledAt = assignment, nil
	if s.StartedAt.IsZero() {
		s.StartedAt = at
	}
	if s.UsageError == UsageNoAssignment {
		s.UsageError, s.Signature, s.AttemptedAt = "", "", nil
	}
	if s.Copy == "" && !s.Outside {
		r.state.Unresolved[actor] = s.StartedAt
	}
	session.open = true
	return session
}

func (r *tokenRound) sessionOf(ref string) *storedSession {
	if session, found := r.changed[ref]; found {
		return session
	}
	var stored tokenSession
	raw, err := r.store.read(tokenSessionPath(ref), &stored)
	if err == nil && raw == nil {
		err = os.Remove(filepath.Join(r.store.dir, tokenOpen, ref))
	}
	if err != nil || raw == nil {
		r.fail(err)
		return nil
	}
	return r.session(stored.Actor)
}

func (r *tokenRound) follow(session *storedSession) {
	s := &session.value
	before := s.SessionTokens
	before.Items = slices.Clone(before.Items)
	wasSettled := s.SettledAt != nil
	assigned := s.Assignment != ""
	if assigned && !r.reconcile(s) {
		return
	}
	if assigned || s.Copy == "" {
		r.check(s, s.SettledAt != nil && !wasSettled || s.AttemptedAt == nil)
	}
	if s.Copy != "" {
		s.Items = slices.Compact(slices.Sorted(slices.Values(append(s.Items, r.copies[s.Copy].Items...))))
	}
	if len(s.Items) > 1 {
		s.Tokens, s.Amounts, s.AtRest, s.UsageError = nil, TokenAmounts{}, false, ""
	}
	workingCopy, kept := r.copies[s.Copy]
	switch {
	case !assigned:
		s.Tokens, s.Amounts, s.AtRest, s.UsageError = nil, TokenAmounts{}, false, UsageNoAssignment
		session.dropped = s.Outside
		session.open = !s.Outside && (s.Copy == "" || kept && workingCopy.GoneAt == nil)
	case s.SettledAt == nil:
		session.open = s.AttemptedAt == nil || r.at.Sub(*s.AttemptedAt) <= FollowedUnchanged
	default:
		session.open = !(s.Outside || s.AtRest || r.at.Sub(*s.SettledAt) >= UsageReadInterval)
	}
	if !reflect.DeepEqual(before, s.SessionTokens) {
		r.publish(s)
	}
}

func (r *tokenRound) reconcile(s *tokenSession) bool {
	started, err := r.assignments.Started(s.Assignment)
	if err != nil {
		r.fail(err)
		return false
	}
	if started.Actor != "" {
		r.ensure(started.Actor, s.Assignment, r.at)
	}
	switch {
	case !started.Settled:
		s.SettledAt = nil
	case s.SettledAt == nil:
		s.SettledAt = &r.at
	}
	return true
}

func (r *tokenRound) publish(s *tokenSession) {
	for _, id := range s.Items {
		item := r.item(id)
		if item == nil {
			continue
		}
		if i := slices.IndexFunc(item.Sessions, func(other SessionTokens) bool { return other.Actor == s.Actor }); i >= 0 {
			item.Sessions[i] = s.SessionTokens
		} else {
			item.Sessions = append(item.Sessions, s.SessionTokens)
		}
	}
}

func (r *tokenRound) checkResting() {
	entries, err := os.ReadDir(filepath.Join(r.store.dir, tokenSessions))
	if err != nil {
		r.fail(err)
		return
	}
	first, _ := slices.BinarySearchFunc(entries, r.state.Checked+".json\x00", func(entry fs.DirEntry, after string) int { return strings.Compare(entry.Name(), after) })
	for i := range min(len(entries), RestingCheckedRound) {
		entry := entries[(first+i)%len(entries)]
		ref, isSession := strings.CutSuffix(entry.Name(), ".json")
		if !isSession {
			continue
		}
		r.state.Checked = ref
		if r.followed[ref] {
			continue
		}
		var stored tokenSession
		if raw, err := r.store.read(tokenSessionPath(ref), &stored); err != nil || raw == nil {
			r.fail(err)
			continue
		}
		if _, err := os.Stat(filepath.Join(r.store.dir, tokenOpen, ref)); err == nil || stored.Assignment == "" || stored.Outside || stored.FilesGone || len(stored.Items) > 1 {
			continue
		}
		if session := r.session(stored.Actor); session != nil {
			if session.value.SettledAt == nil {
				r.reconcile(&session.value)
			}
			r.check(&session.value, false)
			if !reflect.DeepEqual(stored.SessionTokens, session.value.SessionTokens) {
				r.publish(&session.value)
			}
		}
	}
}

func (r *tokenRound) check(s *tokenSession, now bool) {
	if s.Outside {
		return
	}
	files, signature, err := r.sessionFiles(s)
	lost := errors.Is(err, UsageSessionFileMissing) || err == nil && slices.ContainsFunc(s.Files, func(file string) bool { return !slices.Contains(files, file) })
	switch {
	case lost && s.AtRest && s.Tokens != nil:
		s.FilesGone = true
		return
	case err == nil && signature == s.Signature && (s.Tokens != nil || s.UsageError != ""):
		return
	case !now && s.AttemptedAt != nil && r.at.Sub(*s.AttemptedAt) < UsageReadInterval:
		return
	}
	s.AttemptedAt, s.Signature = &r.at, signature
	if lost {
		err = UsageSessionFileMissing
	}
	var usage SessionUsage
	if err == nil {
		usage, err = ReadUsage(s.Actor, files)
	}
	if err == nil && s.Tokens != nil && usage.Total < *s.Tokens {
		err = UsageUnknownFormat
	}
	if err != nil {
		code := UsageUnreadable
		errors.As(err, &code)
		s.UsageError, s.AtRest = code, false
		return
	}
	s.Files = files
	if s.Copy == "" {
		c, found := r.copyOf(usage.StartDir)
		switch {
		case found:
			s.Copy, s.NamedSince, s.Items = c.Path, c.NamedSince, slices.Clone(c.Items)
		case r.at.Sub(s.StartedAt) <= WorkingCopyKept:
			s.Outside = true
		}
		if !found && !s.Outside {
			return
		}
		delete(r.state.Unresolved, s.Actor)
		if s.Outside {
			return
		}
	}
	if s.NamedSince.IsZero() || usage.FirstUsageAt.Before(s.NamedSince) {
		s.Tokens, s.Amounts, s.AtRest, s.UsageError = nil, TokenAmounts{}, false, UsageOutsideBinding
		return
	}
	s.Tokens, s.Amounts, s.AtRest, s.UsageError = &usage.Total, usage.Amounts, usage.AtRest, ""
}

func (r *tokenRound) copyOf(dir string) (WorkingCopy, bool) {
	dir = workspace.StorePath(r.root, dir)
	var best WorkingCopy
	for path, c := range r.copies {
		if workspace.PathWithin(path, dir) && len(path) > len(best.Path) {
			best = c
		}
	}
	return best, best.Path != ""
}

func (r *tokenRound) sessionFiles(s *tokenSession) (files []string, signature string, err error) {
	for range 2 {
		if len(s.Located) == 0 {
			if s.Located, err = r.sessions.Locate(s.Actor); err != nil {
				return nil, "", err
			}
		}
		if files, err = Files(s.Actor, s.Located); err == nil {
			if signature, err = Signature(files); err == nil {
				return files, signature, nil
			}
		}
		s.Located = nil
	}
	return nil, "", err
}

func (s Store) ReadTokens() (TokenReading, error) {
	reading := TokenReading{Items: map[string]ItemTokens{}}
	var state tokenState
	if _, err := s.read(tokenStateFile, &state); err != nil {
		return reading, err
	}
	reading.Since = state.Since
	for _, at := range state.Unresolved {
		reading.MissingStarts = append(reading.MissingStarts, at)
	}
	for _, start := range state.Pending {
		reading.MissingStarts = append(reading.MissingStarts, start.At)
	}
	for _, at := range state.BindingsUnread {
		reading.MissingStarts = append(reading.MissingStarts, at)
	}
	if state.UnlistedSince != nil {
		reading.UnlistedSince = *state.UnlistedSince
	}
	entries, err := os.ReadDir(filepath.Join(s.dir, tokenItems))
	if errors.Is(err, fs.ErrNotExist) {
		return reading, nil
	}
	if err != nil {
		return reading, err
	}
	sessionItems := map[string][]string{}
	for _, entry := range entries {
		id, isItem := strings.CutSuffix(entry.Name(), ".json")
		if !isItem || !itemFilePattern.MatchString(id) {
			continue
		}
		var item ItemTokens
		raw, err := s.read(tokenItemPath(id), &item)
		if err != nil {
			return reading, err
		}
		if raw == nil {
			continue
		}
		reading.Items[id] = item
		for _, session := range item.Sessions {
			sessionItems[session.Actor] = append(sessionItems[session.Actor], session.Items...)
		}
	}
	for _, item := range reading.Items {
		for i, session := range item.Sessions {
			item.Sessions[i].Items = slices.Compact(slices.Sorted(slices.Values(sessionItems[session.Actor])))
		}
	}
	return reading, nil
}
