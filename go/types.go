package cevvo

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// ProviderName identifies a provider supported by Cevvo credential storage.
type ProviderName string

const (
	ProviderE2B     ProviderName = "e2b"
	ProviderDaytona ProviderName = "daytona"
	ProviderModal   ProviderName = "modal"
	ProviderRunPod  ProviderName = "runpod"
	ProviderLambda  ProviderName = "lambda"
	ProviderVast    ProviderName = "vast"
	ProviderCevvo   ProviderName = "cevvo"
)

// GPUPricingMode selects on-demand or spot GPU pricing.
type GPUPricingMode string

const (
	PricingOnDemand GPUPricingMode = "on-demand"
	PricingSpot     GPUPricingMode = "spot"
)

// ProviderKind classifies a provider entry.
type ProviderKind string

const (
	KindSandbox ProviderKind = "sandbox"
	KindGPU     ProviderKind = "gpu"
	KindPrices  ProviderKind = "prices"
)

// CredentialSource reports where a provider's required variables were loaded from.
type CredentialSource string

const (
	SourceEnv       CredentialSource = "env"
	SourceConfig    CredentialSource = "config"
	SourceEnvConfig CredentialSource = "env+config"
	SourceOption    CredentialSource = "option"
	SourceNone      CredentialSource = "none"
)

// RoutingPolicy controls candidate ordering in SandboxRouter and GPURouter.
type RoutingPolicy string

const (
	PolicyCheapest RoutingPolicy = "cheapest"
	PolicyPrefer   RoutingPolicy = "prefer"
)

// ProviderSpec describes the environment variables for one provider.
type ProviderSpec struct {
	ID          ProviderName
	Label       string
	Kind        ProviderKind
	Phase       int
	Supported   bool
	Note        string
	RequiredEnv []string
	OptionalEnv []string
	SecretEnv   []string
}

// ProviderStatus reports non-secret credential status for one provider.
type ProviderStatus struct {
	Provider          ProviderName     `json:"provider"`
	Label             string           `json:"label"`
	Kind              ProviderKind     `json:"kind"`
	Phase             int              `json:"phase"`
	Supported         bool             `json:"supported"`
	Note              string           `json:"note,omitempty"`
	Configured        bool             `json:"configured"`
	Source            CredentialSource `json:"source"`
	Variables         []string         `json:"variables"`
	OptionalVariables []string         `json:"optionalVariables"`
}

// Plan represents a provider subscription plan from GET /v1/prices.
type Plan struct {
	Name        string   `json:"name"`
	USDPerMonth *float64 `json:"usd_per_month,omitempty"`
	Includes    *string  `json:"includes,omitempty"`
}

// Source represents a citation attached to a sandbox pricing entry.
type Source struct {
	URL   string `json:"url"`
	Fact  string `json:"fact,omitempty"`
	Title string `json:"title,omitempty"`
}

// SandboxSummary mirrors a record returned in GET /v1/prices.
type SandboxSummary struct {
	Slug                   string         `json:"slug"`
	Name                   string         `json:"name"`
	Logo                   *string        `json:"logo,omitempty"`
	Category               string         `json:"category"`
	URL                    string         `json:"url"`
	PricingURL             *string        `json:"pricing_url"`
	Tagline                string         `json:"tagline"`
	Status                 string         `json:"status"`
	OpenSource             *string        `json:"open_source"`
	SelfHost               *bool          `json:"self_host"`
	GPU                    *string        `json:"gpu"`
	PricingModel           string         `json:"pricing_model"`
	Ref2CPU4GiBHourUSD     *float64       `json:"ref_2cpu_4gib_hour_usd"`
	CPUUSDPerVCPUHour      *float64       `json:"cpu_usd_per_vcpu_hour"`
	RAMUSDPerGiBHour       *float64       `json:"ram_usd_per_gib_hour"`
	SessionUSDPerHour      *float64       `json:"session_usd_per_hour"`
	PerCallUSD             *float64       `json:"per_call_usd"`
	StorageUSDPerGiBMonth  *float64       `json:"storage_usd_per_gib_month"`
	BillingIncrement       *string        `json:"billing_increment"`
	FreeTier               *string        `json:"free_tier"`
	FreeCreditUSD          *float64       `json:"free_credit_usd"`
	Plans                  []Plan         `json:"plans"`
	Isolation              *string        `json:"isolation"`
	ColdStart              *string        `json:"cold_start"`
	MaxSession             *string        `json:"max_session"`
	Persistence            *string        `json:"persistence"`
	SDKs                   []string       `json:"sdks"`
	RefWorking             *string        `json:"ref_working"`
	Sources                []Source       `json:"sources"`
	Extra                  map[string]any `json:"-"`

	rawFields map[string]json.RawMessage
}

