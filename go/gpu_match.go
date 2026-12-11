package cevvo

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
)

type vastGPUSpec struct {
	names    []string
	minRamMB *int
	maxRamMB *int
}

var vastGPUMap = map[string]vastGPUSpec{
	"gb200-nvl72":  {names: []string{"GB200 NVL", "GB200_NVL", "GB200"}},
	"b300":         {names: []string{"B300"}},
	"b200":         {names: []string{"B200"}},
	"gh200":        {names: []string{"GH200 SXM", "GH200_SXM", "GH200"}},
	"h200":         {names: []string{"H200", "H200 SXM", "H200_SXM", "H200 NVL", "H200_NVL"}},
	"h100-sxm":     {names: []string{"H100 SXM", "H100_SXM"}},
	"h100-pcie":    {names: []string{"H100 PCIE", "H100_PCIE"}},
	"h100-nvl":     {names: []string{"H100 NVL", "H100_NVL"}},
	"a100-80-gb":   {names: []string{"A100 SXM4", "A100_SXM4", "A100 PCIE", "A100_PCIE"}, minRamMB: intPtr(75_000)},
	"a100-40-gb":   {names: []string{"A100 SXM4", "A100_SXM4", "A100 PCIE", "A100_PCIE"}, maxRamMB: intPtr(45_000)},
	"mi355x":       {names: []string{"MI355X"}},
	"mi325x":       {names: []string{"MI325X"}},
	"mi300x":       {names: []string{"MI300X"}},
	"l40s":         {names: []string{"L40S"}},
	"l40":          {names: []string{"L40"}},
	"l4":           {names: []string{"L4"}},
	"a40":          {names: []string{"A40"}},
	"a10g":         {names: []string{"A10G"}},
	"a10":          {names: []string{"A10"}},
	"rtx-pro-6000": {names: []string{"RTX PRO 6000", "RTX_PRO_6000", "RTX PRO 6000 WS", "RTX PRO 6000 S"}},
	"rtx-6000-ada": {names: []string{"RTX 6000Ada", "RTX_6000Ada", "RTX 6000 Ada"}},
	"rtx-a6000":    {names: []string{"RTX A6000", "RTX_A6000"}},
	"rtx-a5000":    {names: []string{"RTX A5000", "RTX_A5000"}},
	"rtx-a4000":    {names: []string{"RTX A4000", "RTX_A4000"}},
	"rtx-5090":     {names: []string{"RTX 5090", "RTX_5090"}},
	"rtx-4090":     {names: []string{"RTX 4090", "RTX_4090"}},
	"rtx-3090":     {names: []string{"RTX 3090", "RTX_3090"}},
	"v100":         {names: []string{"Tesla V100", "V100", "V100S"}},
	"t4":           {names: []string{"Tesla T4", "T4"}},
}

var (
	nonAlnumRe     = regexp.MustCompile(`[^a-z0-9]+`)
	dashUnderRe    = regexp.MustCompile(`[-_]+`)
	whitespaceRe   = regexp.MustCompile(`\s+`)
	reGB200        = regexp.MustCompile(`\bgb200\b`)
	reB300         = regexp.MustCompile(`\bb300\b`)
	reB200         = regexp.MustCompile(`\bb200\b`)
	reGH200        = regexp.MustCompile(`\bgh200\b`)
	reH200         = regexp.MustCompile(`\bh200\b`)
	reH100         = regexp.MustCompile(`\bh100\b`)
	reNVL          = regexp.MustCompile(`\bnvl\b`)
	rePCIe         = regexp.MustCompile(`\bpcie\b`)
	reSXM          = regexp.MustCompile(`\bsxm[45]?(?:gdr)?\b`)
	re80HBM3       = regexp.MustCompile(`\b80\s*gb?\s*hbm3\b`)
	reA100         = regexp.MustCompile(`\ba100\b`)
	re40GB         = regexp.MustCompile(`\b40\s*gb?\b`)
	re80GB         = regexp.MustCompile(`\b80\s*gb?\b`)
	reMI355X       = regexp.MustCompile(`\bmi355x\b`)
	reMI325X       = regexp.MustCompile(`\bmi325x\b`)
	reMI300X       = regexp.MustCompile(`\bmi300x\b`)
	reL40S         = regexp.MustCompile(`\bl40s\b`)
	reL40          = regexp.MustCompile(`\bl40\b`)
	reL4           = regexp.MustCompile(`\bl4\b`)
	reA40          = regexp.MustCompile(`\ba40\b`)
	reA10G         = regexp.MustCompile(`\ba10g\b`)
	reA10          = regexp.MustCompile(`\ba10\b`)
	reRTXPro6000   = regexp.MustCompile(`\brtx pro 6000\b`)
	re6000Ada      = regexp.MustCompile(`\b6000\s*ada\b`)
	reA6000        = regexp.MustCompile(`\ba6000\b`)
	reA5000        = regexp.MustCompile(`\ba5000\b`)
	reA4000        = regexp.MustCompile(`\ba4000\b`)
	re5090         = regexp.MustCompile(`\b5090\b`)
	re4090         = regexp.MustCompile(`\b4090\b`)
	re3090         = regexp.MustCompile(`\b3090\b`)
	reV100         = regexp.MustCompile(`\bv100s?\b`)
	reT4           = regexp.MustCompile(`\bt4\b`)
)

