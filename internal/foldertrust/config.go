package foldertrust

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

// A nil update means the entry is already present.
func claudeUpdate(data []byte, path string) ([]byte, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("configuration is not valid UTF-8")
	}
	root, err := jsonObject(data)
	if err != nil {
		return nil, err
	}
	projects, err := jsonObject(root["projects"])
	if err != nil {
		return nil, fmt.Errorf("projects: %w", err)
	}
	entry, err := jsonObject(projects[path])
	if err != nil {
		return nil, fmt.Errorf("project entry: %w", err)
	}
	const accepted = "hasTrustDialogAccepted"
	if bytes.Equal(entry[accepted], []byte("true")) {
		return nil, nil
	}
	entry[accepted] = json.RawMessage("true")
	projects[path], err = encodeObject(entry)
	if err != nil {
		return nil, err
	}
	root["projects"], err = encodeObject(projects)
	if err != nil {
		return nil, err
	}
	return encodeObject(root)
}

func jsonObject(data []byte) (map[string]json.RawMessage, error) {
	obj := make(map[string]json.RawMessage)
	if data == nil {
		return obj, nil
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, err
	}
	if obj == nil {
		return nil, errors.New("expected a JSON object")
	}
	return obj, nil
}

func encodeObject(obj map[string]json.RawMessage) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(obj)
	return buf.Bytes(), err
}

func codexUpdate(data []byte, path string) ([]byte, error) {
	original := make(map[string]any)
	if err := toml.Unmarshal(data, &original); err != nil {
		return nil, err
	}
	projects, ok := original["projects"].(map[string]any)
	if !ok {
		if _, exists := original["projects"]; exists {
			return nil, errors.New("projects is not a table")
		}
		projects = map[string]any{}
		original["projects"] = projects
	}
	if existing, exists := projects[path]; exists {
		if table, ok := existing.(map[string]any); ok && table["trust_level"] == "trusted" {
			return nil, nil
		}
		return nil, errors.New("existing project entry has no trusted setting")
	}
	// JSON basic-string escapes for filesystem paths are also TOML escapes.
	quoted, err := json.Marshal(path)
	if err != nil {
		return nil, err
	}
	// TOML also requires escaping DEL, which is printable in JSON.
	quoted = bytes.ReplaceAll(quoted, []byte{0x7f}, []byte(`\u007f`))
	next := bytes.Clone(data)
	if len(next) > 0 && next[len(next)-1] != '\n' {
		next = append(next, '\n')
	}
	next = fmt.Appendf(next, "[projects.%s]\ntrust_level = \"trusted\"\n", quoted)
	var parsed map[string]any
	if err := toml.Unmarshal(next, &parsed); err != nil {
		return nil, err
	}
	projects[path] = map[string]any{"trust_level": "trusted"}
	// Compare canonical encodings in memory. This also compares NaN values.
	expected, err := toml.Marshal(original)
	if err != nil {
		return nil, err
	}
	actual, err := toml.Marshal(parsed)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(expected, actual) {
		return nil, errors.New("addition did not preserve the configuration")
	}
	return next, nil
}
