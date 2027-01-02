package plannerusage

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/workmeasure"
)

const (
	ReadInterval = 5 * time.Minute
	PairWindow   = 2 * time.Minute
)

type Binding string

const (
	BindingDirect   Binding = "direct"
	BindingInferred Binding = "inferred"
)

type Held struct {
	Paths     []string           `json:"paths"`
	Marks     []workmeasure.Mark `json:"marks"`
	CurrentAt time.Time          `json:"current_at,omitzero"`
	GoneAt    time.Time          `json:"gone_at,omitzero"`
	Days      []Day              `json:"days"`
}

type Session struct {
	Actor          string                 `json:"actor"`
	Name           string                 `json:"name"`
	Binding        Binding                `json:"binding"`
	BoundAt        time.Time              `json:"bound_at"`
	StartBoundAt   time.Time              `json:"start_bound_at,omitzero"`
	Located        []string               `json:"located,omitempty"`
	Signature      string                 `json:"signature,omitempty"`
	CallsSignature string                 `json:"calls_signature,omitempty"`
	ReadAt         time.Time              `json:"read_at,omitzero"`
	CurrentAt      time.Time              `json:"current_at,omitzero"`
	Error          workmeasure.UsageError `json:"error,omitempty"`
	FirstEventAt   time.Time              `json:"first_event_at,omitzero"`
	StartModel     string                 `json:"start_model,omitempty"`
	Held           []Held                 `json:"held"`
}

func (s Session) hasDays() bool {
	return slices.ContainsFunc(s.Held, func(held Held) bool { return len(held.Days) > 0 })
}

func (s Session) provider() string { return provider(s.Actor) }

func provider(actor string) string {
	provider, _, _ := strings.Cut(actor, ":")
	return provider
}

type Measured struct {
	MeasuredSince time.Time            `json:"measured_since"`
	RecordedAt    time.Time            `json:"recorded_at"`
	FoldedUntil   time.Time            `json:"folded_until"`
	Open          map[string]time.Time `json:"open,omitempty"`
	Sessions      []Session            `json:"sessions"`
}

func (m Measured) StartsFrom(now time.Time, zone *time.Location) time.Time {
	from := FirstDate(now, zone)
	if !m.FoldedUntil.IsZero() && m.FoldedUntil.Before(from) {
		return m.FoldedUntil
	}
	return from
}

type Post struct {
	Actor string
	Name  string
}

type Start struct {
	Name     string
	Provider string
	Model    string
	At       time.Time
}

func (s Start) began(provider, model string, firstEvent time.Time) bool {
	return provider == s.Provider && model != "" && model == s.Model &&
		!firstEvent.IsZero() && !firstEvent.Before(s.At) && firstEvent.Sub(s.At) <= PairWindow
}

func (s Start) bound(at time.Time) bool {
	at = at.Truncate(time.Second)
	return !at.After(s.At) && s.At.Sub(at) <= PairWindow
}

type Round struct {
	At         time.Time
	Zone       *time.Location
	Names      []string
	Planners   []Post
	Registered []string
	Logged     func(from time.Time) (starts []Start, brokenFrom *time.Time)
	Bound      workmeasure.Bindings
	Sessions   workmeasure.Sessions
}

type Store struct {
	dir string
}

func Open(dir string) Store { return Store{dir: dir} }

const storeFile = "usage.json"

func (s Store) Read() (Measured, error) {
	var measured Measured
	_, err := s.read(&measured)
	return measured, err
}

func (s Store) read(measured *Measured) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(s.dir, storeFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("the planner usage store cannot be read")
	}
	if json.Unmarshal(raw, measured) != nil {
		return nil, errors.New("the planner usage store is not valid")
	}
	return raw, nil
}

