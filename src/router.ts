import { readState, recordSandboxState, removeSandboxState } from "./config.js";
import { estimateHourlyUsd, findUnmetNeeds, type PriceClient } from "./prices.js";
import { sanitizeMessage } from "./redact.js";
import type {
  AdapterContext,
  AdapterHandle,
  ProviderKeyValues,
  ProviderStatus,
  RouteCandidate,
  RouteDecision,
  RoutingPolicy,
  Sandbox,
  SandboxAdapter,
  SandboxCreateOptions,
  SandboxInfo,
} from "./types.js";

const DEFAULT_VCPU = 2;
const DEFAULT_MEMORY_GIB = 4;

export interface SandboxRouterOptions {
  adapters: readonly SandboxAdapter[];
  prices: PriceClient;
  credentials: Map<string, ProviderKeyValues>;
  statuses: readonly ProviderStatus[];
  policy: RoutingPolicy;
  prefer: readonly string[];
  only?: readonly string[];
  statePath: string | null;
  fetch: typeof fetch;
  redact: (text: string) => string;
}

export function parseSandboxId(id: string): { provider: string; providerId: string } {
  const trimmed = id.trim();
  const sep = trimmed.indexOf(":");
  if (sep <= 0 || sep === trimmed.length - 1) {
    throw new Error(`Invalid sandbox id "${id}". Expected format "<provider>:<id>".`);
  }
  return {
    provider: trimmed.slice(0, sep).toLowerCase(),
    providerId: trimmed.slice(sep + 1),
  };
}

function assertPositive(value: number, label: string): void {
  if (!Number.isFinite(value) || value <= 0) {
    throw new RangeError(`${label} must be a positive number.`);
  }
}

export class SandboxRouter {
  readonly policy: RoutingPolicy;
  readonly prefer: readonly string[];
  readonly only: readonly string[] | undefined;
  #adapters: readonly SandboxAdapter[];
  #adapterMap: Map<string, SandboxAdapter>;
  #prices: PriceClient;
  #credentials: Map<string, ProviderKeyValues>;
  #statusMap: Map<string, ProviderStatus>;
  #statePath: string | null;
  #fetch: typeof fetch;
  #redact: (text: string) => string;

  constructor(options: SandboxRouterOptions) {
    this.#adapters = [...options.adapters];
    this.#adapterMap = new Map(this.#adapters.map((a) => [a.id, a]));
    this.#prices = options.prices;
    this.#credentials = options.credentials;
    this.#statusMap = new Map(options.statuses.map((s) => [s.provider, s]));
    this.policy = options.policy;
    this.prefer = options.prefer.map((p) => p.trim().toLowerCase()).filter(Boolean);
    this.only = options.only?.map((p) => p.trim().toLowerCase()).filter(Boolean);
    this.#statePath = options.statePath;
    this.#fetch = options.fetch;
    this.#redact = options.redact;
  }

