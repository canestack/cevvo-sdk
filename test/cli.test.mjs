import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";
import { makeSentinel, makeTempDir } from "./helpers.mjs";

const testDir = path.dirname(fileURLToPath(import.meta.url));
const cliPath = path.resolve(testDir, "..", "dist", "cli.js");
const preloadPath = path.resolve(testDir, "mock-cli-preload.mjs");

function runCli(args, { home, env = {}, input } = {}) {
  const cleanEnv = {
    PATH: process.env.PATH,
    HOME: home,
    ...env,
  };
  return spawnSync(process.execPath, ["--import", preloadPath, cliPath, ...args], {
    env: cleanEnv,
    input,
    encoding: "utf8",
  });
}

test("CLI outputs valid JSON across prices, providers, keys, and sandbox subcommands without leaking secrets", (t) => {
  const home = makeTempDir(t);
  const secret = makeSentinel("cli-e2b");

  // providers lists every provider as "no key" when clean
  const provTable = runCli(["providers"], { home });
  assert.equal(provTable.status, 0, provTable.stderr);
  assert.match(provTable.stdout, /e2b\s+sandbox\s+no key/);
  assert.match(provTable.stdout, /daytona\s+sandbox\s+no key/);
  assert.match(provTable.stdout, /modal\s+sandbox\s+no key/);

  // prices --json
  const sbPrices = runCli(["prices", "sandboxes", "--kind", "agent-sandbox", "--limit", "2", "--json"], {
    home,
  });
  assert.equal(sbPrices.status, 0, sbPrices.stderr);
  assert.equal(JSON.parse(sbPrices.stdout).length, 2);

  const gpuPrices = runCli(["prices", "gpus", "--json"], { home });
  assert.equal(gpuPrices.status, 0, gpuPrices.stderr);
  assert.equal(JSON.parse(gpuPrices.stdout)[0].slug, "rtx-4090");

  const modelPrices = runCli(["prices", "models", "--maker", "DeepSeek", "--json"], { home });
  assert.equal(modelPrices.status, 0, modelPrices.stderr);
  assert.equal(JSON.parse(modelPrices.stdout).length, 1);

  // keys set via stdin writes 0600 file and omits key value from output
  const keySet = runCli(["keys", "set", "e2b", "--json"], { home, input: `${secret}\n` });
  assert.equal(keySet.status, 0, keySet.stderr);
  assert.equal(keySet.stdout.includes(secret), false);
  assert.equal(keySet.stderr.includes(secret), false);
  const setPayload = JSON.parse(keySet.stdout);
  assert.equal(setPayload.provider, "e2b");
  assert.equal(fs.statSync(path.join(home, ".cevvo", "config.json")).mode & 0o777, 0o600);

  // providers --json never echoes the saved key
  const provJson = runCli(["providers", "--json"], { home });
  assert.equal(provJson.status, 0, provJson.stderr);
  assert.equal(provJson.stdout.includes(secret), false);
  const e2bStatus = JSON.parse(provJson.stdout).find((p) => p.provider === "e2b");
  assert.equal(e2bStatus.configured, true);
  assert.equal(e2bStatus.source, "config");

  // sandbox create, exec, ls, stop with --json
  const created = runCli(["sandbox", "create", "--cpu", "2", "--mem", "4", "--json"], { home });
  assert.equal(created.status, 0, created.stderr);
  assert.equal(created.stdout.includes(secret), false);
  const createdJson = JSON.parse(created.stdout);
  assert.equal(createdJson.id, "e2b:sbx-cli-1");
  assert.equal(createdJson.route.chosen, "e2b");

  const execRes = runCli(["sandbox", "exec", "e2b:sbx-cli-1", "--json", "--", "echo", "hi", "--json"], {
    home,
  });
  assert.equal(execRes.status, 0, execRes.stderr);
  const execJson = JSON.parse(execRes.stdout);
  assert.equal(execJson.stdout, "hi from cli\n");
  assert.equal(execJson.exitCode, 0);

  const listed = runCli(["sandbox", "ls", "--json"], { home });
  assert.equal(listed.status, 0, listed.stderr);
  assert.equal(JSON.parse(listed.stdout)[0].id, "e2b:sbx-cli-1");

  const stopped = runCli(["sandbox", "stop", "e2b:sbx-cli-1", "--json"], { home });
  assert.equal(stopped.status, 0, stopped.stderr);
  assert.deepEqual(JSON.parse(stopped.stdout), { id: "e2b:sbx-cli-1", stopped: true });

  // Upstream failure echoing secret exits non-zero with one redacted line
  const failed = runCli(["sandbox", "create"], {
    home,
    env: { CEVVO_TEST_FAIL_ECHO: "1" },
  });
  assert.notEqual(failed.status, 0);
  assert.equal(failed.stderr.includes(secret), false);
  assert.equal(failed.stdout.includes(secret), false);
  assert.equal(failed.stderr.trim().split("\n").length, 1);

  // keys rm removes saved key
  const keyRm = runCli(["keys", "rm", "e2b", "--json"], { home });
  assert.equal(keyRm.status, 0, keyRm.stderr);
  assert.equal(JSON.parse(keyRm.stdout).removed, true);

  // prices sandboxes sorts cheapest first across categories when limited to 3
  const topThree = runCli(["prices", "sandboxes", "--limit", "3", "--json"], { home });
  assert.equal(topThree.status, 0, topThree.stderr);
  assert.deepEqual(
    JSON.parse(topThree.stdout).map((s) => s.slug),
    ["cloud-browser", "daytona", "e2b"],
  );
});

