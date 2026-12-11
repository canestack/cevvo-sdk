import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import util from "node:util";
import { Cevvo, LaunchCancelledError, parseSoldAsCounts } from "../dist/index.js";
import { jsonResponse, makeSentinel, makeTempDir } from "./helpers.mjs";

function makeStubGpuAdapter(id, cloudAliases, opts = {}) {
  return {
    id,
    cloudAliases,
    ...(opts.noAvailability
      ? {}
      : {
          async checkAvailability(req, ctx) {
            opts.events?.push(`avail:${id}`);
            if (opts.availError) {
              throw new Error(ctx.redact(opts.availError(ctx)));
            }
            if (opts.avail) {
              return typeof opts.avail === "function" ? opts.avail(req, ctx) : opts.avail;
            }
            return { available: true, region: "us-east-1", target: { picked: id } };
          },
        }),
    async launch(req, ctx) {
      opts.events?.push(`launch:${id}`);
      if (opts.launchError) {
        throw new Error(ctx.redact(opts.launchError(ctx)));
      }
      return {
        providerId: `${id}-gpu-1`,
        status: "running",
        chip: req.chip,
        count: req.count,
        pricing: req.pricing,
        region: req.region ?? "us-east-1",
        image: req.image,
        usdPerHour: opts.billedUsdPerHour,
        ssh: {
          host: `${id}.example`,
          port: 2222,
          user: "root",
          command: `ssh -p 2222 root@${id}.example`,
        },
        createdAt: "2026-12-11T00:00:00Z",
        async stop() {
          opts.events?.push(`stop:${id}-gpu-1`);
        },
      };
    },
    async get(providerId) {
      return {
        providerId,
        status: "running",
        ssh: {
          host: `${id}.example`,
          port: 2222,
          user: "root",
          command: `ssh -p 2222 root@${id}.example`,
        },
        async stop() {
          opts.events?.push(`stop:${providerId}`);
        },
      };
    },
    async list() {
      return [
        {
          providerId: `${id}-gpu-1`,
          status: "running",
          chip: "h100-sxm",
          count: 1,
          ssh: { host: `${id}.example`, port: 2222, user: "root", command: `ssh -p 2222 root@${id}.example` },
        },
      ];
    },
    async stop(providerId) {
      opts.events?.push(`stop:${providerId}`);
    },
  };
}

test("parseSoldAsCounts handles numbers, arrays, strings with VRAM suffixes, and ranges", () => {
  assert.equal(parseSoldAsCounts(null), null);
  assert.equal(parseSoldAsCounts(undefined), null);
  assert.deepEqual(parseSoldAsCounts(8), [8]);
  assert.deepEqual(parseSoldAsCounts([8, 1, 4, 2, 4]), [1, 2, 4, 8]);
  assert.deepEqual(parseSoldAsCounts("1x, 2x, 4x, 8x"), [1, 2, 4, 8]);
  assert.deepEqual(parseSoldAsCounts("8x H100 (80 GB)"), [8]);
  assert.deepEqual(parseSoldAsCounts("1-4"), [1, 2, 3, 4]);
  assert.equal(parseSoldAsCounts("per GPU"), null);
});

