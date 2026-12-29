package loop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
)

type PlannerOption string

const (
	PlannerWake    PlannerOption = "wake"
	PlannerBacklog PlannerOption = "backlog"
	PlannerCompact PlannerOption = "compact"

	plannersKind = "PlyLoopPlanners@1"
)

func (option PlannerOption) Valid() bool {
	return option == PlannerWake || option == PlannerBacklog || option == PlannerCompact
}

type Planner struct {
	Project string `json:"project"`
	Name    string `json:"name"`
	Wake    bool   `json:"wake"`
	Backlog bool   `json:"backlog"`
	Compact bool   `json:"compact"`
}

type PlannerOverrides map[string][]PlannerOption

func (off PlannerOverrides) Planner(project, name string) Planner {
	options := off[name]
	return Planner{
		Project: project, Name: name,
		Wake:    !slices.Contains(options, PlannerWake),
		Backlog: !slices.Contains(options, PlannerBacklog),
		Compact: !slices.Contains(options, PlannerCompact),
	}
}

func (p Planner) CompactionSkip() string {
	switch {
	case !p.Wake:
		return WakeOff
	case !p.Compact:
		return CompactOff
	default:
		return ""
	}
}

func (s Store) PlannerOverrides() (PlannerOverrides, error) {
	_, off, err := s.readPlanners()
	return off, err
}

func (s Store) SetPlanner(name string, option PlannerOption, on bool) (Planner, error) {
	if !option.Valid() {
		return Planner{}, fmt.Errorf("unknown planner option %q", option)
	}
	var row Planner
	err := s.changePlanners(func(off PlannerOverrides) bool {
		options := off[name]
		changed := slices.Contains(options, option) == on
		if changed {
			if on {
				options = slices.DeleteFunc(options, func(value PlannerOption) bool { return value == option })
			} else {
				options = append(options, option)
			}
			if len(options) == 0 {
				delete(off, name)
			} else {
				off[name] = options
			}
		}
		row = off.Planner(s.project, name)
		return changed
	})
	return row, err
}

func (s Store) RemovePlanner(name string) error {
	return s.changePlanners(func(off PlannerOverrides) bool {
		_, found := off[name]
		delete(off, name)
		return found
	})
}

func (s Store) changePlanners(change func(PlannerOverrides) bool) (err error) {
	lock, err := s.lock(".jobs", false)
	if err != nil {
		return err
	}
	defer release(lock, &err)
	fields, off, err := s.readPlanners()
	if err != nil || !change(off) {
		return err
	}
	return s.writePlanners(fields, off)
}

func (s Store) plannersPath() string { return filepath.Join(s.root, "planners.json") }

func (s Store) readPlanners() (map[string]json.RawMessage, PlannerOverrides, error) {
	var fields map[string]json.RawMessage
	off := PlannerOverrides{}
	err := readJSON(s.plannersPath(), &fields)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]json.RawMessage{
			"kind": json.RawMessage(`"` + plannersKind + `"`), "schema_version": json.RawMessage("1"),
		}, off, nil
	}
	if err != nil {
		return nil, nil, err
	}
	if string(fields["kind"]) != `"`+plannersKind+`"` || string(fields["schema_version"]) != "1" {
		return nil, nil, fmt.Errorf("read planners.json: unsupported kind or schema_version")
	}
	if raw, present := fields["off"]; present {
		if err := json.Unmarshal(raw, &off); err != nil {
			return nil, nil, fmt.Errorf("read planners.json: %w", err)
		}
		if off == nil {
			return nil, nil, fmt.Errorf("read planners.json: off must be an object")
		}
	}
	return fields, off, nil
}

func (s Store) writePlanners(fields map[string]json.RawMessage, off PlannerOverrides) error {
	body, err := json.Marshal(off)
	if err != nil {
		return err
	}
	fields["off"] = body
	return writeJSON(s.plannersPath(), fields)
}
