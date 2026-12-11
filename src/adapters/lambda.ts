/**
 * Lambda Cloud GPU adapter using plain HTTPS fetch.
 *
 * Verified sources (checked 11 Dec 2026):
 * - OpenAPI 3.1.0 spec (v1.10.0): https://cloud.lambda.com/api/v1/openapi.json
 * - API reference: https://docs.lambda.ai/api/cloud
 *   (production server https://cloud.lambda.com; cloud.lambda.ai and cloud.lambdalabs.com
 *    are marked deprecated; bearerAuth Authorization: Bearer <LAMBDA_API_KEY>)
 * - GET /api/v1/instance-types -> { data: Record<name, { instance_type, regions_with_capacity_available }> }
 *   (price_cents_per_hour is the full instance type rate in US cents per hour)
 * - GET /api/v1/ssh-keys -> { data: SSHKey[] }
 * - POST /api/v1/ssh-keys -> { data: SSHKey } (body: { name, public_key })
 * - POST /api/v1/instance-operations/launch -> { data: { instance_ids: string[] } }
 *   (body: { region_name, instance_type_name, ssh_key_names: [name], name?, image? })
 * - GET /api/v1/instances -> { data: Instance[], page_token: string | null }
 * - GET /api/v1/instances/{id} -> { data: Instance }
 * - POST /api/v1/instance-operations/terminate (body: { instance_ids: [id] })
 *
 * Notes:
 * - Lambda Cloud API v1.10.0 exposes on-demand instances only (no spot/preemptible endpoint).
 * - Default SSH username "ubuntu" matches Lambda Cloud instance docs (not stated inside openapi.json).
 * - Secret instance fields jupyter_token and jupyter_url are intentionally ignored.
 */

import crypto from "node:crypto";
import type {
  AdapterContext,
  GpuAdapter,
  GpuAdapterHandle,
  GpuAdapterLaunchRequest,
  GpuAvailabilityRequest,
  GpuAvailabilityResult,
  GpuInfo,
} from "../types.js";
import { formatSshInfo, matchesChipSlug, normalizeSshPublicKey, roundUsd } from "./gpu-match.js";
import { parseJsonResponse, performFetch, requireCredential } from "./http.js";

const API_BASE_URL = "https://cloud.lambda.com/api/v1";
const IMAGE_ID_RE = /^[0-9a-f-]{32,36}$/i;

interface LambdaRegion {
  name: string;
  description?: string;
}

interface LambdaInstanceType {
  name: string;
  description: string;
  gpu_description: string;
  price_cents_per_hour: number;
  specs: {
    vcpus: number;
    memory_gib: number;
    storage_gib: number;
    gpus: number;
  };
}

interface LambdaInstanceTypeEntry {
  instance_type: LambdaInstanceType;
  regions_with_capacity_available: LambdaRegion[];
}

interface LambdaInstanceTypesResponse {
  data: Record<string, LambdaInstanceTypeEntry>;
}

interface LambdaSshKey {
  id: string;
  name: string;
  public_key: string;
}

interface LambdaInstance {
  id: string;
  name?: string;
  ip?: string;
  status: string;
  region?: LambdaRegion;
  instance_type?: LambdaInstanceType;
  image?: {
    id?: string;
    family?: string;
  };
}

interface LambdaTarget {
  instanceTypeName: string;
  regionName: string;
  usdPerHour: number;
}

function authHeaders(apiKey: string, extra?: Record<string, string>): Record<string, string> {
  return {
    Authorization: `Bearer ${apiKey}`,
    ...extra,
  };
}

function isLambdaTarget(value: unknown): value is LambdaTarget {
  if (!value || typeof value !== "object") return false;
  const record = value as Record<string, unknown>;
  return (
    typeof record.instanceTypeName === "string" &&
    record.instanceTypeName.length > 0 &&
    typeof record.regionName === "string" &&
    record.regionName.length > 0 &&
    typeof record.usdPerHour === "number"
  );
}

