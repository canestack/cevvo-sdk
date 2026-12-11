/**
 * E2B sandbox adapter using plain HTTPS fetch.
 *
 * Verified sources:
 * - Control plane OpenAPI: https://github.com/e2b-dev/E2B/blob/main/spec/openapi.yml
 *   (POST /v2/sandboxes, GET /v2/sandboxes, GET /sandboxes/{sandboxID}, DELETE /sandboxes/{sandboxID})
 * - Data plane routing: https://github.com/e2b-dev/E2B/blob/main/packages/js-sdk/src/connectionConfig.ts
 *   and https://github.com/e2b-dev/E2B/blob/main/packages/js-sdk/src/sandbox/index.ts
 *   (port 49983, headers E2b-Sandbox-Id, E2b-Sandbox-Port, X-Access-Token)
 * - envd files API: https://github.com/e2b-dev/infra/blob/main/packages/envd/spec/envd.yaml
 *   (GET /files?path=..., POST /files?path=... with application/octet-stream)
 * - envd process ConnectRPC service: https://github.com/e2b-dev/infra/blob/main/packages/envd/spec/process/process.proto
 *   and https://github.com/e2b-dev/E2B/blob/main/packages/js-sdk/src/sandbox/commands/index.ts
 *   (POST /process.Process/Start over application/connect+json framing)
 */

import { extendRedactor } from "../redact.js";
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

const DEFAULT_DOMAIN = "e2b.app";
const DEFAULT_TEMPLATE = "base";
const ENVD_PORT = 49983;
const SHARED_PROXY_DOMAINS = new Set([
  "e2b.app",
  "e2b.dev",
  "e2b.pro",
]);

interface E2BSandboxResponse {
  sandboxID: string;
  templateID?: string;
  domain?: string | null;
  envdAccessToken?: string;
  cpuCount?: number;
  memoryMB?: number;
  state?: string;
  startedAt?: string;
}

interface ConnectStartEvent {
  event?: {
    data?: {
      stdout?: string;
      stderr?: string;
    };
    end?: {
      exitCode?: number;
      exit_code?: number;
      exited?: boolean;
      error?: string;
    };
  };
  error?: {
    code?: string;
    message?: string;
  };
}

function encodeConnectFrame(payload: unknown): Uint8Array<ArrayBuffer> {
  const body = new TextEncoder().encode(JSON.stringify(payload));
  const buffer = new ArrayBuffer(5 + body.byteLength);
  const frame = new Uint8Array(buffer);
  frame[0] = 0;
  new DataView(buffer).setUint32(1, body.byteLength, false);
  frame.set(body, 5);
  return frame;
}

function decodeConnectFrames(bytes: Uint8Array): Array<{ flags: number; message: ConnectStartEvent }> {
  const frames: Array<{ flags: number; message: ConnectStartEvent }> = [];
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const decoder = new TextDecoder();
  let offset = 0;

  while (offset < bytes.byteLength) {
    if (offset + 5 > bytes.byteLength) {
      throw new Error("E2B returned a truncated Connect stream header.");
    }
    const flags = bytes[offset]!;
    const length = view.getUint32(offset + 1, false);
    offset += 5;
    if (offset + length > bytes.byteLength) {
      throw new Error("E2B returned a truncated Connect stream frame.");
    }
    if ((flags & 0x01) !== 0) {
      throw new Error("E2B returned a compressed Connect frame, which is not supported.");
    }
    const raw = decoder.decode(bytes.subarray(offset, offset + length));
    offset += length;
    let message: ConnectStartEvent;
    try {
      message = (raw ? JSON.parse(raw) : {}) as ConnectStartEvent;
    } catch {
      throw new Error("E2B returned invalid JSON in Connect stream frame.");
    }
    frames.push({ flags, message });
  }

  return frames;
}

function controlPlaneUrl(credentials: Record<string, string>): { domain: string; apiUrl: string } {
  const domain = credentials.E2B_DOMAIN?.trim() || DEFAULT_DOMAIN;
  return { domain, apiUrl: `https://api.${domain}` };
}

function envdBaseUrl(sandboxId: string, sandboxDomain: string): string {
  if (SHARED_PROXY_DOMAINS.has(sandboxDomain)) {
    return `https://sandbox.${sandboxDomain}`;
  }
  return `https://${ENVD_PORT}-${sandboxId}.${sandboxDomain}`;
}

