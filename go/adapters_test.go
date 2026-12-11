package cevvo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func TestE2BAdapterLifecycle(t *testing.T) {
	ctx := context.Background()
	apiKey := makeSentinel(t, "e2b")
	envdToken := makeSentinel(t, "envd")
	var mu sync.Mutex
	files := map[string]string{}
	deleted := false

	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("X-Test-Origin")
		switch origin {
		case "https://api.e2b.app":
			if got := r.Header.Get("X-API-Key"); got != apiKey {
				t.Errorf("unexpected X-API-Key")
			}
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v2/sandboxes":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["templateID"] != "python" || body["cpuCount"] != float64(2) || body["memoryMB"] != float64(4096) || body["timeout"] != float64(1800) {
					t.Errorf("unexpected create body: %+v", body)
				}
				writeJSONResp(t, w, 201, map[string]any{
					"sandboxID":       "sbx-123",
					"templateID":      "python",
					"domain":          "e2b.app",
					"envdAccessToken": envdToken,
					"cpuCount":        2,
					"memoryMB":        4096,
				})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/v2/sandboxes":
				writeJSONResp(t, w, 200, []map[string]any{{
					"sandboxID":  "sbx-123",
					"templateID": "python",
					"state":      "running",
					"cpuCount":   2,
					"memoryMB":   4096,
					"startedAt":  "2026-12-11T00:00:00Z",
				}})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/sandboxes/sbx-123":
				writeJSONResp(t, w, 200, map[string]any{
					"sandboxID":       "sbx-123",
					"templateID":      "python",
					"domain":          "e2b.app",
					"envdAccessToken": envdToken,
					"state":           "running",
					"cpuCount":        2,
					"memoryMB":        4096,
				})
				return
			case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx-123":
				mu.Lock()
				deleted = true
				mu.Unlock()
				w.WriteHeader(204)
				return
			}
		case "https://sandbox.e2b.app":
			if r.Header.Get("E2b-Sandbox-Id") != "sbx-123" || r.Header.Get("E2b-Sandbox-Port") != "49983" || r.Header.Get("X-Access-Token") != envdToken {
				t.Errorf("missing expected envd headers")
			}
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/process.Process/Start":
				if r.Header.Get("Content-Type") != "application/connect+json" || r.Header.Get("Connect-Protocol-Version") != "1" {
					t.Errorf("unexpected connect headers")
				}
				raw, _ := io.ReadAll(r.Body)
				flags, payload := decodeTestConnectFrame(t, raw)
				proc := payload["process"].(map[string]any)
				if flags != 0 || proc["cmd"] != "/bin/bash" {
					t.Errorf("unexpected process frame: flags=%d payload=%+v", flags, payload)
				}
				var out bytes.Buffer
				out.Write(encodeTestConnectFrame(t, 0, map[string]any{
					"event": map[string]any{"data": map[string]any{"stdout": base64.StdEncoding.EncodeToString([]byte("4\n"))}},
				}))
				out.Write(encodeTestConnectFrame(t, 0, map[string]any{
					"event": map[string]any{"data": map[string]any{"stderr": base64.StdEncoding.EncodeToString([]byte("warn\n"))}},
				}))
				out.Write(encodeTestConnectFrame(t, 0, map[string]any{
					"event": map[string]any{"end": map[string]any{"exitCode": 0, "exited": true}},
				}))
				out.Write(encodeTestConnectFrame(t, 2, map[string]any{}))
				w.Header().Set("Content-Type", "application/connect+json")
				w.WriteHeader(200)
				_, _ = w.Write(out.Bytes())
				return
			case r.Method == http.MethodPost && r.URL.Path == "/files":
				data, _ := io.ReadAll(r.Body)
				mu.Lock()
				files[r.URL.Query().Get("path")] = string(data)
				mu.Unlock()
				writeJSONResp(t, w, 200, []map[string]any{{"name": "a.txt", "type": "file"}})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/files":
				mu.Lock()
				content := files[r.URL.Query().Get("path")]
				mu.Unlock()
				w.WriteHeader(200)
				_, _ = io.WriteString(w, content)
				return
			}
		}
		t.Errorf("unexpected request: %s %s%s", r.Method, origin, r.URL.RequestURI())
		w.WriteHeader(404)
	})

	adapter := NewE2BAdapter()
	actx := AdapterContext{
		Credentials: map[string]string{"E2B_API_KEY": apiKey},
		HTTPClient:  client,
		Redact:      NewRedactor([]string{apiKey}),
	}
	handle, err := adapter.Create(ctx, AdapterCreateRequest{
		VCPU:           2,
		MemoryGiB:      4,
		TimeoutMinutes: floatPtr(30),
		Image:          "python",
	}, actx)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if handle.ProviderID != "sbx-123" {
		t.Fatalf("unexpected provider ID: %q", handle.ProviderID)
	}
	res, err := handle.Exec(ctx, "python -c 'print(4)'", nil)
	if err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if res.Stdout != "4\n" || res.Stderr != "warn\n" || res.ExitCode != 0 {
		t.Fatalf("unexpected exec result: %+v", res)
	}
	if err := handle.Files.Write(ctx, "/tmp/a.txt", "hello e2b"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	got, err := handle.Files.Read(ctx, "/tmp/a.txt")
	if err != nil || got != "hello e2b" {
		t.Fatalf("Read = %q, err=%v", got, err)
	}
	listed, err := adapter.List(ctx, actx)
	if err != nil || len(listed) != 1 || listed[0].ProviderID != "sbx-123" {
		t.Fatalf("List = %+v, err=%v", listed, err)
	}
	fetched, err := adapter.Get(ctx, "sbx-123", actx)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got, err := fetched.Files.Read(ctx, "/tmp/a.txt"); err != nil || got != "hello e2b" {
		t.Fatalf("fetched Read = %q, err=%v", got, err)
	}
	if err := handle.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !deleted {
		t.Fatalf("expected DELETE /sandboxes/sbx-123")
	}
}

