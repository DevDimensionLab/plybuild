package inbox

import (
	"cmp"
	"errors"
	"io/fs"
	"maps"
	"os"
	"slices"
)

func PreserveAgentMetadata(root, project string, agents map[string]AgentMetadata, namedOnly bool) error {
	owners, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, owner := range owners {
		if !owner.IsDir() || CheckOwner(owner.Name()) != nil {
			continue
		}
		c, err := OpenConversations(root, project, owner.Name())
		if err != nil {
			return err
		}
		if exists, err := realDirectory(c.dir()); err != nil {
			return err
		} else if !exists {
			continue
		}
		if err := c.preserveAgentMetadata(agents, namedOnly); err != nil {
			return err
		}
	}
	return nil
}

func (c *Conversations) preserveAgentMetadata(agents map[string]AgentMetadata, namedOnly bool) error {
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()
	names, err := c.readNames()
	if err != nil {
		return err
	}
	known := map[string]ConversationName{}
	followed := map[string]bool{}
	if !namedOnly {
		follow, err := c.readFollow()
		if err != nil {
			return err
		}
		for _, entry := range follow.Conversations {
			followed[entry.ConversationID] = true
		}
	}
	for _, name := range names {
		known[name.ConversationID] = name
	}
	var changed []ConversationName
	for _, id := range slices.Sorted(maps.Keys(agents)) {
		name, ok := known[id]
		if !ok && namedOnly {
			continue
		}
		if !ok && !followed[id] {
			messages, _, err := c.messageFiles(id)
			if err != nil {
				return err
			}
			if len(messages) == 0 {
				continue
			}
		}
		if name.AgentMetadata == agents[id] {
			continue
		}
		name.ConversationID = id
		name.AgentMetadata = agents[id]
		known[id] = name
		changed = append(changed, name)
	}
	if len(changed) == 0 {
		return nil
	}
	names = slices.SortedFunc(maps.Values(known), func(a, b ConversationName) int {
		return cmp.Compare(a.ConversationID, b.ConversationID)
	})
	return c.writeNames(names, changed)
}
