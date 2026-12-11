package cevvo

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Vast.ai GPU adapter over HTTPS (https://console.vast.ai).
//
// Reference endpoints (matching src/adapters/vast.ts):
// - POST /api/v0/bundles (type "ondemand" or "bid")
// - GET/POST /api/v0/ssh
// - PUT /api/v0/asks/{id}
// - GET /api/v0/instances/{id}, GET /api/v1/instances?after_token=..., DELETE /api/v0/instances/{id}

const (
	vastAPIBaseURL   = "https://console.vast.ai"
	vastDefaultImage = "vastai/base-image:@vastai-automatic-tag"
	vastDefaultDisk  = 32
)

type flexStringID string

func (f *flexStringID) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*f = flexStringID(s)
		return nil
	}
	*f = flexStringID(string(trimmed))
	return nil
}

type flexPort int

func (f *flexPort) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*f = 0
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			*f = 0
			return nil
		}
		if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			*f = flexPort(n)
		}
		return nil
	}
	var n float64
	if err := json.Unmarshal(trimmed, &n); err == nil && isFinite(n) {
		*f = flexPort(int(n))
	}
	return nil
}

type vastOffer struct {
	ID          int64    `json:"id"`
	GPUName     string   `json:"gpu_name"`
	GPURam      *float64 `json:"gpu_ram"`
	NumGPUs     int      `json:"num_gpus"`
	DPHTotal    *float64 `json:"dph_total"`
	MinBid      *float64 `json:"min_bid"`
	Rentable    *bool    `json:"rentable"`
	Geolocation *string  `json:"geolocation"`
}

type vastPortMapping struct {
	HostIP   string   `json:"HostIp"`
	HostPort flexPort `json:"HostPort"`
}

type vastInstance struct {
	ID             flexStringID                 `json:"id"`
	ActualStatus   *string                      `json:"actual_status"`
	CurState       *string                      `json:"cur_state"`
	IntendedStatus *string                      `json:"intended_status"`
	GPUName        string                       `json:"gpu_name"`
	NumGPUs        *int                         `json:"num_gpus"`
	DPHTotal       *float64                     `json:"dph_total"`
	IsBid          *bool                        `json:"is_bid"`
	ImageUUID      string                       `json:"image_uuid"`
	Geolocation    *string                      `json:"geolocation"`
	SSHHost        *string                      `json:"ssh_host"`
	SSHPort        *int                         `json:"ssh_port"`
	PublicIPAddr   *string                      `json:"public_ipaddr"`
	Ports          map[string][]vastPortMapping `json:"ports"`
	StartDate      *float64                     `json:"start_date"`
}

type vastAccountSSHKey struct {
	ID  int64  `json:"id"`
	Key string `json:"key"`
}

type vastTarget struct {
	offerID     int64
	bidPrice    *float64
	geolocation string
}

func extractVastTarget(v any) (vastTarget, bool) {
	switch t := v.(type) {
	case *vastTarget:
		if t == nil {
			return vastTarget{}, false
		}
		return *t, true
	case vastTarget:
		return t, true
	default:
		return vastTarget{}, false
	}
}

func firstNonEmptyPtr(values ...*string) string {
	for _, v := range values {
		if v != nil && *v != "" {
			return *v
		}
	}
	return ""
}

func vastExtractSSH(instance vastInstance) *GPUSSHInfo {
	if instance.SSHHost != nil && *instance.SSHHost != "" && instance.SSHPort != nil && *instance.SSHPort > 0 {
		return formatSSHInfo("root", *instance.SSHHost, *instance.SSHPort, "")
	}
	if mappings := instance.Ports["22/tcp"]; len(mappings) > 0 {
		port := int(mappings[0].HostPort)
		if instance.PublicIPAddr != nil && *instance.PublicIPAddr != "" && port > 0 {
			return formatSSHInfo("root", *instance.PublicIPAddr, port, "")
		}
	}
	return nil
}

