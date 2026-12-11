package cevvo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"path"
	"strings"
	"sync"
	"time"
)

// Daytona sandbox adapter over HTTPS.
//
// Reference endpoints (matching src/adapters/daytona.ts):
// - Management API (default https://app.daytona.io/api):
//   POST /sandbox, GET /sandbox, GET /sandbox/{id}, DELETE /sandbox/{id}, GET /sandbox/{id}/toolbox-proxy-url
// - Toolbox API ({toolboxProxyUrl}/{sandboxId}):
//   POST /process/execute, GET /files/download?path=..., POST /files/upload-v2?path=...

const daytonaDefaultAPIURL = "https://app.daytona.io/api"

type daytonaSandboxDTO struct {
	ID              string   `json:"id"`
	State           string   `json:"state"`
	CPU             *float64 `json:"cpu"`
	Memory          *float64 `json:"memory"`
	Snapshot        string   `json:"snapshot"`
	ToolboxProxyURL string   `json:"toolboxProxyUrl"`
	CreatedAt       string   `json:"createdAt"`
}

type daytonaListResponse struct {
	Items      []daytonaSandboxDTO `json:"items"`
	NextCursor *string             `json:"nextCursor"`
}

type daytonaExecuteResponse struct {
	ExitCode int    `json:"exitCode"`
	Result   string `json:"result"`
}

func daytonaResolveAPIURL(credentials map[string]string) string {
	raw := strings.TrimSpace(credentials["DAYTONA_API_URL"])
	if raw == "" {
		raw = daytonaDefaultAPIURL
	}
	return strings.TrimRight(raw, "/")
}

type daytonaFiles struct {
	getBase    func(ctx context.Context) (string, error)
	apiKey     string
	httpClient *http.Client
	redact     func(string) string
}

func (f *daytonaFiles) Read(ctx context.Context, remotePath string) (string, error) {
	base, err := f.getBase(ctx)
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/files/download?path="+encodeURIComponent(remotePath), nil)
	if err != nil {
		return "", fmt.Errorf("Daytona request failed: %s", SanitizeError(err, f.redact))
	}
	req.Header.Set("Authorization", "Bearer "+f.apiKey)
	resp, err := performRequest(f.httpClient, req, "Daytona", f.redact)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("Daytona request failed: %s", SanitizeError(err, f.redact))
	}
	return string(body), nil
}

func quoteMultipartParam(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\r", "", "\n", "")
	return replacer.Replace(s)
}

