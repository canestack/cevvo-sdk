import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { Cevvo, selectFixedSize } from "../dist/index.js";
import { jsonResponse, makeSentinel, makeTempDir, samplePricesResponse } from "./helpers.mjs";

function makeStubAdapter(id, priceSlug, opts = {}) {
  return {
    id,
    priceSlug,
    resolveSize(vcpu, memoryGiB) {
      if (opts.tiers) {
        const tier = selectFixedSize(opts.tiers, vcpu, memoryGiB);
        if (!tier) throw new Error("no size tier fits request");
        return tier;
      }
      return { vcpu, memoryGiB };
    },
    async create(req, ctx) {
      if (opts.failWith) {
        throw new Error(ctx.redact(opts.failWith(ctx)));
      }
      return {
        providerId: `${id}-42`,
        status: "running",
        vcpu: req.vcpu,
        memoryGiB: req.memoryGiB,
        image: req.image,
        files: {
          async read() {
            return `content-${id}`;
          },
          async write() {},
        },
        async exec(command) {
          return { stdout: `${id}:${command}`, stderr: "", exitCode: 0, durationMs: 1 };
        },
        async stop() {
          opts.onStop?.(`${id}-42`);
        },
      };
    },
    async get(providerId) {
      return {
        providerId,
        status: "running",
        files: {
          async read() {
            return "";
          },
          async write() {},
        },
        async exec(command) {
          return { stdout: `get:${id}:${command}`, stderr: "", exitCode: 0, durationMs: 1 };
        },
        async stop() {
          opts.onStop?.(providerId);
        },
      };
    },
    async list() {
      return [{ providerId: `${id}-42`, status: "running", vcpu: 2, memoryGiB: 4 }];
    },
    async stop(providerId) {
      opts.onStop?.(providerId);
    },
  };
}

test("router picks cheapest configured provider, records state without secrets, and supports get/list/stop", async (t) => {
  const dir = makeTempDir(t);
  const e2bKey = makeSentinel("e2b");
  const daytonaKey = makeSentinel("daytona");
  const stopped = [];

  const cv = new Cevvo({
    policy: "cheapest",
    env: { HOME: dir, E2B_API_KEY: e2bKey, DAYTONA_API_KEY: daytonaKey },
    fetch: async () => jsonResponse(samplePricesResponse()),
    adapters: [
      makeStubAdapter("e2b", "e2b", { onStop: (id) => stopped.push(id) }),
      makeStubAdapter("daytona", "daytona", { onStop: (id) => stopped.push(id) }),
      makeStubAdapter("modal", "modal-sandboxes"),
    ],
  });

  const sb = await cv.sandboxes.create({ vcpu: 2, memoryGiB: 4 });
  // Sample fixture sets Daytona to $0.15/h vs E2B $0.1656/h.
  assert.equal(sb.id, "daytona:daytona-42");
  assert.equal(sb.provider, "daytona");
  assert.equal(sb.usdPerHour, 0.15);
  assert.equal(sb.route.chosen, "daytona");
  assert.equal(sb.route.candidates.find((c) => c.provider === "modal").status, "skipped");

  const statePath = path.join(dir, ".cevvo", "state.json");
  const rawState = fs.readFileSync(statePath, "utf8");
  assert.ok(rawState.includes("daytona:daytona-42"));
  assert.equal(rawState.includes(e2bKey), false);
  assert.equal(rawState.includes(daytonaKey), false);

  const listed = await cv.sandboxes.list();
  assert.equal(listed.length, 2);

  const reattached = await cv.sandboxes.get(sb.id);
  assert.equal((await reattached.exec("id")).stdout, "get:daytona:id");

  await sb.stop();
  assert.deepEqual(stopped, ["daytona-42"]);
  assert.deepEqual(JSON.parse(fs.readFileSync(statePath, "utf8")).sandboxes, []);
});

test("router respects prefer policy, only filter, and falls back with redacted failure reason", async (t) => {
  const dir = makeTempDir(t);
  const e2bKey = makeSentinel("e2b-fail");
  const daytonaKey = makeSentinel("daytona-ok");

  const cv = new Cevvo({
    policy: "prefer",
    prefer: ["e2b", "daytona"],
    only: ["e2b", "daytona"],
    env: { HOME: dir, E2B_API_KEY: e2bKey, DAYTONA_API_KEY: daytonaKey },
    fetch: async () => jsonResponse(samplePricesResponse()),
    adapters: [
      makeStubAdapter("e2b", "e2b", {
        failWith: () => `quota hit using ${e2bKey}`,
      }),
      makeStubAdapter("daytona", "daytona"),
      makeStubAdapter("modal", "modal-sandboxes"),
    ],
  });

  const sb = await cv.sandboxes.create({ vcpu: 2, memoryGiB: 4 });
  assert.equal(sb.provider, "daytona");
  const e2bEntry = sb.route.candidates.find((c) => c.provider === "e2b");
  assert.equal(e2bEntry.status, "failed");
  assert.equal(e2bEntry.reason.includes(e2bKey), false);
  assert.match(e2bEntry.reason, /\[REDACTED\]/);
  const modalEntry = sb.route.candidates.find((c) => c.provider === "modal");
  assert.equal(modalEntry.status, "skipped");
  assert.match(modalEntry.reason, /only/);
});

test("router filters providers using needs from /v1/prices and skips unpublished needs", async (t) => {
  const dir = makeTempDir(t);
  const env = {
    HOME: dir,
    E2B_API_KEY: makeSentinel("e2b"),
    DAYTONA_API_KEY: makeSentinel("daytona"),
  };
  const prices = samplePricesResponse();
  // Make E2B cheaper so only the gpu filter forces Daytona.
  prices.sandboxes[0].cpu_usd_per_vcpu_hour = 0.01;
  prices.sandboxes[0].ram_usd_per_gib_hour = 0.01;

  const cv = new Cevvo({
    env,
    fetch: async () => jsonResponse(prices),
    adapters: [makeStubAdapter("e2b", "e2b"), makeStubAdapter("daytona", "daytona")],
  });

  const gpuSb = await cv.sandboxes.create({ vcpu: 2, memoryGiB: 4, needs: ["gpu", "persistence"] });
  assert.equal(gpuSb.provider, "daytona");
  const skippedE2b = gpuSb.route.candidates.find((c) => c.provider === "e2b");
  assert.equal(skippedE2b.status, "skipped");
  assert.match(skippedE2b.reason, /gpu/);

  await assert.rejects(
    () => cv.sandboxes.create({ vcpu: 2, memoryGiB: 4, needs: ["ports"] }),
    /ports \(not in \/v1\/prices\)/,
  );
});

test("router selects smallest fitting fixed size tier and bills at that tier", async (t) => {
  const dir = makeTempDir(t);
  const fixedAdapter = makeStubAdapter("fixed-cloud", "fixed-cloud", {
    tiers: [
      { vcpu: 1, memoryGiB: 2, usdPerHour: 0.08 },
      { vcpu: 4, memoryGiB: 8, usdPerHour: 0.32 },
      { vcpu: 8, memoryGiB: 16, usdPerHour: 0.64 },
    ],
  });

  const cv = new Cevvo({
    env: { HOME: dir },
    fetch: async () => jsonResponse(samplePricesResponse()),
    adapters: [fixedAdapter],
  });

  const sb = await cv.sandboxes.create({ vcpu: 2, memoryGiB: 4 });
  assert.equal(sb.usdPerHour, 0.32);
  assert.equal(sb.route.candidates[0].billedVcpu, 4);
  assert.equal(sb.route.candidates[0].billedMemoryGiB, 8);
});