func (s Store) Record(round Round) (err error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	lock, err := filelock.Acquire(filepath.Join(s.dir, "write.lock"), filelock.Options{})
	if err != nil {
		return err
	}
	defer func() {
		if e := lock.Release(); e != nil {
			err = errors.Join(err, e)
		}
	}()
	var measured Measured
	previous, err := s.read(&measured)
	if err != nil {
		return err
	}
	at := round.At.UTC().Truncate(time.Second)
	round.At = at
	if measured.MeasuredSince.IsZero() {
		measured.MeasuredSince = at
	}
	from := FirstDate(at, round.Zone)
	if err := s.dropCallsBefore(from.Format(time.DateOnly)); err != nil {
		return err
	}
	if measured.FoldedUntil.IsZero() {
		measured.FoldedUntil = from
	}
	logged := measured.StartsFrom(at, round.Zone)
	starts, brokenFrom := round.Logged(logged)
	direct := map[string]bool{}
	for _, post := range round.Planners {
		direct[post.Actor] = true
		i := slices.IndexFunc(measured.Sessions, func(session Session) bool { return session.Actor == post.Actor })
		if i < 0 {
			measured.Sessions = append(measured.Sessions, Session{Actor: post.Actor, BoundAt: at})
			i = len(measured.Sessions) - 1
		}
		measured.Sessions[i].Name, measured.Sessions[i].Binding = post.Name, BindingDirect
	}
	measured.Sessions = slices.DeleteFunc(measured.Sessions, func(session Session) bool {
		return session.Binding == BindingInferred && (slices.Contains(round.Registered, session.Actor) || session.ambiguous(starts, logged))
	})
	for i := range measured.Sessions {
		if err := s.refresh(&measured.Sessions[i], round, from); err != nil {
			return err
		}
	}
	inferErr := s.infer(&measured, round, starts, from)
	measured.fold(starts, brokenFrom, round.Names, from)
	measured.Sessions = slices.DeleteFunc(measured.Sessions, func(session Session) bool {
		return !direct[session.Actor] && session.BoundAt.Before(from.Add(-PairWindow)) && !session.hasDays()
	})
	slices.SortFunc(measured.Sessions, func(a, b Session) int { return strings.Compare(a.Actor, b.Actor) })
	measured.RecordedAt = at
	raw, err := json.Marshal(measured)
	if err != nil {
		return errors.Join(inferErr, err)
	}
	raw = append(raw, '\n')
	if !bytes.Equal(raw, previous) {
		err = atomicfile.Replace(filepath.Join(s.dir, storeFile), raw, 0o600)
	}
	return errors.Join(inferErr, err)
}

func FirstDate(at time.Time, zone *time.Location) time.Time {
	year, month, day := at.In(zone).Date()
	return time.Date(year, month, day-Dates+1, 0, 0, 0, 0, zone)
}

func (store Store) refresh(s *Session, round Round, from time.Time) error {
	first := from.Format(time.DateOnly)
	for i := range s.Held {
		s.Held[i].Days = slices.DeleteFunc(s.Held[i].Days, func(day Day) bool { return day.Date < first })
	}
	s.Held = slices.DeleteFunc(s.Held, func(held Held) bool {
		return !held.GoneAt.IsZero() && held.GoneAt.Before(from) && len(held.Days) == 0
	})
	files, err := s.files(round.Sessions)
	var signature string
	if err == nil {
		signature, err = workmeasure.Signature(files)
	}
	switch {
	case err != nil:
		s.Error = readError(err)
	case signature == s.Signature && signature == s.CallsSignature && s.Error == "":
		s.CurrentAt = round.At
	case s.ReadAt.IsZero() || !round.At.Before(s.ReadAt.Add(ReadInterval)):
		s.ReadAt = round.At
		var counts []int
		for _, held := range s.Held {
			for _, mark := range held.Marks {
				counts = append(counts, mark.Count)
			}
		}
		reading, err := Read(s.Actor, files, round.Zone, counts)
		if err != nil {
			s.Error = readError(err)
			return nil
		}
		if err := store.keepCalls(s.Actor, reading.Events, from); err != nil {
			return err
		}
		s.keep(reading, round.At, first)
		s.Error, s.Signature, s.CallsSignature, s.CurrentAt, s.FirstEventAt, s.StartModel = "", signature, signature, round.At, reading.FirstEventAt, reading.StartModel
	}
	return nil
}

func (s *Session) keep(reading Reading, at time.Time, first string) {
	present := func(path string) int {
		return slices.IndexFunc(reading.Files, func(file workmeasure.FileMarks) bool { return file.Path == path })
	}
	kept := make([]Held, 0, len(reading.Held))
	for _, read := range reading.Held {
		held := Held{Paths: read.Paths, Days: slices.DeleteFunc(read.Days, func(day Day) bool { return day.Date < first })}
		for _, path := range read.Paths {
			held.Marks = append(held.Marks, reading.Files[present(path)].Mark)
		}
		kept = append(kept, held)
	}
	for _, held := range s.Held {
		counted := slices.ContainsFunc(held.Paths, func(path string) bool { return present(path) >= 0 }) ||
			slices.ContainsFunc(held.Marks, func(mark workmeasure.Mark) bool {
				return slices.ContainsFunc(reading.Files, func(file workmeasure.FileMarks) bool { return file.BeginsWith(mark) })
			})
		if counted {
			continue
		}
		if held.GoneAt.IsZero() {
			held.GoneAt, held.CurrentAt = at, s.CurrentAt
		}
		kept = append(kept, held)
	}
	s.Held = kept
}

