package cevvo

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultBaseURL is the public Cevvo pricing API root.
	DefaultBaseURL = "https://api.cevvo.ai/v1"
	// DefaultCacheTTL is the in-memory response cache duration for PriceClient.
	DefaultCacheTTL = 10 * time.Minute
)

var kindGroups = map[string][]string{
	"agents":   {"agent-sandbox", "managed-tool"},
	"boxes":    {"compute", "dev-env", "computer-use"},
	"browsers": {"browser"},
}

var negativeValueRe = regexp.MustCompile(`(?i)^(no|none|false|n/a|unavailable)\b`)

// CevvoError represents a non-2xx or invalid-JSON response from the Cevvo API.
type CevvoError struct {
	Message    string
	Status     int
	Code       string
	RetryAfter *int
	RateLimit  *RateLimitInfo
}

// Error implements the error interface.
func (e *CevvoError) Error() string {
	return e.Message
}

// PriceClientOptions configures NewPriceClient.
type PriceClientOptions struct {
	APIKey       string
	BaseURL      string
	HTTPClient   *http.Client
	Timeout      time.Duration
	CacheTTL     time.Duration
	DisableCache bool
	Redact       func(string) string
}

type cacheEntry struct {
	raw       []byte
	expiresAt time.Time
}

// PriceClient queries and caches responses from the Cevvo pricing API.
type PriceClient struct {
	BaseURL string

	apiKey     string
	httpClient *http.Client
	timeout    time.Duration
	cacheTTL   time.Duration
	redact     func(string) string

	mu            sync.Mutex
	cache         map[string]cacheEntry
	lastRateLimit *RateLimitInfo
}

// NewPriceClient creates a PriceClient for the Cevvo API.
func NewPriceClient(opts PriceClientOptions) *PriceClient {
	apiKey := strings.TrimSpace(opts.APIKey)
	ttl := opts.CacheTTL
	if opts.DisableCache || ttl < 0 {
		ttl = 0
	} else if ttl == 0 {
		ttl = DefaultCacheTTL
	}
	redact := ExtendRedactor(resolveRedact(opts.Redact), []string{apiKey})
	return &PriceClient{
		BaseURL:    normalizeBaseURL(opts.BaseURL),
		apiKey:     apiKey,
		httpClient: resolveHTTPClient(opts.HTTPClient),
		timeout:    opts.Timeout,
		cacheTTL:   ttl,
		redact:     redact,
		cache:      make(map[string]cacheEntry),
	}
}

// HasAPIKey reports whether a Cevvo API key is configured.
func (c *PriceClient) HasAPIKey() bool {
	return c.apiKey != ""
}

// LastRateLimit returns the most recently observed X-RateLimit-* headers, if any.
func (c *PriceClient) LastRateLimit() *RateLimitInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lastRateLimit == nil {
		return nil
	}
	cp := *c.lastRateLimit
	return &cp
}

// ClearCache drops all cached API responses.
func (c *PriceClient) ClearCache() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.cache)
}

// MarshalJSON serializes non-secret client configuration.
func (c *PriceClient) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		BaseURL   string `json:"baseUrl"`
		HasAPIKey bool   `json:"hasApiKey"`
	}{
		BaseURL:   c.BaseURL,
		HasAPIKey: c.HasAPIKey(),
	})
}

// String formats non-secret client metadata.
func (c *PriceClient) String() string {
	return fmt.Sprintf("PriceClient{baseUrl:%s, hasApiKey:%t}", c.BaseURL, c.HasAPIKey())
}

// GoString prevents fmt %#v from displaying the API key.
func (c *PriceClient) GoString() string {
	return c.String()
}

func normalizeBaseURL(raw string) string {
	trimmed := strings.TrimRight(raw, "/")
	if trimmed == "" {
		trimmed = DefaultBaseURL
	}
	if strings.HasSuffix(trimmed, "/v1") {
		return trimmed
	}
	return trimmed + "/v1"
}

func parseIntHeader(headers http.Header, name string) *int {
	raw := strings.TrimSpace(headers.Get(name))
	if raw == "" {
		return nil
	}
	n, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return nil
	}
	v := int(math.Trunc(n))
	return &v
}

func parseRateLimit(headers http.Header) *RateLimitInfo {
	limit := parseIntHeader(headers, "X-RateLimit-Limit")
	remaining := parseIntHeader(headers, "X-RateLimit-Remaining")
	reset := parseIntHeader(headers, "X-RateLimit-Reset")
	if limit == nil || remaining == nil || reset == nil {
		return nil
	}
	return &RateLimitInfo{
		Limit:     *limit,
		Remaining: *remaining,
		Reset:     *reset,
	}
}

func encodeSegment(value, label string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", fmt.Errorf("%s must be a non-empty string.", label)
	}
	return encodeURIComponent(trimmed), nil
}

