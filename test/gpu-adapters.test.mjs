import assert from "node:assert/strict";
import test from "node:test";
import { lambdaAdapter, runpodAdapter, vastAdapter } from "../dist/index.js";
import { jsonResponse, makeSentinel } from "./helpers.mjs";

function makeCtx(credentials, fetchImpl) {
  const secrets = Object.values(credentials);
  const redact = (text) => {
    let out = text;
    for (const s of secrets) {
      if (s) out = out.split(s).join("[REDACTED]");
    }
    return out;
  };
  return { credentials, fetch: fetchImpl, redact };
}

test("runpodAdapter checks REST v2 catalog availability, launches, gets SSH, paginates list, terminates, and redacts key", async () => {
  const apiKey = makeSentinel("runpod");
  const pubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestRunpodKey user@host";
  const requests = [];

  const mockFetch = async (input, init = {}) => {
    const url = new URL(String(input));
    const method = (init.method ?? "GET").toUpperCase();
    const auth = new Headers(init.headers).get("authorization");
    assert.equal(auth, `Bearer ${apiKey}`);
    const body = init.body ? JSON.parse(String(init.body)) : undefined;
    requests.push({ method, path: `${url.pathname}${url.search}`, body });

    if (method === "GET" && url.pathname === "/v2/catalog/gpus") {
      return jsonResponse({
        gpus: [
          {
            id: "NVIDIA H100 80GB HBM3",
            name: "H100 SXM",
            memory: 80,
            secure: true,
            community: true,
            price: { secure: 2.69, community: 1.99 },
            maxCount: { secure: 8, community: 4 },
            availability: "HIGH",
            dataCenters: [{ id: "US-TX-3", name: "US Texas 3", availability: "HIGH" }],
          },
          {
            id: "NVIDIA H100 PCIe",
            name: "H100 PCIe",
            memory: 80,
            secure: true,
            community: false,
            price: { secure: 1.5, community: 0 },
            maxCount: { secure: 8, community: 0 },
            availability: "HIGH",
          },
          {
            id: "NVIDIA B200",
            name: "B200",
            memory: 192,
            secure: true,
            community: false,
            price: { secure: 5.5, community: 0 },
            maxCount: { secure: 8, community: 0 },
            availability: "NONE",
          },
        ],
      });
    }

    if (method === "POST" && url.pathname === "/v2/pods") {
      return jsonResponse(
        {
          id: "pod-rp-1",
          name: body.name,
          status: "RUNNING",
          image: body.image,
          cloud: body.cloud,
          dataCenterId: "US-TX-3",
          gpu: { id: body.gpu.id, count: body.gpu.count },
          cost: 3.98,
          ssh: {
            direct: {
              host: "203.0.113.10",
              port: 41022,
              username: "root",
              command: "ssh root@203.0.113.10 -p 41022",
            },
            proxy: {
              host: "ssh.runpod.io",
              port: 22,
              username: "pod-rp-1-token",
            },
          },
          createdAt: "2026-12-11T00:00:00Z",
        },
        201,
      );
    }

    if (method === "GET" && url.pathname === "/v2/pods/pod-rp-1") {
      return jsonResponse({
        id: "pod-rp-1",
        status: "RUNNING",
        gpu: { id: "NVIDIA H100 80GB HBM3", count: 2 },
        cost: 3.98,
        ssh: {
          direct: { host: "203.0.113.10", port: 41022, username: "root" },
          proxy: null,
        },
      });
    }

    if (method === "GET" && url.pathname === "/v2/pods/pod-rp-stopped") {
      return jsonResponse({
        id: "pod-rp-stopped",
        status: "EXITED",
        gpu: { id: "NVIDIA H100 80GB HBM3", count: 1 },
        cost: 1.99,
        ssh: {
          direct: { host: "203.0.113.10", port: 41022, username: "root" },
          proxy: null,
        },
      });
    }

    if (method === "GET" && url.pathname === "/v2/pods") {
      const cursor = url.searchParams.get("cursor");
      if (!cursor) {
        return jsonResponse({
          pods: [
            { id: "pod-rp-1", status: "RUNNING", gpu: { id: "NVIDIA H100 80GB HBM3", count: 2 }, cost: 3.98, ssh: { direct: null, proxy: null } },
            { id: "pod-cpu-only", status: "RUNNING", cost: 0.1, ssh: { direct: null, proxy: null } },
          ],
          pagination: { hasNextPage: true, nextCursor: "cur-2" },
        });
      }
      return jsonResponse({
        pods: [
          { id: "pod-rp-2", status: "PROVISIONING", gpu: { id: "NVIDIA GeForce RTX 4090", count: 1 }, cost: 0.31, ssh: { direct: null, proxy: null } },
        ],
        pagination: { hasNextPage: false, nextCursor: null },
      });
    }

    if (method === "DELETE" && url.pathname === "/v2/pods/pod-rp-1") {
      return new Response(null, { status: 204 });
    }

    return new Response(`bad token ${apiKey}`, { status: 500 });
  };

  const ctx = makeCtx({ RUNPOD_API_KEY: apiKey }, mockFetch);

  // Availability picks H100 SXM community tier (1.99/GPU) rather than PCIe (1.50).
  const avail = await runpodAdapter.checkAvailability({ chip: "h100-sxm", count: 2, pricing: "on-demand" }, ctx);
  assert.equal(avail.available, true);
  assert.equal(avail.usdPerGpuHour, 1.99);
  assert.equal(avail.usdPerHour, 3.98);
  assert.ok(requests[0].path.includes("include=AVAILABILITY"));
  assert.ok(requests[0].path.includes("product=POD"));
  assert.ok(requests[0].path.includes("count=2"));

  // Count 8 falls back to secure tier (maxCount.community is 4).
  const avail8 = await runpodAdapter.checkAvailability({ chip: "h100-sxm", count: 8, pricing: "on-demand" }, ctx);
  assert.equal(avail8.available, true);
  assert.equal(avail8.usdPerGpuHour, 2.69);
  assert.equal(avail8.usdPerHour, 21.52);

  // Out-of-stock chip returns available: false.
  const noStock = await runpodAdapter.checkAvailability({ chip: "b200", count: 1, pricing: "on-demand" }, ctx);
  assert.equal(noStock.available, false);

  // Spot is unsupported in RunPod REST API v2.
  const spot = await runpodAdapter.checkAvailability({ chip: "h100-sxm", count: 1, pricing: "spot" }, ctx);
  assert.equal(spot.available, false);
  assert.match(spot.reason, /on-demand/i);

  // Launch injects env.PUBLIC_KEY with startSsh instead of touching account SSH keys.
  const handle = await runpodAdapter.launch(
    { chip: "h100-sxm", count: 2, pricing: "on-demand", sshPublicKey: pubKey, target: avail.target },
    ctx,
  );
  assert.equal(handle.providerId, "pod-rp-1");
  assert.equal(handle.usdPerHour, 3.98);
  assert.equal(handle.ssh.host, "203.0.113.10");
  assert.equal(handle.ssh.port, 41022);
  const createCall = requests.find((r) => r.method === "POST" && r.path === "/v2/pods");
  assert.deepEqual(createCall.body.gpu, { id: "NVIDIA H100 80GB HBM3", count: 2 });
  assert.equal(createCall.body.cloud, "COMMUNITY");
  assert.equal(createCall.body.startSsh, true);
  assert.deepEqual(createCall.body.ports, ["22/tcp"]);
  assert.equal(createCall.body.env.PUBLIC_KEY, pubKey);
  assert.equal(requests.some((r) => r.path.includes("/ssh-keys")), false);

  // Get returns formatted SSH when running and hides lingering direct mapping when exited.
  const fetched = await runpodAdapter.get("pod-rp-1", ctx);
  assert.equal(fetched.ssh.command, "ssh -p 41022 root@203.0.113.10");
  const stoppedPod = await runpodAdapter.get("pod-rp-stopped", ctx);
  assert.equal(stoppedPod.ssh, null);

  // List paginates and filters out CPU-only pods.
  const list = await runpodAdapter.list(ctx);
  assert.deepEqual(list.map((p) => p.providerId), ["pod-rp-1", "pod-rp-2"]);

  // Stop sends DELETE /v2/pods/{id}.
  await handle.stop();
  assert.ok(requests.some((r) => r.method === "DELETE" && r.path === "/v2/pods/pod-rp-1"));

  // Echoed API key is redacted from error text.
  await assert.rejects(
    () => runpodAdapter.get("missing-pod", ctx),
    (err) => !err.message.includes(apiKey) && err.message.includes("[REDACTED]"),
  );
});

