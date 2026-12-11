package cevvo

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const missingCevvoKeyNotice = "CEVVO_API_KEY is not set; querying configured GPU provider APIs directly for live pricing."

var (
	privateKeyRe    = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	soldAsSplitRe   = regexp.MustCompile(`(?i)(?:[,;/|]|\band\b|\bor\b)`)
	soldAsRangeRe   = regexp.MustCompile(`(?i)^(\d+)\s*x?\s*[-–]\s*(\d+)\s*x?$`)
	soldAsExplicitX = regexp.MustCompile(`(?i)\b(\d+)\s*x\b`)
	soldAsPlainRe   = regexp.MustCompile(`(?i)^(\d+)\s*(?:gpus?|cards?|chips?)?$`)

	// ErrLaunchCancelled matches LaunchCancelledError via errors.Is.
	ErrLaunchCancelled = errors.New("Launch cancelled.")
)

// LaunchCancelledError is returned when the launch confirmation callback declines.
type LaunchCancelledError struct {
	Message string
}

// Error implements the error interface.
func (e *LaunchCancelledError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "Launch cancelled."
}

// Is allows errors.Is(err, ErrLaunchCancelled).
func (*LaunchCancelledError) Is(target error) bool {
	return target == ErrLaunchCancelled
}

// GPURouterOptions configures NewGPURouter.
type GPURouterOptions struct {
	Adapters    []GPUAdapter
	Prices      *PriceClient
	Credentials map[string]map[string]string
	Statuses    []ProviderStatus
	Policy      RoutingPolicy
	Prefer      []string
	Only        []string
	StatePath   string
	HTTPClient  *http.Client
	Redact      func(string) string
}

// ParseGPUID splits "<provider>:<providerId>" into normalized parts.
func ParseGPUID(id string) (provider, providerID string, err error) {
	trimmed := strings.TrimSpace(id)
	sep := strings.IndexByte(trimmed, ':')
	if sep <= 0 || sep == len(trimmed)-1 {
		return "", "", fmt.Errorf("Invalid GPU id %q. Expected format \"<provider>:<id>\".", id)
	}
	return strings.ToLower(trimmed[:sep]), trimmed[sep+1:], nil
}

// ParseSoldAsCounts parses an offer's sold_as value into sorted allowed GPU counts.
// It returns nil when the field is absent or imposes no discrete count restriction.
func ParseSoldAsCounts(soldAs any) []int {
	if soldAs == nil {
		return nil
	}
	counts := make(map[int]struct{})
	addInt := func(n int) {
		if n > 0 {
			counts[n] = struct{}{}
		}
	}
	var collect func(value any)
	collect = func(value any) {
		switch v := value.(type) {
		case nil:
			return
		case int:
			addInt(v)
		case int64:
			if v > 0 {
				addInt(int(v))
			}
		case float64:
			if isFinite(v) && v > 0 && math.Trunc(v) == v {
				addInt(int(v))
			}
		case json.Number:
			if n, err := v.Int64(); err == nil && n > 0 {
				addInt(int(n))
			}
		case []int:
			for _, item := range v {
				addInt(item)
			}
		case []int64:
			for _, item := range v {
				if item > 0 {
					addInt(int(item))
				}
			}
		case []float64:
			for _, item := range v {
				collect(item)
			}
		case []string:
			for _, item := range v {
				collect(item)
			}
		case []any:
			for _, item := range v {
				collect(item)
			}
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				return
			}
			for _, rawSegment := range soldAsSplitRe.Split(trimmed, -1) {
				segment := strings.TrimSpace(rawSegment)
				if segment == "" {
					continue
				}
				if m := soldAsRangeRe.FindStringSubmatch(segment); m != nil {
					low, err1 := strconv.Atoi(m[1])
					high, err2 := strconv.Atoi(m[2])
					if err1 == nil && err2 == nil && low >= 1 && high >= low && high <= 1024 {
						for n := low; n <= high; n++ {
							counts[n] = struct{}{}
						}
						continue
					}
				}
				if matches := soldAsExplicitX.FindAllStringSubmatch(segment, -1); len(matches) > 0 {
					for _, m := range matches {
						if n, err := strconv.Atoi(m[1]); err == nil {
							addInt(n)
						}
					}
					continue
				}
				if m := soldAsPlainRe.FindStringSubmatch(segment); m != nil {
					if n, err := strconv.Atoi(m[1]); err == nil {
						addInt(n)
					}
				}
			}
		}
	}
	collect(soldAs)
	if len(counts) == 0 {
		return nil
	}
	out := make([]int, 0, len(counts))
	for n := range counts {
		out = append(out, n)
	}
	sort.Ints(out)
	return out
}