func TestE2BAdapterRedactsKeyAndEnvdToken(t *testing.T) {
	ctx := context.Background()
	apiKey := makeSentinel(t, "e2b-key")
	envdToken := makeSentinel(t, "e2b-envd")
	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/sandboxes" {
			writeJSONResp(t, w, 201, map[string]any{"sandboxID": "sbx-1", "envdAccessToken": envdToken})
			return
		}
		w.WriteHeader(403)
		_, _ = io.WriteString(w, "failed for "+apiKey+" and "+envdToken)
	})
	actx := AdapterContext{
		Credentials: map[string]string{"E2B_API_KEY": apiKey},
		HTTPClient:  client,
		Redact:      NewRedactor([]string{apiKey}),
	}
	handle, err := NewE2BAdapter().Create(ctx, AdapterCreateRequest{VCPU: 1, MemoryGiB: 1}, actx)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	_, err = handle.Files.Read(ctx, "/etc/hosts")
	if err == nil {
		t.Fatalf("expected error")
	}
	if strings.Contains(err.Error(), apiKey) || strings.Contains(err.Error(), envdToken) {
		t.Fatalf("secret leaked in error: %q", err.Error())
	}
}

func TestDaytonaAdapterLifecycle(t *testing.T) {
	ctx := context.Background()
	apiKey := makeSentinel(t, "daytona")
	var mu sync.Mutex
	files := map[string]string{}
	proxyLookups := 0
	deleted := false

	client := newRoutedTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+apiKey {
			t.Errorf("missing bearer auth")
		}
		origin := r.Header.Get("X-Test-Origin")
		switch origin {
		case "https://custom.daytona.example":
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/sandbox":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				buildInfo := body["buildInfo"].(map[string]any)
				if body["cpu"] != float64(2) || body["memory"] != float64(4) || body["ttlMinutes"] != float64(30) || buildInfo["dockerfileContent"] != "FROM python:3.12-slim\n" {
					t.Errorf("unexpected create body: %+v", body)
				}
				writeJSONResp(t, w, 200, map[string]any{"id": "day-1", "state": "started", "cpu": 2, "memory": 4})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/api/sandbox/day-1/toolbox-proxy-url":
				mu.Lock()
				proxyLookups++
				mu.Unlock()
				writeJSONResp(t, w, 200, map[string]any{"url": "https://proxy.daytona.example/toolbox"})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/api/sandbox":
				writeJSONResp(t, w, 200, map[string]any{
					"items":      []map[string]any{{"id": "day-1", "state": "started", "cpu": 2, "memory": 4}},
					"nextCursor": nil,
				})
				return
			case r.Method == http.MethodGet && r.URL.Path == "/api/sandbox/day-1":
				writeJSONResp(t, w, 200, map[string]any{
					"id":              "day-1",
					"state":           "started",
					"cpu":             2,
					"memory":          4,
					"toolboxProxyUrl": "https://proxy.daytona.example/toolbox",
				})
				return
			case r.Method == http.MethodDelete && r.URL.Path == "/api/sandbox/day-1":
				mu.Lock()
				deleted = true
				mu.Unlock()
				w.WriteHeader(204)
				return
			}
		case "https://proxy.daytona.example":
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/toolbox/day-1/process/execute":
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body["command"] != "echo ok" {
					t.Errorf("unexpected command: %+v", body)
				}
				writeJSONResp(t, w, 200, map[string]any{"exitCode": 0, "result": "ok\n"})
				return
			case r.Method == http.MethodPost && r.URL.Path == "/toolbox/day-1/files/upload-v2":
				file, _, err := r.FormFile("file")
				if err != nil {
					t.Errorf("FormFile: %v", err)
					w.WriteHeader(400)
					return
				}
				defer file.Close()
				data, _ := io.ReadAll(file)
				mu.Lock()
				files[r.URL.Query().Get("path")] = string(data)
				mu.Unlock()
				w.WriteHeader(200)
				return
			case r.Method == http.MethodGet && r.URL.Path == "/toolbox/day-1/files/download":
				mu.Lock()
				content := files[r.URL.Query().Get("path")]
				mu.Unlock()
				w.WriteHeader(200)
				_, _ = io.WriteString(w, content)
				return
			}
		}
		t.Errorf("unexpected request: %s %s%s", r.Method, origin, r.URL.RequestURI())
		w.WriteHeader(404)
	})

	adapter := NewDaytonaAdapter()
	actx := AdapterContext{
		Credentials: map[string]string{
			"DAYTONA_API_KEY": apiKey,
			"DAYTONA_API_URL": "https://custom.daytona.example/api",
		},
		HTTPClient: client,
		Redact:     NewRedactor([]string{apiKey}),
	}
	handle, err := adapter.Create(ctx, AdapterCreateRequest{
		VCPU:           2,
		MemoryGiB:      4,
		TimeoutMinutes: floatPtr(30),
		Image:          "python:3.12-slim",
	}, actx)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	res, err := handle.Exec(ctx, "echo ok", nil)
	if err != nil || res.Stdout != "ok\n" || res.Stderr != "" || res.ExitCode != 0 {
		t.Fatalf("Exec = %+v, err=%v", res, err)
	}
	if err := handle.Files.Write(ctx, "/tmp/note.txt", "hello daytona"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, err := handle.Files.Read(ctx, "/tmp/note.txt"); err != nil || got != "hello daytona" {
		t.Fatalf("Read = %q, err=%v", got, err)
	}
	if proxyLookups != 1 {
		t.Fatalf("expected 1 cached proxy lookup, got %d", proxyLookups)
	}
	listed, err := adapter.List(ctx, actx)
	if err != nil || len(listed) != 1 || listed[0].ProviderID != "day-1" {
		t.Fatalf("List = %+v, err=%v", listed, err)
	}
	fetched, err := adapter.Get(ctx, "day-1", actx)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got, err := fetched.Files.Read(ctx, "/tmp/note.txt"); err != nil || got != "hello daytona" {
		t.Fatalf("fetched Read = %q, err=%v", got, err)
	}
	if err := handle.Stop(ctx); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !deleted {
		t.Fatalf("expected DELETE /api/sandbox/day-1")
	}
}

func TestDaytonaAdapterRejectsNewlineImage(t *testing.T) {
	_, err := NewDaytonaAdapter().Create(context.Background(), AdapterCreateRequest{
		VCPU:      1,
		MemoryGiB: 1,
		Image:     "python:3.12\nRUN evil",
	}, AdapterContext{
		Credentials: map[string]string{"DAYTONA_API_KEY": makeSentinel(t, "daytona")},
	})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "newline") {
		t.Fatalf("expected newline validation error, got %v", err)
	}
}