// MatchesKind reports whether sandbox belongs to the named category or kind group.
func MatchesKind(sandbox SandboxSummary, kind string) bool {
	normalized := strings.ToLower(strings.TrimSpace(kind))
	if normalized == "" || normalized == "all" {
		return true
	}
	cat := strings.ToLower(sandbox.Category)
	if group, ok := kindGroups[normalized]; ok {
		return slices.Contains(group, cat)
	}
	return cat == normalized
}

// EstimateHourlyUSD computes the hourly USD price for a sandbox record at the requested size.
func EstimateHourlyUSD(sandbox SandboxSummary, vcpu, memoryGiB float64) *float64 {
	isBrowser := sandbox.Category == "browser"
	if !isBrowser && sandbox.CPUUSDPerVCPUHour != nil && sandbox.RAMUSDPerGiBHour != nil {
		return floatPtr(roundUSD(*sandbox.CPUUSDPerVCPUHour*vcpu + *sandbox.RAMUSDPerGiBHour*memoryGiB))
	}
	if sandbox.SessionUSDPerHour != nil {
		return floatPtr(roundUSD(*sandbox.SessionUSDPerHour))
	}
	if vcpu == 2 && memoryGiB == 4 && sandbox.Ref2CPU4GiBHourUSD != nil {
		return floatPtr(roundUSD(*sandbox.Ref2CPU4GiBHourUSD))
	}
	return nil
}

// SelectFixedSize picks the smallest tier that meets or exceeds vcpu and memoryGiB.
func SelectFixedSize(tiers []FixedSizeTier, vcpu, memoryGiB float64) *FixedSizeTier {
	var fitting []FixedSizeTier
	for _, tier := range tiers {
		if tier.VCPU >= vcpu && tier.MemoryGiB >= memoryGiB {
			fitting = append(fitting, tier)
		}
	}
	if len(fitting) == 0 {
		return nil
	}
	slices.SortStableFunc(fitting, func(a, b FixedSizeTier) int {
		if c := cmp.Compare(a.VCPU, b.VCPU); c != 0 {
			return c
		}
		return cmp.Compare(a.MemoryGiB, b.MemoryGiB)
	})
	chosen := fitting[0]
	return &chosen
}

func isTruthyCapability(value any) bool {
	switch v := value.(type) {
	case bool:
		return v
	case *bool:
		return v != nil && *v
	case float64:
		return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
	case *float64:
		return v != nil && !math.IsNaN(*v) && !math.IsInf(*v, 0) && *v > 0
	case int:
		return v > 0
	case *int:
		return v != nil && *v > 0
	case string:
		trimmed := strings.TrimSpace(v)
		return trimmed != "" && !negativeValueRe.MatchString(trimmed)
	case *string:
		if v == nil {
			return false
		}
		trimmed := strings.TrimSpace(*v)
		return trimmed != "" && !negativeValueRe.MatchString(trimmed)
	case []any:
		return len(v) > 0
	case []string:
		return len(v) > 0
	default:
		return false
	}
}

func lookupSandboxField(record *SandboxSummary, key string) (any, bool) {
	if record.rawFields != nil {
		raw, ok := record.rawFields[key]
		if !ok {
			return nil, false
		}
		var val any
		if err := json.Unmarshal(raw, &val); err != nil {
			return nil, false
		}
		return val, true
	}
	if record.Extra != nil {
		if val, ok := record.Extra[key]; ok {
			return val, true
		}
	}
	switch key {
	case "slug":
		return record.Slug, true
	case "name":
		return record.Name, true
	case "category":
		return record.Category, true
	case "isolation":
		return record.Isolation, true
	case "cold_start":
		return record.ColdStart, true
	case "max_session":
		return record.MaxSession, true
	case "sdks":
		return record.SDKs, true
	default:
		return nil, false
	}
}

// FindUnmetNeeds lists requested capabilities missing from a /v1/prices record.
func FindUnmetNeeds(record *SandboxSummary, needs []string) []string {
	var unmet []string
	for _, raw := range needs {
		trimmed := strings.TrimSpace(raw)
		need := strings.ToLower(trimmed)
		if need == "" {
			continue
		}
		if record == nil {
			unmet = append(unmet, fmt.Sprintf("%s (no price catalog record)", trimmed))
			continue
		}
		switch need {
		case "persistence":
			if !isTruthyCapability(record.Persistence) {
				unmet = append(unmet, trimmed)
			}
		case "gpu":
			if !isTruthyCapability(record.GPU) {
				unmet = append(unmet, trimmed)
			}
		case "open_source", "open-source":
			if !isTruthyCapability(record.OpenSource) {
				unmet = append(unmet, trimmed)
			}
		case "self_host", "self-host":
			if record.SelfHost == nil || !*record.SelfHost {
				unmet = append(unmet, trimmed)
			}
		case "free_tier", "free-tier":
			hasCredit := record.FreeCreditUSD != nil && *record.FreeCreditUSD > 0
			if !isTruthyCapability(record.FreeTier) && !hasCredit {
				unmet = append(unmet, trimmed)
			}
		default:
			val, ok := lookupSandboxField(record, need)
			if !ok {
				alt := strings.ReplaceAll(need, "-", "_")
				val, ok = lookupSandboxField(record, alt)
			}
			if !ok {
				unmet = append(unmet, fmt.Sprintf("%s (not in /v1/prices)", trimmed))
				continue
			}
			if !isTruthyCapability(val) {
				unmet = append(unmet, trimmed)
			}
		}
	}
	return unmet
}

