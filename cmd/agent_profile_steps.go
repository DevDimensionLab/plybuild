package cmd

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"

	"github.com/devdimensionlab/plybuild/internal/agentmessage"
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentstart"
	"github.com/devdimensionlab/plybuild/internal/agentstatus"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/assignment"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/spf13/cobra"
)

// prepare takes one inventory before issuing any start, stop or close.
func (s profileRuntime) prepare(req *profileRequest, root string) error {
	register := s.messages.register
	ws, err := register.readWorkspace()
	if err != nil {
		return err
	}
	view, err := register.readCompleteRegister()
	if err != nil {
		return agentObservationError{err}
	}
	agents, err := register.herdr.List()
	if err != nil {
		return agentObservationError{err}
	}
	for _, name := range req.Members {
		row := profileAgent{Name: name, Action: profileStart, State: profileWaiting}
		if req.Steps[name] == nil {
			profileResult(&row, errors.New("unknown agent"))
		}
		req.Switch.Agents = append(req.Switch.Agents, row)
	}
	bound := bindLiveAgents(view.records, agents)
	live := map[string][]string{}
	for _, r := range view.records {
		b, ok := bound[r.Actor]
		if !ok || (!workspace.PathWithin(root, r.Cwd) && !ws.inRepo(r.Cwd)) {
			continue
		}
		if !slices.ContainsFunc(ws.projects, func(p workspace.ProjectRecord) bool { return string(p.ID) == r.Project }) {
			continue
		}
		step := req.Steps[r.Name]
		if step == nil || step.Project != r.Project {
			if slices.Contains(agentCloseWhenDoneRoles, r.Role) {
				req.Workers = append(req.Workers, profileWorkerStep{r.Name, r.Project, r.Actor})
			}
			continue
		}
		for range b.Indexes {
			live[r.Name] = append(live[r.Name], r.Actor)
		}
	}
	members := map[string]bool{}
	for i := range req.Switch.Agents {
		row := &req.Switch.Agents[i]
		members[row.Name] = true
		matches := live[row.Name]
		if len(matches) == 0 {
			continue
		}
		row.Action = profileKeep
		if len(matches) > 1 {
			profileResult(row, errors.New("ambiguous live agent"))
		} else {
			req.Steps[row.Name].Actor = matches[0]
		}
	}
	var stops []profileAgent
	for _, name := range slices.Sorted(maps.Keys(live)) {
		if members[name] {
			continue
		}
		row := profileAgent{Name: name, Action: profileStop, State: profileWaiting}
		matches := live[name]
		if len(matches) == 1 {
			req.Steps[name].Actor = matches[0]
		} else {
			profileResult(&row, errors.New("ambiguous live agent"))
		}
		stops = append(stops, row)
	}
	if len(stops) > 0 {
		req.Switch.Agents = append(stops, req.Switch.Agents...)
	}
	return nil
}

func (s profileRuntime) advance(cmd *cobra.Command, store profileStore, req *profileRequest, row *profileAgent) error {
	step := req.Steps[row.Name]
	if step == nil {
		profileResult(row, fmt.Errorf("missing switch step for %s", row.Name))
		return store.save(req)
	}
	switch row.Action {
	case profileStart, profileKeep:
		return s.startMember(cmd, store, req, row, step)
	case profileStop:
		return s.stopOutside(cmd, store, req, row, step)
	default:
		return fmt.Errorf("invalid pending profile action %q", row.Action)
	}
}

func profileResult(row *profileAgent, err error) {
	row.State, row.Reason = profileDone, nil
	if err != nil {
		row.State, row.Reason = profileFailed, optionalString(err.Error())
	}
}

