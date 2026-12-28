package cmd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/devdimensionlab/plybuild/internal/atomicfile"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/privatestore"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

const (
	profileSwitching = "switching"
	profileWaiting   = "waiting"
	profileDone      = "done"
	profileFailed    = "failed"
	profileStart     = "start"
	profileStop      = "stop"
	profileKeep      = "keep"
	profileLimit     = agentCloseWait + agentStopCloseMargin
)

type profileRuntime struct {
	messages agentMessageDependencies
	start    agentStartDependencies
	detach   func(string, ...string) (int, error)
}

type profileAgent struct {
	Name   string  `json:"name"`
	Action string  `json:"action"`
	State  string  `json:"state"`
	Reason *string `json:"reason"`
}

type profileWorker struct {
	Name   string  `json:"name"`
	State  string  `json:"state"`
	Reason *string `json:"reason"`
}

type profileSwitch struct {
	Profile     string          `json:"profile"`
	State       string          `json:"state"`
	Reason      *string         `json:"reason"`
	RequestedAt time.Time       `json:"requested_at"`
	EndedAt     *time.Time      `json:"ended_at"`
	Agents      []profileAgent  `json:"agents"`
	Workers     []profileWorker `json:"workers"`
}

type profileStatus struct {
	Kind          string         `json:"kind"`
	SchemaVersion int            `json:"schema_version"`
	Active        *string        `json:"active"`
	Switch        *profileSwitch `json:"switch"`
}

// The request keeps its original membership and enough information to resume
// after a crash without repeating a launch or sending a second stop message.
type profileRequest struct {
	Switch      profileSwitch
	Active      string `json:",omitempty"`
	Members     []string
	Error       string `json:",omitempty"` // underlying inventory failure, when present
	Initialized bool
	PID         int
	Running     bool
	Steps       map[string]*profileAgentStep
	Workers     []profileWorkerStep
}

type profileAgentStep struct {
	Project      string
	Space        string
	Actor        string
	Begun        bool
	PreviousStop string
	StopID       string
}

type profileWorkerStep struct{ Name, Project, Actor string }

type profileStore struct{ root, dir string }

func (s profileRuntime) store() (profileStore, error) {
	d := s.messages.register
	ws, err := workspace.ObserveContaining(d.workspace)
	if err != nil {
		return profileStore{}, err
	}
	state, err := d.state.plyDir()
	if err != nil {
		return profileStore{}, err
	}
	return profileStore{ws.Root, filepath.Join(state, "agent-profiles", fmt.Sprintf("%x", sha256.Sum256([]byte(ws.Root))))}, nil
}

func (store profileStore) read() (*profileRequest, error) {
	path := filepath.Join(store.dir, "switch.json")
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	invalid := func(cause error) error {
		return fmt.Errorf("invalid profile switch file %s: %w; repair the file or move it aside and select the profile again", path, cause)
	}
	var req profileRequest
	if err = json.Unmarshal(b, &req); err != nil {
		return nil, invalid(err)
	}
	if req.Switch.Profile == "" || req.Switch.RequestedAt.IsZero() {
		return nil, invalid(errors.New("missing profile or requested_at"))
	}
	switch req.Switch.State {
	case profileSwitching, profileDone, profileFailed:
	default:
		return nil, invalid(fmt.Errorf("unknown state %q", req.Switch.State))
	}
	return &req, nil
}

func (store profileStore) save(req *profileRequest) error {
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	return atomicfile.Replace(filepath.Join(store.dir, "switch.json"), raw, 0600)
}

func (store profileStore) runnerLock() (*filelock.Lock, error) {
	return filelock.Acquire(filepath.Join(store.dir, "runner.lock"), filelock.Options{Nonblocking: true})
}

// Once the child has entered its loop the kernel lock identifies that
// particular invocation even if its PID is later reused.
func (store profileStore) live(req *profileRequest) (bool, error) {
	if !req.Running {
		if req.PID <= 0 {
			return false, nil
		}
		err := syscall.Kill(req.PID, 0)
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		if errors.Is(err, syscall.EPERM) {
			return true, nil
		}
		return err == nil, err
	}
	lock, err := store.runnerLock()
	if errors.Is(err, filelock.ErrBusy) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if err := lock.Release(); err != nil {
		return false, err
	}
	return false, nil
}

func (store profileStore) status() (profileStatus, error) {
	out := profileStatus{Kind: "PlyAgentProfileStatus@1", SchemaVersion: 1}
	// Read under the request lock so the child PID and selection become
	// visible together. An untouched workspace needs no runtime directory.
	if _, err := os.Stat(store.dir); errors.Is(err, fs.ErrNotExist) {
		return out, nil
	}
	err := privatestore.WithPrivateLock(store.dir, func() error {
		req, err := store.read()
		if err != nil || req == nil {
			return err
		}
		out.Active, out.Switch = req.active(), &req.Switch
		if req.Switch.State == profileSwitching {
			live, err := store.live(req)
			if err != nil {
				return err
			}
			if !live {
				out.Switch.State = "stalled"
				if out.Switch.Reason == nil {
					out.Switch.Reason = optionalString("runner_gone")
				}
			}
		}
		return nil
	})
	return out, err
}

