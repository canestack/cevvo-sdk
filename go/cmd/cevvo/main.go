package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	cevvo "github.com/canestack/cevvo-sdk/go"
)

const helpText = `Usage:
  cevvo prices sandboxes [--kind K] [--max USD] [--limit N] [--json]
  cevvo prices gpus [CHIP] [--json]
  cevvo prices models [MODEL] [--maker M] [--limit N] [--json]
  cevvo providers [--json]
  cevvo keys set <provider> [--json]
  cevvo keys rm <provider> [--json]
  cevvo sandbox create [--cpu 2] [--mem 4] [--provider P] [--timeout 30] [--image IMG] [--need CAP] [--json]
  cevvo sandbox exec <id> -- <command...> [--json]
  cevvo sandbox ls [--json]
  cevvo sandbox stop <id> [--json]
  cevvo gpu launch --chip CHIP [--count 1] [--spot] [--provider P] [--region R] [--ssh-key PATH] [--image IMG] [--name NAME] [--yes] [--json]
  cevvo gpu ls [--json]
  cevvo gpu ssh <id> [--json]
  cevvo gpu stop <id> [--json]

Alias: cvo`

var booleanFlags = map[string]bool{
	"spot": true,
	"yes":  true,
}

type exitError struct {
	code int
}

func (e exitError) Error() string { return "" }

type cliRuntime struct {
	stdin     io.Reader
	stdinFile *os.File
	stdout    io.Writer
	stderr    io.Writer
	isTTY     bool
	env       map[string]string
	newClient func(env map[string]string) (*cevvo.Client, error)
}

type parsedArgs struct {
	positionals []string
	flags       map[string][]string
	boolFlags   map[string]bool
	json        bool
	help        bool
	afterDash   []string
}

func parseArgs(argv []string) (parsedArgs, error) {
	parsed := parsedArgs{
		flags:     make(map[string][]string),
		boolFlags: make(map[string]bool),
	}
	for i := 0; i < len(argv); i++ {
		token := argv[i]
		if token == "--" {
			parsed.afterDash = append(parsed.afterDash, argv[i+1:]...)
			break
		}
		if token == "--json" {
			parsed.json = true
			continue
		}
		if token == "--help" || token == "-h" {
			parsed.help = true
			continue
		}
		if token == "-y" {
			parsed.boolFlags["yes"] = true
			continue
		}
		if strings.HasPrefix(token, "--") {
			rest := token[2:]
			eq := strings.IndexByte(rest, '=')
			if eq == -1 && booleanFlags[rest] {
				parsed.boolFlags[rest] = true
				continue
			}
			var key, value string
			if eq != -1 {
				key = rest[:eq]
				value = rest[eq+1:]
			} else {
				key = rest
				if i+1 >= len(argv) || argv[i+1] == "--" || strings.HasPrefix(argv[i+1], "--") {
					return parsedArgs{}, fmt.Errorf("Flag \"--%s\" requires a value.", key)
				}
				value = argv[i+1]
				i++
			}
			parsed.flags[key] = append(parsed.flags[key], value)
			continue
		}
		parsed.positionals = append(parsed.positionals, token)
	}
	return parsed, nil
}

func assertAllowedFlags(parsed parsedArgs, allowed, allowedBool []string) error {
	for key := range parsed.flags {
		if !slices.Contains(allowed, key) {
			return fmt.Errorf("Unknown flag \"--%s\".", key)
		}
	}
	for key := range parsed.boolFlags {
		if !slices.Contains(allowedBool, key) {
			return fmt.Errorf("Unknown flag \"--%s\".", key)
		}
	}
	return nil
}

func lastFlag(flags map[string][]string, name string) (string, bool) {
	values := flags[name]
	if len(values) == 0 {
		return "", false
	}
	return values[len(values)-1], true
}

func parseNumberFlag(flags map[string][]string, name string) (*float64, error) {
	raw, ok := lastFlag(flags, name)
	if !ok {
		return nil, nil
	}
	trimmed := strings.TrimSpace(raw)
	value, err := strconv.ParseFloat(trimmed, 64)
	if trimmed == "" || err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return nil, fmt.Errorf("Flag \"--%s\" must be a valid number.", name)
	}
	return &value, nil
}

