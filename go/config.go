package cevvo

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const modalUnsupportedNote = "not supported in the Go CLI"

var providerSpecs = []ProviderSpec{
	{
		ID:          ProviderE2B,
		Label:       "E2B",
		Kind:        KindSandbox,
		Phase:       1,
		Supported:   true,
		RequiredEnv: []string{"E2B_API_KEY"},
		OptionalEnv: []string{"E2B_DOMAIN"},
		SecretEnv:   []string{"E2B_API_KEY"},
	},
	{
		ID:          ProviderDaytona,
		Label:       "Daytona",
		Kind:        KindSandbox,
		Phase:       1,
		Supported:   true,
		RequiredEnv: []string{"DAYTONA_API_KEY"},
		OptionalEnv: []string{"DAYTONA_API_URL"},
		SecretEnv:   []string{"DAYTONA_API_KEY"},
	},
	{
		ID:          ProviderModal,
		Label:       "Modal",
		Kind:        KindSandbox,
		Phase:       1,
		Supported:   false,
		Note:        modalUnsupportedNote,
		RequiredEnv: []string{"MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET"},
		OptionalEnv: []string{},
		SecretEnv:   []string{"MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET"},
	},
	{
		ID:          ProviderRunPod,
		Label:       "RunPod",
		Kind:        KindGPU,
		Phase:       2,
		Supported:   true,
		RequiredEnv: []string{"RUNPOD_API_KEY"},
		OptionalEnv: []string{},
		SecretEnv:   []string{"RUNPOD_API_KEY"},
	},
	{
		ID:          ProviderLambda,
		Label:       "Lambda",
		Kind:        KindGPU,
		Phase:       2,
		Supported:   true,
		RequiredEnv: []string{"LAMBDA_API_KEY"},
		OptionalEnv: []string{},
		SecretEnv:   []string{"LAMBDA_API_KEY"},
	},
	{
		ID:          ProviderVast,
		Label:       "Vast.ai",
		Kind:        KindGPU,
		Phase:       2,
		Supported:   true,
		RequiredEnv: []string{"VAST_API_KEY"},
		OptionalEnv: []string{},
		SecretEnv:   []string{"VAST_API_KEY"},
	},
	{
		ID:          ProviderCevvo,
		Label:       "Cevvo",
		Kind:        KindPrices,
		Phase:       1,
		Supported:   true,
		RequiredEnv: []string{"CEVVO_API_KEY"},
		OptionalEnv: []string{},
		SecretEnv:   []string{"CEVVO_API_KEY"},
	},
}

func cloneProviderSpec(spec ProviderSpec) ProviderSpec {
	return ProviderSpec{
		ID:          spec.ID,
		Label:       spec.Label,
		Kind:        spec.Kind,
		Phase:       spec.Phase,
		Supported:   spec.Supported,
		Note:        spec.Note,
		RequiredEnv: slices.Clone(spec.RequiredEnv),
		OptionalEnv: slices.Clone(spec.OptionalEnv),
		SecretEnv:   slices.Clone(spec.SecretEnv),
	}
}

// Providers returns metadata for every known provider.
func Providers() []ProviderSpec {
	out := make([]ProviderSpec, len(providerSpecs))
	for i, spec := range providerSpecs {
		out[i] = cloneProviderSpec(spec)
	}
	return out
}

// GetProviderSpec resolves a provider specification by case-insensitive identifier.
func GetProviderSpec(name string) (ProviderSpec, error) {
	key := ProviderName(strings.ToLower(strings.TrimSpace(name)))
	for _, spec := range providerSpecs {
		if spec.ID == key {
			return cloneProviderSpec(spec), nil
		}
	}
	allowed := make([]string, len(providerSpecs))
	for i, spec := range providerSpecs {
		allowed[i] = string(spec.ID)
	}
	return ProviderSpec{}, fmt.Errorf("Unknown provider %q. Valid providers: %s.", name, strings.Join(allowed, ", "))
}

