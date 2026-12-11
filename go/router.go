package cevvo

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultVCPU      = 2.0
	defaultMemoryGiB = 4.0
)

// SandboxRouterOptions configures NewSandboxRouter.
type SandboxRouterOptions struct {
	Adapters    []SandboxAdapter
	Prices      *PriceClient
	Credentials map[string]map[string]string
	Statuses    []ProviderStatus
	Policy      RoutingPolicy
	Prefer      []string
	Only        []string
	StatePath   string
	HTTPClient  *http.Client
	Redact      func(string) string
}

// ParseSandboxID splits "<provider>:<providerId>" into normalized parts.
func ParseSandboxID(id string) (provider, providerID string, err error) {
	trimmed := strings.TrimSpace(id)
	sep := strings.IndexByte(trimmed, ':')
	if sep <= 0 || sep == len(trimmed)-1 {
		return "", "", fmt.Errorf("Invalid sandbox id %q. Expected format \"<provider>:<id>\".", id)
	}
	return strings.ToLower(trimmed[:sep]), trimmed[sep+1:], nil
}

func assertPositive(value float64, label string) error {
	if !isFinite(value) || value <= 0 {
		return fmt.Errorf("%s must be a positive number.", label)
	}
	return nil
}

func normalizeProviderList(items []string) []string {
	if items == nil {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, p := range items {
		if n := strings.ToLower(strings.TrimSpace(p)); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// SandboxRouter picks a configured sandbox provider and falls back on creation errors.
type SandboxRouter struct {
	Policy RoutingPolicy
	Prefer []string
	Only   []string

	adapters    []SandboxAdapter
	adapterMap  map[string]SandboxAdapter
	prices      *PriceClient
	credentials map[string]map[string]string
	statusMap   map[string]ProviderStatus
	statePath   string
	httpClient  *http.Client
	redact      func(string) string
}

// NewSandboxRouter constructs a SandboxRouter from options.
func NewSandboxRouter(opts SandboxRouterOptions) *SandboxRouter {
	adapters := slices.Clone(opts.Adapters)
	adapterMap := make(map[string]SandboxAdapter, len(adapters))
	for _, a := range adapters {
		adapterMap[a.ID()] = a
	}
	statusMap := make(map[string]ProviderStatus, len(opts.Statuses))
	for _, s := range opts.Statuses {
		statusMap[string(s.Provider)] = s
	}
	policy := opts.Policy
	if policy == "" {
		policy = PolicyCheapest
	}
	prefer := normalizeProviderList(opts.Prefer)
	if prefer == nil {
		prefer = []string{}
	}
	return &SandboxRouter{
		Policy:      policy,
		Prefer:      prefer,
		Only:        normalizeProviderList(opts.Only),
		adapters:    adapters,
		adapterMap:  adapterMap,
		prices:      opts.Prices,
		credentials: opts.Credentials,
		statusMap:   statusMap,
		statePath:   opts.StatePath,
		httpClient:  resolveHTTPClient(opts.HTTPClient),
		redact:      resolveRedact(opts.Redact),
	}
}

func (r *SandboxRouter) unknownProviderError(raw string) error {
	supported := make([]string, len(r.adapters))
	for i, a := range r.adapters {
		supported[i] = a.ID()
	}
	if strings.EqualFold(strings.TrimSpace(raw), string(ProviderModal)) {
		return fmt.Errorf("Modal is not supported in the Go CLI (no public REST API). Supported providers: %s.", strings.Join(supported, ", "))
	}
	return fmt.Errorf("Unknown sandbox provider %q. Supported providers: %s.", raw, strings.Join(supported, ", "))
}

// Create selects the best matching configured sandbox provider and creates a sandbox.
func (r *SandboxRouter) Create(ctx context.Context, opts SandboxCreateOptions) (*Sandbox, error) {
	vcpu := defaultVCPU
	if opts.VCPU != nil {
		vcpu = *opts.VCPU
	}
	memoryGiB := defaultMemoryGiB
	if opts.MemoryGiB != nil {
		memoryGiB = *opts.MemoryGiB
	}
	needs := make([]string, 0, len(opts.Needs))
	for _, n := range opts.Needs {
		if trimmed := strings.TrimSpace(n); trimmed != "" {
			needs = append(needs, trimmed)
		}
	}
	requestedProvider := strings.ToLower(strings.TrimSpace(opts.Provider))

	if err := assertPositive(vcpu, "vcpu"); err != nil {
		return nil, err
	}
	if err := assertPositive(memoryGiB, "memoryGiB"); err != nil {
		return nil, err
	}
	if opts.TimeoutMinutes != nil {
		if err := assertPositive(*opts.TimeoutMinutes, "timeoutMinutes"); err != nil {
			return nil, err
		}
	}
	if requestedProvider != "" {
		if _, ok := r.adapterMap[requestedProvider]; !ok {
			return nil, r.unknownProviderError(opts.Provider)
		}
	}

	catalog, err := r.prices.Raw(ctx)
	if err != nil {
		return nil, err
	}
	priceBySlug := make(map[string]*SandboxSummary, len(catalog.Sandboxes))
	for i := range catalog.Sandboxes {
		rec := catalog.Sandboxes[i]
		priceBySlug[rec.Slug] = &rec
	}

	type eligibleEntry struct {
		adapter      SandboxAdapter
		candidateIdx int
		index        int
	}
	candidates := make([]RouteCandidate, 0, len(r.adapters))
	var eligible []eligibleEntry

	for index, adapter := range r.adapters {
		priceRecord := priceBySlug[adapter.PriceSlug()]
		resolved, err := adapter.ResolveSize(vcpu, memoryGiB)
		if err != nil {
			candidates = append(candidates, RouteCandidate{
				Provider:        adapter.ID(),
				PriceSlug:       adapter.PriceSlug(),
				USDPerHour:      nil,
				BilledVCPU:      vcpu,
				BilledMemoryGiB: memoryGiB,
				Status:          "skipped",
				Reason:          SanitizeError(err, r.redact),
			})
			continue
		}

		var usdPerHour *float64
		if resolved.USDPerHour != nil {
			usdPerHour = cloneFloatPtr(resolved.USDPerHour)
		} else if priceRecord != nil {
			usdPerHour = EstimateHourlyUSD(*priceRecord, resolved.VCPU, resolved.MemoryGiB)
		}

		cand := RouteCandidate{
			Provider:        adapter.ID(),
			PriceSlug:       adapter.PriceSlug(),
			USDPerHour:      usdPerHour,
			BilledVCPU:      resolved.VCPU,
			BilledMemoryGiB: resolved.MemoryGiB,
			Status:          "candidate",
		}
		switch {
		case requestedProvider != "" && adapter.ID() != requestedProvider:
			cand.Status = "skipped"
			cand.Reason = fmt.Sprintf("excluded by provider %q", requestedProvider)
			candidates = append(candidates, cand)
		case requestedProvider == "" && r.Only != nil && !slices.Contains(r.Only, adapter.ID()):
			cand.Status = "skipped"
			cand.Reason = "excluded by only filter"
			candidates = append(candidates, cand)
		case !r.isConfigured(adapter.ID()):
			cand.Status = "skipped"
			cand.Reason = "no credentials configured"
			candidates = append(candidates, cand)
		default:
			if len(needs) > 0 {
				if unmet := FindUnmetNeeds(priceRecord, needs); len(unmet) > 0 {
					cand.Status = "skipped"
					cand.Reason = "missing needs: " + strings.Join(unmet, ", ")
					candidates = append(candidates, cand)
					continue
				}
			}
			candIdx := len(candidates)
			candidates = append(candidates, cand)
			eligible = append(eligible, eligibleEntry{
				adapter:      adapter,
				candidateIdx: candIdx,
				index:        index,
			})
		}
	}

	if len(eligible) == 0 {
		configuredCount := 0
		for _, a := range r.adapters {
			if r.isConfigured(a.ID()) {
				configuredCount++
			}
		}
		if configuredCount == 0 && requestedProvider == "" {
			return nil, errors.New(`No configured sandbox providers. Set environment variables or run "cevvo keys set <provider>".`)
		}
		parts := make([]string, len(candidates))
		for i, c := range candidates {
			note := c.Reason
			if note == "" {
				note = c.Status
			}
			parts[i] = fmt.Sprintf("%s (%s)", c.Provider, note)
		}
		return nil, fmt.Errorf("No suitable sandbox provider available: %s.", strings.Join(parts, "; "))
	}

	preferRank := func(provider string) int {
		if idx := slices.Index(r.Prefer, provider); idx != -1 {
			return idx
		}
		return math.MaxInt
	}
	priceRank := func(usd *float64) float64 {
		if usd == nil {
			return math.Inf(1)
		}
		return *usd
	}
	slices.SortStableFunc(eligible, func(a, b eligibleEntry) int {
		ca := candidates[a.candidateIdx]
		cb := candidates[b.candidateIdx]
		if r.Policy == PolicyPrefer {
			if c := cmp.Compare(preferRank(a.adapter.ID()), preferRank(b.adapter.ID())); c != 0 {
				return c
			}
			if c := cmp.Compare(priceRank(ca.USDPerHour), priceRank(cb.USDPerHour)); c != 0 {
				return c
			}
			return cmp.Compare(a.index, b.index)
		}
		if c := cmp.Compare(priceRank(ca.USDPerHour), priceRank(cb.USDPerHour)); c != 0 {
			return c
		}
		if c := cmp.Compare(preferRank(a.adapter.ID()), preferRank(b.adapter.ID())); c != 0 {
			return c
		}
		return cmp.Compare(a.index, b.index)
	})

	var failures []string
	for _, entry := range eligible {
		adapter := entry.adapter
		candidate := &candidates[entry.candidateIdx]
		actx := r.adapterContext(adapter.ID())
		handle, err := adapter.Create(ctx, AdapterCreateRequest{
			VCPU:           candidate.BilledVCPU,
			MemoryGiB:      candidate.BilledMemoryGiB,
			TimeoutMinutes: cloneFloatPtr(opts.TimeoutMinutes),
			Image:          opts.Image,
		}, actx)
		if err != nil {
			reason := SanitizeError(err, r.redact)
			candidate.Status = "failed"
			candidate.Reason = reason
			failures = append(failures, fmt.Sprintf("%s: %s", adapter.ID(), reason))
			continue
		}

		finalVCPU := candidate.BilledVCPU
		if handle.VCPU != nil {
			finalVCPU = *handle.VCPU
		}
		finalMem := candidate.BilledMemoryGiB
		if handle.MemoryGiB != nil {
			finalMem = *handle.MemoryGiB
		}
		sizeChanged := finalVCPU != candidate.BilledVCPU || finalMem != candidate.BilledMemoryGiB
		finalUSD := cloneFloatPtr(candidate.USDPerHour)
		if sizeChanged {
			if priceRecord := priceBySlug[adapter.PriceSlug()]; priceRecord != nil {
				finalUSD = EstimateHourlyUSD(*priceRecord, finalVCPU, finalMem)
			}
		}

		candidate.BilledVCPU = finalVCPU
		candidate.BilledMemoryGiB = finalMem
		candidate.USDPerHour = cloneFloatPtr(finalUSD)
		candidate.Status = "selected"

		route := &RouteDecision{
			Policy: r.Policy,
			Requested: RouteRequested{
				VCPU:      vcpu,
				MemoryGiB: memoryGiB,
				Needs:     needs,
				Provider:  requestedProvider,
			},
			Chosen:     adapter.ID(),
			USDPerHour: cloneFloatPtr(finalUSD),
			Candidates: slices.Clone(candidates),
		}

		fullID := adapter.ID() + ":" + handle.ProviderID
		if r.statePath != "" {
			image := handle.Image
			if image == "" {
				image = opts.Image
			}
			createdAt := handle.CreatedAt
			if createdAt == "" {
				createdAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			}
			if err := recordSandboxState(r.statePath, StoredSandboxEntry{
				ID:         fullID,
				Provider:   adapter.ID(),
				ProviderID: handle.ProviderID,
				VCPU:       floatPtr(finalVCPU),
				MemoryGiB:  floatPtr(finalMem),
				Image:      image,
				USDPerHour: cloneFloatPtr(finalUSD),
				CreatedAt:  createdAt,
			}); err != nil {
				return nil, errors.New(SanitizeError(err, r.redact))
			}
		}

		return r.wrapHandle(adapter.ID(), handle, finalUSD, route), nil
	}

	return nil, errors.New(r.redact(fmt.Sprintf("All sandbox providers failed (%s).", strings.Join(failures, "; "))))
}

// Get reattaches to an existing sandbox using its "<provider>:<providerId>" identifier.
func (r *SandboxRouter) Get(ctx context.Context, id string) (*Sandbox, error) {
	provider, providerID, err := ParseSandboxID(id)
	if err != nil {
		return nil, err
	}
	adapter, err := r.requireConfiguredAdapter(provider)
	if err != nil {
		return nil, err
	}
	handle, err := adapter.Get(ctx, providerID, r.adapterContext(provider))
	if err != nil {
		return nil, err
	}
	var storedUSD *float64
	if r.statePath != "" {
		fullID := provider + ":" + providerID
		for _, entry := range ReadState(r.statePath).Sandboxes {
			if entry.ID == fullID {
				storedUSD = cloneFloatPtr(entry.USDPerHour)
				break
			}
		}
	}
	return r.wrapHandle(provider, handle, storedUSD, nil), nil
}

// List returns sandboxes across all configured providers.
func (r *SandboxRouter) List(ctx context.Context) ([]SandboxInfo, error) {
	var active []SandboxAdapter
	for _, adapter := range r.adapters {
		if r.Only != nil && !slices.Contains(r.Only, adapter.ID()) {
			continue
		}
		if r.isConfigured(adapter.ID()) {
			active = append(active, adapter)
		}
	}
	if len(active) == 0 {
		return []SandboxInfo{}, nil
	}

	storedByID := make(map[string]StoredSandboxEntry)
	if r.statePath != "" {
		for _, entry := range ReadState(r.statePath).Sandboxes {
			storedByID[entry.ID] = entry
		}
	}

	perProvider := make([][]SandboxInfo, len(active))
	errs := make([]error, len(active))
	var wg sync.WaitGroup
	for i, adapter := range active {
		wg.Add(1)
		go func(idx int, a SandboxAdapter) {
			defer wg.Done()
			items, err := a.List(ctx, r.adapterContext(a.ID()))
			if err != nil {
				errs[idx] = err
				return
			}
			mapped := make([]SandboxInfo, 0, len(items))
			for _, item := range items {
				fullID := a.ID() + ":" + item.ProviderID
				stored, hasStored := storedByID[fullID]
				info := SandboxInfo{
					ID:         fullID,
					Provider:   a.ID(),
					ProviderID: item.ProviderID,
					Status:     item.Status,
					VCPU:       cloneFloatPtr(item.VCPU),
					MemoryGiB:  cloneFloatPtr(item.MemoryGiB),
					Image:      item.Image,
					CreatedAt:  item.CreatedAt,
				}
				if hasStored {
					if info.VCPU == nil {
						info.VCPU = cloneFloatPtr(stored.VCPU)
					}
					if info.MemoryGiB == nil {
						info.MemoryGiB = cloneFloatPtr(stored.MemoryGiB)
					}
					if info.Image == "" {
						info.Image = stored.Image
					}
					info.USDPerHour = cloneFloatPtr(stored.USDPerHour)
					if info.CreatedAt == "" {
						info.CreatedAt = stored.CreatedAt
					}
				}
				mapped = append(mapped, info)
			}
			perProvider[idx] = mapped
		}(i, adapter)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	out := make([]SandboxInfo, 0)
	for _, group := range perProvider {
		out = append(out, group...)
	}
	return out, nil
}

// Stop terminates a sandbox by its "<provider>:<providerId>" identifier.
func (r *SandboxRouter) Stop(ctx context.Context, id string) error {
	provider, providerID, err := ParseSandboxID(id)
	if err != nil {
		return err
	}
	adapter, err := r.requireConfiguredAdapter(provider)
	if err != nil {
		return err
	}
	if err := adapter.Stop(ctx, providerID, r.adapterContext(provider)); err != nil {
		return err
	}
	if r.statePath != "" {
		return removeSandboxState(r.statePath, provider+":"+providerID)
	}
	return nil
}

// MarshalJSON serializes non-secret router configuration.
func (r *SandboxRouter) MarshalJSON() ([]byte, error) {
	providers := make([]string, len(r.adapters))
	for i, a := range r.adapters {
		providers[i] = a.ID()
	}
	return json.Marshal(struct {
		Policy    RoutingPolicy `json:"policy"`
		Prefer    []string      `json:"prefer"`
		Only      []string      `json:"only,omitempty"`
		Providers []string      `json:"providers"`
	}{
		Policy:    r.Policy,
		Prefer:    r.Prefer,
		Only:      r.Only,
		Providers: providers,
	})
}

// String formats non-secret router metadata.
func (r *SandboxRouter) String() string {
	return fmt.Sprintf("SandboxRouter{policy:%s, adapters:%d}", r.Policy, len(r.adapters))
}

// GoString prevents fmt %#v from displaying stored credentials.
func (r *SandboxRouter) GoString() string {
	return r.String()
}

func (r *SandboxRouter) isConfigured(provider string) bool {
	status, ok := r.statusMap[provider]
	if !ok {
		return true
	}
	return status.Configured
}

func (r *SandboxRouter) requireConfiguredAdapter(provider string) (SandboxAdapter, error) {
	adapter, ok := r.adapterMap[provider]
	if !ok {
		return nil, r.unknownProviderError(provider)
	}
	if !r.isConfigured(provider) {
		return nil, fmt.Errorf("Provider %q has no credentials configured. Run \"cevvo keys set %s\".", provider, provider)
	}
	return adapter, nil
}

func (r *SandboxRouter) adapterContext(provider string) AdapterContext {
	creds := make(map[string]string)
	if src, ok := r.credentials[provider]; ok {
		maps.Copy(creds, src)
	}
	return AdapterContext{
		Credentials: creds,
		HTTPClient:  r.httpClient,
		Redact:      r.redact,
	}
}

func (r *SandboxRouter) wrapHandle(provider string, handle *AdapterHandle, usdPerHour *float64, route *RouteDecision) *Sandbox {
	fullID := provider + ":" + handle.ProviderID
	statePath := r.statePath
	return &Sandbox{
		ID:         fullID,
		Provider:   provider,
		ProviderID: handle.ProviderID,
		USDPerHour: cloneFloatPtr(usdPerHour),
		Route:      route,
		Files:      handle.Files,
		execFn:     handle.Exec,
		stopFn: func(ctx context.Context) error {
			if err := handle.Stop(ctx); err != nil {
				return err
			}
			if statePath != "" {
				return removeSandboxState(statePath, fullID)
			}
			return nil
		},
	}
}
