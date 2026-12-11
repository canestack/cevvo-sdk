package cevvo

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type stubSandboxFiles struct{ id string }

func (f stubSandboxFiles) Read(context.Context, string) (string, error) {
	return "content-" + f.id, nil
}
func (stubSandboxFiles) Write(context.Context, string, string) error { return nil }

type stubSandboxAdapter struct {
	id        string
	priceSlug string
	tiers     []FixedSizeTier
	failWith  func(AdapterContext) string
	onStop    func(string)
}

func (a *stubSandboxAdapter) ID() string        { return a.id }
func (a *stubSandboxAdapter) PriceSlug() string { return a.priceSlug }

func (a *stubSandboxAdapter) ResolveSize(vcpu, memoryGiB float64) (ResolvedSize, error) {
	if len(a.tiers) > 0 {
		tier := SelectFixedSize(a.tiers, vcpu, memoryGiB)
		if tier == nil {
			return ResolvedSize{}, errors.New("no size tier fits request")
		}
		return ResolvedSize{VCPU: tier.VCPU, MemoryGiB: tier.MemoryGiB, USDPerHour: tier.USDPerHour}, nil
	}
	return ResolvedSize{VCPU: vcpu, MemoryGiB: memoryGiB}, nil
}

func (a *stubSandboxAdapter) Create(_ context.Context, req AdapterCreateRequest, actx AdapterContext) (*AdapterHandle, error) {
	if a.failWith != nil {
		return nil, errors.New(actx.Redact(a.failWith(actx)))
	}
	pid := a.id + "-42"
	return &AdapterHandle{
		ProviderID: pid,
		Status:     "running",
		VCPU:       floatPtr(req.VCPU),
		MemoryGiB:  floatPtr(req.MemoryGiB),
		Image:      req.Image,
		Files:      stubSandboxFiles{id: a.id},
		Exec: func(_ context.Context, cmd string, _ *ExecOptions) (ExecResult, error) {
			return ExecResult{Stdout: a.id + ":" + cmd, DurationMs: 1}, nil
		},
		Stop: func(context.Context) error {
			if a.onStop != nil {
				a.onStop(pid)
			}
			return nil
		},
	}, nil
}

func (a *stubSandboxAdapter) Get(_ context.Context, pid string, _ AdapterContext) (*AdapterHandle, error) {
	return &AdapterHandle{
		ProviderID: pid,
		Status:     "running",
		Files:      stubSandboxFiles{id: a.id},
		Exec: func(_ context.Context, cmd string, _ *ExecOptions) (ExecResult, error) {
			return ExecResult{Stdout: "get:" + a.id + ":" + cmd, DurationMs: 1}, nil
		},
		Stop: func(context.Context) error {
			if a.onStop != nil {
				a.onStop(pid)
			}
			return nil
		},
	}, nil
}

func (a *stubSandboxAdapter) List(context.Context, AdapterContext) ([]AdapterSandboxItem, error) {
	return []AdapterSandboxItem{{ProviderID: a.id + "-42", Status: "running", VCPU: floatPtr(2), MemoryGiB: floatPtr(4)}}, nil
}

func (a *stubSandboxAdapter) Stop(_ context.Context, pid string, _ AdapterContext) error {
	if a.onStop != nil {
		a.onStop(pid)
	}
	return nil
}

func newPriceClient(t *testing.T, payload map[string]any) *http.Client {
	t.Helper()
	return newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSONResp(t, w, 200, payload)
	})
}

