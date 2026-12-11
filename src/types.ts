export type ProviderName =
  | "e2b"
  | "daytona"
  | "modal"
  | "runpod"
  | "lambda"
  | "vast"
  | "cevvo";

export type SandboxProviderName = "e2b" | "daytona" | "modal";

export type GpuProviderName = "runpod" | "lambda" | "vast";

export type GpuPricingMode = "on-demand" | "spot";

export type ProviderKind = "sandbox" | "gpu" | "prices";

export type CredentialSource = "env" | "config" | "env+config" | "option" | "none";

export interface ProviderSpec {
  readonly id: ProviderName;
  readonly label: string;
  readonly kind: ProviderKind;
  readonly phase: 1 | 2;
  readonly requiredEnv: readonly string[];
  readonly optionalEnv: readonly string[];
  readonly secretEnv: readonly string[];
}

export type ProviderKeyValues = Record<string, string>;

export interface ProviderStatus {
  provider: ProviderName;
  label: string;
  kind: ProviderKind;
  phase: 1 | 2;
  configured: boolean;
  source: CredentialSource;
  variables: readonly string[];
  optionalVariables: readonly string[];
}

export interface Plan {
  name: string;
  usd_per_month?: number | null;
  includes?: string | null;
}

export interface Source {
  url: string;
  fact?: string;
  title?: string;
}

export interface SandboxSummary {
  slug: string;
  name: string;
  logo?: string | null;
  category: string;
  url: string;
  pricing_url: string | null;
  tagline: string;
  status: string;
  open_source: string | null;
  self_host: boolean | null;
  gpu: string | null;
  pricing_model: string;
  ref_2cpu_4gib_hour_usd: number | null;
  cpu_usd_per_vcpu_hour: number | null;
  ram_usd_per_gib_hour: number | null;
  session_usd_per_hour: number | null;
  per_call_usd: number | null;
  storage_usd_per_gib_month: number | null;
  billing_increment: string | null;
  free_tier: string | null;
  free_credit_usd: number | null;
  plans: Plan[];
  isolation: string | null;
  cold_start: string | null;
  max_session: string | null;
  persistence: string | null;
  sdks: string[];
  ref_working: string | null;
  sources: Source[];
  [key: string]: unknown;
}

export interface PricesResponse {
  checked: string;
  priced_on: string;
  count: number;
  sandboxes: SandboxSummary[];
}

export interface GpuSummary {
  slug: string;
  name: string;
  maker: string;
  memory: string;
  unit: string;
  clouds: number;
  on_demand_low_usd: number | null;
  on_demand_low_cloud: string | null;
  on_demand_high_usd: number | null;
  on_demand_high_cloud: string | null;
  spot_low_usd: number | null;
  spot_low_cloud: string | null;
  url: string;
}

export interface GpusResponse {
  checked: string;
  unit: string;
  count: number;
  chips: GpuSummary[];
}

export interface GpuOffer {
  cloud?: string;
  cloud_slug?: string;
  slug?: string;
  provider?: string;
  on_demand_usd?: number | null;
  spot_usd?: number | null;
  sold_as?: number | string | readonly (number | string)[] | null;
  in_stock?: boolean | null;
  available?: boolean | null;
  [key: string]: unknown;
}

export interface GpuDetailResponse {
  slug?: string;
  name?: string;
  offers?: GpuOffer[];
  [key: string]: unknown;
}

export interface ModelSummary {
  slug: string;
  id: string;
  name: string;
  maker: string;
  context: number | null;
  open_weights: number | boolean | null;
  hosts: number;
  input_low_usd: number | null;
  output_at_low_usd: number | null;
  low_host: string | null;
  input_high_usd: number | null;
  high_host: string | null;
  url: string;
}

export interface ModelsResponse {
  fetched: string;
  unit: string;
  count: number;
  models: ModelSummary[];
}

export interface ModelDetailResponse {
  slug?: string;
  id?: string;
  name?: string;
  maker?: string;
  [key: string]: unknown;
}

export interface RateLimitInfo {
  limit: number;
  remaining: number;
  reset: number;
}

export interface RequestOptions {
  signal?: AbortSignal;
  timeoutMs?: number;
}

export interface SandboxPriceQuery extends RequestOptions {
  kind?: string;
  max?: number;
  limit?: number;
}

export interface ModelPriceQuery extends RequestOptions {
  maker?: string;
  limit?: number;
}

export type RoutingPolicy = "cheapest" | "prefer";

export interface SandboxCreateOptions {
  vcpu?: number;
  memoryGiB?: number;
  timeoutMinutes?: number;
  image?: string;
  needs?: string[];
  provider?: string;
}

export interface ExecOptions {
  cwd?: string;
  envs?: Record<string, string>;
  timeoutSeconds?: number;
}

export interface ExecResult {
  stdout: string;
  stderr: string;
  exitCode: number;
  durationMs: number;
}

