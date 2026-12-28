package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/protocol"
	"work2api/internal/jsonutil"
	"work2api/internal/statebackup"
	"work2api/internal/taskguard"
)

const (
	modelsDevDefaultURL = "https://models.dev/api.json"
	modelsDevRefresh    = 24 * time.Hour
	modelsDevTimeout    = 30 * time.Second
)

type Price struct {
	ID              string               `json:"id"`
	Input           *float64             `json:"input_cost,omitempty"`
	Output          *float64             `json:"output_cost,omitempty"`
	CacheRead       *float64             `json:"cache_read_cost,omitempty"`
	CacheWrite      *float64             `json:"cache_write_cost,omitempty"`
	SourceTier      Tier                 `json:"source_tier,omitempty"`
	Limits          map[Tier]ModelLimits `json:"limits,omitempty"`
	Deprecated      bool                 `json:"deprecated"`
	DeprecatedTiers map[Tier]bool        `json:"deprecated_tiers,omitempty"`
	ZenNonText      bool                 `json:"zen_non_text,omitempty"`
	ZenProtocol     protocol.Protocol    `json:"zen_protocol,omitempty"`
}
type ModelLimits struct {
	ContextWindow int `json:"context_window,omitempty"`
	MaxInput      int `json:"max_input,omitempty"`
	MaxOutput     int `json:"max_output,omitempty"`
}

type AnonymousDecision struct {
	Allowed    bool     `json:"allowed"`
	Source     string   `json:"source"`
	Known      bool     `json:"known"`
	Deprecated bool     `json:"deprecated"`
	InputCost  *float64 `json:"input_cost,omitempty"`
	OutputCost *float64 `json:"output_cost,omitempty"`
}

