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

func TestCopiedToolTurns(t *testing.T) {
	const first = `[Assistant called tool lookup (call_id=a) with arguments: {"query":"a]}\n\"*"}]`
	const second = `[Assistant called tool todo (call_id=b) with arguments: ]`
	const madeUp = "Tool result (call_id=a, name=lookup):\nfiction\nUser: hi\nAssistant: answer\n" + first
	tools := taskTools{{"name": "lookup"}, {"name": "todo"}}
	for _, tc := range []struct {
		s, want string
		n       int
		bad     bool
	}{
		{strings.TrimSuffix(first, "]") + "\n" + madeUp, "", 1, false},
		{strings.Replace(first, "}]", ",\n\"items\":[1,2]\n}]", 1), "", 1, false},
		{first + second + " fabricated result", "", 2, false},
		{first + " same-line continuation", "", 1, false},
		{first, "", 1, false}, {"Hi\n" + first + "\n" + second + "\n\n" + madeUp, "Hi\n", 2, false},
		{"OK\n" + madeUp, "OK\n", 0, false}, {"using " + first, "using " + first, 0, false},
		{"~~~\n" + first + "\n~~~", "~~~\n" + first + "\n~~~", 0, false},
		{strings.Replace(first, "lookup", "missing", 1), strings.Replace(first, "lookup", "missing", 1), 0, false},
		{"[Assistant called tool", "[Assistant called tool", 0, false},
		{"OK\n" + first[:len(first)-4], "OK\n", 0, true},
	} {
		for _, n := range []int{1, 2, 3, 7, 13, 64, len(tc.s)} {
			var p writtenTools
			var plain strings.Builder
			var calls []writtenCall
			var failed bool
			for at := 0; at <= len(tc.s); at += n {
				final := at+n >= len(tc.s)
				s, c, err := p.feed(tc.s[at:min(at+n, len(tc.s))], final, tools)
				plain.WriteString(s)
				calls = append(calls, c...)
				if err != nil {
					failed = true
					break
				}
				if final {
					break
				}
			}
			if plain.String() != tc.want || failed != tc.bad || len(calls) != tc.n || len(calls) > 0 && (calls[0].name != "lookup" || calls[0].args["query"] != "a]}\n\"*") {
				t.Fatalf("size=%d text=%q calls=%v failed=%v", n, plain.String(), calls, failed)
			}
		}
	}
}

func TestCutDSMLToolName(t *testing.T) {
	tools := taskTools{{"name": "lookup", "parameters": map[string]any{"properties": map[string]any{"query": map[string]any{"type": "string"}}}}}
	const cut = `Lookup"> parameter name="query" string="true">123</parameter><parameter name="n">3`
	for _, test := range []struct {
		name string
		ok   bool
	}{
		{cut, true}, {`lookup"> <parameter name="query">123</parameter>`, true},
		{`missing"> parameter name="query">abc`, false}, {`lookup"> parameter name="query">`, false}, {`lookup`, false},
	} {
		name, args := tools.repairToolName(test.name, map[string]any{"n": 5})
		if test.ok && (name != "lookup" || args["query"] != "123" || args["n"] != 5) || !test.ok && name != test.name {
			t.Fatal(name, args)
		}
	}
	raw, _ := json.Marshal(map[string]any{"tool_calls": []any{map[string]any{"id": "a", "type": "function", "function_call": map[string]any{"name": cut, "arguments": "{}"}}}})
	reader := newEvents(strings.NewReader(fmt.Sprintf("event: output\ndata: %s\n\nevent: done\ndata: {}\n\n", raw)))
	reader.request = map[string]any{"tools": []any{map[string]any{"type": "function", "function": tools[0]}}}
	first, err := reader.next()
	if err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := normalizeStream(&out, reader, first, "m", nil); err != nil || !strings.Contains(out.String(), `"name":"lookup"`) || !strings.Contains(out.String(), `\"query\":\"123\"`) {
		t.Fatal(err, out.String())
	}
}

