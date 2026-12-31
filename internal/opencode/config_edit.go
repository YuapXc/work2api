package opencode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// saveMu serializes config saves so two concurrent WebUI writes can't both
// build a runtime and race on the registry swap (which would leak the
// overwritten runtime's background goroutines).
var saveMu sync.Mutex

// ConfigDoc returns the editable OpenCode config for the WebUI. It works even
// when the runtime is currently inert (no file yet): it falls back to the
// on-disk file, then to defaults, so the operator can add the first key.
func (rt *Runtime) ConfigDoc() (map[string]any, error) {
	cfg := rt.baseConfig()
	active := map[string]any{"zen": 0, "go": 0}
	if rt.ready {
		active["zen"] = rt.zenNodes.Len()
		active["go"] = rt.goKeyCount()
	}
	return map[string]any{
		"config_path":     rt.path,
		"ready":           rt.ready,
		"zen_keys":        cfg.ZenKeys,
		"go_keys":         cfg.GoKeys,
		"anonymous":       cfg.Anonymous,
		"prefer":          string(cfg.Prefer),
		"active":          active,
		"go_subscription": rt.subscriptionView(),
	}, nil
}

// SaveConfigDoc merges the patch (zen_keys/go_keys/anonymous/prefer) into the
// current config, validates it, writes opencode.json, then hot-reloads the
// runtime by swapping the registry entry and stopping this instance's loops.
func (rt *Runtime) SaveConfigDoc(patch map[string]any) error {
	saveMu.Lock()
	defer saveMu.Unlock()

	registry := rt.registry.Load()
	if registry == nil || !registry.IsCurrent(rt) {
		return fmt.Errorf("运行时配置已变更，请刷新后保存")
	}
	cfg := rt.baseConfig()
	if v, ok := patch["zen_keys"]; ok {
		cfg.ZenKeys = toStringSlice(v)
	}
	if v, ok := patch["go_keys"]; ok {
		cfg.GoKeys = toStringSlice(v)
	}
	if models, ok := patch["key_models"].(map[string][]string); ok {
		cfg.KeyModels = models
	}
	if v, ok := patch["anonymous"].(bool); ok {
		cfg.Anonymous = v
	}
	if v, ok := patch["prefer"].(string); ok && v != "" {
		cfg.Prefer = Tier(v)
	}

	validated, err := Normalize(rt.path, cfg)
	if err != nil {
		return err
	}
	if err := writeConfigFile(rt.path, validated); err != nil {
		return fmt.Errorf("写入配置失败：%w", err)
	}

	newRt, err := newConfigured(validated, rt.path, rt.logger)
	if err != nil {
		return fmt.Errorf("重载失败：%w", err)
	}
	// Inherit the live catalog so the reloaded runtime routes correctly in the
	// window before its first async refresh (avoids the empty-catalog fallback
	// that would send Responses/Anthropic models as Chat).
	if rt.ready && rt.catalog != nil {
		newRt.catalog.CopyState(rt.catalog)
		if newRt.cfg.Upstream.Zen != rt.cfg.Upstream.Zen {
			newRt.catalog.clearModelRejections(TierZen, "")
		}
		if newRt.cfg.Upstream.Go != rt.cfg.Upstream.Go {
			newRt.catalog.clearModelRejections(TierGo, "")
		}
		if newRt.anonymousBase() != rt.anonymousBase() {
			newRt.catalog.clearModelRejections(TierZen, anonymousModelScope)
		}
	}
	newRt.subscriptionMu.Lock()
	newRt.goSubscription = rt.subscription()
	newRt.subscriptionMu.Unlock()
	newRt.ZenCorrectionEnabled = rt.ZenCorrectionEnabled
	newRt.BindRegistry(registry)
	if err := registry.Replace(rt, newRt); err != nil {
		_ = newRt.Close()
		return err
	}
	_ = rt.Close()
	return nil
}

// ExportCredentials implements provider.CredentialExporter: the zen/go key
// tiers plus the prefer setting, enough to reconstruct the credential half of
// opencode.json on another deployment (protocol overrides omitted — they are
// tuning, not credentials).
func (rt *Runtime) ExportCredentials() (map[string]any, error) {
	cfg := rt.baseConfig()
	out := map[string]any{
		"zen_keys":  cfg.ZenKeys,
		"go_keys":   cfg.GoKeys,
		"prefer":    string(cfg.Prefer),
		"anonymous": cfg.Anonymous,
	}
	if active, c := rt.subscriptionSnapshot(); active {
		out["go_subscription"] = c
	}
	return out, nil
}

// baseConfig picks the best starting point: the live config when ready, else
// the on-disk file if it parses, else opencode2api defaults.
func (rt *Runtime) baseConfig() Config {
	if rt.ready {
		return rt.cfg
	}
	if rt.path != "" {
		if cfg, err := LoadConfig(rt.path); err == nil {
			return cfg
		}
	}
	return defaultConfig()
}

func writeConfigFile(path string, cfg Config) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

func toStringSlice(v any) []string {
	if values, ok := v.([]string); ok {
		return append([]string{}, values...)
	}
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if s, ok := item.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}