func currentEnvMap() map[string]string {
	entries := os.Environ()
	env := make(map[string]string, len(entries))
	for _, entry := range entries {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			env[k] = v
		}
	}
	return env
}

// ResolveHomeDir picks HOME, USERPROFILE, or os.UserHomeDir().
func ResolveHomeDir(env map[string]string) string {
	if env != nil {
		if home := strings.TrimSpace(env["HOME"]); home != "" {
			return home
		}
		if home := strings.TrimSpace(env["USERPROFILE"]); home != "" {
			return home
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home
}

// DefaultConfigPath returns ~/.cevvo/config.json resolved against env.
func DefaultConfigPath(env map[string]string) string {
	if env == nil {
		env = currentEnvMap()
	}
	return filepath.Join(ResolveHomeDir(env), ".cevvo", "config.json")
}

// DefaultStatePath returns ~/.cevvo/state.json resolved against env.
func DefaultStatePath(env map[string]string) string {
	if env == nil {
		env = currentEnvMap()
	}
	return filepath.Join(ResolveHomeDir(env), ".cevvo", "state.json")
}

func writeRestrictedJSON(filePath string, data any) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	_ = os.Chmod(dir, 0o700)

	var suffix [6]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmpPath := filepath.Join(dir, fmt.Sprintf(".%s.%s.tmp", filepath.Base(filePath), hex.EncodeToString(suffix[:])))
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(data); err != nil {
		return err
	}
	encoded := buf.Bytes()

	cleanup := func() {
		_ = os.Remove(tmpPath)
	}
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(encoded); err != nil {
		_ = f.Close()
		cleanup()
		return err
	}
	if err := f.Close(); err != nil {
		cleanup()
		return err
	}
	_ = os.Chmod(tmpPath, 0o600)
	if err := os.Rename(tmpPath, filePath); err != nil {
		cleanup()
		return err
	}
	_ = os.Chmod(filePath, 0o600)
	return nil
}

// ReadConfigFile reads ~/.cevvo/config.json, returning an empty map when absent.
func ReadConfigFile(configPath string) (map[string]string, error) {
	raw, err := os.ReadFile(configPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("Could not read config file at %s.", configPath)
	}

	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("Config file at %s is not valid JSON.", configPath)
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, fmt.Errorf("Config file at %s must contain a JSON object.", configPath)
	}

	result := make(map[string]string, len(obj))
	for k, v := range obj {
		if s, ok := v.(string); ok {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				result[k] = trimmed
			}
		}
	}
	return result, nil
}

// SetKeysResult summarizes variables written by SetProviderKeys (names only).
type SetKeysResult struct {
	Provider       ProviderName `json:"provider"`
	SavedVariables []string     `json:"savedVariables"`
}

// SetProviderKeys validates and saves credentials for one provider with mode 0600.
func SetProviderKeys(provider string, values map[string]string, configPath string) (SetKeysResult, error) {
	if configPath == "" {
		configPath = DefaultConfigPath(nil)
	}
	spec, err := GetProviderSpec(provider)
	if err != nil {
		return SetKeysResult{}, err
	}
	allowed := make(map[string]bool, len(spec.RequiredEnv)+len(spec.OptionalEnv))
	orderedVars := append(slices.Clone(spec.RequiredEnv), spec.OptionalEnv...)
	for _, envName := range orderedVars {
		allowed[envName] = true
	}
	for envName := range values {
		if !allowed[envName] {
			return SetKeysResult{}, fmt.Errorf("Variable %q is not valid for provider %q.", envName, spec.ID)
		}
	}

	existing, err := ReadConfigFile(configPath)
	if err != nil {
		return SetKeysResult{}, err
	}
	saved := make([]string, 0, len(values))
	for _, envName := range orderedVars {
		rawValue, present := values[envName]
		if !present {
			continue
		}
		trimmed := strings.TrimSpace(rawValue)
		if trimmed != "" {
			existing[envName] = trimmed
			saved = append(saved, envName)
		}
	}

	var missing []string
	for _, envName := range spec.RequiredEnv {
		if existing[envName] == "" {
			missing = append(missing, envName)
		}
	}
	if len(missing) > 0 {
		return SetKeysResult{}, fmt.Errorf("Missing required variable(s) for %s: %s.", spec.ID, strings.Join(missing, ", "))
	}

	if err := writeRestrictedJSON(configPath, existing); err != nil {
		return SetKeysResult{}, err
	}
	return SetKeysResult{Provider: spec.ID, SavedVariables: saved}, nil
}

