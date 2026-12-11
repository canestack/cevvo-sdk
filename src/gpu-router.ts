import { roundUsd } from "./adapters/gpu-match.js";
import { readState, recordGpuState, removeGpuState } from "./config.js";
import { CevvoError, type PriceClient } from "./prices.js";
import { sanitizeMessage } from "./redact.js";
import type {
  AdapterContext,
  GpuAdapter,
  GpuAdapterHandle,
  GpuDetailResponse,
  GpuInfo,
  GpuLaunchOptions,
  GpuMachine,
  GpuOffer,
  GpuPricingMode,
  GpuRouteCandidate,
  GpuRouteDecision,
  ProviderKeyValues,
  ProviderStatus,
  RoutingPolicy,
} from "./types.js";

const PRIVATE_KEY_RE = /-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----/;
const MISSING_CEVVO_KEY_NOTICE =
  "CEVVO_API_KEY is not set; querying configured GPU provider APIs directly for live pricing.";

export class LaunchCancelledError extends Error {
  constructor(message = "Launch cancelled.") {
    super(message);
    this.name = "LaunchCancelledError";
  }
}

export interface GpuRouterOptions {
  adapters: readonly GpuAdapter[];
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

export function parseGpuId(id: string): { provider: string; providerId: string } {
  const trimmed = id.trim();
  const sep = trimmed.indexOf(":");
  if (sep <= 0 || sep === trimmed.length - 1) {
    throw new Error(`Invalid GPU id "${id}". Expected format "<provider>:<id>".`);
  }
  return {
    provider: trimmed.slice(0, sep).toLowerCase(),
    providerId: trimmed.slice(sep + 1),
  };
}

/**
 * Parse an offer's `sold_as` field into sorted allowed GPU counts.
 * Returns null when the field is absent or places no discrete count restriction.
 */
export function parseSoldAsCounts(soldAs: GpuOffer["sold_as"]): number[] | null {
  if (soldAs === null || soldAs === undefined) return null;
  const counts = new Set<number>();

  const collect = (value: unknown): void => {
    if (typeof value === "number") {
      if (Number.isInteger(value) && value > 0) {
        counts.add(value);
      }
      return;
    }
    if (Array.isArray(value)) {
      for (const item of value) {
        collect(item);
      }
      return;
    }
    if (typeof value !== "string") return;
    const trimmed = value.trim();
    if (!trimmed) return;

    const segments = trimmed.split(/(?:[,;/|]|\band\b|\bor\b)/i);
    for (const rawSegment of segments) {
      const segment = rawSegment.trim();
      if (!segment) continue;

      const rangeMatch = /^(\d+)\s*x?\s*[-–]\s*(\d+)\s*x?$/i.exec(segment);
      if (rangeMatch) {
        const low = Number(rangeMatch[1]);
        const high = Number(rangeMatch[2]);
        if (low >= 1 && high >= low && high <= 1024) {
          for (let n = low; n <= high; n++) {
            counts.add(n);
          }
          continue;
        }
      }

      const explicitX = [...segment.matchAll(/\b(\d+)\s*x\b/gi)];
      if (explicitX.length > 0) {
        for (const match of explicitX) {
          const n = Number(match[1]);
          if (Number.isInteger(n) && n > 0) counts.add(n);
        }
        continue;
      }

      const plainCount = /^(\d+)\s*(?:gpus?|cards?|chips?)?$/i.exec(segment);
      if (plainCount) {
        const n = Number(plainCount[1]);
        if (Number.isInteger(n) && n > 0) counts.add(n);
      }
    }
  };

  collect(soldAs);
  return counts.size > 0 ? [...counts].sort((a, b) => a - b) : null;
}

export function assertPublicSshKey(sshPublicKey: string | undefined): void {
  if (sshPublicKey && PRIVATE_KEY_RE.test(sshPublicKey)) {
    throw new Error("Expected an SSH public key, not a private key.");
  }
}

function offerMatchesAdapter(offer: GpuOffer, adapter: GpuAdapter): boolean {
  const aliases = new Set([adapter.id, ...adapter.cloudAliases].map((s) => s.trim().toLowerCase()));
  for (const field of [offer.slug, offer.cloud_slug, offer.cloud, offer.provider]) {
    if (typeof field === "string" && aliases.has(field.trim().toLowerCase())) {
      return true;
    }
  }
  return false;
}

function offerUnitPrice(offer: GpuOffer, pricing: GpuPricingMode): number | null {
  const raw = pricing === "spot" ? offer.spot_usd : offer.on_demand_usd;
  return typeof raw === "number" && Number.isFinite(raw) && raw >= 0 ? raw : null;
}

function formatCounts(counts: readonly number[]): string {
  return counts.map((c) => `${c}x`).join(", ");
}

function summarizeCandidates(candidates: readonly GpuRouteCandidate[]): string {
  return candidates.map((c) => `${c.provider} (${c.reason ?? c.status})`).join("; ");
}

export class GpuRouter {
  readonly policy: RoutingPolicy;
  readonly prefer: readonly string[];
  readonly only: readonly string[] | undefined;
  #adapters: readonly GpuAdapter[];
  #adapterMap: Map<string, GpuAdapter>;
  #prices: PriceClient;
  #credentials: Map<string, ProviderKeyValues>;
  #statusMap: Map<string, ProviderStatus>;
  #statePath: string | null;
  #fetch: typeof fetch;
  #redact: (text: string) => string;

