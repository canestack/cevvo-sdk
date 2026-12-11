import assert from "node:assert/strict";
import test from "node:test";
import { Cevvo, CevvoError } from "../dist/index.js";
import {
  jsonResponse,
  makeSentinel,
  makeTempDir,
  sampleGpusResponse,
  sampleModelsResponse,
  samplePricesResponse,
} from "./helpers.mjs";

test("PriceClient filters sandboxes, reads gpu chips, filters models, and caches for TTL", async (t) => {
  const dir = makeTempDir(t);
  const apiKey = makeSentinel("cevvo");
  const calls = [];

  const mockFetch = async (input, init) => {
    const url = new URL(String(input));
    const auth = new Headers(init?.headers).get("authorization");
    calls.push({ path: url.pathname, auth });
    if (url.pathname === "/v1/prices") return jsonResponse(samplePricesResponse());
    if (url.pathname === "/v1/gpus") return jsonResponse(sampleGpusResponse());
    if (url.pathname === "/v1/gpus/h100-sxm") {
      return jsonResponse({ slug: "h100-sxm", offers: [{ cloud: "RunPod", on_demand_usd: 1.99 }] });
    }
    if (url.pathname === "/v1/models") return jsonResponse(sampleModelsResponse());
    if (url.pathname === "/v1/models/glm-5-3") {
      return jsonResponse({ slug: "glm-5-3", maker: "Z.ai" });
    }
    return jsonResponse({ error: { type: "not_found", message: "Not found" } }, 404);
  };

  const cv = new Cevvo({
    apiKey,
    env: { HOME: dir },
    fetch: mockFetch,
    cacheTtlMs: 600_000,
  });

  const sandboxes = await cv.prices.sandboxes({ kind: "agent-sandbox", max: 0.2, limit: 1 });
  assert.equal(sandboxes.length, 1);
  assert.equal(sandboxes[0].slug, "daytona");

  // Second call hits the 10-minute in-memory cache.
  const allAgents = await cv.prices.sandboxes({ kind: "agents" });
  assert.equal(allAgents.length, 3);
  assert.equal(calls.filter((c) => c.path === "/v1/prices").length, 1);

  const gpus = await cv.prices.gpus();
  assert.equal(gpus.length, 2);
  assert.equal(gpus[0].slug, "rtx-4090");

  const gpuDetail = await cv.prices.gpu("h100-sxm");
  assert.equal(gpuDetail.slug, "h100-sxm");
  assert.equal(calls.find((c) => c.path === "/v1/gpus/h100-sxm").auth, `Bearer ${apiKey}`);

  const models = await cv.prices.models({ maker: "deepseek" });
  assert.equal(models.length, 1);
  assert.equal(models[0].slug, "deepseek-v4-1-flash-1017");

  const modelDetail = await cv.prices.model("glm-5-3");
  assert.equal(modelDetail.slug, "glm-5-3");
  assert.equal(calls.find((c) => c.path === "/v1/models/glm-5-3").auth, `Bearer ${apiKey}`);
});

test("PriceClient redacts CEVVO_API_KEY when echoed in error responses", async (t) => {
  const dir = makeTempDir(t);
  const apiKey = makeSentinel("cevvo-secret");

  const cv = new Cevvo({
    env: { HOME: dir, CEVVO_API_KEY: apiKey },
    fetch: async () =>
      jsonResponse(
        { error: { type: "invalid_api_key", message: `Rejected token ${apiKey}` } },
        401,
      ),
  });

  await assert.rejects(
    () => cv.prices.gpu("h100-sxm"),
    (err) => {
      assert.ok(err instanceof CevvoError);
      assert.equal(err.status, 401);
      assert.equal(err.message.includes(apiKey), false);
      assert.match(err.message, /\[REDACTED\]/);
      return true;
    },
  );
});

test("PriceClient.sandboxes sorts cheapest first by 2 vCPU / 4 GiB rate with unpriced entries last", async (t) => {
  const dir = makeTempDir(t);
  const fixture = samplePricesResponse();
  fixture.sandboxes.unshift({
    ...fixture.sandboxes[0],
    slug: "unpriced-cloud",
    name: "Unpriced Cloud",
    ref_2cpu_4gib_hour_usd: null,
  });

  const cv = new Cevvo({
    env: { HOME: dir },
    fetch: async () => jsonResponse(fixture),
  });

  const all = await cv.prices.sandboxes();
  assert.deepEqual(
    all.map((s) => s.slug),
    ["cloud-browser", "daytona", "e2b", "modal-sandboxes", "unpriced-cloud"],
  );

  const topThree = await cv.prices.sandboxes({ limit: 3 });
  assert.deepEqual(
    topThree.map((s) => s.slug),
    ["cloud-browser", "daytona", "e2b"],
  );

  // Cached raw() order remains unchanged.
  const raw = await cv.prices.raw();
  assert.equal(raw.sandboxes[0].slug, "unpriced-cloud");
});