// RemoveKeysResult summarizes variables deleted by RemoveProviderKeys (names only).
type RemoveKeysResult struct {
	Provider         ProviderName `json:"provider"`
	Removed          bool         `json:"removed"`
	RemovedVariables []string     `json:"removedVariables"`
}

// RemoveProviderKeys deletes all saved variables for one provider from configPath.
func RemoveProviderKeys(provider string, configPath string) (RemoveKeysResult, error) {
	if configPath == "" {
		configPath = DefaultConfigPath(nil)
	}
	spec, err := GetProviderSpec(provider)
	if err != nil {
		return RemoveKeysResult{}, err
	}
	existing, err := ReadConfigFile(configPath)
	if err != nil {
		return RemoveKeysResult{}, err
	}
	removed := make([]string, 0)
	orderedVars := append(slices.Clone(spec.RequiredEnv), spec.OptionalEnv...)
	for _, envName := range orderedVars {
		if _, exists := existing[envName]; exists {
			delete(existing, envName)
			removed = append(removed, envName)
		}
	}

	_, statErr := os.Stat(configPath)
	if len(removed) > 0 || statErr == nil {
		if err := writeRestrictedJSON(configPath, existing); err != nil {
			return RemoveKeysResult{}, err
		}
	}
	return RemoveKeysResult{
		Provider:         spec.ID,
		Removed:          len(removed) > 0,
		RemovedVariables: removed,
	}, nil
}

// LoadCredentialsOptions controls where LoadCredentials searches for keys.
type LoadCredentialsOptions struct {
	APIKey     string
	Keys       map[ProviderName]map[string]string
	Env        map[string]string
	ConfigPath string
}

// LoadedCredentials holds resolved credentials, non-secret status rows, and values to redact.
type LoadedCredentials struct {
	ByProvider map[string]map[string]string
	Statuses   []ProviderStatus
	Secrets    []string
}

func readExplicitValue(spec ProviderSpec, envName string, opts LoadCredentialsOptions) string {
	if spec.ID == ProviderCevvo && envName == "CEVVO_API_KEY" {
		if v := strings.TrimSpace(opts.APIKey); v != "" {
			return v
		}
	}
	if opts.Keys == nil {
		return ""
	}
	entry := opts.Keys[spec.ID]
	if entry == nil {
		return ""
	}
	return strings.TrimSpace(entry[envName])
}