func TestSandboxRouterCheapestStateAndLifecycle(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	e2bKey := makeSentinel(t, "e2b")
	daytonaKey := makeSentinel(t, "daytona")
	var stopped []string
	client := newPriceClient(t, samplePricesMap())

	cv, err := New(Options{
		Policy:     PolicyCheapest,
		BaseURL:    "https://api.cevvo.ai",
		HTTPClient: client,
		Env:        map[string]string{"HOME": dir, "E2B_API_KEY": e2bKey, "DAYTONA_API_KEY": daytonaKey},
		SandboxAdapters: []SandboxAdapter{
			&stubSandboxAdapter{id: "e2b", priceSlug: "e2b", onStop: func(id string) { stopped = append(stopped, id) }},
			&stubSandboxAdapter{id: "daytona", priceSlug: "daytona", onStop: func(id string) { stopped = append(stopped, id) }},
			&stubSandboxAdapter{id: "modal", priceSlug: "modal-sandboxes"},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	sb, err := cv.Sandboxes.Create(ctx, SandboxCreateOptions{VCPU: floatPtr(2), MemoryGiB: floatPtr(4)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sb.ID != "daytona:daytona-42" || sb.Provider != "daytona" || *sb.USDPerHour != 0.15 || sb.Route.Chosen != "daytona" {
		t.Fatalf("unexpected sandbox: %+v", sb)
	}

	statePath := filepath.Join(dir, ".cevvo", "state.json")
	rawState, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ReadFile state: %v", err)
	}
	text := string(rawState)
	if !strings.Contains(text, "daytona:daytona-42") || strings.Contains(text, e2bKey) || strings.Contains(text, daytonaKey) {
		t.Fatalf("invalid state contents: %s", text)
	}

	listed, err := cv.Sandboxes.List(ctx)
	if err != nil || len(listed) != 2 {
		t.Fatalf("unexpected list: %+v, err=%v", listed, err)
	}

	reattached, err := cv.Sandboxes.Get(ctx, sb.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	res, err := reattached.Exec(ctx, "id", nil)
	if err != nil || res.Stdout != "get:daytona:id" {
		t.Fatalf("unexpected exec: %+v, err=%v", res, err)
	}

	if err := sb.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !slices.Equal(stopped, []string{"daytona-42"}) {
		t.Fatalf("unexpected stopped: %v", stopped)
	}
	var parsed LocalState
	rawState, _ = os.ReadFile(statePath)
	_ = json.Unmarshal(rawState, &parsed)
	if len(parsed.Sandboxes) != 0 {
		t.Fatalf("expected sandbox removed from state: %+v", parsed.Sandboxes)
	}
}

func TestSandboxRouterPreferOnlyAndRedactedFallback(t *testing.T) {
	ctx := context.Background()
	e2bKey := makeSentinel(t, "e2b-fail")
	daytonaKey := makeSentinel(t, "daytona-ok")
	client := newPriceClient(t, samplePricesMap())

	cv, err := New(Options{
		Policy:     PolicyPrefer,
		Prefer:     []string{"e2b", "daytona"},
		Only:       []string{"e2b", "daytona"},
		BaseURL:    "https://api.cevvo.ai",
		HTTPClient: client,
		Env:        map[string]string{"HOME": t.TempDir(), "E2B_API_KEY": e2bKey, "DAYTONA_API_KEY": daytonaKey},
		SandboxAdapters: []SandboxAdapter{
			&stubSandboxAdapter{id: "e2b", priceSlug: "e2b", failWith: func(AdapterContext) string { return "quota hit using " + e2bKey }},
			&stubSandboxAdapter{id: "daytona", priceSlug: "daytona"},
			&stubSandboxAdapter{id: "extra", priceSlug: "modal-sandboxes"},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	sb, err := cv.Sandboxes.Create(ctx, SandboxCreateOptions{VCPU: floatPtr(2), MemoryGiB: floatPtr(4)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sb.Provider != "daytona" {
		t.Fatalf("expected fallback to daytona, got %q", sb.Provider)
	}
	for _, c := range sb.Route.Candidates {
		if c.Provider == "e2b" {
			if c.Status != "failed" || strings.Contains(c.Reason, e2bKey) || !strings.Contains(c.Reason, "[REDACTED]") {
				t.Fatalf("unexpected e2b candidate: %+v", c)
			}
		}
		if c.Provider == "extra" {
			if c.Status != "skipped" || !strings.Contains(c.Reason, "only") {
				t.Fatalf("unexpected extra candidate: %+v", c)
			}
		}
	}
}

func TestSandboxRouterNeedsAndUnpublishedNeeds(t *testing.T) {
	ctx := context.Background()
	prices := samplePricesMap()
	list := prices["sandboxes"].([]map[string]any)
	list[0]["cpu_usd_per_vcpu_hour"] = 0.01
	list[0]["ram_usd_per_gib_hour"] = 0.01
	client := newPriceClient(t, prices)

	cv, err := New(Options{
		BaseURL:    "https://api.cevvo.ai",
		HTTPClient: client,
		Env: map[string]string{
			"HOME":            t.TempDir(),
			"E2B_API_KEY":     makeSentinel(t, "e2b"),
			"DAYTONA_API_KEY": makeSentinel(t, "daytona"),
		},
		SandboxAdapters: []SandboxAdapter{
			&stubSandboxAdapter{id: "e2b", priceSlug: "e2b"},
			&stubSandboxAdapter{id: "daytona", priceSlug: "daytona"},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	sb, err := cv.Sandboxes.Create(ctx, SandboxCreateOptions{
		VCPU:      floatPtr(2),
		MemoryGiB: floatPtr(4),
		Needs:     []string{"gpu", "persistence"},
	})
	if err != nil || sb.Provider != "daytona" {
		t.Fatalf("expected daytona for gpu+persistence, got %+v, err=%v", sb, err)
	}

	_, err = cv.Sandboxes.Create(ctx, SandboxCreateOptions{
		VCPU:      floatPtr(2),
		MemoryGiB: floatPtr(4),
		Needs:     []string{"ports"},
	})
	if err == nil || !strings.Contains(err.Error(), "ports (not in /v1/prices)") {
		t.Fatalf("expected unpublished ports error, got %v", err)
	}
}

func TestSandboxRouterFixedSizeTier(t *testing.T) {
	client := newPriceClient(t, samplePricesMap())
	cv, err := New(Options{
		BaseURL:    "https://api.cevvo.ai",
		HTTPClient: client,
		Env:        map[string]string{"HOME": t.TempDir()},
		SandboxAdapters: []SandboxAdapter{
			&stubSandboxAdapter{
				id:        "fixed-cloud",
				priceSlug: "fixed-cloud",
				tiers: []FixedSizeTier{
					{VCPU: 1, MemoryGiB: 2, USDPerHour: floatPtr(0.08)},
					{VCPU: 4, MemoryGiB: 8, USDPerHour: floatPtr(0.32)},
					{VCPU: 8, MemoryGiB: 16, USDPerHour: floatPtr(0.64)},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	sb, err := cv.Sandboxes.Create(context.Background(), SandboxCreateOptions{VCPU: floatPtr(2), MemoryGiB: floatPtr(4)})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if *sb.USDPerHour != 0.32 || sb.Route.Candidates[0].BilledVCPU != 4 || sb.Route.Candidates[0].BilledMemoryGiB != 8 {
		t.Fatalf("unexpected fixed-tier billing: %+v", sb)
	}
}

func TestSandboxRouterModalUnsupportedMessage(t *testing.T) {
	cv, err := New(Options{Env: map[string]string{"HOME": t.TempDir()}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = cv.Sandboxes.Create(context.Background(), SandboxCreateOptions{Provider: "modal"})
	if err == nil || !strings.Contains(err.Error(), "not supported in the Go CLI") {
		t.Fatalf("expected clear Modal unsupported message, got %v", err)
	}
}