var knownSandboxFields = map[string]bool{
	"slug":                      true,
	"name":                      true,
	"logo":                      true,
	"category":                  true,
	"url":                       true,
	"pricing_url":               true,
	"tagline":                   true,
	"status":                    true,
	"open_source":               true,
	"self_host":                 true,
	"gpu":                       true,
	"pricing_model":             true,
	"ref_2cpu_4gib_hour_usd":    true,
	"cpu_usd_per_vcpu_hour":     true,
	"ram_usd_per_gib_hour":      true,
	"session_usd_per_hour":      true,
	"per_call_usd":              true,
	"storage_usd_per_gib_month": true,
	"billing_increment":         true,
	"free_tier":                 true,
	"free_credit_usd":           true,
	"plans":                     true,
	"isolation":                 true,
	"cold_start":                true,
	"max_session":               true,
	"persistence":               true,
	"sdks":                      true,
	"ref_working":               true,
	"sources":                   true,
}

// UnmarshalJSON populates known fields and retains unknown keys in Extra.
func (s *SandboxSummary) UnmarshalJSON(data []byte) error {
	type alias SandboxSummary
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var extra map[string]any
	for k, v := range raw {
		if knownSandboxFields[k] {
			continue
		}
		if extra == nil {
			extra = make(map[string]any)
		}
		var val any
		if err := json.Unmarshal(v, &val); err != nil {
			return err
		}
		extra[k] = val
	}
	*s = SandboxSummary(decoded)
	s.Extra = extra
	s.rawFields = raw
	return nil
}

// MarshalJSON preserves extra keys returned by the API when serializing.
func (s SandboxSummary) MarshalJSON() ([]byte, error) {
	if s.rawFields != nil {
		return json.Marshal(s.rawFields)
	}
	type alias SandboxSummary
	base, err := json.Marshal(alias(s))
	if err != nil {
		return nil, err
	}
	if len(s.Extra) == 0 {
		return base, nil
	}
	var merged map[string]json.RawMessage
	if err := json.Unmarshal(base, &merged); err != nil {
		return nil, err
	}
	for k, v := range s.Extra {
		if _, exists := merged[k]; exists {
			continue
		}
		enc, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		merged[k] = enc
	}
	return json.Marshal(merged)
}

// PricesResponse is the envelope returned by GET /v1/prices.
type PricesResponse struct {
	Checked   string           `json:"checked"`
	PricedOn  string           `json:"priced_on"`
	Count     int              `json:"count"`
	Sandboxes []SandboxSummary `json:"sandboxes"`
}

// GPUSummary mirrors a chip record returned in GET /v1/gpus.
type GPUSummary struct {
	Slug             string   `json:"slug"`
	Name             string   `json:"name"`
	Maker            string   `json:"maker"`
	Memory           string   `json:"memory"`
	Unit             string   `json:"unit"`
	Clouds           int      `json:"clouds"`
	OnDemandLowUSD   *float64 `json:"on_demand_low_usd"`
	OnDemandLowCloud *string  `json:"on_demand_low_cloud"`
	OnDemandHighUSD  *float64 `json:"on_demand_high_usd"`
	OnDemandHighName *string  `json:"on_demand_high_cloud"`
	SpotLowUSD       *float64 `json:"spot_low_usd"`
	SpotLowCloud     *string  `json:"spot_low_cloud"`
	URL              string   `json:"url"`
}

