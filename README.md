# cevvo

TypeScript SDK and CLI (`cevvo`, alias `cvo`) for Cevvo pricing data (`https://api.cevvo.ai/v1`) and multi-provider sandbox and GPU routing with your own provider keys.

## Install

Requires Node.js 18 or newer.

```bash
npm install cevvo
```

If you plan to run sandboxes on Modal, install its optional peer package (Modal has no public REST API and uses gRPC):

```bash
npm install modal
```

## Keys

Your keys stay on your machine. Environment variables override `~/.cevvo/config.json`, which is created with file mode `0600`. Keys are never sent to Cevvo (except `CEVVO_API_KEY` for Cevvo detail routes), logged, printed, or written to `~/.cevvo/state.json`.

| Provider | Environment variables | Kind |
|---|---|---|
| E2B | `E2B_API_KEY` (optional `E2B_DOMAIN`) | sandbox |
| Daytona | `DAYTONA_API_KEY` (optional `DAYTONA_API_URL`) | sandbox |
| Modal | `MODAL_TOKEN_ID`, `MODAL_TOKEN_SECRET` | sandbox |
| RunPod | `RUNPOD_API_KEY` | GPU |
| Lambda | `LAMBDA_API_KEY` | GPU |
| Vast.ai | `VAST_API_KEY` | GPU |
| Cevvo | `CEVVO_API_KEY` (optional; required for GPU and model detail routes) | prices |

Save or remove a key interactively with hidden input:

```bash
cevvo keys set e2b
cevvo keys rm e2b
cevvo providers
```

## Examples

### 1. Check live prices from the CLI

```bash
cevvo prices sandboxes --kind agent-sandbox --limit 5
cevvo prices gpus
cevvo prices models --maker DeepSeek --json
```

### 2. Query prices in TypeScript

```ts
import { Cevvo } from "cevvo";

const cv = new Cevvo();
const sandboxes = await cv.prices.sandboxes({ kind: "agent-sandbox", max: 0.25 });
const gpus = await cv.prices.gpus();
console.log(sandboxes.length, gpus.length);
```

### 3. Route and run a sandbox

```ts
import { Cevvo } from "cevvo";

const cv = new Cevvo({
  policy: "cheapest",
  only: ["e2b", "daytona", "modal"],
});

const sb = await cv.sandboxes.create({ vcpu: 2, memoryGiB: 4, timeoutMinutes: 30 });
try {
  await sb.files.write("/tmp/hello.txt", "hi");
  const result = await sb.exec("cat /tmp/hello.txt");
  console.log(sb.id, sb.usdPerHour, result.stdout, sb.route?.candidates);
} finally {
  await sb.stop();
}
```

### 4. Launch and manage a GPU from the CLI

Routing reads `GET /v1/gpus/{chip}` when `CEVVO_API_KEY` is set. Without `CEVVO_API_KEY`, `cevvo` prints a notice and queries each configured GPU provider API directly for live pricing. Before launching a machine, the CLI prints the chosen cloud and hourly rate and asks `Launch for $X/hr? [y/N]` unless you pass `--yes`.

```bash
cevvo gpu launch --chip h100-sxm --count 1 --ssh-key ~/.ssh/id_ed25519.pub
cevvo gpu launch --chip h100-sxm --spot --yes --json
cevvo gpu ls
cevvo gpu ssh runpod:pod_abc123
cevvo gpu stop runpod:pod_abc123
```

### 5. Route and launch a GPU in TypeScript

```ts
import fs from "node:fs";
import { Cevvo } from "cevvo";

const cv = new Cevvo({
  policy: "cheapest",
  only: ["runpod", "lambda", "vast"],
});

const sshPublicKey = fs.readFileSync(`${process.env.HOME}/.ssh/id_ed25519.pub`, "utf8");
const machine = await cv.gpus.launch({
  chip: "h100-sxm",
  count: 1,
  pricing: "on-demand",
  sshPublicKey,
});

try {
  console.log(machine.id, machine.usdPerHour, machine.ssh?.command, machine.route?.candidates);
} finally {
  await machine.stop();
}
```
