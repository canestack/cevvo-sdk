import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import type {
  CredentialSource,
  LocalState,
  ProviderKeyInput,
  ProviderKeyValues,
  ProviderName,
  ProviderSpec,
  ProviderStatus,
  StoredGpuEntry,
  StoredSandboxEntry,
} from "./types.js";

export const PROVIDERS: readonly ProviderSpec[] = [
  {
    id: "e2b",
    label: "E2B",
    kind: "sandbox",
    phase: 1,
    requiredEnv: ["E2B_API_KEY"],
    optionalEnv: ["E2B_DOMAIN"],
    secretEnv: ["E2B_API_KEY"],
  },
  {
    id: "daytona",
    label: "Daytona",
    kind: "sandbox",
    phase: 1,
    requiredEnv: ["DAYTONA_API_KEY"],
    optionalEnv: ["DAYTONA_API_URL"],
    secretEnv: ["DAYTONA_API_KEY"],
  },
  {
    id: "modal",
    label: "Modal",
    kind: "sandbox",
    phase: 1,
    requiredEnv: ["MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET"],
    optionalEnv: [],
    secretEnv: ["MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET"],
  },
  {
    id: "runpod",
    label: "RunPod",
    kind: "gpu",
    phase: 2,
    requiredEnv: ["RUNPOD_API_KEY"],
    optionalEnv: [],
    secretEnv: ["RUNPOD_API_KEY"],
  },
  {
    id: "lambda",
    label: "Lambda",
    kind: "gpu",
    phase: 2,
    requiredEnv: ["LAMBDA_API_KEY"],
    optionalEnv: [],
    secretEnv: ["LAMBDA_API_KEY"],
  },
  {
    id: "vast",
    label: "Vast.ai",
    kind: "gpu",
    phase: 2,
    requiredEnv: ["VAST_API_KEY"],
    optionalEnv: [],
    secretEnv: ["VAST_API_KEY"],
  },
  {
    id: "cevvo",
    label: "Cevvo",
    kind: "prices",
    phase: 1,
    requiredEnv: ["CEVVO_API_KEY"],
    optionalEnv: [],
    secretEnv: ["CEVVO_API_KEY"],
  },
];

const PROVIDER_MAP = new Map<string, ProviderSpec>(PROVIDERS.map((p) => [p.id, p]));

export function getProviderSpec(name: string): ProviderSpec {
  const key = name.trim().toLowerCase();
  const spec = PROVIDER_MAP.get(key);
  if (!spec) {
    const allowed = PROVIDERS.map((p) => p.id).join(", ");
    throw new Error(`Unknown provider "${name}". Valid providers: ${allowed}.`);
  }
  return spec;
}

function resolveHomeDir(env?: Record<string, string | undefined>): string {
  const home = env?.HOME?.trim() || env?.USERPROFILE?.trim();
  return home || os.homedir();
}

export function defaultConfigPath(env?: Record<string, string | undefined>): string {
  return path.join(resolveHomeDir(env), ".cevvo", "config.json");
}

export function defaultStatePath(env?: Record<string, string | undefined>): string {
  return path.join(resolveHomeDir(env), ".cevvo", "state.json");
}

function writeRestrictedJson(filePath: string, data: unknown): void {
  const dir = path.dirname(filePath);
  fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
  try {
    fs.chmodSync(dir, 0o700);
  } catch {
    // Ignore chmod failures on filesystems that do not enforce POSIX modes.
  }

  const tmpPath = path.join(dir, `.${path.basename(filePath)}.${crypto.randomBytes(6).toString("hex")}.tmp`);
  const payload = `${JSON.stringify(data, null, 2)}\n`;
  try {
    fs.writeFileSync(tmpPath, payload, { encoding: "utf8", mode: 0o600 });
    fs.chmodSync(tmpPath, 0o600);
    fs.renameSync(tmpPath, filePath);
    fs.chmodSync(filePath, 0o600);
  } catch (err) {
    try {
      fs.unlinkSync(tmpPath);
    } catch {
      // Best-effort temp cleanup.
    }
    throw err;
  }
}

export function readConfigFile(configPath: string): Record<string, string> {
  let raw: string;
  try {
    raw = fs.readFileSync(configPath, "utf8");
  } catch (err) {
    if ((err as NodeJS.ErrnoException)?.code === "ENOENT") {
      return {};
    }
    throw new Error(`Could not read config file at ${configPath}.`);
  }

  let parsed: unknown;
  try {
    parsed = JSON.parse(raw);
  } catch {
    throw new Error(`Config file at ${configPath} is not valid JSON.`);
  }

  if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
    throw new Error(`Config file at ${configPath} must contain a JSON object.`);
  }

  const result: Record<string, string> = {};
  for (const [k, v] of Object.entries(parsed as Record<string, unknown>)) {
    if (typeof v === "string" && v.trim() !== "") {
      result[k] = v.trim();
    }
  }
  return result;
}