// GPUsResponse is the envelope returned by GET /v1/gpus.
type GPUsResponse struct {
	Checked string       `json:"checked"`
	Unit    string       `json:"unit"`
	Count   int          `json:"count"`
	Chips   []GPUSummary `json:"chips"`
}

// GPUOffer represents one cloud entry inside GET /v1/gpus/{chip}.
type GPUOffer struct {
	Cloud       string   `json:"cloud,omitempty"`
	CloudSlug   string   `json:"cloud_slug,omitempty"`
	Slug        string   `json:"slug,omitempty"`
	Provider    string   `json:"provider,omitempty"`
	OnDemandUSD *float64 `json:"on_demand_usd,omitempty"`
	SpotUSD     *float64 `json:"spot_usd,omitempty"`
	SoldAs      any      `json:"sold_as,omitempty"`
	InStock     *bool    `json:"in_stock,omitempty"`
	Available   *bool    `json:"available,omitempty"`

	rawFields map[string]json.RawMessage
}

// UnmarshalJSON decodes GPUOffer while retaining raw fields for JSON passthrough.
func (o *GPUOffer) UnmarshalJSON(data []byte) error {
	type alias GPUOffer
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*o = GPUOffer(decoded)
	o.rawFields = raw
	return nil
}

// MarshalJSON preserves raw offer fields when decoded from JSON.
func (o GPUOffer) MarshalJSON() ([]byte, error) {
	if o.rawFields != nil {
		return json.Marshal(o.rawFields)
	}
	type alias GPUOffer
	return json.Marshal(alias(o))
}

// GPUDetailResponse represents the response returned by GET /v1/gpus/{chip}.
type GPUDetailResponse struct {
	Slug   string         `json:"slug,omitempty"`
	Name   string         `json:"name,omitempty"`
	Offers []GPUOffer     `json:"offers,omitempty"`
	Fields map[string]any `json:"-"`

	rawFields map[string]json.RawMessage
}

// UnmarshalJSON decodes GPUDetailResponse and captures all top-level keys in Fields.
func (d *GPUDetailResponse) UnmarshalJSON(data []byte) error {
	type alias GPUDetailResponse
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*d = GPUDetailResponse(decoded)
	d.Fields = fields
	d.rawFields = raw
	return nil
}

// MarshalJSON preserves all top-level fields returned by the API.
func (d GPUDetailResponse) MarshalJSON() ([]byte, error) {
	if d.rawFields != nil {
		return json.Marshal(d.rawFields)
	}
	type alias GPUDetailResponse
	return json.Marshal(alias(d))
}

// ModelSummary mirrors a record returned in GET /v1/models.
type ModelSummary struct {
	Slug           string   `json:"slug"`
	ID             string   `json:"id"`
	Name           string   `json:"name"`
	Maker          string   `json:"maker"`
	Context        *int     `json:"context"`
	OpenWeights    any      `json:"open_weights"`
	Hosts          int      `json:"hosts"`
	InputLowUSD    *float64 `json:"input_low_usd"`
	OutputAtLowUSD *float64 `json:"output_at_low_usd"`
	LowHost        *string  `json:"low_host"`
	InputHighUSD   *float64 `json:"input_high_usd"`
	HighHost       *string  `json:"high_host"`
	URL            string   `json:"url"`
}

// ModelsResponse is the envelope returned by GET /v1/models.
type ModelsResponse struct {
	Fetched string         `json:"fetched"`
	Unit    string         `json:"unit"`
	Count   int            `json:"count"`
	Models  []ModelSummary `json:"models"`
}

// ModelDetailResponse represents the response returned by GET /v1/models/{slug}.
type ModelDetailResponse struct {
	Slug   string         `json:"slug,omitempty"`
	ID     string         `json:"id,omitempty"`
	Name   string         `json:"name,omitempty"`
	Maker  string         `json:"maker,omitempty"`
	Fields map[string]any `json:"-"`

	rawFields map[string]json.RawMessage
}

