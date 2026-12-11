# cevvo: SDK and CLI (spec, 11 Dec 2026)

One npm package, `cevvo`, with a TypeScript SDK and a CLI (commands `cevvo` and the short alias `cvo`). It does two jobs:

1. **Price data client** for the Cevvo API (`https://api.cevvo.ai/v1`): sandboxes, GPUs, models. This is the `cevvo` package the SDKs page (cevvo.ai/api/sdks/) already promises.
2. **Router** that runs sandboxes and GPU machines on the cheapest suitable provider, **using the user's own provider accounts** ("bring your own keys"). Model routing comes later.

## Principles
- **Keys never leave the user's machine.** Provider keys come from environment variables or `~/.cevvo/config.json` (created with mode 0600). The SDK calls providers directly. Nothing secret is ever sent to Cevvo, logged, printed or written to state files. Error messages never include keys.
- **Cevvo only supplies prices.** Routing reads `GET /v1/prices` (no key) for sandboxes, and `GET /v1/gpus/{chip}` (needs a free `CEVVO_API_KEY`) for every cloud's GPU offers. Responses are cached in memory for 10 minutes.
- **Same shape everywhere.** Every provider sits behind one adapter interface; the router never special-cases a provider.
- **Honest routing.** The router explains its choice (`sb.route`: the candidates it considered, their price for the requested size, why any were skipped). If a provider fails to create, it falls back to the next one and records why.
- Node 18+, ESM, TypeScript built to `dist/`, few dependencies. Provider SDKs are optional peer dependencies loaded only when that provider is configured; plain HTTPS (fetch) is preferred where the provider's REST API is simple.

## Provider keys (environment variables)
| Provider | Variables | Kind |
|---|---|---|
| E2B | `E2B_API_KEY` | sandbox |
| Daytona | `DAYTONA_API_KEY` (+ optional `DAYTONA_API_URL`) | sandbox |
| Modal | `MODAL_TOKEN_ID`, `MODAL_TOKEN_SECRET` | sandbox |
| RunPod | `RUNPOD_API_KEY` | GPU (phase 2) |
| Lambda | `LAMBDA_API_KEY` | GPU (phase 2) |
| Vast.ai | `VAST_API_KEY` | GPU (phase 2) |
| Cevvo | `CEVVO_API_KEY` (optional; needed for GPU routing and price detail) | prices |

## SDK
```ts
import { Cevvo } from "cevvo";

const cv = new Cevvo({            // all optional: keys default to the environment / ~/.cevvo/config.json
  policy: "cheapest",             // "cheapest" | "prefer" (use `prefer` order, price as tiebreak)
  prefer: ["e2b", "daytona"],
  only: ["e2b", "daytona", "modal"],
});

// prices
await cv.prices.sandboxes({ kind: "agent-sandbox", limit: 10 });
await cv.prices.gpus();                 await cv.prices.gpu("h100-sxm");
await cv.prices.models({ maker: "DeepSeek" });  await cv.prices.model("glm-5-3");

// sandboxes (phase 1)
const sb = await cv.sandboxes.create({ vcpu: 2, memoryGiB: 4, timeoutMinutes: 30, image: "python", needs: [] });
sb.id; sb.provider; sb.usdPerHour; sb.route;
const r = await sb.exec("python -c 'print(2+2)'");   // { stdout, stderr, exitCode, durationMs }
await sb.files.write("/tmp/a.txt", "hi"); await sb.files.read("/tmp/a.txt");
await sb.stop();
await cv.sandboxes.list(); const again = await cv.sandboxes.get(sb.id);

// GPUs (phase 2)
const m = await cv.gpus.launch({ chip: "h100-sxm", count: 1, pricing: "on-demand", sshPublicKey, image });
m.ssh; m.usdPerHour; await m.stop();
```
- `sb.id` is `<provider>:<providerId>` so any later call (including the CLI in a new process) knows where it lives.
- `needs` filters providers by what Cevvo's data says they offer (e.g. `"persistence"`, `"gpu"`, `"ports"`), from the fields in `/v1/prices`.
- Size handling: providers that take a size get it; those with fixed sizes get the smallest size that fits, and `sb.usdPerHour` reflects what is really billed.

## CLI (`cevvo`, alias `cvo`)
```
cevvo prices sandboxes [--kind K] [--max USD] [--limit N]
cevvo prices gpus [CHIP]
cevvo prices models [MODEL] [--maker M]
cevvo providers                      which providers have keys (names only, never values)
cevvo keys set <provider>            prompts with hidden input, saves to ~/.cevvo/config.json (0600)
cevvo keys rm <provider>
cevvo sandbox create [--cpu 2] [--mem 4] [--provider P] [--timeout 30] [--json]
cevvo sandbox exec <id> -- <command...>
cevvo sandbox ls | cevvo sandbox stop <id>
cevvo gpu launch --chip h100-sxm [--count 1] [--spot] [--ssh-key PATH]      (phase 2)
cevvo gpu ls | cevvo gpu ssh <id> | cevvo gpu stop <id>                    (phase 2)
```
- Human-readable tables by default, `--json` everywhere for scripts. Exit code 0 on success, non-zero with one plain sentence on failure.
- Local state (ids of what this machine started, no secrets) in `~/.cevvo/state.json`.