test("CLI gpu launch confirms unless --yes is passed, supports direct pricing fallback, ssh/ls/stop, and redacts secrets", (t) => {
  const home = makeTempDir(t);
  const runpodKey = makeSentinel("cli-runpod");
  const cevvoKey = makeSentinel("cli-cevvo");
  const pubKeyPath = path.join(home, "id_ed25519.pub");
  const launchLog = path.join(home, "launches.log");
  fs.writeFileSync(pubKeyPath, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestCliKey test@host\n");

  // Without any keys, exits non-zero with one clear sentence.
  const noKeys = runCli(["gpu", "launch", "--chip", "h100-sxm"], { home });
  assert.notEqual(noKeys.status, 0);
  assert.equal(noKeys.stderr.trim().split("\n").length, 1);
  assert.match(noKeys.stderr, /CEVVO_API_KEY/);

  // Declining confirmation (and default empty reply) never triggers a launch request.
  for (const reply of ["n\n", ""]) {
    const declined = runCli(["gpu", "launch", "--chip", "h100-sxm"], {
      home,
      env: { CEVVO_API_KEY: cevvoKey, RUNPOD_API_KEY: runpodKey, CEVVO_TEST_LAUNCH_LOG: launchLog },
      input: reply,
    });
    assert.notEqual(declined.status, 0);
    assert.match(declined.stdout, /Chosen cloud: runpod/);
    assert.match(declined.stdout, /Launch for \$1\.99\/hr\? \[y\/N\]/);
    assert.equal(fs.existsSync(launchLog), false);
    assert.equal(declined.stdout.includes(runpodKey), false);
    assert.equal(declined.stderr.includes(runpodKey), false);
  }

  // Confirming with "y" launches and prints SSH command.
  const accepted = runCli(["gpu", "launch", "--chip", "h100-sxm"], {
    home,
    env: { CEVVO_API_KEY: cevvoKey, RUNPOD_API_KEY: runpodKey, CEVVO_TEST_LAUNCH_LOG: launchLog },
    input: "y\n",
  });
  assert.equal(accepted.status, 0, accepted.stderr);
  assert.match(accepted.stdout, /Launch for \$1\.99\/hr\? \[y\/N\]/);
  assert.match(accepted.stdout, /Launched runpod:pod-cli-1/);
  assert.match(accepted.stdout, /ssh -p 40022 root@203\.0\.113\.20/);
  assert.equal(fs.readFileSync(launchLog, "utf8").trim().split("\n").length, 1);

  // --yes skips prompt, prints valid JSON, and falls back plainly when CEVVO_API_KEY is absent.
  const autoLaunch = runCli(
    ["gpu", "launch", "--chip", "h100-sxm", "--ssh-key", pubKeyPath, "--yes", "--json"],
    {
      home,
      env: { RUNPOD_API_KEY: runpodKey, CEVVO_TEST_LAUNCH_LOG: launchLog },
    },
  );
  assert.equal(autoLaunch.status, 0, autoLaunch.stderr);
  assert.match(autoLaunch.stderr, /CEVVO_API_KEY is not set/);
  assert.equal(autoLaunch.stdout.includes("Launch for"), false);
  assert.equal(autoLaunch.stdout.includes(runpodKey), false);
  const autoJson = JSON.parse(autoLaunch.stdout);
  assert.equal(autoJson.id, "runpod:pod-cli-1");
  assert.equal(autoJson.usdPerHour, 1.99);
  assert.equal(autoJson.route.priceSource, "provider");

  // gpu ls, ssh, and stop.
  const listed = runCli(["gpu", "ls", "--json"], { home, env: { RUNPOD_API_KEY: runpodKey } });
  assert.equal(listed.status, 0, listed.stderr);
  assert.equal(JSON.parse(listed.stdout)[0].id, "runpod:pod-cli-1");

  const sshPlain = runCli(["gpu", "ssh", "runpod:pod-cli-1"], {
    home,
    env: { RUNPOD_API_KEY: runpodKey },
  });
  assert.equal(sshPlain.status, 0, sshPlain.stderr);
  assert.equal(sshPlain.stdout.trim(), "ssh -p 40022 root@203.0.113.20");

  const sshJson = runCli(["gpu", "ssh", "runpod:pod-cli-1", "--json"], {
    home,
    env: { RUNPOD_API_KEY: runpodKey },
  });
  assert.equal(sshJson.status, 0, sshJson.stderr);
  assert.equal(JSON.parse(sshJson.stdout).port, 40022);

  const stopped = runCli(["gpu", "stop", "runpod:pod-cli-1", "--json"], {
    home,
    env: { RUNPOD_API_KEY: runpodKey },
  });
  assert.equal(stopped.status, 0, stopped.stderr);
  assert.deepEqual(JSON.parse(stopped.stdout), { id: "runpod:pod-cli-1", stopped: true });

  // Upstream failure echoing secret exits non-zero with one redacted line.
  const failed = runCli(["gpu", "launch", "--chip", "h100-sxm", "--yes"], {
    home,
    env: { RUNPOD_API_KEY: runpodKey, CEVVO_TEST_FAIL_ECHO: "1" },
  });
  assert.notEqual(failed.status, 0);
  assert.equal(failed.stderr.includes(runpodKey), false);
  assert.equal(failed.stdout.includes(runpodKey), false);
  assert.match(failed.stderr, /\[REDACTED\]/);
});