// UnmarshalJSON decodes ModelDetailResponse and captures all top-level keys in Fields.
func (d *ModelDetailResponse) UnmarshalJSON(data []byte) error {
	type alias ModelDetailResponse
	var decoded alias
	if err := json.Unmarshal(data, &decoded); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	*d = ModelDetailResponse(decoded)
	d.Fields = fields
	d.rawFields = raw
	return nil
}

// MarshalJSON preserves all top-level fields returned by the API.
func (d ModelDetailResponse) MarshalJSON() ([]byte, error) {
	if d.rawFields != nil {
		return json.Marshal(d.rawFields)
	}
	type alias ModelDetailResponse
	return json.Marshal(alias(d))
}

// RateLimitInfo holds parsed X-RateLimit-* response headers.
type RateLimitInfo struct {
	Limit     int `json:"limit"`
	Remaining int `json:"remaining"`
	Reset     int `json:"reset"`
}

// RequestOptions sets per-request timeout overrides on PriceClient calls.
type RequestOptions struct {
	Timeout time.Duration
}

// SandboxPriceQuery filters results from PriceClient.Sandboxes.
type SandboxPriceQuery struct {
	Kind    string
	Max     *float64
	Limit   *int
	Timeout time.Duration
}

// ModelPriceQuery filters results from PriceClient.Models.
type ModelPriceQuery struct {
	Maker   string
	Limit   *int
	Timeout time.Duration
}

// SandboxCreateOptions configures SandboxRouter.Create.
type SandboxCreateOptions struct {
	VCPU           *float64
	MemoryGiB      *float64
	TimeoutMinutes *float64
	Image          string
	Needs          []string
	Provider       string
}

// ExecOptions customizes command execution inside a sandbox.
type ExecOptions struct {
	Cwd            string
	Envs           map[string]string
	TimeoutSeconds *float64
}

// ExecResult contains captured stdout, stderr, exit status, and duration.
type ExecResult struct {
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exitCode"`
	DurationMs int64  `json:"durationMs"`
}

// SandboxFiles reads and writes UTF-8 text files inside a sandbox.
type SandboxFiles interface {
	Read(ctx context.Context, remotePath string) (string, error)
	Write(ctx context.Context, remotePath string, content string) error
}

// RouteCandidate documents how one sandbox provider was evaluated.
type RouteCandidate struct {
	Provider        string   `json:"provider"`
	PriceSlug       string   `json:"priceSlug"`
	USDPerHour      *float64 `json:"usdPerHour"`
	BilledVCPU      float64  `json:"billedVcpu"`
	BilledMemoryGiB float64  `json:"billedMemoryGiB"`
	Status          string   `json:"status"`
	Reason          string   `json:"reason,omitempty"`
}

// RouteRequested records the caller's sandbox request parameters.
type RouteRequested struct {
	VCPU      float64  `json:"vcpu"`
	MemoryGiB float64  `json:"memoryGiB"`
	Needs     []string `json:"needs"`
	Provider  string   `json:"provider,omitempty"`
}

// RouteDecision explains why a sandbox provider was selected.
type RouteDecision struct {
	Policy     RoutingPolicy    `json:"policy"`
	Requested  RouteRequested   `json:"requested"`
	Chosen     string           `json:"chosen"`
	USDPerHour *float64         `json:"usdPerHour"`
	Candidates []RouteCandidate `json:"candidates"`
}

// SandboxInfo summarizes a sandbox returned by SandboxRouter.List.
type SandboxInfo struct {
	ID         string   `json:"id"`
	Provider   string   `json:"provider"`
	ProviderID string   `json:"providerId"`
	Status     string   `json:"status"`
	VCPU       *float64 `json:"vcpu,omitempty"`
	MemoryGiB  *float64 `json:"memoryGiB,omitempty"`
	Image      string   `json:"image,omitempty"`
	USDPerHour *float64 `json:"usdPerHour,omitempty"`
	CreatedAt  string   `json:"createdAt,omitempty"`
}