  constructor(options: GpuRouterOptions) {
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

  /** Choose the cheapest matching GPU provider with live capacity and launch a machine. */
  async launch(options: GpuLaunchOptions): Promise<GpuMachine> {
    const chip = options.chip?.trim();
    if (!chip) {
      throw new TypeError("chip must be a non-empty string.");
    }
    const count = options.count ?? 1;
    if (!Number.isInteger(count) || count <= 0) {
      throw new RangeError("count must be a positive integer.");
    }
    const pricing: GpuPricingMode = options.pricing ?? "on-demand";
    if (pricing !== "on-demand" && pricing !== "spot") {
      throw new RangeError('pricing must be "on-demand" or "spot".');
    }
    const sshPublicKey = options.sshPublicKey?.trim() || undefined;
    assertPublicSshKey(sshPublicKey);
    const requestedProvider = options.provider?.trim().toLowerCase() || undefined;
    const region = options.region?.trim() || undefined;
    const image = options.image?.trim() || undefined;
    const name = options.name?.trim() || undefined;

    if (requestedProvider && !this.#adapterMap.has(requestedProvider)) {
      const supported = this.#adapters.map((a) => a.id).join(", ");
      throw new Error(
        `Unknown GPU provider "${options.provider}". Supported providers: ${supported}.`,
      );
    }

    interface ReadyEntry {
      adapter: GpuAdapter;
      candidate: GpuRouteCandidate;
      index: number;
      offer?: GpuOffer;
      checked: boolean;
      target?: unknown;
    }

    const candidates: GpuRouteCandidate[] = [];
    const preEligible: { adapter: GpuAdapter; candidate: GpuRouteCandidate; index: number }[] = [];

    for (let index = 0; index < this.#adapters.length; index++) {
      const adapter = this.#adapters[index]!;
      const candidate: GpuRouteCandidate = {
        provider: adapter.id,
        chip,
        count,
        pricing,
        usdPerGpuHour: null,
        usdPerHour: null,
        priceSource: "none",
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
      preEligible.push({ adapter, candidate, index });
    }

    if (preEligible.length === 0) {
      const configuredCount = this.#adapters.filter((a) => this.#isConfigured(a.id)).length;
      if (configuredCount === 0 && !requestedProvider) {
        if (!this.#prices.hasApiKey) {
          throw new Error(
            'No CEVVO_API_KEY or GPU provider keys are configured; set RUNPOD_API_KEY, LAMBDA_API_KEY, or VAST_API_KEY (and optionally CEVVO_API_KEY) or run "cevvo keys set <provider>".',
          );
        }
        throw new Error(
          'No configured GPU providers; set RUNPOD_API_KEY, LAMBDA_API_KEY, or VAST_API_KEY or run "cevvo keys set <provider>".',
        );
      }
      throw new Error(`No suitable GPU provider available: ${summarizeCandidates(candidates)}.`);
    }

    let detail: GpuDetailResponse | null = null;
    let useDirectPricing = !this.#prices.hasApiKey;

    if (!useDirectPricing) {
      try {
        detail = await this.#prices.gpu(chip);
      } catch (err) {
        if (err instanceof CevvoError && err.status === 401 && err.code === "missing_api_key") {
          useDirectPricing = true;
        } else {
          throw err;
        }
      }
    }

    const ready: ReadyEntry[] = [];
    const failures: string[] = [];
    let notice: string | undefined;

    if (useDirectPricing) {
      notice = MISSING_CEVVO_KEY_NOTICE;
      options.onNotice?.(notice);

      await Promise.all(
        preEligible.map(async ({ adapter, candidate, index }) => {
          if (!adapter.checkAvailability) {
            candidate.status = "skipped";
            candidate.reason = "CEVVO_API_KEY is not set and provider API does not expose pricing";
            return;
          }
          try {
            const avail = await adapter.checkAvailability(
              { chip, count, pricing, region },
              this.#adapterContext(adapter.id),
            );
            if (!avail.available) {
              candidate.status = "skipped";
              candidate.reason = sanitizeMessage(
                avail.reason ?? "no live capacity",
                this.#redact,
              );
              return;
            }
            if (typeof avail.usdPerHour !== "number" || !Number.isFinite(avail.usdPerHour)) {
              candidate.status = "skipped";
              candidate.reason =
                "CEVVO_API_KEY is not set and provider API did not return a price";
              return;
            }
            candidate.usdPerHour = roundUsd(avail.usdPerHour);
            candidate.usdPerGpuHour =
              typeof avail.usdPerGpuHour === "number" && Number.isFinite(avail.usdPerGpuHour)
                ? roundUsd(avail.usdPerGpuHour)
                : roundUsd(candidate.usdPerHour / count);
            candidate.priceSource = "provider";
            if (avail.region) candidate.region = avail.region;
            ready.push({ adapter, candidate, index, checked: true, target: avail.target });
          } catch (err) {
            const reason = sanitizeMessage(err, this.#redact);
            candidate.status = "failed";
            candidate.reason = reason;
            failures.push(`${adapter.id}: ${reason}`);
          }
        }),
      );

      if (ready.length === 0) {
        throw new Error(
          this.#redact(
            `CEVVO_API_KEY is not set and no configured GPU provider returned available pricing for ${count}x ${chip} (${pricing}): ${summarizeCandidates(candidates)}.`,
          ),
        );
      }
    } else {
      const offers = Array.isArray(detail?.offers) ? detail.offers : [];

      for (const { adapter, candidate, index } of preEligible) {
        const providerOffers = offers.filter((offer) => offerMatchesAdapter(offer, adapter));
        if (providerOffers.length === 0) {
          if (requestedProvider === adapter.id) {
            ready.push({ adapter, candidate, index, checked: false });
          } else {
            candidate.status = "skipped";
            candidate.reason = `no offer for "${chip}" in /v1/gpus/${chip}`;
          }
          continue;
        }

        const pricedOffers = providerOffers
          .map((offer) => ({
            offer,
            unitPrice: offerUnitPrice(offer, pricing),
            soldAs: parseSoldAsCounts(offer.sold_as),
          }))
          .filter(
            (entry): entry is { offer: GpuOffer; unitPrice: number; soldAs: number[] | null } =>
              entry.unitPrice !== null,
          );

        if (pricedOffers.length === 0) {
          candidate.status = "skipped";
          candidate.reason = `no ${pricing} offer listed in /v1/gpus/${chip}`;
          continue;
        }

        const countOffers = pricedOffers.filter(
          (entry) => entry.soldAs === null || entry.soldAs.includes(count),
        );
        if (countOffers.length === 0) {
          const allowed = [
            ...new Set(pricedOffers.flatMap((entry) => entry.soldAs ?? [])),
          ].sort((a, b) => a - b);
          candidate.soldAs = allowed;
          candidate.status = "skipped";
          candidate.reason = `sold as ${formatCounts(allowed)} only (requested ${count}x)`;
          continue;
        }

        const inStockOffers = countOffers.filter(
          (entry) => entry.offer.in_stock !== false && entry.offer.available !== false,
        );
        if (inStockOffers.length === 0) {
          candidate.status = "skipped";
          candidate.reason = `listed out of stock in /v1/gpus/${chip}`;
          continue;
        }

        inStockOffers.sort((a, b) => a.unitPrice - b.unitPrice);
        const best = inStockOffers[0]!;
        candidate.usdPerGpuHour = roundUsd(best.unitPrice);
        candidate.usdPerHour = roundUsd(best.unitPrice * count);
        candidate.priceSource = "cevvo";
        if (best.soldAs) {
          candidate.soldAs = best.soldAs;
        }
        ready.push({ adapter, candidate, index, offer: best.offer, checked: false });
      }

      if (ready.length === 0) {
        throw new Error(
          `No suitable GPU provider available for ${count}x ${chip} (${pricing}): ${summarizeCandidates(candidates)}.`,
        );
      }
    }

    const preferRank = (provider: string): number => {
      const idx = this.prefer.indexOf(provider);
      return idx === -1 ? Number.MAX_SAFE_INTEGER : idx;
    };
    const priceRank = (usd: number | null): number =>
      usd === null ? Number.POSITIVE_INFINITY : usd;

    ready.sort((a, b) => {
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

    let attempt = 0;

    for (const entry of ready) {
      const { adapter, candidate } = entry;
      const ctx = this.#adapterContext(adapter.id);

      if (!entry.checked && adapter.checkAvailability) {
        try {
          const avail = await adapter.checkAvailability(
            { chip, count, pricing, region, offer: entry.offer },
            ctx,
          );
          if (!avail.available) {
            candidate.status = "skipped";
            candidate.reason = sanitizeMessage(avail.reason ?? "no live capacity", this.#redact);
            continue;
          }
          if (typeof avail.usdPerHour === "number" && Number.isFinite(avail.usdPerHour)) {
            candidate.usdPerHour = roundUsd(avail.usdPerHour);
            candidate.usdPerGpuHour =
              typeof avail.usdPerGpuHour === "number" && Number.isFinite(avail.usdPerGpuHour)
                ? roundUsd(avail.usdPerGpuHour)
                : roundUsd(candidate.usdPerHour / count);
            candidate.priceSource = "provider";
          }
          if (avail.region) {
            candidate.region = avail.region;
          }
          entry.target = avail.target;
        } catch (err) {
          const reason = sanitizeMessage(err, this.#redact);
          candidate.status = "failed";
          candidate.reason = reason;
          failures.push(`${adapter.id}: ${reason}`);
          continue;
        }
      }

      if (options.confirm) {
        attempt++;
        const approved = await options.confirm({
          provider: adapter.id,
          chip,
          count,
          pricing,
          usdPerHour: candidate.usdPerHour,
          usdPerGpuHour: candidate.usdPerGpuHour,
          priceSource: candidate.priceSource,
          ...(candidate.region ? { region: candidate.region } : {}),
          attempt,
        });
        if (!approved) {
          throw new LaunchCancelledError();
        }
      }

      try {
        const handle = await adapter.launch(
          {
            chip,
            count,
            pricing,
            sshPublicKey,
            image,
            region,
            name,
            target: entry.target,
          },
          ctx,
        );

        const finalCount = handle.count ?? count;
        const finalUsdPerHour =
          typeof handle.usdPerHour === "number" && Number.isFinite(handle.usdPerHour)
            ? roundUsd(handle.usdPerHour)
            : candidate.usdPerHour;
        const finalUsdPerGpuHour =
          finalUsdPerHour !== null && finalCount > 0
            ? roundUsd(finalUsdPerHour / finalCount)
            : candidate.usdPerGpuHour;
        const finalRegion = handle.region ?? candidate.region ?? null;
        const finalImage = handle.image ?? image ?? null;
        const finalChip = handle.chip ?? chip;
        const finalPricing = handle.pricing ?? pricing;

        candidate.usdPerHour = finalUsdPerHour;
        candidate.usdPerGpuHour = finalUsdPerGpuHour;
        if (finalRegion) candidate.region = finalRegion;
        candidate.status = "selected";

        const route: GpuRouteDecision = {
          policy: this.policy,
          priceSource: useDirectPricing ? "provider" : "cevvo",
          ...(notice ? { notice } : {}),
          requested: {
            chip,
            count,
            pricing,
            ...(requestedProvider ? { provider: requestedProvider } : {}),
            ...(region ? { region } : {}),
          },
          chosen: adapter.id,
          usdPerHour: finalUsdPerHour,
          usdPerGpuHour: finalUsdPerGpuHour,
          candidates,
        };

        const fullId = `${adapter.id}:${handle.providerId}`;
        if (this.#statePath) {
          recordGpuState(this.#statePath, {
            id: fullId,
            provider: adapter.id,
            providerId: handle.providerId,
            chip: finalChip,
            count: finalCount,
            pricing: finalPricing,
            ...(finalRegion ? { region: finalRegion } : {}),
            ...(finalImage ? { image: finalImage } : {}),
            usdPerHour: finalUsdPerHour,
            usdPerGpuHour: finalUsdPerGpuHour,
            createdAt: handle.createdAt ?? new Date().toISOString(),
          });
        }

        return this.#wrapHandle(
          adapter.id,
          handle,
          {
            chip: finalChip,
            count: finalCount,
            pricing: finalPricing,
            region: finalRegion,
            image: finalImage,
            usdPerHour: finalUsdPerHour,
            usdPerGpuHour: finalUsdPerGpuHour,
          },
          route,
        );
      } catch (err) {
        const reason = sanitizeMessage(err, this.#redact);
        candidate.status = "failed";
        candidate.reason = reason;
        failures.push(`${adapter.id}: ${reason}`);
      }
    }

    if (failures.length > 0) {
      throw new Error(
        this.#redact(`All GPU providers failed (${failures.join("; ")}).`),
      );
    }
    throw new Error(
      this.#redact(
        `No GPU provider currently has capacity for ${count}x ${chip} (${pricing}): ${summarizeCandidates(candidates)}.`,
      ),
    );
  }

  /** Fetch live state and SSH details for a GPU machine using "<provider>:<providerId>". */
  async get(id: string): Promise<GpuMachine> {
    const { provider, providerId } = parseGpuId(id);
    const adapter = this.#requireConfiguredAdapter(provider);
    const handle = await adapter.get(providerId, this.#adapterContext(provider));
    const stored = this.#statePath
      ? readState(this.#statePath).gpus.find((entry) => entry.id === `${provider}:${providerId}`)
      : undefined;
    const count = handle.count ?? stored?.count ?? null;
    const usdPerHour = handle.usdPerHour ?? stored?.usdPerHour ?? null;
    const usdPerGpuHour =
      usdPerHour !== null && count !== null && count > 0
        ? roundUsd(usdPerHour / count)
        : stored?.usdPerGpuHour ?? null;
    return this.#wrapHandle(
      provider,
      handle,
      {
        chip: handle.chip ?? stored?.chip ?? null,
        count,
        pricing: handle.pricing ?? stored?.pricing ?? null,
        region: handle.region ?? stored?.region ?? null,
        image: handle.image ?? stored?.image ?? null,
        usdPerHour,
        usdPerGpuHour,
      },
      null,
    );
  }

  /** List GPU machines across all configured providers. */
  async list(): Promise<GpuInfo[]> {
    const activeAdapters = this.#adapters.filter((adapter) => {
      if (this.only && !this.only.includes(adapter.id)) return false;
      return this.#isConfigured(adapter.id);
    });
    if (activeAdapters.length === 0) {
      return [];
    }

    const storedById = new Map(
      (this.#statePath ? readState(this.#statePath).gpus : []).map((entry) => [entry.id, entry]),
    );

    const perProvider = await Promise.all(
      activeAdapters.map(async (adapter) => {
        const items = await adapter.list(this.#adapterContext(adapter.id));
        return items.map((item): GpuInfo => {
          const fullId = `${adapter.id}:${item.providerId}`;
          const stored = storedById.get(fullId);
          const count = item.count ?? stored?.count;
          const usdPerHour = item.usdPerHour !== undefined ? item.usdPerHour : stored?.usdPerHour;
          const usdPerGpuHour =
            item.usdPerGpuHour !== undefined
              ? item.usdPerGpuHour
              : typeof usdPerHour === "number" && typeof count === "number" && count > 0
                ? roundUsd(usdPerHour / count)
                : stored?.usdPerGpuHour;
          return {
            id: fullId,
            provider: adapter.id,
            providerId: item.providerId,
            status: item.status,
            ...(item.chip !== undefined ? { chip: item.chip } : stored?.chip !== undefined ? { chip: stored.chip } : {}),
            ...(count !== undefined ? { count } : {}),
            ...(item.pricing !== undefined ? { pricing: item.pricing } : stored?.pricing !== undefined ? { pricing: stored.pricing } : {}),
            ...(item.region !== undefined ? { region: item.region } : stored?.region !== undefined ? { region: stored.region } : {}),
            ...(item.image !== undefined ? { image: item.image } : stored?.image !== undefined ? { image: stored.image } : {}),
            ...(usdPerHour !== undefined ? { usdPerHour } : {}),
            ...(usdPerGpuHour !== undefined ? { usdPerGpuHour } : {}),
            ...(item.ssh !== undefined ? { ssh: item.ssh } : {}),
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

  /** Terminate/destroy a GPU machine by its "<provider>:<providerId>" identifier. */
  async stop(id: string): Promise<void> {
    const { provider, providerId } = parseGpuId(id);
    const adapter = this.#requireConfiguredAdapter(provider);
    await adapter.stop(providerId, this.#adapterContext(provider));
    if (this.#statePath) {
      removeGpuState(this.#statePath, `${provider}:${providerId}`);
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

  #requireConfiguredAdapter(provider: string): GpuAdapter {
    const adapter = this.#adapterMap.get(provider);
    if (!adapter) {
      const supported = this.#adapters.map((a) => a.id).join(", ");
      throw new Error(`Unknown GPU provider "${provider}". Supported providers: ${supported}.`);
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
    handle: GpuAdapterHandle,
    meta: {
      chip: string | null;
      count: number | null;
      pricing: GpuPricingMode | null;
      region: string | null;
      image: string | null;
      usdPerHour: number | null;
      usdPerGpuHour: number | null;
    },
    route: GpuRouteDecision | null,
  ): GpuMachine {
    const fullId = `${provider}:${handle.providerId}`;
    const statePath = this.#statePath;
    return {
      id: fullId,
      provider,
      providerId: handle.providerId,
      chip: meta.chip,
      count: meta.count,
      pricing: meta.pricing,
      status: handle.status,
      region: meta.region,
      image: meta.image,
      usdPerHour: meta.usdPerHour,
      usdPerGpuHour: meta.usdPerGpuHour,
      ssh: handle.ssh,
      route,
      stop: async () => {
        await handle.stop();
        if (statePath) {
          removeGpuState(statePath, fullId);
        }
      },
    };
  }
}
