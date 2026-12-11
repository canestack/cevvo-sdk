import fs from "node:fs";
import {
  concatBytes,
  encodeConnectFrame,
  jsonResponse,
  sampleGpusResponse,
  sampleModelsResponse,
  samplePricesResponse,
} from "./helpers.mjs";

const failEcho = process.env.CEVVO_TEST_FAIL_ECHO === "1";
const launchLog = process.env.CEVVO_TEST_LAUNCH_LOG || "";

globalThis.fetch = async (input, init = {}) => {
  const url = new URL(String(input));
  const method = (init.method ?? "GET").toUpperCase();

  if (url.origin === "https://api.cevvo.ai") {
    if (url.pathname === "/v1/prices") return jsonResponse(samplePricesResponse());
    if (url.pathname === "/v1/gpus") return jsonResponse(sampleGpusResponse());
    if (url.pathname === "/v1/models") return jsonResponse(sampleModelsResponse());
    if (url.pathname.startsWith("/v1/gpus/")) {
      const auth = new Headers(init.headers).get("authorization");
      if (!auth) {
        return jsonResponse(
          { error: { type: "missing_api_key", message: "API key required" } },
          401,
        );
      }
      if (failEcho) {
        return jsonResponse({ error: { type: "server_error", message: `bad header ${auth}` } }, 500);
      }
      return jsonResponse({
        slug: url.pathname.split("/").pop(),
        offers: [{ cloud: "RunPod", on_demand_usd: 1.99, spot_usd: 1.49, sold_as: [1, 2, 4, 8] }],
      });
    }
    if (url.pathname.startsWith("/v1/models/")) {
      return jsonResponse({ slug: url.pathname.split("/").pop(), maker: "Z.ai" });
    }
  }

  if (url.origin === "https://api.e2b.app") {
    const apiKey = new Headers(init.headers).get("x-api-key") ?? "";
    if (failEcho) {
      return new Response(`upstream rejected token ${apiKey}`, { status: 500 });
    }
    if (method === "POST" && url.pathname === "/v2/sandboxes") {
      return jsonResponse(
        {
          sandboxID: "sbx-cli-1",
          templateID: "base",
          domain: "e2b.app",
          envdAccessToken: "ephemeral-cli-token",
          cpuCount: 2,
          memoryMB: 4096,
        },
        201,
      );
    }
    if (method === "GET" && url.pathname === "/v2/sandboxes") {
      return jsonResponse([
        {
          sandboxID: "sbx-cli-1",
          templateID: "base",
          state: "running",
          cpuCount: 2,
          memoryMB: 4096,
          startedAt: "2026-12-11T00:00:00Z",
        },
      ]);
    }
    if (method === "GET" && url.pathname === "/sandboxes/sbx-cli-1") {
      return jsonResponse({
        sandboxID: "sbx-cli-1",
        templateID: "base",
        domain: "e2b.app",
        envdAccessToken: "ephemeral-cli-token",
        state: "running",
        cpuCount: 2,
        memoryMB: 4096,
      });
    }
    if (method === "DELETE" && url.pathname === "/sandboxes/sbx-cli-1") {
      return new Response(null, { status: 204 });
    }
  }

  if (url.origin === "https://sandbox.e2b.app" && url.pathname === "/process.Process/Start") {
    const payload = concatBytes([
      encodeConnectFrame({ event: { data: { stdout: Buffer.from("hi from cli\n").toString("base64") } } }),
      encodeConnectFrame({ event: { end: { exitCode: 0, exited: true } } }),
      encodeConnectFrame({}, 2),
    ]);
    return new Response(payload, {
      status: 200,
      headers: { "content-type": "application/connect+json" },
    });
  }

  if (url.origin === "https://api.runpod.io") {
    const auth = new Headers(init.headers).get("authorization") ?? "";
    if (failEcho) {
      return new Response(`upstream rejected token ${auth}`, { status: 500 });
    }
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
        ],
      });
    }
    if (method === "POST" && url.pathname === "/v2/pods") {
      if (launchLog) fs.appendFileSync(launchLog, "POST /v2/pods\n");
      return jsonResponse(
        {
          id: "pod-cli-1",
          status: "RUNNING",
          dataCenterId: "US-TX-3",
          image: "runpod/pytorch:1.0.2-cu1281-torch280-ubuntu2404",
          gpu: { id: "NVIDIA H100 80GB HBM3", count: 1 },
          cost: 1.99,
          ssh: {
            direct: {
              host: "203.0.113.20",
              port: 40022,
              username: "root",
              command: "ssh -p 40022 root@203.0.113.20",
            },
            proxy: null,
          },
          createdAt: "2026-12-11T00:00:00Z",
        },
        201,
      );
    }
    if (method === "GET" && url.pathname === "/v2/pods") {
      return jsonResponse({
        pods: [
          {
            id: "pod-cli-1",
            status: "RUNNING",
            dataCenterId: "US-TX-3",
            gpu: { id: "NVIDIA H100 80GB HBM3", count: 1 },
            cost: 1.99,
            ssh: { direct: null, proxy: null },
          },
        ],
        pagination: { hasNextPage: false, nextCursor: null },
      });
    }
    if (method === "GET" && url.pathname === "/v2/pods/pod-cli-1") {
      return jsonResponse({
        id: "pod-cli-1",
        status: "RUNNING",
        dataCenterId: "US-TX-3",
        gpu: { id: "NVIDIA H100 80GB HBM3", count: 1 },
        cost: 1.99,
        ssh: {
          direct: {
            host: "203.0.113.20",
            port: 40022,
            username: "root",
            command: "ssh -p 40022 root@203.0.113.20",
          },
          proxy: null,
        },
      });
    }
    if (method === "DELETE" && url.pathname === "/v2/pods/pod-cli-1") {
      return new Response(null, { status: 204 });
    }
  }

  return jsonResponse({ error: { message: `Unhandled mock request ${method} ${url}` } }, 404);
};
