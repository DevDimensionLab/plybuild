package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/backlog"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/workmeasure"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"github.com/devdimensionlab/plybuild/internal/workspacedef"
	"github.com/spf13/cobra"
)

const (
	pipelineRecordingInterval  = 30 * time.Second
	pipelineRecordingItemLimit = 3
)

type pipelineAgentObservation struct {
	Provider           string `json:"provider,omitempty"`
	Model              string `json:"model,omitempty"`
	State              string `json:"state,omitempty"`
	ContextUsedPercent *int   `json:"context_used_percent,omitempty"`
}

func recordingAgentObservation(agent agentregister.Agent) pipelineAgentObservation {
	return pipelineAgentObservation{
		Provider: agent.Provider, Model: agent.Model, State: agent.Observed.State,
		ContextUsedPercent: agent.Observed.ContextUsedPercent,
	}
}

type recordingProdTime struct {
	Since string `json:"since"`
	Count int    `json:"count"`
}

type recordingWorker struct {
	pipelineWorker
	pipelineAgentObservation
}

type recordingPlanner struct {
	pipelinePlanner
	pipelineAgentObservation
}

type recordingPipeline struct {
	Kind          string                              `json:"kind"`
	SchemaVersion int                                 `json:"schema_version"`
	Project       string                              `json:"project"`
	Counts        backlog.PipelineCounts              `json:"counts"`
	Planning      []recordingPlanner                  `json:"planning"`
	Items         []backlog.PipelineItem              `json:"items"`
	Waits         []backlog.PipelineWait              `json:"waits"`
	Workers       []recordingWorker                   `json:"workers"`
	Agents        map[string]pipelineAgentObservation `json:"agents"`
	ProdTimes     []recordingProdTime                 `json:"prod_times"`
}

func addBacklogRecordingCommands(root *cobra.Command, resolveWorkspace func() (workspace.Dependencies, error), readers pipelineReaders) {
	now := readers.now
	if now == nil {
		now = time.Now
	}
	resolve := func() (string, pipelineRecordingStore, error) {
		dependencies, err := resolveWorkspace()
		if err != nil {
			return "", "", err
		}
		observed, err := workspace.ObserveContaining(dependencies)
		if err != nil {
			return "", "", err
		}
		store, err := recordingStore(observed.Root)
		return observed.Root, store, err
	}
	pipeline, _, err := root.Find([]string{"pipeline"})
	if err != nil {
		panic(err)
	}
	pipeline.AddCommand(&cobra.Command{
		Use:     "record",
		Short:   "Record Pipeline twice for every Project in the workspace",
		Long:    "Record Pipeline for every registered Project at the start of a run and again about 30 seconds later. An overlapping run exits successfully. A Project read failure leaves a gap and returns an error after the other Projects have been recorded. Recordings stay under $XDG_STATE_HOME/ply/pipeline-recording (default ~/.local/state/ply/pipeline-recording) and older local dates are removed at the next recording. Each recording also keeps, in <project wrapper>/data/backlog-measurements, the pipeline phase of every item in design, development, review and test, and the provider-reported tokens of the sessions Ply started for an Assignment in an Epic's working copy, which ply backlog measurements reads. A round that fails is kept there as unobserved time, tokens are kept also in a round where only the Epics could be read, and a measurement that cannot be written fails the round after its Pipeline frame is stored.",
		Example: "  ply backlog pipeline record",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, store, err := resolve()
			if err != nil {
				return err
			}
			return recordWorkspacePipeline(cmd.Context(), root, store, readers, now)
		},
	})
	var project, format string
	read := &cobra.Command{
		Use:     "recording",
		Short:   "Read this Project's Pipeline recordings for the machine's local date",
		Long:    "Read the selected Project's Pipeline recordings for the machine's local date. Each frame has a UTC observation time and references in maps and states. State prod_times counts items with a known UTC delivery time. Compute client-local calendar windows using the frame time.",
		Example: "  ply backlog pipeline recording --project ply --format json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := workspace.ParseProjectID(project)
			if err != nil {
				return backlogInvalidArguments("a valid --project is required")
			}
			if format != "json" {
				return backlogInvalidArguments("--format must be json")
			}
			root, store, err := resolve()
			if err != nil {
				return err
			}
			defs, err := recordingDefinitions(root)
			if err != nil {
				return err
			}
			if !slices.ContainsFunc(defs.Projects, func(p workspacedef.Project) bool { return p.ID == string(id) }) {
				return backlogProjectError(project, &workspace.ProjectError{Class: workspace.ErrorProjectNotFound})
			}
			doc, err := store.read(project, now)
			if err != nil {
				return err
			}
			return writeBacklogJSON(cmd.OutOrStdout(), doc)
		},
	}
	read.Flags().StringVar(&project, "project", "", "project ID")
	read.Flags().StringVar(&format, "format", "json", "output format (json)")
	pipeline.AddCommand(read)
}