export function setProviderKeys(
  provider: string,
  values: Record<string, string | undefined>,
  configPath = defaultConfigPath(),
): { provider: ProviderName; savedVariables: string[] } {
  const spec = getProviderSpec(provider);
  const allowed = new Set([...spec.requiredEnv, ...spec.optionalEnv]);
  const existing = readConfigFile(configPath);
  const savedVariables: string[] = [];

  for (const [envName, rawValue] of Object.entries(values)) {
    if (!allowed.has(envName)) {
      throw new Error(`Variable "${envName}" is not valid for provider "${spec.id}".`);
    }
    const trimmed = rawValue?.trim() ?? "";
    if (trimmed !== "") {
      existing[envName] = trimmed;
      savedVariables.push(envName);
    }
  }

  const missingRequired = spec.requiredEnv.filter((envName) => !existing[envName]);
  if (missingRequired.length > 0) {
    throw new Error(`Missing required variable(s) for ${spec.id}: ${missingRequired.join(", ")}.`);
  }

  writeRestrictedJson(configPath, existing);
  return { provider: spec.id, savedVariables };
}

export function removeProviderKeys(
  provider: string,
  configPath = defaultConfigPath(),
): { provider: ProviderName; removed: boolean; removedVariables: string[] } {
  const spec = getProviderSpec(provider);
  const existing = readConfigFile(configPath);
  const removedVariables: string[] = [];

  for (const envName of [...spec.requiredEnv, ...spec.optionalEnv]) {
    if (envName in existing) {
      delete existing[envName];
      removedVariables.push(envName);
    }
  }

  if (removedVariables.length > 0 || fs.existsSync(configPath)) {
    writeRestrictedJson(configPath, existing);
  }

  return {
    provider: spec.id,
    removed: removedVariables.length > 0,
    removedVariables,
  };
}

export interface LoadCredentialsOptions {
  apiKey?: string;
  keys?: ProviderKeyInput;
  env?: Record<string, string | undefined>;
  configPath?: string;
}

export interface LoadedCredentials {
  byProvider: Map<string, ProviderKeyValues>;
  statuses: ProviderStatus[];
  secrets: string[];
}

function readExplicitValue(
  spec: ProviderSpec,
  envName: string,
  options: LoadCredentialsOptions,
): string | undefined {
  if (spec.id === "cevvo" && envName === "CEVVO_API_KEY" && options.apiKey?.trim()) {
    return options.apiKey.trim();
  }
  const entry = options.keys?.[spec.id];
  if (!entry) return undefined;
  if (typeof entry === "string") {
    if (spec.requiredEnv.length === 1 && spec.requiredEnv[0] === envName && entry.trim()) {
      return entry.trim();
    }
    return undefined;
  }
  const value = entry[envName];
  return typeof value === "string" && value.trim() !== "" ? value.trim() : undefined;
}

export function loadCredentials(options: LoadCredentialsOptions = {}): LoadedCredentials {
  const env = options.env ?? process.env;
  const configPath = options.configPath ?? defaultConfigPath(env);
  const fileValues = readConfigFile(configPath);

  const byProvider = new Map<string, ProviderKeyValues>();
  const statuses: ProviderStatus[] = [];
  const secretSet = new Set<string>();

  for (const spec of PROVIDERS) {
    const resolved: ProviderKeyValues = {};
    const requiredSources = new Set<"option" | "env" | "config">();

    for (const envName of [...spec.requiredEnv, ...spec.optionalEnv]) {
      const explicitVal = readExplicitValue(spec, envName, options);
      const envVal = env[envName]?.trim() || undefined;
      const fileVal = fileValues[envName]?.trim() || undefined;

      if (spec.secretEnv.includes(envName)) {
        if (explicitVal) secretSet.add(explicitVal);
        if (envVal) secretSet.add(envVal);
        if (fileVal) secretSet.add(fileVal);
      }

      const isRequired = spec.requiredEnv.includes(envName);
      if (explicitVal) {
        resolved[envName] = explicitVal;
        if (isRequired) requiredSources.add("option");
      } else if (envVal) {
        resolved[envName] = envVal;
        if (isRequired) requiredSources.add("env");
      } else if (fileVal) {
        resolved[envName] = fileVal;
        if (isRequired) requiredSources.add("config");
      }
    }

    const configured = spec.requiredEnv.every((envName) => Boolean(resolved[envName]));
    let source: CredentialSource = "none";
    if (configured) {
      if (requiredSources.has("option") && requiredSources.size === 1) {
        source = "option";
      } else if (requiredSources.has("env") && requiredSources.has("config")) {
        source = "env+config";
      } else if (requiredSources.has("env") || requiredSources.has("option")) {
        source = "env";
      } else if (requiredSources.has("config")) {
        source = "config";
      }
    }

    byProvider.set(spec.id, resolved);
    statuses.push({
      provider: spec.id,
      label: spec.label,
      kind: spec.kind,
      phase: spec.phase,
      configured,
      source,
      variables: spec.requiredEnv,
      optionalVariables: spec.optionalEnv,
    });
  }

  return { byProvider, statuses, secrets: [...secretSet] };
}