// AssertPublicSSHKey rejects PEM/OpenSSH private key headers where a public key is expected.
func AssertPublicSSHKey(sshPublicKey string) error {
	if sshPublicKey != "" && privateKeyRe.MatchString(sshPublicKey) {
		return errors.New("Expected an SSH public key, not a private key.")
	}
	return nil
}

func offerMatchesAdapter(offer GPUOffer, adapter GPUAdapter) bool {
	aliases := make(map[string]bool)
	aliases[strings.ToLower(strings.TrimSpace(adapter.ID()))] = true
	for _, a := range adapter.CloudAliases() {
		aliases[strings.ToLower(strings.TrimSpace(a))] = true
	}
	for _, field := range []string{offer.Slug, offer.CloudSlug, offer.Cloud, offer.Provider} {
		if normalized := strings.ToLower(strings.TrimSpace(field)); normalized != "" && aliases[normalized] {
			return true
		}
	}
	return false
}

func offerUnitPrice(offer GPUOffer, pricing GPUPricingMode) *float64 {
	raw := offer.OnDemandUSD
	if pricing == PricingSpot {
		raw = offer.SpotUSD
	}
	if raw != nil && isFinite(*raw) && *raw >= 0 {
		return raw
	}
	return nil
}

func formatCounts(counts []int) string {
	parts := make([]string, len(counts))
	for i, c := range counts {
		parts[i] = fmt.Sprintf("%dx", c)
	}
	return strings.Join(parts, ", ")
}

func summarizeGPUCandidates(candidates []GPURouteCandidate) string {
	parts := make([]string, len(candidates))
	for i, c := range candidates {
		note := c.Reason
		if note == "" {
			note = c.Status
		}
		parts[i] = fmt.Sprintf("%s (%s)", c.Provider, note)
	}
	return strings.Join(parts, "; ")
}

// GPURouter selects a GPU cloud with live capacity and launches instances.
type GPURouter struct {
	Policy RoutingPolicy
	Prefer []string
	Only   []string

	adapters    []GPUAdapter
	adapterMap  map[string]GPUAdapter
	prices      *PriceClient
	credentials map[string]map[string]string
	statusMap   map[string]ProviderStatus
	statePath   string
	httpClient  *http.Client
	redact      func(string) string
}

// NewGPURouter constructs a GPURouter from options.
func NewGPURouter(opts GPURouterOptions) *GPURouter {
	adapters := slices.Clone(opts.Adapters)
	adapterMap := make(map[string]GPUAdapter, len(adapters))
	for _, a := range adapters {
		adapterMap[a.ID()] = a
	}
	statusMap := make(map[string]ProviderStatus, len(opts.Statuses))
	for _, s := range opts.Statuses {
		statusMap[string(s.Provider)] = s
	}
	policy := opts.Policy
	if policy == "" {
		policy = PolicyCheapest
	}
	prefer := normalizeProviderList(opts.Prefer)
	if prefer == nil {
		prefer = []string{}
	}
	return &GPURouter{
		Policy:      policy,
		Prefer:      prefer,
		Only:        normalizeProviderList(opts.Only),
		adapters:    adapters,
		adapterMap:  adapterMap,
		prices:      opts.Prices,
		credentials: opts.Credentials,
		statusMap:   statusMap,
		statePath:   opts.StatePath,
		httpClient:  resolveHTTPClient(opts.HTTPClient),
		redact:      resolveRedact(opts.Redact),
	}
}