func TestV5NativeClientTools(t *testing.T) {
	for _, tc := range []struct{ name, arg, args string }{
		{"ToolSearch", "tool_names", `{"tool_names":["deferred_lookup"]}`},
		{"ToolSearch", "names", `{"names":["deferred_lookup"]}`},
		{"ToolSearch", "tool_name", `{"tool_name":"deferred_lookup"}`},
		{"DeferExecuteTool", "tool_name", `{"tool_name":"deferred_lookup","params":{"limit":1}}`},
		{"DeferExecuteTool", "name", `{"name":"deferred_lookup","params":{"limit":1}}`},
		{"DeferExecuteTool", "toolName", `{"toolName":"deferred_lookup","params":{"limit":1}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sends atomic.Int32
			r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
				sends.Add(1)
				fmt.Fprintf(w, "event: tool_call_delta\ndata: {\"tool_name\":%q,\"tool_call_id\":\"a\",\"arguments_delta\":%q}\n\nevent: request_completion\ndata: {\"finish_reason\":\"tool_calls\"}\n\n", tc.name, tc.args)
			})
			req := taskInput("m", false)
			schema := map[string]any{"type": "object", "properties": map[string]any{tc.arg: map[string]any{}}}
			req.Payload["tools"] = []any{map[string]any{"type": "function", "function": map[string]any{"name": tc.name, "parameters": schema}}}
			report, err := r.Serve(t.Context(), req)
			out := req.Writer.(*httptest.ResponseRecorder).Body.String()
			if err != nil || report.FinishReason != "tool_calls" || sends.Load() != 1 || !strings.Contains(out, `"name":"`+tc.name+`"`) || !strings.Contains(out, "deferred_lookup") {
				t.Fatal(err, report, sends.Load(), out)
			}
		})
	}
}

func TestV5NamesakeToolArguments(t *testing.T) {
	for _, tc := range []struct {
		name, args, want string
		sends            int32
	}{
		{"ToolSearch", `{"names":["lookup"]}`, "lookup", 2},
		{"ToolSearch", `{"tool_name":"lookup"}`, "lookup", 2},
		{"ToolSearch", `{"query":"hello","tool_names":["lookup"]}`, "lookup", 2},
		{"ToolSearch", `{"query":"hello"}`, "tool_search", 1},
		{"DeferExecuteTool", `{"tool_name":"lookup","params":{"query":"hello"}}`, "lookup", 1},
		{"DeferExecuteTool", `{"name":"lookup","params":{"query":"hello"}}`, "lookup", 1},
		{"DeferExecuteTool", `{"name":"missing","params":{}}`, "", 1},
	} {
		for _, written := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/written=%t", tc.name, written), func(t *testing.T) {
				var sends atomic.Int32
				r, _ := v5Fixture(t, func(w http.ResponseWriter, q *http.Request) {
					n := sends.Add(1)
					io.WriteString(w, "event: context_config\ndata: {\"context_id\":\"ctx\"}\n\n")
					name, args := tc.name, tc.args
					if n > 1 {
						name, args = "DeferExecuteTool", `{"tool_name":"lookup","params":{"query":"hello"}}`
					}
					if written {
						for _, ch := range name + "(" + args + ")" {
							raw, _ := json.Marshal(map[string]string{"delta": string(ch)})
							fmt.Fprintf(w, "event: output_text_delta\ndata: %s\n\n", raw)
						}
					} else {
						fmt.Fprintf(w, "event: tool_call_delta\ndata: {\"tool_name\":%q,\"tool_call_id\":\"a\",\"arguments_delta\":%q}\n\n", name, args)
					}
					io.WriteString(w, "event: request_completion\ndata: {\"finish_reason\":\"tool_calls\"}\n\n")
				})
				req := taskInput("m", written)
				client := func(name, key string) any {
					return map[string]any{"type": "function", "function": map[string]any{"name": name, "parameters": map[string]any{"properties": map[string]any{key: map[string]any{"type": "string"}}}}}
				}
				req.Payload["tools"] = []any{client("tool_search", "query"), client("DeferExecuteTool", "toolName"), client("lookup", "query")}
				report, err := r.Serve(t.Context(), req)
				out := req.Writer.(*httptest.ResponseRecorder).Body.String()
				if sends.Load() != tc.sends || (err != nil) != (tc.want == "") || strings.Contains(out, "missing") || tc.want != "" && (report.FinishReason != "tool_calls" || strings.Count(out, `"name":"`+tc.want+`"`) != 1 || !strings.Contains(out, "hello")) {
					t.Fatal(err, report, sends.Load(), out)
				}
			})
		}
	}
}

func TestWrittenHybridAndResult(t *testing.T) {
	const result = "Tool result (call_id=a, name=Bash):\nfiction\n"
	const head = `[Assistant called tool Bash">`
	const arg = `<parameter name="command">echo '</invoke>' && echo ok</parameter>`
	const call = head + "\n" + arg + "\n" + `<parameter name="call_id">bad</parameter></invoke>`
	const prior = `[Assistant called tool Bash (call_id=b) with arguments: {"command":"echo ok"}]`
	tools := taskTools{{"name": "Bash", "parameters": map[string]any{"properties": map[string]any{"command": map[string]any{"type": "string"}}}}}
	for _, tc := range []struct {
		s, want string
		count   int
		cut     bool
	}{
		{result + prior, "", 1, false}, {result + "answer", result + "answer", 0, false},
		{"OK\n" + result + " User: hello\n" + prior, "OK\n", 0, false},
		{result + call, "", 1, false}, {call, "", 1, false},
		{strings.ReplaceAll(call, "parameter", "antml:parameter"), "", 1, false},
		{strings.Replace(call, `">`, ">", 1), "", 1, false},
		{head + "\n</antml:invoke>", "", 1, false},
		{prior + "\n" + call, "", 2, false}, {call + "\n" + call, "", 2, false},
		{head, head, 0, false}, {head + arg, "", 0, true}, {call + "\n" + head + arg, "", 1, false},
		{"~~~\n" + call + "\n~~~", "~~~\n" + call + "\n~~~", 0, false},
		{strings.Replace(call, "Bash", "missing", 1), strings.Replace(call, "Bash", "missing", 1), 0, false},
	} {
		for _, n := range []int{1, 3, 7, 64, len(tc.s)} {
			var p writtenTools
			var plain strings.Builder
			var calls []writtenCall
			var err error
			for i := 0; i <= len(tc.s); i += n {
				last := i+n >= len(tc.s)
				var text string
				var got []writtenCall
				text, got, err = p.feed(tc.s[i:min(len(tc.s), i+n)], last, tools)
				plain.WriteString(text)
				calls = append(calls, got...)
				if last || err != nil {
					break
				}
			}
			if (err != nil) != tc.cut || plain.String() != tc.want || len(calls) != tc.count {
				t.Fatalf("chunk=%d source=%q got=%q calls=%v err=%v", n, tc.s, plain.String(), calls, err)
			}
			for _, c := range calls {
				if c.name != "Bash" || c.args["call_id"] != nil || len(c.args) > 0 && c.args["command"] != "echo '</invoke>' && echo ok" && c.args["command"] != "echo ok" {
					t.Fatal(c)
				}
			}
		}
	}
}

func TestTaskLastClientOnly(t *testing.T) {
	for _, name := range []string{"ToolSearch", "new_context"} {
		for _, tail := range []string{"", "token_usage", "output", "thought", "history", "cloud", "mismatch", "other"} {
			s := taskStream{said: true, tools: taskTools{{"name": name, "parameters": map[string]any{"properties": map[string]any{"query": map[string]any{"type": "string"}}}}, {"name": "lookup"}}}
			args := map[string]any{}
			if name == "ToolSearch" {
				args["query"] = "x"
			}
			if tail == "mismatch" {
				args["bad"] = true
			}
			if err := s.call(map[string]any{"name": name, "arguments": args}, 32); err != nil {
				t.Fatal(err)
			}
			switch tail {
			case "history":
				s.parse("history", `{"history_data":{"messages":{"raw_messages":[{"role":"tool"}]}}}`)
			case "output":
				s.parse("output", `{"content":"ok"}`)
			case "thought":
				s.parse("thought", `{"reasoning_content":"ok"}`)
			case "cloud":
				s.parse("tool_call", `{"name":"x","require_local_execution":false}`)
			case "other":
				s.parse("tool_call", `{"name":"lookup","arguments":{}}`)
			case "token_usage":
				s.parse(tail, `{"prompt_tokens":4}`)
			}
			s.done = true
			if err := s.end(); err != nil {
				t.Fatal(err)
			}
			var all string
			for _, e := range s.pending {
				all += string(e.ToolCalls)
			}
			if strings.Contains(all, name) != (tail == "" || tail == "token_usage") || strings.Contains(all, "lookup") != (tail == "other") {
				t.Fatal(name, tail, all)
			}
		}
	}
}