func formatIntWithCommas(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		b.WriteByte(',')
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func formatSmallPrecision2(v float64) string {
	neg := v < 0
	abs := math.Abs(v)
	sci := strconv.FormatFloat(abs, 'e', 1, 64)
	mantissa, expStr, ok := strings.Cut(sci, "e")
	if !ok {
		return strconv.FormatFloat(v, 'g', 2, 64)
	}
	exp, err := strconv.Atoi(expStr)
	if err != nil {
		return strconv.FormatFloat(v, 'g', 2, 64)
	}
	prefix := ""
	if neg {
		prefix = "-"
	}
	if exp >= -6 && exp < 0 {
		digits := strings.ReplaceAll(mantissa, ".", "")
		zeros := -exp - 1
		frac := strings.Repeat("0", zeros) + digits
		frac = strings.TrimRight(frac, "0")
		if frac == "" {
			return "0"
		}
		return prefix + "0." + frac
	}
	return prefix + strconv.FormatFloat(abs, 'g', 2, 64)
}

// FormatUSD formats a USD amount using the same conventions as the TypeScript CLI.
func FormatUSD(n *float64) string {
	if n == nil || math.IsNaN(*n) {
		return "-"
	}
	v := *n
	if v == 0 {
		return "$0"
	}
	if v >= 1000 {
		return "$" + formatIntWithCommas(int64(math.Round(v)))
	}
	if v >= 1 {
		return fmt.Sprintf("$%.2f", v)
	}
	if v >= 0.1 {
		s := fmt.Sprintf("%.3f", v)
		return "$" + strings.TrimSuffix(s, "0")
	}
	return "$" + formatSmallPrecision2(v)
}

func firstTimeout(opts []RequestOptions) time.Duration {
	if len(opts) > 0 {
		return opts[0].Timeout
	}
	return 0
}

// Raw fetches the full sandbox catalog from GET /v1/prices.
func (c *PriceClient) Raw(ctx context.Context, opts ...RequestOptions) (PricesResponse, error) {
	var out PricesResponse
	if err := c.get(ctx, "/prices", firstTimeout(opts), &out); err != nil {
		return PricesResponse{}, err
	}
	if out.Sandboxes == nil {
		out.Sandboxes = []SandboxSummary{}
	}
	return out, nil
}

// Sandboxes returns sandbox records sorted cheapest first by 2 vCPU / 4 GiB rate (unpriced last).
func (c *PriceClient) Sandboxes(ctx context.Context, query SandboxPriceQuery) ([]SandboxSummary, error) {
	res, err := c.Raw(ctx, RequestOptions{Timeout: query.Timeout})
	if err != nil {
		return nil, err
	}
	items := make([]SandboxSummary, 0, len(res.Sandboxes))
	for _, item := range res.Sandboxes {
		if query.Kind != "" && !MatchesKind(item, query.Kind) {
			continue
		}
		if query.Max != nil {
			if item.Ref2CPU4GiBHourUSD == nil || *item.Ref2CPU4GiBHourUSD > *query.Max {
				continue
			}
		}
		items = append(items, item)
	}
	refRank := func(v *float64) float64 {
		if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
			return math.Inf(1)
		}
		return *v
	}
	slices.SortStableFunc(items, func(a, b SandboxSummary) int {
		return cmp.Compare(refRank(a.Ref2CPU4GiBHourUSD), refRank(b.Ref2CPU4GiBHourUSD))
	})
	if query.Limit != nil {
		if *query.Limit < 0 {
			return nil, errors.New("limit must be a non-negative number.")
		}
		if *query.Limit < len(items) {
			items = items[:*query.Limit]
		}
	}
	return items, nil
}

// GPUs returns GPU chip summaries from GET /v1/gpus.
func (c *PriceClient) GPUs(ctx context.Context, opts ...RequestOptions) ([]GPUSummary, error) {
	var res GPUsResponse
	if err := c.get(ctx, "/gpus", firstTimeout(opts), &res); err != nil {
		return nil, err
	}
	if res.Chips == nil {
		return []GPUSummary{}, nil
	}
	return res.Chips, nil
}

