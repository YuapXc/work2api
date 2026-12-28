// Runtime describes protocol-aware channels owned by one gateway instance.
package provider

import (
	"context"
	"net/http"
	"time"
)

// Protocol is the client-facing wire protocol of an inference request.
type Protocol string

const (
	ProtocolChat      Protocol = "chat"
	ProtocolAnthropic Protocol = "anthropic"
	ProtocolResponses Protocol = "responses"
	ProtocolSystemOne Protocol = "systemone"
)

// CatalogModel is one namespaced model a provider contributes to /v1/models.
// ID already includes the namespace prefix (e.g. "qoder/qmodel").
type CatalogModel struct {
	ID         string
	Name       string
	Vision     bool
	Modalities []string
	MaxOutput  int
	Context    int
	Extra      map[string]any // merged verbatim into the exposed catalog entry
}

// SelectedCatalog projects requested physical IDs with the same visibility as Models.
type SelectedCatalog interface {
	SelectedModels(context.Context, map[string]bool) []CatalogModel
}

type QueueDiagnostics struct {
	Waits          int      `json:"waits"`
	WaitMS         int64    `json:"wait_ms"`
	Queries        int      `json:"queries"`
	FirstCount     *float64 `json:"first_count,omitempty"`
	LastCount      *float64 `json:"last_count,omitempty"`
	Queued         *bool    `json:"queued,omitempty"`
	Available      *bool    `json:"available,omitempty"`
	LastHTTPStatus int      `json:"last_http_status,omitempty"`
	ExitReason     string   `json:"exit_reason"`
}

// UsageReport is what Serve returns for the shared usage logger + pool bookkeeping.
type UsageReport struct {
	InvalidTokens        bool
	Queue                *QueueDiagnostics
	Recorded             bool // runtime emitted attempt and final records through the shared logger
	NoRouteReplay        bool // upstream already consumed or continued this turn
	TokensKnown          *bool
	AccountUID           string
	InputTokens          int
	OutputTokens         int
	Status               string // "ok" | "incomplete" | "error"
	Error                string
	Input                string
	Output               string
	Reasoning            string
	Effort               string
	Credits              *float64
	CachedTokens         *int
	ReasoningTokens      *int
	CacheCreationTokens  *int
	FinishReason         string
	RequestedLimits      map[string]int
	EffectiveLimits      map[string]int
	UpstreamRoute        string
	UpstreamModel        string
	UpstreamFinishReason string
}

// ServeRequest carries a single inference call to a Runtime.
type ServeRequest struct {
	InputNormalized      bool // core-owned metadata, never read from the client JSON
	CatalogModelResolved bool // physical key already resolved before authorization

	Caller   Caller
	Protocol Protocol
	Payload  map[string]any // parsed client body; Payload["model"] is still namespaced
	Writer   http.ResponseWriter
	AppName  string
	// Headers carries the client's original request headers. Runtimes that
	// derive session affinity from header signals (opencode's x-session-id
	// family) read them here; it is nil for callers without a real request.
	Headers http.Header
}

// Runtime is the inference contract for default and namespaced channels. Implementations
// own their own credential source, signing, upstream and streaming; they convert
// to/from the client Protocol themselves (reusing core/protocol where useful).
type Runtime interface {
	// Name is the stable registry key.
	Name() string
	// Prefix is the model namespace this runtime owns, incl. trailing slash
	// (e.g. "qoder/"). Empty prefix declares the single default channel.
	Prefix() string
	// Ready reports whether the runtime has at least one usable credential.
	Ready() bool
	// Models returns the runtime's namespaced catalog entries (may be empty).
	Models(ctx context.Context) []CatalogModel
	// Serve handles one request end-to-end, writing the client response to
	// req.Writer. The returned UsageReport is logged by the caller.
	Serve(ctx context.Context, req ServeRequest) (UsageReport, error)
}

// ModelRefresher discovers models on explicit or scheduled refresh. Ordinary
// Models calls remain read-only snapshots for management/catalog polling.
type ModelRefresher interface{ RefreshModels(context.Context) error }

type CatalogNameResolver interface {
	// Return the wire model ID even for an unknown literal; known distinguishes a catalog or mapping hit.
	ResolveCatalogName(Protocol, string, func(modelID, accountUID string) bool) (string, bool, error)
}

// BackgroundMaintainer participates in the shared cancellable scheduler.
type BackgroundMaintainer interface {
	Maintain(context.Context, map[string]string, time.Time)
}

type CheckinCalendar struct {
	History    map[string][]string `json:"history"`
	Today      string              `json:"today"`
	WindowDate string              `json:"window_date"`
	Timezone   string              `json:"timezone"`
}

type CheckinHistorian interface {
	CheckinHistory(context.Context, int) (CheckinCalendar, error)
}

// AdminData is a provider's self-describing management snapshot. Each provider
// fills only what it has: workbuddy has a rich account pool + credits + checkin;
// qoder has one active/local account + region + checkin + quota; opencode has no
// accounts (config key tiers) and no checkin/credits. The WebUI renders columns
// and actions from Capabilities rather than assuming one uniform shape.
type AdminData struct {
	Budgets      []BudgetPool // disjoint channel-owned balances for overview estimation
	Maintenance  []MaintenanceOption
	ConfigEditor string            // identifies an optional frontend editor extension, not a generic config schema
	DisplayName  string            // e.g. "Qoder"
	Ready        bool              // has a usable credential/config
	Default      bool              // the un-namespaced default provider (workbuddy)
	Capabilities []string          // subset of: accounts, models, checkin, credits, oauth, upload, config, local_detect, add_account
	Accounts     []map[string]any  // provider-shaped account rows (may be empty)
	Resources    []ResourceSummary // typed, credential-free per-resource management metadata
	Models       []map[string]any  // provider-shaped model rows (namespaced ids)
	Status       map[string]any    // summary numbers for the overview card
	Notes        string            // guidance when not ready (e.g. how to configure)
}

