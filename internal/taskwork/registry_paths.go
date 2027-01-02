package taskwork

import (
	"fmt"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/workspace"
	"gopkg.in/yaml.v3"
)

var bindingPaths = []string{
	"tasks.git_common_dir",
	"tasks.worktree.git_common_dir",
	"tasks.worktree.locator",
	"epics.repo_bindings.git_common_dir",
	"epics.repo_bindings.worktree.git_common_dir",
	"epics.repo_bindings.worktree.locator",
	"epic_base_versions.git_common_dir",
	"epic_base_versions.locator",
}

func StoreBindingPaths(root string, registry *yaml.Node) error {
	return mapBindingPaths(registry, func(value string) (string, error) {
		if !workspace.ValidStoredPath(value) {
			return "", fmt.Errorf("invalid binding path %q", value)
		}
		return workspace.StorePath(root, value), nil
	})
}

func expandBindingPaths(root string, registry *yaml.Node) error {
	return mapBindingPaths(registry, func(value string) (string, error) {
		return workspace.ExpandPath(root, value)
	})
}

func mapBindingPaths(registry *yaml.Node, transform func(string) (string, error)) error {
	for _, path := range bindingPaths {
		if err := mapRegistryField(registry, strings.Split(path, "."), transform); err != nil {
			return err
		}
	}
	return nil
}

func mapRegistryField(node *yaml.Node, path []string, transform func(string) (string, error)) error {
	switch {
	case node == nil:
		return nil
	case node.Kind == yaml.SequenceNode:
		for _, child := range node.Content {
			if err := mapRegistryField(child, path, transform); err != nil {
				return err
			}
		}
	case len(path) != 0:
		return mapRegistryField(registryNodeField(node, path[0]), path[1:], transform)
	case node.Kind == yaml.ScalarNode && node.Tag == "!!str":
		value, err := transform(node.Value)
		if err != nil {
			return err
		}
		node.Value = value
	}
	return nil
}