export interface SandboxFiles {
  read(remotePath: string): Promise<string>;
  write(remotePath: string, content: string): Promise<void>;
}

export interface RouteCandidate {
  provider: string;
  priceSlug: string;
  usdPerHour: number | null;
  billedVcpu: number;
  billedMemoryGiB: number;
  status: "selected" | "candidate" | "skipped" | "failed";
  reason?: string;
}

export interface RouteDecision {
  policy: RoutingPolicy;
  requested: {
    vcpu: number;
    memoryGiB: number;
    needs: string[];
    provider?: string;
  };
  chosen: string;
  usdPerHour: number | null;
  candidates: RouteCandidate[];
}

export interface SandboxInfo {
  id: string;
  provider: string;
  providerId: string;
  status: string;
  vcpu?: number;
  memoryGiB?: number;
  image?: string;
  usdPerHour?: number | null;
  createdAt?: string;
}

export interface Sandbox {
  readonly id: string;
  readonly provider: string;
  readonly providerId: string;
  readonly usdPerHour: number | null;
  readonly route: RouteDecision | null;
  readonly files: SandboxFiles;
  exec(command: string, options?: ExecOptions): Promise<ExecResult>;
  stop(): Promise<void>;
}

export interface ResolvedSize {
  vcpu: number;
  memoryGiB: number;
  usdPerHour?: number;
}

export interface FixedSizeTier {
  vcpu: number;
  memoryGiB: number;
  usdPerHour?: number;
}

export interface AdapterCreateRequest {
  vcpu: number;
  memoryGiB: number;
  timeoutMinutes?: number;
  image?: string;
}

export interface AdapterContext {
  credentials: ProviderKeyValues;
  fetch: typeof fetch;
  redact: (text: string) => string;
}

export interface AdapterHandle {
  readonly providerId: string;
  readonly status: string;
  readonly vcpu?: number;
  readonly memoryGiB?: number;
  readonly image?: string;
  readonly createdAt?: string;
  readonly files: SandboxFiles;
  exec(command: string, options?: ExecOptions): Promise<ExecResult>;
  stop(): Promise<void>;
}

export interface SandboxAdapter {
  readonly id: string;
  readonly priceSlug: string;
  resolveSize(vcpu: number, memoryGiB: number): ResolvedSize;
  create(req: AdapterCreateRequest, ctx: AdapterContext): Promise<AdapterHandle>;
  get(providerId: string, ctx: AdapterContext): Promise<AdapterHandle>;
  list(ctx: AdapterContext): Promise<Omit<SandboxInfo, "id" | "provider">[]>;
  stop(providerId: string, ctx: AdapterContext): Promise<void>;
}

export interface ModalProcessLike {
  readonly stdout: { readText(): Promise<string> };
  readonly stderr: { readText(): Promise<string> };
  wait(): Promise<number>;
}

export interface ModalSandboxLike {
  readonly sandboxId: string;
  readonly filesystem: {
    readText(remotePath: string): Promise<string>;
    writeText(data: string, remotePath: string): Promise<void>;
  };
  exec(
    command: string[],
    params?: {
      workdir?: string;
      env?: Record<string, string>;
      timeoutMs?: number;
    },
  ): Promise<ModalProcessLike>;
  terminate(): Promise<void>;
}

export interface ModalClientLike {
  readonly apps: {
    fromName(name: string, params?: { createIfMissing?: boolean }): Promise<unknown>;
  };
  readonly images: {
    fromRegistry(tag: string): unknown;
  };
  readonly sandboxes: {
    create(
      app: unknown,
      image: unknown,
      params?: { cpu?: number; memoryMiB?: number; timeoutMs?: number },
    ): Promise<ModalSandboxLike>;
    fromId(sandboxId: string): Promise<ModalSandboxLike>;
    list(): AsyncIterable<ModalSandboxLike>;
  };
  close(): void;
}

export interface ModalModuleLike {
  ModalClient: new (params?: { tokenId?: string; tokenSecret?: string }) => ModalClientLike;
}

export type ModalModuleLoader = () => Promise<ModalModuleLike>;

export interface StoredSandboxEntry {
  id: string;
  provider: string;
  providerId: string;
  vcpu?: number;
  memoryGiB?: number;
  image?: string;
  usdPerHour?: number | null;
  createdAt: string;
}

export interface StoredGpuEntry {
  id: string;
  provider: string;
  providerId: string;
  chip?: string;
  count?: number;
  pricing?: GpuPricingMode;
  region?: string;
  image?: string;
  usdPerHour?: number | null;
  usdPerGpuHour?: number | null;
  createdAt: string;
}

export interface LocalState {
  sandboxes: StoredSandboxEntry[];
  gpus: StoredGpuEntry[];
}

