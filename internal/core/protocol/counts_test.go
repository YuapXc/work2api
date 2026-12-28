package protocol

import (
	"encoding/json"
	"strings"
	"testing"
	"work2api/internal/core/provider"
	"work2api/internal/tokenusage"
)

func TestUsageBoundsAndReplayEvidence(t *testing.T) {
	for _, tc := range []struct {
		proto         Protocol
		raw           string
		input, output int
	}{
		{Chat, `{"usage":{"prompt_tokens":-1000000,"completion_tokens":4}}`, 0, 4},
		{Responses, `{"usage":{"input_tokens":9000000000000000000,"output_tokens":9000000000000000000}}`, tokenusage.MaxCount, tokenusage.MaxCount},
		{Anthropic, `{"usage":{"input_tokens":11,"cache_read_input_tokens":9000000000000000000,"cache_creation_input_tokens":9000000000000000000,"output_tokens":3}}`, tokenusage.MaxCount, 3},
	} {
		u, known := ResponseUsage(tc.proto, []byte(tc.raw))
		var report provider.UsageReport
		u.ApplyTo(&report, known)
		if !report.InvalidTokens || !report.NoRouteReplay || *report.TokensKnown || report.InputTokens != tc.input || report.OutputTokens != tc.output || u.Total != tc.input+tc.output {
			t.Fatal(tc, report, u)
		}
	}
	aliases, _ := ResponseUsage(Chat, []byte(`{"usage":{"prompt_tokens":0,"input_tokens":11,"completion_tokens":0,"output_tokens":4}}`))
	if aliases.Input != 11 || aliases.Output != 4 {
		t.Fatal(aliases)
	}
	stream := "data: " + `{"choices":[],"usage":{"total_tokens":1e25}}` + "\n\ndata: " + `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"total_tokens":0,"prompt_tokens":0,"completion_tokens":0}}` + "\n\ndata: [DONE]\n\n"
	_, u, known, err := CollapseStreamWithUsage(strings.NewReader(stream), Chat, "test")
	var report provider.UsageReport
	u.ApplyTo(&report, known)
	if err != nil || !report.NoRouteReplay || u.Total != 0 {
		t.Fatal(err, u, report)
	}
	converted, err := ConvertResponse(Responses, Chat, []byte(`{"output":[],"usage":{"input_tokens":9000000000000000000,"output_tokens":1}}`))
	if err != nil {
		t.Fatal(err)
	}
	u, _ = ResponseUsage(Chat, converted)
	if u.Input != tokenusage.MaxCount || u.Output != 1 {
		t.Fatal(u)
	}
}

func TestToolOutputGroupsAndFragmentOrder(t *testing.T) {
	var body map[string]any
	if err := json.Unmarshal([]byte(`{"input":[{"role":"user","content":"before"},{"type":"function_call_output","call_id":"a","output":"one"},{"type":"function_call_output","call_id":"b","output":"two"},{"role":"user","content":"after"},{"type":"function_call_output","call_id":"c","output":"three"}]}`), &body); err != nil {
		t.Fatal(err)
	}
	req, err := decodeBridgeRequest(Responses, body, Chat)
	m := req.Messages
	if err != nil || len(m) != 4 || len(m[1].Blocks) != 2 || m[1].Blocks[1].CallID != "b" || m[2].Blocks[0].Text != "after" || m[3].Blocks[0].CallID != "c" {
		t.Fatal(err, m)
	}
	for _, from := range []Protocol{Anthropic, Responses} {
		var blocks []any
		for _, text := range []string{"你好", " ", "ok", "!"} {
			if from == Anthropic {
				blocks = append(blocks, map[string]any{"type": "text", "text": text})
			} else {
				blocks = append(blocks, map[string]any{"type": "message", "content": text})
			}
		}
		r, err := decodeBridgeResponse(from, map[string]any{"content": blocks, "output": blocks})
		if err != nil || r.Text != "你好 ok!" {
			t.Fatal(from, err, r.Text)
		}
	}
}
