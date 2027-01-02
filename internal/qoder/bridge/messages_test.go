package bridge

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"work2api/internal/core/protocol"
	"work2api/internal/qoder/cosy"
	"work2api/internal/streamwatch"
)

func TestResolvedCatalogKeyReachesQoderOnAllProtocols(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		encoded, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		raw, err := cosy.Decode(string(encoded))
		if err != nil {
			t.Error(err)
			return
		}
		var wire struct {
			ModelConfig struct {
				Key string `json:"key"`
			} `json:"model_config"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil || wire.ModelConfig.Key != "qmodel_latest" {
			t.Error("wrong physical SKU", wire.ModelConfig.Key, err)
		}
		frame, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`})
		fmt.Fprintf(w, "data: %s\n\n", frame)
	}))
	defer srv.Close()
	sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
	for _, serve := range []func(context.Context, http.ResponseWriter, map[string]any) (ServeResult, error){b.ServeChat, b.ServeCodex, b.ServeClaude} {
		w := httptest.NewRecorder()
		_, err := serve(WithResolvedModel(t.Context(), "qmodel_latest"), w, map[string]any{"model": "Qwen4-Max-Preview", "input": "hi", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
		if err != nil || w.Code != 200 || !strings.Contains(w.Body.String(), "ok") {
			t.Fatal(w.Code, err, w.Body.String())
		}
	}
}

func TestQoderResponsesKeepStableItemsAndIncompleteUsage(t *testing.T) {
	frames := []string{
		`{"choices":[{"delta":{"reasoning_content":"think"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"lookup","arguments":"{\"query\":"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"a&b\"}"}}]}}]}`,
		`{"choices":[{"delta":{"content":"answer"},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":8},"completion_tokens_details":{"reasoning_tokens":3}}}`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, frame := range frames {
			outer, _ := json.Marshal(map[string]any{"body": frame, "statusCodeValue": 200})
			_, _ = w.Write([]byte("data: " + string(outer) + "\n\n"))
		}
	}))
	defer srv.Close()
	sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
	for _, streaming := range []bool{false, true} {
		w := httptest.NewRecorder()
		res, err := b.ServeCodex(context.Background(), w, map[string]any{"model": "qfmodel", "input": "hello", "stream": streaming})
		if err != nil || res.FinishReason != "length" || !res.UsageKnown {
			t.Fatal(res, err)
		}
		var response map[string]any
		if streaming {
			sequence := -1
			ids := map[string]string{}
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				var event map[string]any
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event); err != nil {
					t.Fatal(err)
				}
				seq := int(event["sequence_number"].(float64))
				if seq != sequence+1 {
					t.Fatal("event sequence", sequence, seq)
				}
				sequence = seq
				if item, ok := event["item"].(map[string]any); ok {
					kind := item["type"].(string)
					id := item["id"].(string)
					if prev := ids[kind]; prev != "" && prev != id {
						t.Fatal("item identity changed", kind)
					}
					ids[kind] = id
				}
				if event["type"] == "response.incomplete" {
					response = event["response"].(map[string]any)
				}
			}
		} else if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(err)
		}
		if response["status"] != "incomplete" {
			t.Fatal(response)
		}
		items := response["output"].([]any)
		if len(items) != 3 {
			t.Fatal(items)
		}
		if items[0].(map[string]any)["type"] != "reasoning" || items[1].(map[string]any)["type"] != "function_call" || items[2].(map[string]any)["type"] != "message" {
			t.Fatal("arrival order lost", items)
		}
		tool := items[1].(map[string]any)
		if tool["call_id"] == "" || tool["name"] != "lookup" || tool["arguments"] != `{"query":"a&b"}` {
			t.Fatal("tool identity or arguments changed", tool)
		}
		usage := response["usage"].(map[string]any)
		if usage["input_tokens"] != float64(10) || usage["output_tokens"] != float64(5) {
			t.Fatal(usage)
		}
		if usage["input_tokens_details"].(map[string]any)["cached_tokens"] != float64(8) || usage["output_tokens_details"].(map[string]any)["reasoning_tokens"] != float64(3) {
			t.Fatal("token details changed", usage)
		}
	}
	for _, protocol := range []string{"chat", "anthropic"} {
		w := httptest.NewRecorder()
		req := map[string]any{"model": "qfmodel", "messages": []any{map[string]any{"role": "user", "content": "hello"}}}
		var result ServeResult
		if protocol == "chat" {
			result, err = b.ServeChat(context.Background(), w, req)
		} else {
			result, err = b.ServeClaude(context.Background(), w, req)
		}
		if err != nil || !result.UsageKnown || result.FinishReason != "length" {
			t.Fatal(protocol, result, err)
		}
		var response map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
			t.Fatal(protocol, err)
		}
		usage := response["usage"].(map[string]any)
		if protocol == "chat" {
			choice := response["choices"].([]any)[0].(map[string]any)
			if choice["finish_reason"] != "length" || usage["prompt_tokens"] != float64(10) || usage["prompt_tokens_details"].(map[string]any)["cached_tokens"] != float64(8) {
				t.Fatal(response)
			}
		} else if response["stop_reason"] != "max_tokens" || usage["input_tokens"] != float64(2) || usage["cache_read_input_tokens"] != float64(8) {
			t.Fatal(response)
		}
	}
}