func (s profileRuntime) use(cmd *cobra.Command, store profileStore, id string) error {
	var selected *profileRequest
	err := privatestore.WithPrivateLock(store.dir, func() error {
		req, err := store.read()
		if err != nil {
			return err
		}
		if req != nil && req.Switch.State == profileSwitching {
			if id != req.Switch.Profile {
				return fmt.Errorf("switch_in_progress: %s", req.Switch.Profile)
			}
			live, err := store.live(req)
			if err != nil {
				return err
			}
			selected = req
			if live {
				return nil
			}
		} else {
			defs, err := readAgentDefinitions(store.root)
			if err != nil {
				return err
			}
			profile, err := defs.Profile(id)
			if err != nil {
				return err
			}
			active := ""
			if req != nil {
				active = req.Active
			}
			req = newProfileRequest(*profile, defs, s.messages.now())
			req.Active = active
			selected = req
		}
		req.PID, req.Running, req.Switch.Reason = 0, false, nil
		if err := store.save(req); err != nil {
			return err
		}
		req.PID, err = s.detach(store.root, "agent", "profile", "use", "--continue")
		if err != nil {
			req.Switch.Reason = optionalString(err.Error())
			return errors.Join(err, store.save(req))
		}
		return store.save(req)
	})
	if err != nil {
		return err
	}
	return writeAssignmentJSON(cmd.OutOrStdout(), profileStatus{Kind: "PlyAgentProfileStatus@1", SchemaVersion: 1, Active: selected.active(), Switch: &selected.Switch})
}

func newProfileRequest(p workspacedef.Profile, d *workspacedef.Definitions, now time.Time) *profileRequest {
	req := &profileRequest{Switch: profileSwitch{Profile: p.ID, State: profileSwitching, RequestedAt: now.UTC().Truncate(time.Second), Agents: []profileAgent{}, Workers: []profileWorker{}}, Members: p.Agents, Steps: map[string]*profileAgentStep{}}
	for _, project := range d.Projects {
		for _, a := range project.Agents {
			req.Steps[a.Name] = &profileAgentStep{Project: project.ID, Space: a.SpaceLabel()}
		}
	}
	return req
}

func (s profileRuntime) run(cmd *cobra.Command, store profileStore) error {
	var req *profileRequest
	var lease *filelock.Lock
	err := privatestore.WithPrivateLock(store.dir, func() error {
		var err error
		req, err = store.read()
		if err != nil || req == nil || req.Switch.State != profileSwitching {
			return err
		}
		lease, err = store.runnerLock()
		if errors.Is(err, filelock.ErrBusy) && !req.Running {
			// A new selection may arrive between the previous runner's final
			// write and its return. That runner only has to release the lock.
			lease, err = filelock.Acquire(filepath.Join(store.dir, "runner.lock"), filelock.Options{})
		} else if errors.Is(err, filelock.ErrBusy) {
			return nil
		}
		if err != nil {
			req.PID, req.Running = 0, false
			req.Switch.Reason = optionalString(err.Error())
			return errors.Join(err, store.save(req))
		}
		req.Running, req.PID = true, os.Getpid()
		if err := store.save(req); err != nil {
			req.fail(err.Error(), s.messages.now())
			return errors.Join(err, store.save(req))
		}
		return nil
	})
	if lease != nil {
		defer func() { _ = lease.Release() }()
	}
	if err != nil || lease == nil {
		return err
	}
	if err := s.runSteps(cmd, store, req); err != nil {
		req.fail(err.Error(), s.messages.now())
		return errors.Join(err, store.save(req))
	}
	return nil
}

func (s profileRuntime) runSteps(cmd *cobra.Command, store profileStore, req *profileRequest) error {
	ctx, cancel := context.WithTimeout(cmd.Context(), req.Switch.RequestedAt.Add(profileLimit).Sub(s.messages.now()))
	defer cancel()
	cmd.SetContext(ctx)
	for {
		if ctx.Err() != nil {
			req.fail("deadline_passed", s.messages.now())
			return store.save(req)
		}
		if !req.Initialized {
			if err := s.prepare(req, store.root); err != nil {
				if isAgentObservationError(err) && waitProfilePoll(ctx) {
					continue
				}
				req.fail("inventory_failed", s.messages.now())
				req.Error = err.Error()
				return store.save(req)
			}
			req.Initialized = true
			if err := store.save(req); err != nil {
				return err
			}
		}
		for i := range req.Switch.Agents {
			row := &req.Switch.Agents[i]
			if row.State != profileWaiting || ctx.Err() != nil {
				continue
			}
			if err := s.advance(cmd, store, req, row); err != nil {
				return err
			}
		}
		if err := s.cleanWorkers(cmd, req, store); err != nil {
			return err
		}
		if ctx.Err() != nil {
			req.fail("deadline_passed", s.messages.now())
		} else {
			req.finish(s.messages.now())
		}
		if req.Switch.State != profileSwitching {
			return store.save(req)
		}
		waitProfilePoll(ctx)
	}
}

func waitProfilePoll(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(2 * time.Second):
		return true
	}
}

func (req *profileRequest) finish(now time.Time) {
	if len(req.Workers) > 0 {
		return
	}
	state := profileDone
	for _, r := range req.Switch.Agents {
		if r.State == profileWaiting {
			return
		}
		if r.State == profileFailed {
			state = profileFailed
		}
	}
	end := now.UTC().Truncate(time.Second)
	req.Switch.State, req.Switch.EndedAt = state, &end
	if state == profileFailed {
		req.Switch.Reason = optionalString("agents_failed")
	} else {
		req.Active = req.Switch.Profile
	}
}

func (req *profileRequest) active() *string {
	if req.Active == "" {
		return nil
	}
	return &req.Active
}

func (req *profileRequest) fail(reason string, now time.Time) {
	for i := range req.Switch.Agents {
		row := &req.Switch.Agents[i]
		if row.State == profileWaiting {
			row.State, row.Reason = profileFailed, optionalString(reason)
		}
	}
	end := now.UTC().Truncate(time.Second)
	req.Switch.EndedAt = &end
	req.Switch.State = profileFailed
	req.Switch.Reason = optionalString(reason)
}
