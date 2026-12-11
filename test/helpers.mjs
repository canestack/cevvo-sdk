import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

/** Generate a synthetic per-run sentinel value so no credential-like literal lives in source files. */
export function makeSentinel(label) {
  return `dummy-${label}-${crypto.randomBytes(8).toString("hex")}`;
}

export function makeTempDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "cevvo-sdk-test-"));
  t.after(() => {
    fs.rmSync(dir, { recursive: true, force: true });
  });
  return dir;
}

export function encodeConnectFrame(payload, flags = 0) {
  const body = new TextEncoder().encode(JSON.stringify(payload));
  const buf = new Uint8Array(5 + body.byteLength);
  buf[0] = flags;
  new DataView(buf.buffer).setUint32(1, body.byteLength, false);
  buf.set(body, 5);
  return buf;
}

export function concatBytes(chunks) {
  const total = chunks.reduce((sum, c) => sum + c.byteLength, 0);
  const out = new Uint8Array(total);
  let offset = 0;
  for (const chunk of chunks) {
    out.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return out;
}

export function decodeSingleConnectFrame(body) {
  const bytes = body instanceof Uint8Array ? body : new Uint8Array(body);
  const view = new DataView(bytes.buffer, bytes.byteOffset, bytes.byteLength);
  const flags = bytes[0];
  const length = view.getUint32(1, false);
  const json = JSON.parse(new TextDecoder().decode(bytes.subarray(5, 5 + length)));
  return { flags, json };
}

export function jsonResponse(body, status = 200, headers = {}) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "content-type": "application/json", ...headers },
  });
}

export function samplePricesResponse() {
  return {
    checked: "2026-12-10",
    priced_on: "one sandbox, 2 vCPU and 4 GiB, running for one hour",
    count: 4,
    sandboxes: [
      {
        slug: "e2b",
        name: "E2B",
        category: "agent-sandbox",
        url: "https://e2b.dev",
        pricing_url: "https://e2b.dev/pricing",
        tagline: "Hosted Linux sandboxes.",
        status: "ga",
        open_source: "Apache-2.0",
        self_host: false,
        gpu: null,
        pricing_model: "usage+subscription",
        ref_2cpu_4gib_hour_usd: 0.1656,
        cpu_usd_per_vcpu_hour: 0.0504,
        ram_usd_per_gib_hour: 0.0162,
        session_usd_per_hour: null,
        per_call_usd: null,
        storage_usd_per_gib_month: 0,
        billing_increment: "per second",
        free_tier: "Hobby credit",
        free_credit_usd: 100,
        plans: [],
        isolation: "full-vm",
        cold_start: null,
        max_session: "1 hour",
        persistence: "Pause/resume saves filesystem and memory",
        sdks: ["JavaScript/TypeScript", "Python"],
        ref_working: null,
        sources: [],
      },
      {
        slug: "daytona",
        name: "Daytona",
        category: "agent-sandbox",
        url: "https://www.daytona.io",
        pricing_url: "https://www.daytona.io/pricing",
        tagline: "Per-second sandbox compute.",
        status: "ga",
        open_source: null,
        self_host: false,
        gpu: "Nvidia RTX 4090 $0.57/h (preemptible)",
        pricing_model: "usage",
        ref_2cpu_4gib_hour_usd: 0.15,
        cpu_usd_per_vcpu_hour: 0.045,
        ram_usd_per_gib_hour: 0.015,
        session_usd_per_hour: null,
        per_call_usd: null,
        storage_usd_per_gib_month: 0.0788,
        billing_increment: "per second",
        free_tier: "$200 free compute",
        free_credit_usd: 200,
        plans: [],
        isolation: "full-vm",
        cold_start: "under 90 ms",
        max_session: null,
        persistence: "Stop and archive to object storage",
        sdks: ["TypeScript", "Python"],
        ref_working: null,
        sources: [],
      },
      {
        slug: "modal-sandboxes",
        name: "Modal Sandboxes",
        category: "agent-sandbox",
        url: "https://modal.com",
        pricing_url: "https://modal.com/pricing",
        tagline: "Serverless sandboxes.",
        status: "ga",
        open_source: null,
        self_host: false,
        gpu: "Nvidia T4 $0.54/h",
        pricing_model: "usage+subscription",
        ref_2cpu_4gib_hour_usd: 0.238,
        cpu_usd_per_vcpu_hour: 0.071,
        ram_usd_per_gib_hour: 0.024,
        session_usd_per_hour: null,
        per_call_usd: null,
        storage_usd_per_gib_month: 0.09,
        billing_increment: "per second",
        free_tier: "Starter plan",
        free_credit_usd: 30,
        plans: [],
        isolation: null,
        cold_start: null,
        max_session: "24 hours",
        persistence: "Volumes $0.09/GiB-month",
        sdks: [],
        ref_working: null,
        sources: [],
      },
      {
        slug: "cloud-browser",
        name: "Cloud Browser",
        category: "browser",
        url: "https://example.com",
        pricing_url: "https://example.com/pricing",
        tagline: "Browser sessions.",
        status: "ga",
        open_source: null,
        self_host: false,
        gpu: null,
        pricing_model: "per-session",
        ref_2cpu_4gib_hour_usd: 0.12,
        cpu_usd_per_vcpu_hour: null,
        ram_usd_per_gib_hour: null,
        session_usd_per_hour: 0.12,
        per_call_usd: null,
        storage_usd_per_gib_month: null,
        billing_increment: "per minute",
        free_tier: null,
        free_credit_usd: null,
        plans: [],
        isolation: null,
        cold_start: null,
        max_session: null,
        persistence: null,
        sdks: [],
        ref_working: null,
        sources: [],
      },
    ],
  };
}

