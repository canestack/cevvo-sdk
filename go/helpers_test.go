package cevvo

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func makeSentinel(t *testing.T, label string) string {
	t.Helper()
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return "dummy-" + label + "-" + hex.EncodeToString(buf[:])
}

type recorderTransport struct {
	handler http.HandlerFunc
}

func (tr recorderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	if cloned.Body == nil {
		cloned.Body = http.NoBody
	}
	cloned.Header.Set("X-Test-Origin", req.URL.Scheme+"://"+req.URL.Host)
	cloned.RequestURI = req.URL.RequestURI()
	rec := httptest.NewRecorder()
	tr.handler(rec, cloned)
	resp := rec.Result()
	resp.Request = req
	return resp, nil
}

func newRoutedTestClient(t *testing.T, handler http.HandlerFunc) *http.Client {
	t.Helper()
	return &http.Client{Transport: recorderTransport{handler: handler}}
}

func writeJSONResp(t *testing.T, w http.ResponseWriter, status int, payload any) {
	t.Helper()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		t.Errorf("encode json: %v", err)
	}
}

func encodeTestConnectFrame(t *testing.T, flags byte, payload any) []byte {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal connect frame: %v", err)
	}
	frame := make([]byte, 5+len(body))
	frame[0] = flags
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(body)))
	copy(frame[5:], body)
	return frame
}

func decodeTestConnectFrame(t *testing.T, data []byte) (byte, map[string]any) {
	t.Helper()
	if len(data) < 5 {
		t.Fatalf("frame too short: %d", len(data))
	}
	flags := data[0]
	length := int(binary.BigEndian.Uint32(data[1:5]))
	var out map[string]any
	if err := json.Unmarshal(data[5:5+length], &out); err != nil {
		t.Fatalf("unmarshal connect frame: %v", err)
	}
	return flags, out
}

func samplePricesMap() map[string]any {
	return map[string]any{
		"checked":   "2026-12-10",
		"priced_on": "one sandbox, 2 vCPU and 4 GiB, running for one hour",
		"count":     4,
		"sandboxes": []map[string]any{
			{
				"slug":                      "e2b",
				"name":                      "E2B",
				"category":                  "agent-sandbox",
				"url":                       "https://e2b.dev",
				"pricing_url":               "https://e2b.dev/pricing",
				"tagline":                   "Hosted Linux sandboxes.",
				"status":                    "ga",
				"open_source":               "Apache-2.0",
				"self_host":                 false,
				"gpu":                       nil,
				"pricing_model":             "usage+subscription",
				"ref_2cpu_4gib_hour_usd":    0.1656,
				"cpu_usd_per_vcpu_hour":     0.0504,
				"ram_usd_per_gib_hour":      0.0162,
				"session_usd_per_hour":      nil,
				"per_call_usd":              nil,
				"storage_usd_per_gib_month": 0,
				"billing_increment":         "per second",
				"free_tier":                 "Hobby credit",
				"free_credit_usd":           100,
				"plans":                     []any{},
				"isolation":                 "full-vm",
				"cold_start":                nil,
				"max_session":               "1 hour",
				"persistence":               "Pause/resume saves filesystem and memory",
				"sdks":                      []string{"JavaScript/TypeScript", "Python"},
				"ref_working":               nil,
				"sources":                   []any{},
			},
			{
				"slug":                      "daytona",
				"name":                      "Daytona",
				"category":                  "agent-sandbox",
				"url":                       "https://www.daytona.io",
				"pricing_url":               "https://www.daytona.io/pricing",
				"tagline":                   "Per-second sandbox compute.",
				"status":                    "ga",
				"open_source":               nil,
				"self_host":                 false,
				"gpu":                       "Nvidia RTX 4090 $0.57/h (preemptible)",
				"pricing_model":             "usage",
				"ref_2cpu_4gib_hour_usd":    0.15,
				"cpu_usd_per_vcpu_hour":     0.045,
				"ram_usd_per_gib_hour":      0.015,
				"session_usd_per_hour":      nil,
				"per_call_usd":              nil,
				"storage_usd_per_gib_month": 0.0788,
				"billing_increment":         "per second",
				"free_tier":                 "$200 free compute",
				"free_credit_usd":           200,
				"plans":                     []any{},
				"isolation":                 "full-vm",
				"cold_start":                "under 90 ms",
				"max_session":               nil,
				"persistence":               "Stop and archive to object storage",
				"sdks":                      []string{"TypeScript", "Python"},
				"ref_working":               nil,
				"sources":                   []any{},
			},
			{
				"slug":                      "modal-sandboxes",
				"name":                      "Modal Sandboxes",
				"category":                  "agent-sandbox",
				"url":                       "https://modal.com",
				"pricing_url":               "https://modal.com/pricing",
				"tagline":                   "Serverless sandboxes.",
				"status":                    "ga",
				"open_source":               nil,
				"self_host":                 false,
				"gpu":                       "Nvidia T4 $0.54/h",
				"pricing_model":             "usage+subscription",
				"ref_2cpu_4gib_hour_usd":    0.238,
				"cpu_usd_per_vcpu_hour":     0.071,
				"ram_usd_per_gib_hour":      0.024,
				"session_usd_per_hour":      nil,
				"per_call_usd":              nil,
				"storage_usd_per_gib_month": 0.09,
				"billing_increment":         "per second",
				"free_tier":                 "Starter plan",
				"free_credit_usd":           30,
				"plans":                     []any{},
				"isolation":                 nil,
				"cold_start":                nil,
				"max_session":               "24 hours",
				"persistence":               "Volumes $0.09/GiB-month",
				"sdks":                      []string{},
				"ref_working":               nil,
				"sources":                   []any{},
			},
			{
				"slug":                      "cloud-browser",
				"name":                      "Cloud Browser",
				"category":                  "browser",
				"url":                       "https://example.com",
				"pricing_url":               "https://example.com/pricing",
				"tagline":                   "Browser sessions.",
				"status":                    "ga",
				"open_source":               nil,
				"self_host":                 false,
				"gpu":                       nil,
				"pricing_model":             "per-session",
				"ref_2cpu_4gib_hour_usd":    0.12,
				"cpu_usd_per_vcpu_hour":     nil,
				"ram_usd_per_gib_hour":      nil,
				"session_usd_per_hour":      0.12,
				"per_call_usd":              nil,
				"storage_usd_per_gib_month": nil,
				"billing_increment":         "per minute",
				"free_tier":                 nil,
				"free_credit_usd":           nil,
				"plans":                     []any{},
				"isolation":                 nil,
				"cold_start":                nil,
				"max_session":               nil,
				"persistence":               nil,
				"sdks":                      []string{},
				"ref_working":               nil,
				"sources":                   []any{},
			},
		},
	}
}

