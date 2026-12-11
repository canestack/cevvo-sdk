package cevvo

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// RunPod GPU adapter over RunPod REST API v2 (https://api.runpod.io).
//
// Reference endpoints (matching src/adapters/runpod.ts):
// - GET /v2/catalog/gpus?include=AVAILABILITY&product=POD&count=<n>
// - POST /v2/pods, GET /v2/pods, GET /v2/pods/{id}, DELETE /v2/pods/{id}
// On-demand pods only; sshPublicKey is passed via env.PUBLIC_KEY with startSsh: true.

const (
	runpodAPIBaseURL   = "https://api.runpod.io"
	runpodDefaultImage = "runpod/pytorch:1.0.2-cu1281-torch280-ubuntu2404"
)

var runpodNameSanitizeRe = regexp.MustCompile(`[^a-z0-9-]+`)

type runpodDataCenter struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Availability *string `json:"availability"`
}

type runpodGPUType struct {
	ID        string   `json:"id"`
	Name      string   `json:"name"`
	Memory    *float64 `json:"memory"`
	Secure    bool     `json:"secure"`
	Community bool     `json:"community"`
	Price     struct {
		Secure    *float64 `json:"secure"`
		Community *float64 `json:"community"`
	} `json:"price"`
	MaxCount struct {
		Secure    *int `json:"secure"`
		Community *int `json:"community"`
	} `json:"maxCount"`
	Availability *string            `json:"availability"`
	DataCenters  []runpodDataCenter `json:"dataCenters"`
}

type runpodCatalogResponse struct {
	GPUs []runpodGPUType `json:"gpus"`
}

type runpodSSHEndpoint struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Username string `json:"username"`
	Command  string `json:"command"`
}

type runpodPod struct {
	ID           string  `json:"id"`
	Name         string  `json:"name"`
	Status       string  `json:"status"`
	Image        string  `json:"image"`
	Cloud        string  `json:"cloud"`
	DataCenterID *string `json:"dataCenterId"`
	GPU          *struct {
		ID    string `json:"id"`
		Count int    `json:"count"`
	} `json:"gpu"`
	Cost *float64 `json:"cost"`
	SSH  *struct {
		Direct *runpodSSHEndpoint `json:"direct"`
		Proxy  *runpodSSHEndpoint `json:"proxy"`
	} `json:"ssh"`
	CreatedAt string `json:"createdAt"`
}

type runpodListPodsResponse struct {
	Pods       []runpodPod `json:"pods"`
	Pagination *struct {
		NextCursor  *string `json:"nextCursor"`
		HasNextPage bool    `json:"hasNextPage"`
	} `json:"pagination"`
}

type runpodTarget struct {
	gpuID        string
	cloud        string
	dataCenterID string
}

func runpodIsInStock(availability *string) bool {
	if availability == nil {
		return false
	}
	trimmed := strings.ToUpper(strings.TrimSpace(*availability))
	return trimmed != "" && trimmed != "NONE"
}

func runpodExtractSSH(pod runpodPod) *GPUSSHInfo {
	if pod.SSH == nil {
		return nil
	}
	status := strings.ToUpper(pod.Status)
	isStopped := status == "EXITED" || status == "TERMINATED"
	var endpoint *runpodSSHEndpoint
	if !isStopped && pod.SSH.Direct != nil {
		endpoint = pod.SSH.Direct
	} else {
		endpoint = pod.SSH.Proxy
	}
	if endpoint == nil || endpoint.Host == "" || endpoint.Username == "" {
		return nil
	}
	return formatSSHInfo(endpoint.Username, endpoint.Host, endpoint.Port, endpoint.Command)
}

func runpodTerminatePod(ctx context.Context, podID, apiKey string, actx AdapterContext) error {
	redact := resolveRedact(actx.Redact)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, runpodAPIBaseURL+"/v2/pods/"+encodeURIComponent(podID), nil)
	if err != nil {
		return fmt.Errorf("RunPod request failed: %s", SanitizeError(err, redact))
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, req, "RunPod", redact)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func buildRunPodHandle(pod runpodPod, apiKey string, actx AdapterContext) *GPUAdapterHandle {
	podID := pod.ID
	status := strings.ToLower(pod.Status)
	if status == "" {
		status = "unknown"
	}
	var chip string
	var count *int
	if pod.GPU != nil {
		chip = pod.GPU.ID
		count = intPtr(pod.GPU.Count)
	}
	var region string
	if pod.DataCenterID != nil {
		region = *pod.DataCenterID
	}
	var usdPerHour *float64
	if pod.Cost != nil && isFinite(*pod.Cost) {
		usdPerHour = floatPtr(roundUSD(*pod.Cost))
	}
	return &GPUAdapterHandle{
		ProviderID: podID,
		Status:     status,
		Chip:       chip,
		Count:      count,
		Pricing:    PricingOnDemand,
		Region:     region,
		Image:      pod.Image,
		USDPerHour: usdPerHour,
		SSH:        runpodExtractSSH(pod),
		CreatedAt:  pod.CreatedAt,
		Stop: func(ctx context.Context) error {
			return runpodTerminatePod(ctx, podID, apiKey, actx)
		},
	}
}

