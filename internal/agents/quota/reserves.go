package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/quotahistory"
	"github.com/google/uuid"
)

const (
	ReservesKind  = "PlyQuotaReserves@1"
	ReserveWeekly = "weekly"
	ReserveModel  = "model"
	ReserveFull   = "full"
)

// The reasons a reserve is in the used list.
const (
	UsedManual        = "manual"
	UsedObservedReset = "observed_reset"
)

// The kinds of a jump between two points of a history series, see
// ClassifyJump.
const (
	JumpReset      = "reset"
	JumpEarlyReset = "early_reset"
)

// The limits of an early reset, see earlyReset.
const (
	earlyResetLead    = time.Hour
	earlyResetMaxUsed = 5.0
	earlyResetMinDrop = 20.0
)

var (
	ErrReserveExpired    = errors.New("--expires must be in the future")
	errNoMatchingReserve = errors.New("no matching unexpired reserve")
)

// observedResetReserves names the reserve type an early reset of a weekly
// history series uses. A codex full or model reserve is never used from an
// observation: Codex resets early without using a stored reset
// (agents:ASSIGNMENT-2613).
var observedResetReserves = map[string]struct {
	provider Source
	kind     string
}{
	"claude.weekly": {SourceClaude, ReserveWeekly},
}

type Reserve struct {
	ID        string    `json:"id"`
	Provider  Source    `json:"provider"`
	Kind      string    `json:"kind"`
	Model     string    `json:"model,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
}

// ValidateReserveType checks the provider's supported reset types.
func ValidateReserveType(provider Source, kind, model string) error {
	switch {
	case provider == SourceCodex && kind == ReserveFull, provider == SourceClaude && kind == ReserveWeekly:
		if model != "" {
			return fmt.Errorf("--model is only valid for kind model")
		}
	case provider == SourceClaude && kind == ReserveModel:
		if strings.TrimSpace(model) == "" {
			return fmt.Errorf("--model is required for kind model")
		}
	default:
		return fmt.Errorf("supported reserve types are claude weekly, claude model and codex full")
	}
	return nil
}

// ReserveUse says when and why a reserve was used. Series and ObservedAt are
// the history series and the observation time of the point that showed the
// early reset; a manual use has neither.
type ReserveUse struct {
	UsedAt     time.Time  `json:"used_at"`
	Reason     string     `json:"reason"`
	Series     string     `json:"series,omitempty"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
}

// UsedReserve is an entry of the used list: the reserve and its use.
type UsedReserve struct {
	Reserve
	ReserveUse
}

// RemovedReserve is an entry of the removed list: the stored reserve and
// when ply quota reserve remove took it out.
type RemovedReserve struct {
	Reserve
	RemovedAt time.Time `json:"removed_at"`
}

func (r Reserve) valid(now time.Time) bool {
	return strings.TrimSpace(r.ID) != "" && r.ExpiresAt.After(now) && ValidateReserveType(r.Provider, r.Kind, r.Model) == nil
}

func reservesPath() string { return filepath.Join(filepath.Dir(reportsPath()), "quota-reserves.json") }

// reserveFile retains the original JSON entries and extension fields. Only
// an explicitly consumed or removed entry is taken out; reads project the
// known live entries. used keeps every consumed entry and removed every
// removed one; neither is pruned.
type reserveFile struct {
	fields  map[string]json.RawMessage
	entries []json.RawMessage
	used    []json.RawMessage
	removed []json.RawMessage
}

func readReserveFile() (reserveFile, error) {
	file := reserveFile{fields: map[string]json.RawMessage{"kind": json.RawMessage(`"` + ReservesKind + `"`)}, entries: []json.RawMessage{}}
	data, err := os.ReadFile(reservesPath())
	if errors.Is(err, os.ErrNotExist) {
		return file, nil
	}
	if err != nil {
		return file, err
	}
	file.fields = nil
	if err := json.Unmarshal(data, &file.fields); err != nil {
		return file, err
	}
	var kind string
	if json.Unmarshal(file.fields["kind"], &kind) != nil || kind != ReservesKind {
		return file, fmt.Errorf("expected %s", ReservesKind)
	}
	if raw := file.fields["reserves"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &file.entries); err != nil {
			return file, err
		}
	}
	if raw := file.fields["used"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &file.used); err != nil {
			return file, err
		}
	}
	if raw := file.fields["removed"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &file.removed); err != nil {
			return file, err
		}
	}
	return file, nil
}