func parseLimitFlag(flags map[string][]string) (*int, error) {
	num, err := parseNumberFlag(flags, "limit")
	if err != nil || num == nil {
		return nil, err
	}
	if *num < 0 {
		return nil, errors.New("limit must be a non-negative number.")
	}
	v := int(math.Trunc(*num))
	return &v, nil
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func formatTable(headers []string, rows [][]string) string {
	widths := make([]int, len(headers))
	for col, h := range headers {
		widths[col] = utf8.RuneCountInString(h)
	}
	for _, row := range rows {
		for col := range headers {
			if col < len(row) {
				if n := utf8.RuneCountInString(row[col]); n > widths[col] {
					widths[col] = n
				}
			}
		}
	}
	renderRow := func(cols []string) string {
		parts := make([]string, len(headers))
		for idx := range headers {
			val := ""
			if idx < len(cols) {
				val = cols[idx]
			}
			pad := widths[idx] - utf8.RuneCountInString(val)
			if pad > 0 {
				parts[idx] = val + strings.Repeat(" ", pad)
			} else {
				parts[idx] = val
			}
		}
		return strings.TrimRight(strings.Join(parts, "  "), " ")
	}
	sep := make([]string, len(headers))
	for i, w := range widths {
		sep[i] = strings.Repeat("-", w)
	}
	lines := make([]string, 0, len(rows)+2)
	lines = append(lines, renderRow(headers), strings.Join(sep, "  "))
	for _, row := range rows {
		lines = append(lines, renderRow(row))
	}
	return strings.Join(lines, "\n")
}

func writeJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func compactJSON(value any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(value); err != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func printKeyValueRecord(w io.Writer, record map[string]any) {
	keys := make([]string, 0, len(record))
	for k := range record {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	rows := make([][]string, 0, len(keys))
	for _, k := range keys {
		raw := record[k]
		var formatted string
		switch v := raw.(type) {
		case nil:
			formatted = "-"
		case []any:
			formatted = fmt.Sprintf("%d item(s)", len(v))
		case map[string]any:
			formatted = compactJSON(v)
		case float64:
			formatted = formatFloat(v)
		default:
			formatted = fmt.Sprint(v)
		}
		rows = append(rows, []string{k, formatted})
	}
	_, _ = fmt.Fprintln(w, formatTable([]string{"FIELD", "VALUE"}, rows))
}

func derefOrDash(s *string) string {
	if s == nil {
		return "-"
	}
	return *s
}

type promptItem struct {
	envName  string
	optional bool
}

func collectPromptValues(rt cliRuntime, prompts []promptItem) (map[string]string, error) {
	values := make(map[string]string, len(prompts))
	if !rt.isTTY || rt.stdinFile == nil {
		raw, err := io.ReadAll(rt.stdin)
		if err != nil {
			return nil, err
		}
		normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
		lines := strings.Split(normalized, "\n")
		for i, item := range prompts {
			if i < len(lines) {
				if line := strings.TrimSpace(lines[i]); line != "" {
					values[item.envName] = line
				}
			}
		}
		return values, nil
	}

	reader := bufio.NewReader(rt.stdinFile)
	for _, item := range prompts {
		suffix := ""
		if item.optional {
			suffix = " (optional, press Enter to skip)"
		}
		answer, err := readHiddenLine(rt.stdinFile, reader, rt.stderr, item.envName+suffix+": ")
		if err != nil {
			return nil, err
		}
		if answer != "" {
			values[item.envName] = answer
		}
	}
	return values, nil
}

func readSSHPublicKeyFile(rawPath string, env map[string]string) (string, error) {
	expanded := rawPath
	if strings.HasPrefix(rawPath, "~/") {
		expanded = filepath.Join(cevvo.ResolveHomeDir(env), rawPath[2:])
	}
	resolved, err := filepath.Abs(expanded)
	if err != nil {
		return "", fmt.Errorf("Could not read SSH public key file at %s.", rawPath)
	}
	raw, err := os.ReadFile(resolved)
	if err != nil {
		return "", fmt.Errorf("Could not read SSH public key file at %s.", resolved)
	}
	content := strings.TrimSpace(string(raw))
	if content == "" {
		return "", fmt.Errorf("SSH public key file at %s is empty.", resolved)
	}
	if err := cevvo.AssertPublicSSHKey(content); err != nil {
		return "", err
	}
	return content, nil
}

func positional(parsed parsedArgs, idx int) string {
	if idx < len(parsed.positionals) {
		return parsed.positionals[idx]
	}
	return ""
}

func handlePrices(ctx context.Context, parsed parsedArgs, cv *cevvo.Client, rt cliRuntime) error {
	sub := positional(parsed, 1)
	switch sub {
	case "sandboxes":
		if err := assertAllowedFlags(parsed, []string{"kind", "max", "limit"}, nil); err != nil {
			return err
		}
		kind, _ := lastFlag(parsed.flags, "kind")
		maxVal, err := parseNumberFlag(parsed.flags, "max")
		if err != nil {
			return err
		}
		limit, err := parseLimitFlag(parsed.flags)
		if err != nil {
			return err
		}
		items, err := cv.Prices.Sandboxes(ctx, cevvo.SandboxPriceQuery{
			Kind:  kind,
			Max:   maxVal,
			Limit: limit,
		})
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, items)
		}
		if len(items) == 0 {
			_, _ = fmt.Fprintln(rt.stdout, "No matching sandboxes found.")
			return nil
		}
		rows := make([][]string, len(items))
		for i, s := range items {
			rows[i] = []string{
				s.Slug,
				s.Name,
				s.Category,
				cevvo.FormatUSD(s.Ref2CPU4GiBHourUSD),
				cevvo.FormatUSD(s.CPUUSDPerVCPUHour),
				cevvo.FormatUSD(s.RAMUSDPerGiBHour),
				s.PricingModel,
			}
		}
		_, _ = fmt.Fprintln(rt.stdout, formatTable([]string{"SLUG", "NAME", "CATEGORY", "2CPU/4GIB/H", "VCPU/H", "GIB/H", "MODEL"}, rows))
		return nil

	case "gpus":
		if err := assertAllowedFlags(parsed, nil, nil); err != nil {
			return err
		}
		if chip := positional(parsed, 2); chip != "" {
			detail, err := cv.Prices.GPU(ctx, chip)
			if err != nil {
				return err
			}
			if parsed.json {
				return writeJSON(rt.stdout, detail)
			}
			if len(detail.Offers) > 0 {
				rows := make([][]string, len(detail.Offers))
				for i, offer := range detail.Offers {
					cloud := offer.Cloud
					if cloud == "" {
						cloud = offer.Provider
					}
					if cloud == "" {
						cloud = "-"
					}
					rows[i] = []string{
						cloud,
						cevvo.FormatUSD(offer.OnDemandUSD),
						cevvo.FormatUSD(offer.SpotUSD),
					}
				}
				_, _ = fmt.Fprintln(rt.stdout, formatTable([]string{"CLOUD", "ON-DEMAND/H", "SPOT/H"}, rows))
				return nil
			}
			printKeyValueRecord(rt.stdout, detail.Fields)
			return nil
		}
		chips, err := cv.Prices.GPUs(ctx)
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, chips)
		}
		rows := make([][]string, len(chips))
		for i, g := range chips {
			onDemand := "-"
			if g.OnDemandLowUSD != nil {
				onDemand = fmt.Sprintf("%s (%s)", cevvo.FormatUSD(g.OnDemandLowUSD), derefOrDash(g.OnDemandLowCloud))
			}
			spot := "-"
			if g.SpotLowUSD != nil {
				spot = fmt.Sprintf("%s (%s)", cevvo.FormatUSD(g.SpotLowUSD), derefOrDash(g.SpotLowCloud))
			}
			rows[i] = []string{
				g.Slug,
				g.Name,
				g.Memory,
				strconv.Itoa(g.Clouds),
				onDemand,
				spot,
			}
		}
		_, _ = fmt.Fprintln(rt.stdout, formatTable([]string{"SLUG", "CHIP", "MEMORY", "CLOUDS", "ON-DEMAND LOW", "SPOT LOW"}, rows))
		return nil

	case "models":
		if err := assertAllowedFlags(parsed, []string{"maker", "limit"}, nil); err != nil {
			return err
		}
		if slug := positional(parsed, 2); slug != "" {
			detail, err := cv.Prices.Model(ctx, slug)
			if err != nil {
				return err
			}
			if parsed.json {
				return writeJSON(rt.stdout, detail)
			}
			printKeyValueRecord(rt.stdout, detail.Fields)
			return nil
		}
		maker, _ := lastFlag(parsed.flags, "maker")
		limit, err := parseLimitFlag(parsed.flags)
		if err != nil {
			return err
		}
		models, err := cv.Prices.Models(ctx, cevvo.ModelPriceQuery{
			Maker: maker,
			Limit: limit,
		})
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, models)
		}
		if len(models) == 0 {
			_, _ = fmt.Fprintln(rt.stdout, "No matching models found.")
			return nil
		}
		rows := make([][]string, len(models))
		for i, m := range models {
			rows[i] = []string{
				m.Slug,
				m.Maker,
				strconv.Itoa(m.Hosts),
				cevvo.FormatUSD(m.InputLowUSD),
				cevvo.FormatUSD(m.OutputAtLowUSD),
				derefOrDash(m.LowHost),
			}
		}
		_, _ = fmt.Fprintln(rt.stdout, formatTable([]string{"SLUG", "MAKER", "HOSTS", "INPUT/1M", "OUTPUT/1M", "LOW HOST"}, rows))
		return nil

	default:
		return errors.New(`Specify a price target: "sandboxes", "gpus", or "models".`)
	}
}

