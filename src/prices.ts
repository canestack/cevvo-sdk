import { createRedactor, sanitizeMessage } from "./redact.js";
import type {
  FixedSizeTier,
  GpuDetailResponse,
  GpuSummary,
  GpusResponse,
  ModelDetailResponse,
  ModelPriceQuery,
  ModelSummary,
  ModelsResponse,
  PricesResponse,
  RateLimitInfo,
  RequestOptions,
  SandboxPriceQuery,
  SandboxSummary,
} from "./types.js";

export const DEFAULT_BASE_URL = "https://api.cevvo.ai/v1";
export const DEFAULT_CACHE_TTL_MS = 10 * 60 * 1000;

const KIND_GROUPS: Record<string, readonly string[]> = {
  agents: ["agent-sandbox", "managed-tool"],
  boxes: ["compute", "dev-env", "computer-use"],
  browsers: ["browser"],
};

const NEGATIVE_VALUE_RE = /^(no|none|false|n\/a|unavailable)\b/i;

interface ErrorEnvelope {
  error?: {
    type?: string;
    message?: string;
  };
}

interface CacheEntry {
  data: unknown;
  expiresAt: number;
}

export class CevvoError extends Error {
  readonly status: number;
  readonly code: string;
  readonly retryAfter: number | null;
  readonly rateLimit: RateLimitInfo | null;

  constructor(
    message: string,
    opts: {
      status: number;
      code: string;
      retryAfter?: number | null;
      rateLimit?: RateLimitInfo | null;
    },
  ) {
    super(message);
    this.name = "CevvoError";
    this.status = opts.status;
    this.code = opts.code;
    this.retryAfter = opts.retryAfter ?? null;
    this.rateLimit = opts.rateLimit ?? null;
  }
}

export interface PriceClientOptions {
  apiKey?: string;
  baseUrl?: string;
  fetch?: typeof fetch;
  timeoutMs?: number;
  cacheTtlMs?: number;
  redact?: (text: string) => string;
}

function normalizeBaseUrl(baseUrl?: string): string {
  const trimmed = (baseUrl ?? DEFAULT_BASE_URL).replace(/\/+$/, "");
  return trimmed.endsWith("/v1") ? trimmed : `${trimmed}/v1`;
}

function parseIntHeader(headers: Headers, name: string): number | null {
  const raw = headers.get(name);
  if (raw === null || raw.trim() === "") return null;
  const n = Number(raw);
  return Number.isFinite(n) ? Math.trunc(n) : null;
}

function parseRateLimit(headers: Headers): RateLimitInfo | null {
  const limit = parseIntHeader(headers, "x-ratelimit-limit");
  const remaining = parseIntHeader(headers, "x-ratelimit-remaining");
  const reset = parseIntHeader(headers, "x-ratelimit-reset");
  if (limit === null || remaining === null || reset === null) return null;
  return { limit, remaining, reset };
}

function encodeSegment(value: string, label: string): string {
  const trimmed = value.trim();
  if (!trimmed) {
    throw new TypeError(`${label} must be a non-empty string.`);
  }
  return encodeURIComponent(trimmed);
}

function roundUsd(value: number): number {
  return Math.round(value * 1e6) / 1e6;
}

export function matchesKind(sandbox: Pick<SandboxSummary, "category">, kind?: string): boolean {
  if (!kind || kind.trim() === "" || kind.trim().toLowerCase() === "all") {
    return true;
  }
  const normalized = kind.trim().toLowerCase();
  const group = KIND_GROUPS[normalized];
  if (group) {
    return group.includes(sandbox.category.toLowerCase());
  }
  return sandbox.category.toLowerCase() === normalized;
}

/**
 * Compute hourly USD cost for a sandbox record at the requested size.
 * Follows the repository pricing formula in sdk/mcp/src/pricing.ts.
 */
export function estimateHourlyUsd(
  sandbox: Pick<
    SandboxSummary,
    | "category"
    | "cpu_usd_per_vcpu_hour"
    | "ram_usd_per_gib_hour"
    | "session_usd_per_hour"
    | "ref_2cpu_4gib_hour_usd"
  >,
  vcpu: number,
  memoryGiB: number,
): number | null {
  const isBrowser = sandbox.category === "browser";
  const cpu = sandbox.cpu_usd_per_vcpu_hour;
  const ram = sandbox.ram_usd_per_gib_hour;
  const session = sandbox.session_usd_per_hour;

  if (!isBrowser && typeof cpu === "number" && typeof ram === "number") {
    return roundUsd(cpu * vcpu + ram * memoryGiB);
  }
  if (typeof session === "number") {
    return roundUsd(session);
  }
  if (vcpu === 2 && memoryGiB === 4 && typeof sandbox.ref_2cpu_4gib_hour_usd === "number") {
    return roundUsd(sandbox.ref_2cpu_4gib_hour_usd);
  }
  return null;
}