func (s profileRuntime) startMember(cmd *cobra.Command, store profileStore, req *profileRequest, row *profileAgent, step *profileAgentStep) error {
	record, live, liveErr := s.messages.register.registeredHerdrAgent(step.Project, row.Name, true)
	switch {
	case liveErr == nil:
		return s.keepMember(store, req, row, step, record, live)
	case isAgentObservationError(liveErr):
		return nil
	case !errors.Is(liveErr, errNoLiveAgent):
		profileResult(row, liveErr)
	case step.Actor != "":
		profileResult(row, agentSessionChanged(row.Name))
	case step.Begun:
		// A terminated runner may have created a tab without registering it.
		// Do not replay a start with unknown effects.
		profileResult(row, errors.New("interrupted start without a confirmed running agent"))
	default:
		row.Action = profileStart
		step.Begun = true
		if err := store.save(req); err != nil {
			return err
		}
		start := newAgentStartCommand(s.start)
		start.SetOut(io.Discard)
		start.SetErr(cmd.ErrOrStderr())
		start.SilenceErrors, start.SilenceUsage = true, true
		start.SetArgs([]string{row.Name, "--project", step.Project, "--new-herdr-workspace"})
		err := start.ExecuteContext(cmd.Context())
		if isAgentObservationError(err) || errors.Is(err, errAgentHerdrUnavailable) {
			// Only reads before the first launch effect carry these errors.
			step.Begun = false
		} else {
			profileResult(row, err)
		}
	}
	return store.save(req)
}

func (s profileRuntime) pendingMemberStop(project, name, actor string) (bool, error) {
	found, err := resolveAssignmentProject(s.messages.register.workspace, project)
	if err != nil {
		return false, err
	}
	dir, err := found.Data().Assignments()
	if err != nil {
		return false, err
	}
	last, err := lastAgentStop(assignment.Open(dir), name, actor)
	if err != nil || last == nil {
		return false, err
	}
	close, err := s.messages.stopClose(found, name, *last, true)
	return close == nil, err
}

func (s profileRuntime) keepMember(store profileStore, req *profileRequest, row *profileAgent, step *profileAgentStep, record agentregister.Record, live agentwork.Observation) error {
	if step.Actor != "" && record.Actor != step.Actor {
		profileResult(row, agentSessionChanged(row.Name))
		return store.save(req)
	}
	if !step.Begun {
		row.Action = profileKeep
	}
	pending, err := s.pendingMemberStop(step.Project, row.Name, record.Actor)
	if err != nil {
		return nil
	}
	if pending {
		row.Action = profileKeep
		profileResult(row, errors.New("pending_stop"))
		return store.save(req)
	}
	if step.Begun {
		profileResult(row, s.confirmStartedMember(row.Name, live))
		return store.save(req)
	}
	if !workspace.PathWithin(store.root, record.Cwd) {
		ws, err := s.messages.register.readWorkspace()
		if err != nil {
			return nil
		}
		if !ws.inRepo(record.Cwd) {
			profileResult(row, errors.New("agent runs in another Ply workspace"))
			return store.save(req)
		}
	}
	spaces, err := s.messages.register.herdr.Workspaces()
	if err != nil {
		return nil
	}
	profileResult(row, nil)
	if !slices.ContainsFunc(spaces, func(w agentwork.Workspace) bool { return w.ID == live.Workspace && w.Label == step.Space }) {
		row.Reason = optionalString("other_space")
	}
	return store.save(req)
}

// Registration happens before submitting the startup prompt. After a crash
// the live pane alone cannot confirm that the start reached its last step.
func (s profileRuntime) confirmStartedMember(name string, live agentwork.Observation) error {
	state, err := s.messages.register.state.plyDir()
	if err != nil {
		return err
	}
	receipt, err := readAgentStartReceipt(agentStartReceiptPath(state, name))
	if err != nil {
		return err
	}
	if receipt.Reached != agentstart.ReachedPromptSubmitted || receipt.EffectUnknown() || receipt.Pane != live.Pane || receipt.Terminal != live.Terminal {
		return errors.New("interrupted start without a confirmed startup prompt")
	}
	return nil
}