// ReadReserves reads each entry independently, skipping unknown or invalid
// entries and expired reserves. The earliest expiry is returned first.
func ReadReserves(now time.Time) ([]Reserve, error) {
	file, err := readReserveFile()
	if err != nil {
		return nil, err
	}
	reserves := []Reserve{}
	for _, raw := range file.entries {
		var r Reserve
		if json.Unmarshal(raw, &r) == nil && r.valid(now) {
			reserves = append(reserves, r)
		}
	}
	sort.SliceStable(reserves, func(i, j int) bool { return reserves[i].ExpiresAt.Before(reserves[j].ExpiresAt) })
	return reserves, nil
}

// ReadUsedReserves returns the used list in the order the reserves were
// used, skipping entries that cannot be read.
func ReadUsedReserves() ([]UsedReserve, error) {
	file, err := readReserveFile()
	if err != nil {
		return nil, err
	}
	used := []UsedReserve{}
	for _, raw := range file.used {
		var u UsedReserve
		if json.Unmarshal(raw, &u) == nil && u.ID != "" {
			used = append(used, u)
		}
	}
	return used, nil
}

// ReadRemovedReserves returns the removed list in the order the reserves
// were removed, skipping entries that cannot be read.
func ReadRemovedReserves() ([]RemovedReserve, error) {
	file, err := readReserveFile()
	if err != nil {
		return nil, err
	}
	removed := []RemovedReserve{}
	for _, raw := range file.removed {
		var r RemovedReserve
		if json.Unmarshal(raw, &r) == nil && r.ID != "" {
			removed = append(removed, r)
		}
	}
	return removed, nil
}

func AddReserve(r Reserve, now time.Time) (Reserve, error) {
	if err := ValidateReserveType(r.Provider, r.Kind, r.Model); err != nil {
		return Reserve{}, err
	}
	if !r.ExpiresAt.After(now) {
		return Reserve{}, ErrReserveExpired
	}
	r.ID = uuid.NewString()
	r.ExpiresAt = r.ExpiresAt.UTC()
	raw, err := json.Marshal(r)
	if err != nil {
		return Reserve{}, err
	}
	err = changeReserves(func(file *reserveFile) error {
		file.entries = append(file.entries, raw)
		return nil
	})
	return r, err
}

// UseReserve consumes the earliest matching reserve, or the requested ID, as
// useReserve does.
func UseReserve(provider Source, kind, model, id string, now time.Time) (Reserve, error) {
	if err := ValidateReserveType(provider, kind, model); err != nil {
		return Reserve{}, err
	}
	used, err := useReserve(provider, kind, model, id, ReserveUse{UsedAt: now.UTC().Truncate(time.Second), Reason: UsedManual}, now)
	return used.Reserve, err
}

// earlyReset tells whether next shows that the provider reset the window
// before its time: next was observed more than earlyResetLead before the
// reset of previous, its used percent is at most earlyResetMaxUsed, and it
// fell at least earlyResetMinDrop points. An ordinary reset is observed
// seconds after its time (Claude's observation time is the local clock), and
// Claude's used percent falls a few points without a reset. The reset times
// are not compared: Claude's weekly reset is fixed, and Codex's moves by
// seconds between reads. On 2026-12-14 the rule found the three early resets
// in this machine's history and no other point.
func earlyReset(previous, next quotahistory.Point) bool {
	return previous.ResetsAt != nil && previous.ResetsAt.Sub(next.At) > earlyResetLead &&
		next.Used <= earlyResetMaxUsed && previous.Used-next.Used >= earlyResetMinDrop
}

// ClassifyJump names the jump from previous to next of a history series:
// JumpEarlyReset as earlyReset finds it, JumpReset when the used value fell
// and next was observed at or after the reset time of previous, and "" for
// any other pair.
func ClassifyJump(previous, next quotahistory.Point) string {
	switch {
	case earlyReset(previous, next):
		return JumpEarlyReset
	case previous.ResetsAt != nil && !next.At.Before(*previous.ResetsAt) && next.Used < previous.Used:
		return JumpReset
	}
	return ""
}

