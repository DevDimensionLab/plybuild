package cmd

import (
	"maps"
	"slices"

	"github.com/devdimensionlab/plybuild/internal/delivery"
	"github.com/devdimensionlab/plybuild/internal/humaninput"
	"github.com/devdimensionlab/plybuild/internal/workspace"
)

type deliveryPublication struct {
	Key   string `json:"key"`
	Title string `json:"title"`
}

type deliveryListEntry struct {
	delivery.Record
	Publications []deliveryPublication `json:"publications"`
}

func deliveryListEntries(project workspace.ProjectRecord, root string, records []delivery.Record, reviewTitles map[string]string) ([]deliveryListEntry, error) {
	backlogItems := make(map[string]bool)
	for _, record := range records {
		for _, id := range record.BacklogItems {
			backlogItems[id] = true
		}
	}
	var byItem map[string][]string
	if len(backlogItems) != 0 && len(reviewTitles) != 0 {
		work, err := project.Work(root)
		if err != nil {
			return nil, err
		}
		byItem, err = humaninput.PublicationsByBacklogItem(work, backlogItems, maps.Keys(reviewTitles))
		if err != nil {
			return nil, err
		}
	}

	entries := make([]deliveryListEntry, 0, len(records))
	for _, record := range records {
		keys := make(map[string]bool)
		if record.PublicationKey != nil {
			if _, exists := reviewTitles[*record.PublicationKey]; exists {
				keys[*record.PublicationKey] = true
			}
		}
		for _, id := range record.BacklogItems {
			for _, key := range byItem[id] {
				keys[key] = true
			}
		}
		entry := deliveryListEntry{Record: record, Publications: make([]deliveryPublication, 0, len(keys))}
		for _, key := range slices.Sorted(maps.Keys(keys)) {
			entry.Publications = append(entry.Publications, deliveryPublication{Key: key, Title: reviewTitles[key]})
		}
		entries = append(entries, entry)
	}
	return entries, nil
}
