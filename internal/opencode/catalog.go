package opencode

import (
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"work2api/internal/core/protocol"
)

// Metadata carries per-model capability fields surfaced through the catalog.
type Metadata struct {
	Deprecated       bool              `json:"deprecated,omitempty"`
	ContextWindow    int               `json:"context_window,omitempty"`
	MaxInput         int               `json:"max_input,omitempty"`
	MaxOutput        int               `json:"max_output,omitempty"`
	Reasoning        bool              `json:"reasoning,omitempty"`
	ToolCall         bool              `json:"tool_call,omitempty"`
	StructuredOutput bool              `json:"structured_output,omitempty"`
	InputModalities  []string          `json:"input_modalities,omitempty"`
	OutputModalities []string          `json:"output_modalities,omitempty"`
	ReasoningOptions []ReasoningOption `json:"reasoning_options,omitempty"`
	Cost             *ModelCost        `json:"cost,omitempty"`
}

// These are published reference prices, not measured subscription charges.
type ModelCost struct {
	Input      *float64 `json:"input,omitempty"`
	Output     *float64 `json:"output,omitempty"`
	CacheRead  *float64 `json:"cache_read,omitempty"`
	CacheWrite *float64 `json:"cache_write,omitempty"`
}

type ReasoningOption struct {
	Type   string   `json:"type"`
	Values []string `json:"values,omitempty"`
	Min    *int     `json:"min,omitempty"`
	Max    *int     `json:"max,omitempty"`
}

// Route describes how a model reaches an upstream, per tier.
type Route struct {
	ID        string
	Tier      Tier
	Protocol  protocol.Protocol
	Protocols map[Tier]protocol.Protocol
	Anonymous bool
	GoZenFree bool
	KeyTiers  []Tier
}

func (r Route) ProtocolFor(tier Tier) protocol.Protocol {
	if p := r.Protocols[tier]; p != "" {
		return p
	}
	return r.Protocol
}

type Catalog struct {
	mu              sync.RWMutex
	zen             map[string]bool
	goModels        map[string]bool
	protocols       map[string]protocol.Protocol
	nativeProtocols map[Tier]map[string]protocol.Protocol
	unsupported     map[Tier]map[string]bool
	modelMeta       map[Tier]map[string]Metadata
	updatedAt       time.Time
	prefer          Tier
	pricing         *PricingStore
	cachePath       string
	cacheSource     string
	stale           bool
	refreshAfter    time.Duration
	rejected        map[rejectedModel]time.Time
	customZen       bool
	customGo        bool
	customAnonymous bool
	zenFreeOnGo     bool
}

type rejectedModel struct {
	model, scope string
	tier         Tier
}

const anonymousModelScope = "anonymous"
const zenFreeOnGoScope = "go-zen-free"

func officialInferenceURL(raw string) bool {
	if officialGoBase(raw) {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "opencode.ai") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	switch strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1") {
	case "/zen", "/inference", "/inference/openai", "/inference/anthropic":
		return true
	}
	return false
}

func officialGoBase(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "opencode.ai") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	switch strings.TrimSuffix(strings.TrimRight(u.Path, "/"), "/v1") {
	case "/zen/go", "/inference/go", "/inference/go/openai", "/inference/go/anthropic":
		return true
	}
	return false
}

func (c *Catalog) setModelOrigins(zen, goBase, anonymous string) {
	custom := func(raw string) bool {
		base, err := url.Parse(raw)
		return err != nil || base.Scheme != "https" || !strings.EqualFold(base.Hostname(), "opencode.ai")
	}
	c.customZen, c.customGo, c.customAnonymous = custom(zen), custom(goBase), custom(anonymous)
	c.zenFreeOnGo = officialGoBase(goBase)
}

type CatalogSnapshot struct {
	Zen         int       `json:"zen"`
	Go          int       `json:"go"`
	Total       int       `json:"total"`
	Exposed     int       `json:"exposed"`
	UpdatedAt   time.Time `json:"updated_at,omitempty"`
	CacheSource string    `json:"cache_source,omitempty"`
	Stale       bool      `json:"stale"`
}

func NewCatalog(prefer Tier, overrides map[string]string) *Catalog {
	protocols := make(map[string]protocol.Protocol, len(overrides))
	for model, p := range overrides {
		protocols[model] = protocol.Protocol(p)
	}
	return &Catalog{
		zen: map[string]bool{}, goModels: map[string]bool{}, protocols: protocols,
		nativeProtocols: map[Tier]map[string]protocol.Protocol{TierZen: {}, TierGo: {}},
		unsupported:     map[Tier]map[string]bool{TierZen: {}, TierGo: {}}, prefer: prefer,
		cacheSource: "none",
	}
}

