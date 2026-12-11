package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	cevvo "github.com/canestack/cevvo-sdk/go"
)

func cliSentinel(t *testing.T, label string) string {
	t.Helper()
	var buf [8]byte
	_, _ = rand.Read(buf[:])
	return "dummy-" + label + "-" + hex.EncodeToString(buf[:])
}

type cliRecorderTransport struct {
	handler http.HandlerFunc
}

func (tr cliRecorderTransport) RoundTrip(req *http.Request) (*http.Response, error) {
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

func cliConnectFrame(flags byte, payload any) []byte {
	body, _ := json.Marshal(payload)
	frame := make([]byte, 5+len(body))
	frame[0] = flags
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(body)))
	copy(frame[5:], body)
	return frame
}

type cliMock struct {
	client   *http.Client
	launches atomic.Int32
	failEcho atomic.Bool
}

func newCLIMock(t *testing.T) *cliMock {
	t.Helper()
	m := &cliMock{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("X-Test-Origin")
		w.Header().Set("Content-Type", "application/json")

		switch origin {
		case "https://api.cevvo.ai":
			switch r.URL.Path {
			case "/v1/prices":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"checked": "2026-12-10",
					"count":   4,
					"sandboxes": []map[string]any{
						{"slug": "e2b", "name": "E2B", "category": "agent-sandbox", "pricing_model": "usage", "ref_2cpu_4gib_hour_usd": 0.1656, "cpu_usd_per_vcpu_hour": 0.0504, "ram_usd_per_gib_hour": 0.0162},
						{"slug": "daytona", "name": "Daytona", "category": "agent-sandbox", "pricing_model": "usage", "ref_2cpu_4gib_hour_usd": 0.15, "cpu_usd_per_vcpu_hour": 0.045, "ram_usd_per_gib_hour": 0.015},
						{"slug": "modal-sandboxes", "name": "Modal", "category": "agent-sandbox", "pricing_model": "usage", "ref_2cpu_4gib_hour_usd": 0.238, "cpu_usd_per_vcpu_hour": 0.071, "ram_usd_per_gib_hour": 0.024},
						{"slug": "cloud-browser", "name": "Cloud Browser", "category": "browser", "pricing_model": "per-session", "ref_2cpu_4gib_hour_usd": 0.12, "session_usd_per_hour": 0.12},
					},
				})
				return
			case "/v1/gpus":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"count": 1,
					"chips": []map[string]any{{"slug": "rtx-4090", "name": "RTX 4090", "memory": "24 GB", "clouds": 3, "on_demand_low_usd": 0.07, "on_demand_low_cloud": "Vast.ai"}},
				})
				return
			case "/v1/gpus/h100-sxm":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"slug":   "h100-sxm",
					"offers": []map[string]any{{"cloud": "RunPod", "on_demand_usd": 1.99, "sold_as": []int{1}}},
				})
				return
			case "/v1/models":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"count": 2,
					"models": []map[string]any{
						{"slug": "deepseek-v4-1", "maker": "DeepSeek", "hosts": 10, "input_low_usd": 0.02, "output_at_low_usd": 0.2, "low_host": "HostA"},
						{"slug": "glm-5-3", "maker": "Z.ai", "hosts": 8, "input_low_usd": 0.07, "output_at_low_usd": 1.4, "low_host": "HostB"},
					},
				})
				return
			}
		case "https://api.e2b.app":
			key := r.Header.Get("X-API-Key")
			if m.failEcho.Load() {
				w.WriteHeader(500)
				_, _ = io.WriteString(w, "upstream failure for "+key+"\nsecond line")
				return
			}
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes":
				w.WriteHeader(201)
				_ = json.NewEncoder(w).Encode(map[string]any{"sandboxID": "sbx-cli-1", "domain": "e2b.app", "cpuCount": 2, "memoryMB": 4096})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sbx-cli-1":
				_ = json.NewEncoder(w).Encode(map[string]any{"sandboxID": "sbx-cli-1", "domain": "e2b.app", "state": "running"})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes":
				_ = json.NewEncoder(w).Encode([]map[string]any{{"sandboxID": "sbx-cli-1", "state": "running", "cpuCount": 2, "memoryMB": 4096}})
				return
			case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx-cli-1":
				w.WriteHeader(204)
				return
			}
		case "https://sandbox.e2b.app":
			if r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start" {
				w.Header().Set("Content-Type", "application/connect+json")
				_, _ = w.Write(cliConnectFrame(0, map[string]any{
					"event": map[string]any{"data": map[string]any{"stdout": base64.StdEncoding.EncodeToString([]byte("hi from cli\n"))}},
				}))
				_, _ = w.Write(cliConnectFrame(0, map[string]any{
					"event": map[string]any{"end": map[string]any{"exitCode": 0}},
				}))
				return
			}
		case "https://api.runpod.io":
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if m.failEcho.Load() {
				w.WriteHeader(500)
				_, _ = io.WriteString(w, "runpod error for "+token)
				return
			}
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v2/catalog/gpus":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"gpus": []map[string]any{{
						"id":           "NVIDIA H100 80GB HBM3",
						"name":         "H100 SXM",
						"memory":       80,
						"secure":       true,
						"community":    true,
						"price":        map[string]any{"secure": 2.69, "community": 1.99},
						"maxCount":     map[string]any{"secure": 8, "community": 4},
						"availability": "HIGH",
					}},
				})
				return
			case r.Method == http.MethodPost && r.URL.Path == "/v2/pods":
				m.launches.Add(1)
				w.WriteHeader(201)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":     "pod-cli-1",
					"status": "RUNNING",
					"gpu":    map[string]any{"id": "NVIDIA H100 80GB HBM3", "count": 1},
					"cost":   1.99,
					"ssh":    map[string]any{"direct": map[string]any{"host": "203.0.113.20", "port": 40022, "username": "root"}},
				})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/v2/pods":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"pods": []map[string]any{{
						"id":     "pod-cli-1",
						"status": "RUNNING",
						"gpu":    map[string]any{"id": "NVIDIA H100 80GB HBM3", "count": 1},
						"cost":   1.99,
						"ssh":    map[string]any{"direct": map[string]any{"host": "203.0.113.20", "port": 40022, "username": "root"}},
					}},
				})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/v2/pods/pod-cli-1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"id":     "pod-cli-1",
					"status": "RUNNING",
					"gpu":    map[string]any{"id": "NVIDIA H100 80GB HBM3", "count": 1},
					"cost":   1.99,
					"ssh":    map[string]any{"direct": map[string]any{"host": "203.0.113.20", "port": 40022, "username": "root"}},
				})
				return
			case r.Method == http.MethodDelete && r.URL.Path == "/v2/pods/pod-cli-1":
				w.WriteHeader(204)
				return
			}
		}
		w.WriteHeader(404)
	})
	m.client = &http.Client{Transport: cliRecorderTransport{handler: handler}}
	return m
}

