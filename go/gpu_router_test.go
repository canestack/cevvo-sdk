package cevvo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

type stubGPUAdapter struct {
	id          string
	aliases     []string
	events      *[]string
	eventsMu    *sync.Mutex
	avail       func(GPUAvailabilityRequest, AdapterContext) (GPUAvailabilityResult, error)
	launchError func(AdapterContext) string
}

func (a *stubGPUAdapter) record(ev string) {
	if a.events == nil {
		return
	}
	a.eventsMu.Lock()
	*a.events = append(*a.events, ev)
	a.eventsMu.Unlock()
}

func (a *stubGPUAdapter) ID() string             { return a.id }
func (a *stubGPUAdapter) CloudAliases() []string { return a.aliases }

func (a *stubGPUAdapter) CheckAvailability(_ context.Context, req GPUAvailabilityRequest, actx AdapterContext) (GPUAvailabilityResult, error) {
	a.record("avail:" + a.id)
	if a.avail != nil {
		return a.avail(req, actx)
	}
	return GPUAvailabilityResult{Available: true, Region: "us-east-1", Target: a.id}, nil
}

func (a *stubGPUAdapter) Launch(_ context.Context, req GPUAdapterLaunchRequest, actx AdapterContext) (*GPUAdapterHandle, error) {
	a.record("launch:" + a.id)
	if a.launchError != nil {
		return nil, errors.New(actx.Redact(a.launchError(actx)))
	}
	pid := a.id + "-gpu-1"
	region := req.Region
	if region == "" {
		region = "us-east-1"
	}
	return &GPUAdapterHandle{
		ProviderID: pid,
		Status:     "running",
		Chip:       req.Chip,
		Count:      intPtr(req.Count),
		Pricing:    req.Pricing,
		Region:     region,
		Image:      req.Image,
		SSH: &GPUSSHInfo{
			Host:    a.id + ".example",
			Port:    2222,
			User:    "root",
			Command: fmt.Sprintf("ssh -p 2222 root@%s.example", a.id),
		},
		CreatedAt: "2026-12-11T00:00:00Z",
		Stop: func(context.Context) error {
			a.record("stop:" + pid)
			return nil
		},
	}, nil
}

func (a *stubGPUAdapter) Get(_ context.Context, pid string, _ AdapterContext) (*GPUAdapterHandle, error) {
	return &GPUAdapterHandle{
		ProviderID: pid,
		Status:     "running",
		SSH: &GPUSSHInfo{
			Host:    a.id + ".example",
			Port:    2222,
			User:    "root",
			Command: fmt.Sprintf("ssh -p 2222 root@%s.example", a.id),
		},
		Stop: func(context.Context) error {
			a.record("stop:" + pid)
			return nil
		},
	}, nil
}

func (a *stubGPUAdapter) List(context.Context, AdapterContext) ([]AdapterGPUItem, error) {
	return []AdapterGPUItem{{
		ProviderID: a.id + "-gpu-1",
		Status:     "running",
		Chip:       "h100-sxm",
		Count:      intPtr(1),
		SSH: &GPUSSHInfo{
			Host:    a.id + ".example",
			Port:    2222,
			User:    "root",
			Command: fmt.Sprintf("ssh -p 2222 root@%s.example", a.id),
		},
	}}, nil
}

func (a *stubGPUAdapter) Stop(_ context.Context, pid string, _ AdapterContext) error {
	a.record("stop:" + pid)
	return nil
}

type noAvailGPUAdapter struct {
	id      string
	aliases []string
}

func (a *noAvailGPUAdapter) ID() string             { return a.id }
func (a *noAvailGPUAdapter) CloudAliases() []string { return a.aliases }
func (a *noAvailGPUAdapter) Launch(context.Context, GPUAdapterLaunchRequest, AdapterContext) (*GPUAdapterHandle, error) {
	return nil, errors.New("not reached")
}
func (a *noAvailGPUAdapter) Get(context.Context, string, AdapterContext) (*GPUAdapterHandle, error) {
	return nil, errors.New("not reached")
}
func (a *noAvailGPUAdapter) List(context.Context, AdapterContext) ([]AdapterGPUItem, error) {
	return nil, nil
}
func (a *noAvailGPUAdapter) Stop(context.Context, string, AdapterContext) error { return nil }

