package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/open-conduit/open-conduit/client"
	"github.com/open-conduit/open-conduit/extension"
)

// An agent learns what its toolbelt offers from the MCP server's
// instructions and from the guide tool. A client passes on as much of either
// as it likes and tells nobody what it left out, so the instructions stay
// within what the strictest one keeps and name the tool, and the tool
// answers in pages that none of them cut.

const (
	// maxInstructions bounds the server's instructions, in bytes. Claude Code
	// (2.1.358) keeps the first 4,096 characters of them. Codex (0.164.0)
	// keeps them whole, but in its code mode repeats them in the description
	// of each of the server's tools, which the model sees only if it searches
	// for them.
	maxInstructions = 4096
	// maxGuidePage bounds a page of the guide, in bytes. Codex (0.164.0)
	// cuts the middle out of a tool result past about 12,000 characters for a
	// model it has no metadata for, and past 10,000 tokens for one it knows;
	// Claude Code (2.1.358) moves one past 50,000 characters into a file.
	maxGuidePage = 10000
)

const mcpBaseInstructions = "The Open Conduit toolbelt for this execution: read this Work's context, emit events, create child Work, wait for events and declare the outcome."

// guidePointer comes straight after the base sentence, so it is the last
// thing a client that cuts the instructions would lose.
const guidePointer = "Before you start, call the `guide` tool: it says what each operation you are granted does, what input it takes, and when and how to use it."

var guideTool = mcpTool{
	Name:        "guide",
	Description: "Read what this toolbelt offers you: each operation you are granted, what it does and its input, then when and how to use them. Call it before you start. With an `operation`, it gives the full schema of that operation's input instead.",
	InputSchema: map[string]any{"type": "object", "properties": map[string]any{
		"operation": map[string]any{"type": "string", "description": "An operation to read the full input schema of, for example github.issue.comment."},
		"page":      map[string]any{"type": "integer", "minimum": 1, "description": "The page to read, when an answer says it has more; 1 if omitted."},
	}, "additionalProperties": false},
}

// toolbeltGuide is what the execution is granted, as the host tells it, each
// try of asking with guideTimeout and all of them with ctx.
func (t *toolbelt) toolbeltGuide(ctx context.Context) (guide client.ToolbeltGuide, err error) {
	err = t.withRecovery(ctx, func(c *client.Client) (e error) {
		ctx, cancel := context.WithTimeout(ctx, guideTimeout)
		defer cancel()
		guide, e = c.ToolbeltGuide(ctx)
		return e
	})
	return guide, err
}

// mcpInstructions are the server's instructions: the base sentence, then the
// whole guide when it fits in maxInstructions, so that an agent with a small
// grant has it without asking. Otherwise they say to call the guide tool and
// name the operations. When the host doesn't answer they still name the
// tool, which asks it again. The client holds its agent back until it has
// them, so they don't wait for a daemon that is away as that tool does.
func (t *toolbelt) mcpInstructions() string {
	ctx, cancel := context.WithTimeout(context.Background(), guideTimeout)
	defer cancel()
	guide, err := t.toolbeltGuide(ctx)
	if err != nil {
		return mcpBaseInstructions + "\n\n" + guidePointer
	}
	text := guideText(guide)
	if text == "" {
		return mcpBaseInstructions
	}
	if whole := mcpBaseInstructions + "\n\n" + text; len(whole) <= maxInstructions {
		return whole
	}
	short := mcpBaseInstructions + "\n\n" + guidePointer
	return short + operationNames(grantedOperations(guide), maxInstructions-len(short))
}

// operationNames lists the operations by name alone, in at most room bytes,
// saying how many it left out.
func operationNames(ops []client.OperationDoc, room int) string {
	if len(ops) == 0 {
		return ""
	}
	rest := func(n int) string { return fmt.Sprintf(" and %d more, which `guide` lists", n) }
	room -= len(rest(len(ops))) + len(".")
	list := "\n\nThe operations, which you call with the `call` tool: "
	for i, op := range ops {
		name := "`" + op.Name + "`"
		if i > 0 {
			name = ", " + name
		}
		if len(list)+len(name) > room {
			return list + rest(len(ops)-i) + "."
		}
		list += name
	}
	return list + "."
}

