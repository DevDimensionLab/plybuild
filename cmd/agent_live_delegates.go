package cmd

import (
	"github.com/devdimensionlab/plybuild/internal/agentregister"
	"github.com/devdimensionlab/plybuild/internal/agentwork"
)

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
