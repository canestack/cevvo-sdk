/**
 * Vast.ai GPU adapter using plain HTTPS fetch.
 *
 * Verified sources (checked 11 Dec 2026):
 * - Server https://console.vast.ai, header Authorization: Bearer <VAST_API_KEY>
 * - Search offers: https://docs.vast.ai/api-reference/search/search-offers
 *   (POST /api/v0/bundles; type is "ondemand" or "bid"; returns { offers })
 * - Create instance: https://docs.vast.ai/api-reference/instances/create-instance
 *   (PUT /api/v0/asks/{id} -> { success, new_contract }; note: Vast.ai's prose "Key Quirks"
 *    section mentions POST while its OpenAPI operation is put /api/v0/asks/{id})
 * - Account SSH keys (must be registered prior to creating an instance):
 *   https://docs.vast.ai/api-reference/accounts/show-ssh-keys (GET /api/v0/ssh)
 *   https://docs.vast.ai/api-reference/accounts/create-ssh-key (POST /api/v0/ssh { ssh_key })
 * - Show instance: https://docs.vast.ai/api-reference/instances/show-instance
 *   (GET /api/v0/instances/{id} -> { instances: Instance })
 * - Show instances: https://docs.vast.ai/api-reference/instances/show-instances
 *   (GET /api/v1/instances?after_token=... -> { instances: Instance[], next_token })
 * - Destroy instance: https://docs.vast.ai/api-reference/instances/destroy-instance
 *   (DELETE /api/v0/instances/{id} -> { success })
 */

import type {
  AdapterContext,
  GpuAdapter,
  GpuAdapterHandle,
  GpuAdapterLaunchRequest,
  GpuAvailabilityRequest,
  GpuAvailabilityResult,
  GpuInfo,
  GpuSshInfo,
} from "../types.js";
import {
  formatSshInfo,
  matchesChipSlug,
  normalizeSshPublicKey,
  roundUsd,
  vastGpuQuery,
} from "./gpu-match.js";
import { parseJsonResponse, performFetch, requireCredential } from "./http.js";

const API_BASE_URL = "https://console.vast.ai";
const DEFAULT_IMAGE = "vastai/base-image:@vastai-automatic-tag";
const DEFAULT_DISK_GB = 32;

interface VastOffer {
  id: number;
  gpu_name: string;
  gpu_ram?: number;
  num_gpus: number;
  dph_total?: number;
  min_bid?: number;
  rentable?: boolean;
  geolocation?: string | null;
}

interface VastPortMapping {
  HostIp?: string;
  HostPort?: string | number;
}

interface VastInstance {
  id: number | string;
  actual_status?: string | null;
  cur_state?: string | null;
  intended_status?: string | null;
  gpu_name?: string;
  num_gpus?: number;
  dph_total?: number;
  is_bid?: boolean;
  image_uuid?: string;
  geolocation?: string | null;
  ssh_host?: string | null;
  ssh_port?: number | null;
  public_ipaddr?: string | null;
  ports?: Record<string, VastPortMapping[]> | null;
  start_date?: number | null;
}

interface VastAccountSshKey {
  id: number;
  key: string;
}

interface VastTarget {
  offerId: number;
  bidPrice?: number;
  geolocation?: string;
}

function authHeaders(apiKey: string, extra?: Record<string, string>): Record<string, string> {
  return {
    Authorization: `Bearer ${apiKey}`,
    ...extra,
  };
}

function isVastTarget(value: unknown): value is VastTarget {
  if (!value || typeof value !== "object") return false;
  const record = value as Record<string, unknown>;
  return typeof record.offerId === "number" && Number.isFinite(record.offerId);
}

function extractSsh(instance: VastInstance): GpuSshInfo | null {
  if (instance.ssh_host && typeof instance.ssh_port === "number" && instance.ssh_port > 0) {
    return formatSshInfo("root", instance.ssh_host, instance.ssh_port);
  }
  const mappedPortRaw = instance.ports?.["22/tcp"]?.[0]?.HostPort;
  const mappedPort = mappedPortRaw !== undefined ? Number(mappedPortRaw) : NaN;
  if (instance.public_ipaddr && Number.isFinite(mappedPort) && mappedPort > 0) {
    return formatSshInfo("root", instance.public_ipaddr, mappedPort);
  }
  return null;
}

