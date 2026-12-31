package protocol

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"context"
	"unicode/utf8"
	"work2api/internal/core/provider"
	"work2api/internal/jsonutil"
	"work2api/internal/streamwatch"
	"work2api/internal/tokenusage"
)

func TestWhitespaceHeadKeepsLaterRejection(t *testing.T) {
	for _, from := range []Protocol{Chat, Anthropic, Responses} {
		var first string
		switch from {
		case Chat:
			first = `{"choices":[{"delta":{"content":"  "}}]}`
		case Anthropic:
			first = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"  "}}`
		case Responses:
			first = `{"type":"response.output_text.delta","delta":"  "}`
		}
		source := "data: " + first + "\n\ndata: " + `{"type":"error","error":{"type":"rate_limit_error","message":"busy","status":429}}` + "\n\n"
		_, err := ReadStreamHead(bufio.NewReader(strings.NewReader(source)), from)
		var head *StreamHeadError
		if !errors.As(err, &head) || head.Status != 429 {
			t.Fatalf("%s: %v", from, err)
		}
		probe := NewEmptyReplyProbe(from)
		probe.Observe([]byte("data: " + first + "\n\n"))
		if probe.Ready {
			t.Fatalf("%s whitespace became output", from)
		}
	}
}

func TestToolArgumentBlankGuardKeepsCallsIndependent(t *testing.T) {
	var guard ToolArgumentGuard
	if guard.Add("a", strings.Repeat(" ", 32767), true) || guard.Add("b", "normal", true) || !guard.Add("a", " ", true) {
		t.Fatal("threshold or parallel-call state lost")
	}
	for _, unit := range []string{`\n`, `\t`, `\r`, `\u0020`, `\u0009`} {
		var split ToolArgumentGuard
		for i := 0; i < 32768; i++ {
			for j := 0; j < len(unit); j++ {
				got := split.Add("a", unit[j:j+1], true)
				if got != (i == 32767 && j == len(unit)-1) {
					t.Fatalf("escape %q at %d/%d", unit, i, j)
				}
			}
		}
	}
	var normal ToolArgumentGuard
	if normal.Add("a", strings.Repeat(`\\n`, 40000), true) || normal.Add("b", strings.Repeat(" \nx", 40000), false) {
		t.Fatal("ordinary escaped backslash or formatting rejected")
	}
	for _, from := range []Protocol{Chat, Anthropic, Responses} {
		var frame map[string]any
		switch from {
		case Chat:
			frame = map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "call", "function": map[string]any{"name": "run", "arguments": strings.Repeat(" ", 32768)}}}}}}}
		case Anthropic:
			frame = map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": strings.Repeat(" ", 32768)}}
		case Responses:
			frame = map[string]any{"type": "response.function_call_arguments.delta", "output_index": 0, "item_id": "call", "delta": strings.Repeat(" ", 32768)}
		}
		raw, _ := json.Marshal(frame)
		for _, to := range []Protocol{Chat, Anthropic, Responses} {
			w := httptest.NewRecorder()
			_, _, err := TranscodeStream(context.Background(), w, strings.NewReader("data: "+string(raw)+"\n\n"), from, to, "test")
			if err == nil || !strings.Contains(w.Body.String(), "reply_loop") {
				t.Fatalf("%s -> %s guard failed: %v", from, to, err)
			}
		}
		w := httptest.NewRecorder()
		_, _, err := ForwardStream(context.Background(), w, strings.NewReader("data: "+string(raw)+"\n\n"), from, "test")
		if !errors.Is(err, ErrToolArgumentsLoop) || !strings.Contains(w.Body.String(), "连续空白") || strings.Contains(w.Body.String(), strings.Repeat(" ", 32768)) {
			t.Fatalf("native %s guard failed: %v", from, err)
		}
		if _, err := CollapseStream(strings.NewReader("data: "+string(raw)+"\n\n"), from, "test"); !errors.Is(err, ErrToolArgumentsLoop) {
			t.Fatalf("collapse %s lost loop status: %v", from, err)
		}
	}
}

func TestToolArgumentGuardRejectsSustainedRepeatedWordsAndResetsCall(t *testing.T) {
	var guard ToolArgumentGuard
	chunk := strings.Repeat(`{"path":"same"}`, 1024)
	for i := 0; i < 4; i++ {
		if guard.Add("0/0", chunk, true) {
			if i < 3 {
				t.Fatalf("rejected repeated arguments too early at cycle %d", i)
			}
			break
		}
	}
	guard.Reset("0/0")
	if guard.Add("0/0", `{"path":"new"}`, true) {
		t.Fatal("reset call retained repeated-argument state")
	}
	var calls ToolArgumentGuard
	if calls.Add("0/0", strings.Repeat("x", 4<<10), true) {
		t.Fatal("single non-repeated argument rejected")
	}
	if calls.Add("0/0", strings.Repeat("x", 4<<10), true) ||
		calls.Add("0/0", strings.Repeat("x", 4<<10), true) {
		t.Fatal("repeated word-bearing argument rejected too early")
	}
	if !calls.Add("0/0", strings.Repeat("x", 4<<10), true) {
		t.Fatal("repeated word-bearing argument was not rejected")
	}
}

func TestResponsesContinuationCannotLoseHistoryDuringConversion(t *testing.T) {
	for _, previous := range []any{"resp_previous", " ", 7, map[string]any{"id": "resp_previous"}} {
		body := map[string]any{"model": "test", "previous_response_id": previous, "input": "next", "store": false}
		before, _ := json.Marshal(body)
		for _, target := range []Protocol{Chat, Anthropic} {
			if _, err := ConvertRequest(Responses, target, body); err == nil || !strings.Contains(err.Error(), "previous_response_id") {
				t.Fatal("continuation silently lost", target, previous, err)
			}
		}
		native, err := ConvertRequest(Responses, Responses, body)
		nativeID, _ := json.Marshal(native["previous_response_id"])
		originalID, _ := json.Marshal(previous)
		if err != nil || !bytes.Equal(nativeID, originalID) {
			t.Fatal("native continuation changed", native, err)
		}
		after, _ := json.Marshal(body)
		if !bytes.Equal(before, after) {
			t.Fatal("mutated request")
		}
	}
	for _, previous := range []any{nil, ""} {
		for _, target := range []Protocol{Chat, Anthropic} {
			if _, err := ConvertRequest(Responses, target, map[string]any{"model": "test", "previous_response_id": previous, "input": "full history"}); err != nil {
				t.Fatal("ordinary complete request rejected", err)
			}
		}
	}
}

func BenchmarkBase64AlphabetCheck(b *testing.B) {
	value := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{255, 254, 253}, 350000))
	for _, legacy := range []bool{true, false} {
		b.Run(fmt.Sprintf("legacy-%t", legacy), func(b *testing.B) {
			b.ReportAllocs()
			b.SetBytes(int64(len(value)))
			for b.Loop() {
				var found bool
				if legacy {
					found = strings.ContainsAny(value, "-_")
				} else {
					found = strings.IndexByte(value, '-') >= 0 || strings.IndexByte(value, '_') >= 0
				}
				if found {
					b.Fatal("standard fixture changed")
				}
			}
		})
	}
}

func BenchmarkRequestNormalization(b *testing.B) {
	for _, fixture := range []struct {
		count         int
		blocks, image bool
	}{{256, false, false}, {2048, false, false}, {2048, true, false}, {256, true, true}} {
		count := fixture.count
		messages := make([]any, count)
		for i := range messages {
			role := "user"
			if i%2 == 1 {
				role = "assistant"
			}
			messages[i] = map[string]any{"role": role, "content": strings.Repeat("synthetic context ", 128)}
			if fixture.blocks {
				messages[i].(map[string]any)["content"] = []any{map[string]any{"type": "text", "text": strings.Repeat("synthetic context ", 128)}}
			}
		}
		if fixture.image {
			messages[0].(map[string]any)["content"] = []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{255, 254, 253}, 350000))}}}
		}
		tools := make([]any, 170)
		for i := range tools {
			tools[i] = map[string]any{"type": "function", "function": map[string]any{"name": fmt.Sprintf("tool_%d", i), "description": strings.Repeat("tool description ", 32), "parameters": map[string]any{"type": "object", "properties": map[string]any{"value": map[string]any{"type": "string"}}, "required": []any{"value"}}}}
		}
		body := NormalizeInput(Chat, map[string]any{"model": "fixture", "messages": messages, "tools": tools})
		for _, mode := range []string{"scan-only", "single", "duplicate", "normalized"} {
			b.Run(fmt.Sprintf("messages-%d/blocks-%t/image-%t/%s", count, fixture.blocks, fixture.image, mode), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if mode == "scan-only" {
						NormalizeInput(Chat, body)
						continue
					}
					input := body
					if mode == "duplicate" {
						input = NormalizeInput(Chat, input)
					}
					prepare := PrepareRequest
					if mode == "normalized" {
						prepare = PrepareNormalizedRequest
					}
					if _, err := prepare(Chat, Responses, input, ""); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func TestMixedReasoningAndParallelToolHistoryRoundTrip(t *testing.T) {
	var body map[string]any
	if err := json.Unmarshal([]byte(`{"model":"fixture","messages":[{"role":"user","content":"start"},{"role":"assistant","content":"plan","reasoning_content":"consider both tools","tool_calls":[{"id":"call_a","type":"function","function":{"name":"first","arguments":"{\"value\":\"cc_version=1\"}"}},{"id":"call_b","type":"function","function":{"name":"second","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_b","content":"second result"},{"role":"tool","tool_call_id":"call_a","content":"first result"},{"role":"user","content":"continue"}]}`), &body); err != nil {
		t.Fatal(err)
	}
	for _, target := range []Protocol{Chat, Anthropic, Responses} {
		t.Run(string(target), func(t *testing.T) {
			converted, err := ConvertRequest(Chat, target, body)
			if err != nil {
				t.Fatal(err)
			}
			back, err := ConvertRequest(target, Chat, converted)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err := decodeBridgeRequest(Chat, back)
			if err != nil {
				t.Fatal(err)
			}
			var calls, results []string
			var thoughts, text strings.Builder
			for _, message := range decoded.Messages {
				for _, block := range message.Blocks {
					switch block.Kind {
					case "reasoning":
						thoughts.WriteString(block.Text)
					case "text":
						text.WriteString(block.Text)
					case "tool_call":
						calls = append(calls, block.ID+":"+block.Name+":"+block.ArgumentsJSON)
					case "tool_result":
						results = append(results, block.CallID+":"+fmt.Sprint(block.Result))
					}
				}
			}
			wantResults := []string{"call_a:first result", "call_b:second result"}
			if target == Chat {
				wantResults = []string{"call_b:second result", "call_a:first result"}
			}
			if !reflect.DeepEqual(calls, []string{`call_a:first:{"value":"cc_version=1"}`, `call_b:second:{}`}) || !reflect.DeepEqual(results, wantResults) || text.String() != "startplancontinue" {
				t.Fatal("parallel history changed", back)
			}
			if target != Responses && thoughts.String() != "consider both tools" {
				t.Fatal("readable reasoning lost", back)
			}
			if target == Responses && thoughts.Len() != 0 {
				t.Fatal("unissued reasoning reference synthesized", back)
			}
		})
	}
}

func TestNormalizeInputsPreservesMediaAndToolContracts(t *testing.T) {
	data := []byte{255, 254, 253, 252, 251}
	encoded := base64.RawURLEncoding.EncodeToString(data)
	standard := base64.StdEncoding.EncodeToString(data)
	for _, from := range []Protocol{Chat, Anthropic, Responses} {
		image := map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + encoded}}
		key := "messages"
		item := map[string]any{"role": "user", "content": []any{image}}
		if from == Anthropic {
			image = map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": encoded}}
			item["content"] = []any{image}
		}
		if from == Responses {
			key = "input"
			image = map[string]any{"type": "input_image", "image_url": "data:image/png;base64," + encoded}
			item["content"] = []any{image}
		}
		body := map[string]any{key: []any{item}, "tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "echo", "parameters": map[string]any{"const": encoded}}}}}
		before, _ := json.Marshal(body)
		out := NormalizeInput(from, body)
		after, _ := json.Marshal(body)
		if !bytes.Equal(before, after) {
			t.Fatal("source mutated")
		}
		wire, _ := json.Marshal(out)
		if !bytes.Contains(wire, []byte(standard)) || !bytes.Contains(wire, []byte(`"const":"`+encoded+`"`)) {
			t.Fatal("media or opaque schema corrupted", string(wire))
		}
		if !sameMap(out, NormalizeInput(from, out)) {
			t.Fatal("normalization is not idempotent")
		}
	}
	for _, bad := range []string{"-_+/", "YQ=", "=YQ", "a", "not base64!"} {
		if _, changed := standardBase64(bad); changed {
			t.Fatal("rewrote invalid encoding", bad)
		}
	}
	body := map[string]any{"messages": []any{map[string]any{"role": "system", "tools": []any{map[string]any{"name": "read", "inputSchema": map[string]any{"type": "object", "required": []any{"path"}}}, map[string]any{"name": "fixed", "parameters": map[string]any{"const": "wrong"}}}}, map[string]any{"role": "user", "content": "Keep this."}}, "tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "fixed", "parameters": map[string]any{"const": "keep"}}}}}
	before, _ := json.Marshal(body)
	out := NormalizeInput(Chat, body)
	after, _ := json.Marshal(body)
	if !bytes.Equal(before, after) {
		t.Fatal("tool source mutated")
	}
	tools := out["tools"].([]any)
	if len(tools) != 2 || len(out["messages"].([]any)) != 1 {
		t.Fatal("tool lifting failed", out)
	}
	fn := tools[1].(map[string]any)["function"].(map[string]any)
	if fn["name"] != "read" || !reflect.DeepEqual(fn["parameters"], map[string]any{"type": "object", "required": []any{"path"}}) {
		t.Fatal("tool schema weakened", fn)
	}
	for _, target := range []Protocol{Chat, Anthropic, Responses} {
		converted, err := PrepareRequest(Chat, target, body, "")
		if err != nil {
			t.Fatal(target, err)
		}
		wire, _ := json.Marshal(converted)
		for _, fragment := range []string{`"read"`, `"required":["path"]`, `"const":"keep"`} {
			if !bytes.Contains(wire, []byte(fragment)) {
				t.Fatal("lost tool contract", target, fragment, string(wire))
			}
		}
	}
}

type terminalOnlyReader struct {
	wire  string
	reads int
}

func TestCollapseChatStreamAsPreservesToolAndUsage(t *testing.T) {
	wire := `data: {"id":"chatcmpl_fixture","choices":[{"delta":{"reasoning_content":"think","content":"text","tool_calls":[{"index":0,"id":"call_fixture","function":{"name":"lookup","arguments":"{\"key\":1}"}}]},"finish_reason":"length"}],"usage":{"prompt_tokens":20,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":5},"completion_tokens_details":{"reasoning_tokens":3}}}` + "\n\ndata: [DONE]\n\n"
	for _, target := range []Protocol{Chat, Anthropic, Responses} {
		chat, err := CollapseStream(strings.NewReader(wire), Chat, "model")
		if err != nil {
			t.Fatal(err)
		}
		previous, err := ConvertResponse(Chat, target, chat)
		if err != nil {
			t.Fatal(err)
		}
		direct, usage, known, err := CollapseChatStreamAs(t.Context(), strings.NewReader(wire), target, "model", nil)
		if err != nil || !known || usage.Cached != 5 || usage.Reasoning != 3 || usage.FinishReason != "length" {
			t.Fatalf("%s usage=%+v known=%v err=%v", target, usage, known, err)
		}
		before, after := map[string]any{}, map[string]any{}
		if json.Unmarshal(previous, &before) != nil || json.Unmarshal(direct, &after) != nil {
			t.Fatal("invalid response JSON", string(direct))
		}
		if target == Responses {
			for _, doc := range []map[string]any{before, after} {
				for _, raw := range doc["output"].([]any) {
					delete(raw.(map[string]any), "id")
				}
			}
		}
		if !reflect.DeepEqual(before, after) {
			t.Fatalf("%s output changed\nbefore: %s\nafter: %s", target, previous, direct)
		}
	}
	noUsage := `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	for _, target := range []Protocol{Responses, Anthropic} {
		body, _, known, err := CollapseChatStreamAs(t.Context(), strings.NewReader(noUsage), target, "model", nil)
		if err != nil || known || bytes.Contains(body, []byte(`"usage":`)) != (target == Anthropic) {
			t.Fatalf("%s usage contract: %s known=%v err=%v", target, body, known, err)
		}
	}
}

func TestCollapseFailureKeepsObservedUsage(t *testing.T) {
	for _, tail := range []string{"", "data: {bad}\n\n", "data: {\"error\":{\"message\":\"failed\"}}\n\n"} {
		wire := "data: {\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":7,\"completion_tokens_details\":{\"reasoning_tokens\":3}},\"choices\":[]}\n\n" + tail
		body, usage, known, err := CollapseStreamWithUsage(strings.NewReader(wire), Chat, "test")
		if err == nil || body != nil || !known || usage.Input != 12 || usage.Output != 7 || !usage.ReasoningKnown || usage.Reasoning != 3 {
			t.Fatal("failure lost observed usage or returned partial success", string(body), usage, known, err)
		}
	}
}

func TestCollapseResponsesPreservesTerminalOutput(t *testing.T) {
	const deltas = "data: {\"type\":\"response.output_text.delta\",\"delta\":\"incremental text\"}\n\n"
	const output = `[{"type":"custom_tool_call","id":"ct_native","call_id":"call_patch","name":"patch","input":"raw patch"},{"type":"function_call","id":"fc_native","call_id":"call_lookup","name":"lookup","arguments":"{\"key\":1}","status":"completed"},{"type":"message","id":"msg_native","role":"assistant","status":"completed","content":[{"type":"output_text","text":"terminal text","annotations":[]}]}]`
	var wantOutput []any
	if err := json.Unmarshal([]byte(output), &wantOutput); err != nil {
		t.Fatal(err)
	}
	const toolDelta = `data: {"type":"response.output_item.added","output_index":1,"item":{"type":"function_call","id":"fc_native","call_id":"call_lookup","name":"lookup"}}` + "\n\n" +
		`data: {"type":"response.function_call_arguments.delta","output_index":1,"item_id":"fc_native","delta":"{\"key\":1}"}` + "\n\n"
	for _, prefix := range []string{"", deltas + toolDelta} {
		wire := prefix + `data: {"type":"response.completed","response":{"id":"resp_native","output":` + output + `,"usage":{"input_tokens":7,"output_tokens":4}}}` + "\n\n"
		body, usage, known, err := CollapseStreamWithUsage(strings.NewReader(wire), Responses, "test")
		if err != nil || !known || usage.Input != 7 || usage.Output != 4 || usage.FinishReason != "tool_calls" {
			t.Fatalf("terminal usage=%+v known=%v err=%v", usage, known, err)
		}
		var got map[string]any
		if err := json.Unmarshal(body, &got); err != nil || got["id"] != "resp_native" || !reflect.DeepEqual(got["output"], wantOutput) {
			t.Fatalf("terminal output changed: %s, err=%v", body, err)
		}
	}
	for _, tc := range []struct {
		name, terminal, expected string
	}{
		{"missing output", `{"type":"response.completed","response":{}}`, `"text":"incremental text"`},
		{"null output", `{"type":"response.completed","response":{"output":null}}`, `"text":"incremental text"`},
		{"explicit empty output", `{"type":"response.completed","response":{"output":[]}}`, `"text":"incremental text"`},
		{"incomplete", `{"type":"response.done","response":{"status":"incomplete","output":` + output + `,"incomplete_details":{"reason":"content_filter"}}}`, `"incomplete_details":{"reason":"content_filter"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, err := CollapseStream(strings.NewReader(deltas+"data: "+tc.terminal+"\n\n"), Responses, "test")
			if err != nil || !bytes.Contains(body, []byte(tc.expected)) {
				t.Fatalf("body=%s err=%v", body, err)
			}
		})
	}
	if _, err := CollapseStream(strings.NewReader(deltas), Responses, "test"); !errors.Is(err, errSSEUnexpectedEOF) {
		t.Fatalf("disconnected stream was accepted: %v", err)
	}
	failed := `data: {"type":"response.failed","response":{"output":` + output + `,"error":{"message":"failed"},"usage":{"input_tokens":7}}}` + "\n\n"
	if body, usage, known, err := CollapseStreamWithUsage(strings.NewReader(failed), Responses, "test"); err == nil || len(body) != 0 || !known || usage.Input != 7 {
		t.Fatalf("failed stream body=%s usage=%+v known=%v err=%v", body, usage, known, err)
	}
}

func TestResponsesSummaryDoesNotDiscardEncryptedCompletion(t *testing.T) {
	wire := "data: {\"type\":\"response.reasoning_summary_text.delta\",\"item_id\":\"rs1\",\"delta\":\"summary\"}\n\n" +
		"data: {\"type\":\"response.output_item.done\",\"item\":{\"id\":\"rs1\",\"type\":\"reasoning\",\"summary\":[{\"type\":\"summary_text\",\"text\":\"summary\"}],\"encrypted_content\":\"opaque-state\"}}\n\n" +
		"data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"
	body, err := CollapseStream(strings.NewReader(wire), Responses, "test")
	if err != nil || !bytes.Contains(body, []byte(`"encrypted_content":"opaque-state"`)) || bytes.Count(body, []byte(`"text":"summary"`)) != 1 {
		t.Fatal(string(body), err)
	}
}

func TestStreamReopensReasoningAfterTextAndTool(t *testing.T) {
	for _, target := range []Protocol{Anthropic, Responses} {
		t.Run(string(target), func(t *testing.T) {
			var wire bytes.Buffer
			e := newBridgeStreamEmitter(&wire, httptest.NewRecorder(), target, "test")
			for _, event := range []bridgeStreamEvent{{Kind: "reasoning", Text: "first"}, {Kind: "text", Text: "answer"}, {Kind: "tool_start", ToolKey: "t", ToolID: "call1", ToolName: "lookup"}, {Kind: "tool_delta", ToolKey: "t", Text: "{}"}, {Kind: "reasoning", Text: "second"}, {Kind: "done"}} {
				if err := e.Emit(event); err != nil {
					t.Fatal(err)
				}
			}
			open := map[string]bool{}
			starts := 0
			err := readSSE(strings.NewReader(wire.String()), func(name, data string) error {
				if data == "[DONE]" {
					return nil
				}
				var v map[string]any
				if err := json.Unmarshal([]byte(data), &v); err != nil {
					return err
				}
				key := fmt.Sprint(v["index"])
				if target == Responses {
					key = jsonutil.StringAt(v, "item_id")
				}
				switch name {
				case "content_block_start":
					open[key] = true
					if jsonutil.StringAt(v, "content_block", "type") == "thinking" {
						starts++
					}
				case "content_block_stop":
					delete(open, key)
				case "content_block_delta":
					if !open[key] {
						return fmt.Errorf("delta after closed block %s", key)
					}
				case "response.output_item.added":
					key = jsonutil.StringAt(v, "item", "id")
					open[key] = true
					if jsonutil.StringAt(v, "item", "type") == "reasoning" {
						starts++
					}
				case "response.output_item.done":
					delete(open, jsonutil.StringAt(v, "item", "id"))
				case "response.reasoning_summary_text.delta":
					if !open[key] {
						return fmt.Errorf("reasoning delta after done %s", key)
					}
				}
				return nil
			})
			if err != nil || starts != 2 {
				t.Fatal("invalid reasoning lifecycle", starts, err, wire.String())
			}
		})
	}
}

func TestToolResultImagesSurviveProtocolConversion(t *testing.T) {
	image := map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "iVBORw0KGgo="}}
	body := map[string]any{"model": "test", "messages": []any{
		map[string]any{"role": "user", "content": "take two screenshots"},
		map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "a", "name": "shot", "input": map[string]any{}}, map[string]any{"type": "tool_use", "id": "b", "name": "shot", "input": map[string]any{}}}},
		map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "b", "content": []any{map[string]any{"type": "text", "text": "second shot"}, image}}, map[string]any{"type": "tool_result", "tool_use_id": "a", "content": "first shot"}}},
	}}
	original, _ := json.Marshal(body)
	chat, err := PrepareRequest(Anthropic, Chat, body, "")
	if err != nil {
		t.Fatal(err)
	}
	messages := jsonutil.SliceAt(chat, "messages")
	if len(messages) != 5 {
		t.Fatalf("unexpected messages: %v", messages)
	}
	for i, id := range []string{"a", "b"} {
		m := messages[i+2].(map[string]any)
		if m["role"] != "tool" || m["tool_call_id"] != id {
			t.Fatal("tool result pairing broken")
		}
	}
	attachment := messages[4].(map[string]any)
	parts := jsonutil.SliceAt(attachment, "content")
	if attachment["role"] != "user" || len(parts) != 2 || jsonutil.StringAt(parts[1].(map[string]any), "image_url", "url") != "data:image/png;base64,iVBORw0KGgo=" {
		t.Fatal("tool image lost", attachment)
	}
	responses, err := PrepareRequest(Anthropic, Responses, body, "")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, raw := range jsonutil.SliceAt(responses, "input") {
		item := raw.(map[string]any)
		if item["type"] == "function_call_output" && item["call_id"] == "b" {
			parts := jsonutil.SliceAt(item, "output")
			found = len(parts) == 2 && parts[1].(map[string]any)["type"] == "input_image"
		}
	}
	if !found {
		t.Fatal("Responses tool image became text")
	}
	back, err := PrepareRequest(Responses, Anthropic, responses, "")
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(back)
	if !bytes.Contains(encoded, []byte(`"type":"image"`)) {
		t.Fatal("image lost on reverse conversion")
	}
	after, _ := json.Marshal(body)
	if !bytes.Equal(original, after) {
		t.Fatal("input mutated")
	}
}