// LoadCredentials merges explicit options, environment variables, and config.json (in that order).
func LoadCredentials(opts LoadCredentialsOptions) (LoadedCredentials, error) {
	env := opts.Env
	if env == nil {
		env = currentEnvMap()
	}
	configPath := opts.ConfigPath
	if configPath == "" {
		configPath = DefaultConfigPath(env)
	}
	fileValues, err := ReadConfigFile(configPath)
	if err != nil {
		return LoadedCredentials{}, err
	}

	byProvider := make(map[string]map[string]string, len(providerSpecs))
	statuses := make([]ProviderStatus, 0, len(providerSpecs))
	secretSet := make(map[string]struct{})

	for _, spec := range providerSpecs {
		resolved := make(map[string]string)
		requiredSources := make(map[string]bool)
		allVars := append(slices.Clone(spec.RequiredEnv), spec.OptionalEnv...)

		for _, envName := range allVars {
			explicitVal := readExplicitValue(spec, envName, opts)
			envVal := strings.TrimSpace(env[envName])
			fileVal := strings.TrimSpace(fileValues[envName])

			if slices.Contains(spec.SecretEnv, envName) {
				if explicitVal != "" {
					secretSet[explicitVal] = struct{}{}
				}
				if envVal != "" {
					secretSet[envVal] = struct{}{}
				}
				if fileVal != "" {
					secretSet[fileVal] = struct{}{}
				}
			}

			isRequired := slices.Contains(spec.RequiredEnv, envName)
			switch {
			case explicitVal != "":
				resolved[envName] = explicitVal
				if isRequired {
					requiredSources["option"] = true
				}
			case envVal != "":
				resolved[envName] = envVal
				if isRequired {
					requiredSources["env"] = true
				}
			case fileVal != "":
				resolved[envName] = fileVal
				if isRequired {
					requiredSources["config"] = true
				}
			}
		}

		configured := true
		for _, envName := range spec.RequiredEnv {
			if resolved[envName] == "" {
				configured = false
				break
			}
		}
		source := SourceNone
		if configured {
			switch {
			case requiredSources["option"] && len(requiredSources) == 1:
				source = SourceOption
			case requiredSources["env"] && requiredSources["config"]:
				source = SourceEnvConfig
			case requiredSources["env"] || requiredSources["option"]:
				source = SourceEnv
			case requiredSources["config"]:
				source = SourceConfig
			}
		}

		byProvider[string(spec.ID)] = resolved
		statuses = append(statuses, ProviderStatus{
			Provider:          spec.ID,
			Label:             spec.Label,
			Kind:              spec.Kind,
			Phase:             spec.Phase,
			Supported:         spec.Supported,
			Note:              spec.Note,
			Configured:        configured,
			Source:            source,
			Variables:         slices.Clone(spec.RequiredEnv),
			OptionalVariables: slices.Clone(spec.OptionalEnv),
		})
	}

	secrets := make([]string, 0, len(secretSet))
	for s := range secretSet {
		secrets = append(secrets, s)
	}
	return LoadedCredentials{
		ByProvider: byProvider,
		Statuses:   statuses,
		Secrets:    secrets,
	}, nil
}

// CollectKnownSecrets gathers secret values from env and config.json for error redaction.
func CollectKnownSecrets(env map[string]string, configPath string) []string {
	if env == nil {
		env = currentEnvMap()
	}
	if configPath == "" {
		configPath = DefaultConfigPath(env)
	}
	secretSet := make(map[string]struct{})
	secretNames := make(map[string]bool)
	for _, spec := range providerSpecs {
		for _, name := range spec.SecretEnv {
			secretNames[name] = true
		}
	}
	for name := range secretNames {
		if v := strings.TrimSpace(env[name]); v != "" {
			secretSet[v] = struct{}{}
		}
	}
	if fileValues, err := ReadConfigFile(configPath); err == nil {
		for name := range secretNames {
			if v := strings.TrimSpace(fileValues[name]); v != "" {
				secretSet[v] = struct{}{}
			}
		}
	}
	secrets := make([]string, 0, len(secretSet))
	for s := range secretSet {
		secrets = append(secrets, s)
	}
	return secrets
}