func (f *daytonaFiles) Write(ctx context.Context, remotePath string, content string) error {
	base, err := f.getBase(ctx)
	if err != nil {
		return err
	}
	fileName := path.Base(remotePath)
	if fileName == "" || fileName == "." || fileName == "/" {
		fileName = "file"
	}
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	header := make(textproto.MIMEHeader)
	header.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, quoteMultipartParam(fileName)))
	header.Set("Content-Type", "application/octet-stream")
	part, err := writer.CreatePart(header)
	if err != nil {
		return fmt.Errorf("Daytona request failed: %s", SanitizeError(err, f.redact))
	}
	if _, err := io.WriteString(part, content); err != nil {
		return fmt.Errorf("Daytona request failed: %s", SanitizeError(err, f.redact))
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("Daytona request failed: %s", SanitizeError(err, f.redact))
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/files/upload-v2?path="+encodeURIComponent(remotePath), &buf)
	if err != nil {
		return fmt.Errorf("Daytona request failed: %s", SanitizeError(err, f.redact))
	}
	req.Header.Set("Authorization", "Bearer "+f.apiKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	resp, err := performRequest(f.httpClient, req, "Daytona", f.redact)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func buildDaytonaHandle(dto daytonaSandboxDTO, apiURL, apiKey string, actx AdapterContext) *AdapterHandle {
	sandboxID := dto.ID
	redact := resolveRedact(actx.Redact)
	httpClient := resolveHTTPClient(actx.HTTPClient)

	var mu sync.Mutex
	cachedProxyURL := strings.TrimRight(strings.TrimSpace(dto.ToolboxProxyURL), "/")

	getToolboxBase := func(ctx context.Context) (string, error) {
		mu.Lock()
		proxyURL := cachedProxyURL
		mu.Unlock()
		if proxyURL == "" {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/sandbox/"+encodeURIComponent(sandboxID)+"/toolbox-proxy-url", nil)
			if err != nil {
				return "", fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
			}
			req.Header.Set("Authorization", "Bearer "+apiKey)
			resp, err := performRequest(httpClient, req, "Daytona", redact)
			if err != nil {
				return "", err
			}
			var data struct {
				URL string `json:"url"`
			}
			if err := decodeJSONResponse(resp, "Daytona", redact, &data); err != nil {
				return "", err
			}
			proxyURL = strings.TrimRight(strings.TrimSpace(data.URL), "/")
			if proxyURL == "" {
				return "", errors.New("Daytona did not return a toolbox proxy URL.")
			}
			mu.Lock()
			cachedProxyURL = proxyURL
			mu.Unlock()
		}
		return proxyURL + "/" + encodeURIComponent(sandboxID), nil
	}

	status := dto.State
	if status == "" {
		status = "started"
	}

	return &AdapterHandle{
		ProviderID: sandboxID,
		Status:     status,
		VCPU:       cloneFloatPtr(dto.CPU),
		MemoryGiB:  cloneFloatPtr(dto.Memory),
		Image:      dto.Snapshot,
		CreatedAt:  dto.CreatedAt,
		Files: &daytonaFiles{
			getBase:    getToolboxBase,
			apiKey:     apiKey,
			httpClient: httpClient,
			redact:     redact,
		},
		Exec: func(ctx context.Context, command string, opts *ExecOptions) (ExecResult, error) {
			started := time.Now()
			base, err := getToolboxBase(ctx)
			if err != nil {
				return ExecResult{}, err
			}
			body := map[string]any{"command": command}
			if opts != nil {
				if opts.Cwd != "" {
					body["cwd"] = opts.Cwd
				}
				if len(opts.Envs) > 0 {
					body["envs"] = opts.Envs
				}
				if opts.TimeoutSeconds != nil {
					body["timeout"] = *opts.TimeoutSeconds
				}
			}
			encoded, err := json.Marshal(body)
			if err != nil {
				return ExecResult{}, fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
			}
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/process/execute", bytes.NewReader(encoded))
			if err != nil {
				return ExecResult{}, fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
			}
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")
			resp, err := performRequest(httpClient, req, "Daytona", redact)
			if err != nil {
				return ExecResult{}, err
			}
			var data daytonaExecuteResponse
			if err := decodeJSONResponse(resp, "Daytona", redact, &data); err != nil {
				return ExecResult{}, err
			}
			return ExecResult{
				Stdout:     data.Result,
				Stderr:     "",
				ExitCode:   data.ExitCode,
				DurationMs: time.Since(started).Milliseconds(),
			}, nil
		},
		Stop: func(ctx context.Context) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, apiURL+"/sandbox/"+encodeURIComponent(sandboxID), nil)
			if err != nil {
				return fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
			}
			req.Header.Set("Authorization", "Bearer "+apiKey)
			resp, err := performRequest(httpClient, req, "Daytona", redact)
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			return nil
		},
	}
}

// DaytonaAdapter connects SandboxRouter to Daytona.
type DaytonaAdapter struct{}

// NewDaytonaAdapter returns a SandboxAdapter backed by Daytona's REST API.
func NewDaytonaAdapter() *DaytonaAdapter { return &DaytonaAdapter{} }

// ID returns "daytona".
func (*DaytonaAdapter) ID() string { return string(ProviderDaytona) }

// PriceSlug returns "daytona".
func (*DaytonaAdapter) PriceSlug() string { return "daytona" }

// ResolveSize rounds vCPU and memoryGiB up to whole integers (minimum 1).
func (*DaytonaAdapter) ResolveSize(vcpu, memoryGiB float64) (ResolvedSize, error) {
	return ResolvedSize{
		VCPU:      math.Max(1, math.Ceil(vcpu)),
		MemoryGiB: math.Max(1, math.Ceil(memoryGiB)),
	}, nil
}

