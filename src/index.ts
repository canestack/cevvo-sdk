import { daytonaAdapter } from "./adapters/daytona.js";
import { e2bAdapter } from "./adapters/e2b.js";
import { lambdaAdapter } from "./adapters/lambda.js";
import { createModalAdapter } from "./adapters/modal.js";
import { runpodAdapter } from "./adapters/runpod.js";
import { vastAdapter } from "./adapters/vast.js";
import { defaultStatePath, loadCredentials } from "./config.js";
import { GpuRouter } from "./gpu-router.js";
import { PriceClient } from "./prices.js";
import { createRedactor } from "./redact.js";
import { SandboxRouter } from "./router.js";
import type { CevvoOptions, GpuAdapter, ProviderStatus, SandboxAdapter } from "./types.js";

export { daytonaAdapter } from "./adapters/daytona.js";
export { e2bAdapter } from "./adapters/e2b.js";
export { lambdaAdapter } from "./adapters/lambda.js";
export { createModalAdapter } from "./adapters/modal.js";
export { runpodAdapter } from "./adapters/runpod.js";
export { vastAdapter } from "./adapters/vast.js";
export {
  PROVIDERS,
  defaultConfigPath,
  defaultStatePath,
  getProviderSpec,
  loadCredentials,
  readState,
  removeProviderKeys,
  setProviderKeys,
} from "./config.js";
export {
  CevvoError,
  DEFAULT_BASE_URL,
  DEFAULT_CACHE_TTL_MS,
  PriceClient,
  estimateHourlyUsd,
  findUnmetNeeds,
  formatUsd,
  matchesKind,
  selectFixedSize,
} from "./prices.js";
export { GpuRouter, LaunchCancelledError, parseGpuId, parseSoldAsCounts } from "./gpu-router.js";
export { redactSecrets } from "./redact.js";
export { SandboxRouter, parseSandboxId } from "./router.js";
export type * from "./types.js";

export class Cevvo {
  readonly prices: PriceClient;
  readonly sandboxes: SandboxRouter;
  readonly gpus: GpuRouter;
  #statuses: ProviderStatus[];

  constructor(options: CevvoOptions = {}) {
    const fetchImpl = options.fetch ?? globalThis.fetch;
    if (typeof fetchImpl !== "function") {
      throw new Error("No fetch implementation available. Pass options.fetch or use Node 18+.");
    }

    const loaded = loadCredentials({
      apiKey: options.apiKey,
      keys: options.keys,
      env: options.env,
      configPath: options.configPath,
    });
    const redact = createRedactor(loaded.secrets);
    const cevvoKey = loaded.byProvider.get("cevvo")?.CEVVO_API_KEY;

    this.#statuses = loaded.statuses;
    this.prices = new PriceClient({
      apiKey: cevvoKey,
      baseUrl: options.baseUrl,
      fetch: fetchImpl,
      timeoutMs: options.timeoutMs,
      cacheTtlMs: options.cacheTtlMs,
      redact,
    });

    const adapters: readonly SandboxAdapter[] = options.adapters ?? [
      e2bAdapter,
      daytonaAdapter,
      createModalAdapter({ loadModal: options.modalLoader }),
    ];

    const statePath =
      options.statePath === undefined ? defaultStatePath(options.env) : options.statePath;

    this.sandboxes = new SandboxRouter({
      adapters,
      prices: this.prices,
      credentials: loaded.byProvider,
      statuses: loaded.statuses,
      policy: options.policy ?? "cheapest",
      prefer: options.prefer ?? [],
      only: options.only,
      statePath,
      fetch: fetchImpl,
      redact,
    });

    const gpuAdapters: readonly GpuAdapter[] = options.gpuAdapters ?? [
      runpodAdapter,
      lambdaAdapter,
      vastAdapter,
    ];

    this.gpus = new GpuRouter({
      adapters: gpuAdapters,
      prices: this.prices,
      credentials: loaded.byProvider,
      statuses: loaded.statuses,
      policy: options.policy ?? "cheapest",
      prefer: options.prefer ?? [],
      only: options.only,
      statePath,
      fetch: fetchImpl,
      redact,
    });
  }

  /** Return provider credential status (names and sources only, never values). */
  providers(): ProviderStatus[] {
    return this.#statuses.map((status) => ({
      ...status,
      variables: [...status.variables],
      optionalVariables: [...status.optionalVariables],
    }));
  }

  toJSON(): Record<string, unknown> {
    return {
      prices: this.prices.toJSON(),
      sandboxes: this.sandboxes.toJSON(),
      gpus: this.gpus.toJSON(),
      providers: this.providers(),
    };
  }

  [Symbol.for("nodejs.util.inspect.custom")](): Record<string, unknown> {
    return this.toJSON();
  }
}