function buildHandle(
  info: E2BSandboxResponse,
  defaultDomain: string,
  apiKey: string,
  ctx: AdapterContext,
): AdapterHandle {
  const sandboxId = info.sandboxID;
  const sandboxDomain = info.domain?.trim() || defaultDomain;
  const dataUrl = envdBaseUrl(sandboxId, sandboxDomain);
  const apiUrl = `https://api.${defaultDomain}`;
  const envdToken = info.envdAccessToken;
  const redact = extendRedactor(ctx.redact, [envdToken]);

  const envdHeaders = (extra?: Record<string, string>): Record<string, string> => ({
    "E2b-Sandbox-Id": sandboxId,
    "E2b-Sandbox-Port": String(ENVD_PORT),
    ...(envdToken ? { "X-Access-Token": envdToken } : {}),
    ...extra,
  });

  const stop = async (): Promise<void> => {
    await performFetch(
      ctx.fetch,
      `${apiUrl}/sandboxes/${encodeURIComponent(sandboxId)}`,
      {
        method: "DELETE",
        headers: { "X-API-Key": apiKey },
      },
      "E2B",
      redact,
    );
  };

  return {
    providerId: sandboxId,
    status: info.state ?? "running",
    ...(typeof info.cpuCount === "number" ? { vcpu: info.cpuCount } : {}),
    ...(typeof info.memoryMB === "number" ? { memoryGiB: info.memoryMB / 1024 } : {}),
    ...(info.templateID ? { image: info.templateID } : {}),
    ...(info.startedAt ? { createdAt: info.startedAt } : {}),
    async exec(command: string, options?: ExecOptions): Promise<ExecResult> {
      const started = Date.now();
      const body = encodeConnectFrame({
        process: {
          cmd: "/bin/bash",
          args: ["-l", "-c", command],
          ...(options?.cwd ? { cwd: options.cwd } : {}),
          ...(options?.envs ? { envs: options.envs } : {}),
        },
        stdin: false,
      });

      const headers = envdHeaders({
        "Content-Type": "application/connect+json",
        "Connect-Protocol-Version": "1",
        "Connect-Accept-Encoding": "identity",
        "Keepalive-Ping-Interval": "50",
        ...(options?.timeoutSeconds !== undefined
          ? { "Connect-Timeout-Ms": String(Math.round(options.timeoutSeconds * 1000)) }
          : {}),
      });

      const res = await performFetch(
        ctx.fetch,
        `${dataUrl}/process.Process/Start`,
        {
          method: "POST",
          headers,
          body,
        },
        "E2B",
        redact,
      );

      const bytes = new Uint8Array(await res.arrayBuffer());
      const frames = decodeConnectFrames(bytes);
      const stdoutChunks: Buffer[] = [];
      const stderrChunks: Buffer[] = [];
      let exitCode = 0;

      for (const { flags, message } of frames) {
        if ((flags & 0x02) !== 0 && message.error) {
          const detail = message.error.message || message.error.code || "stream error";
          throw new Error(`E2B command failed: ${redact(detail)}`);
        }
        const data = message.event?.data;
        if (typeof data?.stdout === "string") {
          stdoutChunks.push(Buffer.from(data.stdout, "base64"));
        }
        if (typeof data?.stderr === "string") {
          stderrChunks.push(Buffer.from(data.stderr, "base64"));
        }
        const end = message.event?.end;
        if (end) {
          if (end.error) {
            throw new Error(`E2B command failed: ${redact(end.error)}`);
          }
          exitCode = end.exitCode ?? end.exit_code ?? 0;
        }
      }

      return {
        stdout: Buffer.concat(stdoutChunks).toString("utf8"),
        stderr: Buffer.concat(stderrChunks).toString("utf8"),
        exitCode,
        durationMs: Date.now() - started,
      };
    },
    files: {
      async read(remotePath: string): Promise<string> {
        const res = await performFetch(
          ctx.fetch,
          `${dataUrl}/files?path=${encodeURIComponent(remotePath)}`,
          {
            method: "GET",
            headers: envdHeaders(),
          },
          "E2B",
          redact,
        );
        return res.text();
      },
      async write(remotePath: string, content: string): Promise<void> {
        await performFetch(
          ctx.fetch,
          `${dataUrl}/files?path=${encodeURIComponent(remotePath)}`,
          {
            method: "POST",
            headers: envdHeaders({ "Content-Type": "application/octet-stream" }),
            body: new TextEncoder().encode(content),
          },
          "E2B",
          redact,
        );
      },
    },
    stop,
  };
}

