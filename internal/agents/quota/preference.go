package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

const PreferenceKind = "PlyQuotaPreference@1"

type Preference struct {
	Kind     string    `json:"kind"`
	Provider Source    `json:"provider"`
	Until    time.Time `json:"until"`
	Reason   string    `json:"reason"`
	SetAt    time.Time `json:"set_at"`
}

func (p Preference) valid() bool {
	return p.Kind == PreferenceKind && (p.Provider == SourceCodex || p.Provider == SourceClaude) && !p.Until.IsZero() && !p.SetAt.IsZero() && strings.TrimSpace(p.Reason) != ""
}

func (state State) preferencePath() string {
	return state.path("quota-preference.json")
}

// ReadPreference returns only the unexpired preference. An unreadable file
// returns no preference and an error for the caller's warning.
func (state State) ReadPreference(now time.Time) (*Preference, error) {
	data, err := os.ReadFile(state.preferencePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p Preference
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	if !p.valid() {
		return nil, fmt.Errorf("invalid %s", PreferenceKind)
	}
	if !p.Until.After(now) {
		return nil, nil
	}
	return &p, nil
}

func (state State) WritePreference(p Preference) error {
	if !p.valid() {
		return fmt.Errorf("invalid %s", PreferenceKind)
	}
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	path := state.preferencePath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return atomicfile.Replace(path, append(data, '\n'), 0600)
}

func (state State) ClearPreference() error {
	err := os.Remove(state.preferencePath())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
