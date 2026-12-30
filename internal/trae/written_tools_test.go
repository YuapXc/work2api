package trae

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestV5WrittenDiscovery(t *testing.T) {
	const names = `{"tool_names":["get_time"]}`
	const search = "ToolSearch(" + names + ")"
	const execute = `DeferExecuteTool({"toolName":"get_time","params":{"zone":"a) {b"}})`
	cases := []string{
		"<tool_call>\n" + `{"name":"ToolSearch","arguments":` + names + "}\n</tool_call>",
		`<tool_call name="ToolSearch">` + names + "</tool_call>",
		"<function_calls>\n<invoke name=\"ToolSearch\">\n<parameter name=\"tool_names\">[\"get_time\"]</parameter>\n</invoke>\n</function_calls>",
		`<｜DSML｜tool_calls><｜DSML｜invoke name="ToolSearch"><｜DSML｜parameter name="tool_names" string="false">["get_time"]</｜DSML｜parameter></｜DSML｜invoke></｜DSML｜tool_calls>`,
		search, "1. " + search + "\n", "ToolSearch({\n\"tool_names\": [\"get_time\"]\n})",
		`{"tool_calls":[{"name":"ToolSearch","arguments":` + names + "}]}",
	}
	run := func(t *testing.T, first, finish string, want int32, tool string, stream bool) {
		var n atomic.Int32
		r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
			round := n.Add(1)
			io.WriteString(w, "event: context_config\ndata: {\"context_id\":\"ctx\"}\n\n")
			msg := first
			if round > 1 && want != 3 {
				msg = execute
			}
			if msg == "nested" {
				raw, _ := json.Marshal(map[string]any{"tool_name": "DeferExecuteTool", "tool_call_id": "t", "arguments_delta": `{"toolName":"ToolSearch","params":` + names + "}"})
				fmt.Fprintf(w, "event: tool_call_delta\ndata: %s\n\n", raw)
			} else {
				for _, ch := range msg {
					raw, _ := json.Marshal(map[string]string{"delta": string(ch)})
					fmt.Fprintf(w, "event: output_text_delta\ndata: %s\n\n", raw)
				}
			}
			fmt.Fprintf(w, "event: request_completion\ndata: {\"status\":\"completed\",\"finish_reason\":%q}\n\n", finish)
		})
		req := taskInput("m", stream)
		tools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "get_time", "description": "the get_time tool"}}}
		if tool == "ToolSearch" {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": tool, "parameters": map[string]any{"properties": map[string]any{"query": map[string]any{"type": "string"}}}}})
		}
		req.Payload["tools"] = tools
		_, err := r.Serve(t.Context(), req)
		out := req.Writer.(*httptest.ResponseRecorder).Body.String()
		if (err != nil) != (want == 3) || n.Load() != want || strings.Contains(out, "tool_names") || strings.Contains(out, "DeferExecuteTool") || tool != "" && strings.Count(out, `"name":"`+tool+`"`) != 1 {
			t.Fatalf("requests=%d err=%v body=%.800s", n.Load(), err, out)
		}
		if (want == 2 || strings.Contains(first, "zone")) && !strings.Contains(out, "a) {b") {
			t.Fatal(out)
		}
	}
	for i, form := range cases {
		for _, end := range []string{"stop", "tool_calls"} {
			t.Run(fmt.Sprintf("%d/%s", i, end), func(t *testing.T) { run(t, form, end, 2, "get_time", end == "stop") })
		}
	}
	t.Run("joint", func(t *testing.T) { run(t, "1. "+search+"\n2. "+execute, "stop", 1, "get_time", false) })
	t.Run("declared", func(t *testing.T) {
		run(t, `<tool_call>{"name":"get_time","arguments":{}}</tool_call>`, "tool_calls", 1, "get_time", false)
	})
	t.Run("clients own", func(t *testing.T) {
		run(t, `<tool_call>{"name":"ToolSearch","arguments":{"query":"time"}}</tool_call>`, "stop", 1, "ToolSearch", false)
	})
	t.Run("nested", func(t *testing.T) { run(t, "nested", "tool_calls", 2, "get_time", false) })
	t.Run("budget", func(t *testing.T) { run(t, search, "stop", 3, "", false) })
}

func TestWrittenPreservesProse(t *testing.T) {
	tools := taskTools{{"name": "get_time"}}
	for _, s := range []string{
		"Trae calls ToolSearch({}) first.\n```\nToolSearch({})\n```\n1. Done\n2. 12",
		"~~~json\n{\"tool_calls\":[{\"name\":\"ToolSearch\",\"arguments\":{}}]}\n~~~",
		"ToolSearch(bad)\n  <tool_call>not json</tool_call>\nToolSearch({}) is an example",
		"Hello\n<tool_call name=\"missing\">{}</tool_call>\n<tool_call",
	} {
		var p writtenTools
		var out strings.Builder
		for _, part := range append(strings.Split(s, ""), "") {
			text, calls, err := p.feed(part, part == "", tools)
			if err != nil || len(calls) > 0 {
				t.Fatal(s, calls, err)
			}
			out.WriteString(text)
		}
		if out.String() != s {
			t.Fatal(s, out.String())
		}
	}
	var p writtenTools
	if out, calls, err := p.feed("ToolSearch({})", true, nil); out != "ToolSearch({})" || len(calls) != 0 || err != nil {
		t.Fatal(out, calls, err)
	}
}

func TestV3WrittenCalls(t *testing.T) {
	for _, s := range []string{"ToolSearch({})", "ToolSearch({})\nDeferExecuteTool({\"toolName\":\"lookup\",\"params\":{\"query\":\"hello\"}})"} {
		raw, _ := json.Marshal(map[string]string{"response": s})
		reader := newEvents(strings.NewReader(fmt.Sprintf("event: output\ndata: %s\n\nevent: turn_completion\ndata: {}\n\n", raw)))
		reader.task = &taskStream{tools: taskTools{{"name": "lookup"}}}
		first, err := reader.next()
		if err != nil {
			t.Fatal(err)
		}
		var out strings.Builder
		err = normalizeStream(&out, reader, first, "test", nil)
		if !strings.Contains(s, "lookup") {
			if err != errTraeEmptyReply {
				t.Fatal("empty success", err, out.String())
			}
		} else if err != nil || strings.Count(out.String(), `"name":"lookup"`) != 1 || !strings.Contains(out.String(), "hello") || strings.Contains(out.String(), "ToolSearch") {
			t.Fatal(err, out.String())
		}
	}
}
