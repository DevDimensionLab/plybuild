package backlog

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"slices"
	"strings"
)

// Type is optional. Stored strings are also readable when they are unknown to this version.
type Type string

// TypeValues lists the types accepted when assigning a new value.
const TypeValues = "feil-drift, feil, layout, ustabil-test, funksjon, ide, prosess, samlesak, uklar"

var validTypes = strings.Split(TypeValues, ", ")

// Validate accepts an omitted type or a supported new value.
func (t Type) Validate() error {
	if t == "" || slices.Contains(validTypes, string(t)) {
		return nil
	}
	return invalidArguments("type must be one of " + TypeValues)
}

func (t *Type) UnmarshalJSON(data []byte) error {
	var value *string
	if err := json.Unmarshal(data, &value); err != nil || value == nil {
		return invalidArguments("type must be a string")
	}
	*t = Type(*value)
	return nil
}

// SetType sets the type or clears it with an empty value.
func (s Store) SetType(id string, itemType Type) (Item, error) {
	if err := s.checkDirectory(); err != nil {
		return Item{}, err
	}
	if !itemID.MatchString(id) {
		return Item{}, invalidArguments("invalid item id")
	}
	if err := itemType.Validate(); err != nil {
		return Item{}, err
	}
	if _, err := os.Stat(s.dir); errors.Is(err, fs.ErrNotExist) {
		return Item{}, notFound(id)
	}
	finishWrite, err := s.lockItemWrite()
	if err != nil {
		return Item{}, err
	}
	defer finishWrite()
	item, err := s.read(id)
	if err != nil || item.Type == itemType {
		return item, err
	}
	item.Type = itemType
	return item, s.write(item)
}