func sampleGPUsMap() map[string]any {
	return map[string]any{
		"checked": "2026-12-10",
		"unit":    "USD per GPU-hour",
		"count":   2,
		"chips": []map[string]any{
			{
				"slug":                 "rtx-4090",
				"name":                 "RTX 4090",
				"maker":                "NVIDIA",
				"memory":               "24 GB GDDR6X",
				"unit":                 "GPU",
				"clouds":               3,
				"on_demand_low_usd":    0.07,
				"on_demand_low_cloud":  "Vast.ai",
				"on_demand_high_usd":   0.89,
				"on_demand_high_cloud": "RunPod",
				"spot_low_usd":         0.16,
				"spot_low_cloud":       "Salad",
				"url":                  "https://cevvo.ai/gpus/rtx-4090/",
			},
			{
				"slug":                 "h100-sxm",
				"name":                 "H100 SXM",
				"maker":                "NVIDIA",
				"memory":               "80 GB HBM3",
				"unit":                 "GPU",
				"clouds":               5,
				"on_demand_low_usd":    1.99,
				"on_demand_low_cloud":  "RunPod",
				"on_demand_high_usd":   3.49,
				"on_demand_high_cloud": "Lambda",
				"spot_low_usd":         1.49,
				"spot_low_cloud":       "Vast.ai",
				"url":                  "https://cevvo.ai/gpus/h100-sxm/",
			},
		},
	}
}

func sampleModelsMap() map[string]any {
	return map[string]any{
		"fetched": "10 Dec 2026",
		"unit":    "USD per million tokens",
		"count":   2,
		"models": []map[string]any{
			{
				"slug":              "deepseek-v4-1-flash-1017",
				"id":                "deepseek/deepseek-v4.1-flash-1017",
				"name":              "DeepSeek V4.1 Flash 1017",
				"maker":             "DeepSeek",
				"context":           1048576,
				"open_weights":      1,
				"hosts":             60,
				"input_low_usd":     0.02,
				"output_at_low_usd": 0.2,
				"low_host":          "ExampleHost",
				"input_high_usd":    0.6,
				"high_host":         "OtherHost",
				"url":               "https://cevvo.ai/models/deepseek-v4-1-flash-1017/",
			},
			{
				"slug":              "glm-5-3",
				"id":                "z-ai/glm-5.3",
				"name":              "GLM 5.3",
				"maker":             "Z.ai",
				"context":           1048576,
				"open_weights":      1,
				"hosts":             50,
				"input_low_usd":     0.0697,
				"output_at_low_usd": 1.4,
				"low_host":          "ExampleHost",
				"input_high_usd":    2.1,
				"high_host":         "OtherHost",
				"url":               "https://cevvo.ai/models/glm-5-3/",
			},
		},
	}
}