## Phases
1. Package skeleton, price client, CLI `prices`/`providers`/`keys`, sandbox router with E2B, Daytona and Modal adapters, tests.
2. GPU launcher with RunPod, Lambda and Vast.ai adapters; `cevvo gpu ...`.
3. Docs page on cevvo.ai, publish to npm, MCP tools that call the router.
4. Later: model router, Cevvo-billed credits.

## Testing
- Unit tests with mocked HTTP for every adapter (record real API shapes from each provider's public docs), the router (choice, fallback, `needs` filter), key loading (env beats file; file mode 0600; keys never in output) and the CLI (`--json` output).
- Live tests run only when the provider's key is present in the environment (skipped otherwise), so anyone can run them with their own keys.

## Notes from phase 1
- Checked live `https://api.cevvo.ai/v1` responses on 11 Dec 2026: `GET /v1/gpus` returns its chip array under `chips`, and `GET /v1/models` returned HTTP 200 without a key (only `GET /v1/gpus/{chip}` and `GET /v1/models/{slug}` returned HTTP 401 `missing_api_key`).
- Modal's record slug in `GET /v1/prices` is `modal-sandboxes`; the `modal` adapter maps `priceSlug: "modal-sandboxes"` so callers keep using `"modal"`.
- `GET /v1/prices` currently has no `ports` field; requesting `needs: ["ports"]` skips candidates with reason `missing needs: ports (not in /v1/prices)` until that field is published.
- Modal provides no public REST/HTTP sandbox API (its `modal` npm SDK speaks gRPC), so the `modal` adapter loads `modal` dynamically as an optional peer dependency.

## Notes from phase 2
- Checked Runpod REST API v2 docs on 11 Dec 2026 (`https://api.runpod.io`; legacy REST v1 was retired on 15 Nov 2026 and GraphQL is deprecated). The adapter uses `GET /v2/catalog/gpus?include=AVAILABILITY&product=POD&count=<n>`, `POST /v2/pods`, `GET /v2/pods`, `GET /v2/pods/{id}`, and `DELETE /v2/pods/{id}`. Runpod v2 supports on-demand pods only (no spot/interruptible endpoint), and `sshPublicKey` is passed via `env.PUBLIC_KEY` with `startSsh: true` instead of replacing all account keys via `PUT /v2/account/ssh-keys`.
- Checked Lambda Cloud OpenAPI 3.1.0 spec v1.10.0 on 11 Dec 2026 (`https://cloud.lambda.com/api/v1/openapi.json`). Production host is `https://cloud.lambda.com` (`cloud.lambda.ai` and `cloud.lambdalabs.com` are marked deprecated). Lambda supports on-demand instances only, requires exactly one registered key name in `ssh_key_names`, and exposes secret `jupyter_token`/`jupyter_url` fields that the adapter intentionally ignores. Default SSH user `ubuntu` was checked via Lambda docs (not present inside `openapi.json`).
- Checked Vast.ai REST API docs on 11 Dec 2026 (`https://console.vast.ai`). Offer search uses `POST /api/v0/bundles` with `type: "ondemand"` (no hyphen) or `"bid"`, instance creation uses `PUT /api/v0/asks/{id}` (note: Vast.ai's prose quirks section mentions `POST` while its OpenAPI operation is `PUT`), SSH keys are ensured via `GET`/`POST /api/v0/ssh` beforehand, single-instance lookup uses `GET /api/v0/instances/{id}`, paginated listing uses `GET /api/v1/instances` (`after_token`), and destroy uses `DELETE /api/v0/instances/{id}`.
- Could not inspect an authenticated live `GET /v1/gpus/{chip}` payload without `CEVVO_API_KEY`, and `https://cevvo.ai/openapi.json` covers only sandbox paths. `GpuRouter` matches cloud aliases from `GET /v1/gpus` (`RunPod`, `Lambda`, `Vast.ai`), treats `on_demand_usd`/`spot_usd` as USD per GPU-hour (matching `GET /v1/gpus`'s `unit`), parses `sold_as` across numbers, arrays, strings (e.g. `"1x, 2x, 4x, 8x"`), and ranges, skips offers that do not include the requested `count`, and multiplies by `count` for total hourly cost.
- `cevvo gpu ssh <id>` prints the SSH command (or JSON fields with `--json`) instead of spawning an interactive `ssh` subprocess so it matches the CLI's scriptable contract.

