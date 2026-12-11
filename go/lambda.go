package cevvo

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"
)

// Lambda Cloud GPU adapter over HTTPS (https://cloud.lambda.com/api/v1).
//
// Reference endpoints (matching src/adapters/lambda.ts):
// - GET /instance-types, GET/POST /ssh-keys, POST /instance-operations/launch,
//   GET /instances, GET /instances/{id}, POST /instance-operations/terminate
// Secret instance fields (jupyter_token, jupyter_url) are intentionally not decoded.

const lambdaAPIBaseURL = "https://cloud.lambda.com/api/v1"

var lambdaImageIDRe = regexp.MustCompile(`(?i)^[0-9a-f-]{32,36}$`)

type lambdaRegion struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type lambdaInstanceType struct {
	Name              string   `json:"name"`
	Description       string   `json:"description"`
	GPUDescription    string   `json:"gpu_description"`
	PriceCentsPerHour *float64 `json:"price_cents_per_hour"`
	Specs             struct {
		VCPUs      int  `json:"vcpus"`
		MemoryGiB  int  `json:"memory_gib"`
		StorageGiB int  `json:"storage_gib"`
		GPUs       *int `json:"gpus"`
	} `json:"specs"`
}

type lambdaInstanceTypeEntry struct {
	InstanceType                 lambdaInstanceType `json:"instance_type"`
	RegionsWithCapacityAvailable []lambdaRegion     `json:"regions_with_capacity_available"`
}

type lambdaInstanceTypesResponse struct {
	Data map[string]lambdaInstanceTypeEntry `json:"data"`
}

type lambdaSSHKey struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
}

type lambdaInstance struct {
	ID           string              `json:"id"`
	Name         string              `json:"name"`
	IP           string              `json:"ip"`
	Status       string              `json:"status"`
	Region       *lambdaRegion       `json:"region"`
	InstanceType *lambdaInstanceType `json:"instance_type"`
	Image        *struct {
		ID     string `json:"id"`
		Family string `json:"family"`
	} `json:"image"`
}

type lambdaTarget struct {
	instanceTypeName string
	regionName       string
	usdPerHour       float64
}

func extractLambdaTarget(v any) (lambdaTarget, bool) {
	switch t := v.(type) {
	case lambdaTarget:
		return t, t.instanceTypeName != "" && t.regionName != ""
	case *lambdaTarget:
		if t == nil {
			return lambdaTarget{}, false
		}
		return *t, t.instanceTypeName != "" && t.regionName != ""
	default:
		return lambdaTarget{}, false
	}
}

func lambdaInstanceToItem(instance lambdaInstance) AdapterGPUItem {
	status := instance.Status
	if status == "" {
		status = "unknown"
	}
	var chip, region, image string
	var count *int
	var usdPerHour, usdPerGPUHour *float64
	if instance.InstanceType != nil {
		chip = instance.InstanceType.GPUDescription
		if chip == "" {
			chip = instance.InstanceType.Name
		}
		count = cloneIntPtr(instance.InstanceType.Specs.GPUs)
		if instance.InstanceType.PriceCentsPerHour != nil && isFinite(*instance.InstanceType.PriceCentsPerHour) {
			total := roundUSD(*instance.InstanceType.PriceCentsPerHour / 100)
			usdPerHour = &total
			if count != nil && *count > 0 {
				unit := roundUSD(total / float64(*count))
				usdPerGPUHour = &unit
			}
		}
	}
	if instance.Region != nil {
		region = instance.Region.Name
	}
	if instance.Image != nil {
		image = instance.Image.Family
		if image == "" {
			image = instance.Image.ID
		}
	}
	var ssh *GPUSSHInfo
	if instance.IP != "" {
		ssh = formatSSHInfo("ubuntu", instance.IP, 22, "")
	}
	return AdapterGPUItem{
		ProviderID:    instance.ID,
		Status:        status,
		Chip:          chip,
		Count:         count,
		Pricing:       PricingOnDemand,
		Region:        region,
		Image:         image,
		USDPerHour:    usdPerHour,
		USDPerGPUHour: usdPerGPUHour,
		SSH:           ssh,
	}
}

