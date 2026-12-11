#!/usr/bin/env node
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import { Writable } from "node:stream";
import {
  collectKnownSecrets,
  defaultConfigPath,
  getProviderSpec,
  removeProviderKeys,
  setProviderKeys,
} from "./config.js";
import { assertPublicSshKey } from "./gpu-router.js";
import { Cevvo, formatUsd } from "./index.js";
import { createRedactor, sanitizeMessage } from "./redact.js";

const BOOLEAN_FLAGS = new Set(["spot", "yes"]);

const HELP_TEXT = `Usage:
  cevvo prices sandboxes [--kind K] [--max USD] [--limit N] [--json]
  cevvo prices gpus [CHIP] [--json]
  cevvo prices models [MODEL] [--maker M] [--limit N] [--json]
  cevvo providers [--json]
  cevvo keys set <provider> [--json]
  cevvo keys rm <provider> [--json]
  cevvo sandbox create [--cpu 2] [--mem 4] [--provider P] [--timeout 30] [--image IMG] [--need CAP] [--json]
  cevvo sandbox exec <id> -- <command...> [--json]
  cevvo sandbox ls [--json]
  cevvo sandbox stop <id> [--json]
  cevvo gpu launch --chip CHIP [--count 1] [--spot] [--provider P] [--region R] [--ssh-key PATH] [--image IMG] [--name NAME] [--yes] [--json]
  cevvo gpu ls [--json]
  cevvo gpu ssh <id> [--json]
  cevvo gpu stop <id> [--json]

Alias: cvo`;

interface ParsedArgs {
  positionals: string[];
  flags: Map<string, string[]>;
  boolFlags: Set<string>;
  json: boolean;
  help: boolean;
  afterDash: string[];
}

function parseArgs(argv: readonly string[]): ParsedArgs {
  const positionals: string[] = [];
  const flags = new Map<string, string[]>();
  const boolFlags = new Set<string>();
  const afterDash: string[] = [];
  let json = false;
  let help = false;

  for (let i = 0; i < argv.length; i++) {
    const token = argv[i]!;
    if (token === "--") {
      afterDash.push(...argv.slice(i + 1));
      break;
    }
    if (token === "--json") {
      json = true;
      continue;
    }
    if (token === "--help" || token === "-h") {
      help = true;
      continue;
    }
    if (token === "-y") {
      boolFlags.add("yes");
      continue;
    }
    if (token.startsWith("--")) {
      const eq = token.indexOf("=");
      if (eq === -1 && BOOLEAN_FLAGS.has(token.slice(2))) {
        boolFlags.add(token.slice(2));
        continue;
      }
      let key: string;
      let value: string;
      if (eq !== -1) {
        key = token.slice(2, eq);
        value = token.slice(eq + 1);
      } else {
        key = token.slice(2);
        const next = argv[i + 1];
        if (next === undefined || next === "--" || next.startsWith("--")) {
          throw new Error(`Flag "--${key}" requires a value.`);
        }
        value = next;
        i++;
      }
      const list = flags.get(key) ?? [];
      list.push(value);
      flags.set(key, list);
      continue;
    }
    positionals.push(token);
  }

  return { positionals, flags, boolFlags, json, help, afterDash };
}

function assertAllowedFlags(
  parsed: Pick<ParsedArgs, "flags" | "boolFlags">,
  allowed: readonly string[],
  allowedBool: readonly string[] = [],
): void {
  const allowedSet = new Set(allowed);
  const allowedBoolSet = new Set(allowedBool);
  for (const key of parsed.flags.keys()) {
    if (!allowedSet.has(key)) {
      throw new Error(`Unknown flag "--${key}".`);
    }
  }
  for (const key of parsed.boolFlags) {
    if (!allowedBoolSet.has(key)) {
      throw new Error(`Unknown flag "--${key}".`);
    }
  }
}

function lastFlag(flags: Map<string, string[]>, name: string): string | undefined {
  const values = flags.get(name);
  return values ? values[values.length - 1] : undefined;
}

function parseNumberFlag(flags: Map<string, string[]>, name: string): number | undefined {
  const raw = lastFlag(flags, name);
  if (raw === undefined) return undefined;
  const value = Number(raw);
  if (raw.trim() === "" || !Number.isFinite(value)) {
    throw new Error(`Flag "--${name}" must be a valid number.`);
  }
  return value;
}

