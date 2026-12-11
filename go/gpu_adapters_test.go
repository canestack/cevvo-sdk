package cevvo

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
)

type recordedReq struct {
	method string
	path   string
	body   map[string]any
}

func TestRunPodAdapterLifecycle(t *testing.T) {
	ctx := context.Background()
	apiKey := makeSentinel(t, "runpod")
	pubKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestRunpodKey user@host"
	var mu sync.Mutex
	var reqs []recordedReq

	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Origin") != "https://api.runpod.io" {
			t.Errorf("unexpected origin %q", r.Header.Get("X-Test-Origin"))
		}
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			t.Errorf("missing bearer auth")
		}
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		mu.Lock()
		reqs = append(reqs, recordedReq{method: r.Method, path: r.URL.RequestURI(), body: body})
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v2/catalog/gpus":
			writeJSONResp(t, w, 200, map[string]any{
				"gpus": []map[string]any{
					{
						"id":           "NVIDIA H100 80GB HBM3",
						"name":         "H100 SXM",
						"memory":       80,
						"secure":       true,
						"community":    true,
						"price":        map[string]any{"secure": 2.69, "community": 1.99},
						"maxCount":     map[string]any{"secure": 8, "community": 4},
						"availability": "HIGH",
						"dataCenters":  []map[string]any{{"id": "US-TX-3", "name": "US Texas 3", "availability": "HIGH"}},
					},
					{
						"id":           "NVIDIA H100 PCIe",
						"name":         "H100 PCIe",
						"memory":       80,
						"secure":       true,
						"community":    false,
						"price":        map[string]any{"secure": 1.5, "community": 0},
						"maxCount":     map[string]any{"secure": 8, "community": 0},
						"availability": "HIGH",
					},
					{
						"id":           "NVIDIA B200",
						"name":         "B200",
						"memory":       192,
						"secure":       true,
						"community":    false,
						"price":        map[string]any{"secure": 5.5, "community": 0},
						"maxCount":     map[string]any{"secure": 8, "community": 0},
						"availability": "NONE",
					},
				},
			})
			return
		case r.Method == http.MethodPost && r.URL.Path == "/v2/pods":
			gpu := body["gpu"].(map[string]any)
			writeJSONResp(t, w, 201, map[string]any{
				"id":           "pod-rp-1",
				"name":         body["name"],
				"status":       "RUNNING",
				"image":        body["image"],
				"cloud":        body["cloud"],
				"dataCenterId": "US-TX-3",
				"gpu":          map[string]any{"id": gpu["id"], "count": gpu["count"]},
				"cost":         3.98,
				"ssh": map[string]any{
					"direct": map[string]any{
						"host":     "203.0.113.10",
						"port":     41022,
						"username": "root",
						"command":  "ssh root@203.0.113.10 -p 41022",
					},
					"proxy": map[string]any{"host": "ssh.runpod.io", "port": 22, "username": "pod-rp-1-token"},
				},
				"createdAt": "2026-12-11T00:00:00Z",
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/v2/pods/pod-rp-1":
			writeJSONResp(t, w, 200, map[string]any{
				"id":     "pod-rp-1",
				"status": "RUNNING",
				"gpu":    map[string]any{"id": "NVIDIA H100 80GB HBM3", "count": 2},
				"cost":   3.98,
				"ssh":    map[string]any{"direct": map[string]any{"host": "203.0.113.10", "port": 41022, "username": "root"}},
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/v2/pods/pod-rp-stopped":
			writeJSONResp(t, w, 200, map[string]any{
				"id":     "pod-rp-stopped",
				"status": "EXITED",
				"gpu":    map[string]any{"id": "NVIDIA H100 80GB HBM3", "count": 1},
				"cost":   1.99,
				"ssh":    map[string]any{"direct": map[string]any{"host": "203.0.113.10", "port": 41022, "username": "root"}},
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/v2/pods":
			if r.URL.Query().Get("cursor") == "" {
				writeJSONResp(t, w, 200, map[string]any{
					"pods": []map[string]any{
						{"id": "pod-rp-1", "status": "RUNNING", "gpu": map[string]any{"id": "NVIDIA H100 80GB HBM3", "count": 2}, "cost": 3.98},
						{"id": "pod-cpu-only", "status": "RUNNING", "cost": 0.1},
					},
					"pagination": map[string]any{"hasNextPage": true, "nextCursor": "cur-2"},
				})
				return
			}
			writeJSONResp(t, w, 200, map[string]any{
				"pods":       []map[string]any{{"id": "pod-rp-2", "status": "PROVISIONING", "gpu": map[string]any{"id": "NVIDIA GeForce RTX 4090", "count": 1}, "cost": 0.31}},
				"pagination": map[string]any{"hasNextPage": false, "nextCursor": nil},
			})
			return
		case r.Method == http.MethodDelete && r.URL.Path == "/v2/pods/pod-rp-1":
			w.WriteHeader(204)
			return
		}
		w.WriteHeader(500)
		_, _ = io.WriteString(w, "bad token "+apiKey)
	})

	adapter := NewRunPodAdapter()
	actx := AdapterContext{
		Credentials: map[string]string{"RUNPOD_API_KEY": apiKey},
		HTTPClient:  client,
		Redact:      NewRedactor([]string{apiKey}),
	}

	avail, err := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "h100-sxm", Count: 2, Pricing: PricingOnDemand}, actx)
	if err != nil || !avail.Available || *avail.USDPerGPUHour != 1.99 || *avail.USDPerHour != 3.98 {
		t.Fatalf("unexpected avail: %+v, err=%v", avail, err)
	}
	avail8, err := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "h100-sxm", Count: 8, Pricing: PricingOnDemand}, actx)
	if err != nil || !avail8.Available || *avail8.USDPerGPUHour != 2.69 || *avail8.USDPerHour != 21.52 {
		t.Fatalf("unexpected avail8: %+v, err=%v", avail8, err)
	}
	noStock, err := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "b200", Count: 1, Pricing: PricingOnDemand}, actx)
	if err != nil || noStock.Available {
		t.Fatalf("expected b200 unavailable: %+v", noStock)
	}
	spot, err := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "h100-sxm", Count: 1, Pricing: PricingSpot}, actx)
	if err != nil || spot.Available || !strings.Contains(strings.ToLower(spot.Reason), "on-demand") {
		t.Fatalf("expected spot unavailable: %+v", spot)
	}

	handle, err := adapter.Launch(ctx, GPUAdapterLaunchRequest{
		Chip:         "h100-sxm",
		Count:        2,
		Pricing:      PricingOnDemand,
		SSHPublicKey: pubKey,
		Target:       avail.Target,
	}, actx)
	if err != nil || handle.ProviderID != "pod-rp-1" || handle.SSH == nil || handle.SSH.Port != 41022 {
		t.Fatalf("unexpected launch handle: %+v, err=%v", handle, err)
	}
	for _, r := range reqs {
		if strings.Contains(r.path, "/ssh-keys") {
			t.Fatalf("unexpected account ssh-keys mutation")
		}
		if r.method == http.MethodPost && r.path == "/v2/pods" {
			env := r.body["env"].(map[string]any)
			if env["PUBLIC_KEY"] != pubKey || r.body["cloud"] != "COMMUNITY" || r.body["startSsh"] != true {
				t.Fatalf("unexpected create pod body: %+v", r.body)
			}
		}
	}

	fetched, err := adapter.Get(ctx, "pod-rp-1", actx)
	if err != nil || fetched.SSH == nil || fetched.SSH.Command != "ssh -p 41022 root@203.0.113.10" {
		t.Fatalf("unexpected fetched pod: %+v, err=%v", fetched, err)
	}
	stoppedPod, err := adapter.Get(ctx, "pod-rp-stopped", actx)
	if err != nil || stoppedPod.SSH != nil {
		t.Fatalf("expected nil SSH on stopped pod, got %+v", stoppedPod.SSH)
	}

	list, err := adapter.List(ctx, actx)
	if err != nil || len(list) != 2 || !slices.Equal([]string{list[0].ProviderID, list[1].ProviderID}, []string{"pod-rp-1", "pod-rp-2"}) {
		t.Fatalf("unexpected list: %+v, err=%v", list, err)
	}

	if err := handle.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	_, err = adapter.Get(ctx, "missing-pod", actx)
	if err == nil || strings.Contains(err.Error(), apiKey) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted error, got %v", err)
	}
}