func vastInstanceToItem(instance vastInstance) AdapterGPUItem {
	status := firstNonEmptyPtr(instance.ActualStatus, instance.CurState, instance.IntendedStatus)
	if status == "" {
		status = "unknown"
	}
	count := cloneIntPtr(instance.NumGPUs)
	var usdPerHour, usdPerGPUHour *float64
	if instance.DPHTotal != nil && isFinite(*instance.DPHTotal) {
		total := roundUSD(*instance.DPHTotal)
		usdPerHour = &total
		if count != nil && *count > 0 {
			unit := roundUSD(total / float64(*count))
			usdPerGPUHour = &unit
		}
	}
	var pricing GPUPricingMode
	if instance.IsBid != nil {
		if *instance.IsBid {
			pricing = PricingSpot
		} else {
			pricing = PricingOnDemand
		}
	}
	var region string
	if instance.Geolocation != nil {
		region = *instance.Geolocation
	}
	var createdAt string
	if instance.StartDate != nil && isFinite(*instance.StartDate) && *instance.StartDate > 0 {
		ms := int64(math.Round(*instance.StartDate * 1000))
		createdAt = time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return AdapterGPUItem{
		ProviderID:    string(instance.ID),
		Status:        status,
		Chip:          instance.GPUName,
		Count:         count,
		Pricing:       pricing,
		Region:        region,
		Image:         instance.ImageUUID,
		USDPerHour:    usdPerHour,
		USDPerGPUHour: usdPerGPUHour,
		SSH:           vastExtractSSH(instance),
		CreatedAt:     createdAt,
	}
}

func vastDestroyInstance(ctx context.Context, providerID, apiKey string, actx AdapterContext) error {
	redact := resolveRedact(actx.Redact)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, vastAPIBaseURL+"/api/v0/instances/"+encodeURIComponent(providerID), nil)
	if err != nil {
		return fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, req, "Vast.ai", redact)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var parsed struct {
		Success *bool  `json:"success"`
		Msg     string `json:"msg"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil
	}
	if parsed.Success != nil && !*parsed.Success {
		msg := parsed.Msg
		if msg == "" {
			msg = "unknown error"
		}
		return fmt.Errorf("Vast.ai failed to destroy instance: %s", redact(msg))
	}
	return nil
}

func buildVastHandle(instance vastInstance, apiKey string, actx AdapterContext) *GPUAdapterHandle {
	fields := vastInstanceToItem(instance)
	return &GPUAdapterHandle{
		ProviderID: fields.ProviderID,
		Status:     fields.Status,
		Chip:       fields.Chip,
		Count:      fields.Count,
		Pricing:    fields.Pricing,
		Region:     fields.Region,
		Image:      fields.Image,
		USDPerHour: fields.USDPerHour,
		SSH:        fields.SSH,
		CreatedAt:  fields.CreatedAt,
		Stop: func(ctx context.Context) error {
			return vastDestroyInstance(ctx, fields.ProviderID, apiKey, actx)
		},
	}
}

func vastEnsureSSHKeyRegistered(ctx context.Context, sshPublicKey, apiKey string, actx AdapterContext) error {
	redact := resolveRedact(actx.Redact)
	trimmed := strings.TrimSpace(sshPublicKey)
	targetBody := normalizeSSHPublicKey(trimmed)

	listReq, err := http.NewRequestWithContext(ctx, http.MethodGet, vastAPIBaseURL+"/api/v0/ssh", nil)
	if err != nil {
		return fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
	}
	listReq.Header.Set("Authorization", "Bearer "+apiKey)
	listResp, err := performRequest(actx.HTTPClient, listReq, "Vast.ai", redact)
	if err != nil {
		return err
	}
	var existing []vastAccountSSHKey
	if err := decodeJSONResponse(listResp, "Vast.ai", redact, &existing); err != nil {
		return err
	}
	for _, item := range existing {
		if normalizeSSHPublicKey(item.Key) == targetBody {
			return nil
		}
	}

	encoded, err := json.Marshal(map[string]string{"ssh_key": trimmed})
	if err != nil {
		return fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
	}
	addReq, err := http.NewRequestWithContext(ctx, http.MethodPost, vastAPIBaseURL+"/api/v0/ssh", bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
	}
	addReq.Header.Set("Authorization", "Bearer "+apiKey)
	addReq.Header.Set("Content-Type", "application/json")
	addResp, err := performRequest(actx.HTTPClient, addReq, "Vast.ai", redact)
	if err != nil {
		return err
	}
	_ = addResp.Body.Close()
	return nil
}

func vastOfferLabelWithRAM(offer vastOffer) string {
	if offer.GPURam == nil || !isFinite(*offer.GPURam) {
		return offer.GPUName
	}
	gb := int64(math.Round(*offer.GPURam / 1024))
	return fmt.Sprintf("%s %dGB", offer.GPUName, gb)
}

// VastAdapter connects GPURouter to Vast.ai.
type VastAdapter struct{}

// NewVastAdapter returns a GPUAdapter for Vast.ai.
func NewVastAdapter() *VastAdapter { return &VastAdapter{} }

// ID returns "vast".
func (*VastAdapter) ID() string { return string(ProviderVast) }

// CloudAliases returns cloud names matching Vast.ai in GET /v1/gpus/{chip}.
func (*VastAdapter) CloudAliases() []string { return []string{"vast", "vast.ai", "vastai"} }

// CheckAvailability searches Vast.ai bundles for the cheapest matching on-demand or spot offer.
func (*VastAdapter) CheckAvailability(ctx context.Context, req GPUAvailabilityRequest, actx AdapterContext) (GPUAvailabilityResult, error) {
	apiKey, err := requireCredential(actx.Credentials, "VAST_API_KEY", "Vast.ai")
	if err != nil {
		return GPUAvailabilityResult{}, err
	}
	redact := resolveRedact(actx.Redact)
	query := vastGPUQuery(req.Chip)
	isSpot := req.Pricing == PricingSpot
	offerType := "ondemand"
	sortField := "dph_total"
	if isSpot {
		offerType = "bid"
		sortField = "min_bid"
	}
	body := map[string]any{
		"limit":    25,
		"type":     offerType,
		"verified": map[string]bool{"eq": true},
		"rentable": map[string]bool{"eq": true},
		"rented":   map[string]bool{"eq": false},
		"num_gpus": map[string]int{"eq": req.Count},
		"gpu_name": map[string][]string{"in": query.names},
		"order":    [][]string{{sortField, "asc"}},
	}
	if query.minRamMB != nil || query.maxRamMB != nil {
		ram := map[string]int{}
		if query.minRamMB != nil {
			ram["gte"] = *query.minRamMB
		}
		if query.maxRamMB != nil {
			ram["lte"] = *query.maxRamMB
		}
		body["gpu_ram"] = ram
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return GPUAvailabilityResult{}, fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, vastAPIBaseURL+"/api/v0/bundles", bytes.NewReader(encoded))
	if err != nil {
		return GPUAvailabilityResult{}, fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := performRequest(actx.HTTPClient, httpReq, "Vast.ai", redact)
	if err != nil {
		return GPUAvailabilityResult{}, err
	}
	var payload struct {
		Offers []vastOffer `json:"offers"`
	}
	if err := decodeJSONResponse(resp, "Vast.ai", redact, &payload); err != nil {
		return GPUAvailabilityResult{}, err
	}

	requestedRegion := strings.ToLower(strings.TrimSpace(req.Region))
	type matchedOffer struct {
		offer    vastOffer
		totalUSD float64
	}
	var matching []matchedOffer
	for _, offer := range payload.Offers {
		if offer.Rentable != nil && !*offer.Rentable {
			continue
		}
		if offer.NumGPUs != req.Count {
			continue
		}
		if !MatchesChipSlug(req.Chip, []string{offer.GPUName, vastOfferLabelWithRAM(offer)}) {
			continue
		}
		var geo string
		if offer.Geolocation != nil {
			geo = *offer.Geolocation
		}
		if requestedRegion != "" && !strings.Contains(strings.ToLower(geo), requestedRegion) {
			continue
		}
		rawPrice := offer.DPHTotal
		if isSpot {
			rawPrice = offer.MinBid
		}
		if rawPrice == nil || !isFinite(*rawPrice) || *rawPrice <= 0 {
			continue
		}
		matching = append(matching, matchedOffer{offer: offer, totalUSD: roundUSD(*rawPrice)})
	}
	slices.SortStableFunc(matching, func(a, b matchedOffer) int {
		return cmp.Compare(a.totalUSD, b.totalUSD)
	})
	if len(matching) == 0 {
		regionSuffix := ""
		if requestedRegion != "" {
			regionSuffix = fmt.Sprintf(" matching region %q", req.Region)
		}
		return GPUAvailabilityResult{
			Available: false,
			Reason:    fmt.Sprintf("no live %s capacity for %dx %s on Vast.ai%s", req.Pricing, req.Count, req.Chip, regionSuffix),
		}, nil
	}

	cheapest := matching[0]
	var geo string
	if cheapest.offer.Geolocation != nil {
		geo = *cheapest.offer.Geolocation
	}
	target := vastTarget{
		offerID:     cheapest.offer.ID,
		geolocation: geo,
	}
	if isSpot {
		target.bidPrice = floatPtr(cheapest.totalUSD)
	}
	return GPUAvailabilityResult{
		Available:     true,
		USDPerHour:    floatPtr(cheapest.totalUSD),
		USDPerGPUHour: floatPtr(roundUSD(cheapest.totalUSD / float64(req.Count))),
		Region:        geo,
		Target:        target,
	}, nil
}

// Launch registers the SSH key if supplied and accepts the selected Vast.ai ask.
func (a *VastAdapter) Launch(ctx context.Context, req GPUAdapterLaunchRequest, actx AdapterContext) (*GPUAdapterHandle, error) {
	apiKey, err := requireCredential(actx.Credentials, "VAST_API_KEY", "Vast.ai")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)

	target, ok := extractVastTarget(req.Target)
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
		target, ok = extractVastTarget(avail.Target)
		if !avail.Available || !ok {
			reason := avail.Reason
			if reason == "" {
				reason = fmt.Sprintf("No live capacity for %dx %s on Vast.ai.", req.Count, req.Chip)
			}
			return nil, errors.New(reason)
		}
	}

	if strings.TrimSpace(req.SSHPublicKey) != "" {
		if err := vastEnsureSSHKeyRegistered(ctx, req.SSHPublicKey, apiKey, actx); err != nil {
			return nil, err
		}
	}

	image := strings.TrimSpace(req.Image)
	if image == "" {
		image = vastDefaultImage
	}
	body := map[string]any{
		"image":        image,
		"runtype":      "ssh",
		"disk":         vastDefaultDisk,
		"target_state": "running",
	}
	if label := strings.TrimSpace(req.Name); label != "" {
		body["label"] = label
	}
	if req.Pricing == PricingSpot && target.bidPrice != nil {
		body["price"] = *target.bidPrice
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
	}
	endpoint := vastAPIBaseURL + "/api/v0/asks/" + encodeURIComponent(strconv.FormatInt(target.offerID, 10))
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(encoded))
	if err != nil {
		return nil, fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := performRequest(actx.HTTPClient, httpReq, "Vast.ai", redact)
	if err != nil {
		return nil, err
	}
	var created struct {
		Success     *bool        `json:"success"`
		NewContract flexStringID `json:"new_contract"`
		Msg         string       `json:"msg"`
	}
	if err := decodeJSONResponse(resp, "Vast.ai", redact, &created); err != nil {
		return nil, err
	}
	if (created.Success != nil && !*created.Success) || created.NewContract == "" {
		msg := created.Msg
		if msg == "" {
			msg = "missing new_contract"
		}
		return nil, fmt.Errorf("Vast.ai did not create an instance: %s", redact(msg))
	}
	return a.Get(ctx, string(created.NewContract), actx)
}

// Get fetches one Vast.ai instance by contract ID.
func (*VastAdapter) Get(ctx context.Context, providerID string, actx AdapterContext) (*GPUAdapterHandle, error) {
	apiKey, err := requireCredential(actx.Credentials, "VAST_API_KEY", "Vast.ai")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, vastAPIBaseURL+"/api/v0/instances/"+encodeURIComponent(providerID), nil)
	if err != nil {
		return nil, fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
	}
	httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := performRequest(actx.HTTPClient, httpReq, "Vast.ai", redact)
	if err != nil {
		return nil, err
	}
	var detail struct {
		Instances *vastInstance `json:"instances"`
	}
	if err := decodeJSONResponse(resp, "Vast.ai", redact, &detail); err != nil {
		return nil, err
	}
	if detail.Instances == nil || detail.Instances.ID == "" {
		return nil, fmt.Errorf("Vast.ai returned no instance details for id %q.", providerID)
	}
	return buildVastHandle(*detail.Instances, apiKey, actx), nil
}

// List returns Vast.ai instances across paginated GET /api/v1/instances responses.
func (*VastAdapter) List(ctx context.Context, actx AdapterContext) ([]AdapterGPUItem, error) {
	apiKey, err := requireCredential(actx.Credentials, "VAST_API_KEY", "Vast.ai")
	if err != nil {
		return nil, err
	}
	redact := resolveRedact(actx.Redact)
	results := make([]AdapterGPUItem, 0)
	seenTokens := make(map[string]bool)
	var afterToken string

	for {
		endpoint := vastAPIBaseURL + "/api/v1/instances"
		if afterToken != "" {
			endpoint += "?after_token=" + encodeURIComponent(afterToken)
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("Vast.ai request failed: %s", SanitizeError(err, redact))
		}
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
		resp, err := performRequest(actx.HTTPClient, httpReq, "Vast.ai", redact)
		if err != nil {
			return nil, err
		}
		var page struct {
			Instances []vastInstance `json:"instances"`
			NextToken *string        `json:"next_token"`
		}
		if err := decodeJSONResponse(resp, "Vast.ai", redact, &page); err != nil {
			return nil, err
		}
		for _, instance := range page.Instances {
			results = append(results, vastInstanceToItem(instance))
		}
		var next string
		if page.NextToken != nil {
			next = *page.NextToken
		}
		if next == "" || seenTokens[next] {
			break
		}
		seenTokens[next] = true
		afterToken = next
	}
	return results, nil
}

// Stop destroys a Vast.ai instance by contract ID.
func (*VastAdapter) Stop(ctx context.Context, providerID string, actx AdapterContext) error {
	apiKey, err := requireCredential(actx.Credentials, "VAST_API_KEY", "Vast.ai")
	if err != nil {
		return err
	}
	return vastDestroyInstance(ctx, providerID, apiKey, actx)
}
