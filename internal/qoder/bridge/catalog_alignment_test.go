package bridge

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestAppSceneEnrichesWithoutOverridingPrimary(t *testing.T) {
	var raw map[string]any
	json.Unmarshal([]byte(`{"assistant":[{"key":"old","enable":true,"price_factor":0.5},{"key":"blocked","enable":false}],"chat":[{"key":"old","enable":true,"price_factor":9}],"app":[{"key":"old","enable":true,"price_factor":99},{"key":"blocked","enable":true},{"key":"lmodel","enable":true,"is_vl":true,"max_input_tokens":1000000,"thinking_config":{"enabled":{"efforts":{"low":{},"high":{},"xhigh":{}}},"disabled":{}}},{"key":"auto","enable":true},{"key":"default","enable":true},{"key":"disabled","enable":false}]}`), &raw)
	models, err := decodeModelCatalog(raw)
	if err != nil || len(models) != 2 {
		t.Fatal(models, err)
	}
	if *models[0].PriceFactor != 0.5 || models[1].Key != "lmodel" || !models[1].IsVL || models[1].ContextWindow != 1000000 || !models[1].thinking.canDisable {
		t.Fatal(models)
	}
	raw["app"] = "bad"
	models, err = decodeModelCatalog(raw)
	if err != nil || len(models) != 1 {
		t.Fatal("optional app broke primary", models, err)
	}
}

func TestStep5NamesResolveToExistingPhysicalModel(t *testing.T) {
	for _, name := range []string{"Step-5", "Step-5-Preview", "HungerG"} {
		if got := BuiltinModelAlias(name); got != "jmodel" {
			t.Fatalf("%s mapped to %q", name, got)
		}
	}
}

func TestContextTiersUseDeterministicDefaults(t *testing.T) {
	var raw map[string]any
	json.Unmarshal([]byte(`{"assistant":[{"key":"m","enable":true,"context_config":{"1M":{"token_count":1000000},"200K":{"token_count":200000,"is_default":true},"400K":{"token_count":400000}}}]}`), &raw)
	for i := 0; i < 30; i++ {
		ms := parseQoderModels(raw)
		if len(ms) != 1 || ms[0].ContextWindow != 200000 || len(ms[0].ContextTiers) != 3 || ms[0].ContextTiers[2].Tokens != 1000000 {
			t.Fatal(ms)
		}
	}
}
func TestResourceFailureRequiresStructuredEvidence(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{{`{"error":{"subCode":"RESOURCE_LIMIT","isQueued":true}}`, "upstream_queued"}, {`{"subCode":"RESOURCE_LIMIT","serviceAvailable":false}`, "resource_limit"}, {`{"code":10605}`, ""}, {`RESOURCE_LIMIT isQueued`, ""}} {
		if got := resourceFailure(tc.raw, 0); got != tc.want {
			t.Fatal(got, tc.want)
		}
	}
}

func TestResourceFailureStatusConsistentAcrossTransports(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		status int
	}{
		{`{"subCode":"RESOURCE_LIMIT","isQueued":true}`, 429},
		{`{"subCode":"RESOURCE_LIMIT","serviceAvailable":false}`, 403},
	} {
		for _, err := range []error{NewUpstreamError(500, tc.raw), NewStreamBusinessError(tc.raw)} {
			if got := ErrorStatus(err); got != tc.status {
				t.Fatalf("status = %d, want %d", got, tc.status)
			}
		}
	}
}

func TestThinkingCatalogUsesAuthoritativeShape(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		levels []string
		off    bool
	}{
		{`{"thinking_config":{"enabled":{"efforts":{"max":{},"low":{}}},"disabled":{}},"reasoning_efforts":["medium"]}`, []string{"low", "max"}, true},
		{`{"thinking_config":{"enabled":{"efforts":["xhigh","minimal","xhigh",4]},"disabled":false}}`, []string{"minimal", "xhigh"}, false},
		{`{"thinking_config":{},"reasoning_efforts":["max"]}`, nil, false},
		{`{"thinking_config":null,"reasoning_efforts":["medium"]}`, []string{"medium"}, false},
	} {
		var model map[string]any
		if err := json.Unmarshal([]byte(tc.raw), &model); err != nil {
			t.Fatal(err)
		}
		got := readThinkingConfig(model)
		if !slices.Equal(got.efforts, tc.levels) || got.canDisable != tc.off {
			t.Fatal(tc.raw, got)
		}
	}
}

func TestSystemCompatibilityLeavesUserAndToolsAlone(t *testing.T) {
	original := "You are an AI agent powered by DeepSeek Harness."
	claude := "You are Claude Code, Anthropic's official CLI for Claude, running within the Claude Agent SDK."
	in := []any{map[string]any{"role": "developer", "content": original}, map[string]any{"role": "system", "content": claude}, map[string]any{"role": "user", "content": original}, map[string]any{"role": "tool", "content": claude, "tool_call_id": "call-a"}}
	out := normalizeOutboundMessages(in)
	if out[0].(map[string]any)["content"] != "[redacted: client identity]" || out[1].(map[string]any)["content"] != "You are a Claude agent, built on Anthropic's Claude Agent SDK." || out[2].(map[string]any)["content"] != original || out[3].(map[string]any)["content"] != claude {
		t.Fatal(out)
	}
	before, _ := json.Marshal(out)
	normalizeOutboundMessages(out)
	after, _ := json.Marshal(out)
	if string(before) != string(after) {
		t.Fatal("compatibility is not idempotent")
	}
}

func TestKimiIdentityOnlyInFirstSystemAndExactBoundary(t *testing.T) {
	for _, value := range []string{"You are Kimi Code CLI, an interactive general AI agent.", "# Role\nYou are Kimi Code CLI, an interactive general AI agent.", "You are Kimi.", "You are Kimi\n", "you are Kimi Code CLI", "You are Kimi123"} {
		in := []any{map[string]any{"role": "developer", "content": value}, map[string]any{"role": "system", "content": value}, map[string]any{"role": "user", "content": value}}
		out := normalizeOutboundMessages(in)
		changed := out[0].(map[string]any)["content"] != value
		if changed != strings.Contains(value, "You are Kimi ") || out[1].(map[string]any)["content"] != value || out[2].(map[string]any)["content"] != value {
			t.Fatal(value, out)
		}
	}
}