// Sandbox is a handle to a running or fetched sandbox.
type Sandbox struct {
	ID         string         `json:"id"`
	Provider   string         `json:"provider"`
	ProviderID string         `json:"providerId"`
	USDPerHour *float64       `json:"usdPerHour"`
	Route      *RouteDecision `json:"route"`
	Files      SandboxFiles   `json:"-"`

	execFn func(ctx context.Context, command string, opts *ExecOptions) (ExecResult, error)
	stopFn func(ctx context.Context) error
}

// Exec runs a command inside the sandbox.
func (s *Sandbox) Exec(ctx context.Context, command string, opts *ExecOptions) (ExecResult, error) {
	return s.execFn(ctx, command, opts)
}

// Stop terminates the sandbox and removes it from local state.
func (s *Sandbox) Stop(ctx context.Context) error {
	return s.stopFn(ctx)
}

// ResolvedSize is the billable sandbox size returned by an adapter.
type ResolvedSize struct {
	VCPU       float64
	MemoryGiB  float64
	USDPerHour *float64
}

// FixedSizeTier describes a discrete sandbox size tier.
type FixedSizeTier struct {
	VCPU       float64
	MemoryGiB  float64
	USDPerHour *float64
}

// AdapterCreateRequest holds validated sandbox creation parameters passed to an adapter.
type AdapterCreateRequest struct {
	VCPU           float64
	MemoryGiB      float64
	TimeoutMinutes *float64
	Image          string
}

// AdapterContext carries provider credentials, HTTP client, and secret redactor.
type AdapterContext struct {
	Credentials map[string]string
	HTTPClient  *http.Client
	Redact      func(string) string
}

// AdapterSandboxItem represents a provider-local sandbox entry from List.
type AdapterSandboxItem struct {
	ProviderID string
	Status     string
	VCPU       *float64
	MemoryGiB  *float64
	Image      string
	CreatedAt  string
}

// AdapterHandle represents a provider-local sandbox handle.
type AdapterHandle struct {
	ProviderID string
	Status     string
	VCPU       *float64
	MemoryGiB  *float64
	Image      string
	CreatedAt  string
	Files      SandboxFiles
	Exec       func(ctx context.Context, command string, opts *ExecOptions) (ExecResult, error)
	Stop       func(ctx context.Context) error
}

// SandboxAdapter connects one sandbox provider to SandboxRouter.
type SandboxAdapter interface {
	ID() string
	PriceSlug() string
	ResolveSize(vcpu, memoryGiB float64) (ResolvedSize, error)
	Create(ctx context.Context, req AdapterCreateRequest, actx AdapterContext) (*AdapterHandle, error)
	Get(ctx context.Context, providerID string, actx AdapterContext) (*AdapterHandle, error)
	List(ctx context.Context, actx AdapterContext) ([]AdapterSandboxItem, error)
	Stop(ctx context.Context, providerID string, actx AdapterContext) error
}

// StoredSandboxEntry matches the TS schema for ~/.cevvo/state.json.
type StoredSandboxEntry struct {
	ID         string   `json:"id"`
	Provider   string   `json:"provider"`
	ProviderID string   `json:"providerId"`
	VCPU       *float64 `json:"vcpu,omitempty"`
	MemoryGiB  *float64 `json:"memoryGiB,omitempty"`
	Image      string   `json:"image,omitempty"`
	USDPerHour *float64 `json:"usdPerHour,omitempty"`
	CreatedAt  string   `json:"createdAt"`
}

// StoredGPUEntry matches the TS schema for ~/.cevvo/state.json.
type StoredGPUEntry struct {
	ID            string         `json:"id"`
	Provider      string         `json:"provider"`
	ProviderID    string         `json:"providerId"`
	Chip          string         `json:"chip,omitempty"`
	Count         *int           `json:"count,omitempty"`
	Pricing       GPUPricingMode `json:"pricing,omitempty"`
	Region        string         `json:"region,omitempty"`
	Image         string         `json:"image,omitempty"`
	USDPerHour    *float64       `json:"usdPerHour,omitempty"`
	USDPerGPUHour *float64       `json:"usdPerGpuHour,omitempty"`
	CreatedAt     string         `json:"createdAt"`
}

