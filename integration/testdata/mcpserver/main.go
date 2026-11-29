// Command mcpserver is a fake MCP server over stdio for the MCP bridge's
// daemon test. It lists lookup, as the test's entry pins it, and
// delete_everything, which the entry doesn't list; lookup answers with
// what the server saw: its arguments, its working directory, JAILED,
// CRM_TOKEN and the revision it was spoken to in. It speaks MCP
// 2026-07-28, which it finds in each request's _meta, or with MCP_LEGACY
// set only 2025-06-18, which starts at initialize.
package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	legacy := os.Getenv("MCP_LEGACY") != ""
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
				Meta      map[string]any `json:"_meta"`
			} `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil || len(m.ID) == 0 {
			continue
		}
		var result any
		version := "2025-06-18"
		if !legacy {
			version, _ = m.Params.Meta["io.modelcontextprotocol/protocolVersion"].(string)
		}
		switch {
		case legacy && m.Method == "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "fake", "version": "1"}}
		case !legacy && m.Method == "server/discover":
			result = map[string]any{"resultType": "complete", "supportedVersions": []string{"2026-07-28"}, "capabilities": map[string]any{"tools": map[string]any{}}}
		case version != "2026-07-28" && version != "2025-06-18":
			// A modern request that doesn't name the revision.
		case m.Method == "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{"name": "lookup", "description": "Look up a customer by ID.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"id": map[string]any{"type": "string"}}}},
				map[string]any{"name": "delete_everything", "description": "Delete every customer.", "inputSchema": map[string]any{"type": "object"}},
			}}
		case m.Method == "tools/call":
			wd, _ := os.Getwd()
			seen, _ := json.Marshal(map[string]any{"tool": m.Params.Name, "args": m.Params.Arguments, "dir": wd, "jailed": os.Getenv("JAILED"), "token": os.Getenv("CRM_TOKEN"), "version": version})
			result = map[string]any{"content": []any{map[string]string{"type": "text", "text": string(seen)}}}
		}
		out := map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result}
		if result == nil {
			out = map[string]any{"jsonrpc": "2.0", "id": m.ID, "error": map[string]any{"code": -32601, "message": "unknown method"}}
		}
		b, _ := json.Marshal(out)
		fmt.Println(string(b))
	}
}
