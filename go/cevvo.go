// Package cevvo provides a client for the Cevvo pricing API and bring-your-own-key
// routers for cloud sandboxes (E2B, Daytona) and GPUs (RunPod, Lambda, Vast.ai).
package cevvo

import (
	"encoding/json"
	"fmt"
	"slices"
)

// Client bundles the Cevvo price client with the sandbox and GPU routers.
type Client struct {
	Prices    *PriceClient
	Sandboxes *SandboxRouter
	GPUs      *GPURouter

	statuses []ProviderStatus
}

// New constructs a Client, loading credentials from explicit options, environment
// variables, and ~/.cevvo/config.json in descending precedence.
func New(opts Options) (*Client, error) {
	httpClient := resolveHTTPClient(opts.HTTPClient)
	loaded, err := LoadCredentials(LoadCredentialsOptions{
		APIKey:     opts.APIKey,
		Keys:       opts.Keys,
		Env:        opts.Env,
		ConfigPath: opts.ConfigPath,
	})
	if err != nil {
		return nil, err
	}
	redact := NewRedactor(loaded.Secrets)
	cevvoKey := loaded.ByProvider[string(ProviderCevvo)]["CEVVO_API_KEY"]

	prices := NewPriceClient(PriceClientOptions{
		APIKey:       cevvoKey,
		BaseURL:      opts.BaseURL,
		HTTPClient:   httpClient,
		Timeout:      opts.Timeout,
		CacheTTL:     opts.CacheTTL,
		DisableCache: opts.DisableCache,
		Redact:       redact,
	})

	policy := opts.Policy
	if policy == "" {
		policy = PolicyCheapest
	}

	statePath := opts.StatePath
	if opts.DisableState {
		statePath = ""
	} else if statePath == "" {
		statePath = DefaultStatePath(opts.Env)
	}

	sandboxAdapters := opts.SandboxAdapters
	if sandboxAdapters == nil {
		// Modal has no public REST API (gRPC only) and is omitted in the Go SDK.
		sandboxAdapters = []SandboxAdapter{
			NewE2BAdapter(),
			NewDaytonaAdapter(),
		}
	}

	gpuAdapters := opts.GPUAdapters
	if gpuAdapters == nil {
		gpuAdapters = []GPUAdapter{
			NewRunPodAdapter(),
			NewLambdaAdapter(),
			NewVastAdapter(),
		}
	}

	sandboxes := NewSandboxRouter(SandboxRouterOptions{
		Adapters:    sandboxAdapters,
		Prices:      prices,
		Credentials: loaded.ByProvider,
		Statuses:    loaded.Statuses,
		Policy:      policy,
		Prefer:      opts.Prefer,
		Only:        opts.Only,
		StatePath:   statePath,
		HTTPClient:  httpClient,
		Redact:      redact,
	})

	gpus := NewGPURouter(GPURouterOptions{
		Adapters:    gpuAdapters,
		Prices:      prices,
		Credentials: loaded.ByProvider,
		Statuses:    loaded.Statuses,
		Policy:      policy,
		Prefer:      opts.Prefer,
		Only:        opts.Only,
		StatePath:   statePath,
		HTTPClient:  httpClient,
		Redact:      redact,
	})

	return &Client{
		Prices:    prices,
		Sandboxes: sandboxes,
		GPUs:      gpus,
		statuses:  loaded.Statuses,
	}, nil
}

// Providers returns credential status metadata (names and sources only, never values).
func (c *Client) Providers() []ProviderStatus {
	out := make([]ProviderStatus, len(c.statuses))
	for i, s := range c.statuses {
		out[i] = ProviderStatus{
			Provider:          s.Provider,
			Label:             s.Label,
			Kind:              s.Kind,
			Phase:             s.Phase,
			Supported:         s.Supported,
			Note:              s.Note,
			Configured:        s.Configured,
			Source:            s.Source,
			Variables:         slices.Clone(s.Variables),
			OptionalVariables: slices.Clone(s.OptionalVariables),
		}
	}
	return out
}

// MarshalJSON serializes non-secret metadata without exposing credentials.
func (c *Client) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Prices    *PriceClient     `json:"prices"`
		Sandboxes *SandboxRouter   `json:"sandboxes"`
		GPUs      *GPURouter       `json:"gpus"`
		Providers []ProviderStatus `json:"providers"`
	}{
		Prices:    c.Prices,
		Sandboxes: c.Sandboxes,
		GPUs:      c.GPUs,
		Providers: c.Providers(),
	})
}

// String formats non-secret Client metadata.
func (c *Client) String() string {
	return fmt.Sprintf("Client{prices:%s, sandboxes:%s, gpus:%s}", c.Prices, c.Sandboxes, c.GPUs)
}

// GoString prevents fmt %#v from exposing nested credentials.
func (c *Client) GoString() string {
	return c.String()
}