// LocalState represents ~/.cevvo/state.json shared with the TypeScript CLI.
type LocalState struct {
	Sandboxes []StoredSandboxEntry `json:"sandboxes"`
	GPUs      []StoredGPUEntry     `json:"gpus"`
}

// GPUSSHInfo describes how to connect to a GPU machine over SSH.
type GPUSSHInfo struct {
	Host    string `json:"host"`
	Port    int    `json:"port"`
	User    string `json:"user"`
	Command string `json:"command"`
}

// GPURouteCandidate documents how one GPU provider was evaluated.
type GPURouteCandidate struct {
	Provider      string         `json:"provider"`
	Chip          string         `json:"chip"`
	Count         int            `json:"count"`
	Pricing       GPUPricingMode `json:"pricing"`
	USDPerGPUHour *float64       `json:"usdPerGpuHour"`
	USDPerHour    *float64       `json:"usdPerHour"`
	PriceSource   string         `json:"priceSource"`
	SoldAs        []int          `json:"soldAs,omitempty"`
	Region        string         `json:"region,omitempty"`
	Status        string         `json:"status"`
	Reason        string         `json:"reason,omitempty"`
}

// GPURouteRequested records the caller's GPU launch request parameters.
type GPURouteRequested struct {
	Chip     string         `json:"chip"`
	Count    int            `json:"count"`
	Pricing  GPUPricingMode `json:"pricing"`
	Provider string         `json:"provider,omitempty"`
	Region   string         `json:"region,omitempty"`
}

// GPURouteDecision explains why a GPU provider was selected.
type GPURouteDecision struct {
	Policy        RoutingPolicy       `json:"policy"`
	PriceSource   string              `json:"priceSource"`
	Notice        string              `json:"notice,omitempty"`
	Requested     GPURouteRequested   `json:"requested"`
	Chosen        string              `json:"chosen"`
	USDPerHour    *float64            `json:"usdPerHour"`
	USDPerGPUHour *float64            `json:"usdPerGpuHour"`
	Candidates    []GPURouteCandidate `json:"candidates"`
}

// GPULaunchPlan is supplied to GPULaunchOptions.Confirm before launching a machine.
type GPULaunchPlan struct {
	Provider      string         `json:"provider"`
	Chip          string         `json:"chip"`
	Count         int            `json:"count"`
	Pricing       GPUPricingMode `json:"pricing"`
	USDPerHour    *float64       `json:"usdPerHour"`
	USDPerGPUHour *float64       `json:"usdPerGpuHour"`
	PriceSource   string         `json:"priceSource"`
	Region        string         `json:"region,omitempty"`
	Attempt       int            `json:"attempt"`
}

// GPULaunchOptions configures GPURouter.Launch.
type GPULaunchOptions struct {
	Chip         string
	Count        *int
	Pricing      GPUPricingMode
	SSHPublicKey string
	Image        string
	Provider     string
	Region       string
	Name         string
	Confirm      func(ctx context.Context, plan GPULaunchPlan) (bool, error)
	OnNotice     func(message string)
}

// GPUInfo summarizes a GPU machine returned by GPURouter.List.
type GPUInfo struct {
	ID            string         `json:"id"`
	Provider      string         `json:"provider"`
	ProviderID    string         `json:"providerId"`
	Status        string         `json:"status"`
	Chip          string         `json:"chip,omitempty"`
	Count         *int           `json:"count,omitempty"`
	Pricing       GPUPricingMode `json:"pricing,omitempty"`
	Region        string         `json:"region,omitempty"`
	Image         string         `json:"image,omitempty"`
	USDPerHour    *float64       `json:"usdPerHour,omitempty"`
	USDPerGPUHour *float64       `json:"usdPerGpuHour,omitempty"`
	SSH           *GPUSSHInfo    `json:"ssh"`
	CreatedAt     string         `json:"createdAt,omitempty"`
}