func TestStructuredOutputToolAcrossPublicProtocols(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		raw, err := cosy.Decode(string(data))
		if err != nil || !strings.Contains(string(raw), `"name":"StructuredOutput"`) ||
			!strings.Contains(string(raw), `"required":["answer"]`) || !strings.Contains(string(raw), "You MUST call this tool exactly once") {
			t.Error("missing native structured-output request", err)
		}
		for _, body := range []string{
			`{"choices":[{"delta":{"content":"intro outside schema"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"fmt1","function":{"name":"StructuredOutput","arguments":"{\"answer\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"schema-ok\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"fmt2","function":{"name":"StructuredOutput","arguments":"{\"answer\":\"ignore-extra\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":12,"completion_tokens":8}}`,
		} {
			data, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": body})
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
	}))
	defer server.Close()
	sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: server.URL}
	schema := map[string]any{"type": "object", "properties": map[string]any{"answer": map[string]any{"type": "string"}}, "required": []any{"answer"}}
	flat := map[string]any{"type": "json_schema", "schema": schema}
	for i, serve := range []func(context.Context, http.ResponseWriter, map[string]any) (ServeResult, error){b.ServeChat, b.ServeCodex, b.ServeClaude} {
		for _, stream := range []bool{false, true} {
			request := map[string]any{"model": "jmodel", "stream": stream, "input": "hi", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
			switch i {
			case 0:
				request["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"schema": schema}}
			case 1:
				request["text"] = map[string]any{"format": flat}
			case 2:
				request["output_config"] = map[string]any{"format": flat}
			}
			w := httptest.NewRecorder()
			result, err := serve(t.Context(), w, request)
			out := w.Body.String()
			if err != nil || w.Code != 200 || !strings.Contains(out, "schema-ok") || strings.Contains(out, "StructuredOutput") ||
				strings.Contains(out, "intro outside schema") || strings.Contains(out, "ignore-extra") || result.InputTokens != 12 || result.FinishReason != "stop" {
				t.Fatalf("protocol=%d stream=%v status=%d result=%+v error=%v body=%s", i, stream, w.Code, result, err, out)
			}
		}
	}
	own := []any{map[string]any{"type": "function", "function": map[string]any{"name": "client_tool"}}}
	tools, line, hidden := requestFormat(map[string]any{"response_format": flat}).prepare(own)
	if hidden || !strings.Contains(line, "matching this JSON schema") || len(tools.([]any)) != 1 {
		t.Fatal("caller tools were replaced", tools, line)
	}
	var fallback []Delta
	answer := formatAnswer{limit: 32}
	answer.feed(Delta{Content: "plain"}, func(d Delta) { fallback = append(fallback, d) })
	answer.feed(Delta{FinishReason: "length"}, func(d Delta) { fallback = append(fallback, d) })
	if len(fallback) != 2 || fallback[0].Content != "plain" || fallback[1].FinishReason != "length" {
		t.Fatal("no-tool fallback lost text or finish", fallback)
	}
}

func TestDeltaKeepsUsageAndCompletionSemantics(t *testing.T) {
	inner := `{"choices":[{"delta":{"reasoning_content":"think","content":"answer"},"finish_reason":"length"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"prompt_tokens_details":{"cached_tokens":8},"completion_tokens_details":{"reasoning_tokens":3}}}`
	outer, _ := json.Marshal(map[string]any{"body": inner, "statusCodeValue": 200})
	d := ExtractDelta(string(outer))
	var res ServeResult
	var input, output int
	res.updateUsage(d, &input, &output)
	res.InputTokens, res.OutputTokens = input, output
	if !res.UsageKnown || res.anthropicStop("end_turn") != "max_tokens" || d.Reasoning != "think" || d.Content != "answer" {
		t.Fatal(d, res)
	}
	usage := res.anthropicUsage()
	if usage["input_tokens"] != 2 || usage["cache_read_input_tokens"] != 8 || usage["output_tokens"] != 5 {
		t.Fatal(usage)
	}
	outer, _ = json.Marshal(map[string]any{"body": `{"usage":{"prompt_tokens":null,"completion_tokens":"bad"}}`})
	d = ExtractDelta(string(outer))
	if d.HasInputTokens || d.HasOutputTokens {
		t.Fatal("malformed usage became observed zero", d)
	}
}

func TestDisabledModelCatalogDoesNotFallThrough(t *testing.T) {
	if _, err := decodeModelCatalog(map[string]interface{}{"error": "invalid"}); err == nil {
		t.Fatal("malformed response treated as authoritative empty catalog")
	}
	if models, err := decodeModelCatalog(map[string]interface{}{"assistant": []interface{}{}}); err != nil || len(models) != 0 {
		t.Fatal("valid empty catalog treated as failure", models, err)
	}
	models := parseQoderModels(map[string]interface{}{
		"assistant": []interface{}{map[string]interface{}{"key": "disabled", "enable": false}},
		"developer": []interface{}{map[string]interface{}{"key": "stale", "enable": true}},
	})
	if len(models) != 0 {
		t.Fatal("disabled assistant catalog revived from alternate category", models)
	}
	models = extractModels([]interface{}{map[string]interface{}{"key": "disabled", "enable": false}, map[string]interface{}{"key": "legacy"}, map[string]interface{}{"key": "enabled", "enable": true}})
	if len(models) != 2 || models[0].Key != "legacy" || models[1].Key != "enabled" {
		t.Fatal("explicit disabled filtering or absent-field compatibility failed", models)
	}
}

// 退役模型从目录摘除（buddy-proxy #119 对齐）：gm51model/kmodel/mmodel 上游已下线，
// 展示但点名可调的语义由 retiredModelKeys 承载，其余模型不受影响。
func TestReusedModelKeys(t *testing.T) {
	models := dropRetiredModels([]QoderModel{{Key: "kmodel", DisplayName: "Kimi-K3.2-Flash", Enable: true}, {Key: "mmodel", DisplayName: "MiniMax-M3.1-Flash", Enable: true}, {Key: "kmodel", DisplayName: "Kimi-K3.2-Flash", Enable: false}})
	if len(models) != 2 || BuiltinModelAlias(models[0].DisplayName) != "kmodel" || models[1].Key != "mmodel" {
		t.Fatal(models)
	}
}

func TestRetiredModelCatalogHidden(t *testing.T) {
	models := dropRetiredModels([]QoderModel{
		{Key: "qmodel_38max", DisplayName: "Qwen3.8-Max", Enable: true},
		{Key: "gm51model", DisplayName: "GLM-5.2", Enable: true},
		{Key: "kmodel", DisplayName: "Kimi-K2.8-Preview", Enable: true},
		{Key: "mmodel", DisplayName: "MiniMax-M2.7", Enable: true},
		{Key: "kmodel_latest", DisplayName: "Kimi-K3", Enable: true},
	})
	if len(models) != 2 || models[0].Key != "qmodel_38max" || models[1].Key != "kmodel_latest" {
		t.Fatal("retired models not hidden or live models dropped", models)
	}
}

// imageContentParts：三种入站图片格式都归一成上游 image_url 形式
func TestImageContentParts(t *testing.T) {
	// OpenAI: image_url {url}
	parts, has := imageContentParts([]interface{}{
		map[string]interface{}{"type": "text", "text": "看这张图"},
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "https://x/y.png"}},
	})
	if !has || len(parts) != 2 {
		t.Fatalf("OpenAI image_url 应被识别, has=%v parts=%v", has, parts)
	}
	// Anthropic base64 → data: URL
	parts, has = imageContentParts([]interface{}{
		map[string]interface{}{"type": "image", "source": map[string]interface{}{
			"type": "base64", "media_type": "image/jpeg", "data": "QUJD"}},
	})
	if !has || len(parts) != 1 {
		t.Fatalf("Anthropic base64 应转 data URL, has=%v parts=%v", has, parts)
	}
	img := parts[0].(map[string]interface{})["image_url"].(map[string]interface{})
	if img["url"] != "data:image/jpeg;base64,QUJD" {
		t.Fatalf("data URL 不对: %v", img["url"])
	}
	// Anthropic url source
	parts, has = imageContentParts([]interface{}{
		map[string]interface{}{"type": "image", "source": map[string]interface{}{"type": "url", "url": "https://x/y.png"}},
	})
	if !has {
		t.Fatal("Anthropic url source 应被识别")
	}
	// Responses input_image（字符串形式）
	_, has = imageContentParts([]interface{}{
		map[string]interface{}{"type": "input_image", "image_url": "https://x/y.png"},
	})
	if !has {
		t.Fatal("input_image 字符串形式应被识别")
	}
	// 无图 → hasImage=false
	_, has = imageContentParts([]interface{}{map[string]interface{}{"type": "text", "text": "纯文本"}})
	if has {
		t.Fatal("纯文本不应报 hasImage")
	}
	// 缺 url 的图片块被跳过（不发无 url 的 image_url 上游）
	parts, has = imageContentParts([]interface{}{
		map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{}},
		map[string]interface{}{"type": "text", "text": "t"},
	})
	if has || len(parts) != 1 {
		t.Fatalf("缺 url 的图片块应被跳过, has=%v parts=%v", has, parts)
	}
}