func TestParseSoldAsCounts(t *testing.T) {
	cases := []struct {
		in   any
		want []int
	}{
		{nil, nil},
		{8, []int{8}},
		{[]any{float64(8), float64(1), float64(4), float64(2), float64(4)}, []int{1, 2, 4, 8}},
		{"1x, 2x, 4x, 8x", []int{1, 2, 4, 8}},
		{"8x H100 (80 GB)", []int{8}},
		{"1-4", []int{1, 2, 3, 4}},
		{"per GPU", nil},
	}
	for _, tc := range cases {
		got := ParseSoldAsCounts(tc.in)
		if !slices.Equal(got, tc.want) {
			t.Errorf("ParseSoldAsCounts(%#v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestGPURouterSoldAsPricingAndStatePreservation(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	statePath := filepath.Join(dir, ".cevvo", "state.json")
	_ = os.MkdirAll(filepath.Dir(statePath), 0o700)
	_ = os.WriteFile(statePath, []byte(`{"sandboxes":[{"id":"e2b:sb-keep","provider":"e2b","providerId":"sb-keep","createdAt":"2026-12-11T00:00:00Z"}]}`), 0o600)

	cevvoKey := makeSentinel(t, "cevvo")
	runpodKey := makeSentinel(t, "runpod")
	lambdaKey := makeSentinel(t, "lambda")
	vastKey := makeSentinel(t, "vast")
	var mu sync.Mutex
	var events []string

	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/gpus/h100-sxm" {
			writeJSONResp(t, w, 200, map[string]any{
				"slug": "h100-sxm",
				"offers": []map[string]any{
					{"cloud": "Lambda", "on_demand_usd": 1.75, "spot_usd": nil, "sold_as": []int{8}},
					{"cloud": "RunPod", "on_demand_usd": 2.1, "spot_usd": nil, "sold_as": "1x, 2x, 4x, 8x"},
					{"cloud": "Vast.ai", "on_demand_usd": 2.4, "spot_usd": 1.35, "sold_as": "1x, 2x, 4x, 8x"},
				},
			})
			return
		}
		writeJSONResp(t, w, 404, map[string]any{})
	})

	cv, err := New(Options{
		BaseURL:    "https://api.cevvo.ai",
		HTTPClient: client,
		Env: map[string]string{
			"HOME":           dir,
			"CEVVO_API_KEY":  cevvoKey,
			"RUNPOD_API_KEY": runpodKey,
			"LAMBDA_API_KEY": lambdaKey,
			"VAST_API_KEY":   vastKey,
		},
		GPUAdapters: []GPUAdapter{
			&stubGPUAdapter{id: "runpod", aliases: []string{"runpod"}, events: &events, eventsMu: &mu},
			&stubGPUAdapter{id: "lambda", aliases: []string{"lambda"}, events: &events, eventsMu: &mu},
			&stubGPUAdapter{id: "vast", aliases: []string{"vast.ai"}, events: &events, eventsMu: &mu},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	one, err := cv.GPUs.Launch(ctx, GPULaunchOptions{Chip: "h100-sxm", Count: intPtr(1), Pricing: PricingOnDemand})
	if err != nil || one.ID != "runpod:runpod-gpu-1" || *one.USDPerHour != 2.1 || one.Route.PriceSource != "cevvo" {
		t.Fatalf("unexpected count=1 launch: %+v, err=%v", one, err)
	}

	eight, err := cv.GPUs.Launch(ctx, GPULaunchOptions{Chip: "h100-sxm", Count: intPtr(8), Pricing: PricingOnDemand})
	if err != nil || eight.Provider != "lambda" || *eight.USDPerGPUHour != 1.75 || *eight.USDPerHour != 14 {
		t.Fatalf("unexpected count=8 launch: %+v, err=%v", eight, err)
	}

	spot, err := cv.GPUs.Launch(ctx, GPULaunchOptions{Chip: "h100-sxm", Count: intPtr(1), Pricing: PricingSpot})
	if err != nil || spot.Provider != "vast" || *spot.USDPerHour != 1.35 {
		t.Fatalf("unexpected spot launch: %+v, err=%v", spot, err)
	}

	listed, err := cv.GPUs.List(ctx)
	if err != nil || len(listed) != 3 {
		t.Fatalf("unexpected list: %+v, err=%v", listed, err)
	}
	reattached, err := cv.GPUs.Get(ctx, "runpod:runpod-gpu-1")
	if err != nil || reattached.SSH.Command != "ssh -p 2222 root@runpod.example" || *reattached.USDPerHour != 2.1 {
		t.Fatalf("unexpected reattach: %+v, err=%v", reattached, err)
	}

	rawState, _ := os.ReadFile(statePath)
	cvJSON, _ := json.Marshal(cv)
	for _, secret := range []string{cevvoKey, runpodKey, lambdaKey, vastKey} {
		if strings.Contains(string(rawState), secret) || strings.Contains(string(cvJSON), secret) {
			t.Fatalf("secret leaked")
		}
	}

	if err := one.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	state := ReadState(statePath)
	if len(state.Sandboxes) != 1 || state.Sandboxes[0].ID != "e2b:sb-keep" {
		t.Fatalf("expected sandbox entry preserved, got %+v", state.Sandboxes)
	}
	for _, g := range state.GPUs {
		if g.ID == "runpod:runpod-gpu-1" {
			t.Fatalf("expected stopped GPU removed from state")
		}
	}
}

func TestGPURouterCapacityAndLaunchFallbackRedactsSecrets(t *testing.T) {
	ctx := context.Background()
	runpodKey := makeSentinel(t, "runpod")
	var mu sync.Mutex
	var events []string

	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(t, w, 200, map[string]any{
			"slug": "h100-sxm",
			"offers": []map[string]any{
				{"cloud": "Vast.ai", "on_demand_usd": 1.5, "sold_as": []int{1}},
				{"cloud": "RunPod", "on_demand_usd": 2.0, "sold_as": []int{1}},
				{"cloud": "Lambda", "on_demand_usd": 2.5, "sold_as": []int{1}},
			},
		})
	})

	cv, err := New(Options{
		BaseURL:    "https://api.cevvo.ai",
		HTTPClient: client,
		Env: map[string]string{
			"HOME":           t.TempDir(),
			"CEVVO_API_KEY":  makeSentinel(t, "cevvo"),
			"RUNPOD_API_KEY": runpodKey,
			"LAMBDA_API_KEY": makeSentinel(t, "lambda"),
			"VAST_API_KEY":   makeSentinel(t, "vast"),
		},
		GPUAdapters: []GPUAdapter{
			&stubGPUAdapter{
				id:       "vast",
				aliases:  []string{"vast.ai"},
				events:   &events,
				eventsMu: &mu,
				avail: func(GPUAvailabilityRequest, AdapterContext) (GPUAvailabilityResult, error) {
					return GPUAvailabilityResult{Available: false, Reason: "no live capacity on Vast.ai"}, nil
				},
			},
			&stubGPUAdapter{
				id:          "runpod",
				aliases:     []string{"runpod"},
				events:      &events,
				eventsMu:    &mu,
				launchError: func(AdapterContext) string { return "host error using " + runpodKey },
			},
			&stubGPUAdapter{id: "lambda", aliases: []string{"lambda"}, events: &events, eventsMu: &mu},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	machine, err := cv.GPUs.Launch(ctx, GPULaunchOptions{Chip: "h100-sxm", Count: intPtr(1)})
	if err != nil || machine.Provider != "lambda" {
		t.Fatalf("expected fallback to lambda, got %+v, err=%v", machine, err)
	}
	wantEvents := []string{"avail:vast", "avail:runpod", "launch:runpod", "avail:lambda", "launch:lambda"}
	if !slices.Equal(events, wantEvents) {
		t.Fatalf("events = %v, want %v", events, wantEvents)
	}
	for _, c := range machine.Route.Candidates {
		if c.Provider == "runpod" {
			if c.Status != "failed" || strings.Contains(c.Reason, runpodKey) || !strings.Contains(c.Reason, "[REDACTED]") {
				t.Fatalf("unexpected runpod candidate: %+v", c)
			}
		}
	}
}

func TestGPURouterDirectPricingFallbackWithoutCevvoKey(t *testing.T) {
	ctx := context.Background()
	cevvoCalled := false
	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		cevvoCalled = true
		w.WriteHeader(500)
	})

	var notices []string
	cv, err := New(Options{
		BaseURL:    "https://api.cevvo.ai",
		HTTPClient: client,
		Env: map[string]string{
			"HOME":           t.TempDir(),
			"RUNPOD_API_KEY": makeSentinel(t, "rp"),
			"VAST_API_KEY":   makeSentinel(t, "vast"),
		},
		GPUAdapters: []GPUAdapter{
			&stubGPUAdapter{
				id:      "runpod",
				aliases: []string{"runpod"},
				avail: func(GPUAvailabilityRequest, AdapterContext) (GPUAvailabilityResult, error) {
					return GPUAvailabilityResult{Available: true, USDPerHour: floatPtr(2.4)}, nil
				},
			},
			&stubGPUAdapter{
				id:      "vast",
				aliases: []string{"vast.ai"},
				avail: func(GPUAvailabilityRequest, AdapterContext) (GPUAvailabilityResult, error) {
					return GPUAvailabilityResult{Available: true, USDPerHour: floatPtr(1.8)}, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	machine, err := cv.GPUs.Launch(ctx, GPULaunchOptions{
		Chip:     "h100-sxm",
		OnNotice: func(msg string) { notices = append(notices, msg) },
	})
	if err != nil || cevvoCalled || machine.Provider != "vast" || *machine.USDPerHour != 1.8 || machine.Route.PriceSource != "provider" {
		t.Fatalf("unexpected direct pricing result: %+v, err=%v, cevvoCalled=%t", machine, err, cevvoCalled)
	}
	if len(notices) != 1 || !strings.Contains(notices[0], "CEVVO_API_KEY") {
		t.Fatalf("unexpected notices: %v", notices)
	}

	noPriceCV, _ := New(Options{
		Env:         map[string]string{"HOME": t.TempDir(), "RUNPOD_API_KEY": makeSentinel(t, "rp")},
		GPUAdapters: []GPUAdapter{&noAvailGPUAdapter{id: "runpod", aliases: []string{"runpod"}}},
	})
	_, err = noPriceCV.GPUs.Launch(ctx, GPULaunchOptions{Chip: "h100-sxm"})
	if err == nil || !strings.Contains(err.Error(), "CEVVO_API_KEY is not set") {
		t.Fatalf("expected missing pricing error, got %v", err)
	}
}

func TestGPURouterConfirmCancelAndPrivateKeyRejection(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var events []string
	cv, err := New(Options{
		Env: map[string]string{"HOME": t.TempDir(), "RUNPOD_API_KEY": makeSentinel(t, "rp")},
		GPUAdapters: []GPUAdapter{
			&stubGPUAdapter{
				id:       "runpod",
				aliases:  []string{"runpod"},
				events:   &events,
				eventsMu: &mu,
				avail: func(GPUAvailabilityRequest, AdapterContext) (GPUAvailabilityResult, error) {
					return GPUAvailabilityResult{Available: true, USDPerHour: floatPtr(1.99)}, nil
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = cv.GPUs.Launch(ctx, GPULaunchOptions{
		Chip:    "h100-sxm",
		Confirm: func(context.Context, GPULaunchPlan) (bool, error) { return false, nil },
	})
	if !errors.Is(err, ErrLaunchCancelled) {
		t.Fatalf("expected ErrLaunchCancelled, got %v", err)
	}
	for _, ev := range events {
		if strings.HasPrefix(ev, "launch:") {
			t.Fatalf("launch should not be called when confirm declines")
		}
	}

	_, err = cv.GPUs.Launch(ctx, GPULaunchOptions{
		Chip:         "h100-sxm",
		SSHPublicKey: "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----",
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "public key") {
		t.Fatalf("expected private key rejection, got %v", err)
	}
}
