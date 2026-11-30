package artifactstore_test

import (
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/open-conduit/open-conduit/protocol/artifactstore"
)

// The TypeScript SDK's artifact provider messages (the ArtifactStore*
// schemas in sdk/typescript/src/wire.ts) are written by hand, as the
// extension protocol's are (protocol.TestTypeScriptWireMatchesGo). Each
// names the type here it encodes, and every field must be one of its JSON
// fields: one the SDK requires must not be omitempty, and in a message the
// SDK decodes, one Go can send as null must be nullable.
var typescriptStore = map[string]any{
	"ArtifactStoreInitializeParams": artifactstore.InitializeParams{},
	"ArtifactStoreInitializeResult": artifactstore.InitializeResult{},
	"ArtifactStoreRef":              artifactstore.Ref{},
	"ArtifactStoreCreateParams":     artifactstore.CreateParams{},
	"ArtifactStoreHandle":           artifactstore.Handle{},
	"ArtifactStoreChunkParams":      artifactstore.ChunkParams{},
	"ArtifactStoreReadResult":       artifactstore.ReadResult{},
	"ArtifactStoreClaimParams":      artifactstore.ClaimParams{},
	"ArtifactStoreCheckOwnerParams": artifactstore.CheckOwnerParams{},
	"ArtifactStoreListParams":       artifactstore.ListParams{},
	"ArtifactStoreListItem":         artifactstore.ListItem{},
	"ArtifactStoreListResult":       artifactstore.ListResult{},
}

// What the host sends a provider, which the SDK decodes.
var typescriptStoreInbound = map[string]bool{
	"ArtifactStoreInitializeParams": true, "ArtifactStoreRef": true, "ArtifactStoreCreateParams": true,
	"ArtifactStoreHandle": true, "ArtifactStoreChunkParams": true, "ArtifactStoreClaimParams": true,
	"ArtifactStoreCheckOwnerParams": true, "ArtifactStoreListParams": true,
}

var (
	tsMessage = regexp.MustCompile(`(?m)^export const (ArtifactStore\w+) = t\.object\(\n  \{\n((?:.*\n)*?)  \},\n  open,\n\);`)
	tsField   = regexp.MustCompile(`(?m)^    (\w+): (.*)$`)
)

func TestTypeScriptWireMatchesGo(t *testing.T) {
	src, err := os.ReadFile("../../sdk/typescript/src/wire.ts")
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, m := range tsMessage.FindAllStringSubmatch(string(src), -1) {
		name, body := m[1], m[2]
		seen[name] = true
		goValue, ok := typescriptStore[name]
		if !ok {
			t.Errorf("wire.ts message %s names no Go type: add it to typescriptStore", name)
			continue
		}
		fields := jsonFields(reflect.TypeOf(goValue))
		for _, f := range tsField.FindAllStringSubmatch(body, -1) {
			field, schema := f[1], f[2]
			optional := strings.HasPrefix(schema, "t.optional(")
			inner := strings.TrimPrefix(schema, "t.optional(")
			nullable := strings.HasPrefix(inner, "t.nullable(") || strings.HasPrefix(inner, "t.any(")
			g, ok := fields[field]
			switch {
			case !ok:
				t.Errorf("wire.ts %s.%s: %T has no JSON field %q", name, field, goValue, field)
			case !optional && g.omitempty:
				t.Errorf("wire.ts %s.%s is required, but %T omits it when empty: make it t.optional", name, field, goValue)
			case typescriptStoreInbound[name] && !optional && g.nilable && !nullable:
				t.Errorf("wire.ts %s.%s: %T can send it as null: make it t.nullable", name, field, goValue)
			}
		}
	}
	var missing []string
	for name := range typescriptStore {
		if !seen[name] {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("typescriptStore names messages wire.ts no longer has: %v", missing)
	}
}

type jsonField struct{ omitempty, nilable bool }

func jsonFields(t reflect.Type) map[string]jsonField {
	out := map[string]jsonField{}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, opts, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		kind := f.Type.Kind()
		out[name] = jsonField{
			omitempty: strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero"),
			nilable:   kind == reflect.Slice || kind == reflect.Map || kind == reflect.Pointer || kind == reflect.Interface,
		}
	}
	return out
}