// ConvertIncomingMessage：user 消息含图时 content 用数组且不带 contents
func TestConvertIncomingUserMessageWithImage(t *testing.T) {
	in := map[string]interface{}{
		"role": "user",
		"content": []interface{}{
			map[string]interface{}{"type": "text", "text": "图里是什么"},
			map[string]interface{}{"type": "image_url", "image_url": map[string]interface{}{"url": "https://x/y.png"}},
		},
	}
	out := ConvertIncomingMessage(in, false)
	if out == nil {
		t.Fatal("应转换成功")
	}
	if _, hasContents := out["contents"]; hasContents {
		t.Fatal("含图 user 消息不得再带 contents（上游只读 contents，图片会丢）")
	}
	arr, ok := out["content"].([]interface{})
	if !ok || len(arr) != 2 {
		t.Fatalf("content 应为含图数组, got %v", out["content"])
	}
	if arr[1].(map[string]interface{})["type"] != "image_url" {
		t.Fatalf("第二块应为 image_url, got %v", arr[1])
	}
	// 纯文本 user 消息行为不变（contents 形式）
	plain := map[string]interface{}{"role": "user", "content": "hi"}
	out2 := ConvertIncomingMessage(plain, false)
	if _, hasContents := out2["contents"]; !hasContents {
		t.Fatalf("纯文本 user 应保留 contents 形式, got %v", out2)
	}
}

// extractModels：上游 model/list 条目的 is_vl 应被读出
func TestExtractModelsReadsIsVL(t *testing.T) {
	raw := []interface{}{
		map[string]interface{}{
			"key": "qwen38flash", "display_name": "Qwen3.8 Flash",
			"enable": true, "is_vl": true, "is_reasoning": false,
			"max_input_tokens": 131072, "price_factor": 0.1,
		},
		map[string]interface{}{
			"key": "dmodel", "enable": true, "is_vl": false,
		},
	}
	models := extractModels(raw)
	if len(models) != 2 {
		t.Fatalf("应解析出 2 个模型, got %d", len(models))
	}
	if !models[0].IsVL {
		t.Fatal("is_vl=true 的条目应读出 IsVL=true")
	}
	if models[1].IsVL {
		t.Fatal("is_vl=false 的条目 IsVL 应为 false")
	}
	if models[0].PriceFactor == nil || *models[0].PriceFactor != 0.1 || models[1].PriceFactor != nil {
		t.Fatal("价格倍率必须区分实际数值与缺失字段")
	}
}

