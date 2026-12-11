/**
 * Runpod GPU adapter using plain HTTPS fetch against Runpod REST API v2.
 *
 * Verified sources (checked 11 Dec 2026):
 * - Overview & auth: https://docs.runpod.io/api-reference-v2/overview
 *   (base URL https://api.runpod.io, header Authorization: Bearer <RUNPOD_API_KEY>;
 *    legacy REST v1 retired 15 Nov 2026)
 * - List GPU types (pricing & availability):
 *   https://docs.runpod.io/api-reference-v2/catalog/list-gpu-types
 *   (GET /v2/catalog/gpus?include=AVAILABILITY&product=POD&count=<n>;
 *    price.secure and price.community are USD per single GPU-hour)
 * - Create pod: https://docs.runpod.io/api-reference-v2/pods/create-a-pod
 *   (POST /v2/pods with name, image, gpu: { id, count }, cloud, ports, startSsh, env.PUBLIC_KEY)
 * - Get pod: https://docs.runpod.io/api-reference-v2/pods/get-a-pod
 *   (GET /v2/pods/{id})
 * - List pods: https://docs.runpod.io/api-reference-v2/pods/list-pods
 *   (GET /v2/pods -> { pods, pagination })
 * - Terminate pod: https://docs.runpod.io/api-reference-v2/pods/terminate-a-pod
 *   (DELETE /v2/pods/{id} -> 204; permanently releases compute)
 *
 * Notes:
 * - Runpod REST API v2 supports on-demand pods only (no spot/interruptible endpoint;
 *   legacy GraphQL podRentInterruptable is deprecated with no v2 equivalent).
 * - Passing sshPublicKey sets env.PUBLIC_KEY alongside startSsh: true instead of calling
 *   PUT /v2/account/ssh-keys, which would overwrite all keys registered on the account.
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
import { formatSshInfo, matchesChipSlug, roundUsd } from "./gpu-match.js";
import { parseJsonResponse, performFetch, requireCredential } from "./http.js";

const API_BASE_URL = "https://api.runpod.io";
const DEFAULT_IMAGE = "runpod/pytorch:1.0.2-cu1281-torch280-ubuntu2404";

type RunpodCloud = "SECURE" | "COMMUNITY";

interface RunpodDataCenter {
  id: string;
  name?: string;
  availability?: string | null;
}

interface RunpodGpuType {
  id: string;
  name: string;
  memory?: number;
  secure: boolean;
  community: boolean;
  price: {
    secure?: number | null;
    community?: number | null;
  };
  maxCount: {
    secure?: number | null;
    community?: number | null;
  };
  availability?: string | null;
  dataCenters?: RunpodDataCenter[];
}

interface RunpodCatalogResponse {
  gpus: RunpodGpuType[];
}

interface RunpodSshEndpoint {
  host: string;
  port: number;
  username: string;
  command?: string;
}

interface RunpodPod {
  id: string;
  name?: string;
  status?: string;
  image?: string;
  cloud?: string;
  dataCenterId?: string | null;
  gpu?: {
    id: string;
    count: number;
  };
  cost?: number | null;
  ssh?: {
    direct?: RunpodSshEndpoint | null;
    proxy?: RunpodSshEndpoint | null;
  } | null;
  createdAt?: string;
}

interface RunpodListPodsResponse {
  pods: RunpodPod[];
  pagination?: {
    nextCursor?: string | null;
    hasNextPage?: boolean;
  };
}

interface RunpodTarget {
  gpuId: string;
  cloud: RunpodCloud;
  dataCenterId?: string;
}

function authHeaders(apiKey: string, extra?: Record<string, string>): Record<string, string> {
  return {
    Authorization: `Bearer ${apiKey}`,
    ...extra,
  };
}

function isInStock(availability: string | null | undefined): boolean {
  if (!availability) return false;
  return availability.trim().toUpperCase() !== "NONE";
}

function extractSsh(pod: RunpodPod): GpuSshInfo | null {
  const status = (pod.status ?? "").toUpperCase();
  const isStopped = status === "EXITED" || status === "TERMINATED";
  // Runpod docs note ssh.direct may linger on stopped pods, so only surface it while active/starting.
  const direct = !isStopped ? pod.ssh?.direct : null;
  const endpoint = direct ?? pod.ssh?.proxy ?? null;
  if (!endpoint?.host || !endpoint.username) return null;
  return formatSshInfo(endpoint.username, endpoint.host, endpoint.port ?? 22, endpoint.command);
}

function buildHandle(pod: RunpodPod, apiKey: string, ctx: AdapterContext): GpuAdapterHandle {
  const podId = pod.id;
  const count = typeof pod.gpu?.count === "number" ? pod.gpu.count : undefined;
  const usdPerHour = typeof pod.cost === "number" && Number.isFinite(pod.cost) ? roundUsd(pod.cost) : undefined;
  return {
    providerId: podId,
    status: (pod.status ?? "unknown").toLowerCase(),
    ...(pod.gpu?.id ? { chip: pod.gpu.id } : {}),
    ...(count !== undefined ? { count } : {}),
    pricing: "on-demand",
    ...(pod.dataCenterId ? { region: pod.dataCenterId } : {}),
    ...(pod.image ? { image: pod.image } : {}),
    ...(usdPerHour !== undefined ? { usdPerHour } : {}),
    ssh: extractSsh(pod),
    ...(pod.createdAt ? { createdAt: pod.createdAt } : {}),
    async stop(): Promise<void> {
      await terminatePod(podId, apiKey, ctx);
    },
  };
}

async function terminatePod(podId: string, apiKey: string, ctx: AdapterContext): Promise<void> {
  await performFetch(
    ctx.fetch,
    `${API_BASE_URL}/v2/pods/${encodeURIComponent(podId)}`,
    {
      method: "DELETE",
      headers: authHeaders(apiKey),
    },
    "RunPod",
    ctx.redact,
  );
}

function isRunpodTarget(value: unknown): value is RunpodTarget {
  if (!value || typeof value !== "object") return false;
  const record = value as Record<string, unknown>;
  return (
    typeof record.gpuId === "string" &&
    record.gpuId.length > 0 &&
    (record.cloud === "SECURE" || record.cloud === "COMMUNITY")
  );
}

async function queryAvailability(
  req: GpuAvailabilityRequest,
  ctx: AdapterContext,
): Promise<GpuAvailabilityResult> {
  if (req.pricing === "spot") {
    return {
      available: false,
      reason: "RunPod REST API v2 supports on-demand pods only",
    };
  }

  const apiKey = requireCredential(ctx.credentials, "RUNPOD_API_KEY", "RunPod");
  const params = new URLSearchParams({
    include: "AVAILABILITY",
    product: "POD",
    count: String(req.count),
  });
  const res = await performFetch(
    ctx.fetch,
    `${API_BASE_URL}/v2/catalog/gpus?${params.toString()}`,
    {
      method: "GET",
      headers: authHeaders(apiKey),
    },
    "RunPod",
    ctx.redact,
  );
  const catalog = await parseJsonResponse<RunpodCatalogResponse>(res, "RunPod", ctx.redact);
  const gpus = Array.isArray(catalog.gpus) ? catalog.gpus : [];

  const matches = gpus.filter((gpu) => {
    const withMem = typeof gpu.memory === "number" ? `${gpu.name} ${gpu.memory}GB` : undefined;
    return matchesChipSlug(req.chip, [gpu.id, gpu.name, withMem]);
  });

  if (matches.length === 0) {
    return { available: false, reason: `chip "${req.chip}" not found in RunPod catalog` };
  }

  const requestedRegion = req.region?.trim().toLowerCase() || undefined;
  let maxSeenCount = 0;
  let sawRegionMatch = false;
  let sawCapacity = false;
  let best: {
    gpuId: string;
    cloud: RunpodCloud;
    unitPrice: number;
    dataCenterId?: string;
  } | null = null;

  for (const gpu of matches) {
    const dataCenters = Array.isArray(gpu.dataCenters) ? gpu.dataCenters : [];
    let chosenDc: string | undefined;
    let hasStock: boolean;

    if (requestedRegion) {
      const dc = dataCenters.find((entry) => entry.id.toLowerCase() === requestedRegion);
      if (!dc) continue;
      sawRegionMatch = true;
      hasStock = dc.availability !== undefined ? isInStock(dc.availability) : isInStock(gpu.availability);
      chosenDc = dc.id;
    } else {
      const openDc = dataCenters.find((entry) => isInStock(entry.availability));
      hasStock = gpu.availability !== undefined && gpu.availability !== null
        ? isInStock(gpu.availability)
        : Boolean(openDc);
      chosenDc = openDc?.id;
    }

    if (!hasStock) continue;
    sawCapacity = true;

    const tiers: readonly { cloud: RunpodCloud; enabled: boolean; max: number | null | undefined; price: number | null | undefined }[] = [
      { cloud: "COMMUNITY", enabled: gpu.community, max: gpu.maxCount?.community, price: gpu.price?.community },
      { cloud: "SECURE", enabled: gpu.secure, max: gpu.maxCount?.secure, price: gpu.price?.secure },
    ];

    for (const tier of tiers) {
      if (!tier.enabled) continue;
      if (typeof tier.max === "number" && tier.max > maxSeenCount) {
        maxSeenCount = tier.max;
      }
      if (typeof tier.max !== "number" || tier.max < req.count) continue;
      if (typeof tier.price !== "number" || !Number.isFinite(tier.price) || tier.price <= 0) continue;
      if (!best || tier.price < best.unitPrice) {
        best = {
          gpuId: gpu.id,
          cloud: tier.cloud,
          unitPrice: roundUsd(tier.price),
          dataCenterId: chosenDc,
        };
      }
    }
  }

  if (!best) {
    if (requestedRegion && !sawRegionMatch) {
      return { available: false, reason: `region "${req.region}" does not offer "${req.chip}" on RunPod` };
    }
    if (sawCapacity && maxSeenCount > 0 && maxSeenCount < req.count) {
      return {
        available: false,
        reason: `RunPod supports up to ${maxSeenCount}x ${req.chip} per pod (requested ${req.count})`,
      };
    }
    return { available: false, reason: `no live capacity for ${req.count}x ${req.chip} on RunPod` };
  }

  return {
    available: true,
    usdPerGpuHour: best.unitPrice,
    usdPerHour: roundUsd(best.unitPrice * req.count),
    ...(best.dataCenterId ? { region: best.dataCenterId } : {}),
    target: {
      gpuId: best.gpuId,
      cloud: best.cloud,
      ...(requestedRegion && best.dataCenterId ? { dataCenterId: best.dataCenterId } : {}),
    } satisfies RunpodTarget,
  };
}

export const runpodAdapter: GpuAdapter = {
  id: "runpod",
  cloudAliases: ["runpod"],

  checkAvailability: queryAvailability,

  async launch(req: GpuAdapterLaunchRequest, ctx: AdapterContext): Promise<GpuAdapterHandle> {
    if (req.pricing === "spot") {
      throw new Error("RunPod REST API v2 supports on-demand pods only.");
    }
    const apiKey = requireCredential(ctx.credentials, "RUNPOD_API_KEY", "RunPod");

    let target: RunpodTarget;
    if (isRunpodTarget(req.target)) {
      target = req.target;
    } else {
      const avail = await queryAvailability(
        { chip: req.chip, count: req.count, pricing: req.pricing, region: req.region },
        ctx,
      );
      if (!avail.available || !isRunpodTarget(avail.target)) {
        throw new Error(avail.reason ?? `No live capacity for ${req.count}x ${req.chip} on RunPod.`);
      }
      target = avail.target;
    }

    const nameSlug = req.chip.trim().toLowerCase().replace(/[^a-z0-9-]+/g, "-").replace(/^-|-$/g, "") || "gpu";
    const body: Record<string, unknown> = {
      name: req.name?.trim() || `cevvo-${nameSlug}-${req.count}x`,
      image: req.image?.trim() || DEFAULT_IMAGE,
      cloud: target.cloud,
      gpu: {
        id: target.gpuId,
        count: req.count,
      },
      ports: ["22/tcp"],
      startSsh: true,
    };

    if (target.dataCenterId) {
      body.dataCenterIds = [target.dataCenterId];
    } else if (req.region?.trim()) {
      body.dataCenterIds = [req.region.trim()];
    }

    if (req.sshPublicKey?.trim()) {
      body.env = { PUBLIC_KEY: req.sshPublicKey.trim() };
    }

    const res = await performFetch(
      ctx.fetch,
      `${API_BASE_URL}/v2/pods`,
      {
        method: "POST",
        headers: authHeaders(apiKey, { "Content-Type": "application/json" }),
        body: JSON.stringify(body),
      },
      "RunPod",
      ctx.redact,
    );
    const pod = await parseJsonResponse<RunpodPod>(res, "RunPod", ctx.redact);
    if (!pod.id) {
      throw new Error("RunPod did not return a pod id.");
    }
    return buildHandle(pod, apiKey, ctx);
  },

  async get(providerId: string, ctx: AdapterContext): Promise<GpuAdapterHandle> {
    const apiKey = requireCredential(ctx.credentials, "RUNPOD_API_KEY", "RunPod");
    const res = await performFetch(
      ctx.fetch,
      `${API_BASE_URL}/v2/pods/${encodeURIComponent(providerId)}`,
      {
        method: "GET",
        headers: authHeaders(apiKey),
      },
      "RunPod",
      ctx.redact,
    );
    const pod = await parseJsonResponse<RunpodPod>(res, "RunPod", ctx.redact);
    return buildHandle(pod, apiKey, ctx);
  },

  async list(ctx: AdapterContext): Promise<Omit<GpuInfo, "id" | "provider">[]> {
    const apiKey = requireCredential(ctx.credentials, "RUNPOD_API_KEY", "RunPod");
    const results: Omit<GpuInfo, "id" | "provider">[] = [];
    const seenCursors = new Set<string>();
    let cursor: string | undefined;

    while (true) {
      const url = cursor
        ? `${API_BASE_URL}/v2/pods?cursor=${encodeURIComponent(cursor)}`
        : `${API_BASE_URL}/v2/pods`;
      const res = await performFetch(
        ctx.fetch,
        url,
        {
          method: "GET",
          headers: authHeaders(apiKey),
        },
        "RunPod",
        ctx.redact,
      );
      const page = await parseJsonResponse<RunpodListPodsResponse>(res, "RunPod", ctx.redact);
      const pods = Array.isArray(page.pods) ? page.pods : [];
      for (const pod of pods) {
        if (!pod.gpu) continue;
        const usdPerHour =
          typeof pod.cost === "number" && Number.isFinite(pod.cost) ? roundUsd(pod.cost) : undefined;
        results.push({
          providerId: pod.id,
          status: (pod.status ?? "unknown").toLowerCase(),
          chip: pod.gpu.id,
          count: pod.gpu.count,
          pricing: "on-demand",
          ...(pod.dataCenterId ? { region: pod.dataCenterId } : {}),
          ...(pod.image ? { image: pod.image } : {}),
          ...(usdPerHour !== undefined ? { usdPerHour } : {}),
          ...(usdPerHour !== undefined && pod.gpu.count > 0
            ? { usdPerGpuHour: roundUsd(usdPerHour / pod.gpu.count) }
            : {}),
          ssh: extractSsh(pod),
          ...(pod.createdAt ? { createdAt: pod.createdAt } : {}),
        });
      }
      const next = page.pagination?.hasNextPage ? page.pagination.nextCursor ?? undefined : undefined;
      if (!next || seenCursors.has(next)) break;
      seenCursors.add(next);
      cursor = next;
    }

    return results;
  },

  async stop(providerId: string, ctx: AdapterContext): Promise<void> {
    const apiKey = requireCredential(ctx.credentials, "RUNPOD_API_KEY", "RunPod");
    await terminatePod(providerId, apiKey, ctx);
  },
};
