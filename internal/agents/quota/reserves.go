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
	"github.com/google/uuid"
)

const (
	ReservesKind  = "PlyQuotaReserves@1"
	ReserveWeekly = "weekly"
	ReserveModel  = "model"
	ReserveFull   = "full"
)

var ErrReserveExpired = errors.New("--expires must be in the future")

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

func (r Reserve) valid(now time.Time) bool {
	return strings.TrimSpace(r.ID) != "" && r.ExpiresAt.After(now) && ValidateReserveType(r.Provider, r.Kind, r.Model) == nil
}

func reservesPath() string { return filepath.Join(filepath.Dir(reportsPath()), "quota-reserves.json") }

// reserveFile retains the original JSON entries and extension fields. Only
// an explicitly consumed entry is removed; reads project the known live entries.
type reserveFile struct {
	fields  map[string]json.RawMessage
	entries []json.RawMessage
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
	err = changeReserves(func(current []json.RawMessage) ([]json.RawMessage, error) { return append(current, raw), nil })
	return r, err
}

// UseReserve consumes the earliest matching reserve, or the requested ID, and
// removes the model reports the reset makes void (backlog 20261210-041dfdef).
func UseReserve(provider Source, kind, model, id string, now time.Time) (Reserve, error) {
	if err := ValidateReserveType(provider, kind, model); err != nil {
		return Reserve{}, err
	}
	var used Reserve
	err := changeReserves(func(current []json.RawMessage) ([]json.RawMessage, error) {
		selected := -1
		for i, raw := range current {
			var r Reserve
			if json.Unmarshal(raw, &r) != nil || !r.valid(now) {
				continue
			}
			if r.Provider == provider && r.Kind == kind && r.Model == model && (id == "" || r.ID == id) {
				if selected < 0 || r.ExpiresAt.Before(used.ExpiresAt) {
					selected, used = i, r
				}
			}
		}
		if selected < 0 {
			return nil, fmt.Errorf("no matching unexpired reserve")
		}
		return append(current[:selected], current[selected+1:]...), nil
	})
	if err != nil {
		return used, err
	}
	if err := clearResetReports(provider, kind, model, now); err != nil {
		return used, fmt.Errorf("reserve %s used, but its model reports were not cleared: %w", used.ID, err)
	}
	return used, nil
}

func changeReserves(change func([]json.RawMessage) ([]json.RawMessage, error)) error {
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
	file.entries, err = change(file.entries)
	if err != nil {
		return err
	}
	file.fields["reserves"], err = json.Marshal(file.entries)
	if err != nil {
		return err
	}
	data, err := json.Marshal(file.fields)
	if err != nil {
		return err
	}
	return atomicfile.Replace(path, append(data, '\n'), 0600)
}
