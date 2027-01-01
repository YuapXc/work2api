package protocol

import (
	"bytes"
	"encoding/json"
	"testing"
	"work2api/internal/jsonutil"
)

func TestResponseNestedToolsAndSelection(t *testing.T) {
	for _, tc := range []struct {
		choice, mode string
		count        int
	}{
		{`{"type":"function","function":{"name":"lookup"}}`, "lookup", 2},
		{`{"type":"function","name":"lookup","function":{"name":"other"}}`, "lookup", 2},
		{`{"type":"allowed_tools","mode":"required","tools":[{"type":"function","function":{"name":"lookup"}}]}`, "required", 1},
		{`{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"lookup"}]}`, "auto", 1},
	} {
		var input map[string]any
		if err := json.Unmarshal([]byte(`{"input":"hi","tools":[{"type":"function","function":{"name":"lookup","description":"read","parameters":{"type":"object","properties":{"q":{"type":"string"}}},"strict":true}},{"type":"function","name":"other","function":{"name":"wrong"}}],"tool_choice":`+tc.choice+"}"), &input); err != nil {
			t.Fatal(err)
		}
		before, _ := json.Marshal(input)
		prepared, _, _, err := PrepareClientTools(input)
		if err != nil {
			t.Fatal(err)
		}
		for _, v := range []map[string]any{input, prepared} {
			out, err := ConvertRequest(Responses, Chat, v)
			if err != nil {
				t.Fatal(err)
			}
			tools := jsonutil.SliceAt(out, "tools")
			if len(tools) != tc.count {
				t.Fatal(out)
			}
			fn := jsonutil.MapAt(tools[0].(map[string]any), "function")
			if fn["name"] != "lookup" || fn["strict"] != true || fn["description"] != "read" || jsonutil.StringAt(fn, "parameters", "properties", "q", "type") != "string" {
				t.Fatal(fn)
			}
			if len(tools) > 1 && jsonutil.StringAt(tools[1].(map[string]any), "function", "name") != "other" {
				t.Fatal(tools)
			}
			if tc.mode == "lookup" && jsonutil.StringAt(out, "tool_choice", "function", "name") != "lookup" || tc.mode != "lookup" && out["tool_choice"] != tc.mode {
				t.Fatal(out)
			}
		}
		after, _ := json.Marshal(input)
		if !bytes.Equal(before, after) {
			t.Fatal("input mutated")
		}
	}
}

func TestResponseAllowedToolsCannotExpand(t *testing.T) {
	for _, choice := range []string{
		`{"mode":"auto","tools":[]}`, `{"mode":"auto","tools":[{"type":"function","name":"absent"}]}`,
		`{"mode":"auto","tools":[{"type":"custom","name":"lookup"}]}`,
		`{"mode":"auto","tools":[{"type":"function","name":"lookup","namespace":"other"}]}`,
		`{"mode":"unexpected","tools":[{"type":"function","name":"lookup"}]}`,
	} {
		var selection map[string]any
		if err := json.Unmarshal([]byte(choice), &selection); err != nil {
			t.Fatal(err)
		}
		selection["type"] = "allowed_tools"
		body := map[string]any{"input": "hi", "tools": []any{map[string]any{"type": "function", "name": "lookup"}}, "tool_choice": selection}
		if _, _, _, err := PrepareClientTools(body); err == nil {
			t.Fatal("accepted", choice)
		}
	}
}

func TestResponsesNestedToolAutoAndMessages(t *testing.T) {
	for _, mode := range []string{"auto", "required"} {
		tool := map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object"}}}
		body := map[string]any{"input": "hi", "tools": []any{tool}, "tool_choice": mode}
		for _, to := range []Protocol{Chat, Anthropic} {
			out, err := ConvertRequest(Responses, to, body)
			if err != nil {
				t.Fatal(err)
			}
			decl := jsonutil.SliceAt(out, "tools")[0].(map[string]any)
			if to == Chat {
				decl = jsonutil.MapAt(decl, "function")
			}
			if decl["name"] != "lookup" {
				t.Fatal(out)
			}
			if to == Anthropic && mode == "required" && jsonutil.StringAt(out, "tool_choice", "type") != "any" {
				t.Fatal(out)
			}
		}
	}
}

func TestChatAllowedToolsBeforeTranslation(t *testing.T) {
	for _, mode := range []string{"required", "auto"} {
		var req map[string]any
		json.Unmarshal([]byte(`{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object"}}},{"type":"function","function":{"name":"other"}}],"tool_choice":{"type":"allowed_tools","allowed_tools":{"mode":"`+mode+`","tools":[{"type":"function","function":{"name":"lookup"}}]}}}`), &req)
		for _, target := range []Protocol{Responses, Anthropic} {
			out, err := ConvertRequest(Chat, target, req)
			if err != nil {
				t.Fatal(err)
			}
			tools := jsonutil.SliceAt(out, "tools")
			if len(tools) != 1 || jsonutil.StringAt(tools[0].(map[string]any), "name") != "lookup" {
				t.Fatal(out)
			}
			if target == Responses && out["tool_choice"] != mode || target == Anthropic && mode == "required" && jsonutil.StringAt(out, "tool_choice", "type") != "any" {
				t.Fatal(out)
			}
		}
		if len(jsonutil.SliceAt(req, "tools")) != 2 {
			t.Fatal("mutated original tools")
		}
	}
}
func TestToolSelectionRejectsMissingOrDuplicate(t *testing.T) {
	for _, from := range []Protocol{Chat, Responses, Anthropic} {
		fn := map[string]any{"type": "function", "name": "a"}
		if from == Chat {
			fn = map[string]any{"type": "function", "function": map[string]any{"name": "a"}}
		}
		choice := fn
		if from == Anthropic {
			choice = map[string]any{"type": "tool", "name": "a"}
		}
		for _, tools := range [][]any{nil, {fn, fn}} {
			if _, err := PrepareToolSelection(map[string]any{"tools": tools, "tool_choice": choice}, from); err == nil {
				t.Fatal(from, tools)
			}
		}
	}
}
