/**
 * Modal sandbox adapter using the optional "modal" npm peer dependency.
 *
 * Modal does not expose a public raw REST/HTTP API for sandboxes; its official
 * JavaScript/TypeScript SDK communicates over gRPC.
 *
 * Verified sources:
 * - Official npm package (modal 0.12.0): https://www.npmjs.com/package/modal
 * - Official repository: https://github.com/modal-labs/libmodal
 * - Sandbox guide: https://modal.com/docs/guide/sandbox
 *   (new ModalClient({ tokenId, tokenSecret }), apps.fromName(name, { createIfMissing: true }),
 *    images.fromRegistry(tag), sandboxes.create(app, image, { cpu, memoryMiB, timeoutMs }),
 *    sandboxes.fromId(id), sandboxes.list() async iterable, sb.exec(cmd, { workdir, env, timeoutMs }),
 *    sb.filesystem.readText(remotePath), sb.filesystem.writeText(data, remotePath), sb.terminate())
 *
 * Units: Modal SandboxCreateParams.cpu reserves physical CPU cores (1 physical core = 2 vCPU,
 * matching both modal 0.12.0 declarations and Cevvo's /v1/prices record "modal-sandboxes").
 */

import { sanitizeMessage } from "../redact.js";
import type {
  AdapterContext,
  AdapterCreateRequest,
  AdapterHandle,
  ExecOptions,
  ExecResult,
  ModalClientLike,
  ModalModuleLike,
  ModalModuleLoader,
  ModalSandboxLike,
  ResolvedSize,
  SandboxAdapter,
  SandboxInfo,
} from "../types.js";
import { requireCredential } from "./http.js";

const DEFAULT_APP_NAME = "cevvo-sandboxes";
const DEFAULT_IMAGE = "python:3.12-slim";

export interface ModalAdapterOptions {
  appName?: string;
  defaultImage?: string;
  loadModal?: ModalModuleLoader;
}

const defaultModalLoader: ModalModuleLoader = async () => {
  const packageName = "modal";
  return (await import(packageName)) as unknown as ModalModuleLike;
};

async function openClient(
  ctx: AdapterContext,
  loader: ModalModuleLoader,
): Promise<ModalClientLike> {
  const tokenId = requireCredential(ctx.credentials, "MODAL_TOKEN_ID", "Modal");
  const tokenSecret = requireCredential(ctx.credentials, "MODAL_TOKEN_SECRET", "Modal");

  let mod: ModalModuleLike;
  try {
    mod = await loader();
  } catch (err) {
    const code = (err as NodeJS.ErrnoException)?.code;
    if (code === "ERR_MODULE_NOT_FOUND" || code === "MODULE_NOT_FOUND") {
      throw new Error(
        'Install the optional "modal" package to run sandboxes on Modal (npm install modal).',
      );
    }
    throw new Error(`Could not load the "modal" package: ${sanitizeMessage(err, ctx.redact)}`);
  }

  try {
    return new mod.ModalClient({ tokenId, tokenSecret });
  } catch (err) {
    throw new Error(`Modal client initialization failed: ${sanitizeMessage(err, ctx.redact)}`);
  }
}

function buildHandle(
  client: ModalClientLike,
  sandbox: ModalSandboxLike,
  meta: { vcpu?: number; memoryGiB?: number; image?: string },
  redact: (text: string) => string,
): AdapterHandle {
  const wrap = async <T>(action: string, fn: () => Promise<T>): Promise<T> => {
    try {
      return await fn();
    } catch (err) {
      throw new Error(`Modal ${action} failed: ${sanitizeMessage(err, redact)}`);
    }
  };

  return {
    providerId: sandbox.sandboxId,
    status: "running",
    ...(meta.vcpu !== undefined ? { vcpu: meta.vcpu } : {}),
    ...(meta.memoryGiB !== undefined ? { memoryGiB: meta.memoryGiB } : {}),
    ...(meta.image !== undefined ? { image: meta.image } : {}),
    async exec(command: string, options?: ExecOptions): Promise<ExecResult> {
      const started = Date.now();
      return wrap("exec", async () => {
        const execParams: { workdir?: string; env?: Record<string, string>; timeoutMs?: number } =
          {};
        if (options?.cwd) execParams.workdir = options.cwd;
        if (options?.envs) execParams.env = options.envs;
        if (options?.timeoutSeconds !== undefined) {
          execParams.timeoutMs = Math.round(options.timeoutSeconds * 1000);
        }
        const proc = await sandbox.exec(["/bin/sh", "-lc", command], execParams);
        const [stdout, stderr, exitCode] = await Promise.all([
          proc.stdout.readText(),
          proc.stderr.readText(),
          proc.wait(),
        ]);
        return {
          stdout,
          stderr,
          exitCode,
          durationMs: Date.now() - started,
        };
      });
    },
    files: {
      async read(remotePath: string): Promise<string> {
        return wrap("file read", () => sandbox.filesystem.readText(remotePath));
      },
      async write(remotePath: string, content: string): Promise<void> {
        return wrap("file write", () => sandbox.filesystem.writeText(content, remotePath));
      },
    },
    async stop(): Promise<void> {
      try {
        await wrap("stop", () => sandbox.terminate());
      } finally {
        client.close();
      }
    },
  };
}