export const e2bAdapter: SandboxAdapter = {
  id: "e2b",
  priceSlug: "e2b",

  resolveSize(vcpu: number, memoryGiB: number): ResolvedSize {
    const billedVcpu = Math.max(1, Math.ceil(vcpu));
    const memoryMB = Math.max(128, Math.ceil((memoryGiB * 1024) / 128) * 128);
    return { vcpu: billedVcpu, memoryGiB: memoryMB / 1024 };
  },

  async create(req: AdapterCreateRequest, ctx: AdapterContext): Promise<AdapterHandle> {
    const apiKey = requireCredential(ctx.credentials, "E2B_API_KEY", "E2B");
    const { domain, apiUrl } = controlPlaneUrl(ctx.credentials);
    const payload: Record<string, unknown> = {
      templateID: req.image?.trim() || DEFAULT_TEMPLATE,
      cpuCount: req.vcpu,
      memoryMB: Math.round(req.memoryGiB * 1024),
    };
    if (req.timeoutMinutes !== undefined) {
      payload.timeout = Math.max(1, Math.round(req.timeoutMinutes * 60));
    }

    const res = await performFetch(
      ctx.fetch,
      `${apiUrl}/v2/sandboxes`,
      {
        method: "POST",
        headers: {
          "Content-Type": "application/json",
          "X-API-Key": apiKey,
        },
        body: JSON.stringify(payload),
      },
      "E2B",
      ctx.redact,
    );
    const data = await parseJsonResponse<E2BSandboxResponse>(res, "E2B", ctx.redact);
    return buildHandle(data, domain, apiKey, ctx);
  },

  async get(providerId: string, ctx: AdapterContext): Promise<AdapterHandle> {
    const apiKey = requireCredential(ctx.credentials, "E2B_API_KEY", "E2B");
    const { domain, apiUrl } = controlPlaneUrl(ctx.credentials);
    const res = await performFetch(
      ctx.fetch,
      `${apiUrl}/sandboxes/${encodeURIComponent(providerId)}`,
      {
        method: "GET",
        headers: { "X-API-Key": apiKey },
      },
      "E2B",
      ctx.redact,
    );
    const data = await parseJsonResponse<E2BSandboxResponse>(res, "E2B", ctx.redact);
    return buildHandle(data, domain, apiKey, ctx);
  },

  async list(ctx: AdapterContext): Promise<Omit<SandboxInfo, "id" | "provider">[]> {
    const apiKey = requireCredential(ctx.credentials, "E2B_API_KEY", "E2B");
    const { apiUrl } = controlPlaneUrl(ctx.credentials);
    const res = await performFetch(
      ctx.fetch,
      `${apiUrl}/v2/sandboxes`,
      {
        method: "GET",
        headers: { "X-API-Key": apiKey },
      },
      "E2B",
      ctx.redact,
    );
    const items = await parseJsonResponse<E2BSandboxResponse[]>(res, "E2B", ctx.redact);
    return items.map((item) => ({
      providerId: item.sandboxID,
      status: item.state ?? "running",
      ...(typeof item.cpuCount === "number" ? { vcpu: item.cpuCount } : {}),
      ...(typeof item.memoryMB === "number" ? { memoryGiB: item.memoryMB / 1024 } : {}),
      ...(item.templateID ? { image: item.templateID } : {}),
      ...(item.startedAt ? { createdAt: item.startedAt } : {}),
    }));
  },

  async stop(providerId: string, ctx: AdapterContext): Promise<void> {
    const apiKey = requireCredential(ctx.credentials, "E2B_API_KEY", "E2B");
    const { apiUrl } = controlPlaneUrl(ctx.credentials);
    await performFetch(
      ctx.fetch,
      `${apiUrl}/sandboxes/${encodeURIComponent(providerId)}`,
      {
        method: "DELETE",
        headers: { "X-API-Key": apiKey },
      },
      "E2B",
      ctx.redact,
    );
  },
};