func lambdaTerminateInstance(ctx context.Context, instanceID, apiKey string, actx AdapterContext) error {
	redact := resolveRedact(actx.Redact)
	encoded, err := json.Marshal(map[string]any{"instance_ids": []string{instanceID}})
	if err != nil {
		return fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, lambdaAPIBaseURL+"/instance-operations/terminate", bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	resp, err := performRequest(actx.HTTPClient, req, "Lambda", redact)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func buildLambdaHandle(instance lambdaInstance, apiKey string, actx AdapterContext) *GPUAdapterHandle {
	fields := lambdaInstanceToItem(instance)
	return &GPUAdapterHandle{
		ProviderID: fields.ProviderID,
		Status:     fields.Status,
		Chip:       fields.Chip,
		Count:      fields.Count,
		Pricing:    PricingOnDemand,
		Region:     fields.Region,
		Image:      fields.Image,
		USDPerHour: fields.USDPerHour,
		SSH:        fields.SSH,
		Stop: func(ctx context.Context) error {
			return lambdaTerminateInstance(ctx, instance.ID, apiKey, actx)
		},
	}
}

func lambdaResolveSSHKeyName(ctx context.Context, sshPublicKey, apiKey string, actx AdapterContext) (string, error) {
	redact := resolveRedact(actx.Redact)
	listReq, err := http.NewRequestWithContext(ctx, http.MethodGet, lambdaAPIBaseURL+"/ssh-keys", nil)
	if err != nil {
		return "", fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
	}
	listReq.Header.Set("Authorization", "Bearer "+apiKey)
	listResp, err := performRequest(actx.HTTPClient, listReq, "Lambda", redact)
	if err != nil {
		return "", err
	}
	var listed struct {
		Data []lambdaSSHKey `json:"data"`
	}
	if err := decodeJSONResponse(listResp, "Lambda", redact, &listed); err != nil {
		return "", err
	}

	if trimmed := strings.TrimSpace(sshPublicKey); trimmed != "" {
		targetBody := normalizeSSHPublicKey(trimmed)
		for _, item := range listed.Data {
			if normalizeSSHPublicKey(item.PublicKey) == targetBody {
				return item.Name, nil
			}
		}
		sum := sha256.Sum256([]byte(targetBody))
		keyName := "cevvo-" + hex.EncodeToString(sum[:])[:12]
		encoded, err := json.Marshal(map[string]string{
			"name":       keyName,
			"public_key": trimmed,
		})
		if err != nil {
			return "", fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
		}
		addReq, err := http.NewRequestWithContext(ctx, http.MethodPost, lambdaAPIBaseURL+"/ssh-keys", bytes.NewReader(encoded))
		if err != nil {
			return "", fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
		}
		addReq.Header.Set("Authorization", "Bearer "+apiKey)
		addReq.Header.Set("Content-Type", "application/json")
		addResp, err := performRequest(actx.HTTPClient, addReq, "Lambda", redact)
		if err != nil {
			return "", err
		}
		var added struct {
			Data lambdaSSHKey `json:"data"`
		}
		if err := decodeJSONResponse(addResp, "Lambda", redact, &added); err != nil {
			return "", err
		}
		if added.Data.Name != "" {
			return added.Data.Name, nil
		}
		return keyName, nil
	}

	if len(listed.Data) > 0 && listed.Data[0].Name != "" {
		return listed.Data[0].Name, nil
	}
	return "", errors.New("Lambda requires an SSH public key; pass sshPublicKey (--ssh-key PATH) or add a key to your Lambda account.")
}

// LambdaAdapter connects GPURouter to Lambda Cloud.
type LambdaAdapter struct{}

// NewLambdaAdapter returns a GPUAdapter for Lambda Cloud.
func NewLambdaAdapter() *LambdaAdapter { return &LambdaAdapter{} }

// ID returns "lambda".
func (*LambdaAdapter) ID() string { return string(ProviderLambda) }

// CloudAliases returns cloud names matching Lambda in GET /v1/gpus/{chip}.
func (*LambdaAdapter) CloudAliases() []string {
	return []string{"lambda", "lambda labs", "lambda cloud"}
}

// CheckAvailability inspects Lambda Cloud instance types and regions with capacity.
func (*LambdaAdapter) CheckAvailability(ctx context.Context, req GPUAvailabilityRequest, actx AdapterContext) (GPUAvailabilityResult, error) {
	if req.Pricing == PricingSpot {
		return GPUAvailabilityResult{
			Available: false,
			Reason:    "Lambda Cloud supports on-demand instances only",
		}, nil
	}
	apiKey, err := requireCredential(actx.Credentials, "LAMBDA_API_KEY", "Lambda")
	if err != nil {
		return GPUAvailabilityResult{}, err
	}
	redact := resolveRedact(actx.Redact)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, lambdaAPIBaseURL+"/instance-types", nil)
	if err != nil {
		return GPUAvailabilityResult{}, fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "Lambda", redact)
	if err != nil {
		return GPUAvailabilityResult{}, err
	}
	var payload lambdaInstanceTypesResponse
	if err := decodeJSONResponse(resp, "Lambda", redact, &payload); err != nil {
		return GPUAvailabilityResult{}, err
	}

	keys := make([]string, 0, len(payload.Data))
	for k := range payload.Data {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var chipMatches []lambdaInstanceTypeEntry
	for _, k := range keys {
		entry := payload.Data[k]
		t := entry.InstanceType
		if MatchesChipSlug(req.Chip, []string{t.GPUDescription, t.Description, t.Name}) {
			chipMatches = append(chipMatches, entry)
		}
	}
	if len(chipMatches) == 0 {
		return GPUAvailabilityResult{
			Available: false,
			Reason:    fmt.Sprintf("chip %q not found in Lambda instance types", req.Chip),
		}, nil
	}

	var countMatches []lambdaInstanceTypeEntry
	countSet := make(map[int]struct{})
	for _, entry := range chipMatches {
		if entry.InstanceType.Specs.GPUs == nil {
			continue
		}
		g := *entry.InstanceType.Specs.GPUs
		countSet[g] = struct{}{}
		if g == req.Count {
			countMatches = append(countMatches, entry)
		}
	}
	if len(countMatches) == 0 {
		counts := make([]int, 0, len(countSet))
		for c := range countSet {
			counts = append(counts, c)
		}
		sort.Ints(counts)
		return GPUAvailabilityResult{
			Available: false,
			Reason:    fmt.Sprintf("Lambda sells %s as %s only (requested %dx)", req.Chip, formatCounts(counts), req.Count),
		}, nil
	}

	requestedRegion := strings.ToLower(strings.TrimSpace(req.Region))
	var best *lambdaTarget
	for _, entry := range countMatches {
		if entry.InstanceType.PriceCentsPerHour == nil || !isFinite(*entry.InstanceType.PriceCentsPerHour) {
			continue
		}
		var region *lambdaRegion
		if requestedRegion != "" {
			for i := range entry.RegionsWithCapacityAvailable {
				if strings.ToLower(entry.RegionsWithCapacityAvailable[i].Name) == requestedRegion {
					region = &entry.RegionsWithCapacityAvailable[i]
					break
				}
			}
		} else if len(entry.RegionsWithCapacityAvailable) > 0 {
			region = &entry.RegionsWithCapacityAvailable[0]
		}
		if region == nil {
			continue
		}
		usdPerHour := roundUSD(*entry.InstanceType.PriceCentsPerHour / 100)
		if best == nil || usdPerHour < best.usdPerHour {
			best = &lambdaTarget{
				instanceTypeName: entry.InstanceType.Name,
				regionName:       region.Name,
				usdPerHour:       usdPerHour,
			}
		}
	}
	if best == nil {
		regionSuffix := ""
		if requestedRegion != "" {
			regionSuffix = fmt.Sprintf(" in region %q", req.Region)
		}
		return GPUAvailabilityResult{
			Available: false,
			Reason:    fmt.Sprintf("no live capacity for %dx %s on Lambda%s", req.Count, req.Chip, regionSuffix),
		}, nil
	}
	return GPUAvailabilityResult{
		Available:     true,
		USDPerHour:    floatPtr(best.usdPerHour),
		USDPerGPUHour: floatPtr(roundUSD(best.usdPerHour / float64(req.Count))),
		Region:        best.regionName,
		Target:        *best,
	}, nil
}

// Launch ensures an SSH key is registered and boots a Lambda Cloud instance.
func (a *LambdaAdapter) Launch(ctx context.Context, req GPUAdapterLaunchRequest, actx AdapterContext) (*GPUAdapterHandle, error) {
	if req.Pricing == PricingSpot {
		return nil, errors.New("Lambda Cloud supports on-demand instances only.")
	}
	apiKey, err := requireCredential(actx.Credentials, "LAMBDA_API_KEY", "Lambda")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)

	target, ok := extractLambdaTarget(req.Target)
	if !ok {
		avail, err := a.CheckAvailability(ctx, GPUAvailabilityRequest{
			Chip:    req.Chip,
			Count:   req.Count,
			Pricing: req.Pricing,
			Region:  req.Region,
		}, actx)
		if err != nil {
			return nil, err
		}
		target, ok = extractLambdaTarget(avail.Target)
		if !avail.Available || !ok {
			reason := avail.Reason
			if reason == "" {
				reason = fmt.Sprintf("No live capacity for %dx %s on Lambda.", req.Count, req.Chip)
			}
			return nil, errors.New(reason)
		}
	}

	sshKeyName, err := lambdaResolveSSHKeyName(ctx, req.SSHPublicKey, apiKey, actx)
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"region_name":        target.regionName,
		"instance_type_name": target.instanceTypeName,
		"ssh_key_names":      []string{sshKeyName},
	}
	if name := strings.TrimSpace(req.Name); name != "" {
		runes := []rune(name)
		if len(runes) > 64 {
			runes = runes[:64]
		}
		body["name"] = string(runes)
	}
	if img := strings.TrimSpace(req.Image); img != "" {
		if lambdaImageIDRe.MatchString(img) {
			body["image"] = map[string]string{"id": img}
		} else {
			body["image"] = map[string]string{"family": img}
		}
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, lambdaAPIBaseURL+"/instance-operations/launch", bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := performRequest(actx.HTTPClient, httpReq, "Lambda", redact)
	if err != nil {
		return nil, err
	}
	var launched struct {
		Data *struct {
			InstanceIDs []string `json:"instance_ids"`
		} `json:"data"`
	}
	if err := decodeJSONResponse(resp, "Lambda", redact, &launched); err != nil {
		return nil, err
	}
	if launched.Data == nil || len(launched.Data.InstanceIDs) == 0 || launched.Data.InstanceIDs[0] == "" {
		return nil, errors.New("Lambda did not return an instance id.")
	}
	return a.Get(ctx, launched.Data.InstanceIDs[0], actx)
}

// Get fetches one Lambda Cloud instance by ID.
func (*LambdaAdapter) Get(ctx context.Context, providerID string, actx AdapterContext) (*GPUAdapterHandle, error) {
	apiKey, err := requireCredential(actx.Credentials, "LAMBDA_API_KEY", "Lambda")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, lambdaAPIBaseURL+"/instances/"+encodeURIComponent(providerID), nil)
	if err != nil {
		return nil, fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "Lambda", redact)
	if err != nil {
		return nil, err
	}
	var detail struct {
		Data lambdaInstance `json:"data"`
	}
	if err := decodeJSONResponse(resp, "Lambda", redact, &detail); err != nil {
		return nil, err
	}
	return buildLambdaHandle(detail.Data, apiKey, actx), nil
}