test("lambdaAdapter checks instance-types availability, registers SSH key, launches, strips jupyter secrets, lists, and terminates", async () => {
  const apiKey = makeSentinel("lambda");
  const jupyterSecret = makeSentinel("jupyter");
  const pubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestLambdaKey dev@box";
  const requests = [];

  const mockFetch = async (input, init = {}) => {
    const url = new URL(String(input));
    assert.equal(url.origin, "https://cloud.lambda.com");
    const method = (init.method ?? "GET").toUpperCase();
    assert.equal(new Headers(init.headers).get("authorization"), `Bearer ${apiKey}`);
    const body = init.body ? JSON.parse(String(init.body)) : undefined;
    requests.push({ method, path: `${url.pathname}${url.search}`, body });

    if (method === "GET" && url.pathname === "/api/v1/instance-types") {
      return jsonResponse({
        data: {
          gpu_8x_h100_sxm5: {
            instance_type: {
              name: "gpu_8x_h100_sxm5",
              description: "8x H100 (80 GB SXM5)",
              gpu_description: "H100 (80 GB SXM5)",
              price_cents_per_hour: 2392,
              specs: { vcpus: 208, memory_gib: 1800, storage_gib: 22000, gpus: 8 },
            },
            regions_with_capacity_available: [{ name: "us-east-1", description: "Virginia, USA" }],
          },
          gpu_1x_a10: {
            instance_type: {
              name: "gpu_1x_a10",
              description: "1x A10 (24 GB PCIe)",
              gpu_description: "A10 (24 GB PCIe)",
              price_cents_per_hour: 75,
              specs: { vcpus: 30, memory_gib: 200, storage_gib: 1400, gpus: 1 },
            },
            regions_with_capacity_available: [],
          },
        },
      });
    }

    if (method === "GET" && url.pathname === "/api/v1/ssh-keys") {
      return jsonResponse({ data: [] });
    }

    if (method === "POST" && url.pathname === "/api/v1/ssh-keys") {
      return jsonResponse({
        data: { id: "key-1", name: body.name, public_key: body.public_key },
      });
    }

    if (method === "POST" && url.pathname === "/api/v1/instance-operations/launch") {
      return jsonResponse({ data: { instance_ids: ["inst-lam-1"] } });
    }

    if (method === "GET" && url.pathname === "/api/v1/instances/inst-lam-1") {
      return jsonResponse({
        data: {
          id: "inst-lam-1",
          status: "active",
          ip: "198.51.100.42",
          region: { name: "us-east-1", description: "Virginia, USA" },
          instance_type: {
            name: "gpu_8x_h100_sxm5",
            description: "8x H100 (80 GB SXM5)",
            gpu_description: "H100 (80 GB SXM5)",
            price_cents_per_hour: 2392,
            specs: { vcpus: 208, memory_gib: 1800, storage_gib: 22000, gpus: 8 },
          },
          image: { id: "img-1", family: "lambda-stack-24-04" },
          jupyter_token: jupyterSecret,
          jupyter_url: `https://jupyter.example/?token=${jupyterSecret}`,
        },
      });
    }

    if (method === "GET" && url.pathname === "/api/v1/instances") {
      const pageToken = url.searchParams.get("page_token");
      if (!pageToken) {
        return jsonResponse({
          data: [{ id: "inst-lam-1", status: "active", ip: "198.51.100.42" }],
          page_token: "next-page",
        });
      }
      return jsonResponse({
        data: [{ id: "inst-lam-2", status: "booting" }],
        page_token: null,
      });
    }

    if (method === "POST" && url.pathname === "/api/v1/instance-operations/terminate") {
      return jsonResponse({ data: { terminated_instances: [{ id: body.instance_ids[0] }] } });
    }

    return new Response(`denied ${apiKey}`, { status: 403 });
  };

  const ctx = makeCtx({ LAMBDA_API_KEY: apiKey }, mockFetch);

  const wrongCount = await lambdaAdapter.checkAvailability({ chip: "h100-sxm", count: 1, pricing: "on-demand" }, ctx);
  assert.equal(wrongCount.available, false);
  assert.match(wrongCount.reason, /8x/);

  const emptyRegions = await lambdaAdapter.checkAvailability({ chip: "a10", count: 1, pricing: "on-demand" }, ctx);
  assert.equal(emptyRegions.available, false);

  const spot = await lambdaAdapter.checkAvailability({ chip: "h100-sxm", count: 8, pricing: "spot" }, ctx);
  assert.equal(spot.available, false);

  const avail = await lambdaAdapter.checkAvailability({ chip: "h100-sxm", count: 8, pricing: "on-demand" }, ctx);
  assert.equal(avail.available, true);
  assert.equal(avail.usdPerHour, 23.92);
  assert.equal(avail.usdPerGpuHour, 2.99);
  assert.equal(avail.region, "us-east-1");

  const handle = await lambdaAdapter.launch(
    {
      chip: "h100-sxm",
      count: 8,
      pricing: "on-demand",
      sshPublicKey: pubKey,
      image: "lambda-stack-24-04",
      target: avail.target,
    },
    ctx,
  );
  assert.equal(handle.providerId, "inst-lam-1");
  assert.equal(handle.ssh.command, "ssh ubuntu@198.51.100.42");
  assert.equal(JSON.stringify(handle).includes(jupyterSecret), false);

  const launchCall = requests.find((r) => r.path === "/api/v1/instance-operations/launch");
  assert.equal(launchCall.body.region_name, "us-east-1");
  assert.equal(launchCall.body.instance_type_name, "gpu_8x_h100_sxm5");
  assert.equal(launchCall.body.ssh_key_names.length, 1);
  assert.deepEqual(launchCall.body.image, { family: "lambda-stack-24-04" });

  const list = await lambdaAdapter.list(ctx);
  assert.deepEqual(list.map((i) => i.providerId), ["inst-lam-1", "inst-lam-2"]);

  await handle.stop();
  const termCall = requests.find((r) => r.path === "/api/v1/instance-operations/terminate");
  assert.deepEqual(termCall.body, { instance_ids: ["inst-lam-1"] });

  await assert.rejects(
    () => lambdaAdapter.get("bad-id", ctx),
    (err) => !err.message.includes(apiKey) && err.message.includes("[REDACTED]"),
  );
});