/** Pick the smallest fixed size tier that meets or exceeds vcpu and memoryGiB. */
export function selectFixedSize(
  tiers: readonly FixedSizeTier[],
  vcpu: number,
  memoryGiB: number,
): FixedSizeTier | null {
  const fitting = tiers.filter((tier) => tier.vcpu >= vcpu && tier.memoryGiB >= memoryGiB);
  if (fitting.length === 0) return null;
  fitting.sort((a, b) => a.vcpu - b.vcpu || a.memoryGiB - b.memoryGiB);
  return fitting[0] ?? null;
}

function isTruthyCapability(value: unknown): boolean {
  if (typeof value === "boolean") return value;
  if (typeof value === "number") return Number.isFinite(value) && value > 0;
  if (Array.isArray(value)) return value.length > 0;
  if (typeof value === "string") {
    const trimmed = value.trim();
    return trimmed.length > 0 && !NEGATIVE_VALUE_RE.test(trimmed);
  }
  return false;
}

/** Return human-readable descriptions of any requested capabilities missing from a /v1/prices record. */
export function findUnmetNeeds(
  record: SandboxSummary | undefined,
  needs: readonly string[],
): string[] {
  const unmet: string[] = [];
  for (const raw of needs) {
    const need = raw.trim().toLowerCase();
    if (!need) continue;
    if (!record) {
      unmet.push(`${raw.trim()} (no price catalog record)`);
      continue;
    }
    if (need === "persistence") {
      if (!isTruthyCapability(record.persistence)) unmet.push(raw.trim());
      continue;
    }
    if (need === "gpu") {
      if (!isTruthyCapability(record.gpu)) unmet.push(raw.trim());
      continue;
    }
    if (need === "open_source" || need === "open-source") {
      if (!isTruthyCapability(record.open_source)) unmet.push(raw.trim());
      continue;
    }
    if (need === "self_host" || need === "self-host") {
      if (record.self_host !== true) unmet.push(raw.trim());
      continue;
    }
    if (need === "free_tier" || need === "free-tier") {
      const hasCredit = typeof record.free_credit_usd === "number" && record.free_credit_usd > 0;
      if (!isTruthyCapability(record.free_tier) && !hasCredit) unmet.push(raw.trim());
      continue;
    }
    const fieldKey = Object.prototype.hasOwnProperty.call(record, need)
      ? need
      : need.replace(/-/g, "_");
    if (!Object.prototype.hasOwnProperty.call(record, fieldKey)) {
      unmet.push(`${raw.trim()} (not in /v1/prices)`);
      continue;
    }
    if (!isTruthyCapability(record[fieldKey])) {
      unmet.push(raw.trim());
    }
  }
  return unmet;
}

/** Format USD values matching sdk/mcp/src/pricing.ts. */
export function formatUsd(n: number | null | undefined): string {
  if (n === null || n === undefined || Number.isNaN(n)) return "-";
  if (n === 0) return "$0";
  if (n >= 1000) return `$${Math.round(n).toLocaleString("en-US")}`;
  if (n >= 1) return `$${n.toFixed(2)}`;
  if (n >= 0.1) return `$${n.toFixed(3).replace(/0$/, "")}`;
  return `$${Number(n.toPrecision(2)).toString()}`;
}

export class PriceClient {
  readonly baseUrl: string;
  #apiKey: string | undefined;
  #fetchImpl: typeof fetch;
  #timeoutMs: number | undefined;
  #cacheTtlMs: number;
  #redact: (text: string) => string;
  #cache = new Map<string, CacheEntry>();
  #lastRateLimit: RateLimitInfo | null = null;