func TestLambdaAdapterLifecycle(t *testing.T) {
	ctx := context.Background()
	apiKey := makeSentinel(t, "lambda")
	jupyterSecret := makeSentinel(t, "jupyter")
	pubKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestLambdaKey dev@box"
	var mu sync.Mutex
	var reqs []recordedReq

	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Origin") != "https://cloud.lambda.com" {
			t.Errorf("unexpected origin %q", r.Header.Get("X-Test-Origin"))
		}
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			t.Errorf("missing bearer auth")
		}
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		mu.Lock()
		reqs = append(reqs, recordedReq{method: r.Method, path: r.URL.RequestURI(), body: body})
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/instance-types":
			writeJSONResp(t, w, 200, map[string]any{
				"data": map[string]any{
					"gpu_8x_h100_sxm5": map[string]any{
						"instance_type": map[string]any{
							"name":                 "gpu_8x_h100_sxm5",
							"description":          "8x H100 (80 GB SXM5)",
							"gpu_description":      "H100 (80 GB SXM5)",
							"price_cents_per_hour": 2392,
							"specs":                map[string]any{"vcpus": 208, "memory_gib": 1800, "storage_gib": 22000, "gpus": 8},
						},
						"regions_with_capacity_available": []map[string]any{{"name": "us-east-1"}},
					},
					"gpu_1x_a10": map[string]any{
						"instance_type": map[string]any{
							"name":                 "gpu_1x_a10",
							"description":          "1x A10 (24 GB PCIe)",
							"gpu_description":      "A10 (24 GB PCIe)",
							"price_cents_per_hour": 75,
							"specs":                map[string]any{"vcpus": 30, "memory_gib": 200, "storage_gib": 1400, "gpus": 1},
						},
						"regions_with_capacity_available": []any{},
					},
				},
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/ssh-keys":
			writeJSONResp(t, w, 200, map[string]any{"data": []any{}})
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/ssh-keys":
			writeJSONResp(t, w, 200, map[string]any{"data": map[string]any{"id": "key-1", "name": body["name"], "public_key": body["public_key"]}})
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/instance-operations/launch":
			writeJSONResp(t, w, 200, map[string]any{"data": map[string]any{"instance_ids": []string{"inst-lam-1"}}})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/instances/inst-lam-1":
			writeJSONResp(t, w, 200, map[string]any{
				"data": map[string]any{
					"id":     "inst-lam-1",
					"status": "active",
					"ip":     "198.51.100.42",
					"region": map[string]any{"name": "us-east-1"},
					"instance_type": map[string]any{
						"name":                 "gpu_8x_h100_sxm5",
						"gpu_description":      "H100 (80 GB SXM5)",
						"price_cents_per_hour": 2392,
						"specs":                map[string]any{"gpus": 8},
					},
					"image":         map[string]any{"id": "img-1", "family": "lambda-stack-24-04"},
					"jupyter_token": jupyterSecret,
					"jupyter_url":   "https://jupyter.example/?token=" + jupyterSecret,
				},
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/instances":
			if r.URL.Query().Get("page_token") == "" {
				writeJSONResp(t, w, 200, map[string]any{
					"data":       []map[string]any{{"id": "inst-lam-1", "status": "active", "ip": "198.51.100.42"}},
					"page_token": "next-page",
				})
				return
			}
			writeJSONResp(t, w, 200, map[string]any{
				"data":       []map[string]any{{"id": "inst-lam-2", "status": "booting"}},
				"page_token": nil,
			})
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/instance-operations/terminate":
			writeJSONResp(t, w, 200, map[string]any{"data": map[string]any{"terminated_instances": []map[string]any{{"id": "inst-lam-1"}}}})
			return
		}
		w.WriteHeader(403)
		_, _ = io.WriteString(w, "denied "+apiKey)
	})

	adapter := NewLambdaAdapter()
	actx := AdapterContext{
		Credentials: map[string]string{"LAMBDA_API_KEY": apiKey},
		HTTPClient:  client,
		Redact:      NewRedactor([]string{apiKey}),
	}

	wrongCount, err := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "h100-sxm", Count: 1, Pricing: PricingOnDemand}, actx)
	if err != nil || wrongCount.Available || !strings.Contains(wrongCount.Reason, "8x") {
		t.Fatalf("unexpected wrongCount: %+v", wrongCount)
	}
	emptyRegions, _ := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "a10", Count: 1, Pricing: PricingOnDemand}, actx)
	if emptyRegions.Available {
		t.Fatalf("expected a10 unavailable")
	}
	spot, _ := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "h100-sxm", Count: 8, Pricing: PricingSpot}, actx)
	if spot.Available {
		t.Fatalf("expected spot unavailable")
	}
	avail, err := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "h100-sxm", Count: 8, Pricing: PricingOnDemand}, actx)
	if err != nil || !avail.Available || *avail.USDPerHour != 23.92 || *avail.USDPerGPUHour != 2.99 || avail.Region != "us-east-1" {
		t.Fatalf("unexpected avail: %+v, err=%v", avail, err)
	}

	handle, err := adapter.Launch(ctx, GPUAdapterLaunchRequest{
		Chip:         "h100-sxm",
		Count:        8,
		Pricing:      PricingOnDemand,
		SSHPublicKey: pubKey,
		Image:        "lambda-stack-24-04",
		Target:       avail.Target,
	}, actx)
	if err != nil || handle.ProviderID != "inst-lam-1" || handle.SSH == nil || handle.SSH.Command != "ssh ubuntu@198.51.100.42" {
		t.Fatalf("unexpected handle: %+v, err=%v", handle, err)
	}
	rawHandle, _ := json.Marshal(struct {
		ProviderID string
		Status     string
		Chip       string
		Image      string
		SSH        *GPUSSHInfo
	}{handle.ProviderID, handle.Status, handle.Chip, handle.Image, handle.SSH})
	if strings.Contains(string(rawHandle), jupyterSecret) {
		t.Fatalf("jupyter secret leaked")
	}

	list, err := adapter.List(ctx, actx)
	if err != nil || !slices.Equal([]string{list[0].ProviderID, list[1].ProviderID}, []string{"inst-lam-1", "inst-lam-2"}) {
		t.Fatalf("unexpected list: %+v, err=%v", list, err)
	}
	if err := handle.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	foundTerm := false
	for _, r := range reqs {
		if r.path == "/api/v1/instance-operations/terminate" {
			foundTerm = true
		}
	}
	if !foundTerm {
		t.Fatalf("expected terminate request")
	}

	_, err = adapter.Get(ctx, "bad-id", actx)
	if err == nil || strings.Contains(err.Error(), apiKey) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted error, got %v", err)
	}
}

