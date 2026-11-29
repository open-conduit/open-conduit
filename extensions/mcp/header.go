package mcp

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// headerAnnotation is the input schema keyword that marks an argument to
// be sent as an Mcp-Param header too, over HTTP in ModernVersion.
const headerAnnotation = "x-mcp-header"

// headerError is a tool whose input schema marks an argument as a header
// in a way ModernVersion doesn't allow. A client over HTTP must not call
// such a tool.
type headerError struct{ reason string }

func (e *headerError) Error() string { return "the tool's input schema " + e.reason }

// paramHeader is one argument a schema marks: the path of property names
// to it, and the header's name.
type paramHeader struct {
	path []string
	name string
}

// paramHeaders are the Mcp-Param headers of a call: for each argument the
// schema marks with x-mcp-header and the call gives a value (not null),
// the value as a header. A schema whose marks break ModernVersion's rules
// is refused.
func paramHeaders(schema, args json.RawMessage) (http.Header, error) {
	marks, err := headerMarks(schema)
	if err != nil || len(marks) == 0 {
		return nil, err
	}
	d := json.NewDecoder(bytes.NewReader(args))
	d.UseNumber()
	var root any
	if d.Decode(&root) != nil {
		return nil, nil
	}
	h := http.Header{}
	for _, m := range marks {
		v := root
		for _, p := range m.path {
			obj, _ := v.(map[string]any)
			v = obj[p]
		}
		var s string
		switch x := v.(type) {
		case string:
			s = headerText(x)
		case bool:
			s = strconv.FormatBool(x)
		case json.Number:
			s = x.String()
		default:
			// Absent or null, or not a primitive: no header.
			continue
		}
		h.Set("Mcp-Param-"+m.name, s)
	}
	return h, nil
}

// headerMarks finds the arguments a schema marks with x-mcp-header and
// checks each mark: a token name, unique regardless of case, on an
// integer, string or boolean property reached only through properties.
func headerMarks(schema json.RawMessage) ([]paramHeader, error) {
	var root any
	if json.Unmarshal(schema, &root) != nil {
		return nil, nil
	}
	var marks []paramHeader
	var bad error
	seen := map[string]bool{}
	var walk func(node any, path []string, direct bool)
	walk = func(node any, path []string, direct bool) {
		switch n := node.(type) {
		case []any:
			for _, x := range n {
				walk(x, path, false)
			}
		case map[string]any:
			if raw, ok := n[headerAnnotation]; ok && bad == nil {
				name, _ := raw.(string)
				typ, _ := n["type"].(string)
				switch {
				case !direct || len(path) == 0:
					bad = &headerError{"marks a header on a value that isn't reached through properties alone"}
				case !isToken(name):
					bad = &headerError{fmt.Sprintf("names a header %q that isn't an HTTP token", name)}
				case seen[strings.ToLower(name)]:
					bad = &headerError{fmt.Sprintf("names the header %q twice", name)}
				case typ != "string" && typ != "integer" && typ != "boolean":
					bad = &headerError{fmt.Sprintf("marks the header %q on a value that isn't a string, integer or boolean", name)}
				default:
					seen[strings.ToLower(name)] = true
					marks = append(marks, paramHeader{path: append([]string(nil), path...), name: name})
				}
			}
			for k, v := range n {
				switch k {
				case "properties":
					props, _ := v.(map[string]any)
					for name, sub := range props {
						walk(sub, append(path[:len(path):len(path)], name), direct)
					}
				case "enum", "const", "default", "examples", headerAnnotation:
					// Values, not schemas.
				default:
					walk(v, path, false)
				}
			}
		}
	}
	walk(root, nil, true)
	if bad != nil {
		return nil, bad
	}
	return marks, nil
}

// isToken reports whether s is an HTTP field-name token (RFC 9110).
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range []byte(s) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0:
		default:
			return false
		}
	}
	return true
}

// headerText is a value as a header carries it: as it is when it is plain
// printable ASCII without leading or trailing whitespace, and otherwise,
// or when it looks like the sentinel itself, as =?base64?…?=.
func headerText(s string) string {
	plain := s == strings.TrimSpace(s) && !(strings.HasPrefix(strings.ToLower(s), "=?base64?") && strings.HasSuffix(s, "?="))
	for i := 0; plain && i < len(s); i++ {
		plain = s[i] >= 0x20 && s[i] < 0x7f
	}
	if plain {
		return s
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(s)) + "?="
}
