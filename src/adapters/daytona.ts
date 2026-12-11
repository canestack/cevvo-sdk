/**
 * Daytona sandbox adapter using plain HTTPS fetch.
 *
 * Verified sources:
 * - Docs: https://www.daytona.io/docs/en/
 * - Management API client (@daytonaio/api-client 0.240.0):
 *   https://www.npmjs.com/package/@daytonaio/api-client
 *   (POST /sandbox, GET /sandbox -> { items, nextCursor }, GET /sandbox/{id},
 *    DELETE /sandbox/{id}, GET /sandbox/{id}/toolbox-proxy-url -> { url })
 * - Toolbox API client (@daytonaio/toolbox-api-client 0.240.0):
 *   https://www.npmjs.com/package/@daytonaio/toolbox-api-client
 *   (base URL {toolboxProxyUrl}/{sandboxId}, POST /process/execute,
 *    GET /files/download?path=..., POST /files/upload-v2?path=... multipart field "file")
 * - SDK default host and auth (@daytonaio/sdk 0.240.0):
 *   https://www.npmjs.com/package/@daytonaio/sdk
 *   (default API URL https://app.daytona.io/api, header Authorization: Bearer <DAYTONA_API_KEY>)
 *
 * Note: stop() issues DELETE /sandbox/{id} so compute and storage billing stops immediately,
 * matching E2B kill and Modal terminate semantics.
 */

import path from "node:path";
import type {
  AdapterContext,
  AdapterCreateRequest,
  AdapterHandle,
  ExecOptions,
  ExecResult,
  ResolvedSize,
  SandboxAdapter,
  SandboxInfo,
} from "../types.js";
import { parseJsonResponse, performFetch, requireCredential } from "./http.js";

const DEFAULT_API_URL = "https://app.daytona.io/api";

interface DaytonaSandboxDto {
  id: string;
  state?: string;
  cpu?: number;
  memory?: number;
  snapshot?: string;
  toolboxProxyUrl?: string;
  createdAt?: string;
}

interface DaytonaListResponse {
  items: DaytonaSandboxDto[];
  nextCursor: string | null;
}

interface DaytonaExecuteResponse {
  exitCode?: number;
  result: string;
}

function resolveApiUrl(credentials: Record<string, string>): string {
  return (credentials.DAYTONA_API_URL?.trim() || DEFAULT_API_URL).replace(/\/+$/, "");
}

function authHeaders(apiKey: string, extra?: Record<string, string>): Record<string, string> {
  return {
    Authorization: `Bearer ${apiKey}`,
    ...extra,
  };
}

async function resolveToolboxProxyUrl(
  apiUrl: string,
  sandboxId: string,
  initialUrl: string | undefined,
  apiKey: string,
  ctx: AdapterContext,
): Promise<string> {
  if (initialUrl?.trim()) {
    return initialUrl.trim().replace(/\/+$/, "");
  }
  const res = await performFetch(
    ctx.fetch,
    `${apiUrl}/sandbox/${encodeURIComponent(sandboxId)}/toolbox-proxy-url`,
    {
      method: "GET",
      headers: authHeaders(apiKey),
    },
    "Daytona",
    ctx.redact,
  );
  const data = await parseJsonResponse<{ url?: string }>(res, "Daytona", ctx.redact);
  if (!data.url?.trim()) {
    throw new Error("Daytona did not return a toolbox proxy URL.");
  }
  return data.url.trim().replace(/\/+$/, "");
}

function buildHandle(
  dto: DaytonaSandboxDto,
  apiUrl: string,
  apiKey: string,
  ctx: AdapterContext,
): AdapterHandle {
  const sandboxId = dto.id;
  let cachedProxyUrl = dto.toolboxProxyUrl?.trim().replace(/\/+$/, "") || undefined;

  const getToolboxBase = async (): Promise<string> => {
    cachedProxyUrl = await resolveToolboxProxyUrl(apiUrl, sandboxId, cachedProxyUrl, apiKey, ctx);
    return `${cachedProxyUrl}/${encodeURIComponent(sandboxId)}`;
  };

  return {
    providerId: sandboxId,
    status: dto.state ?? "started",
    ...(typeof dto.cpu === "number" ? { vcpu: dto.cpu } : {}),
    ...(typeof dto.memory === "number" ? { memoryGiB: dto.memory } : {}),
    ...(dto.snapshot ? { image: dto.snapshot } : {}),
    ...(dto.createdAt ? { createdAt: dto.createdAt } : {}),
    async exec(command: string, options?: ExecOptions): Promise<ExecResult> {
      const started = Date.now();
      const base = await getToolboxBase();
      const body: Record<string, unknown> = { command };
      if (options?.cwd) body.cwd = options.cwd;
      if (options?.envs) body.envs = options.envs;
      if (options?.timeoutSeconds !== undefined) body.timeout = options.timeoutSeconds;

      const res = await performFetch(
        ctx.fetch,
        `${base}/process/execute`,
        {
          method: "POST",
          headers: authHeaders(apiKey, { "Content-Type": "application/json" }),
          body: JSON.stringify(body),
        },
        "Daytona",
        ctx.redact,
      );
      const data = await parseJsonResponse<DaytonaExecuteResponse>(res, "Daytona", ctx.redact);
      return {
        stdout: data.result ?? "",
        stderr: "",
        exitCode: data.exitCode ?? 0,
        durationMs: Date.now() - started,
      };
    },
    files: {
      async read(remotePath: string): Promise<string> {
        const base = await getToolboxBase();
        const res = await performFetch(
          ctx.fetch,
          `${base}/files/download?path=${encodeURIComponent(remotePath)}`,
          {
            method: "GET",
            headers: authHeaders(apiKey),
          },
          "Daytona",
          ctx.redact,
        );
        return res.text();
      },
      async write(remotePath: string, content: string): Promise<void> {
        const base = await getToolboxBase();
        const form = new FormData();
        const fileName = path.posix.basename(remotePath) || "file";
        form.append("file", new Blob([content], { type: "application/octet-stream" }), fileName);
        await performFetch(
          ctx.fetch,
          `${base}/files/upload-v2?path=${encodeURIComponent(remotePath)}`,
          {
            method: "POST",
            headers: authHeaders(apiKey),
            body: form,
          },
          "Daytona",
          ctx.redact,
        );
      },
    },
    async stop(): Promise<void> {
      await performFetch(
        ctx.fetch,
        `${apiUrl}/sandbox/${encodeURIComponent(sandboxId)}`,
        {
          method: "DELETE",
          headers: authHeaders(apiKey),
        },
        "Daytona",
        ctx.redact,
      );
    },
  };
}