// 带 tool_calls 的 assistant content=null → content=""（上游拒 null，实测 "" 即 200）
func TestNormalizeOutboundNullContentWithToolCalls(t *testing.T) {
	msgs := []interface{}{
		map[string]interface{}{"role": "user", "content": "hi"},
		map[string]interface{}{
			"role":    "assistant",
			"content": nil,
			"tool_calls": []interface{}{
				map[string]interface{}{"id": "c1", "type": "function",
					"function": map[string]interface{}{"name": "ls", "arguments": "{}"}},
			},
		},
		map[string]interface{}{"role": "tool", "tool_call_id": "c1", "content": "ok"},
	}
	out := normalizeOutboundMessages(msgs)
	a := out[1].(map[string]interface{})
	if a["content"] != "" {
		t.Fatalf("带 tool_calls 的 null content 应补成空串，got %v", a["content"])
	}
	// 普通 assistant 的 content:null 合法，不应凭空造空回复
	plain := []interface{}{map[string]interface{}{"role": "assistant", "content": nil}}
	out2 := normalizeOutboundMessages(plain)
	if out2[0].(map[string]interface{})["content"] != nil {
		t.Fatal("不带 tool_calls 的 null content 不应被改")
	}
}

// developer→system 时摘 tool_calls（tool_calls 只能挂 assistant，否则其后的
// tool 没有 assistant 可配对）；摘除后 content 修正不应再命中
func TestNormalizeOutboundDeveloperRole(t *testing.T) {
	msgs := []interface{}{
		map[string]interface{}{
			"role":    "developer",
			"content": nil,
			"tool_calls": []interface{}{
				map[string]interface{}{"id": "c1"},
			},
		},
	}
	out := normalizeOutboundMessages(msgs)
	m := out[0].(map[string]interface{})
	if m["role"] != "system" {
		t.Fatalf("developer 应转 system，got %v", m["role"])
	}
	if _, has := m["tool_calls"]; has {
		t.Fatal("developer 的 tool_calls 应被摘掉")
	}
}

func TestNormalizeOutboundPassthrough(t *testing.T) {
	msgs := []interface{}{
		map[string]interface{}{"role": "user", "content": "hi"},
		"not-a-map",
	}
	out := normalizeOutboundMessages(msgs)
	if out[1] != "not-a-map" {
		t.Fatal("非 map 条目应原样保留")
	}
}

// describeUpstreamError：真因在 details（JSON 字符串）里，顶层 message 只有
// "Error in upstream response"
func TestDescribeUpstreamErrorDigsDetails(t *testing.T) {
	frame := map[string]interface{}{
		"code":    "115",
		"message": "Error in upstream response",
		"details": `{"error":{"message":"Messages with role 'tool' must be a response to a preceding message with 'tool_calls'"}}`,
	}
	got := describeUpstreamError(frame)
	if !contains(got, "tool_calls") {
		t.Fatalf("details.error.message 应被挖出，got %q", got)
	}
	if !contains(got, "Error in upstream response") {
		t.Fatalf("顶层 message 应保留，got %q", got)
	}
	// details 非法 JSON：原文保留
	frame2 := map[string]interface{}{"code": "1", "message": "m", "details": "plain text detail"}
	if got := describeUpstreamError(frame2); !contains(got, "plain text detail") {
		t.Fatalf("非 JSON details 应原文保留，got %q", got)
	}
	// 无任何信息
	if got := describeUpstreamError(map[string]interface{}{}); got == "" {
		t.Fatal("空帧应返回兜底文案而非空串")
	}
}

func contains(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || len(sub) == 0 ||
		func() bool {
			for i := 0; i+len(sub) <= len(s); i++ {
				if s[i:i+len(sub)] == sub {
					return true
				}
			}
			return false
		}())
}

