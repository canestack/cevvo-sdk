package cevvo

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// E2B sandbox adapter over HTTPS and envd ConnectRPC framing.
//
// Reference endpoints (matching src/adapters/e2b.ts):
// - Control plane: POST /v2/sandboxes, GET /v2/sandboxes, GET /sandboxes/{id}, DELETE /sandboxes/{id}
// - Data plane (port 49983): GET/POST /files?path=..., POST /process.Process/Start (application/connect+json)

const (
	e2bDefaultDomain   = "e2b.app"
	e2bDefaultTemplate = "base"
	e2bEnvdPort        = 49983
)

var e2bSharedProxyDomains = map[string]bool{
	"e2b.app": true,
	"e2b.dev": true,
	"e2b.pro": true,
}

type e2bSandboxResponse struct {
	SandboxID       string   `json:"sandboxID"`
	TemplateID      string   `json:"templateID"`
	Domain          *string  `json:"domain"`
	EnvdAccessToken string   `json:"envdAccessToken"`
	CPUCount        *float64 `json:"cpuCount"`
	MemoryMB        *float64 `json:"memoryMB"`
	State           string   `json:"state"`
	StartedAt       string   `json:"startedAt"`
}

type e2bConnectEvent struct {
	Event *struct {
		Data *struct {
			Stdout *string `json:"stdout"`
			Stderr *string `json:"stderr"`
		} `json:"data"`
		End *struct {
			ExitCode      *int   `json:"exitCode"`
			ExitCodeSnake *int   `json:"exit_code"`
			Exited        bool   `json:"exited"`
			Error         string `json:"error"`
		} `json:"end"`
	} `json:"event"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type e2bConnectFrame struct {
	flags   byte
	message e2bConnectEvent
}

func encodeConnectFrame(payload any) ([]byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 5+len(body))
	frame[0] = 0
	binary.BigEndian.PutUint32(frame[1:5], uint32(len(body)))
	copy(frame[5:], body)
	return frame, nil
}

func decodeConnectFrames(data []byte) ([]e2bConnectFrame, error) {
	var frames []e2bConnectFrame
	offset := 0
	for offset < len(data) {
		if offset+5 > len(data) {
			return nil, errors.New("E2B returned a truncated Connect stream header.")
		}
		flags := data[offset]
		length := int(binary.BigEndian.Uint32(data[offset+1 : offset+5]))
		offset += 5
		if length < 0 || offset+length > len(data) {
			return nil, errors.New("E2B returned a truncated Connect stream frame.")
		}
		if (flags & 0x01) != 0 {
			return nil, errors.New("E2B returned a compressed Connect frame, which is not supported.")
		}
		chunk := bytes.TrimSpace(data[offset : offset+length])
		offset += length
		var msg e2bConnectEvent
		if len(chunk) > 0 {
			if err := json.Unmarshal(chunk, &msg); err != nil {
				return nil, errors.New("E2B returned invalid JSON in Connect stream frame.")
			}
		}
		frames = append(frames, e2bConnectFrame{flags: flags, message: msg})
	}
	return frames, nil
}

func e2bControlPlaneURL(credentials map[string]string) (domain, apiURL string) {
	domain = strings.TrimSpace(credentials["E2B_DOMAIN"])
	if domain == "" {
		domain = e2bDefaultDomain
	}
	return domain, "https://api." + domain
}

func e2bEnvdBaseURL(sandboxID, sandboxDomain string) string {
	if e2bSharedProxyDomains[sandboxDomain] {
		return "https://sandbox." + sandboxDomain
	}
	return fmt.Sprintf("https://%d-%s.%s", e2bEnvdPort, sandboxID, sandboxDomain)
}

type e2bFiles struct {
	dataURL    string
	setHeaders func(http.Header)
	httpClient *http.Client
	redact     func(string) string
}

func (f *e2bFiles) Read(ctx context.Context, remotePath string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.dataURL+"/files?path="+encodeURIComponent(remotePath), nil)
	if err != nil {
		return "", fmt.Errorf("E2B request failed: %s", SanitizeError(err, f.redact))
	}
	f.setHeaders(req.Header)
	resp, err := performRequest(f.httpClient, req, "E2B", f.redact)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("E2B request failed: %s", SanitizeError(err, f.redact))
	}
	return string(body), nil
}

func (f *e2bFiles) Write(ctx context.Context, remotePath string, content string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.dataURL+"/files?path="+encodeURIComponent(remotePath), strings.NewReader(content))
	if err != nil {
		return fmt.Errorf("E2B request failed: %s", SanitizeError(err, f.redact))
	}
	f.setHeaders(req.Header)
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := performRequest(f.httpClient, req, "E2B", f.redact)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func buildE2BHandle(info e2bSandboxResponse, defaultDomain, apiKey string, actx AdapterContext) *AdapterHandle {
	sandboxID := info.SandboxID
	sandboxDomain := defaultDomain
	if info.Domain != nil && strings.TrimSpace(*info.Domain) != "" {
		sandboxDomain = strings.TrimSpace(*info.Domain)
	}
	dataURL := e2bEnvdBaseURL(sandboxID, sandboxDomain)
	apiURL := "https://api." + defaultDomain
	envdToken := info.EnvdAccessToken
	redact := ExtendRedactor(resolveRedact(actx.Redact), []string{envdToken})
	httpClient := resolveHTTPClient(actx.HTTPClient)

	setEnvdHeaders := func(h http.Header) {
		h.Set("E2b-Sandbox-Id", sandboxID)
		h.Set("E2b-Sandbox-Port", strconv.Itoa(e2bEnvdPort))
		if envdToken != "" {
			h.Set("X-Access-Token", envdToken)
		}
	}

	status := info.State
	if status == "" {
		status = "running"
	}
	var memGiB *float64
	if info.MemoryMB != nil {
		memGiB = floatPtr(*info.MemoryMB / 1024)
	}

	return &AdapterHandle{
		ProviderID: sandboxID,
		Status:     status,
		VCPU:       cloneFloatPtr(info.CPUCount),
		MemoryGiB:  memGiB,
		Image:      info.TemplateID,
		CreatedAt:  info.StartedAt,
		Files: &e2bFiles{
			dataURL:    dataURL,
			setHeaders: setEnvdHeaders,
			httpClient: httpClient,
			redact:     redact,
		},
		Exec: func(ctx context.Context, command string, opts *ExecOptions) (ExecResult, error) {
			started := time.Now()
			proc := map[string]any{
				"cmd":  "/bin/bash",
				"args": []string{"-l", "-c", command},
			}
			if opts != nil {
				if opts.Cwd != "" {
					proc["cwd"] = opts.Cwd
				}
				if len(opts.Envs) > 0 {
					proc["envs"] = opts.Envs
				}
			}
			frame, err := encodeConnectFrame(map[string]any{
				"process": proc,
				"stdin":   false,
			})
			if err != nil {
				return ExecResult{}, fmt.Errorf("E2B request failed: %s", SanitizeError(err, redact))
			}

			req, err := http.NewRequestWithContext(ctx, http.MethodPost, dataURL+"/process.Process/Start", bytes.NewReader(frame))
			if err != nil {
				return ExecResult{}, fmt.Errorf("E2B request failed: %s", SanitizeError(err, redact))
			}
			setEnvdHeaders(req.Header)
			req.Header.Set("Content-Type", "application/connect+json")
			req.Header.Set("Connect-Protocol-Version", "1")
			req.Header.Set("Connect-Accept-Encoding", "identity")
			req.Header.Set("Keepalive-Ping-Interval", "50")
			if opts != nil && opts.TimeoutSeconds != nil {
				req.Header.Set("Connect-Timeout-Ms", strconv.FormatInt(int64(math.Round(*opts.TimeoutSeconds*1000)), 10))
			}

			resp, err := performRequest(httpClient, req, "E2B", redact)
			if err != nil {
				return ExecResult{}, err
			}
			defer resp.Body.Close()
			rawBytes, err := io.ReadAll(resp.Body)
			if err != nil {
				return ExecResult{}, fmt.Errorf("E2B request failed: %s", SanitizeError(err, redact))
			}
			frames, err := decodeConnectFrames(rawBytes)
			if err != nil {
				return ExecResult{}, err
			}

			var stdoutBuf, stderrBuf bytes.Buffer
			exitCode := 0
			for _, f := range frames {
				if (f.flags&0x02) != 0 && f.message.Error != nil {
					detail := f.message.Error.Message
					if detail == "" {
						detail = f.message.Error.Code
					}
					if detail == "" {
						detail = "stream error"
					}
					return ExecResult{}, fmt.Errorf("E2B command failed: %s", redact(detail))
				}
				if f.message.Event == nil {
					continue
				}
				if data := f.message.Event.Data; data != nil {
					if data.Stdout != nil {
						decoded, err := base64.StdEncoding.DecodeString(*data.Stdout)
						if err != nil {
							return ExecResult{}, fmt.Errorf("E2B command failed: %s", SanitizeError(err, redact))
						}
						stdoutBuf.Write(decoded)
					}
					if data.Stderr != nil {
						decoded, err := base64.StdEncoding.DecodeString(*data.Stderr)
						if err != nil {
							return ExecResult{}, fmt.Errorf("E2B command failed: %s", SanitizeError(err, redact))
						}
						stderrBuf.Write(decoded)
					}
				}
				if end := f.message.Event.End; end != nil {
					if end.Error != "" {
						return ExecResult{}, fmt.Errorf("E2B command failed: %s", redact(end.Error))
					}
					if end.ExitCode != nil {
						exitCode = *end.ExitCode
					} else if end.ExitCodeSnake != nil {
						exitCode = *end.ExitCodeSnake
					} else {
						exitCode = 0
					}
				}
			}

			return ExecResult{
				Stdout:     stdoutBuf.String(),
				Stderr:     stderrBuf.String(),
				ExitCode:   exitCode,
				DurationMs: time.Since(started).Milliseconds(),
			}, nil
		},
		Stop: func(ctx context.Context) error {
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, apiURL+"/sandboxes/"+encodeURIComponent(sandboxID), nil)
			if err != nil {
				return fmt.Errorf("E2B request failed: %s", SanitizeError(err, redact))
			}
			req.Header.Set("X-API-Key", apiKey)
			resp, err := performRequest(httpClient, req, "E2B", redact)
			if err != nil {
				return err
			}
			_ = resp.Body.Close()
			return nil
		},
	}
}

// E2BAdapter connects SandboxRouter to E2B.
type E2BAdapter struct{}

// NewE2BAdapter returns a SandboxAdapter backed by E2B's REST and envd APIs.
func NewE2BAdapter() *E2BAdapter { return &E2BAdapter{} }

// ID returns "e2b".
func (*E2BAdapter) ID() string { return string(ProviderE2B) }

// PriceSlug returns "e2b".
func (*E2BAdapter) PriceSlug() string { return "e2b" }

// ResolveSize rounds vCPU up to whole cores and memory up to 128 MB increments.
func (*E2BAdapter) ResolveSize(vcpu, memoryGiB float64) (ResolvedSize, error) {
	billedVCPU := math.Max(1, math.Ceil(vcpu))
	memoryMB := math.Max(128, math.Ceil((memoryGiB*1024)/128)*128)
	return ResolvedSize{VCPU: billedVCPU, MemoryGiB: memoryMB / 1024}, nil
}

// Create provisions a new E2B sandbox.
func (*E2BAdapter) Create(ctx context.Context, req AdapterCreateRequest, actx AdapterContext) (*AdapterHandle, error) {
	apiKey, err := requireCredential(actx.Credentials, "E2B_API_KEY", "E2B")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	domain, apiURL := e2bControlPlaneURL(actx.Credentials)
	template := strings.TrimSpace(req.Image)
	if template == "" {
		template = e2bDefaultTemplate
	}
	payload := map[string]any{
		"templateID": template,
		"cpuCount":   req.VCPU,
		"memoryMB":   int64(math.Round(req.MemoryGiB * 1024)),
	}
	if req.TimeoutMinutes != nil {
		timeoutSec := math.Max(1, math.Round(*req.TimeoutMinutes*60))
		payload["timeout"] = int64(timeoutSec)
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("E2B request failed: %s", SanitizeError(err, redact))
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, apiURL+"/v2/sandboxes", bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("E2B request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("X-API-Key", apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "E2B", redact)
	if err != nil {
		return nil, err
	}
	var data e2bSandboxResponse
	if err := decodeJSONResponse(resp, "E2B", redact, &data); err != nil {
		return nil, err
	}
	return buildE2BHandle(data, domain, apiKey, actx), nil
}

// Get fetches an existing E2B sandbox by provider ID.
func (*E2BAdapter) Get(ctx context.Context, providerID string, actx AdapterContext) (*AdapterHandle, error) {
	apiKey, err := requireCredential(actx.Credentials, "E2B_API_KEY", "E2B")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	domain, apiURL := e2bControlPlaneURL(actx.Credentials)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/sandboxes/"+encodeURIComponent(providerID), nil)
	if err != nil {
		return nil, fmt.Errorf("E2B request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("X-API-Key", apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "E2B", redact)
	if err != nil {
		return nil, err
	}
	var data e2bSandboxResponse
	if err := decodeJSONResponse(resp, "E2B", redact, &data); err != nil {
		return nil, err
	}
	return buildE2BHandle(data, domain, apiKey, actx), nil
}

// List returns running E2B sandboxes.
func (*E2BAdapter) List(ctx context.Context, actx AdapterContext) ([]AdapterSandboxItem, error) {
	apiKey, err := requireCredential(actx.Credentials, "E2B_API_KEY", "E2B")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	_, apiURL := e2bControlPlaneURL(actx.Credentials)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, apiURL+"/v2/sandboxes", nil)
	if err != nil {
		return nil, fmt.Errorf("E2B request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("X-API-Key", apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "E2B", redact)
	if err != nil {
		return nil, err
	}
	var items []e2bSandboxResponse
	if err := decodeJSONResponse(resp, "E2B", redact, &items); err != nil {
		return nil, err
	}
	out := make([]AdapterSandboxItem, 0, len(items))
	for _, item := range items {
		status := item.State
		if status == "" {
			status = "running"
		}
		var memGiB *float64
		if item.MemoryMB != nil {
			memGiB = floatPtr(*item.MemoryMB / 1024)
		}
		out = append(out, AdapterSandboxItem{
			ProviderID: item.SandboxID,
			Status:     status,
			VCPU:       cloneFloatPtr(item.CPUCount),
			MemoryGiB:  memGiB,
			Image:      item.TemplateID,
			CreatedAt:  item.StartedAt,
		})
	}
	return out, nil
}

// Stop deletes an E2B sandbox by provider ID.
func (*E2BAdapter) Stop(ctx context.Context, providerID string, actx AdapterContext) error {
	apiKey, err := requireCredential(actx.Credentials, "E2B_API_KEY", "E2B")
	if err != nil {
		return err
	}
	redact := resolveRedact(actx.Redact)
	_, apiURL := e2bControlPlaneURL(actx.Credentials)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, apiURL+"/sandboxes/"+encodeURIComponent(providerID), nil)
	if err != nil {
		return fmt.Errorf("E2B request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("X-API-Key", apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "E2B", redact)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}
