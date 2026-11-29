package mcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// checkSchema checks a value (JSON) against a pinned JSON Schema, so a
// wait's arguments the event can't take are refused before anything is
// subscribed to. It reads type, enum, const, properties, required,
// additionalProperties, items, minItems, maxItems, minLength, maxLength,
// pattern, minimum, maximum, exclusiveMinimum, exclusiveMaximum, allOf,
// anyOf, oneOf and not, and passes every other keyword: the server checks
// the arguments in full and refuses what it can't take.
func checkSchema(schema, value json.RawMessage) error {
	var s any
	if err := json.Unmarshal(schema, &s); err != nil {
		return fmt.Errorf("the schema isn't JSON")
	}
	d := json.NewDecoder(bytes.NewReader(value))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		return fmt.Errorf("the value isn't JSON")
	}
	return check(s, v, "")
}

func at(path string) string {
	if path == "" {
		return "the arguments"
	}
	return path
}

func check(schema, v any, path string) error {
	switch s := schema.(type) {
	case bool:
		if !s {
			return fmt.Errorf("%s: nothing is allowed here", at(path))
		}
		return nil
	case map[string]any:
		return checkObject(s, v, path)
	}
	return nil
}

func checkObject(s map[string]any, v any, path string) error {
	if t, ok := s["type"]; ok && !typeMatches(t, v) {
		return fmt.Errorf("%s must be %s", at(path), typeText(t))
	}
	if e, ok := s["enum"].([]any); ok && !slices.ContainsFunc(e, func(x any) bool { return equalJSON(x, v) }) {
		return fmt.Errorf("%s must be one of the schema's enum values", at(path))
	}
	if c, ok := s["const"]; ok && !equalJSON(c, v) {
		return fmt.Errorf("%s must be the schema's const value", at(path))
	}
	switch x := v.(type) {
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		for _, r := range asStrings(s["required"]) {
			if _, ok := x[r]; !ok {
				return fmt.Errorf("%s needs %s", at(path), r)
			}
		}
		for k, val := range x {
			sub := path + "/" + k
			if p, ok := props[k]; ok {
				if err := check(p, val, sub); err != nil {
					return err
				}
				continue
			}
			if ap, ok := s["additionalProperties"]; ok {
				if b, isBool := ap.(bool); isBool && !b {
					return fmt.Errorf("%s isn't a property the schema allows", sub)
				}
				if err := check(ap, val, sub); err != nil {
					return err
				}
			}
		}
	case []any:
		if n, ok := number(s["minItems"]); ok && float64(len(x)) < n {
			return fmt.Errorf("%s needs at least %v items", at(path), n)
		}
		if n, ok := number(s["maxItems"]); ok && float64(len(x)) > n {
			return fmt.Errorf("%s takes at most %v items", at(path), n)
		}
		if items, ok := s["items"]; ok {
			for i, val := range x {
				if err := check(items, val, fmt.Sprintf("%s/%d", path, i)); err != nil {
					return err
				}
			}
		}
	case string:
		n := utf8.RuneCountInString(x)
		if m, ok := number(s["minLength"]); ok && float64(n) < m {
			return fmt.Errorf("%s needs at least %v characters", at(path), m)
		}
		if m, ok := number(s["maxLength"]); ok && float64(n) > m {
			return fmt.Errorf("%s takes at most %v characters", at(path), m)
		}
		if p, ok := s["pattern"].(string); ok {
			if re, err := regexp.Compile(p); err == nil && !re.MatchString(x) {
				return fmt.Errorf("%s doesn't match the schema's pattern", at(path))
			}
		}
	case json.Number:
		f, _ := x.Float64()
		if m, ok := number(s["minimum"]); ok && f < m {
			return fmt.Errorf("%s must be at least %v", at(path), m)
		}
		if m, ok := number(s["maximum"]); ok && f > m {
			return fmt.Errorf("%s must be at most %v", at(path), m)
		}
		if m, ok := number(s["exclusiveMinimum"]); ok && f <= m {
			return fmt.Errorf("%s must be more than %v", at(path), m)
		}
		if m, ok := number(s["exclusiveMaximum"]); ok && f >= m {
			return fmt.Errorf("%s must be less than %v", at(path), m)
		}
	}
	if all, ok := s["allOf"].([]any); ok {
		for _, sub := range all {
			if err := check(sub, v, path); err != nil {
				return err
			}
		}
	}
	if anyOf, ok := s["anyOf"].([]any); ok && !slices.ContainsFunc(anyOf, func(sub any) bool { return check(sub, v, path) == nil }) {
		return fmt.Errorf("%s matches none of the schema's anyOf", at(path))
	}
	if oneOf, ok := s["oneOf"].([]any); ok {
		n := 0
		for _, sub := range oneOf {
			if check(sub, v, path) == nil {
				n++
			}
		}
		if n != 1 {
			return fmt.Errorf("%s must match exactly one of the schema's oneOf", at(path))
		}
	}
	if not, ok := s["not"]; ok && check(not, v, path) == nil {
		return fmt.Errorf("%s matches what the schema's not forbids", at(path))
	}
	return nil
}

func typeMatches(t, v any) bool {
	switch x := t.(type) {
	case string:
		return isType(x, v)
	case []any:
		return slices.ContainsFunc(x, func(y any) bool { s, _ := y.(string); return isType(s, v) })
	}
	return true
}

func isType(t string, v any) bool {
	switch t {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := v.(json.Number)
		return ok
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			return false
		}
		f, err := n.Float64()
		return err == nil && f == math.Trunc(f)
	}
	return true
}

func typeText(t any) string {
	switch x := t.(type) {
	case string:
		return "of type " + x
	case []any:
		var names []string
		for _, y := range x {
			if s, ok := y.(string); ok {
				names = append(names, s)
			}
		}
		return "of type " + strings.Join(names, " or ")
	}
	return "of the schema's type"
}

func asStrings(v any) []string {
	xs, _ := v.([]any)
	var out []string
	for _, x := range xs {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func number(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
}

// equalJSON compares a schema's value (decoded with float64 numbers) with
// an argument's (decoded with json.Number).
func equalJSON(a, b any) bool {
	ra, _ := json.Marshal(a)
	rb, _ := json.Marshal(b)
	return sameJSON(ra, rb)
}