export interface GpuSshInfo {
  host: string;
  port: number;
  user: string;
  command: string;
}

export interface GpuRouteCandidate {
  provider: string;
  chip: string;
  count: number;
  pricing: GpuPricingMode;
  usdPerGpuHour: number | null;
  usdPerHour: number | null;
  priceSource: "cevvo" | "provider" | "none";
  soldAs?: number[];
  region?: string;
  status: "selected" | "candidate" | "skipped" | "failed";
  reason?: string;
}

export interface GpuRouteDecision {
  policy: RoutingPolicy;
  priceSource: "cevvo" | "provider";
  notice?: string;
  requested: {
    chip: string;
    count: number;
    pricing: GpuPricingMode;
    provider?: string;
    region?: string;
  };
  chosen: string;
  usdPerHour: number | null;
  usdPerGpuHour: number | null;
  candidates: GpuRouteCandidate[];
}

export interface GpuLaunchPlan {
  provider: string;
  chip: string;
  count: number;
  pricing: GpuPricingMode;
  usdPerHour: number | null;
  usdPerGpuHour: number | null;
  priceSource: "cevvo" | "provider" | "none";
  region?: string;
  attempt: number;
}

export interface GpuLaunchOptions {
  chip: string;
  count?: number;
  pricing?: GpuPricingMode;
  sshPublicKey?: string;
  image?: string;
  provider?: string;
  region?: string;
  name?: string;
  /** Called before calling a provider's launch API; return false to abort with no launch. */
  confirm?: (plan: GpuLaunchPlan) => boolean | Promise<boolean>;
  /** Receives plain informational notices such as missing CEVVO_API_KEY fallback. */
  onNotice?: (message: string) => void;
}

export interface GpuInfo {
  id: string;
  provider: string;
  providerId: string;
  status: string;
  chip?: string;
  count?: number;
  pricing?: GpuPricingMode;
  region?: string;
  image?: string;
  usdPerHour?: number | null;
  usdPerGpuHour?: number | null;
  ssh?: GpuSshInfo | null;
  createdAt?: string;
}

export interface GpuMachine {
  readonly id: string;
  readonly provider: string;
  readonly providerId: string;
  readonly chip: string | null;
  readonly count: number | null;
  readonly pricing: GpuPricingMode | null;
  readonly status: string;
  readonly region: string | null;
  readonly image: string | null;
  readonly usdPerHour: number | null;
  readonly usdPerGpuHour: number | null;
  readonly ssh: GpuSshInfo | null;
  readonly route: GpuRouteDecision | null;
  stop(): Promise<void>;
}

export interface GpuAvailabilityRequest {
  chip: string;
  count: number;
  pricing: GpuPricingMode;
  region?: string;
  offer?: GpuOffer;
}

export interface GpuAvailabilityResult {
  available: boolean;
  usdPerHour?: number | null;
  usdPerGpuHour?: number | null;
  region?: string;
  reason?: string;
  target?: unknown;
}

export interface GpuAdapterLaunchRequest {
  chip: string;
  count: number;
  pricing: GpuPricingMode;
  sshPublicKey?: string;
  image?: string;
  region?: string;
  name?: string;
  target?: unknown;
}

export interface GpuAdapterHandle {
  readonly providerId: string;
  readonly status: string;
  readonly chip?: string;
  readonly count?: number;
  readonly pricing?: GpuPricingMode;
  readonly region?: string;
  readonly image?: string;
  readonly usdPerHour?: number | null;
  readonly ssh: GpuSshInfo | null;
  readonly createdAt?: string;
  stop(): Promise<void>;
}

export interface GpuAdapter {
  readonly id: string;
  readonly cloudAliases: readonly string[];
  checkAvailability?(
    req: GpuAvailabilityRequest,
    ctx: AdapterContext,
  ): Promise<GpuAvailabilityResult>;
  launch(req: GpuAdapterLaunchRequest, ctx: AdapterContext): Promise<GpuAdapterHandle>;
  get(providerId: string, ctx: AdapterContext): Promise<GpuAdapterHandle>;
  list(ctx: AdapterContext): Promise<Omit<GpuInfo, "id" | "provider">[]>;
  stop(providerId: string, ctx: AdapterContext): Promise<void>;
}

export type ProviderKeyInput = Partial<Record<ProviderName, string | Record<string, string>>>;

export interface CevvoOptions {
  apiKey?: string;
  baseUrl?: string;
  policy?: RoutingPolicy;
  prefer?: string[];
  only?: string[];
  keys?: ProviderKeyInput;
  env?: Record<string, string | undefined>;
  configPath?: string;
  statePath?: string | null;
  fetch?: typeof fetch;
  timeoutMs?: number;
  cacheTtlMs?: number;
  adapters?: SandboxAdapter[];
  gpuAdapters?: GpuAdapter[];
  modalLoader?: ModalModuleLoader;
}