func recordingDefinitions(root string) (*workspacedef.Definitions, error) {
	defs, _, err := workspace.ReadDefinitions(root)
	if err == nil && defs == nil {
		err = workspace.MissingDefinitions(root)
	}
	return defs, err
}

func recordWorkspacePipeline(ctx context.Context, root string, store pipelineRecordingStore, readers pipelineReaders, now func() time.Time) (err error) {
	if err := os.MkdirAll(string(store), 0o700); err != nil {
		return err
	}
	lock, err := filelock.Acquire(filepath.Join(string(store), "run.lock"), filelock.Options{Nonblocking: true})
	if errors.Is(err, filelock.ErrBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		if e := lock.Release(); e != nil {
			err = errors.Join(err, e)
		}
	}()
	start := now()
	first := recordPipelineRound(ctx, root, store, readers, now)
	timer := time.NewTimer(start.Add(pipelineRecordingInterval).Sub(now()))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return errors.Join(first, ctx.Err())
	case <-timer.C:
	}
	if !now().UTC().Before(start.UTC().Add(2 * pipelineRecordingInterval)) {
		return first
	}
	return errors.Join(first, recordPipelineRound(ctx, root, store, readers, now))
}

func recordPipelineRound(ctx context.Context, root string, store pipelineRecordingStore, readers pipelineReaders, now func() time.Time) error {
	if err := store.rollOver(now); err != nil {
		return err
	}
	defs, err := recordingDefinitions(root)
	if err != nil {
		return err
	}
	dependencies := workspace.SystemDependenciesAt(root)
	show := func(id workspace.ProjectID) (workspace.ProjectResult, error) {
		return workspace.ShowProject(dependencies, id)
	}
	var failures []error
	usage := newPlannerUsageRound(readers.sessions, defs.Projects, show)
	for _, project := range defs.Projects {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		at := now()
		if err := recordProjectPipeline(ctx, show, project.ID, store, readers, at, now); err != nil {
			failures = append(failures, fmt.Errorf("record Pipeline for %s at %s: %w", project.ID, at.UTC().Format(time.RFC3339Nano), err))
		}
		if err := usage.record(project, at); err != nil {
			failures = append(failures, fmt.Errorf("record planner usage for %s at %s: %w", project.ID, at.UTC().Format(time.RFC3339Nano), err))
		}
	}
	return errors.Join(failures...)
}