function formatTable(headers: readonly string[], rows: readonly (readonly string[])[]): string {
  const widths = headers.map((h, col) =>
    Math.max(h.length, ...rows.map((row) => (row[col] ?? "").length)),
  );
  const renderRow = (cols: readonly string[]) =>
    cols.map((col, idx) => col.padEnd(widths[idx]!)).join("  ").trimEnd();
  return [renderRow(headers), widths.map((w) => "-".repeat(w)).join("  "), ...rows.map(renderRow)].join(
    "\n",
  );
}

function printJson(value: unknown): void {
  process.stdout.write(`${JSON.stringify(value, null, 2)}\n`);
}

function printKeyValueRecord(record: Record<string, unknown>): void {
  const rows: string[][] = [];
  for (const [key, value] of Object.entries(record)) {
    if (Array.isArray(value)) {
      rows.push([key, `${value.length} item(s)`]);
    } else if (value && typeof value === "object") {
      rows.push([key, JSON.stringify(value)]);
    } else {
      rows.push([key, value === null || value === undefined ? "-" : String(value)]);
    }
  }
  process.stdout.write(`${formatTable(["FIELD", "VALUE"], rows)}\n`);
}

async function promptHiddenLine(prompt: string): Promise<string> {
  let muted = false;
  const output = new Writable({
    write(chunk, encoding, callback) {
      if (!muted) {
        process.stderr.write(chunk, encoding);
      }
      callback();
    },
  });

  const rl = readline.createInterface({
    input: process.stdin,
    output,
    terminal: true,
  });

  return new Promise<string>((resolve, reject) => {
    rl.on("SIGINT", () => {
      muted = false;
      process.stderr.write("\n");
      rl.close();
      reject(new Error("Input cancelled."));
    });
    rl.question(prompt, (answer) => {
      muted = false;
      process.stderr.write("\n");
      rl.close();
      resolve(answer.trim());
    });
    muted = true;
  });
}

async function readStdinLines(): Promise<string[]> {
  const chunks: Buffer[] = [];
  for await (const chunk of process.stdin) {
    chunks.push(typeof chunk === "string" ? Buffer.from(chunk, "utf8") : chunk);
  }
  return Buffer.concat(chunks)
    .toString("utf8")
    .split(/\r?\n/)
    .map((line) => line.trim());
}

async function collectPromptValues(
  prompts: readonly { envName: string; optional: boolean; secret: boolean }[],
): Promise<Record<string, string>> {
  const values: Record<string, string> = {};
  if (!process.stdin.isTTY) {
    const lines = await readStdinLines();
    for (let i = 0; i < prompts.length; i++) {
      const item = prompts[i]!;
      const line = lines[i] ?? "";
      if (line) {
        values[item.envName] = line;
      }
    }
    return values;
  }

  for (const item of prompts) {
    const suffix = item.optional ? " (optional, press Enter to skip)" : "";
    const answer = await promptHiddenLine(`${item.envName}${suffix}: `);
    if (answer) {
      values[item.envName] = answer;
    }
  }
  return values;
}

function readSshPublicKeyFile(rawPath: string): string {
  const home = process.env.HOME?.trim() || process.env.USERPROFILE?.trim() || os.homedir();
  const expanded = rawPath.startsWith("~/") ? path.join(home, rawPath.slice(2)) : rawPath;
  const resolved = path.resolve(expanded);
  let content: string;
  try {
    content = fs.readFileSync(resolved, "utf8").trim();
  } catch {
    throw new Error(`Could not read SSH public key file at ${resolved}.`);
  }
  if (!content) {
    throw new Error(`SSH public key file at ${resolved} is empty.`);
  }
  assertPublicSshKey(content);
  return content;
}

function createLinePrompter(stream: NodeJS.WriteStream): {
  ask(prompt: string): Promise<string>;
  close(): void;
} {
  let rl: readline.Interface | null = null;
  let iterator: AsyncIterator<string> | null = null;

  return {
    async ask(prompt: string): Promise<string> {
      if (process.stdin.isTTY) {
        const ttyRl = readline.createInterface({ input: process.stdin, output: stream });
        try {
          return await new Promise<string>((resolve) => {
            ttyRl.once("SIGINT", () => resolve(""));
            ttyRl.question(prompt, (answer) => resolve(answer.trim()));
          });
        } finally {
          ttyRl.close();
        }
      }
      stream.write(prompt);
      if (!rl) {
        rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
        iterator = rl[Symbol.asyncIterator]();
      }
      const next = await iterator!.next();
      return next.done ? "" : next.value.trim();
    },
    close(): void {
      rl?.close();
      rl = null;
      iterator = null;
    },
  };
}