func execCLI(mock *cliMock, home string, extraEnv map[string]string, input string, args ...string) (int, string, string) {
	env := map[string]string{"HOME": home}
	maps.Copy(env, extraEnv)
	var stdout, stderr bytes.Buffer
	rt := cliRuntime{
		stdin:  strings.NewReader(input),
		stdout: &stdout,
		stderr: &stderr,
		env:    env,
		newClient: func(e map[string]string) (*cevvo.Client, error) {
			return cevvo.New(cevvo.Options{Env: e, HTTPClient: mock.client})
		},
	}
	code := run(context.Background(), args, rt)
	return code, stdout.String(), stderr.String()
}

func TestCLIPricesProvidersKeysAndSandboxJSON(t *testing.T) {
	home := t.TempDir()
	secret := cliSentinel(t, "cli-e2b")
	mock := newCLIMock(t)

	code, stdout, stderr := execCLI(mock, home, nil, "", "providers")
	if code != 0 {
		t.Fatalf("providers failed: %s", stderr)
	}
	if !strings.Contains(stdout, "e2b") || !strings.Contains(stdout, "not supported in the Go CLI") {
		t.Fatalf("unexpected providers table:\n%s", stdout)
	}

	code, stdout, stderr = execCLI(mock, home, nil, "", "prices", "sandboxes", "--kind", "agent-sandbox", "--limit", "2", "--json")
	if code != 0 {
		t.Fatalf("prices sandboxes failed: %s", stderr)
	}
	var sbList []map[string]any
	if err := json.Unmarshal([]byte(stdout), &sbList); err != nil || len(sbList) != 2 {
		t.Fatalf("unexpected sandboxes json: %s (err=%v)", stdout, err)
	}

	code, stdout, _ = execCLI(mock, home, nil, "", "prices", "sandboxes", "--limit", "3", "--json")
	if code != 0 {
		t.Fatalf("prices sandboxes limit 3 failed")
	}
	_ = json.Unmarshal([]byte(stdout), &sbList)
	gotSlugs := []string{sbList[0]["slug"].(string), sbList[1]["slug"].(string), sbList[2]["slug"].(string)}
	if !slices.Equal(gotSlugs, []string{"cloud-browser", "daytona", "e2b"}) {
		t.Fatalf("unexpected top 3 slugs: %v", gotSlugs)
	}

	code, stdout, _ = execCLI(mock, home, nil, "", "prices", "gpus", "--json")
	var gpuList []map[string]any
	if code != 0 || json.Unmarshal([]byte(stdout), &gpuList) != nil || gpuList[0]["slug"] != "rtx-4090" {
		t.Fatalf("unexpected gpus json: %s", stdout)
	}

	code, stdout, _ = execCLI(mock, home, nil, "", "prices", "models", "--maker", "DeepSeek", "--json")
	var modelList []map[string]any
	if code != 0 || json.Unmarshal([]byte(stdout), &modelList) != nil || len(modelList) != 1 {
		t.Fatalf("unexpected models json: %s", stdout)
	}

	code, stdout, stderr = execCLI(mock, home, nil, secret+"\n", "keys", "set", "e2b", "--json")
	if code != 0 || strings.Contains(stdout, secret) || strings.Contains(stderr, secret) {
		t.Fatalf("keys set failed or leaked: code=%d stderr=%s", code, stderr)
	}
	info, err := os.Stat(filepath.Join(home, ".cevvo", "config.json"))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 config.json, err=%v", err)
	}

	code, stdout, _ = execCLI(mock, home, nil, "", "providers", "--json")
	if code != 0 || strings.Contains(stdout, secret) {
		t.Fatalf("providers --json failed or leaked")
	}

	code, stdout, stderr = execCLI(mock, home, nil, "", "sandbox", "create", "--cpu", "2", "--mem", "4", "--json")
	if code != 0 || strings.Contains(stdout, secret) {
		t.Fatalf("sandbox create failed: %s", stderr)
	}
	var created map[string]any
	_ = json.Unmarshal([]byte(stdout), &created)
	if created["id"] != "e2b:sbx-cli-1" {
		t.Fatalf("unexpected created json: %s", stdout)
	}

	code, stdout, stderr = execCLI(mock, home, nil, "", "sandbox", "exec", "e2b:sbx-cli-1", "--json", "--", "echo", "hi", "--json")
	if code != 0 {
		t.Fatalf("sandbox exec failed: %s", stderr)
	}
	var execOut cevvo.ExecResult
	_ = json.Unmarshal([]byte(stdout), &execOut)
	if execOut.Stdout != "hi from cli\n" || execOut.ExitCode != 0 {
		t.Fatalf("unexpected exec json: %+v", execOut)
	}

	code, stdout, _ = execCLI(mock, home, nil, "", "sandbox", "ls", "--json")
	if code != 0 || !strings.Contains(stdout, "e2b:sbx-cli-1") {
		t.Fatalf("unexpected sandbox ls: %s", stdout)
	}

	code, stdout, _ = execCLI(mock, home, nil, "", "sandbox", "stop", "e2b:sbx-cli-1", "--json")
	if code != 0 || !strings.Contains(stdout, `"stopped": true`) {
		t.Fatalf("unexpected sandbox stop: %s", stdout)
	}

	mock.failEcho.Store(true)
	code, stdout, stderr = execCLI(mock, home, nil, "", "sandbox", "create")
	mock.failEcho.Store(false)
	if code == 0 || strings.Contains(stderr, secret) || strings.Contains(stdout, secret) || len(strings.Split(strings.TrimSpace(stderr), "\n")) != 1 {
		t.Fatalf("expected single redacted line on failure, code=%d stderr=%q", code, stderr)
	}

	code, stdout, _ = execCLI(mock, home, nil, "", "keys", "rm", "e2b", "--json")
	if code != 0 || !strings.Contains(stdout, `"removed": true`) {
		t.Fatalf("unexpected keys rm: %s", stdout)
	}
}