func handleProviders(parsed parsedArgs, cv *cevvo.Client, rt cliRuntime) error {
	if err := assertAllowedFlags(parsed, nil, nil); err != nil {
		return err
	}
	statuses := cv.Providers()
	if parsed.json {
		return writeJSON(rt.stdout, statuses)
	}
	rows := make([][]string, len(statuses))
	for i, status := range statuses {
		var label string
		switch {
		case !status.Supported && status.Note != "":
			label = status.Note
		case status.Configured:
			label = fmt.Sprintf("configured (%s)", status.Source)
		default:
			label = "no key"
		}
		vars := make([]string, 0, len(status.Variables)+len(status.OptionalVariables))
		vars = append(vars, status.Variables...)
		for _, opt := range status.OptionalVariables {
			vars = append(vars, opt+"?")
		}
		rows[i] = []string{
			string(status.Provider),
			string(status.Kind),
			label,
			strings.Join(vars, ", "),
		}
	}
	_, _ = fmt.Fprintln(rt.stdout, formatTable([]string{"PROVIDER", "KIND", "STATUS", "VARIABLES"}, rows))
	return nil
}

func handleKeys(parsed parsedArgs, rt cliRuntime) error {
	if err := assertAllowedFlags(parsed, nil, nil); err != nil {
		return err
	}
	action := positional(parsed, 1)
	provider := positional(parsed, 2)
	configPath := cevvo.DefaultConfigPath(rt.env)

	switch action {
	case "set":
		if provider == "" {
			return errors.New(`Specify a provider name, for example "cevvo keys set e2b".`)
		}
		spec, err := cevvo.GetProviderSpec(provider)
		if err != nil {
			return err
		}
		prompts := make([]promptItem, 0, len(spec.RequiredEnv)+len(spec.OptionalEnv))
		for _, envName := range spec.RequiredEnv {
			prompts = append(prompts, promptItem{envName: envName})
		}
		for _, envName := range spec.OptionalEnv {
			prompts = append(prompts, promptItem{envName: envName, optional: true})
		}
		values, err := collectPromptValues(rt, prompts)
		if err != nil {
			return err
		}
		result, err := cevvo.SetProviderKeys(string(spec.ID), values, configPath)
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, struct {
				Provider       cevvo.ProviderName `json:"provider"`
				SavedVariables []string           `json:"savedVariables"`
				ConfigPath     string             `json:"configPath"`
			}{
				Provider:       result.Provider,
				SavedVariables: result.SavedVariables,
				ConfigPath:     configPath,
			})
		}
		_, _ = fmt.Fprintf(rt.stdout, "Saved %s for %s in %s (mode 0600).\n", strings.Join(result.SavedVariables, ", "), result.Provider, configPath)
		return nil

	case "rm":
		if provider == "" {
			return errors.New(`Specify a provider name, for example "cevvo keys rm e2b".`)
		}
		result, err := cevvo.RemoveProviderKeys(provider, configPath)
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, result)
		}
		if !result.Removed {
			_, _ = fmt.Fprintf(rt.stdout, "No saved key found for %s.\n", result.Provider)
			return nil
		}
		_, _ = fmt.Fprintf(rt.stdout, "Removed %s for %s.\n", strings.Join(result.RemovedVariables, ", "), result.Provider)
		return nil

	default:
		return errors.New(`Specify a keys action: "set <provider>" or "rm <provider>".`)
	}
}