function instanceToFields(instance: VastInstance): Omit<GpuInfo, "id" | "provider"> {
  const status = instance.actual_status || instance.cur_state || instance.intended_status || "unknown";
  const count = typeof instance.num_gpus === "number" ? instance.num_gpus : undefined;
  const usdPerHour =
    typeof instance.dph_total === "number" && Number.isFinite(instance.dph_total)
      ? roundUsd(instance.dph_total)
      : undefined;
  const usdPerGpuHour =
    usdPerHour !== undefined && count !== undefined && count > 0
      ? roundUsd(usdPerHour / count)
      : undefined;
  const createdAt =
    typeof instance.start_date === "number" && Number.isFinite(instance.start_date) && instance.start_date > 0
      ? new Date(instance.start_date * 1000).toISOString()
      : undefined;
  return {
    providerId: String(instance.id),
    status,
    ...(instance.gpu_name ? { chip: instance.gpu_name } : {}),
    ...(count !== undefined ? { count } : {}),
    ...(typeof instance.is_bid === "boolean"
      ? { pricing: instance.is_bid ? "spot" : "on-demand" }
      : {}),
    ...(instance.geolocation ? { region: instance.geolocation } : {}),
    ...(instance.image_uuid ? { image: instance.image_uuid } : {}),
    ...(usdPerHour !== undefined ? { usdPerHour } : {}),
    ...(usdPerGpuHour !== undefined ? { usdPerGpuHour } : {}),
    ssh: extractSsh(instance),
    ...(createdAt ? { createdAt } : {}),
  };
}

function buildHandle(instance: VastInstance, apiKey: string, ctx: AdapterContext): GpuAdapterHandle {
  const fields = instanceToFields(instance);
  return {
    providerId: fields.providerId,
    status: fields.status,
    ...(fields.chip !== undefined ? { chip: fields.chip } : {}),
    ...(fields.count !== undefined ? { count: fields.count } : {}),
    ...(fields.pricing !== undefined ? { pricing: fields.pricing } : {}),
    ...(fields.region !== undefined ? { region: fields.region } : {}),
    ...(fields.image !== undefined ? { image: fields.image } : {}),
    ...(fields.usdPerHour !== undefined ? { usdPerHour: fields.usdPerHour } : {}),
    ssh: fields.ssh ?? null,
    ...(fields.createdAt !== undefined ? { createdAt: fields.createdAt } : {}),
    async stop(): Promise<void> {
      await destroyInstance(fields.providerId, apiKey, ctx);
    },
  };
}

async function destroyInstance(
  providerId: string,
  apiKey: string,
  ctx: AdapterContext,
): Promise<void> {
  const res = await performFetch(
    ctx.fetch,
    `${API_BASE_URL}/api/v0/instances/${encodeURIComponent(providerId)}`,
    {
      method: "DELETE",
      headers: authHeaders(apiKey),
    },
    "Vast.ai",
    ctx.redact,
  );
  const text = await res.text();
  if (!text) return;
  let parsed: { success?: boolean; msg?: string } | null = null;
  try {
    parsed = JSON.parse(text) as { success?: boolean; msg?: string };
  } catch {
    return;
  }
  if (parsed?.success === false) {
    throw new Error(`Vast.ai failed to destroy instance: ${ctx.redact(parsed.msg ?? "unknown error")}`);
  }
}

async function ensureSshKeyRegistered(
  sshPublicKey: string,
  apiKey: string,
  ctx: AdapterContext,
): Promise<void> {
  const trimmed = sshPublicKey.trim();
  const targetBody = normalizeSshPublicKey(trimmed);

  const listRes = await performFetch(
    ctx.fetch,
    `${API_BASE_URL}/api/v0/ssh`,
    {
      method: "GET",
      headers: authHeaders(apiKey),
    },
    "Vast.ai",
    ctx.redact,
  );
  const existing = await parseJsonResponse<VastAccountSshKey[]>(listRes, "Vast.ai", ctx.redact);
  if (Array.isArray(existing) && existing.some((item) => normalizeSshPublicKey(item.key) === targetBody)) {
    return;
  }

  await performFetch(
    ctx.fetch,
    `${API_BASE_URL}/api/v0/ssh`,
    {
      method: "POST",
      headers: authHeaders(apiKey, { "Content-Type": "application/json" }),
      body: JSON.stringify({ ssh_key: trimmed }),
    },
    "Vast.ai",
    ctx.redact,
  );
}

