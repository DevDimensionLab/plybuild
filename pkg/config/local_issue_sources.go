package config

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

type IssueSourceConfig struct {
	Name    string   `yaml:"name"`
	Command []string `yaml:"command"`
}

var issueSourceName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,39}$`)

// ReadIssueSources checks the issue source fields without coercing YAML scalars
// into strings or changing the decoding rules of existing profile settings.
func (localCfgDir LocalConfigDir) ReadIssueSources() ([]IssueSourceConfig, error) {
	data, err := localCfgDir.read()
	if err != nil {
		return nil, err
	}
	var profile struct {
		IssueSources yaml.Node `yaml:"issue_sources"`
	}
	if err := yaml.Unmarshal(data, &profile); err != nil {
		return nil, err
	}
	list := resolveIssueSourceNode(&profile.IssueSources)
	if list.Kind == 0 {
		return nil, nil
	}
	if list.Kind != yaml.SequenceNode {
		return nil, errors.New("issue_sources must be a list")
	}
	sources := make([]IssueSourceConfig, 0, len(list.Content))
	seen := make(map[string]bool, len(list.Content))
	for index, item := range list.Content {
		source, err := parseIssueSourceConfig(resolveIssueSourceNode(item))
		if err != nil {
			return nil, fmt.Errorf("issue_sources entry %d: %w", index+1, err)
		}
		if seen[source.Name] {
			return nil, fmt.Errorf("issue_sources entry %d has a duplicate name", index+1)
		}
		seen[source.Name] = true
		sources = append(sources, source)
	}
	return sources, nil
}

func parseIssueSourceConfig(item *yaml.Node) (IssueSourceConfig, error) {
	var fields struct{ Name, Command yaml.Node }
	if item.Kind != yaml.MappingNode || item.Decode(&fields) != nil {
		return IssueSourceConfig{}, errors.New("expected a source mapping")
	}
	name := resolveIssueSourceNode(&fields.Name)
	if name.ShortTag() != "!!str" || !issueSourceName.MatchString(name.Value) {
		return IssueSourceConfig{}, errors.New("invalid source name")
	}
	command := resolveIssueSourceNode(&fields.Command)
	if command.Kind != yaml.SequenceNode || len(command.Content) == 0 {
		return IssueSourceConfig{}, errors.New("command must be a nonempty list")
	}
	source := IssueSourceConfig{Name: name.Value, Command: make([]string, 0, len(command.Content))}
	for _, entry := range command.Content {
		arg := resolveIssueSourceNode(entry)
		if arg.ShortTag() != "!!str" || strings.ContainsRune(arg.Value, 0) {
			return IssueSourceConfig{}, errors.New("command arguments must be strings without NUL")
		}
		source.Command = append(source.Command, arg.Value)
	}
	executable := source.Command[0]
	if executable == "" || (!filepath.IsAbs(executable) && filepath.Base(executable) != executable) {
		return IssueSourceConfig{}, errors.New("executable must be a name on PATH or an absolute path")
	}
	return source, nil
}

func resolveIssueSourceNode(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}
