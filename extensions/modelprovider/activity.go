package modelprovider

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// ActivityMediaType is the rendered activity artifact (the activity view of a
// transcript): the turn as readable lines, so an operator view shows what the
// agent said and did without parsing the transcript itself. The executor owns
// the transcript format, so it renders it; the TUI and `runs log` only display
// artifacts.
const ActivityMediaType = "text/plain; charset=utf-8"

const (
	activityText   = 2000
	activityInput  = 200
	activityResult = 300
)

// clip cuts s to at most n bytes, between characters, and marks the cut.
func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return strings.TrimSpace(s[:n]) + " …"
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// ClaudeKnowsPrice reports whether claude knows what a model costs, from the
// model's entry in its result's modelUsage: its costUSD is otherwise worked out
// at another model's prices. It says so itself (costBasis), but takes a name like
// maker/model that it half knows for an earlier version of the model, so there
// the one it took it for (canonicalModel) has to be the same. A version of claude
// that says neither isn't believed about such a name.
func ClaudeKnowsPrice(model string, use map[string]any) bool {
	basis, _ := use["costBasis"].(string)
	canonical, _ := use["canonicalModel"].(string)
	if basis == "unknown" {
		return false
	}
	// A Bedrock ARN has slashes, and no maker.
	if strings.HasPrefix(model, "arn:") || !strings.Contains(model, "/") {
		return true
	}
	name := strings.ToLower(model[strings.LastIndex(model, "/")+1:])
	name, _, _ = strings.Cut(name, "[")
	name, _, _ = strings.Cut(name, ":")
	name = datedModel.ReplaceAllString(strings.ReplaceAll(name, ".", "-"), "")
	return basis != "" && (name == canonical || name+"-0" == canonical)
}

// datedModel is the date a model's name can end with.
var datedModel = regexp.MustCompile(`-\d{8}$`)

// RenderActivity renders a conversation (extension.ConversationMediaType, which
// Claude Code's stream-json output already is) as the turn's activity: the
// agent's text, each tool call with a short input, each tool result's start, and
// the turn's end. Lines it cannot read are skipped; the transcript artifact
// keeps everything.
func RenderActivity(conversation string) string {
	var b strings.Builder
	for _, line := range strings.Split(conversation, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] != '{' {
			continue
		}
		var m struct {
			Type    string `json:"type"`
			Subtype string `json:"subtype"`
			Model   string `json:"model"`
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
			IsError      bool     `json:"is_error"`
			NumTurns     int      `json:"num_turns"`
			TotalCostUSD *float64 `json:"total_cost_usd"`
			Result       any      `json:"result"`

			ModelUsage map[string]map[string]any `json:"modelUsage"`
		}
		if json.Unmarshal([]byte(line), &m) != nil {
			continue
		}
		switch m.Type {
		case "system":
			if m.Subtype == "init" {
				fmt.Fprintf(&b, "session started%s\n", map[bool]string{true: " (" + m.Model + ")", false: ""}[m.Model != ""])
			}
		case "assistant", "user":
			var parts []struct {
				Type    string          `json:"type"`
				Text    string          `json:"text"`
				Name    string          `json:"name"`
				Input   json.RawMessage `json:"input"`
				Content json.RawMessage `json:"content"`
				IsError bool            `json:"is_error"`
			}
			if json.Unmarshal(m.Message.Content, &parts) != nil {
				var text string
				if json.Unmarshal(m.Message.Content, &text) == nil && text != "" {
					fmt.Fprintf(&b, "%s: %s\n", m.Type, clip(text, activityText))
				}
				continue
			}
			for _, p := range parts {
				switch p.Type {
				case "text":
					if strings.TrimSpace(p.Text) != "" {
						fmt.Fprintf(&b, "%s: %s\n", m.Type, clip(p.Text, activityText))
					}
				case "tool_use":
					fmt.Fprintf(&b, "  tool %s %s\n", p.Name, clip(oneLine(string(p.Input)), activityInput))
				case "tool_result":
					text := ""
					var s string
					var blocks []struct {
						Text string `json:"text"`
					}
					switch {
					case json.Unmarshal(p.Content, &s) == nil:
						text = s
					case json.Unmarshal(p.Content, &blocks) == nil:
						for _, bl := range blocks {
							text += bl.Text + " "
						}
					}
					label := "  result"
					if p.IsError {
						label = "  error"
					}
					fmt.Fprintf(&b, "%s %s\n", label, clip(oneLine(text), activityResult))
				}
			}
		case "result":
			end := "turn ended (" + m.Subtype
			if m.IsError {
				end += ", error"
			}
			if m.NumTurns > 0 {
				end += fmt.Sprintf(", %d model turns", m.NumTurns)
			}
			guess := false
			for model, use := range m.ModelUsage {
				guess = guess || !ClaudeKnowsPrice(model, use)
			}
			if m.TotalCostUSD != nil && !guess {
				end += fmt.Sprintf(", $%.4f at API prices for the session so far", *m.TotalCostUSD)
			}
			end += ")"
			if why, _ := m.Result.(string); m.Subtype != "success" && why != "" {
				end += ": " + clip(oneLine(why), activityResult)
			}
			fmt.Fprintln(&b, end)
		}
	}
	return b.String()
}