function offerLabelWithRam(offer: VastOffer): string {
  if (typeof offer.gpu_ram !== "number" || !Number.isFinite(offer.gpu_ram)) {
    return offer.gpu_name;
  }
  const gb = Math.round(offer.gpu_ram / 1024);
  return `${offer.gpu_name} ${gb}GB`;
}

async function queryAvailability(
  req: GpuAvailabilityRequest,
  ctx: AdapterContext,
): Promise<GpuAvailabilityResult> {
  const apiKey = requireCredential(ctx.credentials, "VAST_API_KEY", "Vast.ai");
  const query = vastGpuQuery(req.chip);
  const isSpot = req.pricing === "spot";
  const body: Record<string, unknown> = {
    limit: 25,
    type: isSpot ? "bid" : "ondemand",
    verified: { eq: true },
    rentable: { eq: true },
    rented: { eq: false },
    num_gpus: { eq: req.count },
    gpu_name: { in: query.names },
    order: [[isSpot ? "min_bid" : "dph_total", "asc"]],
  };
  if (query.minRamMb !== undefined || query.maxRamMb !== undefined) {
    body.gpu_ram = {
      ...(query.minRamMb !== undefined ? { gte: query.minRamMb } : {}),
      ...(query.maxRamMb !== undefined ? { lte: query.maxRamMb } : {}),
    };
  }

  const res = await performFetch(
    ctx.fetch,
    `${API_BASE_URL}/api/v0/bundles`,
    {
      method: "POST",
      headers: authHeaders(apiKey, { "Content-Type": "application/json" }),
      body: JSON.stringify(body),
    },
    "Vast.ai",
    ctx.redact,
  );
  const payload = await parseJsonResponse<{ offers?: VastOffer[] }>(res, "Vast.ai", ctx.redact);
  const offers = Array.isArray(payload.offers) ? payload.offers : [];
  const requestedRegion = req.region?.trim().toLowerCase() || undefined;

  const matching: { offer: VastOffer; totalUsd: number }[] = [];
  for (const offer of offers) {
    if (offer.rentable === false) continue;
    if (offer.num_gpus !== req.count) continue;
    if (!matchesChipSlug(req.chip, [offer.gpu_name, offerLabelWithRam(offer)])) continue;
    if (requestedRegion && !(offer.geolocation ?? "").toLowerCase().includes(requestedRegion)) {
      continue;
    }
    const rawPrice = isSpot ? offer.min_bid : offer.dph_total;
    if (typeof rawPrice !== "number" || !Number.isFinite(rawPrice) || rawPrice <= 0) continue;
    matching.push({ offer, totalUsd: roundUsd(rawPrice) });
  }

  matching.sort((a, b) => a.totalUsd - b.totalUsd);
  const cheapest = matching[0];
  if (!cheapest) {
    const regionSuffix = requestedRegion ? ` matching region "${req.region}"` : "";
    return {
      available: false,
      reason: `no live ${req.pricing} capacity for ${req.count}x ${req.chip} on Vast.ai${regionSuffix}`,
    };
  }

  return {
    available: true,
    usdPerHour: cheapest.totalUsd,
    usdPerGpuHour: roundUsd(cheapest.totalUsd / req.count),
    ...(cheapest.offer.geolocation ? { region: cheapest.offer.geolocation } : {}),
    target: {
      offerId: cheapest.offer.id,
      ...(isSpot ? { bidPrice: cheapest.totalUsd } : {}),
      ...(cheapest.offer.geolocation ? { geolocation: cheapest.offer.geolocation } : {}),
    } satisfies VastTarget,
  };
}

