package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/devdimensionlab/plybuild/internal/taskwork"
	"github.com/devdimensionlab/plybuild/internal/workspace"
	"gopkg.in/yaml.v3"
)

func field(node *yaml.Node, name string) *yaml.Node {
	if node != nil && node.Kind == yaml.MappingNode {
		for i := 0; i < len(node.Content); i += 2 {
			if node.Content[i].Value == name {
				return node.Content[i+1]
			}
		}
	}
	return nil
}

func registryFiles(work workspace.ProjectWork) ([]string, error) {
	files := []string{work.Registry()}
	archive, err := entries(work.Archive())
	if err != nil {
		return nil, err
	}
	for _, f := range archive {
		if filepath.Ext(f.Name()) == ".yaml" {
			files = append(files, filepath.Join(work.Archive(), f.Name()))
		}
	}
	return files, nil
}

func registryIDs(path string, node *yaml.Node) []string {
	var ids []string
	var visit func(string, *yaml.Node)
	visit = func(prefix string, n *yaml.Node) {
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i < len(n.Content); i += 2 {
				key, v := n.Content[i].Value, n.Content[i+1]
				name := prefix + "." + key
				if (key == "id" || strings.HasSuffix(key, "_id")) && v.Tag == "!!str" {
					ids = append(ids, "registry "+name+" "+v.Value)
				}
				visit(name, v)
			}
		case yaml.SequenceNode:
			for i, v := range n.Content {
				visit(fmt.Sprintf("%s[%d]", prefix, i), v)
			}
		}
	}
	visit(path, node)
	return ids
}

func (m *migration) registries(work workspace.ProjectWork) error {
	files, err := registryFiles(work)
	if err != nil {
		return err
	}
	for _, path := range files {
		if _, err := os.Lstat(path); os.IsNotExist(err) && path == work.Registry() {
			continue
		}
		m.inspect("registry", path, func() error { return m.registry(work, path) })
	}
	return nil
}

func (m *migration) registry(work workspace.ProjectWork, path string) error {
	c, err := load(path)
	if err != nil {
		return err
	}
	var env struct {
		Format   int       `yaml:"format_version"`
		Registry yaml.Node `yaml:"registry"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(c.Before))
	dec.KnownFields(true)
	if err := dec.Decode(&env); err != nil {
		return err
	}
	if env.Format != 11 || dec.Decode(new(any)) != io.EOF {
		return fmt.Errorf("expected format 11: %s", path)
	}
	reg := &env.Registry
	m.ids = append(m.ids, registryIDs(string(work.Project)+"/"+workspace.StorePath(work.Dir, path), reg)...)
	results := map[string]bool{}
	store := new(taskwork.TaskContentStorage)
	for _, collection := range []string{"integration_results", "integration_intents"} {
		list := field(reg, collection)
		if list == nil || list.Kind != yaml.SequenceNode {
			return fmt.Errorf("missing %s in %s", collection, path)
		}
		for _, ref := range list.Content {
			data, err := store.Read(work, taskwork.IntegrationEvidenceSourceKind, ref.Value)
			if err != nil {
				return err
			}
			var record struct {
				ID     string `yaml:"id"`
				Intent string `yaml:"intent_id"`
				State  string `yaml:"state"`
			}
			if err := yaml.Unmarshal(data, &record); err != nil {
				return err
			}
			if collection == "integration_results" {
				results[record.Intent] = true
			} else if record.State == "prepared" && !results[record.ID] {
				m.blockers = append(m.blockers, "prepared integration "+record.ID+" in "+path)
			}
		}
	}
	tasks := field(reg, "tasks")
	if tasks == nil || tasks.Kind != yaml.SequenceNode {
		return fmt.Errorf("invalid tasks in %s", path)
	}
	for _, node := range tasks.Content {
		var task taskwork.TaskRecord
		if err := node.Decode(&task); err != nil {
			return err
		}
		m.changedTaskState[string(task.ID)] = workspace.PathWithin(m.root, task.GitCommonDir) || task.Worktree != nil && workspace.PathWithin(m.root, task.Worktree.Locator)
		w := field(node, "worktree")
		if field(w, "native_receipt_version") != nil {
			if field(w, "intent_root") != nil {
				return fmt.Errorf("unexpected receipt basis in %s", path)
			}
			w.Content = append([]*yaml.Node{{Kind: yaml.ScalarNode, Tag: "!!str", Value: "intent_root"}, {Kind: yaml.ScalarNode, Tag: "!!str", Value: m.root}}, w.Content...)
		}
	}
	if err := taskwork.StoreBindingPaths(m.root, reg); err != nil {
		return err
	}
	env.Format = taskwork.RegistryFormat
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	if err := enc.Encode(env); err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	c.After = out.Bytes()
	if err := taskwork.ValidateStoredRegistry(work, c.After); err != nil {
		m.blockers = append(m.blockers, fmt.Sprintf("candidate cannot read converted registry %s: %v", path, err))
	}
	m.files = append(m.files, c)
	return nil
}

func storedRegistryIDs(work workspace.ProjectWork) ([]string, error) {
	files, err := registryFiles(work)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, path := range files {
		c, err := load(path)
		if os.IsNotExist(err) && path == work.Registry() {
			continue
		}
		if err != nil {
			return nil, err
		}
		var env struct {
			Registry yaml.Node `yaml:"registry"`
		}
		if err := yaml.Unmarshal(c.Before, &env); err != nil {
			return nil, err
		}
		ids = append(ids, registryIDs(string(work.Project)+"/"+workspace.StorePath(work.Dir, path), &env.Registry)...)
	}
	return ids, nil
}