// List returns Lambda Cloud instances across paginated responses.
func (*LambdaAdapter) List(ctx context.Context, actx AdapterContext) ([]AdapterGPUItem, error) {
	apiKey, err := requireCredential(actx.Credentials, "LAMBDA_API_KEY", "Lambda")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	results := make([]AdapterGPUItem, 0)
	seenTokens := make(map[string]bool)
	var pageToken string

	for {
		endpoint := lambdaAPIBaseURL + "/instances"
		if pageToken != "" {
			endpoint += "?page_token=" + encodeURIComponent(pageToken)
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("Lambda request failed: %s", SanitizeError(err, redact))
		}
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := performRequest(actx.HTTPClient, httpReq, "Lambda", redact)
		if err != nil {
			return nil, err
		}
		var page struct {
			Data      []lambdaInstance `json:"data"`
			PageToken *string          `json:"page_token"`
		}
		if err := decodeJSONResponse(resp, "Lambda", redact, &page); err != nil {
			return nil, err
		}
		for _, instance := range page.Data {
			results = append(results, lambdaInstanceToItem(instance))
		}
		var next string
		if page.PageToken != nil {
			next = *page.PageToken
		}
		if next == "" || seenTokens[next] {
			break
		}
		seenTokens[next] = true
		pageToken = next
	}
	return results, nil
}

// Stop terminates a Lambda Cloud instance by ID.
func (*LambdaAdapter) Stop(ctx context.Context, providerID string, actx AdapterContext) error {
	apiKey, err := requireCredential(actx.Credentials, "LAMBDA_API_KEY", "Lambda")
	if err != nil {
		return err
	}
	return lambdaTerminateInstance(ctx, providerID, apiKey, actx)
}