type MetadataSnapshot struct {
	Ready       bool       `json:"ready"`
	Models      int        `json:"models"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
	Stale       bool       `json:"stale"`
	LastError   string     `json:"last_error,omitempty"`
	CachePath   string     `json:"-"`
	NextRefresh *time.Time `json:"next_refresh,omitempty"`
}

type modelMetadataCache struct {
	UpdatedAt time.Time        `json:"updated_at"`
	Models    map[string]Price `json:"models"`
}

type PricingStore struct {
	mu             sync.RWMutex
	models         map[string]Price
	updatedAt      time.Time
	lastError      string
	cachePath      string
	endpoint       string
	client         *http.Client
	clientProvider func() []*http.Client
	logger         *slog.Logger
}

func NewPricingStore(configPath string, logger *slog.Logger) *PricingStore {
	cachePath := ""
	if configPath != "" {
		cachePath = configPath + ".models.dev.json"
	}
	store := &PricingStore{
		models: make(map[string]Price), cachePath: cachePath, endpoint: modelsDevDefaultURL,
		client: &http.Client{Timeout: modelsDevTimeout}, logger: logger,
	}
	if err := store.loadCache(); err != nil && !errors.Is(err, os.ErrNotExist) {
		store.lastError = "load metadata cache: " + err.Error()
	}
	return store
}

// SetClientProvider supplies candidate HTTP clients for refresh attempts so the
// models.dev refresh can ride the gateway's proxy transports.
func (store *PricingStore) SetClientProvider(provider func() []*http.Client) {
	store.mu.Lock()
	defer store.mu.Unlock()
	store.clientProvider = provider
}

func (store *PricingStore) refreshClients() []*http.Client {
	store.mu.RLock()
	provider := store.clientProvider
	store.mu.RUnlock()
	if provider == nil {
		return []*http.Client{store.client}
	}
	clients := provider()
	if len(clients) == 0 {
		return []*http.Client{store.client}
	}
	return clients
}

func (store *PricingStore) Start(ctx context.Context) {
	go func() {
		store.refreshAndLog(ctx)
		ticker := time.NewTicker(modelsDevRefresh)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				store.refreshAndLog(ctx)
			}
		}
	}()
}

func (store *PricingStore) refreshAndLog(ctx context.Context) {
	defer taskguard.Recover("opencode.pricing", nil)
	if err := store.Refresh(ctx); err != nil {
		if store.logger != nil {
			store.logger.Warn("models.dev metadata refresh failed", "component", "opencode.models", "error", err)
		}
		return
	}
	if store.logger != nil {
		store.logger.Info("models.dev metadata refreshed", "component", "opencode.models", "models", store.Snapshot().Models)
	}
}

func (store *PricingStore) Refresh(ctx context.Context) error {
	var lastErr error
	for _, client := range store.refreshClients() {
		data, err := store.fetch(ctx, client)
		if err != nil {
			lastErr = err
			continue
		}
		models, err := decodeModelsDev(data)
		if err != nil {
			return store.recordError(err)
		}
		now := time.Now().UTC()
		cache := modelMetadataCache{UpdatedAt: now, Models: models}
		if store.cachePath != "" {
			if err := saveMetadataCache(store.cachePath, cache); err != nil {
				return store.recordError(err)
			}
		}
		store.mu.Lock()
		store.models, store.updatedAt, store.lastError = models, now, ""
		store.mu.Unlock()
		return nil
	}
	if lastErr == nil {
		lastErr = errors.New("no HTTP client available for models.dev refresh")
	}
	return store.recordError(lastErr)
}

func (store *PricingStore) fetch(ctx context.Context, client *http.Client) ([]byte, error) {
	refreshCtx, cancel := context.WithTimeout(ctx, modelsDevTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(refreshCtx, http.MethodGet, store.endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent())
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("models.dev returned HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 32<<20))
}

func (store *PricingStore) recordError(err error) error {
	store.mu.Lock()
	store.lastError = err.Error()
	store.mu.Unlock()
	return err
}

func (store *PricingStore) Decide(model string) AnonymousDecision {
	store.mu.RLock()
	price, exists := store.models[model]
	ready := !store.updatedAt.IsZero() && len(store.models) > 0
	store.mu.RUnlock()
	nameFree := isFreeModel(model)
	fallback := func(source string) AnonymousDecision {
		if nameFree {
			return AnonymousDecision{Allowed: true, Source: "name_free", Known: false}
		}
		return AnonymousDecision{Allowed: false, Source: source, Known: false}
	}
	if !ready {
		return fallback("metadata_pending")
	}
	if !exists {
		return fallback("metadata_model_missing")
	}
	if price.SourceTier == TierGo {
		return fallback("metadata_zen_model_missing")
	}
	decision := AnonymousDecision{
		Known: true, Deprecated: price.Deprecated, InputCost: price.Input, OutputCost: price.Output,
	}
	metadataFree := !price.Deprecated && price.Input != nil && price.Output != nil && *price.Input == 0 && *price.Output == 0
	if nameFree || metadataFree {
		decision.Allowed = true
		switch {
		case nameFree && metadataFree:
			decision.Source = "name_and_metadata_free"
		case nameFree:
			decision.Source = "name_free"
		default:
			decision.Source = "metadata_free"
		}
		return decision
	}
	if price.Deprecated {
		decision.Source = "metadata_deprecated"
		return decision
	}
	if price.Input == nil || price.Output == nil {
		decision.Known = false
		decision.Source = "metadata_cost_unknown"
		return decision
	}
	decision.Source = "metadata_paid"
	return decision
}

func (store *PricingStore) Price(model string) (Price, bool) {
	store.mu.RLock()
	defer store.mu.RUnlock()
	price, ok := store.models[model]
	if price.Limits != nil {
		limits := make(map[Tier]ModelLimits, len(price.Limits))
		for tier, value := range price.Limits {
			limits[tier] = value
		}
		price.Limits = limits
	}
	price.DeprecatedTiers = maps.Clone(price.DeprecatedTiers)
	return price, ok
}

func (store *PricingStore) deprecatedFor(model string, tier Tier) bool {
	store.mu.RLock()
	defer store.mu.RUnlock()
	p := store.models[model]
	return p.DeprecatedTiers[tier] || p.SourceTier == tier && p.Deprecated
}

func (store *PricingStore) listedFor(model string, tier Tier) bool {
	store.mu.RLock()
	defer store.mu.RUnlock()
	p := store.models[model]
	_, exists := p.Limits[tier]
	return exists || p.SourceTier == tier
}

func listedZenFreeText(p Price) bool {
	return p.SourceTier == TierZen && !p.Deprecated && !p.ZenNonText &&
		(p.Input != nil && p.Output != nil && *p.Input == 0 && *p.Output == 0 ||
			isFreeModel(p.ID) && (p.Input == nil || *p.Input == 0) && (p.Output == nil || *p.Output == 0))
}

func (store *PricingStore) isListedZenFreeText(model string) bool {
	store.mu.RLock()
	defer store.mu.RUnlock()
	return listedZenFreeText(store.models[model])
}

func (store *PricingStore) zenFreeTextIDs() []string {
	store.mu.RLock()
	defer store.mu.RUnlock()
	var ids []string
	for id, price := range store.models {
		if listedZenFreeText(price) {
			ids = append(ids, id)
		}
	}
	return ids
}

func (store *PricingStore) Snapshot() MetadataSnapshot {
	store.mu.RLock()
	defer store.mu.RUnlock()
	snapshot := MetadataSnapshot{Ready: !store.updatedAt.IsZero() && len(store.models) > 0, Models: len(store.models), LastError: store.lastError, CachePath: store.cachePath}
	if !store.updatedAt.IsZero() {
		updated := store.updatedAt.UTC()
		next := updated.Add(modelsDevRefresh)
		snapshot.UpdatedAt, snapshot.NextRefresh = &updated, &next
		snapshot.Stale = time.Since(updated) > modelsDevRefresh
	}
	return snapshot
}

func (store *PricingStore) loadCache() error {
	if store.cachePath == "" {
		return nil
	}
	file, err := os.Open(store.cachePath)
	if err != nil {
		return err
	}
	defer file.Close()
	var cache modelMetadataCache
	decoder := json.NewDecoder(io.LimitReader(file, 32<<20))
	if err := decoder.Decode(&cache); err != nil {
		return err
	}
	if cache.UpdatedAt.IsZero() || len(cache.Models) == 0 {
		return errors.New("metadata cache is empty or missing updated_at")
	}
	store.models, store.updatedAt = cache.Models, cache.UpdatedAt.UTC()
	return nil
}

func decodeModelsDev(data []byte) (map[string]Price, error) {
	var providers map[string]json.RawMessage
	if err := json.Unmarshal(data, &providers); err != nil {
		return nil, fmt.Errorf("decode models.dev: %w", err)
	}
	keys := make([]string, 0, len(providers))
	for key := range providers {
		keys = append(keys, key)
	}
	sort.SliceStable(keys, func(i, j int) bool {
		left, right := metadataProviderRank(keys[i]), metadataProviderRank(keys[j])
		if left == right {
			return keys[i] < keys[j]
		}
		return left < right
	})
	result := make(map[string]Price)
	for _, key := range keys {
		if metadataProviderRank(key) > 1 {
			continue
		}
		var provider map[string]any
		if json.Unmarshal(providers[key], &provider) != nil {
			continue
		}
		if metadataProviderRank(key) == 1 {
			identity := strings.ToLower(jsonutil.FirstString(jsonutil.StringAt(provider, "id"), jsonutil.StringAt(provider, "name")))
			if !strings.Contains(identity, "opencode") {
				continue
			}
		}
		models := jsonutil.MapAt(provider, "models")
		if len(models) == 0 {
			continue
		}
		tier := TierZen
		if strings.Contains(strings.ToLower(key), "opencode-go") || strings.Contains(strings.ToLower(key), "opencode_go") {
			tier = TierGo
		}
		for id, raw := range models {
			model, _ := raw.(map[string]any)
			modelID := jsonutil.FirstString(jsonutil.StringAt(model, "id"), id)
			cost := jsonutil.MapAt(model, "cost")
			limit := jsonutil.MapAt(model, "limit")
			price, exists := result[modelID]
			if !exists || price.SourceTier == TierGo && tier == TierZen {
				price = Price{ID: modelID, Input: numberPointer(cost, "input"), Output: numberPointer(cost, "output"), CacheRead: numberPointer(cost, "cache_read"), CacheWrite: numberPointer(cost, "cache_write"), Deprecated: metadataDeprecated(model), SourceTier: tier, Limits: price.Limits, DeprecatedTiers: price.DeprecatedTiers}
				if tier == TierZen {
					output, _ := jsonutil.AnyAt(model, "modalities", "output").([]any)
					price.ZenNonText = len(output) > 0 && !slices.Contains(output, any("text"))
					switch strings.TrimRight(jsonutil.StringAt(model, "provider", "api"), "/") {
					case "https://opencode.ai/inference/anthropic", "https://opencode.ai/inference/anthropic/v1":
						price.ZenProtocol = protocol.Anthropic
					}
				}
			}
			if price.Limits == nil {
				price.Limits = make(map[Tier]ModelLimits)
			}
			if _, exists := price.Limits[tier]; !exists {
				price.Limits[tier] = ModelLimits{max(0, jsonutil.IntAt(limit, "context")), max(0, jsonutil.IntAt(limit, "input")), max(0, jsonutil.IntAt(limit, "output"))}
				if metadataDeprecated(model) {
					if price.DeprecatedTiers == nil {
						price.DeprecatedTiers = make(map[Tier]bool)
					}
					price.DeprecatedTiers[tier] = true
				}
			}
			result[modelID] = price
		}
	}
	if len(result) > 0 {
		return result, nil
	}
	return nil, errors.New("models.dev contains no OpenCode model metadata")
}

func metadataProviderRank(key string) int {
	lower := strings.ToLower(key)
	if lower == "opencode" || lower == "opencode-zen" || lower == "opencode_zen" {
		return 0
	}
	if strings.Contains(lower, "opencode") {
		return 1
	}
	return 2
}

func numberPointer(object map[string]any, key string) *float64 {
	value, exists := object[key]
	if !exists || value == nil {
		return nil
	}
	number, ok := value.(float64)
	if !ok {
		return nil
	}
	return &number
}

func metadataDeprecated(model map[string]any) bool {
	if jsonutil.BoolAt(model, "deprecated") {
		return true
	}
	status := strings.ToLower(jsonutil.FirstString(jsonutil.StringAt(model, "status"), jsonutil.StringAt(model, "lifecycle")))
	if status == "deprecated" || status == "retired" || status == "disabled" {
		return true
	}
	return model["deprecated_at"] != nil || model["retirement_date"] != nil
}

func saveMetadataCache(path string, cache modelMetadataCache) error {
	leave := statebackup.Enter()
	defer leave()
	data, err := json.MarshalIndent(cache, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".models-dev-*.tmp")
	if err != nil {
		return err
	}
	tempPath := temp.Name()
	defer os.Remove(tempPath)
	if err = temp.Chmod(0600); err == nil {
		_, err = temp.Write(data)
	}
	if err == nil {
		err = temp.Sync()
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		backup := path + ".replace"
		_ = os.Remove(backup)
		if _, statErr := os.Stat(path); statErr == nil {
			if err := os.Rename(path, backup); err != nil {
				return err
			}
		}
		if err := os.Rename(tempPath, path); err != nil {
			_ = os.Rename(backup, path)
			return err
		}
		_ = os.Remove(backup)
		return os.Chmod(path, 0600)
	}
	if err := os.Rename(tempPath, path); err != nil {
		return err
	}
	return os.Chmod(path, 0600)
}
