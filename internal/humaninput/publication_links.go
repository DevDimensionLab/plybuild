package humaninput

import (
	"iter"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/workspace"
)

func PublicationsByBacklogItem(work workspace.ProjectWork, items map[string]bool, keys iter.Seq[string]) (map[string][]string, error) {
	inv, err := openQuestionInventory(store{work})
	if err != nil {
		return nil, err
	}
	defer inv.close()

	selected := make(map[string]bool)
	for key := range keys {
		selected[key] = true
	}
	byItem := make(map[string][]string)
	for _, entry := range inv.entries {
		id, jsonFile := strings.CutSuffix(entry.Name(), ".json")
		if !jsonFile {
			continue
		}
		record, err := inv.record(id)
		if errorCode(err) == CodeNotFound {
			continue
		}
		if err != nil {
			return nil, err
		}
		key := record.PublicationKey
		if !selected[key] {
			continue
		}
		for _, item := range record.BacklogItems {
			if items[item] {
				byItem[item] = append(byItem[item], key)
			}
		}
	}
	return byItem, nil
}