// Launch picks the cheapest suitable GPU cloud with live capacity and boots a machine.
func (r *GPURouter) Launch(ctx context.Context, opts GPULaunchOptions) (*GPUMachine, error) {
	chip := strings.TrimSpace(opts.Chip)
	if chip == "" {
		return nil, errors.New("chip must be a non-empty string.")
	}
	count := 1
	if opts.Count != nil {
		count = *opts.Count
	}
	if count <= 0 {
		return nil, errors.New("count must be a positive integer.")
	}
	pricing := opts.Pricing
	if pricing == "" {
		pricing = PricingOnDemand
	}
	if pricing != PricingOnDemand && pricing != PricingSpot {
		return nil, errors.New(`pricing must be "on-demand" or "spot".`)
	}
	sshPublicKey := strings.TrimSpace(opts.SSHPublicKey)
	if err := AssertPublicSSHKey(sshPublicKey); err != nil {
		return nil, err
	}
	requestedProvider := strings.ToLower(strings.TrimSpace(opts.Provider))
	region := strings.TrimSpace(opts.Region)
	image := strings.TrimSpace(opts.Image)
	name := strings.TrimSpace(opts.Name)

	if requestedProvider != "" {
		if _, ok := r.adapterMap[requestedProvider]; !ok {
			supported := make([]string, len(r.adapters))
			for i, a := range r.adapters {
				supported[i] = a.ID()
			}
			return nil, fmt.Errorf("Unknown GPU provider %q. Supported providers: %s.", opts.Provider, strings.Join(supported, ", "))
		}
	}

	type preEntry struct {
		adapter      GPUAdapter
		candidateIdx int
		index        int
	}
	type readyEntry struct {
		adapter      GPUAdapter
		candidateIdx int
		index        int
		offer        *GPUOffer
		checked      bool
		target       any
	}

	candidates := make([]GPURouteCandidate, 0, len(r.adapters))
	var preEligible []preEntry

	for index, adapter := range r.adapters {
		cand := GPURouteCandidate{
			Provider:    adapter.ID(),
			Chip:        chip,
			Count:       count,
			Pricing:     pricing,
			PriceSource: "none",
			Status:      "candidate",
		}
		switch {
		case requestedProvider != "" && adapter.ID() != requestedProvider:
			cand.Status = "skipped"
			cand.Reason = fmt.Sprintf("excluded by provider %q", requestedProvider)
			candidates = append(candidates, cand)
		case requestedProvider == "" && r.Only != nil && !slices.Contains(r.Only, adapter.ID()):
			cand.Status = "skipped"
			cand.Reason = "excluded by only filter"
			candidates = append(candidates, cand)
		case !r.isConfigured(adapter.ID()):
			cand.Status = "skipped"
			cand.Reason = "no credentials configured"
			candidates = append(candidates, cand)
		default:
			candIdx := len(candidates)
			candidates = append(candidates, cand)
			preEligible = append(preEligible, preEntry{
				adapter:      adapter,
				candidateIdx: candIdx,
				index:        index,
			})
		}
	}

	if len(preEligible) == 0 {
		configuredCount := 0
		for _, a := range r.adapters {
			if r.isConfigured(a.ID()) {
				configuredCount++
			}
		}
		if configuredCount == 0 && requestedProvider == "" {
			if !r.prices.HasAPIKey() {
				return nil, errors.New(`No CEVVO_API_KEY or GPU provider keys are configured; set RUNPOD_API_KEY, LAMBDA_API_KEY, or VAST_API_KEY (and optionally CEVVO_API_KEY) or run "cevvo keys set <provider>".`)
			}
			return nil, errors.New(`No configured GPU providers; set RUNPOD_API_KEY, LAMBDA_API_KEY, or VAST_API_KEY or run "cevvo keys set <provider>".`)
		}
		return nil, fmt.Errorf("No suitable GPU provider available: %s.", summarizeGPUCandidates(candidates))
	}

	var detail *GPUDetailResponse
	useDirectPricing := !r.prices.HasAPIKey()
	if !useDirectPricing {
		fetched, err := r.prices.GPU(ctx, chip)
		if err != nil {
			var cevvoErr *CevvoError
			if errors.As(err, &cevvoErr) && cevvoErr.Status == 401 && cevvoErr.Code == "missing_api_key" {
				useDirectPricing = true
			} else {
				return nil, err
			}
		} else {
			detail = &fetched
		}
	}

	var ready []readyEntry
	var failures []string
	var notice string

	if useDirectPricing {
		notice = missingCevvoKeyNotice
		if opts.OnNotice != nil {
			opts.OnNotice(notice)
		}
		type probeOutcome struct {
			ready   *readyEntry
			status  string
			reason  string
			usdHour *float64
			usdGPU  *float64
			region  string
			failure string
		}
		outcomes := make([]probeOutcome, len(preEligible))
		var wg sync.WaitGroup
		for i, item := range preEligible {
			wg.Add(1)
			go func(slot int, entry preEntry) {
				defer wg.Done()
				checker, ok := entry.adapter.(GPUAvailabilityChecker)
				if !ok {
					outcomes[slot] = probeOutcome{
						status: "skipped",
						reason: "CEVVO_API_KEY is not set and provider API does not expose pricing",
					}
					return
				}
				avail, err := checker.CheckAvailability(ctx, GPUAvailabilityRequest{
					Chip:    chip,
					Count:   count,
					Pricing: pricing,
					Region:  region,
				}, r.adapterContext(entry.adapter.ID()))
				if err != nil {
					reason := SanitizeError(err, r.redact)
					outcomes[slot] = probeOutcome{
						status:  "failed",
						reason:  reason,
						failure: fmt.Sprintf("%s: %s", entry.adapter.ID(), reason),
					}
					return
				}
				if !avail.Available {
					reason := avail.Reason
					if reason == "" {
						reason = "no live capacity"
					}
					outcomes[slot] = probeOutcome{
						status: "skipped",
						reason: r.redact(reason),
					}
					return
				}
				if avail.USDPerHour == nil || !isFinite(*avail.USDPerHour) {
					outcomes[slot] = probeOutcome{
						status: "skipped",
						reason: "CEVVO_API_KEY is not set and provider API did not return a price",
					}
					return
				}
				total := roundUSD(*avail.USDPerHour)
				unit := roundUSD(total / float64(count))
				if avail.USDPerGPUHour != nil && isFinite(*avail.USDPerGPUHour) {
					unit = roundUSD(*avail.USDPerGPUHour)
				}
				outcomes[slot] = probeOutcome{
					status:  "candidate",
					usdHour: &total,
					usdGPU:  &unit,
					region:  avail.Region,
					ready: &readyEntry{
						adapter:      entry.adapter,
						candidateIdx: entry.candidateIdx,
						index:        entry.index,
						checked:      true,
						target:       avail.Target,
					},
				}
			}(i, item)
		}
		wg.Wait()

		for i, item := range preEligible {
			out := outcomes[i]
			cand := &candidates[item.candidateIdx]
			cand.Status = out.status
			cand.Reason = out.reason
			if out.failure != "" {
				failures = append(failures, out.failure)
			}
			if out.ready != nil {
				cand.USDPerHour = out.usdHour
				cand.USDPerGPUHour = out.usdGPU
				cand.PriceSource = "provider"
				if out.region != "" {
					cand.Region = out.region
				}
				ready = append(ready, *out.ready)
			}
		}

		if len(ready) == 0 {
			return nil, errors.New(r.redact(fmt.Sprintf(
				"CEVVO_API_KEY is not set and no configured GPU provider returned available pricing for %dx %s (%s): %s.",
				count, chip, pricing, summarizeGPUCandidates(candidates),
			)))
		}
	} else {
		var offers []GPUOffer
		if detail != nil {
			offers = detail.Offers
		}
		type pricedOffer struct {
			offer     GPUOffer
			unitPrice float64
			soldAs    []int
		}
		for _, item := range preEligible {
			cand := &candidates[item.candidateIdx]
			var providerOffers []GPUOffer
			for _, offer := range offers {
				if offerMatchesAdapter(offer, item.adapter) {
					providerOffers = append(providerOffers, offer)
				}
			}
			if len(providerOffers) == 0 {
				if requestedProvider == item.adapter.ID() {
					ready = append(ready, readyEntry{
						adapter:      item.adapter,
						candidateIdx: item.candidateIdx,
						index:        item.index,
						checked:      false,
					})
				} else {
					cand.Status = "skipped"
					cand.Reason = fmt.Sprintf("no offer for %q in /v1/gpus/%s", chip, chip)
				}
				continue
			}

			var priced []pricedOffer
			for _, offer := range providerOffers {
				unit := offerUnitPrice(offer, pricing)
				if unit == nil {
					continue
				}
				priced = append(priced, pricedOffer{
					offer:     offer,
					unitPrice: *unit,
					soldAs:    ParseSoldAsCounts(offer.SoldAs),
				})
			}
			if len(priced) == 0 {
				cand.Status = "skipped"
				cand.Reason = fmt.Sprintf("no %s offer listed in /v1/gpus/%s", pricing, chip)
				continue
			}

			var countMatches []pricedOffer
			for _, p := range priced {
				if p.soldAs == nil || slices.Contains(p.soldAs, count) {
					countMatches = append(countMatches, p)
				}
			}
			if len(countMatches) == 0 {
				allowedSet := make(map[int]struct{})
				for _, p := range priced {
					for _, c := range p.soldAs {
						allowedSet[c] = struct{}{}
					}
				}
				allowed := make([]int, 0, len(allowedSet))
				for c := range allowedSet {
					allowed = append(allowed, c)
				}
				sort.Ints(allowed)
				cand.SoldAs = allowed
				cand.Status = "skipped"
				cand.Reason = fmt.Sprintf("sold as %s only (requested %dx)", formatCounts(allowed), count)
				continue
			}

			var inStock []pricedOffer
			for _, p := range countMatches {
				if p.offer.InStock != nil && !*p.offer.InStock {
					continue
				}
				if p.offer.Available != nil && !*p.offer.Available {
					continue
				}
				inStock = append(inStock, p)
			}
			if len(inStock) == 0 {
				cand.Status = "skipped"
				cand.Reason = fmt.Sprintf("listed out of stock in /v1/gpus/%s", chip)
				continue
			}

			slices.SortStableFunc(inStock, func(a, b pricedOffer) int {
				return cmp.Compare(a.unitPrice, b.unitPrice)
			})
			best := inStock[0]
			cand.USDPerGPUHour = floatPtr(roundUSD(best.unitPrice))
			cand.USDPerHour = floatPtr(roundUSD(best.unitPrice * float64(count)))
			cand.PriceSource = "cevvo"
			if len(best.soldAs) > 0 {
				cand.SoldAs = best.soldAs
			}
			offerCopy := best.offer
			ready = append(ready, readyEntry{
				adapter:      item.adapter,
				candidateIdx: item.candidateIdx,
				index:        item.index,
				offer:        &offerCopy,
				checked:      false,
			})
		}

		if len(ready) == 0 {
			return nil, fmt.Errorf(
				"No suitable GPU provider available for %dx %s (%s): %s.",
				count, chip, pricing, summarizeGPUCandidates(candidates),
			)
		}
	}

	preferRank := func(provider string) int {
		if idx := slices.Index(r.Prefer, provider); idx != -1 {
			return idx
		}
		return math.MaxInt
	}
	priceRank := func(usd *float64) float64 {
		if usd == nil {
			return math.Inf(1)
		}
		return *usd
	}
	slices.SortStableFunc(ready, func(a, b readyEntry) int {
		ca := candidates[a.candidateIdx]
		cb := candidates[b.candidateIdx]
		if r.Policy == PolicyPrefer {
			if c := cmp.Compare(preferRank(a.adapter.ID()), preferRank(b.adapter.ID())); c != 0 {
				return c
			}
			if c := cmp.Compare(priceRank(ca.USDPerHour), priceRank(cb.USDPerHour)); c != 0 {
				return c
			}
			return cmp.Compare(a.index, b.index)
		}
		if c := cmp.Compare(priceRank(ca.USDPerHour), priceRank(cb.USDPerHour)); c != 0 {
			return c
		}
		if c := cmp.Compare(preferRank(a.adapter.ID()), preferRank(b.adapter.ID())); c != 0 {
			return c
		}
		return cmp.Compare(a.index, b.index)
	})

	attempt := 0
	for i := range ready {
		entry := &ready[i]
		adapter := entry.adapter
		candidate := &candidates[entry.candidateIdx]
		actx := r.adapterContext(adapter.ID())

		if !entry.checked {
			if checker, ok := adapter.(GPUAvailabilityChecker); ok {
				avail, err := checker.CheckAvailability(ctx, GPUAvailabilityRequest{
					Chip:    chip,
					Count:   count,
					Pricing: pricing,
					Region:  region,
					Offer:   entry.offer,
				}, actx)
				if err != nil {
					reason := SanitizeError(err, r.redact)
					candidate.Status = "failed"
					candidate.Reason = reason
					failures = append(failures, fmt.Sprintf("%s: %s", adapter.ID(), reason))
					continue
				}
				if !avail.Available {
					reason := avail.Reason
					if reason == "" {
						reason = "no live capacity"
					}
					candidate.Status = "skipped"
					candidate.Reason = r.redact(reason)
					continue
				}
				if avail.USDPerHour != nil && isFinite(*avail.USDPerHour) {
					total := roundUSD(*avail.USDPerHour)
					unit := roundUSD(total / float64(count))
					if avail.USDPerGPUHour != nil && isFinite(*avail.USDPerGPUHour) {
						unit = roundUSD(*avail.USDPerGPUHour)
					}
					candidate.USDPerHour = &total
					candidate.USDPerGPUHour = &unit
					candidate.PriceSource = "provider"
				}
				if avail.Region != "" {
					candidate.Region = avail.Region
				}
				entry.target = avail.Target
			}
		}

		if opts.Confirm != nil {
			attempt++
			approved, err := opts.Confirm(ctx, GPULaunchPlan{
				Provider:      adapter.ID(),
				Chip:          chip,
				Count:         count,
				Pricing:       pricing,
				USDPerHour:    cloneFloatPtr(candidate.USDPerHour),
				USDPerGPUHour: cloneFloatPtr(candidate.USDPerGPUHour),
				PriceSource:   candidate.PriceSource,
				Region:        candidate.Region,
				Attempt:       attempt,
			})
			if err != nil {
				return nil, errors.New(SanitizeError(err, r.redact))
			}
			if !approved {
				return nil, &LaunchCancelledError{Message: "Launch cancelled."}
			}
		}

		handle, err := adapter.Launch(ctx, GPUAdapterLaunchRequest{
			Chip:         chip,
			Count:        count,
			Pricing:      pricing,
			SSHPublicKey: sshPublicKey,
			Image:        image,
			Region:       region,
			Name:         name,
			Target:       entry.target,
		}, actx)
		if err != nil {
			reason := SanitizeError(err, r.redact)
			candidate.Status = "failed"
			candidate.Reason = reason
			failures = append(failures, fmt.Sprintf("%s: %s", adapter.ID(), reason))
			continue
		}

		finalCount := count
		if handle.Count != nil {
			finalCount = *handle.Count
		}
		finalUSD := cloneFloatPtr(candidate.USDPerHour)
		if handle.USDPerHour != nil && isFinite(*handle.USDPerHour) {
			finalUSD = floatPtr(roundUSD(*handle.USDPerHour))
		}
		finalUnitUSD := cloneFloatPtr(candidate.USDPerGPUHour)
		if finalUSD != nil && finalCount > 0 {
			finalUnitUSD = floatPtr(roundUSD(*finalUSD / float64(finalCount)))
		}
		finalRegion := handle.Region
		if finalRegion == "" {
			finalRegion = candidate.Region
		}
		finalImage := handle.Image
		if finalImage == "" {
			finalImage = image
		}
		finalChip := handle.Chip
		if finalChip == "" {
			finalChip = chip
		}
		finalPricing := handle.Pricing
		if finalPricing == "" {
			finalPricing = pricing
		}

		candidate.USDPerHour = cloneFloatPtr(finalUSD)
		candidate.USDPerGPUHour = cloneFloatPtr(finalUnitUSD)
		if finalRegion != "" {
			candidate.Region = finalRegion
		}
		candidate.Status = "selected"

		priceSource := "cevvo"
		if useDirectPricing {
			priceSource = "provider"
		}
		route := &GPURouteDecision{
			Policy:      r.Policy,
			PriceSource: priceSource,
			Notice:      notice,
			Requested: GPURouteRequested{
				Chip:     chip,
				Count:    count,
				Pricing:  pricing,
				Provider: requestedProvider,
				Region:   region,
			},
			Chosen:        adapter.ID(),
			USDPerHour:    cloneFloatPtr(finalUSD),
			USDPerGPUHour: cloneFloatPtr(finalUnitUSD),
			Candidates:    slices.Clone(candidates),
		}

		fullID := adapter.ID() + ":" + handle.ProviderID
		if r.statePath != "" {
			createdAt := handle.CreatedAt
			if createdAt == "" {
				createdAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
			}
			if err := recordGPUState(r.statePath, StoredGPUEntry{
				ID:            fullID,
				Provider:      adapter.ID(),
				ProviderID:    handle.ProviderID,
				Chip:          finalChip,
				Count:         intPtr(finalCount),
				Pricing:       finalPricing,
				Region:        finalRegion,
				Image:         finalImage,
				USDPerHour:    cloneFloatPtr(finalUSD),
				USDPerGPUHour: cloneFloatPtr(finalUnitUSD),
				CreatedAt:     createdAt,
			}); err != nil {
				return nil, errors.New(SanitizeError(err, r.redact))
			}
		}

		var regionPtr, imagePtr *string
		if finalRegion != "" {
			regionPtr = stringPtr(finalRegion)
		}
		if finalImage != "" {
			imagePtr = stringPtr(finalImage)
		}
		pricingCopy := finalPricing
		return r.wrapHandle(adapter.ID(), handle, gpuMachineMeta{
			chip:          stringPtr(finalChip),
			count:         intPtr(finalCount),
			pricing:       &pricingCopy,
			region:        regionPtr,
			image:         imagePtr,
			usdPerHour:    finalUSD,
			usdPerGPUHour: finalUnitUSD,
		}, route), nil
	}

	if len(failures) > 0 {
		return nil, errors.New(r.redact(fmt.Sprintf("All GPU providers failed (%s).", strings.Join(failures, "; "))))
	}
	return nil, errors.New(r.redact(fmt.Sprintf(
		"No GPU provider currently has capacity for %dx %s (%s): %s.",
		count, chip, pricing, summarizeGPUCandidates(candidates),
	)))
}