export const vastAdapter: GpuAdapter = {
  id: "vast",
  cloudAliases: ["vast", "vast.ai", "vastai"],

  checkAvailability: queryAvailability,

  async launch(req: GpuAdapterLaunchRequest, ctx: AdapterContext): Promise<GpuAdapterHandle> {
    const apiKey = requireCredential(ctx.credentials, "VAST_API_KEY", "Vast.ai");

    let target: VastTarget;
    if (isVastTarget(req.target)) {
      target = req.target;
    } else {
      const avail = await queryAvailability(
        { chip: req.chip, count: req.count, pricing: req.pricing, region: req.region },
        ctx,
      );
      if (!avail.available || !isVastTarget(avail.target)) {
        throw new Error(avail.reason ?? `No live capacity for ${req.count}x ${req.chip} on Vast.ai.`);
      }
      target = avail.target;
    }

    if (req.sshPublicKey?.trim()) {
      await ensureSshKeyRegistered(req.sshPublicKey, apiKey, ctx);
    }

    const body: Record<string, unknown> = {
      image: req.image?.trim() || DEFAULT_IMAGE,
      runtype: "ssh",
      disk: DEFAULT_DISK_GB,
      target_state: "running",
    };
    if (req.name?.trim()) {
      body.label = req.name.trim();
    }
    if (req.pricing === "spot" && target.bidPrice !== undefined) {
      body.price = target.bidPrice;
    }

    const res = await performFetch(
      ctx.fetch,
      `${API_BASE_URL}/api/v0/asks/${encodeURIComponent(String(target.offerId))}`,
      {
        method: "PUT",
        headers: authHeaders(apiKey, { "Content-Type": "application/json" }),
        body: JSON.stringify(body),
      },
      "Vast.ai",
      ctx.redact,
    );
    const created = await parseJsonResponse<{
      success?: boolean;
      new_contract?: number | string;
      msg?: string;
    }>(res, "Vast.ai", ctx.redact);
    if (created.success === false || created.new_contract === undefined || created.new_contract === null) {
      throw new Error(
        `Vast.ai did not create an instance: ${ctx.redact(created.msg ?? "missing new_contract")}`,
      );
    }

    const contractId = String(created.new_contract);
    return vastAdapter.get(contractId, ctx);
  },

  async get(providerId: string, ctx: AdapterContext): Promise<GpuAdapterHandle> {
    const apiKey = requireCredential(ctx.credentials, "VAST_API_KEY", "Vast.ai");
    const res = await performFetch(
      ctx.fetch,
      `${API_BASE_URL}/api/v0/instances/${encodeURIComponent(providerId)}`,
      {
        method: "GET",
        headers: authHeaders(apiKey),
      },
      "Vast.ai",
      ctx.redact,
    );
    const detail = await parseJsonResponse<{ instances?: VastInstance }>(res, "Vast.ai", ctx.redact);
    const instance = detail.instances;
    if (!instance || instance.id === undefined) {
      throw new Error(`Vast.ai returned no instance details for id "${providerId}".`);
    }
    return buildHandle(instance, apiKey, ctx);
  },

  async list(ctx: AdapterContext): Promise<Omit<GpuInfo, "id" | "provider">[]> {
    const apiKey = requireCredential(ctx.credentials, "VAST_API_KEY", "Vast.ai");
    const results: Omit<GpuInfo, "id" | "provider">[] = [];
    const seenTokens = new Set<string>();
    let afterToken: string | undefined;

    while (true) {
      const url = afterToken
        ? `${API_BASE_URL}/api/v1/instances?after_token=${encodeURIComponent(afterToken)}`
        : `${API_BASE_URL}/api/v1/instances`;
      const res = await performFetch(
        ctx.fetch,
        url,
        {
          method: "GET",
          headers: authHeaders(apiKey),
        },
        "Vast.ai",
        ctx.redact,
      );
      const page = await parseJsonResponse<{
        instances?: VastInstance[];
        next_token?: string | null;
      }>(res, "Vast.ai", ctx.redact);
      const items = Array.isArray(page.instances) ? page.instances : [];
      for (const instance of items) {
        results.push(instanceToFields(instance));
      }
      const next = page.next_token ?? undefined;
      if (!next || seenTokens.has(next)) break;
      seenTokens.add(next);
      afterToken = next;
    }

    return results;
  },

  async stop(providerId: string, ctx: AdapterContext): Promise<void> {
    const apiKey = requireCredential(ctx.credentials, "VAST_API_KEY", "Vast.ai");
    await destroyInstance(providerId, apiKey, ctx);
  },
};