func extractRunPodTarget(v any) (runpodTarget, bool) {
	switch t := v.(type) {
	case runpodTarget:
		return t, t.gpuID != "" && (t.cloud == "SECURE" || t.cloud == "COMMUNITY")
	case *runpodTarget:
		if t == nil {
			return runpodTarget{}, false
		}
		return *t, t.gpuID != "" && (t.cloud == "SECURE" || t.cloud == "COMMUNITY")
	default:
		return runpodTarget{}, false
	}
}

// RunPodAdapter connects GPURouter to RunPod REST API v2.
type RunPodAdapter struct{}

// NewRunPodAdapter returns a GPUAdapter for RunPod.
func NewRunPodAdapter() *RunPodAdapter { return &RunPodAdapter{} }

// ID returns "runpod".
func (*RunPodAdapter) ID() string { return string(ProviderRunPod) }

// CloudAliases returns cloud names matching RunPod in GET /v1/gpus/{chip}.
func (*RunPodAdapter) CloudAliases() []string { return []string{"runpod"} }

// CheckAvailability queries RunPod's v2 GPU catalog for live availability and pricing.
func (*RunPodAdapter) CheckAvailability(ctx context.Context, req GPUAvailabilityRequest, actx AdapterContext) (GPUAvailabilityResult, error) {
	if req.Pricing == PricingSpot {
		return GPUAvailabilityResult{
			Available: false,
			Reason:    "RunPod REST API v2 supports on-demand pods only",
		}, nil
	}
	apiKey, err := requireCredential(actx.Credentials, "RUNPOD_API_KEY", "RunPod")
	if err != nil {
		return GPUAvailabilityResult{}, err
	}
	redact := resolveRedact(actx.Redact)
	params := url.Values{}
	params.Set("include", "AVAILABILITY")
	params.Set("product", "POD")
	params.Set("count", strconv.Itoa(req.Count))

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, runpodAPIBaseURL+"/v2/catalog/gpus?"+params.Encode(), nil)
	if err != nil {
		return GPUAvailabilityResult{}, fmt.Errorf("RunPod request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "RunPod", redact)
	if err != nil {
		return GPUAvailabilityResult{}, err
	}
	var catalog runpodCatalogResponse
	if err := decodeJSONResponse(resp, "RunPod", redact, &catalog); err != nil {
		return GPUAvailabilityResult{}, err
	}

	var matches []runpodGPUType
	for _, gpu := range catalog.GPUs {
		candidates := []string{gpu.ID, gpu.Name}
		if gpu.Memory != nil {
			candidates = append(candidates, fmt.Sprintf("%s %gGB", gpu.Name, *gpu.Memory))
		}
		if MatchesChipSlug(req.Chip, candidates) {
			matches = append(matches, gpu)
		}
	}
	if len(matches) == 0 {
		return GPUAvailabilityResult{
			Available: false,
			Reason:    fmt.Sprintf("chip %q not found in RunPod catalog", req.Chip),
		}, nil
	}

	requestedRegion := strings.ToLower(strings.TrimSpace(req.Region))
	maxSeenCount := 0
	sawRegionMatch := false
	sawCapacity := false
	type candidateChoice struct {
		gpuID        string
		cloud        string
		unitPrice    float64
		dataCenterID string
	}
	var best *candidateChoice

	for _, gpu := range matches {
		var chosenDC string
		var hasStock bool
		if requestedRegion != "" {
			var found *runpodDataCenter
			for i := range gpu.DataCenters {
				if strings.ToLower(gpu.DataCenters[i].ID) == requestedRegion {
					found = &gpu.DataCenters[i]
					break
				}
			}
			if found == nil {
				continue
			}
			sawRegionMatch = true
			if found.Availability != nil {
				hasStock = runpodIsInStock(found.Availability)
			} else {
				hasStock = runpodIsInStock(gpu.Availability)
			}
			chosenDC = found.ID
		} else {
			for _, dc := range gpu.DataCenters {
				if runpodIsInStock(dc.Availability) {
					chosenDC = dc.ID
					break
				}
			}
			if gpu.Availability != nil {
				hasStock = runpodIsInStock(gpu.Availability)
			} else {
				hasStock = chosenDC != ""
			}
		}
		if !hasStock {
			continue
		}
		sawCapacity = true

		tiers := []struct {
			cloud   string
			enabled bool
			max     *int
			price   *float64
		}{
			{cloud: "COMMUNITY", enabled: gpu.Community, max: gpu.MaxCount.Community, price: gpu.Price.Community},
			{cloud: "SECURE", enabled: gpu.Secure, max: gpu.MaxCount.Secure, price: gpu.Price.Secure},
		}
		for _, tier := range tiers {
			if !tier.enabled {
				continue
			}
			if tier.max != nil && *tier.max > maxSeenCount {
				maxSeenCount = *tier.max
			}
			if tier.max == nil || *tier.max < req.Count {
				continue
			}
			if tier.price == nil || !isFinite(*tier.price) || *tier.price <= 0 {
				continue
			}
			if best == nil || *tier.price < best.unitPrice {
				best = &candidateChoice{
					gpuID:        gpu.ID,
					cloud:        tier.cloud,
					unitPrice:    roundUSD(*tier.price),
					dataCenterID: chosenDC,
				}
			}
		}
	}

	if best == nil {
		if requestedRegion != "" && !sawRegionMatch {
			return GPUAvailabilityResult{
				Available: false,
				Reason:    fmt.Sprintf("region %q does not offer %q on RunPod", req.Region, req.Chip),
			}, nil
		}
		if sawCapacity && maxSeenCount > 0 && maxSeenCount < req.Count {
			return GPUAvailabilityResult{
				Available: false,
				Reason:    fmt.Sprintf("RunPod supports up to %dx %s per pod (requested %d)", maxSeenCount, req.Chip, req.Count),
			}, nil
		}
		return GPUAvailabilityResult{
			Available: false,
			Reason:    fmt.Sprintf("no live capacity for %dx %s on RunPod", req.Count, req.Chip),
		}, nil
	}

	target := runpodTarget{
		gpuID: best.gpuID,
		cloud: best.cloud,
	}
	if requestedRegion != "" && best.dataCenterID != "" {
		target.dataCenterID = best.dataCenterID
	}
	return GPUAvailabilityResult{
		Available:     true,
		USDPerGPUHour: floatPtr(best.unitPrice),
		USDPerHour:    floatPtr(roundUSD(best.unitPrice * float64(req.Count))),
		Region:        best.dataCenterID,
		Target:        target,
	}, nil
}

// Launch creates an on-demand RunPod GPU pod.
func (a *RunPodAdapter) Launch(ctx context.Context, req GPUAdapterLaunchRequest, actx AdapterContext) (*GPUAdapterHandle, error) {
	if req.Pricing == PricingSpot {
		return nil, errors.New("RunPod REST API v2 supports on-demand pods only.")
	}
	apiKey, err := requireCredential(actx.Credentials, "RUNPOD_API_KEY", "RunPod")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)

	target, ok := extractRunPodTarget(req.Target)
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
		target, ok = extractRunPodTarget(avail.Target)
		if !avail.Available || !ok {
			reason := avail.Reason
			if reason == "" {
				reason = fmt.Sprintf("No live capacity for %dx %s on RunPod.", req.Count, req.Chip)
			}
			return nil, errors.New(reason)
		}
	}

	nameSlug := strings.Trim(runpodNameSanitizeRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(req.Chip)), "-"), "-")
	if nameSlug == "" {
		nameSlug = "gpu"
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = fmt.Sprintf("cevvo-%s-%dx", nameSlug, req.Count)
	}
	image := strings.TrimSpace(req.Image)
	if image == "" {
		image = runpodDefaultImage
	}

	body := map[string]any{
		"name":  name,
		"image": image,
		"cloud": target.cloud,
		"gpu": map[string]any{
			"id":    target.gpuID,
			"count": req.Count,
		},
		"ports":    []string{"22/tcp"},
		"startSsh": true,
	}
	if target.dataCenterID != "" {
		body["dataCenterIds"] = []string{target.dataCenterID}
	} else if region := strings.TrimSpace(req.Region); region != "" {
		body["dataCenterIds"] = []string{region}
	}
	if pubKey := strings.TrimSpace(req.SSHPublicKey); pubKey != "" {
		body["env"] = map[string]string{"PUBLIC_KEY": pubKey}
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("RunPod request failed: %s", SanitizeError(err, redact))
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, runpodAPIBaseURL+"/v2/pods", bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("RunPod request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := performRequest(actx.HTTPClient, httpReq, "RunPod", redact)
	if err != nil {
		return nil, err
	}
	var pod runpodPod
	if err := decodeJSONResponse(resp, "RunPod", redact, &pod); err != nil {
		return nil, err
	}
	if pod.ID == "" {
		return nil, errors.New("RunPod did not return a pod id.")
	}
	return buildRunPodHandle(pod, apiKey, actx), nil
}

// Get fetches one RunPod pod by ID.
func (*RunPodAdapter) Get(ctx context.Context, providerID string, actx AdapterContext) (*GPUAdapterHandle, error) {
	apiKey, err := requireCredential(actx.Credentials, "RUNPOD_API_KEY", "RunPod")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, runpodAPIBaseURL+"/v2/pods/"+encodeURIComponent(providerID), nil)
	if err != nil {
		return nil, fmt.Errorf("RunPod request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "RunPod", redact)
	if err != nil {
		return nil, err
	}
	var pod runpodPod
	if err := decodeJSONResponse(resp, "RunPod", redact, &pod); err != nil {
		return nil, err
	}
	return buildRunPodHandle(pod, apiKey, actx), nil
}

// List returns all GPU pods across paginated GET /v2/pods responses.
func (*RunPodAdapter) List(ctx context.Context, actx AdapterContext) ([]AdapterGPUItem, error) {
	apiKey, err := requireCredential(actx.Credentials, "RUNPOD_API_KEY", "RunPod")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	results := make([]AdapterGPUItem, 0)
	seenCursors := make(map[string]bool)
	var cursor string

	for {
		endpoint := runpodAPIBaseURL + "/v2/pods"
		if cursor != "" {
			endpoint += "?cursor=" + encodeURIComponent(cursor)
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("RunPod request failed: %s", SanitizeError(err, redact))
		}
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := performRequest(actx.HTTPClient, httpReq, "RunPod", redact)
		if err != nil {
			return nil, err
		}
		var page runpodListPodsResponse
		if err := decodeJSONResponse(resp, "RunPod", redact, &page); err != nil {
			return nil, err
		}
		for _, pod := range page.Pods {
			if pod.GPU == nil {
				continue
			}
			status := strings.ToLower(pod.Status)
			if status == "" {
				status = "unknown"
			}
			var region string
			if pod.DataCenterID != nil {
				region = *pod.DataCenterID
			}
			var usdPerHour, usdPerGPUHour *float64
			if pod.Cost != nil && isFinite(*pod.Cost) {
				total := roundUSD(*pod.Cost)
				usdPerHour = &total
				if pod.GPU.Count > 0 {
					unit := roundUSD(total / float64(pod.GPU.Count))
					usdPerGPUHour = &unit
				}
			}
			results = append(results, AdapterGPUItem{
				ProviderID:    pod.ID,
				Status:        status,
				Chip:          pod.GPU.ID,
				Count:         intPtr(pod.GPU.Count),
				Pricing:       PricingOnDemand,
				Region:        region,
				Image:         pod.Image,
				USDPerHour:    usdPerHour,
				USDPerGPUHour: usdPerGPUHour,
				SSH:           runpodExtractSSH(pod),
				CreatedAt:     pod.CreatedAt,
			})
		}
		var next string
		if page.Pagination != nil && page.Pagination.HasNextPage && page.Pagination.NextCursor != nil {
			next = *page.Pagination.NextCursor
		}
		if next == "" || seenCursors[next] {
			break
		}
		seenCursors[next] = true
		cursor = next
	}
	return results, nil
}

// Stop terminates a RunPod pod by ID.
func (*RunPodAdapter) Stop(ctx context.Context, providerID string, actx AdapterContext) error {
	apiKey, err := requireCredential(actx.Credentials, "RUNPOD_API_KEY", "RunPod")
	if err != nil {
		return err
	}
	return runpodTerminatePod(ctx, providerID, apiKey, actx)
}
