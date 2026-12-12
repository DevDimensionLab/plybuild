package workspacedef

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
)

// extensions keeps members of the file newer than this reader. Treat the
// members as immutable so copies of definitions can share them.
type extensions struct {
	members *map[string]json.RawMessage
}

func (e *extensions) unknownMembers() *extensions { return e }

type extensible interface {
	unknownMembers() *extensions
}

// Equal compares the editable agent definition, including its handoff.
func (a Agent) Equal(other Agent) bool {
	if !a.Handoff.equal(other.Handoff) {
		return false
	}
	a.Handoff, other.Handoff = nil, nil
	a.extensions, other.extensions = extensions{}, extensions{}
	return reflect.DeepEqual(a, other)
}

func (h *AgentHandoff) equal(other *AgentHandoff) bool {
	if h == nil || other == nil {
		return h == other
	}
	return h.File == other.File && h.Form == other.Form
}

// ReplaceDefinition replaces the editable fields of an existing agent.
func (a *Agent) ReplaceDefinition(next Agent) {
	next.extensions = a.extensions
	if next.Handoff != nil && a.Handoff != nil {
		handoff := *next.Handoff
		handoff.extensions = a.Handoff.extensions
		next.Handoff = &handoff
	}
	*a = next
}

func marshalDefinitions(d *Definitions) ([]byte, error) {
	raw, err := json.Marshal(d)
	if err != nil {
		return nil, err
	}
	if updated, err := transferExtensions(raw, d, true); err != nil {
		return nil, err
	} else if updated != nil {
		raw = updated
	}
	var indented bytes.Buffer
	if err := json.Indent(&indented, raw, "", "  "); err != nil {
		return nil, err
	}
	return indented.Bytes(), nil
}

func transferExtensions(raw json.RawMessage, d *Definitions, writing bool) (json.RawMessage, error) {
	return transferMembers(raw, reflect.ValueOf(d).Elem(), writing)
}

// transferMembers walks the JSON-tagged fields of this package's definitions
// types. On read, ordinary JSON decoding has already validated known values.
// On write, a nil result means the typed JSON needs no changes.
func transferMembers(raw json.RawMessage, v reflect.Value, writing bool) (json.RawMessage, error) {
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			return transferMembers(raw, v.Elem(), writing)
		}
	case reflect.Slice:
		if v.Len() != 0 && v.Type().Elem().Kind() == reflect.Struct {
			return transferArray(raw, v, writing)
		}
	case reflect.Struct:
		if record, ok := v.Addr().Interface().(extensible); ok {
			return transferObject(raw, v, record.unknownMembers(), writing)
		}
	}
	return nil, nil
}

func transferArray(raw json.RawMessage, v reflect.Value, writing bool) (json.RawMessage, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	if len(items) != v.Len() {
		return nil, nil
	}
	changed := false
	for i, item := range items {
		updated, err := transferMembers(item, v.Index(i), writing)
		if err != nil {
			return nil, err
		}
		if updated != nil {
			items[i], changed = updated, true
		}
	}
	if changed {
		return json.Marshal(items)
	}
	return nil, nil
}

func transferObject(raw json.RawMessage, v reflect.Value, extra *extensions, writing bool) (json.RawMessage, error) {
	if !writing {
		return nil, readObjectExtensions(raw, v, extra)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return nil, err
	}
	changed := false
	for key, value := range members {
		field := definitionField(v, key)
		if !field.IsValid() {
			continue
		}
		updated, err := transferMembers(value, field, true)
		if err != nil {
			return nil, err
		}
		if updated != nil {
			members[key], changed = updated, true
		}
	}
	if extra.members != nil {
		for key, value := range *extra.members {
			members[key] = value
		}
		changed = true
	}
	if changed {
		return json.Marshal(members)
	}
	return nil, nil
}

func readObjectExtensions(raw json.RawMessage, v reflect.Value, extra *extensions) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if first, err := decoder.Token(); first != json.Delim('{') {
		return err // A null object has no members.
	}
	var unknown map[string]json.RawMessage
	known := make(map[reflect.Value]json.RawMessage)
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return err
		}
		key := token.(string)
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return err
		}
		if field := definitionField(v, key); field.IsValid() {
			known[field] = value
		} else {
			if unknown == nil {
				unknown = make(map[string]json.RawMessage)
			}
			unknown[key] = value
		}
	}
	if unknown != nil {
		extra.members = &unknown
	}
	for field, value := range known {
		if _, err := transferMembers(value, field, false); err != nil {
			return err
		}
	}
	return nil
}

func definitionField(v reflect.Value, key string) reflect.Value {
	for i := range v.NumField() {
		name, _, _ := strings.Cut(v.Type().Field(i).Tag.Get("json"), ",")
		// Match the case-insensitive fallback used by encoding/json.
		if name != "" && strings.EqualFold(name, key) {
			return v.Field(i)
		}
	}
	return reflect.Value{}
}