  /** Choose the best matching configured provider and create a sandbox, falling back on create failure. */
  async create(options: SandboxCreateOptions = {}): Promise<Sandbox> {
    const vcpu = options.vcpu ?? DEFAULT_VCPU;
    const memoryGiB = options.memoryGiB ?? DEFAULT_MEMORY_GIB;
    const needs = (options.needs ?? []).map((n) => n.trim()).filter(Boolean);
    const requestedProvider = options.provider?.trim().toLowerCase() || undefined;

    assertPositive(vcpu, "vcpu");
    assertPositive(memoryGiB, "memoryGiB");
    if (options.timeoutMinutes !== undefined) {
      assertPositive(options.timeoutMinutes, "timeoutMinutes");
    }

    if (requestedProvider && !this.#adapterMap.has(requestedProvider)) {
      const supported = this.#adapters.map((a) => a.id).join(", ");
      throw new Error(
        `Unknown sandbox provider "${options.provider}". Supported providers: ${supported}.`,
      );
    }

    const catalog = await this.#prices.raw();
    const priceBySlug = new Map(catalog.sandboxes.map((record) => [record.slug, record]));

    interface EligibleEntry {
      adapter: SandboxAdapter;
      candidate: RouteCandidate;
      index: number;
    }

    const candidates: RouteCandidate[] = [];
    const eligible: EligibleEntry[] = [];

    for (let index = 0; index < this.#adapters.length; index++) {
      const adapter = this.#adapters[index]!;
      const priceRecord = priceBySlug.get(adapter.priceSlug);

      let resolved;
      try {
        resolved = adapter.resolveSize(vcpu, memoryGiB);
      } catch (err) {
        candidates.push({
          provider: adapter.id,
          priceSlug: adapter.priceSlug,
          usdPerHour: null,
          billedVcpu: vcpu,
          billedMemoryGiB: memoryGiB,
          status: "skipped",
          reason: sanitizeMessage(err, this.#redact),
        });
        continue;
      }

      const usdPerHour =
        resolved.usdPerHour !== undefined
          ? resolved.usdPerHour
          : priceRecord
            ? estimateHourlyUsd(priceRecord, resolved.vcpu, resolved.memoryGiB)
            : null;

      const candidate: RouteCandidate = {
        provider: adapter.id,
        priceSlug: adapter.priceSlug,
        usdPerHour,
        billedVcpu: resolved.vcpu,
        billedMemoryGiB: resolved.memoryGiB,
        status: "candidate",
      };
      candidates.push(candidate);

      if (requestedProvider && adapter.id !== requestedProvider) {
        candidate.status = "skipped";
        candidate.reason = `excluded by provider "${requestedProvider}"`;
        continue;
      }
      if (!requestedProvider && this.only && !this.only.includes(adapter.id)) {
        candidate.status = "skipped";
        candidate.reason = "excluded by only filter";
        continue;
      }
      if (!this.#isConfigured(adapter.id)) {
        candidate.status = "skipped";
        candidate.reason = "no credentials configured";
        continue;
      }
      if (needs.length > 0) {
        const unmet = findUnmetNeeds(priceRecord, needs);
        if (unmet.length > 0) {
          candidate.status = "skipped";
          candidate.reason = `missing needs: ${unmet.join(", ")}`;
          continue;
        }
      }

      eligible.push({ adapter, candidate, index });
    }

    if (eligible.length === 0) {
      const configuredCount = this.#adapters.filter((a) => this.#isConfigured(a.id)).length;
      if (configuredCount === 0 && !requestedProvider) {
        throw new Error(
          'No configured sandbox providers. Set environment variables or run "cevvo keys set <provider>".',
        );
      }
      const summary = candidates
        .map((c) => `${c.provider} (${c.reason ?? c.status})`)
        .join("; ");
      throw new Error(`No suitable sandbox provider available: ${summary}.`);
    }

    const preferRank = (provider: string): number => {
      const idx = this.prefer.indexOf(provider);
      return idx === -1 ? Number.MAX_SAFE_INTEGER : idx;
    };
    const priceRank = (usd: number | null): number => (usd === null ? Number.POSITIVE_INFINITY : usd);

    eligible.sort((a, b) => {
      if (this.policy === "prefer") {
        return (
          preferRank(a.adapter.id) - preferRank(b.adapter.id) ||
          priceRank(a.candidate.usdPerHour) - priceRank(b.candidate.usdPerHour) ||
          a.index - b.index
        );
      }
      return (
        priceRank(a.candidate.usdPerHour) - priceRank(b.candidate.usdPerHour) ||
        preferRank(a.adapter.id) - preferRank(b.adapter.id) ||
        a.index - b.index
      );
    });

    const failures: string[] = [];

    for (const entry of eligible) {
      const { adapter, candidate } = entry;
      const ctx = this.#adapterContext(adapter.id);
      try {
        const handle = await adapter.create(
          {
            vcpu: candidate.billedVcpu,
            memoryGiB: candidate.billedMemoryGiB,
            timeoutMinutes: options.timeoutMinutes,
            image: options.image,
          },
          ctx,
        );

        const finalVcpu = handle.vcpu ?? candidate.billedVcpu;
        const finalMemoryGiB = handle.memoryGiB ?? candidate.billedMemoryGiB;
        const sizeChanged =
          finalVcpu !== candidate.billedVcpu || finalMemoryGiB !== candidate.billedMemoryGiB;
        const priceRecord = priceBySlug.get(adapter.priceSlug);
        const finalUsdPerHour =
          sizeChanged && priceRecord
            ? estimateHourlyUsd(priceRecord, finalVcpu, finalMemoryGiB)
            : candidate.usdPerHour;

        candidate.billedVcpu = finalVcpu;
        candidate.billedMemoryGiB = finalMemoryGiB;
        candidate.usdPerHour = finalUsdPerHour;
        candidate.status = "selected";

        const route: RouteDecision = {
          policy: this.policy,
          requested: {
            vcpu,
            memoryGiB,
            needs,
            ...(requestedProvider ? { provider: requestedProvider } : {}),
          },
          chosen: adapter.id,
          usdPerHour: finalUsdPerHour,
          candidates,
        };

        const fullId = `${adapter.id}:${handle.providerId}`;
        if (this.#statePath) {
          recordSandboxState(this.#statePath, {
            id: fullId,
            provider: adapter.id,
            providerId: handle.providerId,
            vcpu: finalVcpu,
            memoryGiB: finalMemoryGiB,
            image: handle.image ?? options.image,
            usdPerHour: finalUsdPerHour,
            createdAt: handle.createdAt ?? new Date().toISOString(),
          });
        }

        return this.#wrapHandle(adapter.id, handle, finalUsdPerHour, route);
      } catch (err) {
        const reason = sanitizeMessage(err, this.#redact);
        candidate.status = "failed";
        candidate.reason = reason;
        failures.push(`${adapter.id}: ${reason}`);
      }
    }

    throw new Error(this.#redact(`All sandbox providers failed (${failures.join("; ")}).`));
  }

  /** Reattach to an existing sandbox using its "<provider>:<providerId>" identifier. */
  async get(id: string): Promise<Sandbox> {
    const { provider, providerId } = parseSandboxId(id);
    const adapter = this.#requireConfiguredAdapter(provider);
    const handle = await adapter.get(providerId, this.#adapterContext(provider));
    const stored = this.#statePath
      ? readState(this.#statePath).sandboxes.find((entry) => entry.id === `${provider}:${providerId}`)
      : undefined;
    return this.#wrapHandle(provider, handle, stored?.usdPerHour ?? null, null);
  }

  /** List sandboxes across all configured providers. */
  async list(): Promise<SandboxInfo[]> {
    const activeAdapters = this.#adapters.filter((adapter) => {
      if (this.only && !this.only.includes(adapter.id)) return false;
      return this.#isConfigured(adapter.id);
    });
    if (activeAdapters.length === 0) {
      return [];
    }

    const storedById = new Map(
      (this.#statePath ? readState(this.#statePath).sandboxes : []).map((entry) => [
        entry.id,
        entry,
      ]),
    );

    const perProvider = await Promise.all(
      activeAdapters.map(async (adapter) => {
        const items = await adapter.list(this.#adapterContext(adapter.id));
        return items.map((item): SandboxInfo => {
          const fullId = `${adapter.id}:${item.providerId}`;
          const stored = storedById.get(fullId);
          return {
            id: fullId,
            provider: adapter.id,
            providerId: item.providerId,
            status: item.status,
            ...(item.vcpu !== undefined ? { vcpu: item.vcpu } : stored?.vcpu !== undefined ? { vcpu: stored.vcpu } : {}),
            ...(item.memoryGiB !== undefined
              ? { memoryGiB: item.memoryGiB }
              : stored?.memoryGiB !== undefined
                ? { memoryGiB: stored.memoryGiB }
                : {}),
            ...(item.image !== undefined ? { image: item.image } : stored?.image !== undefined ? { image: stored.image } : {}),
            ...(stored?.usdPerHour !== undefined ? { usdPerHour: stored.usdPerHour } : {}),
            ...(item.createdAt !== undefined
              ? { createdAt: item.createdAt }
              : stored?.createdAt !== undefined
                ? { createdAt: stored.createdAt }
                : {}),
          };
        });
      }),
    );

    return perProvider.flat();
  }

  /** Stop (terminate/delete) a sandbox by its "<provider>:<providerId>" identifier. */
  async stop(id: string): Promise<void> {
    const { provider, providerId } = parseSandboxId(id);
    const adapter = this.#requireConfiguredAdapter(provider);
    await adapter.stop(providerId, this.#adapterContext(provider));
    if (this.#statePath) {
      removeSandboxState(this.#statePath, `${provider}:${providerId}`);
    }
  }

  toJSON(): Record<string, unknown> {
    return {
      policy: this.policy,
      prefer: this.prefer,
      only: this.only,
      providers: this.#adapters.map((a) => a.id),
    };
  }

  [Symbol.for("nodejs.util.inspect.custom")](): Record<string, unknown> {
    return this.toJSON();
  }

  #isConfigured(provider: string): boolean {
    const status = this.#statusMap.get(provider);
    return status ? status.configured : true;
  }

  #requireConfiguredAdapter(provider: string): SandboxAdapter {
    const adapter = this.#adapterMap.get(provider);
    if (!adapter) {
      const supported = this.#adapters.map((a) => a.id).join(", ");
      throw new Error(
        `Unknown sandbox provider "${provider}". Supported providers: ${supported}.`,
      );
    }
    if (!this.#isConfigured(provider)) {
      throw new Error(
        `Provider "${provider}" has no credentials configured. Run "cevvo keys set ${provider}".`,
      );
    }
    return adapter;
  }

  #adapterContext(provider: string): AdapterContext {
    return {
      credentials: { ...(this.#credentials.get(provider) ?? {}) },
      fetch: this.#fetch,
      redact: this.#redact,
    };
  }

  #wrapHandle(
    provider: string,
    handle: AdapterHandle,
    usdPerHour: number | null,
    route: RouteDecision | null,
  ): Sandbox {
    const fullId = `${provider}:${handle.providerId}`;
    const statePath = this.#statePath;
    return {
      id: fullId,
      provider,
      providerId: handle.providerId,
      usdPerHour,
      route,
      files: {
        read: (remotePath) => handle.files.read(remotePath),
        write: (remotePath, content) => handle.files.write(remotePath, content),
      },
      exec: (command, options) => handle.exec(command, options),
      stop: async () => {
        await handle.stop();
        if (statePath) {
          removeSandboxState(statePath, fullId);
        }
      },
    };
  }
}