func handleSandbox(ctx context.Context, parsed parsedArgs, cv *cevvo.Client, rt cliRuntime) error {
	action := positional(parsed, 1)
	switch action {
	case "create":
		if err := assertAllowedFlags(parsed, []string{"cpu", "mem", "provider", "timeout", "image", "need", "needs"}, nil); err != nil {
			return err
		}
		vcpu, err := parseNumberFlag(parsed.flags, "cpu")
		if err != nil {
			return err
		}
		mem, err := parseNumberFlag(parsed.flags, "mem")
		if err != nil {
			return err
		}
		timeout, err := parseNumberFlag(parsed.flags, "timeout")
		if err != nil {
			return err
		}
		provider, _ := lastFlag(parsed.flags, "provider")
		image, _ := lastFlag(parsed.flags, "image")
		var needs []string
		for _, item := range parsed.flags["need"] {
			if t := strings.TrimSpace(item); t != "" {
				needs = append(needs, t)
			}
		}
		for _, raw := range parsed.flags["needs"] {
			for _, item := range strings.Split(raw, ",") {
				if t := strings.TrimSpace(item); t != "" {
					needs = append(needs, t)
				}
			}
		}
		sb, err := cv.Sandboxes.Create(ctx, cevvo.SandboxCreateOptions{
			VCPU:           vcpu,
			MemoryGiB:      mem,
			TimeoutMinutes: timeout,
			Provider:       provider,
			Image:          image,
			Needs:          needs,
		})
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, sb)
		}
		_, _ = fmt.Fprintf(rt.stdout, "Created %s on %s (%s/h).\n", sb.ID, sb.Provider, cevvo.FormatUSD(sb.USDPerHour))
		if sb.Route != nil && len(sb.Route.Candidates) > 0 {
			rows := make([][]string, len(sb.Route.Candidates))
			for i, c := range sb.Route.Candidates {
				rows[i] = []string{
					c.Provider,
					fmt.Sprintf("%s vCPU / %s GiB", formatFloat(c.BilledVCPU), formatFloat(c.BilledMemoryGiB)),
					cevvo.FormatUSD(c.USDPerHour),
					c.Status,
					c.Reason,
				}
			}
			_, _ = fmt.Fprintln(rt.stdout, formatTable([]string{"PROVIDER", "SIZE", "USD/H", "STATUS", "NOTE"}, rows))
		}
		return nil

	case "exec":
		if err := assertAllowedFlags(parsed, []string{"cwd", "timeout"}, nil); err != nil {
			return err
		}
		id := positional(parsed, 2)
		if id == "" {
			return errors.New(`Specify a sandbox id, for example "cevvo sandbox exec e2b:id -- ls".`)
		}
		parts := parsed.afterDash
		if len(parts) == 0 && len(parsed.positionals) > 3 {
			parts = parsed.positionals[3:]
		}
		command := strings.TrimSpace(strings.Join(parts, " "))
		if command == "" {
			return errors.New(`Specify a command to run, for example "cevvo sandbox exec e2b:id -- ls".`)
		}
		cwd, _ := lastFlag(parsed.flags, "cwd")
		timeoutSec, err := parseNumberFlag(parsed.flags, "timeout")
		if err != nil {
			return err
		}
		sb, err := cv.Sandboxes.Get(ctx, id)
		if err != nil {
			return err
		}
		result, err := sb.Exec(ctx, command, &cevvo.ExecOptions{
			Cwd:            cwd,
			TimeoutSeconds: timeoutSec,
		})
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, result)
		}
		if result.Stdout != "" {
			_, _ = io.WriteString(rt.stdout, result.Stdout)
		}
		if result.Stderr != "" {
			_, _ = io.WriteString(rt.stderr, result.Stderr)
		}
		if result.ExitCode != 0 {
			return exitError{code: result.ExitCode}
		}
		return nil

	case "ls":
		if err := assertAllowedFlags(parsed, nil, nil); err != nil {
			return err
		}
		list, err := cv.Sandboxes.List(ctx)
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, list)
		}
		if len(list) == 0 {
			_, _ = fmt.Fprintln(rt.stdout, "No running sandboxes found.")
			return nil
		}
		rows := make([][]string, len(list))
		for i, item := range list {
			size := "-"
			if item.VCPU != nil && item.MemoryGiB != nil {
				size = fmt.Sprintf("%s vCPU / %s GiB", formatFloat(*item.VCPU), formatFloat(*item.MemoryGiB))
			}
			image := item.Image
			if image == "" {
				image = "-"
			}
			rows[i] = []string{
				item.ID,
				item.Provider,
				item.Status,
				size,
				cevvo.FormatUSD(item.USDPerHour),
				image,
			}
		}
		_, _ = fmt.Fprintln(rt.stdout, formatTable([]string{"ID", "PROVIDER", "STATUS", "SIZE", "USD/H", "IMAGE"}, rows))
		return nil

	case "stop":
		if err := assertAllowedFlags(parsed, nil, nil); err != nil {
			return err
		}
		id := positional(parsed, 2)
		if id == "" {
			return errors.New(`Specify a sandbox id, for example "cevvo sandbox stop e2b:id".`)
		}
		if err := cv.Sandboxes.Stop(ctx, id); err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, map[string]any{"id": id, "stopped": true})
		}
		_, _ = fmt.Fprintf(rt.stdout, "Stopped %s.\n", id)
		return nil

	default:
		return errors.New(`Specify a sandbox action: "create", "exec", "ls", or "stop".`)
	}
}