async function handlePrices(parsed: ParsedArgs, cv: Cevvo): Promise<void> {
  const sub = parsed.positionals[1];
  if (sub === "sandboxes") {
    assertAllowedFlags(parsed, ["kind", "max", "limit"]);
    const kind = lastFlag(parsed.flags, "kind");
    const max = parseNumberFlag(parsed.flags, "max");
    const limit = parseNumberFlag(parsed.flags, "limit");
    const items = await cv.prices.sandboxes({ kind, max, limit });
    if (parsed.json) {
      printJson(items);
      return;
    }
    if (items.length === 0) {
      process.stdout.write("No matching sandboxes found.\n");
      return;
    }
    const rows = items.map((s) => [
      s.slug,
      s.name,
      s.category,
      formatUsd(s.ref_2cpu_4gib_hour_usd),
      formatUsd(s.cpu_usd_per_vcpu_hour),
      formatUsd(s.ram_usd_per_gib_hour),
      s.pricing_model,
    ]);
    process.stdout.write(
      `${formatTable(["SLUG", "NAME", "CATEGORY", "2CPU/4GIB/H", "VCPU/H", "GIB/H", "MODEL"], rows)}\n`,
    );
    return;
  }

  if (sub === "gpus") {
    assertAllowedFlags(parsed, []);
    const chip = parsed.positionals[2];
    if (chip) {
      const detail = await cv.prices.gpu(chip);
      if (parsed.json) {
        printJson(detail);
        return;
      }
      if (Array.isArray(detail.offers) && detail.offers.length > 0) {
        const rows = detail.offers.map((offer) => [
          String(offer.cloud ?? offer.provider ?? "-"),
          formatUsd(typeof offer.on_demand_usd === "number" ? offer.on_demand_usd : null),
          formatUsd(typeof offer.spot_usd === "number" ? offer.spot_usd : null),
        ]);
        process.stdout.write(`${formatTable(["CLOUD", "ON-DEMAND/H", "SPOT/H"], rows)}\n`);
        return;
      }
      printKeyValueRecord(detail);
      return;
    }
    const chips = await cv.prices.gpus();
    if (parsed.json) {
      printJson(chips);
      return;
    }
    const rows = chips.map((g) => [
      g.slug,
      g.name,
      g.memory,
      String(g.clouds),
      g.on_demand_low_usd !== null
        ? `${formatUsd(g.on_demand_low_usd)} (${g.on_demand_low_cloud ?? "-"})`
        : "-",
      g.spot_low_usd !== null ? `${formatUsd(g.spot_low_usd)} (${g.spot_low_cloud ?? "-"})` : "-",
    ]);
    process.stdout.write(
      `${formatTable(["SLUG", "CHIP", "MEMORY", "CLOUDS", "ON-DEMAND LOW", "SPOT LOW"], rows)}\n`,
    );
    return;
  }

  if (sub === "models") {
    assertAllowedFlags(parsed, ["maker", "limit"]);
    const slug = parsed.positionals[2];
    if (slug) {
      const detail = await cv.prices.model(slug);
      if (parsed.json) {
        printJson(detail);
        return;
      }
      printKeyValueRecord(detail);
      return;
    }
    const maker = lastFlag(parsed.flags, "maker");
    const limit = parseNumberFlag(parsed.flags, "limit");
    const models = await cv.prices.models({ maker, limit });
    if (parsed.json) {
      printJson(models);
      return;
    }
    if (models.length === 0) {
      process.stdout.write("No matching models found.\n");
      return;
    }
    const rows = models.map((m) => [
      m.slug,
      m.maker,
      String(m.hosts),
      formatUsd(m.input_low_usd),
      formatUsd(m.output_at_low_usd),
      m.low_host ?? "-",
    ]);
    process.stdout.write(
      `${formatTable(["SLUG", "MAKER", "HOSTS", "INPUT/1M", "OUTPUT/1M", "LOW HOST"], rows)}\n`,
    );
    return;
  }

  throw new Error('Specify a price target: "sandboxes", "gpus", or "models".');
}

function handleProviders(parsed: ParsedArgs, cv: Cevvo): void {
  assertAllowedFlags(parsed, []);
  const statuses = cv.providers();
  if (parsed.json) {
    printJson(statuses);
    return;
  }
  const rows = statuses.map((status) => [
    status.provider,
    status.kind,
    status.configured ? `configured (${status.source})` : "no key",
    [...status.variables, ...status.optionalVariables.map((v) => `${v}?`)].join(", "),
  ]);
  process.stdout.write(`${formatTable(["PROVIDER", "KIND", "STATUS", "VARIABLES"], rows)}\n`);
}

