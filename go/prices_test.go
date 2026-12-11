package cevvo

import (
	"context"
	"errors"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestPriceClientFiltersAndCaches(t *testing.T) {
	ctx := context.Background()
	apiKey := makeSentinel(t, "cevvo")
	var mu sync.Mutex
	var priceCalls int
	authByPath := map[string]string{}

	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authByPath[r.URL.Path] = r.Header.Get("Authorization")
		if r.URL.Path == "/v1/prices" {
			priceCalls++
		}
		mu.Unlock()
		switch r.URL.Path {
		case "/v1/prices":
			w.Header().Set("X-RateLimit-Limit", "100")
			w.Header().Set("X-RateLimit-Remaining", "99")
			w.Header().Set("X-RateLimit-Reset", "1700000000")
			writeJSONResp(t, w, 200, samplePricesMap())
		case "/v1/gpus":
			writeJSONResp(t, w, 200, sampleGPUsMap())
		case "/v1/gpus/h100-sxm":
			writeJSONResp(t, w, 200, map[string]any{
				"slug":   "h100-sxm",
				"offers": []map[string]any{{"cloud": "RunPod", "on_demand_usd": 1.99}},
			})
		case "/v1/models":
			writeJSONResp(t, w, 200, sampleModelsMap())
		case "/v1/models/glm-5-3":
			writeJSONResp(t, w, 200, map[string]any{"slug": "glm-5-3", "maker": "Z.ai"})
		default:
			writeJSONResp(t, w, 404, map[string]any{"error": map[string]any{"type": "not_found", "message": "Not found"}})
		}
	})

	cv, err := New(Options{
		APIKey:     apiKey,
		BaseURL:    "https://api.cevvo.ai",
		Env:        map[string]string{"HOME": t.TempDir()},
		HTTPClient: client,
		CacheTTL:   10 * time.Minute,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	sandboxes, err := cv.Prices.Sandboxes(ctx, SandboxPriceQuery{
		Kind:  "agent-sandbox",
		Max:   floatPtr(0.2),
		Limit: intPtr(1),
	})
	if err != nil {
		t.Fatalf("Sandboxes: %v", err)
	}
	if len(sandboxes) != 1 || sandboxes[0].Slug != "daytona" {
		t.Fatalf("unexpected sandboxes: %+v", sandboxes)
	}

	rl := cv.Prices.LastRateLimit()
	if rl == nil || rl.Limit != 100 || rl.Remaining != 99 || rl.Reset != 1700000000 {
		t.Fatalf("unexpected rate limit: %+v", rl)
	}

	allAgents, err := cv.Prices.Sandboxes(ctx, SandboxPriceQuery{Kind: "agents"})
	if err != nil {
		t.Fatalf("Sandboxes agents: %v", err)
	}
	if len(allAgents) != 3 {
		t.Fatalf("expected 3 agents, got %d", len(allAgents))
	}
	if priceCalls != 1 {
		t.Fatalf("expected 1 cached /v1/prices call, got %d", priceCalls)
	}

	gpus, err := cv.Prices.GPUs(ctx)
	if err != nil || len(gpus) != 2 || gpus[0].Slug != "rtx-4090" {
		t.Fatalf("unexpected gpus: %+v, err=%v", gpus, err)
	}

	gpuDetail, err := cv.Prices.GPU(ctx, "h100-sxm")
	if err != nil || gpuDetail.Slug != "h100-sxm" {
		t.Fatalf("unexpected gpu detail: %+v, err=%v", gpuDetail, err)
	}
	if authByPath["/v1/gpus/h100-sxm"] != "Bearer "+apiKey {
		t.Fatalf("missing bearer token on /v1/gpus/h100-sxm")
	}

	models, err := cv.Prices.Models(ctx, ModelPriceQuery{Maker: "deepseek"})
	if err != nil || len(models) != 1 || models[0].Slug != "deepseek-v4-1-flash-1017" {
		t.Fatalf("unexpected models: %+v, err=%v", models, err)
	}

	modelDetail, err := cv.Prices.Model(ctx, "glm-5-3")
	if err != nil || modelDetail.Slug != "glm-5-3" {
		t.Fatalf("unexpected model detail: %+v, err=%v", modelDetail, err)
	}
	if authByPath["/v1/models/glm-5-3"] != "Bearer "+apiKey {
		t.Fatalf("missing bearer token on /v1/models/glm-5-3")
	}
}

func TestPriceClientRedactsAPIKeyOnError(t *testing.T) {
	apiKey := makeSentinel(t, "cevvo-secret")
	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		writeJSONResp(t, w, 401, map[string]any{
			"error": map[string]any{
				"type":    "invalid_api_key",
				"message": "Rejected token " + apiKey,
			},
		})
	})

	cv, err := New(Options{
		BaseURL:    "https://api.cevvo.ai/v1",
		Env:        map[string]string{"HOME": t.TempDir(), "CEVVO_API_KEY": apiKey},
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = cv.Prices.GPU(context.Background(), "h100-sxm")
	var cevvoErr *CevvoError
	if !errors.As(err, &cevvoErr) {
		t.Fatalf("expected CevvoError, got %T: %v", err, err)
	}
	if cevvoErr.Status != 401 || cevvoErr.RetryAfter == nil || *cevvoErr.RetryAfter != 30 {
		t.Fatalf("unexpected error metadata: %+v", cevvoErr)
	}
	if strings.Contains(cevvoErr.Message, apiKey) || !strings.Contains(cevvoErr.Message, "[REDACTED]") {
		t.Fatalf("expected redacted message, got %q", cevvoErr.Message)
	}
}

func TestPriceClientSandboxesSortOrderAndRawPreserved(t *testing.T) {
	fixture := samplePricesMap()
	list := fixture["sandboxes"].([]map[string]any)
	unpriced := map[string]any{}
	for k, v := range list[0] {
		unpriced[k] = v
	}
	unpriced["slug"] = "unpriced-cloud"
	unpriced["name"] = "Unpriced Cloud"
	unpriced["ref_2cpu_4gib_hour_usd"] = nil
	fixture["sandboxes"] = append([]map[string]any{unpriced}, list...)

	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(t, w, 200, fixture)
	})

	cv, err := New(Options{
		BaseURL:    "https://api.cevvo.ai",
		Env:        map[string]string{"HOME": t.TempDir()},
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	all, err := cv.Prices.Sandboxes(context.Background(), SandboxPriceQuery{})
	if err != nil {
		t.Fatalf("Sandboxes: %v", err)
	}
	slugs := make([]string, len(all))
	for i, s := range all {
		slugs[i] = s.Slug
	}
	want := []string{"cloud-browser", "daytona", "e2b", "modal-sandboxes", "unpriced-cloud"}
	if !slices.Equal(slugs, want) {
		t.Fatalf("got slugs %v, want %v", slugs, want)
	}

	topThree, err := cv.Prices.Sandboxes(context.Background(), SandboxPriceQuery{Limit: intPtr(3)})
	if err != nil {
		t.Fatalf("Sandboxes limit: %v", err)
	}
	topSlugs := []string{topThree[0].Slug, topThree[1].Slug, topThree[2].Slug}
	if !slices.Equal(topSlugs, want[:3]) {
		t.Fatalf("got top 3 %v, want %v", topSlugs, want[:3])
	}

	raw, err := cv.Prices.Raw(context.Background())
	if err != nil {
		t.Fatalf("Raw: %v", err)
	}
	if raw.Sandboxes[0].Slug != "unpriced-cloud" {
		t.Fatalf("expected raw order preserved, got %q", raw.Sandboxes[0].Slug)
	}
}

func TestFormatUSD(t *testing.T) {
	nan := math.NaN()
	cases := []struct {
		in   *float64
		want string
	}{
		{nil, "-"},
		{&nan, "-"},
		{floatPtr(0), "$0"},
		{floatPtr(0.02), "$0.02"},
		{floatPtr(0.0697), "$0.07"},
		{floatPtr(0.0999), "$0.1"},
		{floatPtr(0.1), "$0.10"},
		{floatPtr(0.15), "$0.15"},
		{floatPtr(0.1656), "$0.166"},
		{floatPtr(1.99), "$1.99"},
		{floatPtr(14), "$14.00"},
		{floatPtr(1234.6), "$1,235"},
	}
	for _, tc := range cases {
		if got := FormatUSD(tc.in); got != tc.want {
			t.Errorf("FormatUSD(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
