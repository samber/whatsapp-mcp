package tools

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/google/jsonschema-go/jsonschema"
)

// property returns the schema of the named input property. A missing one is a
// programming error (a renamed struct field), so it panics at registration,
// where every registry test sees it.
func property(s *jsonschema.Schema, name string) *jsonschema.Schema {
	p, ok := s.Properties[name]
	if !ok {
		panic(fmt.Sprintf("tools: input schema has no property %q", name))
	}

	return p
}

// boundInt limits the integer property name to [lo, hi] and documents def as
// its default. Struct tags cannot express numeric bounds.
func boundInt(s *jsonschema.Schema, name string, lo, hi, def int) {
	p := property(s, name)
	minimum, maximum := float64(lo), float64(hi)
	p.Minimum, p.Maximum = &minimum, &maximum
	p.Default = json.RawMessage(strconv.Itoa(def))
}

// boundString limits the string property name to [minLen, maxLen] runes.
func boundString(s *jsonschema.Schema, name string, minLen, maxLen int) {
	p := property(s, name)
	p.MinLength, p.MaxLength = &minLen, &maxLen
}

// enumString limits the string property name to values and documents def as
// its default.
func enumString(s *jsonschema.Schema, name, def string, values ...string) {
	p := property(s, name)

	p.Enum = make([]any, len(values))
	for i, v := range values {
		p.Enum[i] = v
	}

	p.Default = json.RawMessage(strconv.Quote(def))
}

// boundArray makes the property schema s an array of minItems to maxItems
// entries. A Go slice infers as array-or-null, and null is never a valid list
// of items.
func boundArray(s *jsonschema.Schema, minItems, maxItems int) {
	s.Type, s.Types = "array", nil
	s.MinItems, s.MaxItems = &minItems, &maxItems
}