func (c *Catalog) SetPricingStore(store *PricingStore) {
	c.mu.Lock()
	c.pricing = store
	c.mu.Unlock()
}

func (c *Catalog) SetCachePath(path string) {
	c.mu.Lock()
	c.cachePath = path
	c.mu.Unlock()
}

// CopyState transfers the in-memory catalog (model sets, per-tier native
// protocols, unsupported set, metadata, freshness) from source into c. Used on
// config hot-reload so the new runtime inherits the live catalog instead of
// starting from the on-disk cache — which, if missing/stale, would make every
// model look available on any tier and default to the Chat protocol until the
// first async refresh lands (mirrors upstream RuntimeManager.Apply CopyState).
func (c *Catalog) CopyState(source *Catalog) {
	if source == nil {
		return
	}
	source.mu.RLock()
	zen := cloneBools(source.zen)
	goModels := cloneBools(source.goModels)
	native := map[Tier]map[string]protocol.Protocol{TierZen: {}, TierGo: {}}
	unsupported := map[Tier]map[string]bool{TierZen: {}, TierGo: {}}
	for _, tier := range []Tier{TierZen, TierGo} {
		native[tier] = cloneProtocols(source.nativeProtocols[tier])
		unsupported[tier] = cloneBools(source.unsupported[tier])
	}
	meta := cloneModelMeta(source.modelMeta)
	updatedAt := source.updatedAt
	cacheSource := source.cacheSource
	stale := source.stale
	rejected := maps.Clone(source.rejected)
	source.mu.RUnlock()

	c.mu.Lock()
	c.zen, c.goModels, c.nativeProtocols, c.unsupported = zen, goModels, native, unsupported
	c.modelMeta, c.updatedAt, c.cacheSource, c.stale = meta, updatedAt, cacheSource, stale
	c.rejected = rejected
	c.mu.Unlock()
}

func (c *Catalog) SetRefreshInterval(interval time.Duration) {
	c.mu.Lock()
	c.refreshAfter = interval
	c.mu.Unlock()
}

func (c *Catalog) ReplaceWithCapabilities(zen, goModels []string, native map[Tier]map[string]protocol.Protocol, unsupported map[Tier]map[string]bool, metadata map[Tier]map[string]Metadata) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if zen != nil {
		c.zen = toSet(zen)
	}
	if goModels != nil {
		c.goModels = toSet(goModels)
	}
	if native != nil {
		for _, tier := range []Tier{TierZen, TierGo} {
			if protocols, ok := native[tier]; ok {
				c.nativeProtocols[tier] = cloneProtocols(protocols)
			}
		}
	}
	if unsupported != nil {
		for _, tier := range []Tier{TierZen, TierGo} {
			if models, ok := unsupported[tier]; ok {
				c.unsupported[tier] = cloneBools(models)
			}
		}
	}
	if metadata != nil {
		c.modelMeta = cloneModelMeta(metadata)
	}
	c.updatedAt = time.Now().UTC()
	c.cacheSource = "live"
	c.stale = false
}

// Fingerprint returns a compact signature of the live catalog content (tier
// model sets + per-tier protocol/unsupported maps). Callers compare successive
// fingerprints to decide whether a periodic refresh actually changed anything —
// keeping unchanged refreshes out of the info-level log.
func (c *Catalog) Fingerprint() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	var b strings.Builder
	for _, tier := range []Tier{TierZen, TierGo} {
		b.WriteString(string(tier))
		b.WriteByte(':')
		for _, id := range sortedSetKeys(c.tierSetLocked(tier)) {
			b.WriteString(id)
			b.WriteByte(',')
		}
		b.WriteString("|p:")
		for _, id := range sortedMapKeys(c.nativeProtocols[tier]) {
			fmt.Fprintf(&b, "%s=%s,", id, c.nativeProtocols[tier][id])
		}
		b.WriteString("|u:")
		for _, id := range sortedSetKeys(c.unsupported[tier]) {
			if c.unsupported[tier][id] {
				b.WriteString(id)
				b.WriteByte(',')
			}
		}
		b.WriteByte(';')
	}
	return b.String()
}

func (c *Catalog) tierSetLocked(tier Tier) map[string]bool {
	if tier == TierZen {
		return c.zen
	}
	return c.goModels
}