func TestCLIGPULaunchConfirmPromptDirectFallbackAndRedaction(t *testing.T) {
	home := t.TempDir()
	runpodKey := cliSentinel(t, "cli-runpod")
	cevvoKey := cliSentinel(t, "cli-cevvo")
	pubKeyPath := filepath.Join(home, "id_ed25519.pub")
	_ = os.WriteFile(pubKeyPath, []byte("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestCliKey test@host\n"), 0o600)
	mock := newCLIMock(t)

	// Without keys: single clear sentence on stderr.
	code, _, stderr := execCLI(mock, home, nil, "", "gpu", "launch", "--chip", "h100-sxm")
	if code == 0 || len(strings.Split(strings.TrimSpace(stderr), "\n")) != 1 || !strings.Contains(stderr, "CEVVO_API_KEY") {
		t.Fatalf("unexpected no-keys output: code=%d stderr=%q", code, stderr)
	}

	// Declining confirmation or pressing Enter never launches.
	for _, reply := range []string{"n\n", ""} {
		code, stdout, stderr := execCLI(mock, home, map[string]string{
			"CEVVO_API_KEY":  cevvoKey,
			"RUNPOD_API_KEY": runpodKey,
		}, reply, "gpu", "launch", "--chip", "h100-sxm")
		if code == 0 {
			t.Fatalf("expected non-zero exit when declined")
		}
		if !strings.Contains(stdout, "Chosen cloud: runpod") || !strings.Contains(stdout, "Launch for $1.99/hr? [y/N]") {
			t.Fatalf("missing confirm prompt in stdout: %q", stdout)
		}
		if mock.launches.Load() != 0 || strings.Contains(stdout, runpodKey) || strings.Contains(stderr, runpodKey) {
			t.Fatalf("unexpected launch or secret leak")
		}
	}

	// Confirming with "y" launches and prints SSH command.
	code, stdout, stderr := execCLI(mock, home, map[string]string{
		"CEVVO_API_KEY":  cevvoKey,
		"RUNPOD_API_KEY": runpodKey,
	}, "y\n", "gpu", "launch", "--chip", "h100-sxm")
	if code != 0 {
		t.Fatalf("accepted launch failed: %s", stderr)
	}
	if !strings.Contains(stdout, "Launched runpod:pod-cli-1") || !strings.Contains(stdout, "ssh -p 40022 root@203.0.113.20") {
		t.Fatalf("unexpected accepted stdout: %s", stdout)
	}
	if mock.launches.Load() != 1 {
		t.Fatalf("expected 1 launch, got %d", mock.launches.Load())
	}

	// --yes --json skips prompt and falls back cleanly without CEVVO_API_KEY.
	code, stdout, stderr = execCLI(mock, home, map[string]string{
		"RUNPOD_API_KEY": runpodKey,
	}, "", "gpu", "launch", "--chip", "h100-sxm", "--ssh-key", pubKeyPath, "--yes", "--json")
	if code != 0 {
		t.Fatalf("--yes launch failed: %s", stderr)
	}
	if !strings.Contains(stderr, "CEVVO_API_KEY is not set") || strings.Contains(stdout, "Launch for") || strings.Contains(stdout, runpodKey) {
		t.Fatalf("unexpected --yes output: stdout=%q stderr=%q", stdout, stderr)
	}
	var launched map[string]any
	if err := json.Unmarshal([]byte(stdout), &launched); err != nil || launched["id"] != "runpod:pod-cli-1" {
		t.Fatalf("invalid launch json: %s", stdout)
	}

	// ls, ssh, ssh --json, stop.
	env := map[string]string{"RUNPOD_API_KEY": runpodKey}
	code, stdout, _ = execCLI(mock, home, env, "", "gpu", "ls", "--json")
	if code != 0 || !strings.Contains(stdout, "runpod:pod-cli-1") {
		t.Fatalf("unexpected gpu ls: %s", stdout)
	}
	code, stdout, _ = execCLI(mock, home, env, "", "gpu", "ssh", "runpod:pod-cli-1")
	if code != 0 || strings.TrimSpace(stdout) != "ssh -p 40022 root@203.0.113.20" {
		t.Fatalf("unexpected gpu ssh: %q", stdout)
	}
	code, stdout, _ = execCLI(mock, home, env, "", "gpu", "ssh", "runpod:pod-cli-1", "--json")
	var sshPayload map[string]any
	if code != 0 || json.Unmarshal([]byte(stdout), &sshPayload) != nil || sshPayload["port"] != float64(40022) {
		t.Fatalf("unexpected gpu ssh json: %s", stdout)
	}
	code, stdout, _ = execCLI(mock, home, env, "", "gpu", "stop", "runpod:pod-cli-1", "--json")
	if code != 0 || !strings.Contains(stdout, `"stopped": true`) {
		t.Fatalf("unexpected gpu stop: %s", stdout)
	}

	// Upstream failure echoing secret exits non-zero with one redacted line.
	mock.failEcho.Store(true)
	code, stdout, stderr = execCLI(mock, home, env, "", "gpu", "launch", "--chip", "h100-sxm", "--yes")
	mock.failEcho.Store(false)
	if code == 0 || strings.Contains(stderr, runpodKey) || strings.Contains(stdout, runpodKey) || !strings.Contains(stderr, "[REDACTED]") {
		t.Fatalf("expected redacted gpu error, code=%d stderr=%q", code, stderr)
	}
}
