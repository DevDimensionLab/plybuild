package cmd

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
	"github.com/devdimensionlab/plybuild/internal/filelock"
	"github.com/devdimensionlab/plybuild/internal/taskactor"
)

const liveDelegateLimit = 3

func delegateStartLimitHelp(command string) string {
	return fmt.Sprintf("Before opening a new development tab, %s checks whether the plan agent already has %d live delegates. At the limit it refuses the start and names the live delegates. Live agents started by that plan agent with role delegate or developer count. Review starts use no slot.", command, liveDelegateLimit)
}

func (d agentRegisterDependencies) lockDelegateStart(planner string) (*filelock.Lock, error) {
	state, err := d.state.plyDir()
	if err != nil {
		return nil, err
	}
	return filelock.Acquire(filepath.Join(state, "delegate-start-"+planner+".lock"), filelock.Options{})
}

func (d agentRegisterDependencies) checkDelegateSlot(planner string) error {
	store, err := d.store()
	if err != nil {
		return err
	}
	records, _, err := store.List()
	if err != nil {
		return err
	}
	agents, err := d.herdr.List()
	if err != nil {
		return fmt.Errorf("cannot count live delegates for %s: %w", planner, err)
	}

	var names []string
	for _, record := range liveDelegatesOf(planner, records, agents) {
		if record.Role == agentregister.RoleDelegate || record.Role == taskactor.RoleDeveloper {
			names = append(names, record.Name)
		}
	}
	if len(names) >= liveDelegateLimit {
		slices.Sort(names)
		return fmt.Errorf("delegate_limit: %s may have at most %d live delegates; wait for a tab to close or close one of: %s", planner, liveDelegateLimit, strings.Join(names, ", "))
	}
	return nil
}

func liveDelegatesOf(starter string, records []agentregister.Record, agents []agentwork.Observation) []agentregister.Record {
	live := liveDelegateActors(records, agents)
	var delegates []agentregister.Record
	for _, record := range records {
		if live[record.Actor] && *record.StartedByAgent == starter {
			delegates = append(delegates, record)
		}
	}
	return delegates
}

func liveDelegateActors(records []agentregister.Record, agents []agentwork.Observation) map[string]bool {
	bound := bindLiveAgents(records, agents)
	live := map[string]bool{}
	for _, record := range records {
		if record.StartedByAgent == nil {
			continue
		}
		for _, index := range bound[record.Actor].Indexes {
			if agents[index].Pane != "" && agents[index].Tab != "" {
				live[record.Actor] = true
				break
			}
		}
	}
	return live
}