func (c *Catalog) Route(model string, hasZenKeys, hasGoKeys, hasAnonymous bool) (Route, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.routeLocked(model, hasZenKeys, hasGoKeys, hasAnonymous)
}

func (c *Catalog) routeLocked(model string, hasZenKeys, hasGoKeys, hasAnonymous bool) (Route, error) {
	keyTiers := c.keyTierOrderLocked(model, hasZenKeys, hasGoKeys)
	goOwn := c.goModels[model] || c.pricing != nil && c.pricing.listedFor(model, TierGo)
	goRejected := c.modelRejectedLocked(model, TierGo, "")
	zenFree := hasGoKeys && c.zenFreeOnGo && c.isZenFreeOnGoLocked(model)
	if zenFree && (!goOwn || goRejected) {
		p := c.zenFreeProtocolLocked(model)
		return Route{ID: model, Tier: TierZen, Protocol: p, Anonymous: true, GoZenFree: true}, nil
	}
	decision := c.anonymousDecision(model)
	if hasAnonymous && !(hasGoKeys && c.zenFreeOnGo && goOwn) && decision.Allowed && !c.modelRejectedLocked(model, TierZen, anonymousModelScope) && (c.protocols[model] != "" || !c.unsupported[TierZen][model]) &&
		(len(c.zen) == 0 && len(c.goModels) == 0 || c.zen[model] || c.goModels[model]) {
		protocols := c.protocolsForLocked(model, keyTiers, true)
		return Route{ID: model, Tier: TierZen, Protocol: protocols[TierZen], Protocols: protocols, Anonymous: true, KeyTiers: keyTiers}, nil
	}
	if len(keyTiers) > 0 {
		protocols := c.protocolsForLocked(model, keyTiers, zenFree)
		return Route{ID: model, Tier: keyTiers[0], Protocol: protocols[keyTiers[0]], Protocols: protocols, KeyTiers: keyTiers}, nil
	}
	return Route{}, fmt.Errorf("model %q is not available in the configured Zen or Go pools", model)
}

func (c *Catalog) goZenFreeRoute(model string) (Route, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.zenFreeOnGo && c.isZenFreeOnGoLocked(model) {
		return Route{ID: model, Tier: TierZen, Protocol: c.zenFreeProtocolLocked(model), Anonymous: true, GoZenFree: true}, true
	}
	return Route{}, false
}

func (c *Catalog) isZenFreeOnGoLocked(model string) bool {
	if c.pricing == nil || c.modelRejectedLocked(model, TierZen, zenFreeOnGoScope) ||
		c.unsupported[TierZen][model] && c.protocols[model] == "" {
		return false
	}
	output := c.modelMeta[TierZen][model].OutputModalities
	return (len(output) == 0 || slices.Contains(output, "text")) && c.pricing.isListedZenFreeText(model)
}

func (c *Catalog) protocolsForLocked(model string, keyTiers []Tier, includeZen bool) map[Tier]protocol.Protocol {
	protocols := make(map[Tier]protocol.Protocol, len(keyTiers)+1)
	if includeZen {
		protocols[TierZen] = c.zenFreeProtocolLocked(model)
	}
	for _, tier := range keyTiers {
		protocols[tier] = c.protocolForLocked(model, tier)
	}
	return protocols
}

func (c *Catalog) zenFreeProtocolLocked(model string) protocol.Protocol {
	if c.protocols[model] == "" && c.nativeProtocols[TierZen][model] == "" && c.pricing != nil {
		c.pricing.mu.RLock()
		p := c.pricing.models[model].ZenProtocol
		c.pricing.mu.RUnlock()
		if p != "" {
			return p
		}
	}
	return c.protocolForLocked(model, TierZen)
}

func (c *Catalog) protocolForLocked(model string, tier Tier) protocol.Protocol {
	if p := c.protocols[model]; p != "" {
		return p
	}
	if p := c.nativeProtocols[tier][model]; p != "" {
		return p
	}
	return protocol.Chat
}

func (c *Catalog) keyTierOrderLocked(model string, hasZenKeys, hasGoKeys bool) []Tier {
	catalogPending := len(c.zen) == 0 && len(c.goModels) == 0
	available := func(tier Tier) bool {
		switch tier {
		case TierZen:
			return hasZenKeys && (catalogPending || c.zen[model]) && c.tierSupportedLocked(model, TierZen) && !c.modelRejectedLocked(model, TierZen, "")
		case TierGo:
			return hasGoKeys && (catalogPending || c.goModels[model]) && c.tierSupportedLocked(model, TierGo) && !c.modelRejectedLocked(model, TierGo, "")
		default:
			return false
		}
	}
	order := []Tier{TierZen, TierGo}
	if c.prefer == TierGo {
		order[0], order[1] = order[1], order[0]
	}
	result := make([]Tier, 0, len(order))
	for _, tier := range order {
		if available(tier) {
			result = append(result, tier)
		}
	}
	return result
}