type gpuMachineMeta struct {
	chip          *string
	count         *int
	pricing       *GPUPricingMode
	region        *string
	image         *string
	usdPerHour    *float64
	usdPerGPUHour *float64
}

// Get fetches live status and SSH details for a GPU machine using "<provider>:<providerId>".
func (r *GPURouter) Get(ctx context.Context, id string) (*GPUMachine, error) {
	provider, providerID, err := ParseGPUID(id)
	if err != nil {
		return nil, err
	}
	adapter, err := r.requireConfiguredAdapter(provider)
	if err != nil {
		return nil, err
	}
	handle, err := adapter.Get(ctx, providerID, r.adapterContext(provider))
	if err != nil {
		return nil, err
	}
	var stored *StoredGPUEntry
	if r.statePath != "" {
		fullID := provider + ":" + providerID
		for _, entry := range ReadState(r.statePath).GPUs {
			if entry.ID == fullID {
				cp := entry
				stored = &cp
				break
			}
		}
	}

	pickStr := func(primary, fallback string) *string {
		if primary != "" {
			return stringPtr(primary)
		}
		if fallback != "" {
			return stringPtr(fallback)
		}
		return nil
	}
	var storedChip, storedRegion, storedImage string
	var storedPricing GPUPricingMode
	var storedCount *int
	var storedUSD, storedUnitUSD *float64
	if stored != nil {
		storedChip = stored.Chip
		storedRegion = stored.Region
		storedImage = stored.Image
		storedPricing = stored.Pricing
		storedCount = stored.Count
		storedUSD = stored.USDPerHour
		storedUnitUSD = stored.USDPerGPUHour
	}

	count := cloneIntPtr(handle.Count)
	if count == nil {
		count = cloneIntPtr(storedCount)
	}
	usdPerHour := cloneFloatPtr(handle.USDPerHour)
	if usdPerHour == nil {
		usdPerHour = cloneFloatPtr(storedUSD)
	}
	var usdPerGPUHour *float64
	if usdPerHour != nil && count != nil && *count > 0 {
		usdPerGPUHour = floatPtr(roundUSD(*usdPerHour / float64(*count)))
	} else {
		usdPerGPUHour = cloneFloatPtr(storedUnitUSD)
	}
	var pricingPtr *GPUPricingMode
	if handle.Pricing != "" {
		p := handle.Pricing
		pricingPtr = &p
	} else if storedPricing != "" {
		p := storedPricing
		pricingPtr = &p
	}

	return r.wrapHandle(provider, handle, gpuMachineMeta{
		chip:          pickStr(handle.Chip, storedChip),
		count:         count,
		pricing:       pricingPtr,
		region:        pickStr(handle.Region, storedRegion),
		image:         pickStr(handle.Image, storedImage),
		usdPerHour:    usdPerHour,
		usdPerGPUHour: usdPerGPUHour,
	}, nil), nil
}