async function handleKeys(parsed: ParsedArgs): Promise<void> {
  assertAllowedFlags(parsed, []);
  const action = parsed.positionals[1];
  const provider = parsed.positionals[2];
  const configPath = defaultConfigPath(process.env);

  if (action === "set") {
    if (!provider) {
      throw new Error('Specify a provider name, for example "cevvo keys set e2b".');
    }
    const spec = getProviderSpec(provider);
    const prompts = [
      ...spec.requiredEnv.map((envName) => ({
        envName,
        optional: false,
        secret: spec.secretEnv.includes(envName),
      })),
      ...spec.optionalEnv.map((envName) => ({
        envName,
        optional: true,
        secret: spec.secretEnv.includes(envName),
      })),
    ];
    const values = await collectPromptValues(prompts);
    const result = setProviderKeys(spec.id, values, configPath);
    if (parsed.json) {
      printJson({
        provider: result.provider,
        savedVariables: result.savedVariables,
        configPath,
      });
      return;
    }
    process.stdout.write(
      `Saved ${result.savedVariables.join(", ")} for ${result.provider} in ${configPath} (mode 0600).\n`,
    );
    return;
  }

  if (action === "rm") {
    if (!provider) {
      throw new Error('Specify a provider name, for example "cevvo keys rm e2b".');
    }
    const result = removeProviderKeys(provider, configPath);
    if (parsed.json) {
      printJson(result);
      return;
    }
    if (!result.removed) {
      process.stdout.write(`No saved key found for ${result.provider}.\n`);
      return;
    }
    process.stdout.write(`Removed ${result.removedVariables.join(", ")} for ${result.provider}.\n`);
    return;
  }

  throw new Error('Specify a keys action: "set <provider>" or "rm <provider>".');
}

async function handleSandbox(parsed: ParsedArgs, cv: Cevvo): Promise<void> {
  const action = parsed.positionals[1];

  if (action === "create") {
    assertAllowedFlags(parsed, ["cpu", "mem", "provider", "timeout", "image", "need", "needs"]);
    const vcpu = parseNumberFlag(parsed.flags, "cpu");
    const memoryGiB = parseNumberFlag(parsed.flags, "mem");
    const timeoutMinutes = parseNumberFlag(parsed.flags, "timeout");
    const provider = lastFlag(parsed.flags, "provider");
    const image = lastFlag(parsed.flags, "image");
    const needs = [
      ...(parsed.flags.get("need") ?? []),
      ...(parsed.flags.get("needs") ?? []).flatMap((item) => item.split(",")),
    ]
      .map((item) => item.trim())
      .filter(Boolean);

    const sandbox = await cv.sandboxes.create({
      vcpu,
      memoryGiB,
      timeoutMinutes,
      provider,
      image,
      needs,
    });

    if (parsed.json) {
      printJson({
        id: sandbox.id,
        provider: sandbox.provider,
        providerId: sandbox.providerId,
        usdPerHour: sandbox.usdPerHour,
        route: sandbox.route,
      });
      return;
    }

    process.stdout.write(
      `Created ${sandbox.id} on ${sandbox.provider} (${formatUsd(sandbox.usdPerHour)}/h).\n`,
    );
    if (sandbox.route && sandbox.route.candidates.length > 0) {
      const rows = sandbox.route.candidates.map((c) => [
        c.provider,
        `${c.billedVcpu} vCPU / ${c.billedMemoryGiB} GiB`,
        formatUsd(c.usdPerHour),
        c.status,
        c.reason ?? "",
      ]);
      process.stdout.write(`${formatTable(["PROVIDER", "SIZE", "USD/H", "STATUS", "NOTE"], rows)}\n`);
    }
    return;
  }

  if (action === "exec") {
    assertAllowedFlags(parsed, ["cwd", "timeout"]);
    const id = parsed.positionals[2];
    if (!id) {
      throw new Error('Specify a sandbox id, for example "cevvo sandbox exec e2b:id -- ls".');
    }
    const commandParts =
      parsed.afterDash.length > 0 ? parsed.afterDash : parsed.positionals.slice(3);
    const command = commandParts.join(" ").trim();
    if (!command) {
      throw new Error('Specify a command to run, for example "cevvo sandbox exec e2b:id -- ls".');
    }
    const cwd = lastFlag(parsed.flags, "cwd");
    const timeoutSeconds = parseNumberFlag(parsed.flags, "timeout");
    const sandbox = await cv.sandboxes.get(id);
    const result = await sandbox.exec(command, { cwd, timeoutSeconds });
    if (parsed.json) {
      printJson(result);
      return;
    }
    if (result.stdout) process.stdout.write(result.stdout);
    if (result.stderr) process.stderr.write(result.stderr);
    if (result.exitCode !== 0) {
      process.exitCode = result.exitCode;
    }
    return;
  }

  if (action === "ls") {
    assertAllowedFlags(parsed, []);
    const list = await cv.sandboxes.list();
    if (parsed.json) {
      printJson(list);
      return;
    }
    if (list.length === 0) {
      process.stdout.write("No running sandboxes found.\n");
      return;
    }
    const rows = list.map((item) => [
      item.id,
      item.provider,
      item.status,
      item.vcpu !== undefined && item.memoryGiB !== undefined
        ? `${item.vcpu} vCPU / ${item.memoryGiB} GiB`
        : "-",
      formatUsd(item.usdPerHour),
      item.image ?? "-",
    ]);
    process.stdout.write(
      `${formatTable(["ID", "PROVIDER", "STATUS", "SIZE", "USD/H", "IMAGE"], rows)}\n`,
    );
    return;
  }

  if (action === "stop") {
    assertAllowedFlags(parsed, []);
    const id = parsed.positionals[2];
    if (!id) {
      throw new Error('Specify a sandbox id, for example "cevvo sandbox stop e2b:id".');
    }
    await cv.sandboxes.stop(id);
    if (parsed.json) {
      printJson({ id, stopped: true });
      return;
    }
    process.stdout.write(`Stopped ${id}.\n`);
    return;
  }

  throw new Error('Specify a sandbox action: "create", "exec", "ls", or "stop".');
}

