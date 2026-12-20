package upstream

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const echoFixture = "abcdefghijklmnop"

func TestDeepSeekEchoCleanerStripsEchoAndReleasesAnswerImmediately(t *testing.T) {
	c := newDeepSeekEchoCleaner("deepseek-v4")
	c.addReasoning(echoFixture)
	if got := c.cleanContent(echoFixture + "answer"); got != "answer" {
		t.Fatalf("echoed prefix changed reply: %q", got)
	}
	if got := c.end(); got != "" {
		t.Fatalf("unexpected pending content: %q", got)
	}
}

func TestDeepSeekEchoCleanerDropsExactAndDoubledEchoes(t *testing.T) {
	for _, content := range []string{
		echoFixture,
		echoFixture + echoFixture,
		"\n  " + echoFixture + "\n",
	} {
		c := newDeepSeekEchoCleaner("deepseek")
		c.addReasoning(echoFixture)
		if got := c.cleanContent(content) + c.end(); got != "" {
			t.Fatalf("content %q left %q", content, got)
		}
	}
}

func TestDeepSeekEchoCleanerReleasesStrictPartialPrefixAtEnd(t *testing.T) {
	c := newDeepSeekEchoCleaner("deepseek")
	c.addReasoning(echoFixture)
	if got := c.cleanContent("abc"); got != "" {
		t.Fatalf("prefix leaked: %q", got)
	}
	if got := c.end(); got != "abc" {
		t.Fatalf("end = %q", got)
	}
}

func TestDeepSeekEchoCleanerLeavesShortReasoningAlone(t *testing.T) {
	c := newDeepSeekEchoCleaner("deepseek")
	c.addReasoning("short")
	if got := c.cleanContent("short") + c.end(); got != "short" {
		t.Fatalf("short reasoning altered content: %q", got)
	}
}

func TestDeepSeekEchoCleanerCountsUnicodeLikeUpstream(t *testing.T) {
	c := newDeepSeekEchoCleaner("deepseek")
	c.addReasoning("短思考内容")
	if got := c.cleanContent("短思考内容"); got != "短思考内容" {
		t.Fatalf("short Unicode reasoning altered: %q", got)
	}
}

func TestDeepSeekEchoCleanerBoundsLargeReasoningWithoutDroppingReply(t *testing.T) {
	c := newDeepSeekEchoCleaner("deepseek-r1")
	reason := strings.Repeat("x", deepSeekEchoMax+1)
	reply := reason + "answer"
	c.addReasoning(reason)
	if got := c.cleanContent(reply) + c.end(); got != reply {
		t.Fatalf("capped reasoning changed reply: %q", got)
	}
}

func TestDeepSeekEchoCleanerPreservesToolCalls(t *testing.T) {
	c := newDeepSeekEchoCleaner("deepseek")
	c.rewriteChunk(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"reasoning_content": echoFixture}}}})
	tool := map[string]any{"index": 0, "id": "call_1"}
	chunk := map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": echoFixture, "tool_calls": []any{tool}}}}}
	c.rewriteChunk(chunk)
	delta := chunk["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
	if delta["content"] != "" || len(delta["tool_calls"].([]any)) != 1 {
		t.Fatalf("tool call chunk changed incorrectly: %#v", delta)
	}
}

func TestDeepSeekEchoCleanerIgnoresOtherModels(t *testing.T) {
	if c := newDeepSeekEchoCleaner("gpt-5"); c != nil {
		t.Fatal("non-DeepSeek model enabled echo cleaner")
	}
}

func TestDeepSeekEchoCleansSSEBeforeDownstreamAdapters(t *testing.T) {
	body, err := PrepareStreamBody(map[string]any{"model": "deepseek-v4", "stream": true, "messages": []any{}})
	if err != nil {
		t.Fatal(err)
	}
	wire := strings.Join([]string{
		`data: {"choices":[{"delta":{"reasoning_content":"` + echoFixture + `"}}]}`,
		`data: {"choices":[{"delta":{"content":"` + echoFixture + `answer"}}]}`,
		`data: {"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`data: [DONE]`,
	}, "\n\n") + "\n\n"
	response := &http.Response{Body: io.NopCloser(strings.NewReader(wire)), Request: httptest.NewRequest("POST", "http://upstream.test", nil)}
	var content strings.Builder
	err = streamSSE(response, func(line string) error {
		data := strings.TrimPrefix(line, "data: ")
		if data == "[DONE]" {
			return nil
		}
		var chunk map[string]any
		if json.Unmarshal([]byte(data), &chunk) != nil {
			return nil
		}
		choices, _ := chunk["choices"].([]any)
		if len(choices) > 0 {
			if delta, ok := choices[0].(map[string]any)["delta"].(map[string]any); ok {
				text, _ := delta["content"].(string)
				content.WriteString(text)
			}
		}
		return nil
	}, body)
	if err != nil {
		t.Fatal(err)
	}
	if content.String() != "answer" {
		t.Fatalf("downstream content = %q", content.String())
	}
}

func BenchmarkDeepSeekEchoCleanerNormalReply(b *testing.B) {
	for i := 0; i < b.N; i++ {
		c := newDeepSeekEchoCleaner("deepseek-v4")
		c.addReasoning(echoFixture)
		_ = c.cleanContent("  Normal reply")
	}
}