func (s profileRuntime) stopOutside(cmd *cobra.Command, store profileStore, req *profileRequest, row *profileAgent, step *profileAgentStep) error {
	read := func(send bool) (agentStopResult, error) {
		return s.messages.stopAgentFor(cmd, step.Project, row.Name, send, step.Actor)
	}
	result, err := read(false)
	if isAgentObservationError(err) {
		return nil
	}
	if err != nil || !result.Running {
		profileResult(row, err)
		return store.save(req)
	}
	current := ""
	if result.Request != nil {
		current = result.Request.Assignment
	}
	if !step.Begun {
		step.Begun = true
		// Record which old request to exclude before the first send. An open
		// request for this session already does the work of this switch.
		if result.requestForSession && (result.Close == nil || result.Request.State != string(assignment.StateDone)) {
			step.StopID = current
		} else {
			step.PreviousStop = current
		}
		if err := store.save(req); err != nil {
			return err
		}
	} else if step.StopID == "" && result.requestForSession && current != step.PreviousStop {
		step.StopID = current
	}
	if step.StopID == "" {
		result, err = read(true)
		if isAgentObservationError(err) {
			return nil
		}
		if err != nil || !result.Running {
			profileResult(row, err)
			return store.save(req)
		}
		if result.Request == nil {
			profileResult(row, errors.New("no stop request recorded"))
			return store.save(req)
		}
		step.StopID = result.Request.Assignment
		if err := store.save(req); err != nil {
			return err
		}
	}
	switch {
	case !result.requestForSession || result.Request.Assignment != step.StopID:
		profileResult(row, errors.New("stop request superseded"))
	case result.Close != nil:
		if result.Close.Outcome == agentCloseClosed {
			profileResult(row, nil)
		} else {
			reason := result.Close.Outcome
			if result.Close.Reason != nil {
				reason = *result.Close.Reason
			}
			profileResult(row, errors.New(reason))
		}
	case result.Request.Delivery.Outcome == agentmessage.OutcomeNotDelivered && !result.Request.Delivery.Retry:
		reason := result.Request.Delivery.Outcome
		if result.Request.Delivery.Reason != nil {
			reason = *result.Request.Delivery.Reason
		}
		profileResult(row, errors.New(reason))
	default:
		return nil
	}
	return store.save(req)
}

func (s profileRuntime) cleanWorkers(cmd *cobra.Command, req *profileRequest, store profileStore) error {
	for len(req.Workers) > 0 {
		result := s.worker(cmd, req.Workers[0])
		req.Switch.Workers = append(req.Switch.Workers, result)
		req.Workers = req.Workers[1:]
		if err := store.save(req); err != nil {
			return err
		}
	}
	return nil
}

func (s profileRuntime) worker(cmd *cobra.Command, w profileWorkerStep) profileWorker {
	result := profileWorker{Name: w.Name, State: "left"}
	d := s.messages.register
	var observation agentwork.Observation
	check := func() error {
		if err := cmd.Context().Err(); err != nil {
			return err
		}
		record, obs, err := d.registeredHerdrAgent(w.Project, w.Name, false)
		if err != nil {
			return err
		}
		if record.Actor != w.Actor || !slices.Contains(agentCloseWhenDoneRoles, record.Role) {
			return errors.New("worker session changed")
		}
		project, err := resolveAssignmentProject(d.workspace, w.Project)
		if err != nil {
			return err
		}
		posts, invalid, err := agentStatusPosts(project)
		if err != nil {
			return err
		}
		if len(invalid) > 0 {
			return errors.New("invalid agent status")
		}
		if !slices.ContainsFunc(posts, func(p agentregister.Status) bool {
			return p.Actor == w.Actor && p.State == agentstatus.StateDone && !p.Expired
		}) {
			return errors.New("no current done post")
		}
		observation = obs
		return nil
	}
	if err := check(); err != nil {
		result.Reason = optionalString(err.Error())
		return result
	}
	if observation.Status != "idle" && observation.Status != "done" {
		result.Reason = optionalString("Herdr status: " + observation.Status)
		return result
	}
	code, err := d.closeWhenIdleAndLog(cmd, w.Project, w.Name, w.Actor, "")
	if code == agentCloseClosed {
		result.State = "closed"
	}
	if err != nil {
		result.Reason = optionalString(err.Error())
	}
	return result
}