func roundUSD(value float64) float64 {
	return math.Round(value*1e6) / 1e6
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func normalizeTokens(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.TrimSpace(nonAlnumRe.ReplaceAllString(lower, " "))
}

// CanonicalChipSlug maps a Cevvo chip slug or provider hardware label onto a normalized slug.
func CanonicalChipSlug(raw string) string {
	s := normalizeTokens(raw)
	if s == "" {
		return ""
	}
	switch {
	case reGB200.MatchString(s):
		return "gb200-nvl72"
	case reB300.MatchString(s):
		return "b300"
	case reB200.MatchString(s):
		return "b200"
	case reGH200.MatchString(s):
		return "gh200"
	case reH200.MatchString(s):
		return "h200"
	case reH100.MatchString(s):
		if reNVL.MatchString(s) {
			return "h100-nvl"
		}
		if rePCIe.MatchString(s) {
			return "h100-pcie"
		}
		if reSXM.MatchString(s) || re80HBM3.MatchString(s) {
			return "h100-sxm"
		}
		return "h100"
	case reA100.MatchString(s):
		if re40GB.MatchString(s) {
			return "a100-40-gb"
		}
		if re80GB.MatchString(s) {
			return "a100-80-gb"
		}
		return "a100"
	case reMI355X.MatchString(s):
		return "mi355x"
	case reMI325X.MatchString(s):
		return "mi325x"
	case reMI300X.MatchString(s):
		return "mi300x"
	case reL40S.MatchString(s):
		return "l40s"
	case reL40.MatchString(s):
		return "l40"
	case reL4.MatchString(s):
		return "l4"
	case reA40.MatchString(s):
		return "a40"
	case reA10G.MatchString(s):
		return "a10g"
	case reA10.MatchString(s):
		return "a10"
	case reRTXPro6000.MatchString(s):
		return "rtx-pro-6000"
	case re6000Ada.MatchString(s):
		return "rtx-6000-ada"
	case reA6000.MatchString(s):
		return "rtx-a6000"
	case reA5000.MatchString(s):
		return "rtx-a5000"
	case reA4000.MatchString(s):
		return "rtx-a4000"
	case re5090.MatchString(s):
		return "rtx-5090"
	case re4090.MatchString(s):
		return "rtx-4090"
	case re3090.MatchString(s):
		return "rtx-3090"
	case reV100.MatchString(s):
		return "v100"
	case reT4.MatchString(s):
		return "t4"
	default:
		return ""
	}
}

// MatchesChipSlug reports whether requestedChip matches any provider hardware label.
func MatchesChipSlug(requestedChip string, candidates []string) bool {
	reqNorm := normalizeTokens(requestedChip)
	if reqNorm == "" {
		return false
	}
	reqCanon := CanonicalChipSlug(requestedChip)
	for _, raw := range candidates {
		if raw == "" {
			continue
		}
		if normalizeTokens(raw) == reqNorm {
			return true
		}
		if reqCanon != "" && CanonicalChipSlug(raw) == reqCanon {
			return true
		}
	}
	return false
}

func vastGPUQuery(chip string) vastGPUSpec {
	key := CanonicalChipSlug(chip)
	if key == "" {
		key = strings.ToLower(strings.TrimSpace(chip))
	}
	if mapped, ok := vastGPUMap[key]; ok {
		return vastGPUSpec{
			names:    slices.Clone(mapped.names),
			minRamMB: cloneIntPtr(mapped.minRamMB),
			maxRamMB: cloneIntPtr(mapped.maxRamMB),
		}
	}
	spaced := strings.ToUpper(dashUnderRe.ReplaceAllString(strings.TrimSpace(chip), " "))
	underscored := whitespaceRe.ReplaceAllString(spaced, "_")
	if spaced == underscored {
		return vastGPUSpec{names: []string{spaced}}
	}
	return vastGPUSpec{names: []string{spaced, underscored}}
}

func formatSSHInfo(user, host string, port int, explicitCommand string) *GPUSSHInfo {
	cleanUser := strings.TrimSpace(user)
	cleanHost := strings.TrimSpace(host)
	cleanPort := port
	if cleanPort <= 0 {
		cleanPort = 22
	}
	command := strings.TrimSpace(explicitCommand)
	if command == "" {
		if cleanPort == 22 {
			command = fmt.Sprintf("ssh %s@%s", cleanUser, cleanHost)
		} else {
			command = fmt.Sprintf("ssh -p %d %s@%s", cleanPort, cleanUser, cleanHost)
		}
	}
	return &GPUSSHInfo{
		Host:    cleanHost,
		Port:    cleanPort,
		User:    cleanUser,
		Command: command,
	}
}

func normalizeSSHPublicKey(publicKey string) string {
	trimmed := strings.TrimSpace(publicKey)
	parts := strings.Fields(trimmed)
	if len(parts) >= 2 {
		return parts[0] + " " + parts[1]
	}
	return trimmed
}

func encodeURIComponent(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		isAlphaNum := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		switch {
		case isAlphaNum || c == '-' || c == '_' || c == '.' || c == '!' || c == '~' || c == '*' || c == '\'' || c == '(' || c == ')':
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}