// ReadState reads ~/.cevvo/state.json, returning empty slices when absent or invalid.
func ReadState(statePath string) LocalState {
	empty := LocalState{
		Sandboxes: []StoredSandboxEntry{},
		GPUs:      []StoredGPUEntry{},
	}
	raw, err := os.ReadFile(statePath)
	if err != nil {
		return empty
	}
	var envelope struct {
		Sandboxes []json.RawMessage `json:"sandboxes"`
		GPUs      []json.RawMessage `json:"gpus"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return empty
	}
	for _, item := range envelope.Sandboxes {
		var entry StoredSandboxEntry
		if err := json.Unmarshal(item, &entry); err != nil {
			continue
		}
		if entry.ID != "" && entry.Provider != "" && entry.ProviderID != "" && entry.CreatedAt != "" {
			empty.Sandboxes = append(empty.Sandboxes, entry)
		}
	}
	for _, item := range envelope.GPUs {
		var entry StoredGPUEntry
		if err := json.Unmarshal(item, &entry); err != nil {
			continue
		}
		if entry.ID != "" && entry.Provider != "" && entry.ProviderID != "" && entry.CreatedAt != "" {
			empty.GPUs = append(empty.GPUs, entry)
		}
	}
	return empty
}

func recordSandboxState(statePath string, entry StoredSandboxEntry) error {
	state := ReadState(statePath)
	safe := StoredSandboxEntry{
		ID:         entry.ID,
		Provider:   entry.Provider,
		ProviderID: entry.ProviderID,
		VCPU:       cloneFloatPtr(entry.VCPU),
		MemoryGiB:  cloneFloatPtr(entry.MemoryGiB),
		Image:      entry.Image,
		USDPerHour: cloneFloatPtr(entry.USDPerHour),
		CreatedAt:  entry.CreatedAt,
	}
	next := make([]StoredSandboxEntry, 0, len(state.Sandboxes)+1)
	for _, s := range state.Sandboxes {
		if s.ID != safe.ID {
			next = append(next, s)
		}
	}
	next = append(next, safe)
	return writeRestrictedJSON(statePath, LocalState{Sandboxes: next, GPUs: state.GPUs})
}

func removeSandboxState(statePath string, id string) error {
	if _, err := os.Stat(statePath); err != nil {
		return nil
	}
	state := ReadState(statePath)
	next := make([]StoredSandboxEntry, 0, len(state.Sandboxes))
	for _, s := range state.Sandboxes {
		if s.ID != id {
			next = append(next, s)
		}
	}
	if len(next) != len(state.Sandboxes) {
		return writeRestrictedJSON(statePath, LocalState{Sandboxes: next, GPUs: state.GPUs})
	}
	return nil
}

func recordGPUState(statePath string, entry StoredGPUEntry) error {
	state := ReadState(statePath)
	safe := StoredGPUEntry{
		ID:            entry.ID,
		Provider:      entry.Provider,
		ProviderID:    entry.ProviderID,
		Chip:          entry.Chip,
		Count:         cloneIntPtr(entry.Count),
		Pricing:       entry.Pricing,
		Region:        entry.Region,
		Image:         entry.Image,
		USDPerHour:    cloneFloatPtr(entry.USDPerHour),
		USDPerGPUHour: cloneFloatPtr(entry.USDPerGPUHour),
		CreatedAt:     entry.CreatedAt,
	}
	next := make([]StoredGPUEntry, 0, len(state.GPUs)+1)
	for _, g := range state.GPUs {
		if g.ID != safe.ID {
			next = append(next, g)
		}
	}
	next = append(next, safe)
	return writeRestrictedJSON(statePath, LocalState{Sandboxes: state.Sandboxes, GPUs: next})
}

func removeGPUState(statePath string, id string) error {
	if _, err := os.Stat(statePath); err != nil {
		return nil
	}
	state := ReadState(statePath)
	next := make([]StoredGPUEntry, 0, len(state.GPUs))
	for _, g := range state.GPUs {
		if g.ID != id {
			next = append(next, g)
		}
	}
	if len(next) != len(state.GPUs) {
		return writeRestrictedJSON(statePath, LocalState{Sandboxes: state.Sandboxes, GPUs: next})
	}
	return nil
}

func cloneFloatPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneIntPtr(v *int) *int {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func cloneStringPtr(v *string) *string {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func floatPtr(v float64) *float64 { return &v }
func intPtr(v int) *int           { return &v }
func stringPtr(v string) *string  { return &v }
