package cevvo

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSetAndRemoveProviderKeysMode0600(t *testing.T) {
	dir := t.TempDir()
	configDir := filepath.Join(dir, ".cevvo")
	configPath := filepath.Join(configDir, "config.json")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(configPath, []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	e2bVal := makeSentinel(t, "e2b-file")
	daytonaVal := makeSentinel(t, "daytona-file")

	if _, err := SetProviderKeys("e2b", map[string]string{"E2B_API_KEY": e2bVal}, configPath); err != nil {
		t.Fatalf("SetProviderKeys e2b: %v", err)
	}
	if _, err := SetProviderKeys("daytona", map[string]string{"DAYTONA_API_KEY": daytonaVal}, configPath); err != nil {
		t.Fatalf("SetProviderKeys daytona: %v", err)
	}

	fileInfo, err := os.Stat(configPath)
	if err != nil {
		t.Fatalf("Stat config: %v", err)
	}
	if mode := fileInfo.Mode().Perm(); mode != 0o600 {
		t.Fatalf("config mode = %o, want 0600", mode)
	}
	dirInfo, err := os.Stat(configDir)
	if err != nil {
		t.Fatalf("Stat dir: %v", err)
	}
	if mode := dirInfo.Mode().Perm(); mode != 0o700 {
		t.Fatalf("dir mode = %o, want 0700", mode)
	}

	removed, err := RemoveProviderKeys("e2b", configPath)
	if err != nil {
		t.Fatalf("RemoveProviderKeys: %v", err)
	}
	if !removed.Removed || !slices.Equal(removed.RemovedVariables, []string{"E2B_API_KEY"}) {
		t.Fatalf("unexpected remove result: %+v", removed)
	}
	fileInfo, _ = os.Stat(configPath)
	if mode := fileInfo.Mode().Perm(); mode != 0o600 {
		t.Fatalf("config mode after rm = %o, want 0600", mode)
	}

	loaded, err := LoadCredentials(LoadCredentialsOptions{Env: map[string]string{}, ConfigPath: configPath})
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if loaded.ByProvider["e2b"]["E2B_API_KEY"] != "" {
		t.Fatalf("expected e2b key removed")
	}
	if loaded.ByProvider["daytona"]["DAYTONA_API_KEY"] != daytonaVal {
		t.Fatalf("expected daytona key preserved")
	}
}

func TestLoadCredentialsPrecedenceAndMerge(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, ".cevvo", "config.json")
	fileE2B := makeSentinel(t, "e2b-file")
	envE2B := makeSentinel(t, "e2b-env")
	modalID := makeSentinel(t, "modal-id")
	modalSecret := makeSentinel(t, "modal-secret")

	if _, err := SetProviderKeys("e2b", map[string]string{"E2B_API_KEY": fileE2B}, configPath); err != nil {
		t.Fatalf("SetProviderKeys e2b: %v", err)
	}
	if _, err := SetProviderKeys("modal", map[string]string{
		"MODAL_TOKEN_ID":     modalID,
		"MODAL_TOKEN_SECRET": modalSecret,
	}, configPath); err != nil {
		t.Fatalf("SetProviderKeys modal: %v", err)
	}

	loaded, err := LoadCredentials(LoadCredentialsOptions{
		Env:        map[string]string{"E2B_API_KEY": envE2B, "MODAL_TOKEN_ID": modalID},
		ConfigPath: configPath,
	})
	if err != nil {
		t.Fatalf("LoadCredentials: %v", err)
	}
	if loaded.ByProvider["e2b"]["E2B_API_KEY"] != envE2B {
		t.Fatalf("expected env to beat config file")
	}
	findStatus := func(list []ProviderStatus, id ProviderName) ProviderStatus {
		for _, s := range list {
			if s.Provider == id {
				return s
			}
		}
		t.Fatalf("status %q not found", id)
		return ProviderStatus{}
	}
	if got := findStatus(loaded.Statuses, ProviderE2B).Source; got != SourceEnv {
		t.Fatalf("e2b source = %q, want env", got)
	}
	modalStatus := findStatus(loaded.Statuses, ProviderModal)
	if !modalStatus.Configured || modalStatus.Source != SourceEnvConfig || modalStatus.Supported {
		t.Fatalf("unexpected modal status: %+v", modalStatus)
	}

	partial, err := LoadCredentials(LoadCredentialsOptions{
		Env:        map[string]string{"MODAL_TOKEN_ID": modalID},
		ConfigPath: filepath.Join(dir, "missing.json"),
	})
	if err != nil {
		t.Fatalf("LoadCredentials partial: %v", err)
	}
	if findStatus(partial.Statuses, ProviderModal).Configured {
		t.Fatalf("expected partial modal config to report configured=false")
	}
}

func TestKeysNeverAppearInOutput(t *testing.T) {
	secret := makeSentinel(t, "never-leak")
	cv, err := New(Options{
		APIKey: secret,
		Keys: map[ProviderName]map[string]string{
			ProviderE2B: {"E2B_API_KEY": secret},
		},
		Env: map[string]string{
			"HOME":            t.TempDir(),
			"DAYTONA_API_KEY": secret,
			"RUNPOD_API_KEY":  secret,
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	provJSON, _ := json.Marshal(cv.Providers())
	cvJSON, _ := json.Marshal(cv)
	combined := strings.Join([]string{
		string(provJSON),
		string(cvJSON),
		fmt.Sprintf("%v", cv),
		fmt.Sprintf("%+v", cv),
		fmt.Sprintf("%#v", cv),
		fmt.Sprintf("%#v", cv.Prices),
		fmt.Sprintf("%#v", cv.Sandboxes),
		fmt.Sprintf("%#v", cv.GPUs),
	}, "\n")
	if strings.Contains(combined, secret) {
		t.Fatalf("secret leaked in serialized client output")
	}
}

func TestRedactSecretsRawAndURLEncoded(t *testing.T) {
	secret := makeSentinel(t, "tok") + "/a+b=c d"
	input := "raw=" + secret + " uri=" + encodeURIComponent(secret)
	out := RedactSecrets(input, []string{secret})
	if strings.Contains(out, secret) || strings.Contains(out, encodeURIComponent(secret)) {
		t.Fatalf("secret remained after redaction: %q", out)
	}
	if strings.Count(out, "[REDACTED]") != 2 {
		t.Fatalf("expected 2 redactions, got %q", out)
	}
}