function instanceToFields(instance: LambdaInstance): Omit<GpuInfo, "id" | "provider"> {
  const gpus = instance.instance_type?.specs?.gpus;
  const cents = instance.instance_type?.price_cents_per_hour;
  const usdPerHour =
    typeof cents === "number" && Number.isFinite(cents) ? roundUsd(cents / 100) : undefined;
  const usdPerGpuHour =
    usdPerHour !== undefined && typeof gpus === "number" && gpus > 0
      ? roundUsd(usdPerHour / gpus)
      : undefined;
  return {
    providerId: instance.id,
    status: instance.status ?? "unknown",
    ...(instance.instance_type?.gpu_description
      ? { chip: instance.instance_type.gpu_description }
      : instance.instance_type?.name
        ? { chip: instance.instance_type.name }
        : {}),
    ...(typeof gpus === "number" ? { count: gpus } : {}),
    pricing: "on-demand",
    ...(instance.region?.name ? { region: instance.region.name } : {}),
    ...(instance.image?.family || instance.image?.id
      ? { image: instance.image.family ?? instance.image.id }
      : {}),
    ...(usdPerHour !== undefined ? { usdPerHour } : {}),
    ...(usdPerGpuHour !== undefined ? { usdPerGpuHour } : {}),
    ssh: instance.ip ? formatSshInfo("ubuntu", instance.ip, 22) : null,
  };
}

function buildHandle(instance: LambdaInstance, apiKey: string, ctx: AdapterContext): GpuAdapterHandle {
  const fields = instanceToFields(instance);
  return {
    providerId: fields.providerId,
    status: fields.status,
    ...(fields.chip !== undefined ? { chip: fields.chip } : {}),
    ...(fields.count !== undefined ? { count: fields.count } : {}),
    pricing: "on-demand",
    ...(fields.region !== undefined ? { region: fields.region } : {}),
    ...(fields.image !== undefined ? { image: fields.image } : {}),
    ...(fields.usdPerHour !== undefined ? { usdPerHour: fields.usdPerHour } : {}),
    ssh: fields.ssh ?? null,
    async stop(): Promise<void> {
      await terminateInstance(instance.id, apiKey, ctx);
    },
  };
}

async function terminateInstance(
  instanceId: string,
  apiKey: string,
  ctx: AdapterContext,
): Promise<void> {
  await performFetch(
    ctx.fetch,
    `${API_BASE_URL}/instance-operations/terminate`,
    {
      method: "POST",
      headers: authHeaders(apiKey, { "Content-Type": "application/json" }),
      body: JSON.stringify({ instance_ids: [instanceId] }),
    },
    "Lambda",
    ctx.redact,
  );
}

async function resolveSshKeyName(
  sshPublicKey: string | undefined,
  apiKey: string,
  ctx: AdapterContext,
): Promise<string> {
  const listRes = await performFetch(
    ctx.fetch,
    `${API_BASE_URL}/ssh-keys`,
    {
      method: "GET",
      headers: authHeaders(apiKey),
    },
    "Lambda",
    ctx.redact,
  );
  const listed = await parseJsonResponse<{ data: LambdaSshKey[] }>(listRes, "Lambda", ctx.redact);
  const existing = Array.isArray(listed.data) ? listed.data : [];

  if (sshPublicKey?.trim()) {
    const trimmed = sshPublicKey.trim();
    const targetBody = normalizeSshPublicKey(trimmed);
    const match = existing.find((item) => normalizeSshPublicKey(item.public_key) === targetBody);
    if (match) return match.name;

    const fingerprint = crypto.createHash("sha256").update(targetBody).digest("hex").slice(0, 12);
    const keyName = `cevvo-${fingerprint}`;
    const addRes = await performFetch(
      ctx.fetch,
      `${API_BASE_URL}/ssh-keys`,
      {
        method: "POST",
        headers: authHeaders(apiKey, { "Content-Type": "application/json" }),
        body: JSON.stringify({ name: keyName, public_key: trimmed }),
      },
      "Lambda",
      ctx.redact,
    );
    const added = await parseJsonResponse<{ data: LambdaSshKey }>(addRes, "Lambda", ctx.redact);
    return added.data?.name || keyName;
  }

  const first = existing[0];
  if (first?.name) return first.name;
  throw new Error(
    "Lambda requires an SSH public key; pass sshPublicKey (--ssh-key PATH) or add a key to your Lambda account.",
  );
}