export function createModalAdapter(options: ModalAdapterOptions = {}): SandboxAdapter {
  const appName = options.appName ?? DEFAULT_APP_NAME;
  const defaultImage = options.defaultImage ?? DEFAULT_IMAGE;
  const loader = options.loadModal ?? defaultModalLoader;

  return {
    id: "modal",
    priceSlug: "modal-sandboxes",

    resolveSize(vcpu: number, memoryGiB: number): ResolvedSize {
      const billedVcpu = Math.max(0.25, vcpu);
      const memoryMiB = Math.max(128, Math.round(memoryGiB * 1024));
      return { vcpu: billedVcpu, memoryGiB: memoryMiB / 1024 };
    },

    async create(req: AdapterCreateRequest, ctx: AdapterContext): Promise<AdapterHandle> {
      const client = await openClient(ctx, loader);
      try {
        const app = await client.apps.fromName(appName, { createIfMissing: true });
        const imageTag = req.image?.trim() || defaultImage;
        const image = client.images.fromRegistry(imageTag);
        const params: { cpu: number; memoryMiB: number; timeoutMs?: number } = {
          cpu: req.vcpu / 2,
          memoryMiB: Math.round(req.memoryGiB * 1024),
        };
        if (req.timeoutMinutes !== undefined) {
          params.timeoutMs = Math.round(req.timeoutMinutes * 60 * 1000);
        }
        const sandbox = await client.sandboxes.create(app, image, params);
        return buildHandle(
          client,
          sandbox,
          { vcpu: req.vcpu, memoryGiB: req.memoryGiB, image: imageTag },
          ctx.redact,
        );
      } catch (err) {
        client.close();
        throw new Error(`Modal create failed: ${sanitizeMessage(err, ctx.redact)}`);
      }
    },

    async get(providerId: string, ctx: AdapterContext): Promise<AdapterHandle> {
      const client = await openClient(ctx, loader);
      try {
        const sandbox = await client.sandboxes.fromId(providerId);
        return buildHandle(client, sandbox, {}, ctx.redact);
      } catch (err) {
        client.close();
        throw new Error(`Modal get failed: ${sanitizeMessage(err, ctx.redact)}`);
      }
    },

    async list(ctx: AdapterContext): Promise<Omit<SandboxInfo, "id" | "provider">[]> {
      const client = await openClient(ctx, loader);
      try {
        const results: Omit<SandboxInfo, "id" | "provider">[] = [];
        for await (const sb of client.sandboxes.list()) {
          results.push({
            providerId: sb.sandboxId,
            status: "running",
          });
        }
        return results;
      } catch (err) {
        throw new Error(`Modal list failed: ${sanitizeMessage(err, ctx.redact)}`);
      } finally {
        client.close();
      }
    },

    async stop(providerId: string, ctx: AdapterContext): Promise<void> {
      const client = await openClient(ctx, loader);
      try {
        const sandbox = await client.sandboxes.fromId(providerId);
        await sandbox.terminate();
      } catch (err) {
        throw new Error(`Modal stop failed: ${sanitizeMessage(err, ctx.redact)}`);
      } finally {
        client.close();
      }
    },
  };
}
