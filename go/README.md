# cevvo (Go SDK and CLI)

Go SDK (`github.com/canestack/cevvo-sdk/go`) and static CLI (`cevvo`, alias `cvo`) for the Cevvo pricing API (`https://api.cevvo.ai/v1`) and bring-your-own-key routing across sandbox and GPU providers. Uses the Go standard library only.

## Install

Requires Go 1.23 or newer when building from source.

### Using `go install`

```bash
go install github.com/canestack/cevvo-sdk/go/cmd/cevvo@latest
```

To also install the short `cvo` name, copy or symlink the installed `cevvo` binary to `cvo` on your `PATH`. Both names behave the same.

### From release binaries

Download the archive for your platform (`darwin`, `linux`, or `windows` on `amd64` or `arm64`), named `cevvo_<os>_<arch>.tar.gz` (or `.zip` on Windows). Each archive contains both `cevvo` and `cvo`. Move either or both binaries onto your `PATH`.

### Add the SDK to a Go module

```bash
go get github.com/canestack/cevvo-sdk/go@latest
```

### Build a local static binary

```bash
CGO_ENABLED=0 go build -o bin/cvo ./cmd/cevvo
```

## Keys

Your keys stay on your machine. Explicit `Options` values override environment variables, which override `~/.cevvo/config.json` (written atomically with directory mode `0700` and file mode `0600`). Keys are never sent to Cevvo (except `CEVVO_API_KEY` for detail routes), printed, logged, or stored in `~/.cevvo/state.json`.

The Go CLI uses the same `~/.cevvo/config.json` and `~/.cevvo/state.json` layout as the TypeScript CLI, so both share saved keys and instance records. Outbound requests use `net/http` defaults and honour `HTTPS_PROXY`.

| Provider | Environment variables | Kind | Status |
|---|---|---|---|
| E2B | `E2B_API_KEY` (optional `E2B_DOMAIN`) | sandbox | supported |
| Daytona | `DAYTONA_API_KEY` (optional `DAYTONA_API_URL`) | sandbox | supported |
| Modal | `MODAL_TOKEN_ID`, `MODAL_TOKEN_SECRET` | sandbox | not supported in the Go CLI |
| RunPod | `RUNPOD_API_KEY` | GPU | supported (on-demand only) |
| Lambda | `LAMBDA_API_KEY` | GPU | supported (on-demand only) |
| Vast.ai | `VAST_API_KEY` | GPU | supported (on-demand and spot) |
| Cevvo | `CEVVO_API_KEY` (optional; required for GPU and model detail routes) | prices | supported |

Modal has no public REST API and uses gRPC, so Modal sandbox execution is omitted from this Go SDK and CLI. Use the TypeScript package if you need Modal sandboxes.

Save, remove, or inspect configured provider names:

```bash
cevvo keys set e2b
cevvo keys rm e2b
cevvo providers
```

## CLI examples

Check live prices (pass `--json` to any command for machine-readable output):

```bash
cvo prices sandboxes --kind agent-sandbox --limit 5
cvo prices gpus
cvo prices models --maker DeepSeek --json
```

Create and manage a sandbox:

```bash
cvo sandbox create --cpu 2 --mem 4 --timeout 30
cvo sandbox exec e2b:sbx_123 -- python -c 'print(2+2)'
cvo sandbox ls
cvo sandbox stop e2b:sbx_123
```

Launch and manage a GPU machine. When `CEVVO_API_KEY` is set, routing reads `GET /v1/gpus/{chip}`. Without `CEVVO_API_KEY`, the CLI prints a notice to stderr and queries each configured GPU provider directly for live pricing. Before launching, the CLI asks `Launch for $X/hr? [y/N]` unless you pass `--yes`.

```bash
cvo gpu launch --chip h100-sxm --count 1 --ssh-key ~/.ssh/id_ed25519.pub
cvo gpu launch --chip h100-sxm --spot --yes --json
cvo gpu ls
cvo gpu ssh runpod:pod_abc123
cvo gpu stop runpod:pod_abc123
```

## SDK examples

### Query prices

```go
package main

import (
	"context"
	"fmt"
	"log"

	cevvo "github.com/canestack/cevvo-sdk/go"
)

func main() {
	ctx := context.Background()
	cv, err := cevvo.New(cevvo.Options{})
	if err != nil {
		log.Fatal(err)
	}
	maxRate := 0.25
	sandboxes, err := cv.Prices.Sandboxes(ctx, cevvo.SandboxPriceQuery{
		Kind: "agent-sandbox",
		Max:  &maxRate,
	})
	if err != nil {
		log.Fatal(err)
	}
	gpus, err := cv.Prices.GPUs(ctx)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(len(sandboxes), len(gpus))
}
```

### Route and run a sandbox

```go
vcpu, mem, timeout := 2.0, 4.0, 30.0
cv, err := cevvo.New(cevvo.Options{
	Policy: cevvo.PolicyCheapest,
	Only:   []string{"e2b", "daytona"},
})
if err != nil {
	log.Fatal(err)
}
sb, err := cv.Sandboxes.Create(ctx, cevvo.SandboxCreateOptions{
	VCPU:           &vcpu,
	MemoryGiB:      &mem,
	TimeoutMinutes: &timeout,
})
if err != nil {
	log.Fatal(err)
}
defer sb.Stop(ctx)

if err := sb.Files.Write(ctx, "/tmp/hello.txt", "hi"); err != nil {
	log.Fatal(err)
}
res, err := sb.Exec(ctx, "cat /tmp/hello.txt", nil)
if err != nil {
	log.Fatal(err)
}
fmt.Println(sb.ID, cevvo.FormatUSD(sb.USDPerHour), res.Stdout, sb.Route.Candidates)
```

### Route and launch a GPU

```go
pubKey, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".ssh", "id_ed25519.pub"))
if err != nil {
	log.Fatal(err)
}
count := 1
cv, err := cevvo.New(cevvo.Options{
	Policy: cevvo.PolicyCheapest,
	Only:   []string{"runpod", "lambda", "vast"},
})
if err != nil {
	log.Fatal(err)
}
machine, err := cv.GPUs.Launch(ctx, cevvo.GPULaunchOptions{
	Chip:         "h100-sxm",
	Count:        &count,
	Pricing:      cevvo.PricingOnDemand,
	SSHPublicKey: string(pubKey),
})
if err != nil {
	log.Fatal(err)
}
defer machine.Stop(ctx)

fmt.Println(machine.ID, cevvo.FormatUSD(machine.USDPerHour), machine.SSH.Command)
```

## Tests

Run mocked unit tests with no provider keys:

```bash
go vet ./...
go test ./...
```

Live integration tests skip automatically unless the matching provider environment variable is set.