test("GpuRouter respects sold_as counts, on-demand vs spot, and preserves sandbox state without secrets", async (t) => {
  const dir = makeTempDir(t);
  const statePath = path.join(dir, ".cevvo", "state.json");
  fs.mkdirSync(path.dirname(statePath), { recursive: true, mode: 0o700 });
  fs.writeFileSync(
    statePath,
    JSON.stringify({
      sandboxes: [{ id: "e2b:sb-keep", provider: "e2b", providerId: "sb-keep", createdAt: "2026-12-11T00:00:00Z" }],
    }),
  );

  const cevvoKey = makeSentinel("cevvo");
  const runpodKey = makeSentinel("runpod");
  const lambdaKey = makeSentinel("lambda");
  const vastKey = makeSentinel("vast");
  const events = [];

  const mockFetch = async (input) => {
    const url = new URL(String(input));
    if (url.pathname === "/v1/gpus/h100-sxm") {
      return jsonResponse({
        slug: "h100-sxm",
        offers: [
          { cloud: "Lambda", on_demand_usd: 1.75, spot_usd: null, sold_as: [8] },
          { cloud: "RunPod", on_demand_usd: 2.1, spot_usd: null, sold_as: "1x, 2x, 4x, 8x" },
          { cloud: "Vast.ai", on_demand_usd: 2.4, spot_usd: 1.35, sold_as: "1x, 2x, 4x, 8x" },
        ],
      });
    }
    return jsonResponse({}, 404);
  };

  const cv = new Cevvo({
    env: {
      HOME: dir,
      CEVVO_API_KEY: cevvoKey,
      RUNPOD_API_KEY: runpodKey,
      LAMBDA_API_KEY: lambdaKey,
      VAST_API_KEY: vastKey,
    },
    fetch: mockFetch,
    gpuAdapters: [
      makeStubGpuAdapter("runpod", ["runpod"], { events }),
      makeStubGpuAdapter("lambda", ["lambda"], { events }),
      makeStubGpuAdapter("vast", ["vast.ai"], { events }),
    ],
  });

  // For count=1 on-demand, Lambda ($1.75) is skipped because sold_as is [8].
  const one = await cv.gpus.launch({ chip: "h100-sxm", count: 1, pricing: "on-demand" });
  assert.equal(one.id, "runpod:runpod-gpu-1");
  assert.equal(one.usdPerHour, 2.1);
  assert.equal(one.route.priceSource, "cevvo");
  const skippedLambda = one.route.candidates.find((c) => c.provider === "lambda");
  assert.equal(skippedLambda.status, "skipped");
  assert.match(skippedLambda.reason, /8x/);

  // For count=8 on-demand, Lambda matches sold_as and total rate is 1.75 * 8 = 14.
  const eight = await cv.gpus.launch({ chip: "h100-sxm", count: 8, pricing: "on-demand" });
  assert.equal(eight.provider, "lambda");
  assert.equal(eight.usdPerGpuHour, 1.75);
  assert.equal(eight.usdPerHour, 14);

  // For spot pricing, only Vast.ai has a spot_usd offer.
  const spot = await cv.gpus.launch({ chip: "h100-sxm", count: 1, pricing: "spot" });
  assert.equal(spot.provider, "vast");
  assert.equal(spot.usdPerHour, 1.35);

  const listed = await cv.gpus.list();
  assert.equal(listed.length, 3);
  const reattached = await cv.gpus.get("runpod:runpod-gpu-1");
  assert.equal(reattached.ssh.command, "ssh -p 2222 root@runpod.example");
  assert.equal(reattached.usdPerHour, 2.1);

  const rawState = fs.readFileSync(statePath, "utf8");
  for (const secret of [cevvoKey, runpodKey, lambdaKey, vastKey]) {
    assert.equal(rawState.includes(secret), false);
    assert.equal(JSON.stringify(cv).includes(secret), false);
    assert.equal(JSON.stringify(cv.providers()).includes(secret), false);
    assert.equal(util.inspect(cv, { depth: 6, showHidden: true }).includes(secret), false);
  }

  await one.stop();
  const parsedState = JSON.parse(fs.readFileSync(statePath, "utf8"));
  assert.deepEqual(parsedState.sandboxes.map((s) => s.id), ["e2b:sb-keep"]);
  assert.equal(parsedState.gpus.some((g) => g.id === "runpod:runpod-gpu-1"), false);
});

