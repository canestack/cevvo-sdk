# cevvo (Python)

Python SDK (`Cevvo` and `AsyncCevvo`) and CLI (`cevvo`, alias `cvo`) for Cevvo pricing data (`https://api.cevvo.ai/v1`) and multi-provider sandbox and GPU routing using your own provider keys.

## Install

Requires Python 3.10 or newer.

```bash
pip install cevvo
```

Install the CLI globally with `pipx` to get both `cevvo` and `cvo`:

```bash
pipx install cevvo
```

If you plan to run sandboxes on Modal, install the `modal` extra (Modal communicates over gRPC rather than a public REST API):

```bash
pip install "cevvo[modal]"
```

## Keys

Your keys stay on your machine. Environment variables override `~/.cevvo/config.json`, which uses file mode `0600` and shares its format (and `~/.cevvo/state.json`) with the TypeScript CLI.

Keys are sent only to their own provider API (and `CEVVO_API_KEY` only to Cevvo). They are redacted from error messages and omitted from `providers()`, `repr()`, `to_dict()`, CLI output, and `~/.cevvo/state.json`.

| Provider | Environment variables | Kind |
|---|---|---|
| E2B | `E2B_API_KEY` (optional `E2B_DOMAIN`) | sandbox |
| Daytona | `DAYTONA_API_KEY` (optional `DAYTONA_API_URL`) | sandbox |
| Modal | `MODAL_TOKEN_ID`, `MODAL_TOKEN_SECRET` | sandbox |
| RunPod | `RUNPOD_API_KEY` | GPU |
| Lambda | `LAMBDA_API_KEY` | GPU |
| Vast.ai | `VAST_API_KEY` | GPU |
| Cevvo | `CEVVO_API_KEY` (optional; required for GPU and model detail routes) | prices |

Manage saved keys interactively with hidden input:

```bash
cevvo keys set e2b
cevvo keys rm e2b
cevvo providers
```

## SDK examples (sync)

Query live prices (cached in memory for 600 seconds by default):

```python
from cevvo import Cevvo

with Cevvo() as cv:
    sandboxes = cv.prices.sandboxes(kind="agent-sandbox", max=0.25, limit=5)
    gpus = cv.prices.gpus()
    models = cv.prices.models(maker="DeepSeek")
    print(len(sandboxes), len(gpus), len(models))
```

Create and run a sandbox using a context manager so it stops on exit:

```python
from cevvo import Cevvo

with Cevvo(policy="cheapest", only=["e2b", "daytona", "modal"]) as cv:
    with cv.sandboxes.create(vcpu=2, memory_gib=4, timeout_minutes=30) as sb:
        sb.files.write("/tmp/hello.txt", "hi")
        result = sb.exec("cat /tmp/hello.txt")
        print(sb.id, sb.usd_per_hour, result.stdout, sb.route.candidates if sb.route else [])
```

Launch a GPU machine and terminate it when leaving the block:

```python
from pathlib import Path
from cevvo import Cevvo

ssh_key = (Path.home() / ".ssh" / "id_ed25519.pub").read_text(encoding="utf-8")

with Cevvo(policy="cheapest", only=["runpod", "lambda", "vast"]) as cv:
    with cv.gpus.launch(chip="h100-sxm", count=1, pricing="on-demand", ssh_public_key=ssh_key) as gpu:
        print(gpu.id, gpu.usd_per_hour, gpu.ssh.command if gpu.ssh else None)
```

## SDK example (async)

`AsyncCevvo` mirrors the synchronous API with `httpx.AsyncClient` and Modal's `.aio` interface:

```python
import asyncio
from cevvo import AsyncCevvo

async def main() -> None:
    async with AsyncCevvo(policy="cheapest") as cv:
        sandboxes = await cv.prices.sandboxes(kind="agent-sandbox", limit=3)
        print([s["slug"] for s in sandboxes])

        async with await cv.sandboxes.create(vcpu=2, memory_gib=4) as sb:
            await sb.files.write("/tmp/hello.txt", "hi")
            print(await sb.files.read("/tmp/hello.txt"))
            res = await sb.exec("echo ok")
            print(res.stdout)

asyncio.run(main())
```

## CLI examples

Every command prints plain tables by default and accepts `--json`.

```bash
cvo prices sandboxes --kind agent-sandbox --limit 5
cvo prices gpus
cvo prices models --maker DeepSeek --json
cvo providers

cvo sandbox create --cpu 2 --mem 4 --timeout 30
cvo sandbox exec e2b:sbx_123 -- python -c "print(2 + 2)"
cvo sandbox ls
cvo sandbox stop e2b:sbx_123

cvo gpu launch --chip h100-sxm --count 1 --ssh-key ~/.ssh/id_ed25519.pub
cvo gpu launch --chip h100-sxm --spot --yes --json
cvo gpu ls
cvo gpu ssh runpod:pod_123
cvo gpu stop runpod:pod_123
```

Without `CEVVO_API_KEY`, `gpu launch` prints a notice to stderr and queries configured GPU provider APIs directly for live pricing. Unless you pass `--yes`, it prompts `Launch for $X/hr? [y/N]` before creating a machine.