// List returns GPU machines across all configured providers.
func (r *GPURouter) List(ctx context.Context) ([]GPUInfo, error) {
	var active []GPUAdapter
	for _, adapter := range r.adapters {
		if r.Only != nil && !slices.Contains(r.Only, adapter.ID()) {
			continue
		}
		if r.isConfigured(adapter.ID()) {
			active = append(active, adapter)
		}
	}
	if len(active) == 0 {
		return []GPUInfo{}, nil
	}

	storedByID := make(map[string]StoredGPUEntry)
	if r.statePath != "" {
		for _, entry := range ReadState(r.statePath).GPUs {
			storedByID[entry.ID] = entry
		}
	}

	perProvider := make([][]GPUInfo, len(active))
	errs := make([]error, len(active))
	var wg sync.WaitGroup
	for i, adapter := range active {
		wg.Add(1)
		go func(idx int, a GPUAdapter) {
			defer wg.Done()
			items, err := a.List(ctx, r.adapterContext(a.ID()))
			if err != nil {
				errs[idx] = err
				return
			}
			mapped := make([]GPUInfo, 0, len(items))
			for _, item := range items {
				fullID := a.ID() + ":" + item.ProviderID
				stored, hasStored := storedByID[fullID]
				count := cloneIntPtr(item.Count)
				if count == nil && hasStored {
					count = cloneIntPtr(stored.Count)
				}
				usdPerHour := cloneFloatPtr(item.USDPerHour)
				if usdPerHour == nil && hasStored {
					usdPerHour = cloneFloatPtr(stored.USDPerHour)
				}
				usdPerGPUHour := cloneFloatPtr(item.USDPerGPUHour)
				if usdPerGPUHour == nil {
					if usdPerHour != nil && count != nil && *count > 0 {
						usdPerGPUHour = floatPtr(roundUSD(*usdPerHour / float64(*count)))
					} else if hasStored {
						usdPerGPUHour = cloneFloatPtr(stored.USDPerGPUHour)
					}
				}
				info := GPUInfo{
					ID:            fullID,
					Provider:      a.ID(),
					ProviderID:    item.ProviderID,
					Status:        item.Status,
					Chip:          item.Chip,
					Count:         count,
					Pricing:       item.Pricing,
					Region:        item.Region,
					Image:         item.Image,
					USDPerHour:    usdPerHour,
					USDPerGPUHour: usdPerGPUHour,
					SSH:           item.SSH,
					CreatedAt:     item.CreatedAt,
				}
				if hasStored {
					if info.Chip == "" {
						info.Chip = stored.Chip
					}
					if info.Pricing == "" {
						info.Pricing = stored.Pricing
					}
					if info.Region == "" {
						info.Region = stored.Region
					}
					if info.Image == "" {
						info.Image = stored.Image
					}
					if info.CreatedAt == "" {
						info.CreatedAt = stored.CreatedAt
					}
				}
				mapped = append(mapped, info)
			}
			perProvider[idx] = mapped
		}(i, adapter)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	out := make([]GPUInfo, 0)
	for _, group := range perProvider {
		out = append(out, group...)
	}
	return out, nil
}

// Stop terminates a GPU machine by its "<provider>:<providerId>" identifier.
func (r *GPURouter) Stop(ctx context.Context, id string) error {
	provider, providerID, err := ParseGPUID(id)
	if err != nil {
		return err
	}
	adapter, err := r.requireConfiguredAdapter(provider)
	if err != nil {
		return err
	}
	if err := adapter.Stop(ctx, providerID, r.adapterContext(provider)); err != nil {
		return err
	}
	if r.statePath != "" {
		return removeGPUState(r.statePath, provider+":"+providerID)
	}
	return nil
}

// MarshalJSON serializes non-secret router configuration.
func (r *GPURouter) MarshalJSON() ([]byte, error) {
	providers := make([]string, len(r.adapters))
	for i, a := range r.adapters {
		providers[i] = a.ID()
	}
	return json.Marshal(struct {
		Policy    RoutingPolicy `json:"policy"`
		Prefer    []string      `json:"prefer"`
		Only      []string      `json:"only,omitempty"`
		Providers []string      `json:"providers"`
	}{
		Policy:    r.Policy,
		Prefer:    r.Prefer,
		Only:      r.Only,
		Providers: providers,
	})
}

// String formats non-secret router metadata.
func (r *GPURouter) String() string {
	return fmt.Sprintf("GPURouter{policy:%s, adapters:%d}", r.Policy, len(r.adapters))
}

// GoString prevents fmt %#v from displaying stored credentials.
func (r *GPURouter) GoString() string {
	return r.String()
}

func (r *GPURouter) isConfigured(provider string) bool {
	status, ok := r.statusMap[provider]
	if !ok {
		return true
	}
	return status.Configured
}

func (r *GPURouter) requireConfiguredAdapter(provider string) (GPUAdapter, error) {
	adapter, ok := r.adapterMap[provider]
	if !ok {
		supported := make([]string, len(r.adapters))
		for i, a := range r.adapters {
			supported[i] = a.ID()
		}
		return nil, fmt.Errorf("Unknown GPU provider %q. Supported providers: %s.", provider, strings.Join(supported, ", "))
	}
	if !r.isConfigured(provider) {
		return nil, fmt.Errorf("Provider %q has no credentials configured. Run \"cevvo keys set %s\".", provider, provider)
	}
	return adapter, nil
}

func (r *GPURouter) adapterContext(provider string) AdapterContext {
	creds := make(map[string]string)
	if src, ok := r.credentials[provider]; ok {
		maps.Copy(creds, src)
	}
	return AdapterContext{
		Credentials: creds,
		HTTPClient:  r.httpClient,
		Redact:      r.redact,
	}
}

func (r *GPURouter) wrapHandle(provider string, handle *GPUAdapterHandle, meta gpuMachineMeta, route *GPURouteDecision) *GPUMachine {
	fullID := provider + ":" + handle.ProviderID
	statePath := r.statePath
	return &GPUMachine{
		ID:            fullID,
		Provider:      provider,
		ProviderID:    handle.ProviderID,
		Chip:          meta.chip,
		Count:         meta.count,
		Pricing:       meta.pricing,
		Status:        handle.Status,
		Region:        meta.region,
		Image:         meta.image,
		USDPerHour:    cloneFloatPtr(meta.usdPerHour),
		USDPerGPUHour: cloneFloatPtr(meta.usdPerGPUHour),
		SSH:           handle.SSH,
		Route:         route,
		stopFn: func(ctx context.Context) error {
			if err := handle.Stop(ctx); err != nil {
				return err
			}
			if statePath != "" {
				return removeGPUState(statePath, fullID)
			}
			return nil
		},
	}
}