test("vastAdapter searches bundles for on-demand and spot, registers SSH key, accepts ask, reads SSH, paginates v1 list, and destroys", async () => {
  const apiKey = makeSentinel("vast");
  const pubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestVastKey me@laptop";
  const requests = [];

  const mockFetch = async (input, init = {}) => {
    const url = new URL(String(input));
    assert.equal(url.origin, "https://console.vast.ai");
    const method = (init.method ?? "GET").toUpperCase();
    assert.equal(new Headers(init.headers).get("authorization"), `Bearer ${apiKey}`);
    const body = init.body ? JSON.parse(String(init.body)) : undefined;
    requests.push({ method, path: `${url.pathname}${url.search}`, body });

    if (method === "POST" && url.pathname === "/api/v0/bundles") {
      return jsonResponse({
        offers: [
          { id: 202, gpu_name: "H100 SXM", num_gpus: 1, dph_total: 2.15, min_bid: 1.55, rentable: true, geolocation: "US-CA" },
          { id: 101, gpu_name: "H100_SXM", num_gpus: 1, dph_total: 1.85, min_bid: 1.32, rentable: true, geolocation: "DE" },
        ],
      });
    }

    if (method === "GET" && url.pathname === "/api/v0/ssh") {
      return jsonResponse([]);
    }

    if (method === "POST" && url.pathname === "/api/v0/ssh") {
      return jsonResponse({ success: true, key: { id: 7 } });
    }

    if (method === "PUT" && url.pathname === "/api/v0/asks/101") {
      return jsonResponse({ success: true, new_contract: 9001 });
    }

    if (method === "GET" && url.pathname === "/api/v0/instances/9001") {
      return jsonResponse({
        instances: {
          id: 9001,
          actual_status: "running",
          gpu_name: "H100_SXM",
          num_gpus: 1,
          dph_total: 1.32,
          is_bid: true,
          geolocation: "DE",
          image_uuid: "pytorch/pytorch:latest",
          ssh_host: "ssh4.vast.ai",
          ssh_port: 35124,
        },
      });
    }

    if (method === "GET" && url.pathname === "/api/v0/instances/9002") {
      return jsonResponse({
        instances: {
          id: 9002,
          cur_state: "running",
          public_ipaddr: "192.0.2.55",
          ports: { "22/tcp": [{ HostIp: "0.0.0.0", HostPort: "22022" }] },
        },
      });
    }

    if (method === "GET" && url.pathname === "/api/v1/instances") {
      const after = url.searchParams.get("after_token");
      if (!after) {
        return jsonResponse({
          instances: [{ id: 9001, actual_status: "running", gpu_name: "H100_SXM", num_gpus: 1, dph_total: 1.32 }],
          next_token: "tok-2",
        });
      }
      return jsonResponse({
        instances: [{ id: 9002, cur_state: "running" }],
        next_token: null,
      });
    }

    if (method === "DELETE" && url.pathname === "/api/v0/instances/9001") {
      return jsonResponse({ success: true });
    }

    return new Response(`invalid ${apiKey}`, { status: 401 });
  };

  const ctx = makeCtx({ VAST_API_KEY: apiKey }, mockFetch);

  const onDemand = await vastAdapter.checkAvailability({ chip: "h100-sxm", count: 1, pricing: "on-demand" }, ctx);
  assert.equal(onDemand.available, true);
  assert.equal(onDemand.usdPerHour, 1.85);
  assert.equal(requests[0].body.type, "ondemand");

  const spot = await vastAdapter.checkAvailability({ chip: "h100-sxm", count: 1, pricing: "spot" }, ctx);
  assert.equal(spot.available, true);
  assert.equal(spot.usdPerHour, 1.32);
  assert.equal(requests[1].body.type, "bid");

  const handle = await vastAdapter.launch(
    { chip: "h100-sxm", count: 1, pricing: "spot", sshPublicKey: pubKey, target: spot.target },
    ctx,
  );
  assert.equal(handle.providerId, "9001");
  assert.equal(handle.pricing, "spot");
  assert.equal(handle.ssh.command, "ssh -p 35124 root@ssh4.vast.ai");

  const sshPostIdx = requests.findIndex((r) => r.method === "POST" && r.path === "/api/v0/ssh");
  const askPutIdx = requests.findIndex((r) => r.method === "PUT" && r.path === "/api/v0/asks/101");
  assert.ok(sshPostIdx !== -1 && askPutIdx > sshPostIdx);
  assert.equal(requests[askPutIdx].body.price, 1.32);
  assert.equal(requests[askPutIdx].body.runtype, "ssh");

  // Direct port fallback when ssh_host/ssh_port are absent.
  const direct = await vastAdapter.get("9002", ctx);
  assert.equal(direct.ssh.command, "ssh -p 22022 root@192.0.2.55");

  const list = await vastAdapter.list(ctx);
  assert.deepEqual(list.map((i) => i.providerId), ["9001", "9002"]);

  await handle.stop();
  assert.ok(requests.some((r) => r.method === "DELETE" && r.path === "/api/v0/instances/9001"));

  await assert.rejects(
    () => vastAdapter.get("9999", ctx),
    (err) => !err.message.includes(apiKey) && err.message.includes("[REDACTED]"),
  );
});
