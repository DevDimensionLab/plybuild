package inbox

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
)

func PreserveAgentMetadata(root, project string, agents map[string]AgentMetadata, missingOnly bool, skip *Conversations) error {
	owners, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var failures []error
	for _, owner := range owners {
		if !owner.IsDir() || CheckOwner(owner.Name()) != nil {
			continue
		}
		if skip != nil && skip.root == root && skip.project == project && skip.owner == owner.Name() {
			continue
		}
		c, err := OpenConversations(root, project, owner.Name())
		if err == nil {
			err = c.preserveAgentMetadata(agents, missingOnly)
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("owner %s: %w", owner.Name(), err))
		}
	}
	return errors.Join(failures...)
}

func (c *Conversations) preserveAgentMetadata(agents map[string]AgentMetadata, missingOnly bool) error {
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()
	exists, err := realDirectory(c.dir())
	if err != nil {
		return err
	}
	var names []ConversationName
	if exists {
		names, err = c.readNames()
		if err != nil {
			return err
		}
	}
	known := make(map[string]ConversationName, len(names))
	for _, name := range names {
		known[name.ConversationID] = name
	}
	var changed []ConversationName
	var followed map[string]bool
	for _, id := range slices.Sorted(maps.Keys(agents)) {
		name, ok := known[id]
		agent := agents[id]
		if (ok && missingOnly) || name.AgentMetadata == agent {
			continue
		}
		if !ok && agent.AgentProject != c.project {
			if !exists {
				continue
			}
			if followed == nil {
				follow, err := c.readFollow()
				if err != nil {
					return err
				}
				followed = make(map[string]bool, len(follow.Conversations))
				for _, entry := range follow.Conversations {
					followed[entry.ConversationID] = true
				}
			}
			if !followed[id] {
				messages, _, err := c.messageFiles(id)
				if err != nil {
					return err
				}
				if len(messages) == 0 {
					continue
				}
			}
		}
		name.ConversationID = id
		name.AgentMetadata = agent
		known[id] = name
		changed = append(changed, name)
	}
	if len(changed) == 0 {
		return nil
	}
	names = slices.SortedFunc(maps.Values(known), func(a, b ConversationName) int {
		return cmp.Compare(a.ConversationID, b.ConversationID)
	})
	if !exists {
		if err := ensureDirectories(filepath.Join(c.root, c.owner), c.dir()); err != nil {
			return err
		}
	}
	return c.writeNames(names, changed)
}