// GPU returns per-cloud offers for one chip from GET /v1/gpus/{chip}. Requires CEVVO_API_KEY.
func (c *PriceClient) GPU(ctx context.Context, chip string, opts ...RequestOptions) (GPUDetailResponse, error) {
	seg, err := encodeSegment(chip, "chip")
	if err != nil {
		return GPUDetailResponse{}, err
	}
	var res GPUDetailResponse
	if err := c.get(ctx, "/gpus/"+seg, firstTimeout(opts), &res); err != nil {
		return GPUDetailResponse{}, err
	}
	return res, nil
}

// Models returns model pricing summaries from GET /v1/models with optional maker and limit filters.
func (c *PriceClient) Models(ctx context.Context, query ModelPriceQuery) ([]ModelSummary, error) {
	var res ModelsResponse
	if err := c.get(ctx, "/models", query.Timeout, &res); err != nil {
		return nil, err
	}
	target := strings.ToLower(strings.TrimSpace(query.Maker))
	items := make([]ModelSummary, 0, len(res.Models))
	for _, item := range res.Models {
		if target != "" && strings.ToLower(item.Maker) != target {
			continue
		}
		items = append(items, item)
	}
	if query.Limit != nil {
		if *query.Limit < 0 {
			return nil, errors.New("limit must be a non-negative number.")
		}
		if *query.Limit < len(items) {
			items = items[:*query.Limit]
		}
	}
	return items, nil
}

// Model returns detail pricing for one model from GET /v1/models/{slug}. Requires CEVVO_API_KEY.
func (c *PriceClient) Model(ctx context.Context, slug string, opts ...RequestOptions) (ModelDetailResponse, error) {
	seg, err := encodeSegment(slug, "slug")
	if err != nil {
		return ModelDetailResponse{}, err
	}
	var res ModelDetailResponse
	if err := c.get(ctx, "/models/"+seg, firstTimeout(opts), &res); err != nil {
		return ModelDetailResponse{}, err
	}
	return res, nil
}

func (c *PriceClient) get(ctx context.Context, routePath string, reqTimeout time.Duration, dst any) error {
	now := time.Now()
	if c.cacheTTL > 0 {
		c.mu.Lock()
		entry, ok := c.cache[routePath]
		c.mu.Unlock()
		if ok && entry.expiresAt.After(now) {
			return json.Unmarshal(entry.raw, dst)
		}
	}

	timeout := reqTimeout
	if timeout <= 0 {
		timeout = c.timeout
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+routePath, nil)
	if err != nil {
		return fmt.Errorf("Cevvo API request failed: %s", SanitizeError(err, c.redact))
	}
	req.Header.Set("Accept", "application/json")
	if c.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if timeout > 0 && errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("Cevvo API request failed: Request timed out after %d ms.", timeout.Milliseconds())
		}
		return fmt.Errorf("Cevvo API request failed: %s", SanitizeError(err, c.redact))
	}
	defer resp.Body.Close()

	rateLimit := parseRateLimit(resp.Header)
	if rateLimit != nil {
		c.mu.Lock()
		cp := *rateLimit
		c.lastRateLimit = &cp
		c.mu.Unlock()
	}

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("Cevvo API request failed: %s", SanitizeError(err, c.redact))
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var envelope struct {
			Error *struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &envelope)
		code := fmt.Sprintf("http_%d", resp.StatusCode)
		msg := fmt.Sprintf("Request failed with HTTP %d.", resp.StatusCode)
		if envelope.Error != nil {
			if envelope.Error.Type != "" {
				code = envelope.Error.Type
			}
			if envelope.Error.Message != "" {
				msg = envelope.Error.Message
			}
		}
		return &CevvoError{
			Message:    c.redact(msg),
			Status:     resp.StatusCode,
			Code:       c.redact(code),
			RetryAfter: parseIntHeader(resp.Header, "Retry-After"),
			RateLimit:  rateLimit,
		}
	}

	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || !json.Valid(raw) {
		return &CevvoError{
			Message:   "Expected a JSON response from the Cevvo API.",
			Status:    resp.StatusCode,
			Code:      "invalid_response",
			RateLimit: rateLimit,
		}
	}

	if err := json.Unmarshal(raw, dst); err != nil {
		return &CevvoError{
			Message:   "Expected a JSON response from the Cevvo API.",
			Status:    resp.StatusCode,
			Code:      "invalid_response",
			RateLimit: rateLimit,
		}
	}

	if c.cacheTTL > 0 {
		stored := make([]byte, len(raw))
		copy(stored, raw)
		c.mu.Lock()
		c.cache[routePath] = cacheEntry{raw: stored, expiresAt: now.Add(c.cacheTTL)}
		c.mu.Unlock()
	}
	return nil
}
