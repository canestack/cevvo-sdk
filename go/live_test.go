package cevvo

import (
	"context"
	"os"
	"strings"
	"testing"
)

func TestLiveCevvoDetailRoutes(t *testing.T) {
	if os.Getenv("CEVVO_API_KEY") == "" {
		t.Skip("CEVVO_API_KEY not set")
	}
	ctx := context.Background()
	cv, err := New(Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := cv.Prices.GPU(ctx, "h100-sxm"); err != nil {
		t.Fatalf("GPU detail: %v", err)
	}
	if _, err := cv.Prices.Model(ctx, "glm-5-3"); err != nil {
		t.Fatalf("Model detail: %v", err)
	}
}

func TestLiveSandboxRoundTrip(t *testing.T) {
	providers := []struct {
		name   string
		envVar string
	}{
		{"e2b", "E2B_API_KEY"},
		{"daytona", "DAYTONA_API_KEY"},
	}
	for _, p := range providers {
		t.Run(p.name, func(t *testing.T) {
			if os.Getenv(p.envVar) == "" {
				t.Skipf("%s not set", p.envVar)
			}
			ctx := context.Background()
			cv, err := New(Options{})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			vcpu, mem, timeout := 1.0, 1.0, 5.0
			sb, err := cv.Sandboxes.Create(ctx, SandboxCreateOptions{
				Provider:       p.name,
				VCPU:           &vcpu,
				MemoryGiB:      &mem,
				TimeoutMinutes: &timeout,
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			defer func() { _ = sb.Stop(ctx) }()
			if err := sb.Files.Write(ctx, "/tmp/cevvo-smoke.txt", "ok"); err != nil {
				t.Fatalf("Write: %v", err)
			}
			got, err := sb.Files.Read(ctx, "/tmp/cevvo-smoke.txt")
			if err != nil || got != "ok" {
				t.Fatalf("Read = %q, err=%v", got, err)
			}
			res, err := sb.Exec(ctx, "echo cevvo-ok", nil)
			if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "cevvo-ok") {
				t.Fatalf("Exec = %+v, err=%v", res, err)
			}
		})
	}
}

func TestLiveGPUList(t *testing.T) {
	providers := []struct {
		name   string
		envVar string
	}{
		{"runpod", "RUNPOD_API_KEY"},
		{"lambda", "LAMBDA_API_KEY"},
		{"vast", "VAST_API_KEY"},
	}
	for _, p := range providers {
		t.Run(p.name, func(t *testing.T) {
			if os.Getenv(p.envVar) == "" {
				t.Skipf("%s not set", p.envVar)
			}
			cv, err := New(Options{Only: []string{p.name}})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if _, err := cv.GPUs.List(context.Background()); err != nil {
				t.Fatalf("List: %v", err)
			}
		})
	}
}