// UseObservedReset consumes the earliest reserve an early reset between two
// points of a weekly history series used, as useReserve does: claude weekly
// for claude.weekly. ok is false for another series, when the points show no
// early reset or when no such reserve is stored.
func UseObservedReset(series string, previous, next quotahistory.Point, now time.Time) (used UsedReserve, ok bool, err error) {
	reserve, known := observedResetReserves[series]
	if !known || ClassifyJump(previous, next) != JumpEarlyReset {
		return UsedReserve{}, false, nil
	}
	observed := next.At.UTC().Truncate(time.Second)
	used, err = useReserve(reserve.provider, reserve.kind, "", "", ReserveUse{UsedAt: now.UTC().Truncate(time.Second), Reason: UsedObservedReset, Series: series, ObservedAt: &observed}, now)
	if errors.Is(err, errNoMatchingReserve) {
		return UsedReserve{}, false, nil
	}
	return used, used.ID != "", err
}

// useReserve moves the earliest matching reserve, or the requested ID, to
// the used list with its use, and removes the model reports the reset makes
// void (backlog 20261210-041dfdef).
func useReserve(provider Source, kind, model, id string, use ReserveUse, now time.Time) (UsedReserve, error) {
	used := UsedReserve{ReserveUse: use}
	err := changeReserves(func(file *reserveFile) error {
		selected := -1
		for i, raw := range file.entries {
			var r Reserve
			if json.Unmarshal(raw, &r) != nil || !r.valid(now) {
				continue
			}
			if r.Provider == provider && r.Kind == kind && r.Model == model && (id == "" || r.ID == id) {
				if selected < 0 || r.ExpiresAt.Before(used.ExpiresAt) {
					selected, used.Reserve = i, r
				}
			}
		}
		if selected < 0 {
			return errNoMatchingReserve
		}
		entry, err := entryWith(file.entries[selected], use)
		if err != nil {
			return err
		}
		file.used = append(file.used, entry)
		file.entries = append(file.entries[:selected], file.entries[selected+1:]...)
		return nil
	})
	if err != nil {
		return UsedReserve{}, err
	}
	if err := clearResetReports(provider, kind, model, now); err != nil {
		return used, fmt.Errorf("reserve %s used, but its model reports were not cleared: %w", used.ID, err)
	}
	return used, nil
}

// entryWith is the stored entry with the fields of fields added: the use of
// a used entry or the removal time of a removed one.
func entryWith(raw json.RawMessage, fields any) (json.RawMessage, error) {
	entry := map[string]json.RawMessage{}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return nil, err
	}
	added, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(added, &entry); err != nil {
		return nil, err
	}
	return json.Marshal(entry)
}

// RemoveReserve moves the stored entry with id, also an expired one or one
// of an unknown type, from the reserves to the removed list with removed_at
// now, and returns the stored entry. It is no use: the entry is not added to
// the used list and no model report is removed.
func RemoveReserve(id string, now time.Time) (json.RawMessage, error) {
	var removed json.RawMessage
	err := changeReserves(func(file *reserveFile) error {
		for i, raw := range file.entries {
			var entry struct {
				ID string `json:"id"`
			}
			if id != "" && json.Unmarshal(raw, &entry) == nil && entry.ID == id {
				logged, err := entryWith(raw, struct {
					RemovedAt time.Time `json:"removed_at"`
				}{now.UTC().Truncate(time.Second)})
				if err != nil {
					return err
				}
				removed = raw
				file.removed = append(file.removed, logged)
				file.entries = append(file.entries[:i], file.entries[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("no stored reserve has the ID %q", id)
	})
	return removed, err
}

func changeReserves(change func(*reserveFile) error) error {
	path := reservesPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	lock, err := filelock.Acquire(path+".lock", filelock.Options{})
	if err != nil {
		return err
	}
	defer lock.Release()
	file, err := readReserveFile()
	if err != nil {
		return err
	}
	if err := change(&file); err != nil {
		return err
	}
	file.fields["reserves"], err = json.Marshal(file.entries)
	if err != nil {
		return err
	}
	if len(file.used) > 0 {
		if file.fields["used"], err = json.Marshal(file.used); err != nil {
			return err
		}
	}
	if len(file.removed) > 0 {
		if file.fields["removed"], err = json.Marshal(file.removed); err != nil {
			return err
		}
	}
	data, err := json.Marshal(file.fields)
	if err != nil {
		return err
	}
	return atomicfile.Replace(path, append(data, '\n'), 0600)
}