func (c *Catalog) anonymousDecision(model string) AnonymousDecision {
	if c.pricing != nil {
		return c.pricing.Decide(model)
	}
	return AnonymousDecision{Allowed: isFreeModel(model), Source: "name_fallback_metadata_pending"}
}

// IsFreeModel reports whether the catalog considers the model free-tier.
func (c *Catalog) IsFreeModel(model string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.anonymousDecision(model).Allowed
}

func isFreeModel(model string) bool {
	return strings.Contains(strings.ToLower(model), "free")
}

func (c *Catalog) List() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ids := c.modelIDsLocked()
	models := ids[:0]
	for _, model := range ids {
		if c.supportedLocked(model) {
			models = append(models, model)
		}
	}
	return models
}

func (c *Catalog) modelIDsLocked() []string {
	seen := make(map[string]bool, len(c.zen)+len(c.goModels))
	for model := range c.zen {
		seen[model] = true
	}
	for model := range c.goModels {
		seen[model] = true
	}
	return sortedSetKeys(seen)
}

// AvailableModels provides discovery with the same route filtering.
func (c *Catalog) AvailableModels(hasZenKeys, hasGoKeys, hasAnonymous bool) ([]Route, CatalogSnapshot) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	ids := c.modelIDsLocked()
	if hasGoKeys && c.zenFreeOnGo && c.pricing != nil {
		for _, id := range c.pricing.zenFreeTextIDs() {
			if !c.zen[id] && !c.goModels[id] {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
	}
	routes := make([]Route, 0, len(ids))
	for _, model := range ids {
		if route, err := c.routeLocked(model, hasZenKeys, hasGoKeys, hasAnonymous); err == nil && (route.GoZenFree || c.supportedLocked(model)) {
			routes = append(routes, route)
		}
	}
	snapshot := c.snapshotLocked(ids)
	snapshot.Exposed = len(routes)
	return routes, snapshot
}

func (c *Catalog) snapshotLocked(ids []string) CatalogSnapshot {
	exposed := 0
	for _, model := range ids {
		if c.supportedLocked(model) {
			exposed++
		}
	}
	stale := c.stale
	if !c.updatedAt.IsZero() && c.refreshAfter > 0 {
		stale = stale || time.Since(c.updatedAt) > max(2*c.refreshAfter, time.Minute)
	}
	return CatalogSnapshot{
		Zen: len(c.zen), Go: len(c.goModels), Total: len(ids), Exposed: exposed,
		UpdatedAt: c.updatedAt, CacheSource: c.cacheSource, Stale: stale,
	}
}

func (c *Catalog) Supported(model string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.supportedLocked(model)
}

// Retired reports whether the catalog knows the model but marks it unavailable
// in every tier. It is kept separate from Supported so callers can distinguish
// a retired upstream model from an unknown model or an unsupported protocol.
func (c *Catalog) Retired(model string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	known, retired := false, false
	for _, models := range []map[string]bool{c.zen, c.goModels} {
		if models[model] {
			known = true
		}
	}
	for _, metadata := range c.modelMeta {
		if md, ok := metadata[model]; ok {
			known = true
			retired = retired || md.Deprecated
		}
	}
	if c.pricing != nil {
		if _, ok := c.pricing.Price(model); ok {
			known = true
		}
		retired = retired || c.pricing.deprecatedFor(model, TierZen) && c.pricing.deprecatedFor(model, TierGo)
	}
	available := false
	if c.zen[model] && !c.modelRejectedLocked(model, TierZen, "") && c.tierSupportedLocked(model, TierZen) {
		available = true
	}
	if c.goModels[model] && !c.modelRejectedLocked(model, TierGo, "") && c.tierSupportedLocked(model, TierGo) {
		available = true
	}
	return known && retired && !available
}

// MetadataForTier returns the per-model metadata for the tier that will serve
// the request (anonymous routes always resolve to TierZen).
func (c *Catalog) MetadataForTier(model string, tier Tier) Metadata {
	c.mu.RLock()
	md, pricing := cloneMetadata(c.modelMeta[tier][model]), c.pricing
	c.mu.RUnlock()
	if pricing != nil {
		if price, ok := pricing.Price(model); ok {
			limits := price.Limits[tier]
			if md.ContextWindow == 0 {
				md.ContextWindow = limits.ContextWindow
			}
			if md.MaxInput == 0 {
				md.MaxInput = limits.MaxInput
			}
			if md.MaxOutput == 0 {
				md.MaxOutput = limits.MaxOutput
			}
			if md.Cost == nil && price.SourceTier == tier {
				md.Cost = publishedCost(map[string]any{"input": price.Input, "output": price.Output, "cache_read": price.CacheRead, "cache_write": price.CacheWrite})
			}
		}
	}
	return md
}

func (c *Catalog) supportedLocked(model string) bool {
	if len(c.zen) == 0 && len(c.goModels) == 0 {
		return true
	}
	if c.zen[model] && !c.modelRejectedLocked(model, TierZen, "") && c.tierSupportedLocked(model, TierZen) {
		return true
	}
	if c.goModels[model] && !c.modelRejectedLocked(model, TierGo, "") && c.tierSupportedLocked(model, TierGo) {
		return true
	}
	return false
}

func (c *Catalog) tierSupportedLocked(model string, tier Tier) bool {
	if c.protocols[model] != "" {
		return true
	}
	if c.unsupported[tier][model] {
		return false
	}
	if c.nativeProtocols[tier][model] != "" {
		return true
	}
	return len(c.zen) == 0 && len(c.goModels) == 0
}

func (c *Catalog) modelRejectedLocked(model string, tier Tier, scope string) bool {
	until, rejected := c.rejected[rejectedModel{model, scope, tier}]
	if rejected && time.Now().Before(until) {
		return true
	}
	if scope == anonymousModelScope && c.customAnonymous || scope == "" && (tier == TierZen && c.customZen || tier == TierGo && c.customGo) {
		return false
	}
	return c.modelMeta[tier][model].Deprecated ||
		c.pricing != nil && c.pricing.deprecatedFor(model, tier)
}

func (c *Catalog) subscriptionModelRejected(model, subscription string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.modelRejectedLocked(model, TierGo, subscription)
}

func (c *Catalog) rejectModel(model string, tier Tier, scope string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rejected == nil {
		c.rejected = make(map[rejectedModel]time.Time)
	}
	now := time.Now()
	for key, until := range c.rejected {
		if !now.Before(until) {
			delete(c.rejected, key)
		}
	}
	if len(c.rejected) >= 512 {
		var oldest rejectedModel
		var deadline time.Time
		for key, until := range c.rejected {
			if deadline.IsZero() || until.Before(deadline) {
				oldest, deadline = key, until
			}
		}
		delete(c.rejected, oldest)
	}
	c.rejected[rejectedModel{model, scope, tier}] = now.Add(6 * time.Hour)
}

func (c *Catalog) clearModelRejections(tier Tier, scope string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for key := range c.rejected {
		if key.tier == tier && key.scope == scope {
			delete(c.rejected, key)
		}
	}
}

func toSet(items []string) map[string]bool {
	out := make(map[string]bool, len(items))
	for _, item := range items {
		out[item] = true
	}
	return out
}

func cloneProtocols(source map[string]protocol.Protocol) map[string]protocol.Protocol {
	result := make(map[string]protocol.Protocol, len(source))
	for model, p := range source {
		result[model] = p
	}
	return result
}

func cloneBools(source map[string]bool) map[string]bool {
	result := make(map[string]bool, len(source))
	for model, value := range source {
		result[model] = value
	}
	return result
}

func cloneModelMeta(source map[Tier]map[string]Metadata) map[Tier]map[string]Metadata {
	result := map[Tier]map[string]Metadata{TierZen: {}, TierGo: {}}
	for _, tier := range []Tier{TierZen, TierGo} {
		for id, md := range source[tier] {
			result[tier][id] = cloneMetadata(md)
		}
	}
	return result
}

func sortedSetKeys(source map[string]bool) []string {
	result := make([]string, 0, len(source))
	for model, available := range source {
		if available {
			result = append(result, model)
		}
	}
	sort.Strings(result)
	return result
}

// sortedMapKeys returns the sorted keys of a string-keyed map.
func sortedMapKeys[V any](source map[string]V) []string {
	result := make([]string, 0, len(source))
	for id := range source {
		result = append(result, id)
	}
	sort.Strings(result)
	return result
}
