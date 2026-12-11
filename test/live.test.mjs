import assert from "node:assert/strict";
import test from "node:test";
import { Cevvo } from "../dist/index.js";

test("live: Cevvo GPU and model detail routes", { skip: !process.env.CEVVO_API_KEY }, async () => {
  const cv = new Cevvo();
  const gpu = await cv.prices.gpu("h100-sxm");
  assert.ok(gpu && typeof gpu === "object");
  const model = await cv.prices.model("glm-5-3");
  assert.ok(model && typeof model === "object");
});

for (const [provider, hasKey] of [
  ["e2b", Boolean(process.env.E2B_API_KEY)],
  ["daytona", Boolean(process.env.DAYTONA_API_KEY)],
  ["modal", Boolean(process.env.MODAL_TOKEN_ID && process.env.MODAL_TOKEN_SECRET)],
]) {
  test(`live: ${provider} sandbox round-trip`, { skip: !hasKey }, async () => {
    const cv = new Cevvo();
    const sb = await cv.sandboxes.create({ provider, vcpu: 1, memoryGiB: 1, timeoutMinutes: 5 });
    try {
      await sb.files.write("/tmp/cevvo-smoke.txt", "ok");
      assert.equal(await sb.files.read("/tmp/cevvo-smoke.txt"), "ok");
      const res = await sb.exec("echo cevvo-ok");
      assert.equal(res.exitCode, 0);
      assert.match(res.stdout, /cevvo-ok/);
    } finally {
      await sb.stop();
    }
  });
}

for (const [provider, hasKey] of [
  ["runpod", Boolean(process.env.RUNPOD_API_KEY)],
  ["lambda", Boolean(process.env.LAMBDA_API_KEY)],
  ["vast", Boolean(process.env.VAST_API_KEY)],
]) {
  test(`live: ${provider} GPU list`, { skip: !hasKey }, async () => {
    const cv = new Cevvo({ only: [provider] });
    const list = await cv.gpus.list();
    assert.ok(Array.isArray(list));
  });
}