func handleGPU(ctx context.Context, parsed parsedArgs, cv *cevvo.Client, rt cliRuntime) error {
	action := positional(parsed, 1)
	switch action {
	case "launch":
		if err := assertAllowedFlags(
			parsed,
			[]string{"chip", "count", "provider", "region", "ssh-key", "image", "name"},
			[]string{"spot", "yes"},
		); err != nil {
			return err
		}
		chipRaw, _ := lastFlag(parsed.flags, "chip")
		chip := strings.TrimSpace(chipRaw)
		if chip == "" {
			return errors.New(`Specify a GPU chip, for example "cevvo gpu launch --chip h100-sxm".`)
		}
		countNum, err := parseNumberFlag(parsed.flags, "count")
		if err != nil {
			return err
		}
		var countPtr *int
		if countNum != nil {
			if math.Trunc(*countNum) != *countNum || *countNum <= 0 {
				return errors.New("count must be a positive integer.")
			}
			c := int(*countNum)
			countPtr = &c
		}
		pricing := cevvo.PricingOnDemand
		if parsed.boolFlags["spot"] {
			pricing = cevvo.PricingSpot
		}
		autoYes := parsed.boolFlags["yes"]
		provider, _ := lastFlag(parsed.flags, "provider")
		region, _ := lastFlag(parsed.flags, "region")
		image, _ := lastFlag(parsed.flags, "image")
		name, _ := lastFlag(parsed.flags, "name")
		var sshPublicKey string
		if sshKeyPath, ok := lastFlag(parsed.flags, "ssh-key"); ok && sshKeyPath != "" {
			key, err := readSSHPublicKeyFile(sshKeyPath, rt.env)
			if err != nil {
				return err
			}
			sshPublicKey = key
		}

		promptStream := rt.stdout
		if parsed.json {
			promptStream = rt.stderr
		}
		reader := bufio.NewReader(rt.stdin)

		gpu, err := cv.GPUs.Launch(ctx, cevvo.GPULaunchOptions{
			Chip:         chip,
			Count:        countPtr,
			Pricing:      pricing,
			Provider:     provider,
			Region:       region,
			Image:        image,
			Name:         name,
			SSHPublicKey: sshPublicKey,
			OnNotice: func(message string) {
				_, _ = fmt.Fprintln(rt.stderr, message)
			},
			Confirm: func(_ context.Context, plan cevvo.GPULaunchPlan) (bool, error) {
				priceLabel := "unknown hourly price"
				if plan.USDPerHour != nil {
					priceLabel = cevvo.FormatUSD(plan.USDPerHour) + "/hr"
				}
				regionNote := ""
				if plan.Region != "" {
					regionNote = " in " + plan.Region
				}
				if !parsed.json || !autoYes {
					_, _ = fmt.Fprintf(
						promptStream,
						"Chosen cloud: %s (%dx %s, %s%s) at %s.\n",
						plan.Provider, plan.Count, plan.Chip, plan.Pricing, regionNote, priceLabel,
					)
				}
				if autoYes {
					return true, nil
				}
				prompt := "Launch with unknown hourly price? [y/N] "
				if plan.USDPerHour != nil {
					prompt = fmt.Sprintf("Launch for %s/hr? [y/N] ", cevvo.FormatUSD(plan.USDPerHour))
				}
				_, _ = io.WriteString(promptStream, prompt)
				line, readErr := reader.ReadString('\n')
				if readErr != nil && !errors.Is(readErr, io.EOF) {
					return false, nil
				}
				answer := strings.ToLower(strings.TrimSpace(line))
				return answer == "y" || answer == "yes", nil
			},
		})
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, gpu)
		}
		shownCount := 1
		if gpu.Count != nil {
			shownCount = *gpu.Count
		} else if countPtr != nil {
			shownCount = *countPtr
		}
		shownChip := chip
		if gpu.Chip != nil && *gpu.Chip != "" {
			shownChip = *gpu.Chip
		}
		_, _ = fmt.Fprintf(
			rt.stdout,
			"Launched %s on %s (%dx %s, %s/hr, status: %s).\n",
			gpu.ID, gpu.Provider, shownCount, shownChip, cevvo.FormatUSD(gpu.USDPerHour), gpu.Status,
		)
		if gpu.SSH != nil {
			_, _ = fmt.Fprintf(rt.stdout, "SSH: %s\n", gpu.SSH.Command)
		}
		if gpu.Route != nil && len(gpu.Route.Candidates) > 0 {
			rows := make([][]string, len(gpu.Route.Candidates))
			for i, c := range gpu.Route.Candidates {
				rows[i] = []string{
					c.Provider,
					fmt.Sprintf("%dx %s (%s)", c.Count, c.Chip, c.Pricing),
					cevvo.FormatUSD(c.USDPerHour),
					c.Status,
					c.Reason,
				}
			}
			_, _ = fmt.Fprintln(rt.stdout, formatTable([]string{"PROVIDER", "GPU", "USD/H", "STATUS", "NOTE"}, rows))
		}
		return nil

	case "ls":
		if err := assertAllowedFlags(parsed, nil, nil); err != nil {
			return err
		}
		list, err := cv.GPUs.List(ctx)
		if err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, list)
		}
		if len(list) == 0 {
			_, _ = fmt.Fprintln(rt.stdout, "No GPU machines found.")
			return nil
		}
		rows := make([][]string, len(list))
		for i, item := range list {
			gpuLabel := "-"
			if item.Count != nil && item.Chip != "" {
				gpuLabel = fmt.Sprintf("%dx %s", *item.Count, item.Chip)
			} else if item.Chip != "" {
				gpuLabel = item.Chip
			}
			region := item.Region
			if region == "" {
				region = "-"
			}
			sshCmd := "-"
			if item.SSH != nil && item.SSH.Command != "" {
				sshCmd = item.SSH.Command
			}
			rows[i] = []string{
				item.ID,
				item.Provider,
				item.Status,
				gpuLabel,
				cevvo.FormatUSD(item.USDPerHour),
				region,
				sshCmd,
			}
		}
		_, _ = fmt.Fprintln(rt.stdout, formatTable([]string{"ID", "PROVIDER", "STATUS", "GPU", "USD/H", "REGION", "SSH"}, rows))
		return nil

	case "ssh":
		if err := assertAllowedFlags(parsed, nil, nil); err != nil {
			return err
		}
		id := positional(parsed, 2)
		if id == "" {
			return errors.New(`Specify a GPU id, for example "cevvo gpu ssh runpod:id".`)
		}
		gpu, err := cv.GPUs.Get(ctx, id)
		if err != nil {
			return err
		}
		if gpu.SSH == nil {
			return fmt.Errorf("SSH details are not ready yet for %s (status: %s).", gpu.ID, gpu.Status)
		}
		if parsed.json {
			return writeJSON(rt.stdout, struct {
				ID       string `json:"id"`
				Provider string `json:"provider"`
				Status   string `json:"status"`
				Host     string `json:"host"`
				Port     int    `json:"port"`
				User     string `json:"user"`
				Command  string `json:"command"`
			}{
				ID:       gpu.ID,
				Provider: gpu.Provider,
				Status:   gpu.Status,
				Host:     gpu.SSH.Host,
				Port:     gpu.SSH.Port,
				User:     gpu.SSH.User,
				Command:  gpu.SSH.Command,
			})
		}
		_, _ = fmt.Fprintln(rt.stdout, gpu.SSH.Command)
		return nil

	case "stop":
		if err := assertAllowedFlags(parsed, nil, nil); err != nil {
			return err
		}
		id := positional(parsed, 2)
		if id == "" {
			return errors.New(`Specify a GPU id, for example "cevvo gpu stop runpod:id".`)
		}
		if err := cv.GPUs.Stop(ctx, id); err != nil {
			return err
		}
		if parsed.json {
			return writeJSON(rt.stdout, map[string]any{"id": id, "stopped": true})
		}
		_, _ = fmt.Fprintf(rt.stdout, "Stopped %s.\n", id)
		return nil

	default:
		return errors.New(`Specify a gpu action: "launch", "ls", "ssh", or "stop".`)
	}
}