// mcpGuide answers the guide tool: a page of the whole guide, or of one
// operation's input schema.
func (t *toolbelt) mcpGuide(arguments json.RawMessage) (string, error) {
	var in struct {
		Operation string `json:"operation,omitempty"`
		Page      int    `json:"page"`
	}
	if len(arguments) > 0 && json.Unmarshal(arguments, &in) != nil {
		return "", errors.New("guide takes an operation (a string) and a page (a whole number), both optional")
	}
	guide, err := t.toolbeltGuide(context.Background())
	if err != nil {
		return "", errors.New(callError(err))
	}
	text := guideText(guide)
	if in.Operation != "" {
		if text, err = operationText(grantedOperations(guide), in.Operation); err != nil {
			return "", err
		}
	}
	if text == "" {
		text = "You are granted no operations beyond this server's own tools."
	}
	pages := guidePages(text, maxGuidePage)
	in.Page = max(in.Page, 1)
	if in.Page > len(pages) {
		return "", fmt.Errorf("there is no page %d: the last is %d", in.Page, len(pages))
	}
	text = pages[in.Page-1]
	if in.Page < len(pages) {
		of := len(pages)
		in.Page++
		next, _ := json.Marshal(in) // strings and numbers always marshal
		text += fmt.Sprintf("\n\n(Page %d of %d. Call `guide` with `%s` for the next.)", in.Page-1, of, next)
	}
	return text, nil
}

// grantedOperations are the operations an agent reaches through `call`, in
// grant order. One whose extension says nothing about it has only a name.
func grantedOperations(guide client.ToolbeltGuide) []client.OperationDoc {
	if guide.Granted == nil {
		return guide.Operations // an older daemon names no grant
	}
	described := map[string]client.OperationDoc{}
	for _, op := range guide.Operations {
		described[op.Name] = op
	}
	var out []client.OperationDoc
	for _, name := range guide.Granted {
		if extension.BuiltinOperation(name) {
			continue // a tool of its own
		}
		op := described[name]
		op.Name = name
		out = append(out, op)
	}
	return out
}

// guideText is the whole guide: the operations, one line each with its
// summary and input fields, an optional one marked with ? (`body`,
// `number`?), then the guidance their extensions and the host give. "" when
// there is nothing to say.
func guideText(guide client.ToolbeltGuide) string {
	var parts []string
	if ops := grantedOperations(guide); len(ops) > 0 {
		var b strings.Builder
		b.WriteString("## Operations\n\nCall these with the `call` tool, giving the `operation` and its `input` object. For the full schema of an input, call `guide` with the `operation`.\n")
		for _, op := range ops {
			fmt.Fprintf(&b, "\n- `%s`", op.Name)
			if op.Summary != "" {
				b.WriteString(": " + op.Summary)
			}
			if fields := inputFields(op.Input); fields != "" {
				b.WriteString(" Input: " + fields + ".")
			}
		}
		parts = append(parts, b.String())
	}
	return strings.Join(append(parts, guide.Guidance...), "\n\n")
}

// operationText is one operation's summary and its input's full schema,
// which gives each field's type and meaning.
func operationText(ops []client.OperationDoc, name string) (string, error) {
	for _, op := range ops {
		if op.Name != name {
			continue
		}
		text := "`" + op.Name + "`"
		if op.Summary != "" {
			text += ": " + op.Summary
		}
		var schema any
		if json.Unmarshal(op.Input, &schema) != nil {
			return text + "\n\nIts extension doesn't say what input it takes.", nil
		}
		// The host's answer escapes <, > and & (`pr:\u003cn\u003e:merged`); an
		// agent reads them as they are.
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		enc.SetIndent("", "  ")
		if err := enc.Encode(schema); err != nil {
			return "", err
		}
		return text + "\n\nThe JSON Schema of its `input`:\n\n```json\n" + b.String() + "```", nil
	}
	return "", fmt.Errorf("you are granted no operation %q to call: `guide` without an operation lists those you are, and a tool of this server's own describes its input itself", name)
}

// inputFields are a JSON Schema object's properties in order, required ones
// first, each optional one marked with ?; "" for none or a schema that
// isn't an object.
func inputFields(schema json.RawMessage) string {
	var s struct {
		Properties map[string]json.RawMessage `json:"properties"`
		Required   []string                   `json:"required"`
	}
	if json.Unmarshal(schema, &s) != nil || len(s.Properties) == 0 {
		return ""
	}
	required := map[string]bool{}
	for _, r := range s.Required {
		required[r] = true
	}
	names := make([]string, 0, len(s.Properties))
	for name := range s.Properties {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		if required[names[i]] != required[names[j]] {
			return required[names[i]]
		}
		return names[i] < names[j]
	})
	for i, name := range names {
		names[i] = "`" + name + "`"
		if !required[name] {
			names[i] += "?"
		}
	}
	return strings.Join(names, ", ")
}

// guidePages splits text into pages of at most limit bytes: between
// paragraphs where that leaves a page at least half full, else between
// lines, else between characters.
func guidePages(text string, limit int) []string {
	var pages []string
	for len(text) > limit {
		cut := strings.LastIndex(text[:limit], "\n\n")
		if cut < limit/2 {
			cut = strings.LastIndex(text[:limit], "\n")
		}
		if cut < limit/2 {
			for cut = limit; !utf8.RuneStart(text[cut]); {
				cut--
			}
		}
		pages = append(pages, text[:cut])
		text = strings.TrimLeft(text[cut:], "\n")
	}
	return append(pages, text)
}
