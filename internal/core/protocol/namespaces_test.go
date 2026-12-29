package protocol

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
	"work2api/internal/jsonutil"
)

func TestNamespaceSharedInstructionsFollowSelectedTools(t *testing.T) {
	long := strings.Repeat("wide", 600)
	guidance := strings.Repeat("Keep both fields. ", 200)
	tool := func(name string) any {
		return map[string]any{"name": name, "type": "function", "description": "specific " + name}
	}
	group := map[string]any{"type": "namespace", "name": long, "description": guidance, "tools": []any{tool("first"), map[string]any{"type": "namespace", "name": "sub", "tools": []any{tool("read"), tool("last")}}}}
	for _, choice := range []map[string]any{nil, {"type": "namespace", "name": long + "::sub"}, {"type": "function", "namespace": long + "__sub", "name": "last"}} {
		body := map[string]any{"tools": []any{group}, "input": []any{map[string]any{"type": "function_call", "name": long + "::sub::last"}}}
		if choice != nil {
			body["tool_choice"] = choice
		}
		out, _, mapping, err := PrepareClientTools(body)
		if err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("ns_%x", sha256.Sum256([]byte(long+"__sub\x00last")))[:35]
		if jsonutil.SliceAt(out, "input")[0].(map[string]any)["name"] != want {
			t.Fatal("alias changed")
		}
		count := 0
		for _, item := range jsonutil.SliceAt(out, "tools") {
			m := item.(map[string]any)
			flat := m["name"].(string)
			desc := m["description"].(string)
			if !strings.Contains(desc, "specific "+mapping[flat].Name) {
				t.Fatal("lost tool description")
			}
			if strings.Contains(desc, guidance) {
				count++
				if choice["type"] == "function" && flat != want {
					t.Fatal("forced tool lost guidance")
				}
			}
		}
		if count != 1 {
			t.Fatal("shared instructions", count)
		}
	}
}