func TestAccountFallbackBeforeOutputAndBoundedConnectionRetries(t *testing.T) {
	oldBackoff := RetryBackoff
	RetryBackoff = func(int) time.Duration { return time.Millisecond }
	defer func() { RetryBackoff = oldBackoff }()
	for _, partial := range []bool{false, true} {
		t.Run(map[bool]string{false: "before-output", true: "after-output"}[partial], func(t *testing.T) {
			var primaryCalls, backupCalls atomic.Int32
			writeFrame := func(w http.ResponseWriter, body string, status int) {
				raw, _ := json.Marshal(map[string]any{"body": body, "statusCodeValue": status})
				_, _ = w.Write([]byte("data: " + string(raw) + "\n\n"))
			}
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				primaryCalls.Add(1)
				if partial {
					writeFrame(w, `{"choices":[{"delta":{"content":"first"}}]}`, 200)
					writeFrame(w, `{"message":"provider_error"}`, 503)
				} else {
					http.Error(w, "unavailable", 503)
				}
			}))
			defer primary.Close()
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				backupCalls.Add(1)
				writeFrame(w, `{"choices":[{"delta":{"content":"backup"},"finish_reason":"stop"}]}`, 200)
			}))
			defer backup.Close()
			makeBridge := func(url string) *Bridge {
				sess, e := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
				if e != nil {
					t.Fatal(e)
				}
				return &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: url}
			}
			b, b2 := makeBridge(primary.URL), makeBridge(backup.URL)
			ctx, timing := streamwatch.WithTiming(context.Background())
			switches := 0
			ctx = WithAccountFallback(ctx, func(ctx context.Context, model string, cause error) (*Bridge, error) { switches++; return b2, nil })
			var output strings.Builder
			err := b.CallQoderWithOpts(ctx, "codex", nil, "qfmodel", nil, CallOpts{}, func(d Delta) { output.WriteString(d.Content) })
			if partial {
				if err == nil || switches != 0 || backupCalls.Load() != 0 || output.String() != "first" {
					t.Fatal(err, switches, output.String())
				}
			} else {
				if err != nil || switches != 1 || primaryCalls.Load() != 3 || backupCalls.Load() != 1 || output.String() != "backup" || timing.Snapshot().Attempts != 4 {
					t.Fatal(err, switches, primaryCalls.Load(), output.String(), timing.Snapshot())
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ctx = WithAccountFallback(ctx, func(context.Context, string, error) (*Bridge, error) {
		t.Fatal("cancelled request switched account")
		return nil, nil
	})
	sess, _ := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
	b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: "http://localhost:1"}
	if err := b.CallQoderWithOpts(ctx, "codex", nil, "qfmodel", nil, CallOpts{}, func(Delta) {}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
func TestRetryAfterFormats(t *testing.T) {
	if retryAfterDelay("120") != 120*time.Second || retryAfterDelay("bad") != 0 || retryAfterDelay("-2") != 0 {
		t.Fatal("invalid numeric Retry-After")
	}
	delay := retryAfterDelay(time.Now().Add(time.Minute).UTC().Format(http.TimeFormat))
	if delay < 58*time.Second || delay > time.Minute {
		t.Fatal(delay)
	}
}

type failedStreamWriter struct {
	*httptest.ResponseRecorder
	marker string
}

func (w *failedStreamWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.marker) {
		return 0, errors.New("client write failed")
	}
	return w.ResponseRecorder.Write(p)
}
func TestQoderStreamingDeliveryFailurePreservesUsage(t *testing.T) {
	for _, protocol := range []string{"chat", "anthropic"} {
		for _, terminal := range []bool{false, true} {
			t.Run(fmt.Sprint(protocol, terminal), func(t *testing.T) {
				var calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					raw, _ := json.Marshal(map[string]any{"body": `{"choices":[{"delta":{"content":"answer"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, "statusCodeValue": 200})
					w.Write([]byte("data: " + string(raw) + "\n\n"))
				}))
				defer srv.Close()
				sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
				if err != nil {
					t.Fatal(err)
				}
				b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
				marker := "answer"
				if terminal {
					if protocol == "chat" {
						marker = "[DONE]"
					} else {
						marker = "message_stop"
					}
				}
				w := &failedStreamWriter{httptest.NewRecorder(), marker}
				req := map[string]any{"model": "qfmodel", "stream": true, "messages": []any{map[string]any{"role": "user", "content": "hello"}}}
				var result ServeResult
				if protocol == "chat" {
					result, err = b.ServeChat(context.Background(), w, req)
				} else {
					result, err = b.ServeClaude(context.Background(), w, req)
				}
				if err == nil || !strings.Contains(err.Error(), "client write failed") || result.InputTokens != 10 || result.OutputTokens != 5 || calls.Load() != 1 {
					t.Fatal(result, err, calls.Load())
				}
			})
		}
	}
}

func (w *failedStreamWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }

func TestQoderNativeReasoningControlsReachUpstream(t *testing.T) {
	for _, protocol := range []string{"chat", "anthropic", "responses"} {
		for _, tc := range []struct {
			name     string
			controls map[string]any
			want     bool
			native   any
			effort   string
		}{
			{"default", nil, true, nil, ""},
			{"disabled", map[string]any{"thinking": map[string]any{"type": "disabled"}}, false, false, ""},
			{"adaptive", map[string]any{"thinking": map[string]any{"type": "adaptive"}}, true, nil, ""},
			{"effort-off", map[string]any{"reasoning_effort": "none"}, false, false, ""},
			{"native-effort", map[string]any{"reasoning": map[string]any{"effort": "high"}}, true, true, "high"},
			{"unsupported-effort", map[string]any{"reasoning_effort": "max"}, true, nil, ""},
			{"other-account", map[string]any{"reasoning_effort": "high"}, true, nil, ""},
		} {
			t.Run(protocol+"/"+tc.name, func(t *testing.T) {
				var actual map[string]any
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					encoded, err := io.ReadAll(r.Body)
					if err != nil {
						t.Error(err)
						return
					}
					rawBody, err := cosy.Decode(string(encoded))
					if err != nil {
						t.Error(err)
						return
					}
					if err := json.Unmarshal(rawBody, &actual); err != nil {
						t.Error(err)
						return
					}
					raw, _ := json.Marshal(map[string]any{"body": `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`, "statusCodeValue": 200})
					w.Write([]byte("data: " + string(raw) + "\n\n"))
				}))
				defer srv.Close()
				sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
				if err != nil {
					t.Fatal(err)
				}
				b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{"model_config": map[string]any{"is_reasoning": true}, "parameters": map[string]any{}}, chatStreamURL: srv.URL}
				if tc.name != "other-account" {
					b.thinkingCatalog.Store(&map[string]qoderThinking{"qfmodel": {efforts: []string{"high"}, canDisable: true}})
				}
				req := map[string]any{"model": "qfmodel", "max_tokens": float64(128), "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "input": "hi"}
				for k, v := range tc.controls {
					req[k] = v
				}
				switch protocol {
				case "chat":
					_, err = b.ServeChat(context.Background(), httptest.NewRecorder(), req)
				case "anthropic":
					_, err = b.ServeClaude(context.Background(), httptest.NewRecorder(), req)
				case "responses":
					_, err = b.ServeCodex(context.Background(), httptest.NewRecorder(), req)
				}
				if err != nil {
					t.Fatal(err)
				}
				mc, _ := actual["model_config"].(map[string]any)
				if mc["is_reasoning"] != tc.want {
					t.Fatal("native control lost", actual)
				}
				params, _ := actual["parameters"].(map[string]any)
				effort, _ := params["reasoning_effort"].(string)
				if params["enable_thinking"] != tc.native || effort != tc.effort {
					t.Fatal("native effort did not respect account catalog", params)
				}
				if params["max_tokens"] != float64(128) {
					t.Fatal("output budget lost", actual)
				}
			})
		}
	}
}

func TestQoderStreamReadLifecycle(t *testing.T) {
	for _, mode := range []string{"last-line", "early-stop", "cancel", "read-error"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			opened := make(chan struct{})
			closed := make(chan struct{})
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				defer close(closed)
				if mode == "read-error" {
					w.Header().Set("Content-Length", "100")
				}
				if mode == "cancel" {
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
					close(opened)
					<-r.Context().Done()
					return
				}
				io.WriteString(w, "data: first\n\n")
				if mode == "early-stop" {
					w.(http.Flusher).Flush()
					<-r.Context().Done()
					return
				}
				if mode == "last-line" {
					io.WriteString(w, "data: final")
				}
			}))
			defer func() { cancel(); srv.Close() }()
			sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "cancel" {
				go func() {
					select {
					case <-opened:
						cancel()
					case <-ctx.Done():
					}
				}()
			}
			var lines []string
			err = NewBearerClient(sess).openStreamLines(ctx, srv.URL+"/chat", map[string]any{"fixture": true}, nil, func(line string) bool { lines = append(lines, line); return mode != "early-stop" })
			switch mode {
			case "last-line":
				if err != nil || len(lines) != 2 || lines[1] != "data: final" {
					t.Fatal(lines, err)
				}
			case "early-stop":
				if err != nil || len(lines) != 1 {
					t.Fatal(lines, err)
				}
			case "cancel":
				if !errors.Is(err, context.Canceled) || len(lines) != 0 {
					t.Fatal(lines, err)
				}
			case "read-error":
				if !errors.Is(err, io.ErrUnexpectedEOF) || len(lines) != 1 {
					t.Fatal(lines, err)
				}
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("body left open")
			}
			if calls.Load() != 1 {
				t.Fatal("read lifecycle replayed POST", calls.Load())
			}
		})
	}
}
func legacyLineDispatchForBenchmark(ctx context.Context, body io.ReadCloser, onLine func(string) bool) error {
	watch := streamwatch.NewWatch(body, ctx, 0, 0)
	defer watch.Close()
	defer body.Close()
	lines := make(chan string)
	errs := make(chan error, 1)
	done := make(chan struct{})
	defer close(done)
	go func() {
		buffer, release := streamwatch.BorrowLineBuffer()
		defer release()
		s := bufio.NewScanner(watch.Reader(body))
		s.Buffer(buffer, streamwatch.DefaultMaxLineBytes)
		for s.Scan() {
			select {
			case lines <- s.Text():
			case <-ctx.Done():
				errs <- ctx.Err()
				return
			case <-done:
				return
			}
		}
		errs <- s.Err()
	}()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-errs:
			if watch.Err() != nil {
				return watch.Err()
			}
			return err
		case line := <-lines:
			if line != "" && !onLine(line) {
				return nil
			}
		}
	}
}
func BenchmarkQoderStreamReadDispatch(b *testing.B) {
	wire := strings.Repeat("data: {\"fixture\":\"synthetic line dispatch\"}\n\n", 1000)
	for _, legacy := range []bool{true, false} {
		name := "direct"
		if legacy {
			name = "channel"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				count := 0
				callback := func(string) bool { count++; return true }
				body := io.NopCloser(strings.NewReader(wire))
				var err error
				if legacy {
					err = legacyLineDispatchForBenchmark(context.Background(), body, callback)
				} else {
					err = readStreamLines(context.Background(), body, callback)
				}
				if err != nil || count != 1000 {
					b.Fatal(count, err)
				}
			}
		})
	}
}

func TestQoderInterleavedToolFragments(t *testing.T) {
	var merged toolFragments
	for range 1024 {
		for j := range 2 {
			args := []string{"a", "b"}[j]
			merged.add([]any{map[string]any{"index": j, "function": map[string]any{"arguments": args}}})
		}
	}
	calls := SortedToolCalls(merged.calls)
	if len(calls) != 2 {
		t.Fatal(len(calls))
	}
	for i, c := range calls {
		if c["function"].(map[string]any)["arguments"] != strings.Repeat([]string{"a", "b"}[i], 1024) {
			t.Fatal("corrupted parallel arguments", i)
		}
	}
}

func TestQoderAggregateSeparatesReusedIndex(t *testing.T) {
	merged := map[int]map[string]any{}
	var indexes protocol.ToolCallIndexes
	for _, raw := range []string{
		`[{"index":0,"id":"a","function":{"name":"read","arguments":"{\"path\":"}}]`,
		`[{"index":0,"function":{"arguments":"\"A\"}"}}]`,
		`[{"index":0,"id":"b","function":{"name":"read","arguments":"{\"path\":\"B\"}"}}]`,
	} {
		var calls []any
		_ = json.Unmarshal([]byte(raw), &calls)
		MergeToolCallChunks(merged, calls, &indexes)
	}
	calls := SortedToolCalls(merged)
	if len(calls) != 2 {
		t.Fatal("calls merged", calls)
	}
	for i, call := range calls {
		var args map[string]string
		if err := json.Unmarshal([]byte(call["function"].(map[string]any)["arguments"].(string)), &args); err != nil || args["path"] != []string{"A", "B"}[i] {
			t.Fatal("arguments corrupted", call, err)
		}
	}
}

func TestQoderStatelessToolMergeKeepsMissingIndexCompatibility(t *testing.T) {
	merged := map[int]map[string]any{}
	for _, id := range []string{"a", "b", "a"} {
		MergeToolCallChunks(merged, []any{map[string]any{"id": id, "function": map[string]any{"name": "read", "arguments": " "}}})
	}
	if len(merged) != 2 || merged[0]["id"] != "a" || merged[1]["id"] != "b" || merged[0]["function"].(map[string]any)["arguments"] != "  " {
		t.Fatal("stateless merge regressed", merged)
	}
}

func TestDispatcherRecoversBareToolJSONWithNoDeclaredTools(t *testing.T) {
	for _, bad := range []bool{false, true} {
		var failure error
		var output []Delta
		dispatch := deltaDispatcher(func(d Delta) { output = append(output, d) }, &failure)
		text := `{"tool_calls":[{"name":"unlisted","arguments":{"n":1}}]}`
		if bad {
			text = `{"tool_calls":[`
		}
		for _, b := range []byte(text) {
			raw, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": string([]byte{b})}}}})
			frame, _ := json.Marshal(map[string]any{"body": string(raw), "statusCodeValue": 200})
			if !dispatch("data: " + string(frame)) {
				break
			}
		}
		inner := `{"choices":[{"delta":{},"finish_reason":"stop"}]}`
		frame, _ := json.Marshal(map[string]any{"body": inner, "statusCodeValue": 200})
		dispatch("data: " + string(frame))
		if bad {
			if failure == nil {
				t.Fatal("partial tool accepted")
			}
			continue
		}
		if failure != nil {
			t.Fatal(failure)
		}
		calls := 0
		finish := ""
		for _, d := range output {
			calls += len(d.ToolCalls)
			if d.FinishReason != "" {
				finish = d.FinishReason
			}
		}
		if calls != 1 || finish != "tool_calls" {
			t.Fatal("tool lost", output)
		}
	}
}

func TestKimiCallOnlyTextPreservesToolsAndOtherContent(t *testing.T) {
	calls := []any{map[string]any{"id": "c", "function": map[string]any{"name": "read", "arguments": "{\"path\":\"a\"}"}}}
	image := []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.invalid/image"}}}
	messages := []any{
		map[string]any{"role": "assistant", "content": nil, "tool_calls": calls},
		map[string]any{"role": "assistant", "content": "", "tool_calls": calls, "reasoning_content": "kept"},
		map[string]any{"role": "assistant", "content": "text", "tool_calls": calls},
		map[string]any{"role": "assistant", "content": image, "tool_calls": calls},
		map[string]any{"role": "tool", "content": "", "tool_call_id": "c"},
	}
	before, _ := json.Marshal(messages)
	out := kimiToolCallText(messages)
	for i := 0; i < 2; i++ {
		if out[i].(map[string]any)["content"] != " " {
			t.Fatal(out)
		}
	}
	for i := 2; i < len(messages); i++ {
		a, _ := json.Marshal(out[i])
		b, _ := json.Marshal(messages[i])
		if string(a) != string(b) {
			t.Fatal("changed nonempty content", i)
		}
	}
	after, _ := json.Marshal(messages)
	if string(before) != string(after) {
		t.Fatal("mutated source")
	}
	once, _ := json.Marshal(out)
	twice, _ := json.Marshal(kimiToolCallText(out))
	if string(once) != string(twice) {
		t.Fatal("not idempotent")
	}
}

func TestContextLimitInsideProviderFailure(t *testing.T) {
	const detail = `{"type":"provider_error","message":"Error in upstream response","details":{"error":{"message":"This model's maximum context length is 1,048,576 tokens. However, you requested 1050184 tokens."}}}`
	for _, e := range []*UpstreamError{NewUpstreamError(400, detail), NewStreamBusinessError(detail), NewUpstreamError(502, detail)} {
		if ErrorStatus(e) != 400 || isRetryableStreamError(e) || wireError(e, "")["type"] != "context_length_exceeded" || !strings.Contains(e.Message, "1050184") {
			t.Fatal(e)
		}
	}
	if e := NewUpstreamError(400, `{"type":"provider_error","message":"Error in upstream response"}`); ErrorStatus(e) != 502 || !isRetryableStreamError(e) {
		t.Fatal(e)
	}
}

func TestQoderFilesWithImages(t *testing.T) {
	file := map[string]any{"type": "input_file", "filename": "note.txt", "file_data": "T0s="}
	parts := []any{file, map[string]any{"type": "file", "file": map[string]any{"file_url": "https://example.org/private"}}}
	for _, image := range []bool{false, true} {
		if image {
			parts = append(parts, map[string]any{"type": "input_image", "image_url": "https://example.org/image"})
		}
		msg := ConvertIncomingMessage(map[string]any{"role": "user", "content": parts}, false)
		raw, _ := json.Marshal(msg)
		if !strings.Contains(string(raw), "OK") || !strings.Contains(string(raw), "not read") || strings.Contains(string(raw), "private") || strings.Contains(string(raw), "example.org/image") != image || file["type"] != "input_file" {
			t.Fatal(string(raw))
		}
	}
}

func TestQoderToolChoiceWire(t *testing.T) {
	requests := make(chan map[string]any, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		raw, err := cosy.Decode(string(data))
		var body map[string]any
		if err != nil || json.Unmarshal([]byte(raw), &body) != nil {
			t.Error("invalid wire body")
		}
		requests <- body
		data, _ = json.Marshal(map[string]any{"statusCodeValue": 200, "body": `{"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}]}`})
		fmt.Fprintf(w, "data: %s\n\n", data)
	}))
	defer server.Close()
	sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{"tools": []any{"old"}}, chatStreamURL: server.URL}
	fn := func(name string) any {
		return map[string]any{"type": "function", "function": map[string]any{"name": name, "parameters": map[string]any{"type": "object"}}}
	}
	for i, serve := range []func(context.Context, http.ResponseWriter, map[string]any) (ServeResult, error){b.ServeChat, b.ServeCodex, b.ServeClaude} {
		for _, mode := range []string{"none", "named", "required", "allowed"} {
			tools := []any{fn("lookup"), fn("other")}
			var choice any = mode
			switch mode {
			case "named":
				choice = fn("lookup")
				if i == 1 {
					choice = map[string]any{"type": "function", "name": "lookup"}
				}
				if i == 2 {
					choice = map[string]any{"type": "tool", "name": "lookup"}
				}
			case "allowed":
				if i != 0 {
					continue
				}
				choice = map[string]any{"type": "allowed_tools", "allowed_tools": map[string]any{"mode": "required", "tools": []any{fn("lookup")}}}
			}
			if i != 0 {
				tools = []any{map[string]any{"name": "lookup", "type": "function"}, map[string]any{"name": "other", "type": "function"}}
				if i == 2 {
					tools = []any{map[string]any{"name": "lookup", "input_schema": map[string]any{"type": "object"}}, map[string]any{"name": "other", "input_schema": map[string]any{"type": "object"}}}
					if mode != "named" {
						if mode == "required" {
							choice = map[string]any{"type": "any"}
						} else {
							choice = map[string]any{"type": "none"}
						}
					}
				}
			}
			req := map[string]any{"model": "jmodel", "input": "hi", "messages": []any{map[string]any{"role": "user", "content": "hi"}}, "tools": tools, "tool_choice": choice}
			if i == 0 && mode == "none" {
				req["messages"] = []any{
					map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "history_id", "type": "function", "function": map[string]any{"name": "other", "arguments": "{}"}}}},
					map[string]any{"role": "tool", "tool_call_id": "history_id", "content": "previous"},
					map[string]any{"role": "user", "content": "hi"},
				}
			}
			if _, err := serve(t.Context(), httptest.NewRecorder(), req); err != nil {
				t.Fatal(i, mode, err)
			}
			body := <-requests
			sent, _ := json.Marshal(body["tools"])
			history, _ := json.Marshal(body["messages"])
			if i == 0 && mode == "none" && strings.Count(string(history), "history_id") != 2 {
				t.Fatal("lost historical tool pair", string(history))
			}
			if strings.Contains(string(sent), "lookup") != (mode != "none") || strings.Contains(string(sent), "other") != (mode == "required") || strings.Contains(string(sent), "old") || strings.Contains(string(history), requireFunction) != (mode != "none") {
				t.Fatal(i, mode, string(sent), string(history))
			}
		}
	}
}

func TestQoderTextSelection(t *testing.T) {
	for _, tc := range []struct {
		allowed map[string]bool
		recover bool
	}{
		{nil, true}, {map[string]bool{}, false}, {map[string]bool{"other": true}, false}, {map[string]bool{"lookup": true}, true},
	} {
		var failure error
		var plain, finish string
		calls := 0
		dispatch := dispatchWithTools(func(d Delta) {
			plain += d.Content
			calls += len(d.ToolCalls)
			if d.FinishReason != "" {
				finish = d.FinishReason
			}
		}, &failure, tc.allowed)
		const content = `{"tool_calls":[{"name":"lookup","arguments":{"q":1}}]}`
		for i := 0; i <= len(content); i++ {
			chunk := map[string]any{"delta": map[string]any{"content": content[i:min(i+1, len(content))]}}
			if i == len(content) {
				chunk["finish_reason"] = "stop"
			}
			raw, _ := json.Marshal(map[string]any{"choices": []any{chunk}})
			msg, _ := json.Marshal(map[string]any{"body": string(raw), "statusCodeValue": 200})
			dispatch("data: " + string(msg))
		}
		if failure != nil || tc.recover && (calls != 1 || plain != "" || finish != "tool_calls") || !tc.recover && (calls != 0 || plain != content || finish != "stop") {
			t.Fatal(tc, plain, finish, calls, failure)
		}
	}
}

func TestQoderExplicitSelectionResponse(t *testing.T) {
	const raw = `{"tool_calls":[{"name":"other","arguments":{"q":1}}]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": raw}, "finish_reason": "stop"}}})
		event, _ := json.Marshal(map[string]any{"statusCodeValue": 200, "body": string(body)})
		fmt.Fprintf(w, "data: %s\n\n", event)
	}))
	defer srv.Close()
	sess, err := cosy.NewSession(cosy.AuthIdentity{Uid: "fixture", UserType: "personal_standard"}, "fixture", "fixture", "fixture")
	if err != nil {
		t.Fatal(err)
	}
	b := &Bridge{sess: sess, client: NewBearerClient(sess), templateBase: map[string]any{}, chatStreamURL: srv.URL}
	fn := map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "parameters": map[string]any{"type": "object"}}}
	for _, choice := range []any{"none", fn, map[string]any{"type": "allowed_tools", "allowed_tools": map[string]any{"mode": "auto", "tools": []any{fn}}}, "auto"} {
		req := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "hi"}}, "tools": []any{fn}, "tool_choice": choice}
		w := httptest.NewRecorder()
		if _, err := b.ServeChat(t.Context(), w, req); err != nil {
			t.Fatal(err)
		}
		var out struct {
			Choices []struct {
				Message struct {
					Content string
					Calls   []any `json:"tool_calls"`
				}
			}
		}
		if json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Choices) != 1 {
			t.Fatal(w.Body.String())
		}
		m := out.Choices[0].Message
		if choice == "auto" && len(m.Calls) != 1 || choice != "auto" && (m.Content != raw || len(m.Calls) != 0) {
			t.Fatal(choice, m)
		}
	}
}