export const daytonaAdapter: SandboxAdapter = {
  id: "daytona",
  priceSlug: "daytona",

  resolveSize(vcpu: number, memoryGiB: number): ResolvedSize {
    return {
      vcpu: Math.max(1, Math.ceil(vcpu)),
      memoryGiB: Math.max(1, Math.ceil(memoryGiB)),
    };
  },

  async create(req: AdapterCreateRequest, ctx: AdapterContext): Promise<AdapterHandle> {
    const apiKey = requireCredential(ctx.credentials, "DAYTONA_API_KEY", "Daytona");
    const apiUrl = resolveApiUrl(ctx.credentials);
    const body: Record<string, unknown> = {
      cpu: req.vcpu,
      memory: req.memoryGiB,
    };
    if (req.timeoutMinutes !== undefined) {
      body.ttlMinutes = Math.max(1, Math.ceil(req.timeoutMinutes));
    }
    if (req.image?.trim()) {
      const image = req.image.trim();
      if (/[\r\n]/.test(image)) {
        throw new Error("Sandbox image must not contain newline characters.");
      }
      body.buildInfo = { dockerfileContent: `FROM ${image}\n` };
    }

    const res = await performFetch(
      ctx.fetch,
      `${apiUrl}/sandbox`,
      {
        method: "POST",
        headers: authHeaders(apiKey, { "Content-Type": "application/json" }),
        body: JSON.stringify(body),
      },
      "Daytona",
      ctx.redact,
    );
    const data = await parseJsonResponse<DaytonaSandboxDto>(res, "Daytona", ctx.redact);
    return buildHandle(data, apiUrl, apiKey, ctx);
  },

  async get(providerId: string, ctx: AdapterContext): Promise<AdapterHandle> {
    const apiKey = requireCredential(ctx.credentials, "DAYTONA_API_KEY", "Daytona");
    const apiUrl = resolveApiUrl(ctx.credentials);
    const res = await performFetch(
      ctx.fetch,
      `${apiUrl}/sandbox/${encodeURIComponent(providerId)}`,
      {
        method: "GET",
        headers: authHeaders(apiKey),
      },
      "Daytona",
      ctx.redact,
    );
    const data = await parseJsonResponse<DaytonaSandboxDto>(res, "Daytona", ctx.redact);
    return buildHandle(data, apiUrl, apiKey, ctx);
  },

  async list(ctx: AdapterContext): Promise<Omit<SandboxInfo, "id" | "provider">[]> {
    const apiKey = requireCredential(ctx.credentials, "DAYTONA_API_KEY", "Daytona");
    const apiUrl = resolveApiUrl(ctx.credentials);
    const res = await performFetch(
      ctx.fetch,
      `${apiUrl}/sandbox`,
      {
        method: "GET",
        headers: authHeaders(apiKey),
      },
      "Daytona",
      ctx.redact,
    );
    const parsed = await parseJsonResponse<DaytonaListResponse | DaytonaSandboxDto[]>(
      res,
      "Daytona",
      ctx.redact,
    );
    const items = Array.isArray(parsed) ? parsed : parsed.items;
    return items.map((item) => ({
      providerId: item.id,
      status: item.state ?? "unknown",
      ...(typeof item.cpu === "number" ? { vcpu: item.cpu } : {}),
      ...(typeof item.memory === "number" ? { memoryGiB: item.memory } : {}),
      ...(item.snapshot ? { image: item.snapshot } : {}),
      ...(item.createdAt ? { createdAt: item.createdAt } : {}),
    }));
  },

  async stop(providerId: string, ctx: AdapterContext): Promise<void> {
    const apiKey = requireCredential(ctx.credentials, "DAYTONA_API_KEY", "Daytona");
    const apiUrl = resolveApiUrl(ctx.credentials);
    await performFetch(
      ctx.fetch,
      `${apiUrl}/sandbox/${encodeURIComponent(providerId)}`,
      {
        method: "DELETE",
        headers: authHeaders(apiKey),
      },
      "Daytona",
      ctx.redact,
    );
  },
};
