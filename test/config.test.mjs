import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import util from "node:util";
import {
  Cevvo,
  loadCredentials,
  removeProviderKeys,
  setProviderKeys,
} from "../dist/index.js";
import { makeSentinel, makeTempDir } from "./helpers.mjs";

test("setProviderKeys writes mode 0600, tightens looser existing file, and removeProviderKeys deletes entries", (t) => {
  const dir = makeTempDir(t);
  const configDir = path.join(dir, ".cevvo");
  const configPath = path.join(configDir, "config.json");
  fs.mkdirSync(configDir, { recursive: true, mode: 0o755 });
  fs.writeFileSync(configPath, "{}\n", { mode: 0o644 });

  const e2bVal = makeSentinel("e2b-file");
  const daytonaVal = makeSentinel("daytona-file");

  setProviderKeys("e2b", { E2B_API_KEY: e2bVal }, configPath);
  setProviderKeys("daytona", { DAYTONA_API_KEY: daytonaVal }, configPath);

  const fileMode = fs.statSync(configPath).mode & 0o777;
  const dirMode = fs.statSync(configDir).mode & 0o777;
  assert.equal(fileMode, 0o600);
  assert.equal(dirMode, 0o700);

  const removed = removeProviderKeys("e2b", configPath);
  assert.equal(removed.removed, true);
  assert.deepEqual(removed.removedVariables, ["E2B_API_KEY"]);
  assert.equal(fs.statSync(configPath).mode & 0o777, 0o600);

  const loaded = loadCredentials({ env: {}, configPath });
  assert.equal(loaded.byProvider.get("e2b").E2B_API_KEY, undefined);
  assert.equal(loaded.byProvider.get("daytona").DAYTONA_API_KEY, daytonaVal);
});

test("environment variables override config file and merge multi-variable providers", (t) => {
  const dir = makeTempDir(t);
  const configPath = path.join(dir, ".cevvo", "config.json");
  const fileE2b = makeSentinel("e2b-from-file");
  const envE2b = makeSentinel("e2b-from-env");
  const modalId = makeSentinel("modal-id");
  const modalSecret = makeSentinel("modal-secret");

  setProviderKeys("e2b", { E2B_API_KEY: fileE2b }, configPath);
  setProviderKeys(
    "modal",
    { MODAL_TOKEN_ID: modalId, MODAL_TOKEN_SECRET: modalSecret },
    configPath,
  );

  const loaded = loadCredentials({
    env: { E2B_API_KEY: envE2b, MODAL_TOKEN_ID: modalId },
    configPath,
  });

  assert.equal(loaded.byProvider.get("e2b").E2B_API_KEY, envE2b);
  assert.equal(loaded.statuses.find((s) => s.provider === "e2b").source, "env");
  assert.equal(loaded.statuses.find((s) => s.provider === "modal").configured, true);
  assert.equal(loaded.statuses.find((s) => s.provider === "modal").source, "env+config");

  const partial = loadCredentials({ env: { MODAL_TOKEN_ID: modalId }, configPath: path.join(dir, "missing.json") });
  assert.equal(partial.statuses.find((s) => s.provider === "modal").configured, false);
});

test("keys never appear in providers(), JSON.stringify(cv), or util.inspect(cv)", (t) => {
  const dir = makeTempDir(t);
  const secret = makeSentinel("never-leak");
  const cv = new Cevvo({
    apiKey: secret,
    keys: { e2b: secret },
    env: { HOME: dir, DAYTONA_API_KEY: secret },
  });

  const serialized = [
    JSON.stringify(cv.providers()),
    JSON.stringify(cv),
    util.inspect(cv, { depth: 6, showHidden: true }),
  ].join("\n");

  assert.equal(serialized.includes(secret), false);
});