  constructor(options: PriceClientOptions = {}) {
    this.#apiKey = options.apiKey?.trim() || undefined;
    this.baseUrl = normalizeBaseUrl(options.baseUrl);
    this.#fetchImpl = options.fetch ?? globalThis.fetch;
    if (typeof this.#fetchImpl !== "function") {
      throw new Error("No fetch implementation available. Pass options.fetch or use Node 18+.");
    }
    this.#timeoutMs = options.timeoutMs;
    this.#cacheTtlMs = options.cacheTtlMs ?? DEFAULT_CACHE_TTL_MS;
    const baseRedact = options.redact ?? ((text: string) => text);
    const keyRedact = createRedactor([this.#apiKey]);
    this.#redact = (text: string) => keyRedact(baseRedact(text));
  }

  get hasApiKey(): boolean {
    return Boolean(this.#apiKey);
  }

  get lastRateLimit(): RateLimitInfo | null {
    return this.#lastRateLimit;
  }

  clearCache(): void {
    this.#cache.clear();
  }

  /** Fetch the full sandbox catalog payload from GET /v1/prices. */
  async raw(options?: RequestOptions): Promise<PricesResponse> {
    return this.#get<PricesResponse>("/prices", options);
  }

  /** Fetch sandbox records from GET /v1/prices sorted cheapest first by 2 vCPU / 4 GiB rate (unpriced last). */
  async sandboxes(query: SandboxPriceQuery = {}): Promise<SandboxSummary[]> {
    const res = await this.raw(query);
    let items = [...res.sandboxes];
    if (query.kind) {
      items = items.filter((item) => matchesKind(item, query.kind));
    }
    if (query.max !== undefined) {
      items = items.filter(
        (item) =>
          typeof item.ref_2cpu_4gib_hour_usd === "number" &&
          item.ref_2cpu_4gib_hour_usd <= query.max!,
      );
    }
    const refRank = (value: number | null): number =>
      typeof value === "number" && Number.isFinite(value) ? value : Number.POSITIVE_INFINITY;
    items.sort((a, b) => refRank(a.ref_2cpu_4gib_hour_usd) - refRank(b.ref_2cpu_4gib_hour_usd));
    if (query.limit !== undefined) {
      if (!Number.isFinite(query.limit) || query.limit < 0) {
        throw new RangeError("limit must be a non-negative number.");
      }
      items = items.slice(0, Math.trunc(query.limit));
    }
    return items;
  }

  /** Fetch GPU chip summaries from GET /v1/gpus. */
  async gpus(options?: RequestOptions): Promise<GpuSummary[]> {
    const res = await this.#get<GpusResponse>("/gpus", options);
    return res.chips;
  }

  /** Fetch per-cloud GPU offers for one chip from GET /v1/gpus/{chip}. Requires CEVVO_API_KEY. */
  async gpu(chip: string, options?: RequestOptions): Promise<GpuDetailResponse> {
    return this.#get<GpuDetailResponse>(`/gpus/${encodeSegment(chip, "chip")}`, options);
  }

  /** Fetch model pricing summaries from GET /v1/models with optional maker and limit filters. */
  async models(query: ModelPriceQuery = {}): Promise<ModelSummary[]> {
    const res = await this.#get<ModelsResponse>("/models", query);
    let items = res.models;
    if (query.maker?.trim()) {
      const target = query.maker.trim().toLowerCase();
      items = items.filter((item) => item.maker.toLowerCase() === target);
    }
    if (query.limit !== undefined) {
      if (!Number.isFinite(query.limit) || query.limit < 0) {
        throw new RangeError("limit must be a non-negative number.");
      }
      items = items.slice(0, Math.trunc(query.limit));
    }
    return items;
  }

  /** Fetch model detail pricing from GET /v1/models/{slug}. Requires CEVVO_API_KEY. */
  async model(slug: string, options?: RequestOptions): Promise<ModelDetailResponse> {
    return this.#get<ModelDetailResponse>(`/models/${encodeSegment(slug, "slug")}`, options);
  }

  toJSON(): Record<string, unknown> {
    return { baseUrl: this.baseUrl, hasApiKey: this.hasApiKey };
  }

  [Symbol.for("nodejs.util.inspect.custom")](): Record<string, unknown> {
    return this.toJSON();
  }

  async #get<T>(routePath: string, options?: RequestOptions): Promise<T> {
    const now = Date.now();
    const cached = this.#cache.get(routePath);
    if (cached && cached.expiresAt > now) {
      return cached.data as T;
    }

    const headers: Record<string, string> = { accept: "application/json" };
    if (this.#apiKey) {
      headers.authorization = `Bearer ${this.#apiKey}`;
    }

    const timeout = options?.timeoutMs ?? this.#timeoutMs;
    let signal = options?.signal;
    let timer: ReturnType<typeof setTimeout> | undefined;
    let controller: AbortController | undefined;

    if (timeout !== undefined && timeout > 0) {
      controller = new AbortController();
      timer = setTimeout(
        () => controller?.abort(new Error(`Request timed out after ${timeout} ms.`)),
        timeout,
      );
      if (signal) {
        if (signal.aborted) {
          controller.abort(signal.reason);
        } else {
          signal.addEventListener("abort", () => controller?.abort(signal?.reason), { once: true });
        }
      }
      signal = controller.signal;
    }

    let res: Response;
    try {
      res = await this.#fetchImpl(`${this.baseUrl}${routePath}`, {
        method: "GET",
        headers,
        signal,
      });
    } catch (err) {
      throw new Error(`Cevvo API request failed: ${sanitizeMessage(err, this.#redact)}`);
    } finally {
      if (timer !== undefined) clearTimeout(timer);
    }

    const rateLimit = parseRateLimit(res.headers);
    if (rateLimit) {
      this.#lastRateLimit = rateLimit;
    }

    const text = await res.text();
    let parsed: unknown = null;
    if (text) {
      try {
        parsed = JSON.parse(text);
      } catch {
        parsed = null;
      }
    }

    if (!res.ok) {
      const envelope = (parsed && typeof parsed === "object" ? parsed : {}) as ErrorEnvelope;
      const code = this.#redact(envelope.error?.type ?? `http_${res.status}`);
      const rawMessage = envelope.error?.message ?? `Request failed with HTTP ${res.status}.`;
      const retryAfter = parseIntHeader(res.headers, "retry-after");
      throw new CevvoError(this.#redact(rawMessage), {
        status: res.status,
        code,
        retryAfter,
        rateLimit,
      });
    }

    if (parsed === null) {
      throw new CevvoError("Expected a JSON response from the Cevvo API.", {
        status: res.status,
        code: "invalid_response",
        rateLimit,
      });
    }

    if (this.#cacheTtlMs > 0) {
      this.#cache.set(routePath, { data: parsed, expiresAt: now + this.#cacheTtlMs });
    }

    return parsed as T;
  }
}
