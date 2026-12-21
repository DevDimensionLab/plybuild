package quota

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
)

// Report is an agent's report of a model's remaining quota until
// ResetsAt. Ply stores one report per provider and model on this machine.
type Report struct {
	RemainingPercent *float64  `json:"remaining_percent,omitempty"`
	Provider         Source    `json:"provider"`
	Model            string    `json:"model"`
	ReportedAt       time.Time `json:"reported_at"`
	ResetsAt         time.Time `json:"resets_at"`
	Reporter         string    `json:"reporter"`
	// Measured marks a report Ply read from the provider, not one an agent
	// gave; it is never stored.
	Measured bool `json:"-"`
}

// Exhausted applies the policy threshold to a model report. Legacy reports
// without a remaining percentage mean the model is exhausted.
func (r Report) Exhausted(minRemaining float64) bool {
	return r.RemainingPercent == nil || *r.RemainingPercent <= minRemaining
}

type reportFile struct {
	Reports []json.RawMessage `json:"reports"`
}

// ReadReports returns the reports that hold at now. Unknown fields and
// reports that cannot be read are skipped. A file that cannot be read gives
// no reports and an error the caller shows as a warning.
func (state State) ReadReports(now time.Time) ([]Report, error) {
	path := state.reportsPath()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file reportFile
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var reports []Report
	for _, raw := range file.Reports {
		var r Report
		if json.Unmarshal(raw, &r) != nil || (r.Provider != SourceClaude && r.Provider != SourceCodex) || r.Model == "" || (r.RemainingPercent != nil && !validPercent(*r.RemainingPercent)) || !r.ResetsAt.After(now) {
			continue
		}
		reports = append(reports, r)
	}
	return reports, nil
}

// WriteReport stores r in place of an earlier report for the same provider
// and model. The read-change-write is not locked: a report written at the
// same time can be lost.
func (state State) WriteReport(r Report, now time.Time) error {
	if r.RemainingPercent != nil && !validPercent(*r.RemainingPercent) {
		return fmt.Errorf("remaining_percent must be between 0 and 100")
	}
	_, err := state.replaceReport(r.Provider, r.Model, &r, now)
	return err
}

// ClearReport removes the report for provider and model and tells whether
// there was one.
func (state State) ClearReport(provider Source, model string, now time.Time) (bool, error) {
	return state.replaceReport(provider, model, nil, now)
}

// replaceReport writes the reports that hold at now without the one for
// provider and model, and with r when it is given. It tells whether a report
// was removed.
func (state State) replaceReport(provider Source, model string, r *Report, now time.Time) (bool, error) {
	return state.rewriteReports(func(c Report) bool { return c.Provider == provider && c.Model == model }, r, now)
}

// clearResetReports removes the reports a used reset makes void: every report
// of the provider for a weekly or full reset, the model's report for a model
// reset.
func (state State) clearResetReports(provider Source, kind, model string, now time.Time) error {
	_, err := state.rewriteReports(func(c Report) bool {
		return c.Provider == provider && (kind != ReserveModel || c.Model == model)
	}, nil, now)
	return err
}

// rewriteReports writes the reports that hold at now without those that
// match, and with r when it is given. It tells whether a report was removed.
func (state State) rewriteReports(match func(Report) bool, r *Report, now time.Time) (bool, error) {
	// A file that cannot be read holds no reports and is written over by a
	// report; the caller warns about it from ReadReports.
	current, _ := state.ReadReports(now)
	kept := []Report{}
	removed := false
	for _, c := range current {
		if match(c) {
			removed = true
			continue
		}
		kept = append(kept, c)
	}
	if r != nil {
		kept = append(kept, *r)
	} else if !removed {
		return false, nil
	}
	data, err := json.Marshal(struct {
		Reports []Report `json:"reports"`
	}{kept})
	if err != nil {
		return false, err
	}
	path := state.reportsPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return false, err
	}
	return removed, atomicfile.Replace(path, append(data, '\n'), 0o600)
}

// DefaultResetsAt is the future reset of the shared weekly window of a
// read snapshot; a snapshot without one gives false.
func DefaultResetsAt(s *Snapshot, now time.Time) (time.Time, bool) {
	var earliest time.Time
	if s == nil {
		return earliest, false
	}
	for _, w := range s.Windows {
		if w.Pool != "" || w.ID != Weekly || w.ResetsAt == nil || !w.ResetsAt.After(now) {
			continue
		}
		if earliest.IsZero() || w.ResetsAt.Before(earliest) {
			earliest = *w.ResetsAt
		}
	}
	return earliest, !earliest.IsZero()
}

func (state State) reportsPath() string {
	return state.path("quota-reports.json")
}