test("GpuRouter falls back when cheapest lacks live capacity or fails to launch, redacting secrets", async (t) => {
  const dir = makeTempDir(t);
  const cevvoKey = makeSentinel("cevvo");
  const runpodKey = makeSentinel("runpod");
  const lambdaKey = makeSentinel("lambda");
  const vastKey = makeSentinel("vast");
  const events = [];

  const cv = new Cevvo({
    env: {
      HOME: dir,
      CEVVO_API_KEY: cevvoKey,
      RUNPOD_API_KEY: runpodKey,
      LAMBDA_API_KEY: lambdaKey,
      VAST_API_KEY: vastKey,
    },
    fetch: async () =>
      jsonResponse({
        slug: "h100-sxm",
        offers: [
          { cloud: "Vast.ai", on_demand_usd: 1.5, sold_as: [1] },
          { cloud: "RunPod", on_demand_usd: 2.0, sold_as: [1] },
          { cloud: "Lambda", on_demand_usd: 2.5, sold_as: [1] },
        ],
      }),
    gpuAdapters: [
      makeStubGpuAdapter("vast", ["vast.ai"], {
        events,
        avail: { available: false, reason: "no live capacity on Vast.ai" },
      }),
      makeStubGpuAdapter("runpod", ["runpod"], {
        events,
        launchError: () => `host error using ${runpodKey}`,
      }),
      makeStubGpuAdapter("lambda", ["lambda"], { events }),
    ],
  });

  const machine = await cv.gpus.launch({ chip: "h100-sxm", count: 1 });
  assert.equal(machine.provider, "lambda");
  assert.deepEqual(events, ["avail:vast", "avail:runpod", "launch:runpod", "avail:lambda", "launch:lambda"]);
  assert.equal(machine.route.candidates.find((c) => c.provider === "vast").status, "skipped");
  const failedRunpod = machine.route.candidates.find((c) => c.provider === "runpod");
  assert.equal(failedRunpod.status, "failed");
  assert.equal(failedRunpod.reason.includes(runpodKey), false);
  assert.match(failedRunpod.reason, /\[REDACTED\]/);
});

test("GpuRouter falls back to direct provider pricing when CEVVO_API_KEY is absent and fails clearly without prices", async (t) => {
  const dir = makeTempDir(t);
  const notices = [];
  let cevvoCalled = false;

  const cv = new Cevvo({
    env: { HOME: dir, RUNPOD_API_KEY: makeSentinel("rp"), VAST_API_KEY: makeSentinel("vast") },
    fetch: async () => {
      cevvoCalled = true;
      return jsonResponse({}, 500);
    },
    gpuAdapters: [
      makeStubGpuAdapter("runpod", ["runpod"], { avail: { available: true, usdPerHour: 2.4 } }),
      makeStubGpuAdapter("vast", ["vast.ai"], { avail: { available: true, usdPerHour: 1.8 } }),
    ],
  });

  const machine = await cv.gpus.launch({
    chip: "h100-sxm",
    onNotice: (msg) => notices.push(msg),
  });
  assert.equal(cevvoCalled, false);
  assert.equal(machine.provider, "vast");
  assert.equal(machine.usdPerHour, 1.8);
  assert.equal(machine.route.priceSource, "provider");
  assert.equal(notices.length, 1);
  assert.match(notices[0], /CEVVO_API_KEY/);

  const noPriceCv = new Cevvo({
    env: { HOME: dir, RUNPOD_API_KEY: makeSentinel("rp") },
    gpuAdapters: [makeStubGpuAdapter("runpod", ["runpod"], { noAvailability: true })],
  });
  await assert.rejects(() => noPriceCv.gpus.launch({ chip: "h100-sxm" }), /CEVVO_API_KEY is not set/);
});

test("GpuRouter aborts cleanly when confirm returns false and rejects private SSH keys", async (t) => {
  const dir = makeTempDir(t);
  const events = [];

  const cv = new Cevvo({
    env: { HOME: dir, RUNPOD_API_KEY: makeSentinel("rp"), VAST_API_KEY: makeSentinel("vast") },
    gpuAdapters: [
      makeStubGpuAdapter("runpod", ["runpod"], { events, avail: { available: true, usdPerHour: 1.99 } }),
      makeStubGpuAdapter("vast", ["vast.ai"], { events, avail: { available: true, usdPerHour: 2.2 } }),
    ],
  });

  await assert.rejects(
    () => cv.gpus.launch({ chip: "h100-sxm", confirm: () => false }),
    (err) => err instanceof LaunchCancelledError,
  );
  assert.equal(events.some((e) => e.startsWith("launch:")), false);

  await assert.rejects(
    () =>
      cv.gpus.launch({
        chip: "h100-sxm",
        sshPublicKey: "-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----",
      }),
    /public key/i,
  );
});