func recordProjectPipeline(ctx context.Context, show func(workspace.ProjectID) (workspace.ProjectResult, error), project string, store pipelineRecordingStore, readers pipelineReaders, at time.Time, now func() time.Time) error {
	result, err := show(workspace.ProjectID(project))
	if err != nil {
		return err
	}
	drawing, err := workspace.MarshalPipelineMap(result)
	if err != nil {
		return err
	}
	// Keep the primary Project lookup shared across map and state.
	lookup := func(id workspace.ProjectID) (workspace.ProjectResult, error) {
		if id == result.Project.ID {
			return result, nil
		}
		return show(id)
	}
	var agents pipelineAgents
	readAgents := readers.agents
	if readers.agentsWithContext != nil {
		readAgents = readers.agentsWithContext
	}
	if readAgents != nil {
		readers.agents = func(p workspace.ProjectRecord) (pipelineAgents, error) {
			var err error
			agents, err = readAgents(p)
			return agents, err
		}
	}
	paths, err := backlogDirectory(lookup, readers)(project)
	if err != nil {
		return err
	}
	measure := func(record func(workmeasure.Store) error) error {
		dir, err := paths.measurements()
		if err != nil {
			return err
		}
		return record(workmeasure.Open(dir))
	}
	read, err := readBacklogPipeline(ctx, paths, project, pipelineRecordingItemLimit, true)
	var state json.RawMessage
	if err == nil {
		state, err = pipelineStateAt(project, read, agents)
	}
	recordTokens := func() error {
		if !slices.ContainsFunc(read.sources, func(source agentListSource) bool { return source.Source == "epics" && source.Status == "ok" }) {
			return nil
		}
		tokens := workmeasure.TokenObservation{At: at, Root: paths.wrapper}
		for path, epic := range read.folders.WorkingCopies() {
			tokens.Copies = append(tokens.Copies, workmeasure.WorkingCopy{Path: path, Items: epic.BacklogItems, NamedSince: epic.BacklogItemsSince})
		}
		return measure(func(store workmeasure.Store) error {
			return store.RecordTokens(tokens, paths.assignments, paths.bindings, readers.sessions)
		})
	}
	if err != nil {
		return errors.Join(err, measure(func(store workmeasure.Store) error { return store.RecordFailedRound(at) }), recordTokens())
	}
	observation := workmeasure.Observation{At: at}
	for _, item := range read.pipeline.Items {
		switch item.Phase {
		case backlog.PipelineDesign, backlog.PipelineDevelopment, backlog.PipelineReview, backlog.PipelineTest:
			observation.Items = append(observation.Items, workmeasure.ItemObservation{ID: item.ID, Phase: item.Phase})
		}
	}
	return errors.Join(store.append(project, at, now, drawing, state), measure(func(store workmeasure.Store) error { return store.Record(observation) }), recordTokens())
}

func pipelineStateAt(project string, read backlogPipelineRead, agents pipelineAgents) (json.RawMessage, error) {
	for _, source := range read.sources {
		if source.Status != "ok" {
			return nil, fmt.Errorf("%s: %s", source.Source, source.Error)
		}
	}
	if len(read.invalid) > 0 {
		return nil, fmt.Errorf("%d backlog entries could not be read", len(read.invalid))
	}
	state := recordingPipeline{
		Kind: backlog.PipelineKind, SchemaVersion: 1, Project: project,
		Counts: read.pipeline.Counts, Waits: read.pipeline.Waits,
		Items: []backlog.PipelineItem{}, Planning: []recordingPlanner{}, Workers: []recordingWorker{},
		Agents: map[string]pipelineAgentObservation{}, ProdTimes: []recordingProdTime{},
	}
	names := map[string]bool{}
	prod := 0
	for _, item := range read.pipeline.Items {
		if item.Phase == backlog.PipelineProd {
			if item.Since != nil {
				if n := len(state.ProdTimes); n > 0 && state.ProdTimes[n-1].Since == *item.Since {
					state.ProdTimes[n-1].Count++
				} else {
					state.ProdTimes = append(state.ProdTimes, recordingProdTime{*item.Since, 1})
				}
			}
			prod++
			if prod > pipelineRecordingItemLimit {
				continue
			}
		}
		state.Items = append(state.Items, item)
		if item.Phase != backlog.PipelineQueue {
			names[item.Agent] = true
		}
	}
	for _, planner := range read.planning {
		state.Planning = append(state.Planning, recordingPlanner{planner, planner.observed})
	}
	workers := make(map[string]pipelineAgentObservation, len(agents.workers))
	for _, worker := range agents.workers {
		workers[worker.Actor] = recordingAgentObservation(worker)
	}
	for _, worker := range read.workers {
		observed := workers[worker.Actor]
		worker.Actor = recordingRef([]byte(worker.Actor))
		state.Workers = append(state.Workers, recordingWorker{worker, observed})
		names[worker.StartedByAgent] = true
	}
	byName := map[string][]agentregister.Agent{}
	for _, agent := range agents.observed {
		if names[agent.Name] {
			byName[agent.Name] = append(byName[agent.Name], agent)
		}
	}
	for name, matches := range byName {
		if len(matches) == 1 {
			state.Agents[name] = recordingAgentObservation(matches[0])
		}
	}
	return json.Marshal(state)
}