// AdminRuntime is an optional capability: a Runtime that exposes management data.
type AdminRuntime interface {
	Runtime
	AdminData(ctx context.Context) AdminData
}

// Checkiner is an optional capability: a runtime that can perform a checkin.
type Checkiner interface {
	AdminCheckin(ctx context.Context) (map[string]any, error)
}

// CreditRefresher is an optional capability: a runtime that can refresh quota.
type CreditRefresher interface {
	AdminRefreshCredits(ctx context.Context) (map[string]any, error)
}

// OAuthRuntime is an optional capability: a runtime that can add an account via a
// browser device-authorization (scan) login. The WebUI renders OAuthOptions as
// form fields (e.g. qoder's region), calls OAuthBegin to get a login URL/QR, then
// polls OAuthPoll until status is "ready" (account saved) or "error".
type OAuthRuntime interface {
	// OAuthOptions returns selectable begin options, e.g.
	// [{"key":"region","label":"区域","values":[{"value":"cn","label":"国内"},...]}].
	OAuthOptions() []map[string]any
	// OAuthBegin starts a login; returns {login_id, login_url}.
	OAuthBegin(opts map[string]any) (map[string]any, error)
	// OAuthPoll reports {status: "pending"|"ready"|"error", message?, account?}.
	OAuthPoll(loginID string) (map[string]any, error)
}

// OAuthCallbackRuntime supports remote deployments where the provider redirects
// the browser to loopback: authenticated managers submit that exact callback.
type OAuthCallbackRuntime interface {
	OAuthComplete(loginID, callback string) error
}

// AccountManager is an optional capability: a runtime that supports per-account
// management actions (matching workbuddy's activate/rename/delete). Each returns
// an error the caller surfaces; unsupported actions may return an error.
type AccountManager interface {
	// ActivateAccount makes the given account the one used for requests.
	ActivateAccount(id string) error
	// RenameAccount sets a display name/alias for the account.
	RenameAccount(id, name string) error
	// DeleteAccount removes the account.
	DeleteAccount(id string) error
}

// AccountImporter is an optional capability: a runtime that can add an account
// from a pasted personal access token (no browser/scan flow needed — the
// headless-server path). qoder implements it by exchanging the PAT for a job
// token (cosy.ExchangeJobToken) exactly like upstream qoder2api's
// AddAccountByPAT. The method validates the token against the upstream, saves
// the account + secret, makes it active, and returns a summary row.
type AccountImporter interface {
	// AddAccountByToken validates token (per its own scheme), persists the
	// account and returns {id, label, region?} or an error.
	AddAccountByToken(ctx context.Context, token string, opts map[string]any) (map[string]any, error)
}

// ConfigRuntime is an optional capability: a runtime whose credentials/settings
// are edited as a config document from the WebUI (opencode's key tiers). The
// document is admin-only and may contain secrets. SaveConfigDoc validates and
// persists the patch, then hot-reloads the runtime (typically via ReplaceRuntime).
type ConfigRuntime interface {
	// ConfigDoc returns the current editable config for display.
	ConfigDoc() (map[string]any, error)
	// SaveConfigDoc merges the patch, validates, persists and reloads.
	SaveConfigDoc(patch map[string]any) error
}

// CredentialExporter is an optional capability: a runtime that can hand its
// current credentials to the admin credential-export endpoint so the operator
// can migrate them to another deployment/project. The returned document may
// contain long-lived secrets — it is served only through the admin surface.
type CredentialExporter interface {
	// ExportCredentials returns {accounts: [...], note?: string} describing each
	// credential in a form the target project can import, or an error.
	ExportCredentials() (map[string]any, error)
}

// RequestPreparer validates provider-specific inputs and observes sessions before
// common admission. It must not dispatch upstream or acquire execution slots.
type RequestPreparer interface {
	PrepareRequest(context.Context, ServeRequest) (context.Context, func(), error)
}

// PortalProvider declares eligibility for existing portal keys. Unsupported
// providers remain inaccessible until ownership/permissions are implemented.
type PortalProvider interface{ SupportsPortal() bool }

type PortalModel struct {
	ID         string
	Accounts   map[string]bool
	FreeSource bool
}

// PortalCatalog supplies channel facts. The gateway applies user and Key policy.
// A nil models filter requests the complete catalog; other filters use canonical model IDs.
type PortalCatalog interface {
	PortalModels(ctx context.Context, models map[string]bool, discoverFree bool, eligibleForFreeEvidence func(uid string) bool) []PortalModel
}

func NewPortalModel(id string, accounts []string, free bool) PortalModel {
	scope := make(map[string]bool, len(accounts))
	for _, uid := range accounts {
		scope[uid] = true
	}
	return PortalModel{ID: id, Accounts: scope, FreeSource: free && len(scope) > 0}
}

// StateSource declares provider-owned files for coordinated online snapshots.
type StateSource struct {
	Path     string
	Required bool
}
type StateOwner interface{ StateSources() []StateSource }

// WarmMaintainer performs provider initialization in the cancellable scheduler.
type WarmMaintainer interface{ Warm(context.Context) }

// HealthReporter returns a read-only local health snapshot, never an upstream probe.
type HealthReporter interface{ HealthSnapshot() map[string]any }