// GPUMachine is a handle to a launched or fetched GPU instance.
type GPUMachine struct {
	ID            string            `json:"id"`
	Provider      string            `json:"provider"`
	ProviderID    string            `json:"providerId"`
	Chip          *string           `json:"chip"`
	Count         *int              `json:"count"`
	Pricing       *GPUPricingMode   `json:"pricing"`
	Status        string            `json:"status"`
	Region        *string           `json:"region"`
	Image         *string           `json:"image"`
	USDPerHour    *float64          `json:"usdPerHour"`
	USDPerGPUHour *float64          `json:"usdPerGpuHour"`
	SSH           *GPUSSHInfo       `json:"ssh"`
	Route         *GPURouteDecision `json:"route"`

	stopFn func(ctx context.Context) error
}

// Stop terminates the GPU machine and removes it from local state.
func (m *GPUMachine) Stop(ctx context.Context) error {
	return m.stopFn(ctx)
}

// GPUAvailabilityRequest asks a GPU adapter to verify capacity and live price.
type GPUAvailabilityRequest struct {
	Chip    string
	Count   int
	Pricing GPUPricingMode
	Region  string
	Offer   *GPUOffer
}

// GPUAvailabilityResult describes live availability from a GPU adapter.
type GPUAvailabilityResult struct {
	Available     bool
	USDPerHour    *float64
	USDPerGPUHour *float64
	Region        string
	Reason        string
	Target        any
}

// GPUAdapterLaunchRequest holds validated GPU launch parameters passed to an adapter.
type GPUAdapterLaunchRequest struct {
	Chip         string
	Count        int
	Pricing      GPUPricingMode
	SSHPublicKey string
	Image        string
	Region       string
	Name         string
	Target       any
}

// AdapterGPUItem represents a provider-local GPU entry from List.
type AdapterGPUItem struct {
	ProviderID    string
	Status        string
	Chip          string
	Count         *int
	Pricing       GPUPricingMode
	Region        string
	Image         string
	USDPerHour    *float64
	USDPerGPUHour *float64
	SSH           *GPUSSHInfo
	CreatedAt     string
}

// GPUAdapterHandle represents a provider-local GPU handle.
type GPUAdapterHandle struct {
	ProviderID string
	Status     string
	Chip       string
	Count      *int
	Pricing    GPUPricingMode
	Region     string
	Image      string
	USDPerHour *float64
	SSH        *GPUSSHInfo
	CreatedAt  string
	Stop       func(ctx context.Context) error
}

// GPUAdapter connects one GPU cloud provider to GPURouter.
type GPUAdapter interface {
	ID() string
	CloudAliases() []string
	Launch(ctx context.Context, req GPUAdapterLaunchRequest, actx AdapterContext) (*GPUAdapterHandle, error)
	Get(ctx context.Context, providerID string, actx AdapterContext) (*GPUAdapterHandle, error)
	List(ctx context.Context, actx AdapterContext) ([]AdapterGPUItem, error)
	Stop(ctx context.Context, providerID string, actx AdapterContext) error
}

// GPUAvailabilityChecker may be implemented by a GPUAdapter to check live capacity and pricing.
type GPUAvailabilityChecker interface {
	CheckAvailability(ctx context.Context, req GPUAvailabilityRequest, actx AdapterContext) (GPUAvailabilityResult, error)
}

// Options configures New.
type Options struct {
	APIKey          string
	BaseURL         string
	Policy          RoutingPolicy
	Prefer          []string
	Only            []string
	Keys            map[ProviderName]map[string]string
	Env             map[string]string
	ConfigPath      string
	StatePath       string
	DisableState    bool
	HTTPClient      *http.Client
	Timeout         time.Duration
	CacheTTL        time.Duration
	DisableCache    bool
	SandboxAdapters []SandboxAdapter
	GPUAdapters     []GPUAdapter
}