async function handleGpu(parsed: ParsedArgs, cv: Cevvo): Promise<void> {
  const action = parsed.positionals[1];

  if (action === "launch") {
    assertAllowedFlags(
      parsed,
      ["chip", "count", "provider", "region", "ssh-key", "image", "name"],
      ["spot", "yes"],
    );
    const chip = lastFlag(parsed.flags, "chip")?.trim();
    if (!chip) {
      throw new Error('Specify a GPU chip, for example "cevvo gpu launch --chip h100-sxm".');
    }
    const count = parseNumberFlag(parsed.flags, "count");
    const pricing = parsed.boolFlags.has("spot") ? "spot" : "on-demand";
    const autoYes = parsed.boolFlags.has("yes");
    const provider = lastFlag(parsed.flags, "provider");
    const region = lastFlag(parsed.flags, "region");
    const image = lastFlag(parsed.flags, "image");
    const name = lastFlag(parsed.flags, "name");
    const sshKeyPath = lastFlag(parsed.flags, "ssh-key");
    const sshPublicKey = sshKeyPath ? readSshPublicKeyFile(sshKeyPath) : undefined;

    const promptStream = parsed.json ? process.stderr : process.stdout;
    const prompter = createLinePrompter(promptStream);

    let gpu;
    try {
      gpu = await cv.gpus.launch({
        chip,
        count,
        pricing,
        provider,
        region,
        image,
        name,
        sshPublicKey,
        onNotice(message) {
          process.stderr.write(`${message}\n`);
        },
        async confirm(plan) {
          const priceLabel =
            plan.usdPerHour !== null ? `${formatUsd(plan.usdPerHour)}/hr` : "unknown hourly price";
          const regionNote = plan.region ? ` in ${plan.region}` : "";
          if (!parsed.json || !autoYes) {
            promptStream.write(
              `Chosen cloud: ${plan.provider} (${plan.count}x ${plan.chip}, ${plan.pricing}${regionNote}) at ${priceLabel}.\n`,
            );
          }
          if (autoYes) {
            return true;
          }
          const prompt =
            plan.usdPerHour !== null
              ? `Launch for ${formatUsd(plan.usdPerHour)}/hr? [y/N] `
              : "Launch with unknown hourly price? [y/N] ";
          const answer = await prompter.ask(prompt);
          return /^y(?:es)?$/i.test(answer);
        },
      });
    } finally {
      prompter.close();
    }

    if (parsed.json) {
      printJson({
        id: gpu.id,
        provider: gpu.provider,
        providerId: gpu.providerId,
        chip: gpu.chip,
        count: gpu.count,
        pricing: gpu.pricing,
        status: gpu.status,
        region: gpu.region,
        image: gpu.image,
        usdPerHour: gpu.usdPerHour,
        usdPerGpuHour: gpu.usdPerGpuHour,
        ssh: gpu.ssh,
        route: gpu.route,
      });
      return;
    }

    const gpuLabel = `${gpu.count ?? count ?? 1}x ${gpu.chip ?? chip}`;
    process.stdout.write(
      `Launched ${gpu.id} on ${gpu.provider} (${gpuLabel}, ${formatUsd(gpu.usdPerHour)}/hr, status: ${gpu.status}).\n`,
    );
    if (gpu.ssh) {
      process.stdout.write(`SSH: ${gpu.ssh.command}\n`);
    }
    if (gpu.route && gpu.route.candidates.length > 0) {
      const rows = gpu.route.candidates.map((c) => [
        c.provider,
        `${c.count}x ${c.chip} (${c.pricing})`,
        formatUsd(c.usdPerHour),
        c.status,
        c.reason ?? "",
      ]);
      process.stdout.write(`${formatTable(["PROVIDER", "GPU", "USD/H", "STATUS", "NOTE"], rows)}\n`);
    }
    return;
  }

  if (action === "ls") {
    assertAllowedFlags(parsed, []);
    const list = await cv.gpus.list();
    if (parsed.json) {
      printJson(list);
      return;
    }
    if (list.length === 0) {
      process.stdout.write("No GPU machines found.\n");
      return;
    }
    const rows = list.map((item) => [
      item.id,
      item.provider,
      item.status,
      item.count !== undefined && item.chip ? `${item.count}x ${item.chip}` : item.chip ?? "-",
      formatUsd(item.usdPerHour),
      item.region ?? "-",
      item.ssh?.command ?? "-",
    ]);
    process.stdout.write(
      `${formatTable(["ID", "PROVIDER", "STATUS", "GPU", "USD/H", "REGION", "SSH"], rows)}\n`,
    );
    return;
  }

  if (action === "ssh") {
    assertAllowedFlags(parsed, []);
    const id = parsed.positionals[2];
    if (!id) {
      throw new Error('Specify a GPU id, for example "cevvo gpu ssh runpod:id".');
    }
    const gpu = await cv.gpus.get(id);
    if (!gpu.ssh) {
      throw new Error(`SSH details are not ready yet for ${gpu.id} (status: ${gpu.status}).`);
    }
    if (parsed.json) {
      printJson({
        id: gpu.id,
        provider: gpu.provider,
        status: gpu.status,
        ...gpu.ssh,
      });
      return;
    }
    process.stdout.write(`${gpu.ssh.command}\n`);
    return;
  }

  if (action === "stop") {
    assertAllowedFlags(parsed, []);
    const id = parsed.positionals[2];
    if (!id) {
      throw new Error('Specify a GPU id, for example "cevvo gpu stop runpod:id".');
    }
    await cv.gpus.stop(id);
    if (parsed.json) {
      printJson({ id, stopped: true });
      return;
    }
    process.stdout.write(`Stopped ${id}.\n`);
    return;
  }

  throw new Error('Specify a gpu action: "launch", "ls", "ssh", or "stop".');
}

async function main(): Promise<void> {
  const parsed = parseArgs(process.argv.slice(2));
  const command = parsed.positionals[0];

  if (parsed.help || !command || command === "help") {
    process.stdout.write(`${HELP_TEXT}\n`);
    return;
  }

  if (command === "keys") {
    await handleKeys(parsed);
    return;
  }

  const cv = new Cevvo();

  if (command === "prices") {
    await handlePrices(parsed, cv);
    return;
  }
  if (command === "providers") {
    handleProviders(parsed, cv);
    return;
  }
  if (command === "sandbox") {
    await handleSandbox(parsed, cv);
    return;
  }
  if (command === "gpu") {
    await handleGpu(parsed, cv);
    return;
  }

  throw new Error(`Unknown command "${command}". Run "cevvo --help" for usage.`);
}

main().catch((err: unknown) => {
  const redact = createRedactor(collectKnownSecrets(process.env));
  const line = sanitizeMessage(err, redact).replace(/\s+/g, " ").trim();
  const sentence = /[.!?]$/.test(line) ? line : `${line}.`;
  process.stderr.write(`${sentence}\n`);
  process.exitCode = 1;
});