// Create provisions a new Daytona sandbox.
func (*DaytonaAdapter) Create(ctx context.Context, req AdapterCreateRequest, actx AdapterContext) (*AdapterHandle, error) {
	apiKey, err := requireCredential(actx.Credentials, "DAYTONA_API_KEY", "Daytona")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	apiURL := daytonaResolveAPIURL(actx.Credentials)
	body := map[string]any{
		"cpu":    req.VCPU,
		"memory": req.MemoryGiB,
	}
	if req.TimeoutMinutes != nil {
		body["ttlMinutes"] = int64(math.Max(1, math.Ceil(*req.TimeoutMinutes)))
	}
	if image := strings.TrimSpace(req.Image); image != "" {
		if strings.ContainsAny(image, "\r\n") {
			return nil, errors.New("Sandbox image must not contain newline characters.")
		}
		body["buildInfo"] = map[string]string{
			"dockerfileContent": "FROM " + image + "\n",
		}
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/sandbox", bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := performRequest(actx.HTTPClient, httpReq, "Daytona", redact)
	if err != nil {
		return nil, err
	}
	var data daytonaSandboxDTO
	if err := decodeJSONResponse(resp, "Daytona", redact, &data); err != nil {
		return nil, err
	}
	return buildDaytonaHandle(data, apiURL, apiKey, actx), nil
}

// Get fetches an existing Daytona sandbox by provider ID.
func (*DaytonaAdapter) Get(ctx context.Context, providerID string, actx AdapterContext) (*AdapterHandle, error) {
	apiKey, err := requireCredential(actx.Credentials, "DAYTONA_API_KEY", "Daytona")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	apiURL := daytonaResolveAPIURL(actx.Credentials)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/sandbox/"+encodeURIComponent(providerID), nil)
	if err != nil {
		return nil, fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "Daytona", redact)
	if err != nil {
		return nil, err
	}
	var data daytonaSandboxDTO
	if err := decodeJSONResponse(resp, "Daytona", redact, &data); err != nil {
		return nil, err
	}
	return buildDaytonaHandle(data, apiURL, apiKey, actx), nil
}

// List returns Daytona sandboxes.
func (*DaytonaAdapter) List(ctx context.Context, actx AdapterContext) ([]AdapterSandboxItem, error) {
	apiKey, err := requireCredential(actx.Credentials, "DAYTONA_API_KEY", "Daytona")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	apiURL := daytonaResolveAPIURL(actx.Credentials)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/sandbox", nil)
	if err != nil {
		return nil, fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "Daytona", redact)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
	}
	trimmed := bytes.TrimSpace(raw)
	var items []daytonaSandboxDTO
	if len(trimmed) > 0 && trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &items); err != nil {
			return nil, fmt.Errorf("Daytona returned invalid JSON: %s", SanitizeError(err, redact))
		}
	} else {
		var envelope daytonaListResponse
		if err := json.Unmarshal(trimmed, &envelope); err != nil {
			return nil, fmt.Errorf("Daytona returned invalid JSON: %s", SanitizeError(err, redact))
		}
		items = envelope.Items
	}
	out := make([]AdapterSandboxItem, 0, len(items))
	for _, item := range items {
		status := item.State
		if status == "" {
			status = "unknown"
		}
		out = append(out, AdapterSandboxItem{
			ProviderID: item.ID,
			Status:     status,
			VCPU:       cloneFloatPtr(item.CPU),
			MemoryGiB:  cloneFloatPtr(item.Memory),
			Image:      item.Snapshot,
			CreatedAt:  item.CreatedAt,
		})
	}
	return out, nil
}

// Stop deletes a Daytona sandbox by provider ID.
func (*DaytonaAdapter) Stop(ctx context.Context, providerID string, actx AdapterContext) error {
	apiKey, err := requireCredential(actx.Credentials, "DAYTONA_API_KEY", "Daytona")
	if err != nil {
		return err
	}
	redact := resolveRedact(actx.Redact)
	apiURL := daytonaResolveAPIURL(actx.Credentials)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, apiURL+"/sandbox/"+encodeURIComponent(providerID), nil)
	if err != nil {
		return fmt.Errorf("Daytona request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "Daytona", redact)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}