func dispatch(ctx context.Context, argv []string, rt cliRuntime) error {
	parsed, err := parseArgs(argv)
	if err != nil {
		return err
	}
	command := positional(parsed, 0)
	if parsed.help || command == "" || command == "help" {
		_, _ = fmt.Fprintln(rt.stdout, helpText)
		return nil
	}
	if command == "keys" {
		return handleKeys(parsed, rt)
	}
	cv, err := rt.newClient(rt.env)
	if err != nil {
		return err
	}
	switch command {
	case "prices":
		return handlePrices(ctx, parsed, cv, rt)
	case "providers":
		return handleProviders(parsed, cv, rt)
	case "sandbox":
		return handleSandbox(ctx, parsed, cv, rt)
	case "gpu":
		return handleGPU(ctx, parsed, cv, rt)
	default:
		return fmt.Errorf("Unknown command %q. Run \"cevvo --help\" for usage.", command)
	}
}

func run(ctx context.Context, argv []string, rt cliRuntime) int {
	err := dispatch(ctx, argv, rt)
	if err == nil {
		return 0
	}
	var codeErr exitError
	if errors.As(err, &codeErr) {
		return codeErr.code
	}
	redact := cevvo.NewRedactor(cevvo.CollectKnownSecrets(rt.env, ""))
	line := strings.Join(strings.Fields(cevvo.SanitizeError(err, redact)), " ")
	if line != "" {
		last := line[len(line)-1]
		if last != '.' && last != '!' && last != '?' {
			line += "."
		}
	}
	_, _ = fmt.Fprintln(rt.stderr, line)
	return 1
}

func envMapFromOS() map[string]string {
	entries := os.Environ()
	env := make(map[string]string, len(entries))
	for _, entry := range entries {
		if k, v, ok := strings.Cut(entry, "="); ok {
			env[k] = v
		}
	}
	return env
}

func fileIsTTY(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}

func main() {
	rt := cliRuntime{
		stdin:     os.Stdin,
		stdinFile: os.Stdin,
		stdout:    os.Stdout,
		stderr:    os.Stderr,
		isTTY:     fileIsTTY(os.Stdin),
		env:       envMapFromOS(),
		newClient: func(env map[string]string) (*cevvo.Client, error) {
			return cevvo.New(cevvo.Options{Env: env})
		},
	}
	os.Exit(run(context.Background(), os.Args[1:], rt))
}