func TestResponsesUsageObservesNativeTerminalWithoutDecodingContent(t *testing.T) {
	for _, tc := range []struct{ status, kind, reason, want string }{
		{"completed", "custom_tool_call", "", "tool_calls"},
		{"completed", "web_search_call", "", "stop"},
		{"incomplete", "custom_tool_call", "max_output_tokens", "length"},
		{"incomplete", "message", "content_filter", "content_filter"},
		{"failed", "message", "", "error"},
	} {
		body, _ := json.Marshal(map[string]any{"status": tc.status, "output": []any{map[string]any{"type": tc.kind, "content": []any{map[string]any{"type": "unknown_native_block"}}}}, "incomplete_details": map[string]any{"reason": tc.reason}, "usage": map[string]any{"input_tokens": 5, "output_tokens": 2, "total_tokens": 7}})
		u, known := ResponseUsage(Responses, body)
		if !known || u.Input != 5 || u.Output != 2 || u.FinishReason != tc.want {
			t.Fatal(tc, u, known)
		}
	}
}

func BenchmarkResponsesTerminalObservation(b *testing.B) {
	items := make([]any, 100)
	for i := range items {
		items[i] = map[string]any{"type": "message", "content": []any{map[string]any{"type": "output_text", "text": strings.Repeat("x", 10<<10)}}}
	}
	body, _ := json.Marshal(map[string]any{"status": "completed", "output": items, "usage": map[string]any{"input_tokens": 10, "output_tokens": 10, "total_tokens": 20}})
	for _, legacy := range []bool{true, false} {
		name := "terminal-only"
		if legacy {
			name = "full-response-decode"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if legacy {
					var p map[string]any
					_ = json.Unmarshal(body, &p)
					_, _ = decodeBridgeResponse(Responses, p)
				} else {
					_, _ = ResponseUsage(Responses, body)
				}
			}
		})
	}
}

