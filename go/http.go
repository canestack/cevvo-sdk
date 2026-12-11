package cevvo

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

const (
	maxErrorBodyLength = 240
	maxErrorReadBytes  = 1 << 20
)

func resolveHTTPClient(client *http.Client) *http.Client {
	if client != nil {
		return client
	}
	// http.DefaultTransport honors HTTP_PROXY, HTTPS_PROXY, and NO_PROXY via ProxyFromEnvironment.
	return &http.Client{}
}

func resolveRedact(redact func(string) string) func(string) string {
	if redact != nil {
		return redact
	}
	return func(s string) string { return s }
}

func compactAndTruncate(raw string, redact func(string) string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(raw), " ")
	scrubbed := redact(collapsed)
	runes := []rune(scrubbed)
	if len(runes) > maxRunes {
		return string(runes[:maxRunes])
	}
	return scrubbed
}

func performRequest(client *http.Client, req *http.Request, providerLabel string, redact func(string) string) (*http.Response, error) {
	redact = resolveRedact(redact)
	resp, err := resolveHTTPClient(client).Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s request failed: %s", providerLabel, SanitizeError(err, redact))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		rawBytes, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorReadBytes))
		_ = resp.Body.Close()
		compact := compactAndTruncate(string(rawBytes), redact, maxErrorBodyLength)
		if compact != "" {
			return nil, fmt.Errorf("%s returned HTTP %d: %s", providerLabel, resp.StatusCode, compact)
		}
		return nil, fmt.Errorf("%s returned HTTP %d.", providerLabel, resp.StatusCode)
	}
	return resp, nil
}

func decodeJSONResponse(resp *http.Response, providerLabel string, redact func(string) string, dst any) error {
	defer resp.Body.Close()
	redact = resolveRedact(redact)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s request failed: %s", providerLabel, SanitizeError(err, redact))
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return fmt.Errorf("%s returned invalid JSON: %s", providerLabel, SanitizeError(err, redact))
	}
	return nil
}

func requireCredential(credentials map[string]string, envName, providerLabel string) (string, error) {
	value := strings.TrimSpace(credentials[envName])
	if value == "" {
		return "", fmt.Errorf("%s requires %s.", providerLabel, envName)
	}
	return value, nil
}