async function queryAvailability(
  req: GpuAvailabilityRequest,
  ctx: AdapterContext,
): Promise<GpuAvailabilityResult> {
  if (req.pricing === "spot") {
    return {
      available: false,
      reason: "Lambda Cloud supports on-demand instances only",
    };
  }

  const apiKey = requireCredential(ctx.credentials, "LAMBDA_API_KEY", "Lambda");
  const res = await performFetch(
    ctx.fetch,
    `${API_BASE_URL}/instance-types`,
    {
      method: "GET",
      headers: authHeaders(apiKey),
    },
    "Lambda",
    ctx.redact,
  );
  const payload = await parseJsonResponse<LambdaInstanceTypesResponse>(res, "Lambda", ctx.redact);
  const entries = payload.data && typeof payload.data === "object" ? Object.values(payload.data) : [];

  const chipMatches = entries.filter((entry) => {
    const t = entry.instance_type;
    return matchesChipSlug(req.chip, [t.gpu_description, t.description, t.name]);
  });

  if (chipMatches.length === 0) {
    return { available: false, reason: `chip "${req.chip}" not found in Lambda instance types` };
  }

  const countMatches = chipMatches.filter((entry) => entry.instance_type.specs.gpus === req.count);
  if (countMatches.length === 0) {
    const counts = [...new Set(chipMatches.map((entry) => entry.instance_type.specs.gpus))].sort(
      (a, b) => a - b,
    );
    return {
      available: false,
      reason: `Lambda sells ${req.chip} as ${counts.map((c) => `${c}x`).join(", ")} only (requested ${req.count}x)`,
    };
  }

  const requestedRegion = req.region?.trim().toLowerCase() || undefined;
  let best: LambdaTarget | null = null;

  for (const entry of countMatches) {
    const regions = Array.isArray(entry.regions_with_capacity_available)
      ? entry.regions_with_capacity_available
      : [];
    const region = requestedRegion
      ? regions.find((r) => r.name.toLowerCase() === requestedRegion)
      : regions[0];
    if (!region) continue;
    const usdPerHour = roundUsd(entry.instance_type.price_cents_per_hour / 100);
    if (!best || usdPerHour < best.usdPerHour) {
      best = {
        instanceTypeName: entry.instance_type.name,
        regionName: region.name,
        usdPerHour,
      };
    }
  }

  if (!best) {
    const regionSuffix = requestedRegion ? ` in region "${req.region}"` : "";
    return {
      available: false,
      reason: `no live capacity for ${req.count}x ${req.chip} on Lambda${regionSuffix}`,
    };
  }

  return {
    available: true,
    usdPerHour: best.usdPerHour,
    usdPerGpuHour: roundUsd(best.usdPerHour / req.count),
    region: best.regionName,
    target: best,
  };
}