export function sampleGpusResponse() {
  return {
    checked: "2026-12-10",
    unit: "USD per GPU-hour",
    count: 2,
    chips: [
      {
        slug: "rtx-4090",
        name: "RTX 4090",
        maker: "NVIDIA",
        memory: "24 GB GDDR6X",
        unit: "GPU",
        clouds: 3,
        on_demand_low_usd: 0.07,
        on_demand_low_cloud: "Vast.ai",
        on_demand_high_usd: 0.89,
        on_demand_high_cloud: "RunPod",
        spot_low_usd: 0.16,
        spot_low_cloud: "Salad",
        url: "https://cevvo.ai/gpus/rtx-4090/",
      },
      {
        slug: "h100-sxm",
        name: "H100 SXM",
        maker: "NVIDIA",
        memory: "80 GB HBM3",
        unit: "GPU",
        clouds: 5,
        on_demand_low_usd: 1.99,
        on_demand_low_cloud: "RunPod",
        on_demand_high_usd: 3.49,
        on_demand_high_cloud: "Lambda",
        spot_low_usd: 1.49,
        spot_low_cloud: "Vast.ai",
        url: "https://cevvo.ai/gpus/h100-sxm/",
      },
    ],
  };
}

export function sampleModelsResponse() {
  return {
    fetched: "10 Dec 2026",
    unit: "USD per million tokens",
    count: 2,
    models: [
      {
        slug: "deepseek-v4-1-flash-1017",
        id: "deepseek/deepseek-v4.1-flash-1017",
        name: "DeepSeek V4.1 Flash 1017",
        maker: "DeepSeek",
        context: 1048576,
        open_weights: 1,
        hosts: 60,
        input_low_usd: 0.02,
        output_at_low_usd: 0.2,
        low_host: "ExampleHost",
        input_high_usd: 0.6,
        high_host: "OtherHost",
        url: "https://cevvo.ai/models/deepseek-v4-1-flash-1017/",
      },
      {
        slug: "glm-5-3",
        id: "z-ai/glm-5.3",
        name: "GLM 5.3",
        maker: "Z.ai",
        context: 1048576,
        open_weights: 1,
        hosts: 50,
        input_low_usd: 0.0697,
        output_at_low_usd: 1.4,
        low_host: "ExampleHost",
        input_high_usd: 2.1,
        high_host: "OtherHost",
        url: "https://cevvo.ai/models/glm-5-3/",
      },
    ],
  };
}