func (s Session) ambiguous(starts []Start, logged time.Time) bool {
	if s.StartBoundAt.Before(logged.Add(PairWindow)) {
		return false
	}
	own := slices.IndexFunc(starts, func(start Start) bool {
		return start.Name == s.Name && start.began(s.provider(), s.StartModel, s.FirstEventAt)
	})
	if own < 0 {
		return false
	}
	return slices.ContainsFunc(slices.Concat(starts[:own], starts[own+1:]), func(other Start) bool { return near(s.StartBoundAt, other.At) })
}

func (m *Measured) fold(starts []Start, brokenFrom *time.Time, names []string, from time.Time) {
	open := map[string]time.Time{}
	for _, name := range names {
		if at, found := m.Open[name]; found {
			open[name] = at
		}
	}
	if brokenFrom != nil && brokenFrom.Before(from) && brokenFrom.Add(24*time.Hour).After(m.FoldedUntil) {
		at := *brokenFrom
		if at.Before(m.FoldedUntil) {
			at = m.FoldedUntil
		}
		for _, name := range names {
			if _, found := open[name]; !found {
				open[name] = at
			}
		}
	}
	found := paired(starts, m.Sessions, BindingDirect)
	for i, start := range starts {
		if start.Name == "" || start.At.Before(m.FoldedUntil) || !start.At.Before(from) || start.At.Before(m.MeasuredSince) {
			continue
		}
		at, waiting := open[start.Name]
		switch {
		case found[i] && waiting && !start.At.Before(at):
			delete(open, start.Name)
		case !found[i] && !waiting:
			open[start.Name] = start.At
		}
	}
	m.Open, m.FoldedUntil = open, from
}

func (s *Session) files(sessions workmeasure.Sessions) ([]string, error) {
	if _, err := workmeasure.Signature(s.Located); err != nil || len(s.Located) == 0 {
		located, err := sessions.Locate(s.Actor)
		if err != nil {
			return nil, err
		}
		s.Located = located
	}
	return workmeasure.Files(s.Actor, s.Located)
}

func readError(err error) workmeasure.UsageError {
	var known workmeasure.UsageError
	if errors.As(err, &known) {
		return known
	}
	return workmeasure.UsageUnreadable
}

func near(a, b time.Time) bool {
	distance := a.Sub(b)
	return distance >= -PairWindow && distance <= PairWindow
}

func paired(starts []Start, sessions []Session, bindings ...Binding) []bool {
	type match struct {
		start, session int
		distance       time.Duration
	}
	var matches []match
	for i, start := range starts {
		for j, session := range sessions {
			if session.Name == start.Name && slices.Contains(bindings, session.Binding) && start.began(session.provider(), session.StartModel, session.FirstEventAt) {
				matches = append(matches, match{i, j, session.FirstEventAt.Sub(start.At)})
			}
		}
	}
	slices.SortStableFunc(matches, func(a, b match) int { return cmp.Compare(a.distance, b.distance) })
	found, taken := make([]bool, len(starts)), make([]bool, len(sessions))
	for _, m := range matches {
		if !found[m.start] && !taken[m.session] {
			found[m.start], taken[m.session] = true, true
		}
	}
	return found
}

func (s Store) infer(m *Measured, round Round, starts []Start, from time.Time) error {
	found := paired(starts, m.Sessions, BindingDirect, BindingInferred)
	var open []int
	for i, start := range starts {
		if start.Name != "" && !found[i] && !start.At.Before(from) {
			open = append(open, i)
		}
	}
	if len(open) == 0 {
		return nil
	}
	bound, err := round.Bound.Since(starts[open[0]].At.Add(-PairWindow), nil)
	if err != nil {
		return err
	}
	for _, i := range open {
		start := starts[i]
		var candidates []workmeasure.StartBinding
		for _, b := range bound {
			known := b.Unread || slices.Contains(round.Registered, b.Actor) || slices.ContainsFunc(m.Sessions, func(session Session) bool { return session.Actor == b.Actor })
			if start.bound(b.At) && provider(b.Actor) == start.Provider && !known {
				candidates = append(candidates, b)
			}
		}
		if len(candidates) != 1 {
			continue
		}
		candidate := candidates[0]
		alone := true
		for j, other := range starts {
			alone = alone && (j == i || !near(candidate.At, other.At))
		}
		if !alone {
			continue
		}
		files, err := Files(round.Sessions, candidate.Actor)
		if err != nil {
			continue
		}
		beginning, err := workmeasure.ReadSessionStart(candidate.Actor, files[0])
		if err != nil || !start.began(provider(candidate.Actor), beginning.Model, beginning.FirstEventAt) {
			continue
		}
		session := Session{Actor: candidate.Actor, Name: start.Name, Binding: BindingInferred, BoundAt: round.At, StartBoundAt: candidate.At}
		if err := s.refresh(&session, round, from); err != nil {
			return err
		}
		m.Sessions = append(m.Sessions, session)
	}
	return nil
}