export const lambdaAdapter: GpuAdapter = {
  id: "lambda",
  cloudAliases: ["lambda", "lambda labs", "lambda cloud"],

  checkAvailability: queryAvailability,

  async launch(req: GpuAdapterLaunchRequest, ctx: AdapterContext): Promise<GpuAdapterHandle> {
    if (req.pricing === "spot") {
      throw new Error("Lambda Cloud supports on-demand instances only.");
    }
    const apiKey = requireCredential(ctx.credentials, "LAMBDA_API_KEY", "Lambda");

    let target: LambdaTarget;
    if (isLambdaTarget(req.target)) {
      target = req.target;
    } else {
      const avail = await queryAvailability(
        { chip: req.chip, count: req.count, pricing: req.pricing, region: req.region },
        ctx,
      );
      if (!avail.available || !isLambdaTarget(avail.target)) {
        throw new Error(avail.reason ?? `No live capacity for ${req.count}x ${req.chip} on Lambda.`);
      }
      target = avail.target;
    }

    const sshKeyName = await resolveSshKeyName(req.sshPublicKey, apiKey, ctx);
    const body: Record<string, unknown> = {
      region_name: target.regionName,
      instance_type_name: target.instanceTypeName,
      ssh_key_names: [sshKeyName],
    };
    if (req.name?.trim()) {
      body.name = req.name.trim().slice(0, 64);
    }
    if (req.image?.trim()) {
      const img = req.image.trim();
      body.image = IMAGE_ID_RE.test(img) ? { id: img } : { family: img };
    }

    const res = await performFetch(
      ctx.fetch,
      `${API_BASE_URL}/instance-operations/launch`,
      {
        method: "POST",
        headers: authHeaders(apiKey, { "Content-Type": "application/json" }),
        body: JSON.stringify(body),
      },
      "Lambda",
      ctx.redact,
    );
    const launched = await parseJsonResponse<{ data?: { instance_ids?: string[] } }>(
      res,
      "Lambda",
      ctx.redact,
    );
    const instanceId = launched.data?.instance_ids?.[0];
    if (!instanceId) {
      throw new Error("Lambda did not return an instance id.");
    }

    const detailRes = await performFetch(
      ctx.fetch,
      `${API_BASE_URL}/instances/${encodeURIComponent(instanceId)}`,
      {
        method: "GET",
        headers: authHeaders(apiKey),
      },
      "Lambda",
      ctx.redact,
    );
    const detail = await parseJsonResponse<{ data: LambdaInstance }>(detailRes, "Lambda", ctx.redact);
    return buildHandle(detail.data, apiKey, ctx);
  },

  async get(providerId: string, ctx: AdapterContext): Promise<GpuAdapterHandle> {
    const apiKey = requireCredential(ctx.credentials, "LAMBDA_API_KEY", "Lambda");
    const res = await performFetch(
      ctx.fetch,
      `${API_BASE_URL}/instances/${encodeURIComponent(providerId)}`,
      {
        method: "GET",
        headers: authHeaders(apiKey),
      },
      "Lambda",
      ctx.redact,
    );
    const detail = await parseJsonResponse<{ data: LambdaInstance }>(res, "Lambda", ctx.redact);
    return buildHandle(detail.data, apiKey, ctx);
  },

  async list(ctx: AdapterContext): Promise<Omit<GpuInfo, "id" | "provider">[]> {
    const apiKey = requireCredential(ctx.credentials, "LAMBDA_API_KEY", "Lambda");
    const results: Omit<GpuInfo, "id" | "provider">[] = [];
    const seenTokens = new Set<string>();
    let pageToken: string | undefined;

    while (true) {
      const url = pageToken
        ? `${API_BASE_URL}/instances?page_token=${encodeURIComponent(pageToken)}`
        : `${API_BASE_URL}/instances`;
      const res = await performFetch(
        ctx.fetch,
        url,
        {
          method: "GET",
          headers: authHeaders(apiKey),
        },
        "Lambda",
        ctx.redact,
      );
      const page = await parseJsonResponse<{ data: LambdaInstance[]; page_token?: string | null }>(
        res,
        "Lambda",
        ctx.redact,
      );
      const items = Array.isArray(page.data) ? page.data : [];
      for (const instance of items) {
        results.push(instanceToFields(instance));
      }
      const next = page.page_token ?? undefined;
      if (!next || seenTokens.has(next)) break;
      seenTokens.add(next);
      pageToken = next;
    }

    return results;
  },

  async stop(providerId: string, ctx: AdapterContext): Promise<void> {
    const apiKey = requireCredential(ctx.credentials, "LAMBDA_API_KEY", "Lambda");
    await terminateInstance(providerId, apiKey, ctx);
  },
};