func TestVastAdapterLifecycle(t *testing.T) {
	ctx := context.Background()
	apiKey := makeSentinel(t, "vast")
	pubKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestVastKey me@laptop"
	var mu sync.Mutex
	var reqs []recordedReq

	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Test-Origin") != "https://console.vast.ai" {
			t.Errorf("unexpected origin %q", r.Header.Get("X-Test-Origin"))
		}
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			t.Errorf("missing bearer auth")
		}
		var body map[string]any
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		mu.Lock()
		reqs = append(reqs, recordedReq{method: r.Method, path: r.URL.RequestURI(), body: body})
		mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v0/bundles":
			writeJSONResp(t, w, 200, map[string]any{
				"offers": []map[string]any{
					{"id": 202, "gpu_name": "H100 SXM", "num_gpus": 1, "dph_total": 2.15, "min_bid": 1.55, "rentable": true, "geolocation": "US-CA"},
					{"id": 101, "gpu_name": "H100_SXM", "num_gpus": 1, "dph_total": 1.85, "min_bid": 1.32, "rentable": true, "geolocation": "DE"},
				},
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v0/ssh":
			writeJSONResp(t, w, 200, []any{})
			return
		case r.Method == http.MethodPost && r.URL.Path == "/api/v0/ssh":
			writeJSONResp(t, w, 200, map[string]any{"success": true, "key": map[string]any{"id": 7}})
			return
		case r.Method == http.MethodPut && r.URL.Path == "/api/v0/asks/101":
			writeJSONResp(t, w, 200, map[string]any{"success": true, "new_contract": 9001})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v0/instances/9001":
			writeJSONResp(t, w, 200, map[string]any{
				"instances": map[string]any{
					"id":            9001,
					"actual_status": "running",
					"gpu_name":      "H100_SXM",
					"num_gpus":      1,
					"dph_total":     1.32,
					"is_bid":        true,
					"geolocation":   "DE",
					"image_uuid":    "pytorch/pytorch:latest",
					"ssh_host":      "ssh4.vast.ai",
					"ssh_port":      35124,
				},
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v0/instances/9002":
			writeJSONResp(t, w, 200, map[string]any{
				"instances": map[string]any{
					"id":            9002,
					"cur_state":     "running",
					"public_ipaddr": "192.0.2.55",
					"ports":         map[string]any{"22/tcp": []map[string]any{{"HostIp": "0.0.0.0", "HostPort": "22022"}}},
				},
			})
			return
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/instances":
			if r.URL.Query().Get("after_token") == "" {
				writeJSONResp(t, w, 200, map[string]any{
					"instances":  []map[string]any{{"id": 9001, "actual_status": "running", "gpu_name": "H100_SXM", "num_gpus": 1, "dph_total": 1.32}},
					"next_token": "tok-2",
				})
				return
			}
			writeJSONResp(t, w, 200, map[string]any{
				"instances":  []map[string]any{{"id": 9002, "cur_state": "running"}},
				"next_token": nil,
			})
			return
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v0/instances/9001":
			writeJSONResp(t, w, 200, map[string]any{"success": true})
			return
		}
		w.WriteHeader(401)
		_, _ = io.WriteString(w, "invalid "+apiKey)
	})

	adapter := NewVastAdapter()
	actx := AdapterContext{
		Credentials: map[string]string{"VAST_API_KEY": apiKey},
		HTTPClient:  client,
		Redact:      NewRedactor([]string{apiKey}),
	}

	onDemand, err := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "h100-sxm", Count: 1, Pricing: PricingOnDemand}, actx)
	if err != nil || !onDemand.Available || *onDemand.USDPerHour != 1.85 || reqs[0].body["type"] != "ondemand" {
		t.Fatalf("unexpected on-demand avail: %+v, err=%v", onDemand, err)
	}
	spot, err := adapter.CheckAvailability(ctx, GPUAvailabilityRequest{Chip: "h100-sxm", Count: 1, Pricing: PricingSpot}, actx)
	if err != nil || !spot.Available || *spot.USDPerHour != 1.32 || reqs[1].body["type"] != "bid" {
		t.Fatalf("unexpected spot avail: %+v, err=%v", spot, err)
	}

	handle, err := adapter.Launch(ctx, GPUAdapterLaunchRequest{
		Chip:         "h100-sxm",
		Count:        1,
		Pricing:      PricingSpot,
		SSHPublicKey: pubKey,
		Target:       spot.Target,
	}, actx)
	if err != nil || handle.ProviderID != "9001" || handle.Pricing != PricingSpot || handle.SSH.Command != "ssh -p 35124 root@ssh4.vast.ai" {
		t.Fatalf("unexpected handle: %+v, err=%v", handle, err)
	}

	sshIdx, askIdx := -1, -1
	for i, r := range reqs {
		if r.method == http.MethodPost && r.path == "/api/v0/ssh" {
			sshIdx = i
		}
		if r.method == http.MethodPut && r.path == "/api/v0/asks/101" {
			askIdx = i
		}
	}
	if sshIdx == -1 || askIdx <= sshIdx || reqs[askIdx].body["price"] != 1.32 {
		t.Fatalf("expected SSH POST before ask PUT with bid price, reqs=%+v", reqs)
	}

	direct, err := adapter.Get(ctx, "9002", actx)
	if err != nil || direct.SSH == nil || direct.SSH.Command != "ssh -p 22022 root@192.0.2.55" {
		t.Fatalf("unexpected direct SSH: %+v, err=%v", direct, err)
	}
	list, err := adapter.List(ctx, actx)
	if err != nil || !slices.Equal([]string{list[0].ProviderID, list[1].ProviderID}, []string{"9001", "9002"}) {
		t.Fatalf("unexpected list: %+v, err=%v", list, err)
	}
	if err := handle.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	_, err = adapter.Get(ctx, "9999", actx)
	if err == nil || strings.Contains(err.Error(), apiKey) || !strings.Contains(err.Error(), "[REDACTED]") {
		t.Fatalf("expected redacted error, got %v", err)
	}
}