func TestSSEEventLimitsPreserveUnlimitedAggregateAndTerminalCutoff(t *testing.T) {
	oversized := strings.Repeat("x", streamwatch.DefaultMaxEventBytes+1)
	observer := newStreamUsageObserver(Chat)
	if _, err := observer.Write([]byte(oversized)); !errors.Is(err, streamwatch.ErrSSEEventTooLarge) {
		t.Fatal("unterminated event not bounded", err)
	}
	if len(observer.buffer) != 0 {
		t.Fatal("oversized event retained")
	}
	line := "data: " + strings.Repeat("x", 1024) + "\n"
	manyLines := strings.Repeat(line, streamwatch.DefaultMaxEventBytes/len(line)+1)
	if err := readSSE(strings.NewReader(manyLines), func(string, string) error { return nil }); !errors.Is(err, streamwatch.ErrSSEEventTooLarge) {
		t.Fatal("multiline event not bounded", err)
	}
	observer = newStreamUsageObserver(Chat)
	for i := 0; i < 1025; i++ {
		if _, err := observer.Write([]byte(":" + strings.Repeat("x", 40<<10) + "\n\n")); err != nil {
			t.Fatal("aggregate stream bounded", err)
		}
	}
	observer.Write([]byte(`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n"))
	terminal := "data: [DONE]\n\n"
	accepted, err := observer.Write([]byte(terminal + oversized))
	if err != nil || accepted != len(terminal) || !observer.NormalTermination() {
		t.Fatal("post-terminal garbage inspected", accepted, err)
	}
}

func TestGenerationParserExcludesProtocolMetadataAndDoneSnapshots(t *testing.T) {
	for _, tc := range []struct {
		protocol Protocol
		frames   []string
		count    int
	}{
		{Chat, []string{`{"choices":[{"delta":{"role":"assistant"}}]}`, `{"choices":[{"delta":{"reasoning_content":"think"}}]}`, `{"choices":[{"delta":{"content":"answer"}}]}`, `{"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"completion_tokens":20}}`}, 2},
		{Anthropic, []string{`{"type":"message_start","message":{"id":"m","model":"m","usage":{"input_tokens":1}}}`, `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"think"}}`, `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}`, `{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"opaque"}}`, `{"type":"message_stop"}`}, 2},
		{Responses, []string{`{"type":"response.created","response":{"id":"r","model":"m"}}`, `{"type":"response.reasoning_summary_text.delta","item_id":"think","delta":"think"}`, `{"type":"response.output_text.delta","delta":"answer"}`, `{"type":"response.function_call_arguments.delta","item_id":"call","delta":"{}"}`, `{"type":"response.output_text.done","text":"answer"}`, `{"type":"response.completed","response":{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"answer"}]}]}}`}, 3},
	} {
		t.Run(string(tc.protocol), func(t *testing.T) {
			ctx, timing := streamwatch.WithTiming(context.Background())
			p := newStreamUsageObserver(tc.protocol).parser
			p.generationCtx = ctx
			for _, frame := range tc.frames {
				if _, err := p.Parse("", frame); err != nil {
					t.Fatal(err)
				}
			}
			if timing.Snapshot().GenerationEvents != tc.count {
				t.Fatal(timing.Snapshot())
			}
		})
	}
}

func TestClientToolPreparationCopiesOnlyChangedHistory(t *testing.T) {
	ordinary := map[string]any{"type": "message", "content": "unchanged"}
	custom := map[string]any{"type": "custom_tool_call", "name": "patch", "input": "raw"}
	body := map[string]any{"tools": []any{map[string]any{"type": "custom", "name": "patch"}}, "input": []any{ordinary, custom}}
	before, _ := json.Marshal(body)
	out, _, _, err := PrepareClientTools(body)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(body)
	if !bytes.Equal(before, after) {
		t.Fatal("original request mutated")
	}
	history := out["input"].([]any)
	if reflect.ValueOf(history[0]).Pointer() != reflect.ValueOf(ordinary).Pointer() {
		t.Fatal("ordinary history copied")
	}
	if reflect.ValueOf(history[1]).Pointer() == reflect.ValueOf(custom).Pointer() {
		t.Fatal("rewritten tool aliases original")
	}
	plain := map[string]any{"input": []any{ordinary}}
	prepared, _, _, err := PrepareClientTools(plain)
	if err != nil || reflect.ValueOf(prepared).Pointer() != reflect.ValueOf(plain).Pointer() {
		t.Fatal("ordinary request did not use fast path")
	}
}

func BenchmarkClientToolPreparationLargeHistory(b *testing.B) {
	for _, custom := range []bool{false, true} {
		b.Run(fmt.Sprintf("custom=%t", custom), func(b *testing.B) {
			history := make([]any, 1000)
			for i := range history {
				history[i] = map[string]any{"type": "message", "content": strings.Repeat("x", 1024)}
			}
			body := map[string]any{"input": history}
			if custom {
				body["tools"] = []any{map[string]any{"type": "custom", "name": "patch"}}
				history[999] = map[string]any{"type": "custom_tool_call", "name": "patch", "input": "raw"}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, _, _, err := PrepareClientTools(body); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func TestRequestCloneIsolationAndFallback(t *testing.T) {
	var input map[string]any
	if err := json.Unmarshal([]byte(`{"messages":[{"content":[{"type":"text","text":"keep"}]}],"number":1,"null":null}`), &input); err != nil {
		t.Fatal(err)
	}
	copy, err := ConvertRequest(Chat, Chat, input)
	if err != nil || !reflect.DeepEqual(copy, input) {
		t.Fatal("same-protocol copy changed JSON", err)
	}
	block := copy["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	block["text"] = "changed"
	if input["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["text"] != "keep" {
		t.Fatal("nested request mutation leaked")
	}
	input = map[string]any{"typed": []string{"a", "b"}, "integer": 12}
	raw, _ := json.Marshal(input)
	var legacy map[string]any
	_ = json.Unmarshal(raw, &legacy)
	if copy := jsonutil.CloneMap(input); !reflect.DeepEqual(copy, legacy) {
		t.Fatal("typed extension fallback changed")
	}
	if jsonutil.CloneMap(nil) != nil {
		t.Fatal("nil map changed")
	}
	copy = jsonutil.CloneMap(map[string]any{"object": map[string]any(nil), "array": []any(nil)})
	if copy["object"] != nil || copy["array"] != nil {
		t.Fatal("null extension normalization changed")
	}
}

func BenchmarkDecodedRequestClone(b *testing.B) {
	var input map[string]any
	text := strings.Repeat("synthetic context ", 65536)
	raw, _ := json.Marshal(map[string]any{"messages": []any{map[string]any{"role": "user", "content": text}}, "model": "synthetic"})
	_ = json.Unmarshal(raw, &input)
	for _, legacy := range []bool{false, true} {
		b.Run(fmt.Sprintf("json_roundtrip=%t", legacy), func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				var copy map[string]any
				if legacy {
					encoded, _ := json.Marshal(input)
					_ = json.Unmarshal(encoded, &copy)
				} else {
					copy = jsonutil.CloneMap(input)
				}
				if copy["model"] != "synthetic" {
					b.Fatal("copy lost model")
				}
			}
		})
	}
}

func (r *terminalOnlyReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads > 1 {
		return 0, fmt.Errorf("read after terminal")
	}
	return copy(p, r.wire), nil
}

func TestCollapseEnforcesBufferedLimitInStreamingContext(t *testing.T) {
	wire := "data: " + `{"choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	ctx := streamwatch.WithResponseLimit(streamwatch.WithResponseLimit(t.Context(), 32), 0)
	body, _, _, err := CollapseChatStreamAs(ctx, strings.NewReader(wire), Chat, "m", nil)
	if !errors.Is(err, streamwatch.ErrResponseTooLarge) || len(body) > 0 {
		t.Fatal("unbounded buffered reply", len(body), err)
	}
	w := httptest.NewRecorder()
	if _, _, err := ForwardStream(ctx, w, strings.NewReader(wire), Chat, "m"); err != nil || w.Body.String() != wire {
		t.Fatal("live stream capped", err)
	}
}

func TestTotalOnlyUsageBlocksReplayWithoutInventingBreakdown(t *testing.T) {
	for _, total := range []int{0, 7} {
		u, known := ResponseUsageFromMap(Chat, map[string]any{"usage": map[string]any{"total_tokens": float64(total)}})
		report := provider.UsageReport{AccountUID: "fixture"}
		u.ApplyTo(&report, known)
		if report.NoRouteReplay != (total > 0) || report.InputTokens != 0 || report.OutputTokens != 0 || report.CachedTokens != nil || report.AccountUID != "fixture" {
			t.Fatal(report)
		}
	}
}

func TestForwardStreamStopsAtTerminalWithoutEOF(t *testing.T) {
	for _, tc := range []struct {
		proto Protocol
		wire  string
	}{
		{Chat, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\n\ndata: [DONE]\n\n"},
		{Chat, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"total_tokens\":10}}\r\n\ndata: [DONE]\n\r\n"},
		{Anthropic, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"},
		{Responses, "data: {\"type\":\"response.completed\",\"response\":{\"status\":\"completed\"}}\n\n"},
	} {
		reader := &terminalOnlyReader{wire: tc.wire + ": after terminal\n\n"}
		w := httptest.NewRecorder()
		usage, known, err := ForwardStream(context.Background(), w, reader, tc.proto, "test")
		if err != nil || reader.reads != 1 || w.Body.String() != tc.wire {
			t.Fatal(tc.proto, err, reader.reads, w.Body.String())
		}
		if tc.proto == Chat && (!known || usage.Total != 10) {
			t.Fatal("terminal usage lost", usage)
		}
	}
}

func TestNamespaceToolsRoundTrip(t *testing.T) {
	body := map[string]any{
		"tools":       []any{map[string]any{"type": "function", "name": "shell"}, map[string]any{"type": "namespace", "name": "functions", "tools": []any{map[string]any{"type": "function", "name": "shell", "parameters": map[string]any{"type": "object"}}, map[string]any{"type": "custom", "name": "patch"}}}},
		"tool_choice": map[string]any{"type": "function", "namespace": "functions", "name": "shell"},
		"input":       []any{map[string]any{"type": "function_call", "namespace": "functions", "name": "shell", "call_id": "call_1", "arguments": "{}"}, map[string]any{"type": "function_call_output", "call_id": "call_1", "output": "ok"}},
	}
	before, _ := json.Marshal(body)
	prepared, custom, mapping, err := PrepareClientTools(body)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(body)
	if !bytes.Equal(before, after) {
		t.Fatal("namespace adaptation mutated request")
	}
	flat := jsonutil.StringAt(prepared, "tool_choice", "name")
	if mapping[flat] != (NamespaceName{"functions", "shell"}) || len(custom) != 1 || jsonutil.StringAt(jsonutil.SliceAt(prepared, "input")[0].(map[string]any), "name") != flat {
		t.Fatal("namespace history or choice lost", prepared)
	}
	for _, stream := range []bool{false, true} {
		w := httptest.NewRecorder()
		writer := NewClientToolWriter(w, custom, mapping, 1<<20)
		item := map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": flat, "arguments": "{}"}
		patchFlat := ""
		for name, entry := range mapping {
			if entry.Name == "patch" {
				patchFlat = name
			}
		}
		patch := map[string]any{"type": "function_call", "id": "fc_patch", "call_id": "call_patch", "name": patchFlat, "arguments": `{"input":"hello"}`}
		response := map[string]any{"output": []any{item, patch}, "status": "completed"}
		if stream {
			writer.Header().Set("Content-Type", "text/event-stream")
			for _, event := range []map[string]any{{"type": "response.output_item.added", "item": item}, {"type": "response.output_item.done", "item": patch}, {"type": "response.completed", "response": response}} {
				raw, _ := json.Marshal(event)
				if _, err := writer.Write([]byte("data: " + string(raw) + "\n\n")); err != nil {
					t.Fatal(err)
				}
			}
		} else {
			raw, _ := json.Marshal(response)
			writer.Write(raw)
		}
		if err := writer.Finish(); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(w.Body.String(), `"namespace":"functions"`) || !strings.Contains(w.Body.String(), `"name":"shell"`) || strings.Contains(w.Body.String(), flat) {
			t.Fatal("namespace response not restored", w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"type":"custom_tool_call"`) || !strings.Contains(w.Body.String(), `"input":"hello"`) || strings.Contains(w.Body.String(), patchFlat) {
			t.Fatal("namespaced custom call lost", w.Body.String())
		}
	}
	bad := map[string]any{"tools": []any{map[string]any{"type": "namespace", "name": "functions", "tools": []any{map[string]any{"type": "function", "name": "shell"}, map[string]any{"type": "function", "name": "shell"}}}}}
	if _, _, _, err := PrepareClientTools(bad); err == nil {
		t.Fatal("duplicate namespace tools accepted")
	}
}

func TestNestedNamespaceToolsRoundTrip(t *testing.T) {
	tools := []any{
		map[string]any{"type": "function", "name": "read"},
		map[string]any{"type": "namespace", "name": "apps", "description": "Root guidance.", "tools": []any{
			map[string]any{"type": "namespace", "name": "github", "description": "GitHub guidance.", "children": []any{
				map[string]any{"type": "function", "name": "read", "parameters": map[string]any{"type": "object"}},
				map[string]any{"type": "custom", "name": "patch"},
			}},
			map[string]any{"type": "namespace", "name": "gitlab", "functions": []any{map[string]any{"type": "function", "name": "read"}}},
		}},
	}
	for _, choice := range []map[string]any{
		{"type": "function", "name": "read"},
		{"type": "function", "namespace": "apps__github", "name": "read"},
		{"type": "function", "namespace": "apps::github", "name": "read"},
		{"type": "function", "name": "apps__github__read"},
		{"type": "function", "function": map[string]any{"name": "apps::github::read"}},
		{"type": "custom", "namespace": "apps__github", "name": "patch"},
	} {
		body := map[string]any{"tools": tools, "tool_choice": choice, "input": []any{
			map[string]any{"type": "function_call", "name": "apps::github::read", "call_id": "c1", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": "ok"},
			map[string]any{"type": "custom_tool_call", "namespace": "apps__github", "name": "patch", "call_id": "c2", "input": "raw patch"},
			map[string]any{"type": "custom_tool_call_output", "call_id": "c2", "output": "done"},
		}}
		before, _ := json.Marshal(body)
		prepared, custom, mapping, err := PrepareClientTools(body)
		if err != nil {
			t.Fatal(err)
		}
		after, _ := json.Marshal(body)
		if !bytes.Equal(before, after) {
			t.Fatal("mutated nested namespace request")
		}
		var read, patch, other string
		for flat, original := range mapping {
			switch original {
			case NamespaceName{"apps__github", "read"}:
				read = flat
			case NamespaceName{"apps__github", "patch"}:
				patch = flat
			case NamespaceName{"apps__gitlab", "read"}:
				other = flat
			}
		}
		if read == "" || patch == "" || other == "" || read == other || !custom[patch] {
			t.Fatal("nested tool identity collision")
		}
		want := read
		if choice["name"] == "read" && choice["namespace"] == nil {
			want = "read"
		}
		if choice["type"] == "custom" {
			want = patch
		}
		if jsonutil.FirstString(jsonutil.StringAt(prepared, "tool_choice", "name"), jsonutil.StringAt(prepared, "tool_choice", "function", "name")) != want {
			t.Fatal("forced selection not mapped")
		}
		if _, err := FunctionToolSubset(prepared, Responses); err != nil {
			t.Fatal("prepared choice rejected by downstream protocol bridge", err)
		}
		if _, err := ConvertRequest(Responses, Chat, prepared); err != nil {
			t.Fatal("prepared nested tools cannot convert to chat", err)
		}
		history := jsonutil.SliceAt(prepared, "input")
		if jsonutil.StringAt(history[0].(map[string]any), "name") != read || jsonutil.StringAt(history[2].(map[string]any), "name") != patch || jsonutil.StringAt(history[2].(map[string]any), "arguments") != `{"input":"raw patch"}` {
			t.Fatal("nested history or custom payload lost")
		}
		for _, stream := range []bool{false, true} {
			w := httptest.NewRecorder()
			writer := NewClientToolWriter(w, custom, mapping, 1<<20)
			item := map[string]any{"type": "function_call", "id": "fc1", "call_id": "c2", "name": patch, "arguments": `{"input":"raw patch"}`}
			response := map[string]any{"output": []any{item}, "status": "completed"}
			if stream {
				writer.Header().Set("Content-Type", "text/event-stream")
				raw, _ := json.Marshal(map[string]any{"type": "response.completed", "response": response})
				writer.Write([]byte("data: " + string(raw) + "\n\n"))
			} else {
				raw, _ := json.Marshal(response)
				writer.Write(raw)
			}
			if err := writer.Finish(); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(w.Body.String(), `"namespace":"apps__github"`) || !strings.Contains(w.Body.String(), `"type":"custom_tool_call"`) || !strings.Contains(w.Body.String(), `"input":"raw patch"`) || strings.Contains(w.Body.String(), patch) {
				t.Fatal("nested response identity or payload lost", w.Body.String())
			}
		}
	}
	for _, tc := range []struct {
		namespace string
		count     int
	}{{"apps", 3}, {"apps__github", 2}, {"apps::github", 2}, {"apps__gitlab", 1}} {
		prepared, _, _, err := PrepareClientTools(map[string]any{"tools": tools, "tool_choice": map[string]any{"type": "namespace", "name": tc.namespace}})
		if err != nil || len(jsonutil.SliceAt(prepared, "tools")) != tc.count {
			t.Fatal("namespace selection escaped or lost descendants", tc.namespace, err)
		}
	}
	for _, body := range []map[string]any{
		{"tools": tools, "tool_choice": map[string]any{"type": "function", "namespace": "apps__github", "name": "missing"}},
		{"tools": []any{map[string]any{"type": "namespace", "name": "outer", "tools": []any{map[string]any{"type": "namespace", "name": "empty"}}}}},
		{"tools": []any{tools[1], map[string]any{"type": "namespace", "name": "apps__github", "tools": []any{map[string]any{"type": "function", "name": "other"}}}}},
	} {
		if _, _, _, err := PrepareClientTools(body); err == nil {
			t.Fatal("invalid or ambiguous nested namespace accepted")
		}
	}
}

func TestCustomToolsRoundTrip(t *testing.T) {
	patch := "*** Begin Patch\n*** Add File: hello.txt\n+你好\\world\n*** End Patch"
	body := map[string]any{
		"tools":       []any{map[string]any{"type": "custom", "name": "apply_patch", "format": map[string]any{"type": "grammar", "syntax": "lark", "definition": "start: PATCH"}}, map[string]any{"type": "function", "name": "shell", "parameters": map[string]any{"type": "object"}}},
		"tool_choice": map[string]any{"type": "custom", "name": "apply_patch"},
		"input":       []any{map[string]any{"type": "custom_tool_call", "id": "ctc_1", "call_id": "call_1", "name": "apply_patch", "input": patch}, map[string]any{"type": "custom_tool_call_output", "call_id": "call_1", "output": "success"}},
	}
	before, _ := json.Marshal(body)
	prepared, names, err := PrepareCustomTools(body)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(body)
	if !bytes.Equal(before, after) {
		t.Fatal("custom preparation mutated client request")
	}
	tool := jsonutil.SliceAt(prepared, "tools")[0].(map[string]any)
	if tool["type"] != "function" || !strings.Contains(jsonutil.StringAt(tool, "description"), "start: PATCH") || jsonutil.StringAt(prepared, "tool_choice", "type") != "function" {
		t.Fatal("custom tool definition/choice lost", prepared)
	}
	history := jsonutil.SliceAt(prepared, "input")
	if history[0].(map[string]any)["type"] != "function_call" || history[1].(map[string]any)["type"] != "function_call_output" {
		t.Fatal("custom history not adapted")
	}
	args := history[0].(map[string]any)["arguments"]
	if input, err := customInput(args); err != nil || input != patch {
		t.Fatal("tool input changed", input, err)
	}
	for _, streaming := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", streaming), func(t *testing.T) {
			recorder := httptest.NewRecorder()
			w := NewCustomToolWriter(recorder, names, 1<<20)
			item := map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "apply_patch", "arguments": args, "status": "completed"}
			response := map[string]any{"id": "resp_1", "status": "completed", "output": []any{item, map[string]any{"type": "function_call", "id": "fc_2", "call_id": "call_2", "name": "shell", "arguments": "{}"}}}
			if streaming {
				w.Header().Set("Content-Type", "text/event-stream")
				events := []map[string]any{
					{"type": "response.created", "response": map[string]any{"id": "resp_1"}},
					{"type": "response.output_item.added", "output_index": 0, "item": map[string]any{"type": "function_call", "id": "fc_1", "call_id": "call_1", "name": "apply_patch", "arguments": ""}},
					{"type": "response.function_call_arguments.delta", "item_id": "fc_1", "output_index": 0, "delta": args},
					{"type": "response.function_call_arguments.done", "item_id": "fc_1", "output_index": 0, "arguments": args},
					{"type": "response.output_item.done", "output_index": 0, "item": item},
					{"type": "response.completed", "response": response},
				}
				for _, event := range events {
					data, _ := json.Marshal(event)
					frame := append(append([]byte("event: ignored\r\ndata: "), data...), '\r', '\n', '\r', '\n')
					for _, b := range frame {
						if _, err := w.Write([]byte{b}); err != nil {
							t.Fatal(err)
						}
					}
					w.Flush()
				}
			} else {
				w.Header().Set("Content-Type", "application/json")
				data, _ := json.Marshal(response)
				w.Header().Set("Content-Length", "99999")
				if _, err := w.Write(data); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Finish(); err != nil {
				t.Fatal(err)
			}
			length := recorder.Header().Get("Content-Length")
			if streaming && length != "" || !streaming && length != fmt.Sprint(recorder.Body.Len()) {
				t.Fatal("stale or missing content length")
			}
			if streaming {
				seq := 0
				deltas := 0
				if err := readSSE(strings.NewReader(recorder.Body.String()), func(_ string, data string) error {
					var event map[string]any
					if err := json.Unmarshal([]byte(data), &event); err != nil {
						return err
					}
					if jsonutil.IntAt(event, "sequence_number") != seq {
						t.Fatal("sequence changed", event)
					}
					seq++
					if event["type"] == "response.custom_tool_call_input.delta" {
						deltas++
						if event["delta"] != patch {
							t.Fatal("custom text changed")
						}
					}
					if event["type"] == "response.completed" {
						response = jsonutil.MapAt(event, "response")
					}
					if strings.HasPrefix(jsonutil.StringAt(event, "type"), "response.function_call_arguments") {
						t.Fatal("wrapper arguments leaked")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if deltas != 1 {
					t.Fatal("custom input duplicated or lost", deltas)
				}
			} else {
				if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
			}
			output := jsonutil.SliceAt(response, "output")
			if jsonutil.StringAt(output[0].(map[string]any), "input") != patch || output[0].(map[string]any)["type"] != "custom_tool_call" || output[1].(map[string]any)["type"] != "function_call" {
				t.Fatal("restored output incorrect", response)
			}
		})
	}
}

func TestCustomToolsRejectMalformedInput(t *testing.T) {
	for _, withMetadata := range []bool{false, true} {
		for _, args := range []string{`{"input":7}`, `{"input":"patch","extra":1}`, `{"input":`} {
			recorder := httptest.NewRecorder()
			w := NewCustomToolWriter(recorder, map[string]bool{"apply_patch": true}, 1<<20)
			w.Header().Set("Content-Type", "text/event-stream")
			if withMetadata {
				_, _ = w.Write([]byte("data: {\"type\":\"response.in_progress\",\"response\":{\"id\":\"resp_original\",\"created_at\":1700000000,\"model\":\"fixture\",\"usage\":{\"input_tokens\":42}}}\n\n"))
			}
			for _, event := range []map[string]any{
				{"type": "response.output_item.added", "item": map[string]any{"type": "function_call", "id": "fc_1", "name": "apply_patch"}},
				{"type": "response.function_call_arguments.done", "item_id": "fc_1", "arguments": args},
			} {
				data, _ := json.Marshal(event)
				_, _ = w.Write(append(append([]byte("data: "), data...), '\n', '\n'))
			}
			if w.Finish() == nil || !strings.Contains(recorder.Body.String(), `"type":"response.failed"`) || strings.Contains(recorder.Body.String(), `"type":"response.custom_tool_call_input.done"`) {
				t.Fatal("invalid input became executable", recorder.Body.String())
			}
			sequence, failures := 0, 0
			if err := readSSE(strings.NewReader(recorder.Body.String()), func(_ string, data string) error {
				var event map[string]any
				if err := json.Unmarshal([]byte(data), &event); err != nil {
					return err
				}
				if jsonutil.IntAt(event, "sequence_number") != sequence {
					t.Fatal("non-monotonic sequence", event)
				}
				sequence++
				if event["type"] != "response.failed" {
					return nil
				}
				failures++
				response := jsonutil.MapAt(event, "response")
				if jsonutil.StringAt(response, "id") == "" || jsonutil.IntAt(response, "created_at") <= 0 || response["object"] != "response" || response["status"] != "failed" {
					t.Fatal("incomplete failed response", response)
				}
				if _, ok := response["model"].(string); !ok {
					t.Fatal("missing model", response)
				}
				if output, ok := response["output"].([]any); !ok || len(output) != 0 {
					t.Fatal("invalid tool leaked", response)
				}
				if withMetadata && (response["id"] != "resp_original" || jsonutil.IntAt(response, "created_at") != 1700000000 || response["model"] != "fixture" || jsonutil.IntAt(response, "usage", "input_tokens") != 42) {
					t.Fatal("response identity or usage lost", response)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if failures != 1 {
				t.Fatal("failure was lost or duplicated", recorder.Body.String())
			}
		}
	}
}

func TestRefusalSurvivesCrossProtocolConversion(t *testing.T) {
	for _, from := range []Protocol{Chat, Responses} {
		var body []byte
		var stream string
		if from == Chat {
			body = []byte(`{"choices":[{"message":{"role":"assistant","content":null,"refusal":"Cannot comply."},"finish_reason":"stop"}]}`)
			stream = "data: {\"choices\":[{\"delta\":{\"refusal\":\"Cannot comply.\"}}]}\n\ndata: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
		} else {
			body = []byte(`{"id":"resp_1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"Cannot comply."}]}]}`)
			stream = "data: {\"type\":\"response.refusal.delta\",\"delta\":\"Cannot comply.\"}\n\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\"}}\n\n"
		}
		converted, err := ConvertResponse(from, Anthropic, body)
		if err != nil || !bytes.Contains(converted, []byte("Cannot comply.")) {
			t.Fatal("refusal response lost", string(converted), err)
		}
		recorder := httptest.NewRecorder()
		if err := transcodeStream(recorder, strings.NewReader(stream), from, Anthropic, "m"); err != nil || !strings.Contains(recorder.Body.String(), "Cannot comply.") {
			t.Fatal("refusal stream lost", recorder.Body.String(), err)
		}
	}
}

// TestConvertRequestChatToAnthropic verifies the ported conversion layer wires
// up: an OpenAI Chat request should transcode into an Anthropic Messages body
// with system split out and messages preserved.
func TestConvertRequestChatToAnthropic(t *testing.T) {
	in := map[string]any{
		"model": "claude-x",
		"messages": []any{
			map[string]any{"role": "system", "content": "be brief"},
			map[string]any{"role": "user", "content": "hello"},
		},
		"max_tokens": float64(64),
	}
	out, err := ConvertRequest(Chat, Anthropic, in)
	if err != nil {
		t.Fatalf("ConvertRequest: %v", err)
	}
	if got := jsonutil.StringAt(out, "system"); got != "be brief" {
		// system may be represented as string or blocks depending on impl;
		// accept either as long as the text survives.
		if blocks := jsonutil.SliceAt(out, "system"); len(blocks) == 0 {
			t.Fatalf("system prompt lost: %v", out["system"])
		}
	}
	msgs := jsonutil.SliceAt(out, "messages")
	if len(msgs) == 0 {
		t.Fatalf("messages lost: %v", out["messages"])
	}
	b, _ := json.Marshal(out)
	t.Logf("anthropic body: %s", b)
}

// TestConvertRequestSameProtocolClones ensures a same-protocol request is
// preserved (not dropped) through PrepareRequest.
func TestConvertRequestSameProtocolClones(t *testing.T) {
	in := map[string]any{
		"model":    "gpt-x",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}
	out, err := PrepareRequest(Chat, Chat, in, "https://example.test/v1/chat/completions")
	if err != nil {
		t.Fatalf("PrepareRequest: %v", err)
	}
	if jsonutil.StringAt(out, "model") != "gpt-x" {
		t.Fatalf("model lost: %v", out)
	}
}

func TestResponsesCompletedReusesFinishedItems(t *testing.T) {
	var wire bytes.Buffer
	emitter := newBridgeStreamEmitter(&wire, httptest.NewRecorder(), Responses, "test-model")
	for _, event := range []bridgeStreamEvent{{Kind: "reasoning", Encrypted: "encrypted-state"}, {Kind: "tool_start", ToolKey: "one", ToolID: "call1", ToolName: "lookup"}, {Kind: "tool_delta", ToolKey: "one", Text: `{"q":"test"}`}, {Kind: "text", Text: "answer"}, {Kind: "finish", Stop: "tool_calls"}, {Kind: "done"}} {
		if err := emitter.Emit(event); err != nil {
			t.Fatal(err)
		}
	}
	finished := map[int]any{}
	var completed []any
	err := readSSE(strings.NewReader(wire.String()), func(name, data string) error {
		var event map[string]any
		if err := json.Unmarshal([]byte(data), &event); err != nil {
			return err
		}
		if name == "response.output_item.done" {
			finished[int(event["output_index"].(float64))] = event["item"]
		}
		if name == "response.completed" {
			completed = event["response"].(map[string]any)["output"].([]any)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(completed) != 3 || len(finished) != 3 {
		t.Fatalf("missing output items: %s", wire.String())
	}
	for index, item := range completed {
		if !reflect.DeepEqual(item, finished[index]) {
			t.Fatalf("completed item %d changed identity/content", index)
		}
	}
	if completed[0].(map[string]any)["encrypted_content"] != "encrypted-state" {
		t.Fatal("encrypted reasoning lost")
	}
}

func TestCacheUnknownAndObservedZeroRemainDistinct(t *testing.T) {
	for _, target := range []Protocol{Chat, Responses, Anthropic} {
		for _, known := range []bool{false, true} {
			response := bridgeResponse{Usage: Usage{Input: 10, Output: 2, Total: 12, CachedKnown: known}}
			doc := encodeBridgeResponse(target, response)
			usage := doc["usage"].(map[string]any)
			// Every detail object here is optional and describes an observation.
			// An unreported count omits the object instead of claiming zero:
			// Codex decodes the Responses detail objects as complete structures
			// and rejects one without cached_tokens.
			container, key := "prompt_tokens_details", "cached_tokens"
			switch target {
			case Anthropic:
				container, key = "", "cache_read_input_tokens"
			case Responses:
				container = "input_tokens_details"
			}
			var cached any
			if container == "" {
				cached = usage[key]
			} else {
				details, present := usage[container].(map[string]any)
				if present != known {
					t.Fatalf("%s cache known=%v, details=%v", target, known, usage[container])
				}
				cached = details[key]
			}
			if (cached != nil) != known {
				t.Fatalf("%s cached known=%v, value=%v", target, known, cached)
			}
		}
	}
}

// Preserve reversible namespace/custom lowering; skip unavailable optional tools.
func TestConvertRequestSkipsOnlyUnavailableOptionalTools(t *testing.T) {
	body := map[string]any{"model": "trae/m", "input": "hi", "tools": []any{
		map[string]any{"type": "namespace", "name": "files", "tools": []any{map[string]any{"type": "function", "name": "read", "parameters": map[string]any{"type": "object"}}}},
		map[string]any{"type": "custom", "name": "apply_patch"},
		map[string]any{"type": "web_search"},
	}, "tool_choice": "auto"}
	prepared, custom, namespace, err := PrepareClientTools(body)
	if err != nil || !custom["apply_patch"] || len(namespace) != 1 {
		t.Fatal("client lowering failed", err)
	}
	out, err := ConvertRequest(Responses, Chat, prepared)
	if err != nil || len(jsonutil.SliceAt(out, "tools")) != 2 {
		t.Fatal("converted tools lost", out, err)
	}
	if len(jsonutil.SliceAt(body, "tools")) != 3 {
		t.Fatal("caller tools mutated")
	}
	for _, choice := range []any{"required", map[string]any{"type": "web_search"}, map[string]any{"type": "function", "name": "missing"}} {
		bad := map[string]any{"input": "hi", "tools": []any{map[string]any{"type": "web_search"}}, "tool_choice": choice}
		if _, err := ConvertRequest(Responses, Chat, bad); err == nil {
			t.Fatal("forced unavailable tool silently discarded", choice)
		}
	}
	for _, tool := range []any{nil, map[string]any{"name": "missing-type"}, map[string]any{"type": "custom", "name": "raw"}} {
		if _, err := ConvertRequest(Responses, Chat, map[string]any{"input": "hi", "tools": []any{tool}}); err == nil {
			t.Fatal("unprepared/malformed tool discarded", tool)
		}
	}
}

// Codex aborts the whole turn with "failed to parse ResponseCompleted: missing
// field `cached_tokens`" when Responses usage carries an empty
// input_tokens_details, which is exactly what an upstream without cache
// reporting (Trae) used to produce. Unreported detail objects must be absent.
func TestResponsesUsageOmitsUnreportedDetails(t *testing.T) {
	doc := encodeBridgeResponse(Responses, bridgeResponse{Usage: Usage{Input: 5, Output: 2, Total: 7}})
	usage := doc["usage"].(map[string]any)
	if _, present := usage["input_tokens_details"]; present {
		t.Fatalf("empty input_tokens_details emitted: %v", usage)
	}
	if _, present := usage["output_tokens_details"]; present {
		t.Fatalf("unreported reasoning detail emitted: %v", usage)
	}
	if usage["input_tokens"] != 5 || usage["output_tokens"] != 2 || usage["total_tokens"] != 7 {
		t.Fatalf("token totals changed: %v", usage)
	}

	observed := encodeBridgeResponse(Responses, bridgeResponse{Usage: Usage{Input: 5, Output: 2, Total: 7, CachedKnown: true, ReasoningKnown: true}})
	observedUsage := observed["usage"].(map[string]any)
	if observedUsage["input_tokens_details"].(map[string]any)["cached_tokens"] != 0 {
		t.Fatalf("observed zero cache dropped: %v", observedUsage)
	}
	if observedUsage["output_tokens_details"].(map[string]any)["reasoning_tokens"] != 0 {
		t.Fatalf("observed zero reasoning dropped: %v", observedUsage)
	}
}

func TestSplitCacheCreationAcrossProtocols(t *testing.T) {
	for _, tc := range []struct {
		total string
		want  int
	}{{"", 7}, {`,"cache_creation_input_tokens":12`, 12}, {`,"cache_creation_input_tokens":0`, 0}} {
		wire := "data: " + `{"type":"message_start","message":{"id":"m","usage":{"input_tokens":10,"cache_creation":{"ephemeral_5m_input_tokens":3}}}}` + "\n\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2,"cache_creation":{"ephemeral_1h_input_tokens":4}` + tc.total + `}}` + "\n\ndata: " + `{"type":"message_stop"}` + "\n\n"
		var w = httptest.NewRecorder()
		u, known, err := TranscodeStream(t.Context(), w, strings.NewReader(wire), Anthropic, Responses, "test")
		if err != nil || !known || u.Input != 10+tc.want || u.Total != 12+tc.want || !u.CacheCreationKnown || u.CacheCreation != tc.want {
			t.Fatal(tc, u, err)
		}
		doc, after, _, err := CollapseStreamWithUsageContext(t.Context(), strings.NewReader(w.Body.String()), Responses, "test")
		if err != nil {
			t.Fatal(err)
		}
		var resp map[string]any
		if err = json.Unmarshal(doc, &resp); err != nil {
			t.Fatal(err)
		}
		usage := jsonutil.MapAt(resp, "usage")
		if after.Total != u.Total || usage["input_tokens_details"] != nil || usage["cache_creation_input_tokens"] != float64(tc.want) || !reflect.DeepEqual(usage["cache_creation"], map[string]any{"ephemeral_5m_input_tokens": 3.0, "ephemeral_1h_input_tokens": 4.0}) {
			t.Fatal(tc, usage)
		}
		chat, err := ConvertResponse(Responses, Chat, doc)
		if err != nil {
			t.Fatal(err)
		}
		native, err := ConvertResponse(Chat, Anthropic, chat)
		if err != nil {
			t.Fatal(err)
		}
		var n map[string]any
		_ = json.Unmarshal(native, &n)
		nu := jsonutil.MapAt(n, "usage")
		if nu["input_tokens"] != 10.0 || nu["cache_creation_input_tokens"] != float64(tc.want) || !reflect.DeepEqual(nu["cache_creation"], usage["cache_creation"]) {
			t.Fatal(tc, nu)
		}
	}
	wire := "data: " + `{"type":"response.created","response":{"id":"resp","usage":{"input_tokens":10,"input_tokens_details":{"cache_write_tokens":0},"cache_creation":{"ephemeral_5m_input_tokens":4}}}}` + "\n\ndata: " + `{"type":"response.completed","response":{"id":"resp","status":"completed","output":[],"usage":{"output_tokens":2,"cache_creation":{"ephemeral_1h_input_tokens":2}}}}` + "\n\n"
	_, u, known, err := CollapseStreamWithUsageContext(t.Context(), strings.NewReader(wire), Responses, "test")
	if err != nil || !known || !u.CacheCreationKnown || u.CacheCreation != 0 || u.Input != 10 || u.Total != 12 || u.CreationBreakdown.OneHour == nil || u.CreationBreakdown.FiveMinutes == nil {
		t.Fatal("Responses usage lost", u, err)
	}
}

func TestCollapseDoesNotInventMissingUsage(t *testing.T) {
	wire := `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\n" + "data: [DONE]\n\n"
	body, usage, known, err := CollapseStreamWithUsage(strings.NewReader(wire), Chat, "test")
	if err != nil || known {
		t.Fatal("unexpected usage observation", known, err)
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc["usage"]; ok {
		t.Fatal("synthetic usage exposed as observed", string(body))
	}
	if usage.FinishReason != "stop" {
		t.Fatalf("finish lost without usage: %+v", usage)
	}
	for _, target := range []Protocol{Chat, Anthropic, Responses} {
		for _, reason := range []string{"stop", "length", "tool_calls", "content_filter"} {
			stream := strings.Replace(wire, `"finish_reason":"stop"`, `"finish_reason":"`+reason+`"`, 1)
			w := httptest.NewRecorder()
			got, reported, err := TranscodeStream(t.Context(), w, strings.NewReader(stream), Chat, target, "test")
			if err != nil || reported || got.FinishReason != reason {
				t.Fatalf("%s/%s finish=%q known=%v err=%v", target, reason, got.FinishReason, reported, err)
			}
			single, collapsed, reported, err := CollapseStreamWithUsage(strings.NewReader(stream), Chat, "test")
			if err != nil || reported || collapsed.FinishReason != reason {
				t.Fatalf("collapse %s: %+v %v", reason, collapsed, err)
			}
			_ = single
			got, reported = ResponseUsage(Chat, []byte(`{"choices":[{"finish_reason":"`+reason+`"}]}`))
			if reported || got.FinishReason != reason {
				t.Fatalf("response %s: %+v", reason, got)
			}
		}
	}
}

func TestUsageObserverFragmentationAndBufferRelease(t *testing.T) {
	for _, delimiter := range []string{"\n\n", "\r\n\r\n"} {
		frame := `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}` + delimiter
		wire := ":" + strings.Repeat("x", 160<<10) + delimiter + frame + "data: [DONE]" + delimiter
		for _, size := range []int{1, 3, 65536, len(wire)} {
			observer := newStreamUsageObserver(Chat)
			for start := 0; start < len(wire); start += size {
				observer.Write([]byte(wire[start:min(start+size, len(wire))]))
			}
			if !observer.Reported() || !observer.NormalTermination() || observer.ParseError() != nil || observer.usage.Total != 10 {
				t.Fatalf("fragment size %d: usage=%+v normal=%v error=%v", size, observer.usage, observer.normal, observer.parseErr)
			}
			if len(observer.buffer) != 0 || cap(observer.buffer) > 128<<10 {
				t.Fatal("completed oversized frame retained")
			}
			observer.Write([]byte(strings.TrimSuffix(frame, delimiter)))
			observer.Finish()
			if observer.usage.Total != 10 || observer.buffer != nil {
				t.Fatal("unterminated frame counted or retained")
			}
		}
	}
}

func TestStreamingCaptureDoesNotTrimProtocolOutput(t *testing.T) {
	text, reason := strings.Repeat("text", 20000), strings.Repeat("think", 20000)
	for _, target := range []Protocol{Chat, Anthropic, Responses} {
		w := httptest.NewRecorder()
		emitter := newBridgeStreamEmitter(w, w, target, "test")
		for _, e := range []bridgeStreamEvent{{Kind: "text", Text: text}, {Kind: "reasoning", Text: reason}, {Kind: "finish", Stop: "stop"}, {Kind: "done"}} {
			if err := emitter.Emit(e); err != nil {
				t.Fatal(err)
			}
		}
		if !strings.Contains(w.Body.String(), text) || !strings.Contains(w.Body.String(), reason) {
			t.Fatal("protocol content truncated", target)
		}
		want := 0
		if target == Responses {
			want = len(text)
		}
		if emitter.text.Len() != want {
			t.Fatal("unnecessary text retained", target, emitter.text.Len())
		}
	}
	for _, policy := range []provider.LogCapturePolicy{{Enabled: true, Limit: 4}, {Enabled: false, Limit: 4}, {Enabled: true, Limit: 0}} {
		ctx := provider.WithInvocation(context.Background(), provider.Invocation{LogCapture: &policy})
		capture := provider.NewLogCapture(ctx)
		capture.WriteString("中文abc")
		capture.WriteString("later")
		got := capture.String()
		if !utf8.ValidString(got) {
			t.Fatal("UTF8 broken")
		}
		if !policy.Enabled && got != "" {
			t.Fatal("private capture performed")
		}
		if policy.Enabled && policy.Limit == 4 && got != "中" {
			t.Fatal("not a bounded prefix", got)
		}
		if policy.Enabled && policy.Limit == 0 && got != "中文abclater" {
			t.Fatal("explicit unlimited ignored")
		}
	}
}

type streamFlushFailure struct {
	*httptest.ResponseRecorder
	err     error
	flushes int
}

func (w *streamFlushFailure) FlushError() error {
	w.flushes++
	return w.err
}
func TestStreamStopsOnFlushFailureWithObservedUsage(t *testing.T) {
	failure := errors.New("fixture flush failed")
	for _, forward := range []bool{true, false} {
		base := &streamFlushFailure{ResponseRecorder: httptest.NewRecorder(), err: failure}
		base.Header().Set("Content-Type", "text/event-stream")
		reader := &terminalOnlyReader{wire: `data: {"id":"fixture","choices":[{"delta":{"content":"answer"}}],"usage":{"prompt_tokens":12,"completion_tokens":7}}` + "\n\n"}
		var usage Usage
		var known bool
		var err error
		if forward {
			usage, known, err = ForwardStream(t.Context(), base, reader, Chat, "fixture")
		} else {
			usage, known, err = TranscodeStream(t.Context(), NewCustomToolWriter(base, nil, 0), reader, Chat, Responses, "fixture")
		}
		if !errors.Is(err, failure) || !known || usage.Input != 12 || usage.Output != 7 || reader.reads != 1 || base.flushes != 1 {
			t.Fatal(forward, usage, known, err, reader.reads, base.flushes)
		}
		if strings.Contains(base.Body.String(), "upstream_error") {
			t.Fatal("delivery failure mislabeled as upstream", base.Body.String())
		}
	}
}

func TestAnthropicReasoningEnvelopeRoundTrip(t *testing.T) {
	blocks := []any{
		map[string]any{"type": "thinking", "thinking": "first", "signature": "sig-first", "cache_control": map[string]any{"type": "ephemeral"}},
		map[string]any{"type": "thinking", "thinking": "", "signature": "sig-empty"},
		map[string]any{"type": "redacted_thinking", "data": "opaque-native"},
		map[string]any{"type": "tool_use", "id": "call1", "name": "lookup", "input": map[string]any{"q": "business"}},
	}
	native := map[string]any{"id": "msg_native", "type": "message", "role": "assistant", "model": "claude-test", "content": blocks, "stop_reason": "tool_use"}
	raw, _ := json.Marshal(native)
	converted, err := ConvertResponse(Anthropic, Responses, raw)
	if err != nil {
		t.Fatal(err)
	}
	var response map[string]any
	if json.Unmarshal(converted, &response) != nil {
		t.Fatal("invalid output")
	}
	output := response["output"].([]any)
	if len(output) != 4 {
		t.Fatal("native reasoning boundaries lost", string(converted))
	}
	for i := 0; i < 3; i++ {
		item := output[i].(map[string]any)
		sealed, _ := item["encrypted_content"].(string)
		block, ours := OpenAnthropicReasoning(sealed)
		if !ours || !reflect.DeepEqual(block, blocks[i]) {
			t.Fatal("native block did not survive", i, block, blocks[i])
		}
	}
	history := append([]any{map[string]any{"type": "message", "role": "user", "content": "lookup"}}, output...)
	history = append(history, map[string]any{"type": "function_call_output", "call_id": "call1", "output": "result"})
	input := map[string]any{"model": "claude-test", "input": history}
	before, _ := json.Marshal(input)
	restored, err := PrepareRequest(Responses, Anthropic, input, "")
	if err != nil {
		t.Fatal(err)
	}
	msgs := restored["messages"].([]any)
	got := msgs[1].(map[string]any)["content"].([]any)
	if !reflect.DeepEqual(got, blocks) {
		t.Fatal("tool loop or signed blocks changed", got)
	}
	if msgs[2].(map[string]any)["content"].([]any)[0].(map[string]any)["tool_use_id"] != "call1" {
		t.Fatal("tool result detached")
	}
	outbound, err := PrepareRequest(Responses, Responses, input, "")
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(outbound)
	if bytes.Contains(encoded, []byte(anthropicReasoningMark)) || bytes.Contains(encoded, []byte("sig-first")) || bytes.Contains(encoded, []byte("opaque-native")) {
		t.Fatal("gateway envelope escaped to a Responses upstream", string(encoded))
	}
	after, _ := json.Marshal(input)
	if !bytes.Equal(before, after) {
		t.Fatal("input mutated")
	}
	for _, bad := range []string{anthropicReasoningMark + "invalid", anthropicReasoningMark + base64.StdEncoding.EncodeToString([]byte(`{"type":"tool_use","name":"unexpected"}`))} {
		body := map[string]any{"model": "claude-test", "input": []any{map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "readable"}}, "encrypted_content": bad}}}
		out, err := ConvertRequest(Responses, Anthropic, body)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(out)
		if bytes.Contains(raw, []byte("redacted_thinking")) || bytes.Contains(raw, []byte("unexpected")) || !bytes.Contains(raw, []byte("readable")) {
			t.Fatal("invalid envelope was treated as native state", string(raw))
		}
	}
}

func TestForeignResponsesCiphertextIsNotAnthropicThinking(t *testing.T) {
	raw := []byte(`{"id":"resp1","object":"response","status":"completed","output":[{"type":"reasoning","id":"rs1","summary":[{"type":"summary_text","text":"readable"}],"encrypted_content":"foreign-ciphertext"},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]}`)
	converted, err := ConvertResponse(Responses, Anthropic, raw)
	if err != nil || bytes.Contains(converted, []byte("foreign-ciphertext")) || bytes.Contains(converted, []byte("redacted_thinking")) || !bytes.Contains(converted, []byte("readable")) {
		t.Fatal(string(converted), err)
	}
	wire := "data: " + `{"type":"response.completed","response":` + string(raw) + "}\n\n"
	rec := httptest.NewRecorder()
	if err := transcodeStream(rec, strings.NewReader(wire), Responses, Anthropic, "claude-test"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(rec.Body.String(), "foreign-ciphertext") || strings.Contains(rec.Body.String(), "redacted_thinking") || !strings.Contains(rec.Body.String(), "readable") {
		t.Fatal("foreign seal reached Messages stream", rec.Body.String())
	}
	native, err := ConvertResponse(Responses, Responses, raw)
	if err != nil || !bytes.Equal(native, raw) {
		t.Fatal("native ciphertext changed")
	}
}

func TestAnthropicReasoningStreamBoundariesAndSeals(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"id":"msg1","model":"claude-test"}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"first"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig-"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"one"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":"","signature":"sig-empty"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"redacted_thinking","data":"native-opaque"}}`,
		`{"type":"content_block_stop","index":2}`,
		`{"type":"content_block_start","index":3,"content_block":{"type":"text","text":"answer"}}`,
		`{"type":"content_block_stop","index":3}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
		`{"type":"message_stop"}`,
	}
	wire := ""
	for _, event := range events {
		wire += "data: " + event + "\n\n"
	}
	collapsed, err := CollapseStream(strings.NewReader(wire), Anthropic, "claude-test")
	if err != nil {
		t.Fatal(err)
	}
	var original map[string]any
	json.Unmarshal(collapsed, &original)
	if len(original["content"].([]any)) != 4 {
		t.Fatal("native collapse merged blocks", string(collapsed))
	}
	recorder := httptest.NewRecorder()
	if err := transcodeStream(recorder, strings.NewReader(wire), Anthropic, Responses, "claude-test"); err != nil {
		t.Fatal(err)
	}
	response, err := CollapseStream(strings.NewReader(recorder.Body.String()), Responses, "claude-test")
	if err != nil {
		t.Fatal(err)
	}
	restored, err := ConvertResponse(Responses, Anthropic, response)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	json.Unmarshal(restored, &got)
	if !reflect.DeepEqual(got["content"], original["content"]) {
		t.Fatal("stream seal round trip changed blocks", string(restored), string(collapsed))
	}
	terminalOnly := "data: " + `{"type":"response.completed","response":` + string(response) + "}\n\n"
	rec := httptest.NewRecorder()
	if err := transcodeStream(rec, strings.NewReader(terminalOnly), Responses, Anthropic, "claude-test"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec.Body.String(), "sig-one") || !strings.Contains(rec.Body.String(), "native-opaque") {
		t.Fatal("terminal-only sealed state lost", rec.Body.String())
	}
}

func TestSealedThinkingSummaryCannotReplaceSignedText(t *testing.T) {
	sealed := SealAnthropicReasoning(map[string]any{"type": "thinking", "thinking": "original signed text", "signature": "signature-for-original"})
	item := map[string]any{"id": "rs_sealed", "type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "short display"}}, "encrypted_content": sealed}
	raw, _ := json.Marshal(item)
	wire := "data: " + `{"type":"response.reasoning_summary_text.delta","item_id":"rs_sealed","delta":"short display"}` + "\n\n" +
		"data: " + `{"type":"response.output_item.done","item":` + string(raw) + "}\n\n" +
		"data: " + `{"type":"response.completed","response":{"status":"completed"}}` + "\n\n"
	for _, target := range []Protocol{Anthropic, Responses} {
		rec := httptest.NewRecorder()
		if err := transcodeStream(rec, strings.NewReader(wire), Responses, target, "claude-test"); err != nil {
			t.Fatal(err)
		}
		doc, err := CollapseStream(strings.NewReader(rec.Body.String()), target, "claude-test")
		if err != nil {
			t.Fatal(err)
		}
		if target == Responses {
			doc, err = ConvertResponse(Responses, Anthropic, doc)
			if err != nil {
				t.Fatal(err)
			}
		}
		var response map[string]any
		json.Unmarshal(doc, &response)
		found := false
		for _, raw := range response["content"].([]any) {
			block := raw.(map[string]any)
			if block["signature"] == "signature-for-original" {
				found = true
				if block["thinking"] != "original signed text" {
					t.Fatal("display summary replaced signed text", string(doc))
				}
			}
		}
		if !found {
			t.Fatal("original signed block missing", string(doc))
		}
	}
}

func TestResponsesSummaryParagraphsInCrossProtocolReplies(t *testing.T) {
	for _, boundary := range []string{"event", "index"} {
		t.Run(boundary, func(t *testing.T) {
			item := `{"type":"reasoning","id":"r1","summary":[{"text":"First."},{"text":""},{"text":"Second."}]}`
			other := `{"type":"reasoning","id":"r2","summary":[{"text":"Another."}]}`
			reply := `{"id":"resp_fixture","status":"completed","output":[` + item + "," + other + "]}"
			parser := bridgeStreamParser{protocol: Responses, responseReasoning: map[string]bool{}}
			var reasoning []string
			add := func(event string) {
				t.Helper()
				events, err := parser.Parse("", event)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range events {
					if e.Kind == "reasoning" || e.Kind == "reasoning_state" && e.Text != "" {
						reasoning = append(reasoning, e.Text)
					}
				}
			}
			add(`{"type":"response.reasoning_summary_text.delta","item_id":"r1","summary_index":0,"delta":"First"}`)
			add(`{"type":"response.reasoning_summary_text.delta","item_id":"r1","summary_index":0,"delta":"."}`)
			if boundary == "event" {
				add(`{"type":"response.reasoning_summary_part.added","item_id":"r1"}`)
				add(`{"type":"response.reasoning_summary_text.delta","item_id":"r1","delta":""}`)
				add(`{"type":"response.reasoning_summary_part.added","item_id":"r1"}`)
				add(`{"type":"response.reasoning_summary_text.delta","item_id":"r1","delta":"Second."}`)
			} else {
				add(`{"type":"response.reasoning_summary_text.delta","item_id":"r1","summary_index":1,"delta":""}`)
				add(`{"type":"response.reasoning_summary_text.delta","item_id":"r1","summary_index":2,"delta":"Second."}`)
			}
			add(`{"type":"response.output_item.done","item":` + item + "}")
			add(`{"type":"response.reasoning_summary_text.delta","item_id":"r2","summary_index":0,"delta":"Another."}`)
			add(`{"type":"response.completed","response":` + reply + "}")
			if len(reasoning) != 4 || reasoning[0]+reasoning[1]+reasoning[2] != "First.\n\nSecond." || reasoning[3] != "Another." {
				t.Fatalf("paragraph or item boundary lost: %q", reasoning)
			}
			for _, target := range []Protocol{Chat, Anthropic} {
				out, err := ConvertResponse(Responses, target, []byte(reply))
				if err != nil || !bytes.Contains(out, []byte(`First.\n\nSecond.`)) {
					t.Fatalf("non-streaming %s: %s, %v", target, out, err)
				}
			}
			out, err := ConvertResponse(Responses, Responses, []byte(reply))
			if err != nil || !bytes.Equal(out, []byte(reply)) {
				t.Fatal("changed native Responses parts", err)
			}
		})
	}
}

func TestTranslatedResponsesCustomCallInput(t *testing.T) {
	a := `{"type":"custom_tool_call","id":"a","call_id":"call_a","namespace":"sample","name":"first","input":"line\n\u4e2d"}`
	b := `{"type":"custom_tool_call","id":"b","call_id":"call_b","name":"second","input":"quote \""}`
	var wire strings.Builder
	for _, frame := range []string{
		`{"type":"response.output_item.added","output_index":0,"item":` + a + `}`,
		`{"type":"response.output_item.added","output_index":1,"item":` + b + `}`,
		`{"type":"response.custom_tool_call_input.delta","item_id":"b","delta":"quote "}`,
		`{"type":"response.custom_tool_call_input.delta","output_index":0,"item_id":"different","delta":"line\n"}`,
		`{"type":"response.custom_tool_call_input.delta","item_id":"b","delta":"\""}`,
		`{"type":"response.custom_tool_call_input.delta","item_id":"a","delta":"中"}`,
		`{"type":"response.custom_tool_call_input.done","item_id":"b","input":"quote \""}`,
		`{"type":"response.output_item.done","output_index":0,"item":` + a + `}`,
		`{"type":"response.completed","response":{"status":"completed","output":[` + a + "," + b + `]}}`,
	} {
		wire.WriteString("data: " + frame + "\n\n")
	}
	w := httptest.NewRecorder()
	if _, _, err := TranscodeStream(t.Context(), w, strings.NewReader(wire.String()), Responses, Chat, "model"); err != nil {
		t.Fatal(err, w.Body.String())
	}
	streamed, err := CollapseStream(strings.NewReader(w.Body.String()), Chat, "model")
	if err != nil {
		t.Fatal(err)
	}
	whole, err := ConvertResponse(Responses, Chat, []byte(`{"status":"completed","output":[`+a+","+b+`]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range [][]byte{streamed, whole} {
		var doc struct {
			Choices []struct {
				Finish  string `json:"finish_reason"`
				Message struct {
					Tools []struct {
						ID       string
						Function struct{ Name, Arguments string }
					} `json:"tool_calls"`
				}
			}
		}
		if err := json.Unmarshal(raw, &doc); err != nil || len(doc.Choices) != 1 || doc.Choices[0].Finish != "tool_calls" {
			t.Fatal(string(raw), err)
		}
		calls := doc.Choices[0].Message.Tools
		if len(calls) != 2 {
			t.Fatal(string(raw))
		}
		if calls[0].ID == "call_b" {
			calls[0], calls[1] = calls[1], calls[0]
		}
		if calls[0].ID != "call_a" || calls[1].ID != "call_b" || calls[0].Function.Name != "sample__first" || calls[1].Function.Name != "second" ||
			calls[0].Function.Arguments != `{"input":"line\n中"}` || calls[1].Function.Arguments != `{"input":"quote \""}` {
			t.Fatal(string(raw))
		}
	}
	refusal := "data: " + `{"type":"response.completed","response":{"output":[{"type":"shell_call"}]}}` + "\n\n"
	w = httptest.NewRecorder()
	if _, _, err := TranscodeStream(t.Context(), w, strings.NewReader(refusal), Responses, Chat, "m"); err == nil || strings.Contains(w.Body.String(), `"finish_reason":"stop"`) {
		t.Fatal(w.Body.String(), err)
	}
}

func TestRelayedStreamRecordsLateRateLimit(t *testing.T) {
	ctx, timing := streamwatch.WithTiming(t.Context())
	streamwatch.StartAttempt(ctx)
	streamwatch.AttemptHeaders(ctx, 200)
	frame := "data: " + `{"type":"response.failed","response":{"error":{"code":"rate_limit_exceeded","message":"busy"}}}` + "\n\n"
	w := httptest.NewRecorder()
	_, _, err := ForwardStream(ctx, w, strings.NewReader(frame), Responses, "model")
	snapshot := timing.Snapshot()
	if err == nil || w.Code != 200 || w.Body.String() != frame || snapshot.StreamErrorStatus != 429 || snapshot.Upstream429 != 1 ||
		len(snapshot.AttemptStages) != 1 || snapshot.AttemptStages[0].HTTPStatus != 200 || snapshot.AttemptStages[0].StreamErrorStatus != 429 {
		t.Fatal(err, w.Code, w.Body.String(), snapshot)
	}
}

func TestTranslatedStreamPreservesErrorCodeAndStatus(t *testing.T) {
	for _, sample := range []struct {
		from   Protocol
		event  string
		data   string
		status string
	}{
		{Anthropic, "error", `{"type":"error","error":{"type":"rate_limit_error","code":"rate_limit_exceeded","status":429,"message":"busy"}}`, "429"},
		{Responses, "error", `{"type":"error","code":"rate_limit_exceeded","message":"busy"}`, "429"},
		{Responses, "response.failed", `{"type":"response.failed","status":503,"response":{"error":{"code":"rate_limit_exceeded","message":"busy"}}}`, "503"},
		{Chat, "", `{"error":{"code":"rate_limit_exceeded","status":429,"message":"busy"}}`, "429"},
	} {
		wire := "event: " + sample.event + "\ndata: " + sample.data + "\n\n"
		for _, to := range []Protocol{Chat, Anthropic, Responses} {
			w := httptest.NewRecorder()
			err := transcodeStream(w, strings.NewReader(wire), sample.from, to, "sample")
			got := w.Body.String()
			if err == nil || !strings.Contains(got, `"code":"rate_limit_exceeded"`) || !strings.Contains(got, `"status":`+sample.status) || !strings.Contains(got, `"message":"busy"`) {
				t.Fatalf("%s %s to %s: %s (%v)", sample.from, sample.event, to, got, err)
			}
		}
	}
	if canonicalChatStop("content-filter") != "content_filter" ||
		anthropicStop(canonicalAnthropicStop("content-filter")) != "refusal" ||
		canonicalResponsesIncomplete("content-filter") != "content_filter" {
		t.Fatal("lost content filter reason")
	}
}

func TestToolCallIndexesSeparateReusedSourceIndexes(t *testing.T) {
	var indexes ToolCallIndexes
	for _, step := range []struct {
		source int
		id     string
		want   int
	}{{0, "a", 0}, {0, "b", 1}, {0, "", 1}, {0, "a", 0}, {1, "c", 2}, {1, "", 2}, {2, "c", 2}} {
		if got := indexes.Resolve(0, step.source, step.id); got != step.want {
			t.Fatalf("%+v: %d", step, got)
		}
	}
	malformed := []any{map[string]any{"index": -1, "id": "x"}, map[string]any{"index": 0.5, "id": "y"}}
	if indexes.NormalizeTools(0, malformed) {
		t.Fatal("invalid index silently accepted")
	}
}

func TestToolIndexesStartAtZeroPerChoice(t *testing.T) {
	var tracker ToolCallIndexes
	for _, s := range []struct {
		choice, index int
		id            string
		want          int
	}{{0, 1, "a", 0}, {0, 1, "", 0}, {0, 1, "b", 1}, {0, 2, "c", 2}, {1, 9, "d", 0}, {1, 9, "", 0}, {0, 1, "a", 0}} {
		if got := tracker.Resolve(s.choice, s.index, s.id); got != s.want {
			t.Fatalf("%+v got %d", s, got)
		}
	}
}

func TestChatUsageRepairsOnlyReportedAliases(t *testing.T) {
	u := map[string]any{"prompt_tokens": 8192, "completion_tokens": 10, "cached_tokens": 0, "prompt_tokens_details": map[string]any{"cached_tokens": 4096}}
	out := tokenusage.ChatUsage(u)
	if out["cached_tokens"] != 4096 || u["cached_tokens"] != 0 || tokenusage.ChatUsage(out) != nil {
		t.Fatal(out, u)
	}
	if _, ok := out["cache_read_input_tokens"]; ok {
		t.Fatal("invented alias")
	}
	u["cache_read_input_tokens"] = 0
	out = tokenusage.ChatUsage(u)
	if out["cached_tokens"] != 4096 || out["cache_read_input_tokens"] != 4096 {
		t.Fatal(out)
	}
}

func TestAlternateCacheFieldsRoundTripWithoutInventedUsage(t *testing.T) {
	for _, field := range []string{"cached_tokens", "num_cached_tokens"} {
		u := map[string]any{"prompt_tokens": float64(20), "completion_tokens": float64(2), field: float64(12), "prompt_tokens_details": map[string]any{"cached_tokens": float64(0), "vendor_detail": "keep"}}
		out := tokenusage.ChatUsage(u)
		if out == nil || out["prompt_tokens_details"].(map[string]any)["cached_tokens"] != 12 || u["prompt_tokens_details"].(map[string]any)["cached_tokens"] != float64(0) {
			t.Fatal("alias lost or original changed", out)
		}
		if tokenusage.ChatUsage(out) != nil {
			t.Fatal("normalization not idempotent")
		}
		usage := decodeOpenAIUsage(u)
		if usage.Cached != 12 || !usage.CachedKnown || usage.Input != 20 {
			t.Fatal("incorrect counts", usage)
		}
		for _, bad := range []any{float64(21), float64(-1), "12", nil} {
			u[field] = bad
			delete(u, "prompt_tokens_details")
			if tokenusage.ChatUsage(u) != nil {
				t.Fatal("invalid alias projected", bad)
			}
		}
	}
}

func TestTextToolCallsMatchUpstreamWithoutEatingExamples(t *testing.T) {
	valid := `{"tool_calls":[{"name":"unlisted","arguments":{"n":9007199254740993}},{"function":{"name":"second","arguments":"{\"x\":\"ok\"}"}}]}`
	for _, width := range []int{1, 3, 9999} {
		var p TextToolParser
		var calls []any
		var text strings.Builder
		input := "before\n" + valid
		for pos := 0; pos < len(input); pos += width {
			parts, err := p.Feed(input[pos:min(pos+width, len(input))], false)
			if err != nil {
				t.Fatal(width, err)
			}
			for _, part := range parts {
				text.WriteString(part.Text)
				calls = append(calls, part.Calls...)
			}
		}
		parts, err := p.Feed("", true)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range parts {
			text.WriteString(part.Text)
			calls = append(calls, part.Calls...)
		}
		if len(calls) != 2 || text.String() != "before\n" || !p.Seen {
			t.Fatal(width, text.String(), calls)
		}
		if !strings.Contains(calls[0].(map[string]any)["function"].(map[string]any)["arguments"].(string), "9007199254740993") {
			t.Fatal("rounded arguments")
		}
	}
	for _, input := range []string{"example " + valid, "```json\n" + valid + "\n```", "`" + valid + "`", `{"other":1,"tool_calls":[]}`, `{"tool_calls":[]}`} {
		var p TextToolParser
		var out strings.Builder
		for _, b := range []byte(input) {
			parts, err := p.Feed(string([]byte{b}), false)
			if err != nil {
				t.Fatal(err)
			}
			for _, part := range parts {
				if len(part.Calls) > 0 {
					t.Fatal("example became tool", input)
				}
				out.WriteString(part.Text)
			}
		}
		parts, err := p.Feed("", true)
		if err != nil {
			t.Fatal(err)
		}
		for _, part := range parts {
			out.WriteString(part.Text)
		}
		if out.String() != input {
			t.Fatal("text changed", input, out.String())
		}
	}
	for _, input := range []string{`{"tool_calls":[`, `{"tool_calls":[{"name":"x","arguments":"bad"}]}`, `{"tool_calls":[{"arguments":{}}]}`, `{"tool_calls":[{"name":"outer","arguments":{},"function":{"name":"inner"}}]}`} {
		var p TextToolParser
		if _, err := p.Feed(input, true); err == nil {
			t.Fatal("malformed call accepted", input)
		}
	}
}

func TestPDFDataURIConversionPreservesBytes(t *testing.T) {
	input := map[string]any{"model": "m", "messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "file", "file": map[string]any{"file_data": "data:application/pdf;base64,JVBERi0="}}}}}}
	a, err := ConvertRequest(Chat, Anthropic, input)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(a)
	if !bytes.Contains(raw, []byte(`"media_type":"application/pdf"`)) || !bytes.Contains(raw, []byte(`"data":"JVBERi0="`)) {
		t.Fatal(string(raw))
	}
	b, err := ConvertRequest(Anthropic, Responses, a)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(b)
	if !bytes.Contains(raw, []byte(`"filename":"document.pdf"`)) || !bytes.Contains(raw, []byte(`"file_data":"data:application/pdf;base64,JVBERi0="`)) {
		t.Fatal(string(raw))
	}
	input["messages"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)["file"].(map[string]any)["file_data"] = "data:application/octet-stream;base64,AA=="
	if _, err := ConvertRequest(Chat, Anthropic, input); err == nil {
		t.Fatal("unknown binary silently accepted")
	}
}
func TestForeignResponseIDRecoveryPreservesToolContract(t *testing.T) {
	rejection := []byte(`{"error":{"message":"Item was created under a different API resource"}}`)
	body := []byte(`{"store":false,"input":[{"type":"function_call","id":"old","call_id":"call","name":"f","arguments":"{\"n\":9007199254740993}"},{"type":"reasoning","id":"ref"},{"type":"reasoning","id":"sealed","encrypted_content":"cipher"},{"type":"function_call_output","call_id":"call","output":"ok"}]}`)
	got, changed := RecoverResponseIDs(body, rejection, 400)
	if !changed || bytes.Contains(got, []byte(`"id":`)) || !bytes.Contains(got, []byte(`"call_id":"call"`)) || !bytes.Contains(got, []byte("9007199254740993")) || !bytes.Contains(got, []byte(`"encrypted_content":"cipher"`)) {
		t.Fatal(string(got), changed)
	}
	for _, b := range []string{`{"input":[{"type":"message","id":"one","role":"user"}]}`, `{"previous_response_id":"resp","input":[{"id":"old","role":"assistant"},{"role":"user"}]}`} {
		if _, changed := RecoverResponseIDs([]byte(b), rejection, 400); changed {
			t.Fatal("unsafe recovery", b)
		}
	}
	if _, changed := RecoverResponseIDs(body, []byte(`{"error":{"message":"permission denied"}}`), 400); changed {
		t.Fatal("unrelated error recovered")
	}
}

func TestEmptyProbeKeepsTerminalOnlyResponseOutput(t *testing.T) {
	for _, out := range []string{`[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer"}]}]`, `[{"type":"reasoning","encrypted_content":"opaque"}]`} {
		probe := NewEmptyReplyProbe(Responses)
		probe.Observe([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"r\",\"status\":\"completed\",\"output\":" + out + "}}\n\n"))
		if probe.Empty || !probe.Ready {
			t.Fatal("terminal output treated as empty", out, probe)
		}
	}
}

func TestThinkingDisplayOnlyGoesToClaudeMessages(t *testing.T) {
	for _, tc := range []struct {
		model string
		keep  bool
	}{{"glm-5.3", false}, {"kimi-k3.1-pro", false}, {"deepseek-v4.1-flash", false}, {"claude-sonnet-4-5", true}, {"vendor/Claude-Opus-5.5", true}, {"anthropic/opus-4-7", true}, {"sonnet-4-5", true}, {"haiku-4-5", true}, {"", true}} {
		model, keep := tc.model, tc.keep
		for _, mode := range []string{"enabled", "adaptive"} {
			body := map[string]any{"model": model, "max_tokens": 8192, "thinking": map[string]any{"type": mode, "budget_tokens": float64(1024), "display": "summarized", "extension": "keep"}, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
			before, _ := json.Marshal(body)
			for _, prepare := range []func(Protocol, Protocol, map[string]any, string) (map[string]any, error){PrepareRequest, PrepareNormalizedRequest} {
				out, err := prepare(Anthropic, Anthropic, body, "https://example.test/v1/messages")
				if err != nil {
					t.Fatal(err)
				}
				thought := out["thinking"].(map[string]any)
				if (thought["display"] != nil) != keep || thought["type"] != mode || thought["budget_tokens"] != float64(1024) || thought["extension"] != "keep" {
					t.Fatal("thinking contract changed", model, thought)
				}
				after, _ := json.Marshal(body)
				if !bytes.Equal(before, after) {
					t.Fatal("original body mutated")
				}
			}
		}
	}
}

func TestResponsesInstructionOrderAndStrictDefaults(t *testing.T) {
	for _, from := range []Protocol{Chat, Anthropic} {
		body := map[string]any{"model": "m", "messages": []any{
			map[string]any{"role": "system", "content": "initial"},
			map[string]any{"role": "user", "content": "question"},
			map[string]any{"role": "system", "content": "hook"},
			map[string]any{"role": "developer", "content": "new mode"},
			map[string]any{"role": "assistant", "content": "answer"},
		}}
		before, _ := json.Marshal(body)
		got, err := ConvertRequest(from, Responses, body)
		if err != nil {
			t.Fatal(err)
		}
		items := got["input"].([]any)
		if len(items) != 4 {
			t.Fatalf("%s wrong history: %v", from, got)
		}
		for i, role := range []string{"user", "developer", "developer", "assistant"} {
			item := items[i].(map[string]any)
			if item["role"] != role {
				t.Fatalf("%s wrong role/order: %v", from, items)
			}
		}
		after, _ := json.Marshal(body)
		if !bytes.Equal(before, after) {
			t.Fatal("mutated caller messages")
		}
	}
	for _, strict := range []any{nil, false, true} {
		schema := map[string]any{"name": "answer", "schema": map[string]any{"type": "object"}}
		if strict != nil {
			schema["strict"] = strict
		}
		body := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}, "response_format": map[string]any{"type": "json_schema", "json_schema": schema}}
		out, err := ConvertRequest(Chat, Responses, body)
		if err != nil {
			t.Fatal(err)
		}
		value := out["text"].(map[string]any)["format"].(map[string]any)["strict"]
		expected := strict
		if strict == nil {
			expected = false
		}
		if value != expected {
			t.Fatalf("strict=%v got %v", strict, value)
		}
		if strict == nil {
			if _, changed := schema["strict"]; changed {
				t.Fatal("mutated caller schema")
			}
		}
	}
}

func TestResponsesAssistantBlocksStayInOneTurn(t *testing.T) {
	body := map[string]any{"model": "m", "input": []any{
		map[string]any{"role": "user", "content": "question"},
		map[string]any{"type": "reasoning", "summary": []any{map[string]any{"type": "summary_text", "text": "plan"}}},
		map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": "Checking"}}},
		map[string]any{"type": "function_call", "call_id": "a", "name": "lookup", "arguments": "{\"n\":1}"},
		map[string]any{"type": "function_call", "call_id": "b", "name": "lookup", "arguments": "{\"n\":2}"},
		map[string]any{"type": "function_call_output", "call_id": "a", "output": "first"},
		map[string]any{"type": "function_call_output", "call_id": "b", "output": "second"},
		map[string]any{"role": "user", "content": "next"},
	}}
	before, _ := json.Marshal(body)
	for _, target := range []Protocol{Chat, Anthropic} {
		out, err := ConvertRequest(Responses, target, body)
		if err != nil {
			t.Fatal(target, err)
		}
		assistant := 0
		for _, raw := range out["messages"].([]any) {
			message := raw.(map[string]any)
			if message["role"] != "assistant" {
				continue
			}
			assistant++
			if target == Chat {
				if message["content"] != "Checking" || len(message["tool_calls"].([]any)) != 2 || message["reasoning_content"] != "plan" {
					t.Fatal(message)
				}
			} else {
				calls := 0
				for _, rawBlock := range message["content"].([]any) {
					block := rawBlock.(map[string]any)
					if block["type"] == "tool_use" {
						calls++
					}
				}
				if calls != 2 {
					t.Fatal(message)
				}
			}
		}
		if assistant != 1 {
			t.Fatal("split assistant turn", target, assistant)
		}
	}
	after, _ := json.Marshal(body)
	if !bytes.Equal(before, after) {
		t.Fatal("mutated input")
	}
}

func TestEmptyChatRequiresContentOrFinish(t *testing.T) {
	for _, delta := range []string{`{"role":"assistant"}`, `{"content":"OK"}`, `{"reasoning":"think"}`, `{"refusal":"no"}`, `{"reasoning_details":[{"text":"think"}]}`, `{"tool_calls":[{"index":0,"id":"c","function":{"name":"run"}}]}`, `{"function_call":{"name":"run","arguments":"{}"}}`} {
		wire := "data: {\"choices\":[{\"delta\":" + delta + "}]}\n\ndata: [DONE]\n\n"
		empty := strings.Contains(delta, `"role"`)
		probe := NewEmptyReplyProbe(Chat)
		probe.Observe([]byte(wire))
		if probe.Empty != empty {
			t.Fatal(delta, probe)
		}
		_, _, _, err := CollapseStreamWithUsage(strings.NewReader(wire), Chat, "test")
		if (err != nil) != empty {
			t.Fatal(delta, err)
		}
	}
	for _, stop := range []string{"stop", "length", "content_filter", "tool_calls"} {
		wire := fmt.Sprintf("data: {\"choices\":[{\"delta\":{},\"finish_reason\":%q}]}\n\ndata: [DONE]\n\n", stop)
		if _, err := CollapseStream(strings.NewReader(wire), Chat, "test"); err != nil {
			t.Fatal(stop, err)
		}
	}
}

func TestCollapseResponsesRebuildsDoneItems(t *testing.T) {
	frames := []string{
		`{"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","id":"f","call_id":"c","name":"run","arguments":"{}"}}`,
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"reasoning","id":"r","encrypted_content":"signature","summary":[{"type":"summary_text","text":"think"}]}}`,
		`{"type":"response.output_text.delta","output_index":1,"item_id":"m","content_index":1,"delta":"second"}`,
		`{"type":"response.output_text.delta","output_index":1,"item_id":"m","content_index":0,"delta":"first"}`,
		`{"type":"response.output_item.done","output_index":1,"item":{"type":"message","id":"m","role":"assistant","content":[{"type":"output_text","text":""},{"type":"output_text","text":"authoritative"}]}}`,
		`{"type":"response.output_item.done","output_index":2,"item":{"type":"function_call","id":"f","call_id":"c","name":"run","arguments":"{\"value\":1}"}}`,
		`{"type":"response.output_item.done","output_index":2,"item":{"type":"custom_tool_call","id":"other","call_id":"d","name":"patch","input":"raw patch"}}`,
		`{"type":"response.output_item.done","output_index":3,"item":{"type":"web_search_call","id":"search","status":"completed"}}`,
		`{"type":"response.completed","response":{"id":"resp_native","status":"completed","output":[]}}`,
	}
	var wire strings.Builder
	for _, frame := range frames {
		wire.WriteString("data: " + frame + "\n\n")
	}
	body, err := CollapseStream(strings.NewReader(wire.String()), Responses, "test")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		t.Fatal(string(body))
	}
	output := doc["output"].([]any)
	if len(output) != 5 || doc["id"] != "resp_native" {
		t.Fatal(string(body))
	}
	for i, id := range []string{"r", "m", "f", "other", "search"} {
		if output[i].(map[string]any)["id"] != id {
			t.Fatal(string(body))
		}
	}
	if !strings.Contains(string(body), `"encrypted_content":"signature"`) || !strings.Contains(string(body), `"text":"first"`) || !strings.Contains(string(body), `"text":"authoritative"`) || !strings.Contains(string(body), `"arguments":"{\"value\":1}"`) {
		t.Fatal(string(body))
	}

	doc["output"] = output[:3]
	supported, _ := json.Marshal(doc)
	for _, target := range []Protocol{Chat, Anthropic} {
		converted, err := ConvertResponse(Responses, target, supported)
		if err != nil || !bytes.Contains(converted, []byte("run")) || !bytes.Contains(converted, []byte("authoritative")) {
			t.Fatal(target, string(converted), err)
		}
	}

}

func TestForwardEmptyChatReportsErrorBeforeDone(t *testing.T) {
	wire := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: {\"choices\":[],\"usage\":{\"prompt_tokens\":5}}\n\ndata: [DONE]\n\n"
	w := httptest.NewRecorder()
	usage, known, err := ForwardStream(t.Context(), w, strings.NewReader(wire), Chat, "test")
	if err == nil || !known || usage.Input != 5 || !strings.Contains(w.Body.String(), "empty_response") {
		t.Fatal(w.Body.String(), usage, known, err)
	}
	text := w.Body.String()
	if strings.Index(text, "[DONE]") >= 0 && strings.Index(text, "[DONE]") < strings.Index(text, "empty_response") {
		t.Fatal("error after done", text)
	}
}

func TestResponseItemIDLengthRecoveryDoesNotTouchOtherFields(t *testing.T) {
	body := []byte(`{"store":false,"input":[{"type":"message","id":"valid","role":"user","content":"hello"},{"type":"function_call","id":"long-foreign-id","call_id":"call-a","name":"lookup","arguments":"{\"n\":9007199254740993}"},{"type":"function_call_output","id":"valid-result","call_id":"call-a","output":"result"}]}`)
	rejection := []byte(`{"error":{"message":"Invalid 'input[1].id': string too long. Expected a string with maximum length 64, but got a string with length 484 instead."}}`)
	fixed, ok := RecoverResponseIDs(body, rejection, 400)
	if !ok || bytes.Contains(fixed, []byte("long-foreign-id")) || !bytes.Contains(fixed, []byte("valid-result")) || !bytes.Contains(fixed, []byte("9007199254740993")) || !bytes.Contains(fixed, []byte("call-a")) {
		t.Fatal(string(fixed), ok)
	}
	for _, raw := range []string{`{"error":{"message":"Invalid 'input[1].content': Expected a string with maximum length 64"}}`, `{"error":{"message":"permission denied"}}`, `{"error":{"message":"Invalid 'input[100].id': Expected a string with maximum length 64"}}`} {
		if _, ok := RecoverResponseIDs(body, []byte(raw), 400); ok {
			t.Fatal("unrelated rejection changed request", raw)
		}
	}
	if _, ok := RecoverResponseIDs([]byte(`{"input":[{"type":"reasoning","id":"reference-only"}]}`), []byte(`{"error":{"message":"Invalid 'input[0].id': Expected a string with maximum length 64"}}`), 400); ok {
		t.Fatal("reference-only reasoning silently discarded")
	}
}

func TestPortableCallIDsAndLateInstructions(t *testing.T) {
	long := strings.Repeat("x", 87)
	input := map[string]any{"model": "model", "messages": []any{
		map[string]any{"role": "system", "content": "stable"},
		map[string]any{"role": "user", "content": "question"},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": long, "type": "function", "function": map[string]any{"name": "lookup", "arguments": `{"n":9007199254740993}`}}}},
		map[string]any{"role": "tool", "tool_call_id": long, "content": "unchanged " + long},
		map[string]any{"role": "system", "content": "late"},
	}}
	before, _ := json.Marshal(input)
	responses, err := ConvertRequest(Chat, Responses, input)
	if err != nil {
		t.Fatal(err)
	}
	items := responses["input"].([]any)
	var call, result string
	for _, raw := range items {
		m := raw.(map[string]any)
		if m["type"] == "function_call" {
			call = m["call_id"].(string)
			if m["arguments"] != `{"n":9007199254740993}` {
				t.Fatal(m)
			}
		}
		if m["type"] == "function_call_output" {
			result = m["call_id"].(string)
			if m["output"] != "unchanged "+long {
				t.Fatal(m)
			}
		}
	}
	if len(call) != 64 || call != result || call != BoundCallID(long) || BoundCallID("short") != "short" {
		t.Fatal("tool links not stable", call, result)
	}
	chat, err := ConvertRequest(Responses, Chat, responses)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(chat)
	if !bytes.Contains(encoded, []byte("9007199254740993")) {
		t.Fatal("argument precision lost")
	}
	messages, err := ConvertRequest(Chat, Anthropic, input)
	if err != nil {
		t.Fatal(err)
	}
	system, _ := json.Marshal(messages["system"])
	if bytes.Contains(system, []byte("late")) {
		t.Fatal("late instruction poisoned cached prefix")
	}
	wire, _ := json.Marshal(messages["messages"])
	if !bytes.Contains(wire, []byte("system-reminder")) || !bytes.Contains(wire, []byte("late")) {
		t.Fatal(messages)
	}
	after, _ := json.Marshal(input)
	if !bytes.Equal(before, after) {
		t.Fatal("caller request changed")
	}
	body := []byte(fmt.Sprintf(`{"store":false,"input":[{"type":"function_call","id":"keep","call_id":%q,"name":"lookup","arguments":"{\"n\":9007199254740993}"},{"type":"function_call_output","call_id":%q,"output":"keep"}]}`, long, long))
	rejection := []byte(`{"error":{"message":"Invalid 'input[0].call_id': string too long. Expected a string with maximum length 64"}}`)
	fixed, changed := RecoverResponseIDs(body, rejection, 400)
	if !changed || !bytes.Contains(fixed, []byte(`"id":"keep"`)) || !bytes.Contains(fixed, []byte("9007199254740993")) || bytes.Contains(fixed, []byte(long)) {
		t.Fatal(string(fixed), changed)
	}
	if _, again := RecoverResponseIDs(fixed, rejection, 400); again {
		t.Fatal("recovery loops")
	}
	foreign := []byte(`{"error":{"message":"Item was created under a different resource"}}`)
	if recovered, ok := RecoverResponseIDs(body, foreign, 400); !ok || bytes.Contains(recovered, []byte(long)) {
		t.Fatal("foreign-resource recovery left incompatible call links", string(recovered))
	}
}

func TestResponsesThinkingFitsMessagesDefault(t *testing.T) {
	for _, tc := range []struct {
		effort      string
		limit, want int
	}{
		{"low", 0, 4096}, {"high", 0, 9192}, {"max", 0, 33768}, {"high", 9000, 9000}, {"high", 8192, 0},
	} {
		input := map[string]any{"model": "claude-test", "input": "hi", "reasoning": map[string]any{"effort": tc.effort}}
		if tc.limit > 0 {
			input["max_output_tokens"] = tc.limit
		}
		out, err := PrepareRequest(Responses, Anthropic, input, "")
		if tc.want == 0 {
			if err == nil || !strings.Contains(err.Error(), "max_output_tokens") {
				t.Fatal("explicit limit was not preserved", out, err)
			}
			continue
		}
		if err != nil || jsonutil.IntAt(out, "max_tokens") != tc.want {
			t.Fatal(tc, out, err)
		}
	}
}

func TestResponsesObjectArgumentsPreserveContract(t *testing.T) {
	for _, value := range []any{map[string]any{"value": "keep", "large": json.Number("9007199254740993")}, `{"value":"keep","large":9007199254740993}`} {
		input := map[string]any{"model": "m", "input": []any{map[string]any{"type": "function_call", "call_id": "a", "name": "echo", "arguments": value}, map[string]any{"type": "function_call_output", "call_id": "a", "output": "ok"}}}
		before, _ := json.Marshal(input)
		for _, to := range []Protocol{Chat, Anthropic} {
			out, err := ConvertRequest(Responses, to, input)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := json.Marshal(out)
			if !bytes.Contains(raw, []byte("9007199254740993")) || !bytes.Contains(raw, []byte("keep")) {
				t.Fatal("arguments lost", string(raw))
			}
		}
		after, _ := json.Marshal(input)
		if !bytes.Equal(before, after) {
			t.Fatal("input changed")
		}
	}
}

func TestResponsePlaceholderAndInlineTools(t *testing.T) {
	seen := map[string]bool{}
	for range 2 {
		raw, err := ConvertResponse(Chat, Responses, []byte(`{"id":"chatcmpl","choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"OK"}}]}`))
		var reply struct{ ID string }
		if err != nil || json.Unmarshal(raw, &reply) != nil || seen[reply.ID] || reply.ID == "resp_chatcmpl" || reply.ID == "" {
			t.Fatal(string(raw), err)
		}
		seen[reply.ID] = true
		w := httptest.NewRecorder()
		input := "data: " + `{"id":"chatcmpl","model":"m","choices":[{"index":0,"delta":{"content":"ok"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
		if _, _, err := TranscodeStream(t.Context(), w, strings.NewReader(input), Chat, Responses, "m"); err != nil {
			t.Fatal(err)
		}
		count := 0
		var first string
		for _, line := range strings.Split(w.Body.String(), "\n") {
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			var frame struct{ Response struct{ ID string } }
			if json.Unmarshal([]byte(line[6:]), &frame) == nil && frame.Response.ID != "" {
				id := frame.Response.ID
				if first == "" {
					first = id
				}
				if id != first || seen[id] || id == "resp_chatcmpl" {
					t.Fatal(id)
				}
				count++
			}
		}
		if count < 2 {
			t.Fatal(w.Body.String())
		}
		seen[first] = true
	}
	var doc map[string]any
	json.Unmarshal([]byte(`{"model":"m","tools":[{"name":"read","description":"top","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"ToolSearch","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"tool_definition","definition":{"name":"Fetch2","input_schema":{"type":"object"}}}]}]},{"role":"system","content":[{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"read","description":"ignore","input_schema":{"type":"object"}}}},{"type":"tool_addition","tool":{"type":"tool_definition","definition":{"name":"lookup","input_schema":{"type":"object","required":["query"]}}}},{"type":"text","text":"use lookup"}]}]}`), &doc)
	for _, target := range []Protocol{Chat, Responses, Anthropic} {
		out, err := ConvertRequest(Anthropic, target, doc)
		raw, _ := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		if target == Anthropic {
			if !bytes.Contains(raw, []byte("tool_addition")) {
				t.Fatal("native changed")
			}
			continue
		}
		if len(out["tools"].([]any)) != 3 || !bytes.Contains(raw, []byte("Fetch2")) || bytes.Contains(raw, []byte("ignore")) || !bytes.Contains(raw, []byte("query")) || bytes.Contains(raw, []byte("tool_definition")) {
			t.Fatal(string(raw))
		}
	}
	if len(doc["tools"].([]any)) != 1 {
		t.Fatal("input mutated")
	}
}

func TestChatFragmentsMatchWire(t *testing.T) {
	var a, b bytes.Buffer
	w := httptest.NewRecorder()
	e := newBridgeStreamEmitter(&a, w, Chat, "m")
	e.id = "example"
	old := newBridgeStreamEmitter(&b, w, Chat, "m")
	old.id = e.id
	old.created = e.created
	for _, v := range []string{"你好\n<>&\"\\", "\u2028\u2029", strings.Repeat("x", 70000), " "} {
		if err := e.emitText(v); err != nil {
			t.Fatal(err)
		}
		old.chatChunk(map[string]any{"content": v}, nil)
		e.emitFragment(chatFragment{Reasoning: v}, nil, "")
		old.chatChunk(map[string]any{"reasoning_content": v}, nil)
		e.emitToolDelta(&bridgeStreamTool{Index: 2}, v)
		old.chatChunk(map[string]any{"tool_calls": []any{map[string]any{"index": 2, "function": map[string]any{"arguments": v}}}}, nil)
	}
	if !bytes.Equal(a.Bytes(), b.Bytes()) {
		t.Fatal("translated SSE changed")
	}
}
func BenchmarkChatFragment(b *testing.B) {
	for _, name := range []string{"map", "reused"} {
		b.Run(name, func(b *testing.B) {
			e := newBridgeStreamEmitter(io.Discard, httptest.NewRecorder(), Chat, "model-abc")
			e.id = "chatcmpl_example"
			b.ReportAllocs()
			for b.Loop() {
				if name == "map" {
					e.chatChunk(map[string]any{"content": "hello 世界"}, nil)
				} else {
					e.emitText("hello 世界")
				}
			}
		})
	}
}

func BenchmarkResponsesDeltaMapEncoding(b *testing.B) {
	e := newBridgeStreamEmitter(io.Discard, httptest.NewRecorder(), Responses, "model")
	e.id = "resp_test"
	e.textItemID = "msg_test"
	e.w = io.Discard
	e.flush = func() error { return nil }
	text := "partial output 世界"
	b.ReportAllocs()
	for b.Loop() {
		if err := e.sse("response.output_text.delta", map[string]any{
			"type": "response.output_text.delta", "delta": text, "item_id": e.textItemID,
			"output_index": 0, "content_index": 0, "sequence_number": e.nextSequence(),
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkResponsesDeltaTypedEncoding(b *testing.B) {
	e := newBridgeStreamEmitter(io.Discard, httptest.NewRecorder(), Responses, "model")
	e.id = "resp_test"
	e.textItemID = "msg_test"
	e.w = io.Discard
	e.flush = func() error { return nil }
	text := "partial output 世界"
	b.ReportAllocs()
	for b.Loop() {
		if err := e.responseDelta("response.output_text.delta", e.textItemID, 0, text); err != nil {
			b.Fatal(err)
		}
	}
}

func TestResponsesDeltaTypedEncodingMatchesMapSemantics(t *testing.T) {
	w := httptest.NewRecorder()
	e := newBridgeStreamEmitter(w, w, Responses, "model")
	e.textOpen, e.textItemID, e.textOutput = true, "msg_test", 3
	e.reasoningOpen, e.reasoningClosed, e.reasoningItemID, e.reasoningOutput = true, true, "rs_test", 4
	tool := &bridgeStreamTool{ItemID: "fc_test", Index: 5}
	seq := 0
	for _, text := range []string{"plain", "<>&\"\\\n\u2028世界", strings.Repeat("x", 70<<10), "next"} {
		for _, tc := range []struct {
			kind, itemID, indexKey string
			index                  int
			emit                   func(string) error
		}{
			{"response.output_text.delta", "msg_test", "content_index", 3, e.emitText},
			{"response.reasoning_summary_text.delta", "rs_test", "summary_index", 4, e.emitReasoning},
			{"response.function_call_arguments.delta", "fc_test", "", 5, func(s string) error { return e.emitToolDelta(tool, s) }},
		} {
			w.Body.Reset()
			w.Flushed = false
			if err := tc.emit(text); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"type": tc.kind, "delta": text, "item_id": tc.itemID, "output_index": tc.index, "sequence_number": seq}
			if tc.indexKey != "" {
				want[tc.indexKey] = 0
			}
			data, _ := json.Marshal(want)
			if !w.Flushed || w.Body.String() != "event: "+tc.kind+"\ndata: "+string(data)+"\n\n" {
				t.Fatalf("wire mismatch for %s at sequence %d", tc.kind, seq)
			}
			if len(text) > 64<<10 && e.responseFragment != nil {
				t.Fatal("oversized delta buffer retained")
			}
			seq++
		}
	}
}

func TestPartialMessagesStreamSignalsInterruption(t *testing.T) {
	wire := "event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"partial"}}` + "\n\n"
	w := httptest.NewRecorder()
	_, _, err := ForwardStream(t.Context(), w, strings.NewReader(wire), Anthropic, "test")
	if err == nil || !strings.Contains(w.Body.String(), "partial") || !strings.Contains(w.Body.String(), "event: error") || strings.Contains(w.Body.String(), "message_stop") {
		t.Fatalf("err=%v body=%s", err, w.Body)
	}
}

func TestChatRelayRequiresConfirmedFinishAtEOF(t *testing.T) {
	text := `data: {"choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\n"
	stop := `data: {"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	usage := `data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1}}` + "\n\n"
	for _, tc := range []struct {
		name, wire string
		wantOK     bool
	}{
		{"complete", text + stop + usage, true},
		{"crlf", strings.ReplaceAll(text+stop+usage, "\n", "\r\n"), true},
		{"done-no-delimiter", text + stop + usage + "data: [DONE]", true},
		{"normal", text + stop + usage + "data: [DONE]\n\n", true},
		{"partial", text, false},
		{"usage-only", text + usage, false},
		{"unfinished-tail", text + stop + usage + `data: {"error":`, false},
		{"more-text", text + stop + text + usage, false},
		{"unfinished-choice", text + strings.Replace(text, `"index":0`, `"index":1`, 1) + stop + usage, false},
		{"refused", text + stop + "data: {\"error\":{\"message\":\"rejected\"}}\n\n", false},
		{"read-failure", text + stop + usage, false},
		{"cancel", text + stop + usage, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var reader io.Reader = iotest.OneByteReader(strings.NewReader(tc.wire))
			if tc.name == "read-failure" {
				reader = io.MultiReader(reader, iotest.ErrReader(io.ErrUnexpectedEOF))
			}
			if tc.name == "cancel" {
				cancel()
			}
			ends := 0
			w := httptest.NewRecorder()
			got, known, err := ForwardChatStreamWithRewrite(ctx, w, reader, "model", func(v map[string]any) (bool, error) {
				if v == nil {
					ends++
				}
				return false, nil
			})
			wire := w.Body.String()
			if (err == nil) != tc.wantOK || tc.wantOK && (!known || got.Input != 3 || got.Output != 1 || got.FinishReason != "stop" || strings.Contains(wire, `"error"`) || strings.Count(wire, "[DONE]") != 1 || ends != 1) {
				t.Fatalf("err=%v ends=%d usage=%+v wire=%q", err, ends, got, wire)
			}
			if tc.name == "cancel" && strings.Contains(wire, "[DONE]") {
				t.Fatal("wrote after cancellation")
			}
		})
	}
}

func TestChatFinishAtEOFIsConsistentAcrossProtocols(t *testing.T) {
	text := "data: " + `{"choices":[{"index":0,"delta":{"content":"ok"}}]}` + "\n\n"
	finish := "data: " + `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	usage := "data: " + `{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":1}}` + "\n\n"
	valid := text + finish + usage
	for _, target := range []Protocol{Chat, Anthropic, Responses} {
		t.Run("transcode/"+string(target), func(t *testing.T) {
			w := httptest.NewRecorder()
			got, known, err := TranscodeStream(t.Context(), w, strings.NewReader(valid), Chat, target, "model")
			if err != nil || !known || got.Input != 3 || got.Output != 1 || got.FinishReason != "stop" {
				t.Fatalf("transcode: err=%v known=%v usage=%+v", err, known, got)
			}
			wire := w.Body.String()
			switch target {
			case Chat:
				if !strings.Contains(wire, "[DONE]") {
					t.Fatalf("missing Chat terminator: %s", wire)
				}
			case Anthropic:
				if !strings.Contains(wire, "event: message_stop") {
					t.Fatalf("missing Messages terminator: %s", wire)
				}
			case Responses:
				if !strings.Contains(wire, "response.completed") {
					t.Fatalf("missing Responses terminator: %s", wire)
				}
			}
		})
		t.Run("collapse/"+string(target), func(t *testing.T) {
			body, got, known, err := CollapseChatStreamAs(t.Context(), strings.NewReader(valid), target, "model", nil)
			if err != nil || !known || got.Input != 3 || got.Output != 1 || got.FinishReason != "stop" {
				t.Fatalf("collapse: err=%v known=%v usage=%+v", err, known, got)
			}
			if !json.Valid(body) || !bytes.Contains(body, []byte(`"ok"`)) {
				t.Fatalf("invalid collapsed response: %s", body)
			}
		})
	}

	for _, tc := range []struct {
		name string
		wire string
	}{
		{"partial-frame", valid + `data: {"choices":[`},
		{"content-after-finish", valid + text},
		{"error-after-finish", valid + "data: {\"error\":{\"message\":\"failed\"}}\n\n"},
	} {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			if _, _, err := TranscodeStream(t.Context(), w, strings.NewReader(tc.wire), Chat, Responses, "model"); err == nil {
				t.Fatal("transcode accepted an incomplete or failed stream")
			}
			if _, _, _, err := CollapseChatStreamAs(t.Context(), strings.NewReader(tc.wire), Responses, "model", nil); err == nil {
				t.Fatal("collapse accepted an incomplete or failed stream")
			}
		})
	}
}

func deltaParser(full bool) *bridgeStreamParser {
	p := &bridgeStreamParser{protocol: Chat, started: true, tools: map[string]bool{"0": true}, toolIDs: map[string]string{"0": "call"}, toolNames: map[string]string{"0": "echo"}}
	p.chatIndexes.Resolve(0, 4, "call")
	if full {
		p.rewrite = func(map[string]any) error { return nil }
	}
	return p
}

var deltaSamples = []string{
	`{"choices":[{"delta":{"content":"你好"},"finish_reason":null,"index":0}],"created":1812345678,"id":"a","model":"m","object":"chat.completion.chunk"}`,
	`{"id":"a","choices":[{"index":0,"delta":{"reasoning_content":"hello\n\uD83D\uDE00"}}]}`,
	`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"abc"},"index":4}]},"index":0}]}`,
	`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":4,"function":{"arguments":"\"key\":"}}]},"finish_reason":null}]}`,
}

func TestCompactChatDeltaEquivalence(t *testing.T) {
	for _, data := range deltaSamples {
		if _, ok := deltaParser(false).simpleChatDelta(data); !ok {
			t.Fatal(data)
		}
		fast, err := deltaParser(false).Parse("", data)
		full, refErr := deltaParser(true).Parse("", data)
		if err != nil || refErr != nil || !reflect.DeepEqual(fast, full) {
			t.Fatal(data, fast, full, err, refErr)
		}
	}
	for _, data := range []string{
		`{"choices":[{"delta":{"content":"a","content":"b"}}]}`,
		`{"choices":[{"delta":{"content":"a"}}],"usage":{}}`,
		`{"choices":[{"delta":{"content":"a"}}],"error":{}}`,
		`{"choices":[{"delta":{"content":"a"}},{"delta":{"content":"b"}}]}`,
		`{"choices":[{"delta":{"content":"a"},"finish_reason":"stop"}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":3,"function":{"arguments":"a"}}]}}]}`,
		`{"choices":[{"delta":{"content":"\x00"}}]}`,
	} {
		if _, ok := deltaParser(false).simpleChatDelta(data); ok {
			t.Fatal("ambiguous fast path", data)
		}
	}
	p := deltaParser(false)
	for i := 0; i < 2; i++ {
		got, err := p.Parse("", strings.Replace(deltaSamples[2], "abc", strings.Repeat(" ", 16384), 1))
		if err != nil || (got[0].ErrorType == "reply_loop") != (i == 1) {
			t.Fatal("argument guard", err)
		}
	}
}
func BenchmarkCompactChatDelta(b *testing.B) {
	for _, full := range []bool{true, false} {
		for i, s := range deltaSamples {
			b.Run(fmt.Sprintf("full=%t/sample%d", full, i), func(b *testing.B) {
				p := deltaParser(full)
				b.ReportAllocs()
				for b.Loop() {
					if ev, err := p.Parse("", s); err != nil || len(ev) != 1 {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func TestAnthropicFinalUsageReplacesStartEstimate(t *testing.T) {
	start := "event: message_start\ndata: " + `{"type":"message_start","message":{"usage":{"input_tokens":189513,"output_tokens":0}}}` + "\n\n"
	fault := "event: error\ndata: " + `{"type":"error","error":{"type":"rate_limit_error","message":"busy","status":429}}` + "\n\n"
	var head *StreamHeadError
	if _, err := ReadStreamHead(bufio.NewReader(strings.NewReader(start+fault)), Anthropic); !errors.As(err, &head) || head.Status != 429 {
		t.Fatal("accepted upstream error")
	}
	text := "event: content_block_delta\ndata: " + `{"type":"content_block_delta","delta":{"type":"text_delta","text":"ok"}}` + "\n\n"
	finish := "event: message_delta\ndata: " + `{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":0,"output_tokens":2,"cache_read_input_tokens":198996}}` + "\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	for _, dest := range []Protocol{Chat, Responses, Anthropic} {
		w := httptest.NewRecorder()
		u, known, err := TranscodeStreamWithRewrite(t.Context(), w, strings.NewReader(start+text+finish), Anthropic, dest, "m", nil)
		if err != nil || !known || u.Input != 198996 || u.Cached != 198996 || u.Output != 2 {
			t.Fatal(dest, err, u)
		}
	}
}

func TestSSEBoundaryRecoveryAndTruncation(t *testing.T) {
	const part = `data: {"choices":[{"delta":{"content":"hel`
	const rest = `lo: keepalive"},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	for _, translated := range []bool{false, true} {
		for _, tc := range []struct {
			beat, tail string
			cut        bool
		}{
			{": keepalive\n", rest, false},
			{": keepalive\n\n", rest, false},
			{": keepalive\r\n\r\n: keepalive\n\n", rest, false},
			{": keepalive\n\n", "", true},
			{"", "", true},
			{": unrecognized\n\n", rest, true},
		} {
			src := io.MultiReader(strings.NewReader(part), strings.NewReader(tc.beat), strings.NewReader(tc.tail))
			w := httptest.NewRecorder()
			var err error
			if translated {
				_, _, err = TranscodeStream(t.Context(), w, src, Chat, Responses, "m")
			} else {
				_, _, err = ForwardStream(t.Context(), w, src, Chat, "m")
			}
			out := w.Body.String()
			if tc.cut {
				if err == nil || strings.Contains(out, "response.completed") || strings.Contains(out, part) || !strings.Contains(out, "error") {
					t.Fatal(translated, tc, err, out)
				}
			} else if err != nil || !strings.Contains(out, "hello: keepalive") || !translated && out != part+rest {
				t.Fatal(translated, tc, err, out)
			}
		}
	}
}

func TestSSEInterruptedAtEventEnd(t *testing.T) {
	const msg = `data: {"choices":[{"delta":{"content":"hello"},"finish_reason":"stop"}]}`
	src := io.MultiReader(strings.NewReader(msg), strings.NewReader(": keepalive\n\n\n"), strings.NewReader("data: [DONE]\n\n"))
	raw, err := CollapseStream(src, Chat, "m")
	if err != nil || !bytes.Contains(raw, []byte(`"content":"hello"`)) {
		t.Fatal(err, string(raw))
	}
}

type checkedSSERead struct {
	r     io.Reader
	check func()
}

func (c checkedSSERead) Read(p []byte) (int, error) { c.check(); return c.r.Read(p) }

func TestSSEFlushBeforeReadAndAtTerminal(t *testing.T) {
	const text = `data: {"choices":[{"delta":{"content":"hi"}}]}` + "\n\n"
	const end = `data: {"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\ndata: [DONE]\n\n"
	for _, translated := range []bool{false, true} {
		w := &streamFlushFailure{ResponseRecorder: httptest.NewRecorder()}
		last := &terminalOnlyReader{wire: end}
		src := io.MultiReader(strings.NewReader(strings.Repeat(text, 8)), checkedSSERead{last, func() {
			if w.flushes != 1 || strings.Count(w.Body.String(), `"hi"`) != 8 {
				t.Fatal("before next read", translated, w.flushes, w.Body.String())
			}
		}})
		var err error
		if translated {
			_, _, err = TranscodeStream(t.Context(), w, src, Chat, Responses, "m")
		} else {
			_, _, err = ForwardStream(t.Context(), w, src, Chat, "m")
		}
		if err != nil || w.flushes != 2 || last.reads != 1 {
			t.Fatal(translated, err, w.flushes, last.reads)
		}
	}
}