export function collectKnownSecrets(
  env: Record<string, string | undefined> = process.env,
  configPath = defaultConfigPath(env),
): string[] {
  const secrets = new Set<string>();
  const secretNames = new Set(PROVIDERS.flatMap((p) => p.secretEnv));
  for (const name of secretNames) {
    const val = env[name]?.trim();
    if (val) secrets.add(val);
  }
  try {
    const fileValues = readConfigFile(configPath);
    for (const name of secretNames) {
      const val = fileValues[name]?.trim();
      if (val) secrets.add(val);
    }
  } catch {
    // Ignore invalid/unreadable config while collecting redaction values for error formatting.
  }
  return [...secrets];
}

export function readState(statePath: string): LocalState {
  try {
    const raw = fs.readFileSync(statePath, "utf8");
    const parsed = JSON.parse(raw) as Partial<LocalState>;
    if (!parsed || typeof parsed !== "object") {
      return { sandboxes: [], gpus: [] };
    }
    const sandboxes = Array.isArray(parsed.sandboxes)
      ? parsed.sandboxes.filter(
          (entry): entry is StoredSandboxEntry =>
            Boolean(entry) &&
            typeof entry.id === "string" &&
            typeof entry.provider === "string" &&
            typeof entry.providerId === "string" &&
            typeof entry.createdAt === "string",
        )
      : [];
    const gpus = Array.isArray(parsed.gpus)
      ? parsed.gpus.filter(
          (entry): entry is StoredGpuEntry =>
            Boolean(entry) &&
            typeof entry.id === "string" &&
            typeof entry.provider === "string" &&
            typeof entry.providerId === "string" &&
            typeof entry.createdAt === "string",
        )
      : [];
    return { sandboxes, gpus };
  } catch {
    return { sandboxes: [], gpus: [] };
  }
}

export function recordSandboxState(statePath: string, entry: StoredSandboxEntry): void {
  const state = readState(statePath);
  const safeEntry: StoredSandboxEntry = {
    id: entry.id,
    provider: entry.provider,
    providerId: entry.providerId,
    createdAt: entry.createdAt,
    ...(entry.vcpu !== undefined ? { vcpu: entry.vcpu } : {}),
    ...(entry.memoryGiB !== undefined ? { memoryGiB: entry.memoryGiB } : {}),
    ...(entry.image !== undefined ? { image: entry.image } : {}),
    ...(entry.usdPerHour !== undefined ? { usdPerHour: entry.usdPerHour } : {}),
  };
  const next = state.sandboxes.filter((s) => s.id !== safeEntry.id);
  next.push(safeEntry);
  writeRestrictedJson(statePath, { sandboxes: next, gpus: state.gpus });
}

export function removeSandboxState(statePath: string, id: string): void {
  if (!fs.existsSync(statePath)) return;
  const state = readState(statePath);
  const next = state.sandboxes.filter((s) => s.id !== id);
  if (next.length !== state.sandboxes.length) {
    writeRestrictedJson(statePath, { sandboxes: next, gpus: state.gpus });
  }
}

export function recordGpuState(statePath: string, entry: StoredGpuEntry): void {
  const state = readState(statePath);
  const safeEntry: StoredGpuEntry = {
    id: entry.id,
    provider: entry.provider,
    providerId: entry.providerId,
    createdAt: entry.createdAt,
    ...(entry.chip !== undefined ? { chip: entry.chip } : {}),
    ...(entry.count !== undefined ? { count: entry.count } : {}),
    ...(entry.pricing !== undefined ? { pricing: entry.pricing } : {}),
    ...(entry.region !== undefined ? { region: entry.region } : {}),
    ...(entry.image !== undefined ? { image: entry.image } : {}),
    ...(entry.usdPerHour !== undefined ? { usdPerHour: entry.usdPerHour } : {}),
    ...(entry.usdPerGpuHour !== undefined ? { usdPerGpuHour: entry.usdPerGpuHour } : {}),
  };
  const next = state.gpus.filter((g) => g.id !== safeEntry.id);
  next.push(safeEntry);
  writeRestrictedJson(statePath, { sandboxes: state.sandboxes, gpus: next });
}

export function removeGpuState(statePath: string, id: string): void {
  if (!fs.existsSync(statePath)) return;
  const state = readState(statePath);
  const next = state.gpus.filter((g) => g.id !== id);
  if (next.length !== state.gpus.length) {
    writeRestrictedJson(statePath, { sandboxes: state.sandboxes, gpus: next });
  }
}
