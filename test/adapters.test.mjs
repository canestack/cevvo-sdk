import assert from "node:assert/strict";
import test from "node:test";
import { createModalAdapter, daytonaAdapter, e2bAdapter, redactSecrets } from "../dist/index.js";
import {
  concatBytes,
  decodeSingleConnectFrame,
  encodeConnectFrame,
  jsonResponse,
  makeSentinel,
} from "./helpers.mjs";

test("e2bAdapter supports create, exec, files read/write, list, get, stop via mocked HTTP", async () => {
  const apiKey = makeSentinel("e2b");
  const envdToken = makeSentinel("envd");
  const seen = [];
  const storedFiles = new Map();

  const mockFetch = async (input, init = {}) => {
    const url = new URL(String(input));
    const method = (init.method ?? "GET").toUpperCase();
    const headers = new Headers(init.headers);
    seen.push({ method, url: url.toString(), headers });

    if (url.origin === "https://api.e2b.app") {
      assert.equal(headers.get("x-api-key"), apiKey);
      if (method === "POST" && url.pathname === "/v2/sandboxes") {
        const body = JSON.parse(String(init.body));
        assert.deepEqual(body, {
          templateID: "python",
          cpuCount: 2,
          memoryMB: 4096,
          timeout: 1800,
        });
        return jsonResponse(
          {
            sandboxID: "sbx-123",
            templateID: "python",
            domain: "e2b.app",
            envdAccessToken: envdToken,
            cpuCount: 2,
            memoryMB: 4096,
          },
          201,
        );
      }
      if (method === "GET" && url.pathname === "/v2/sandboxes") {
        return jsonResponse([
          {
            sandboxID: "sbx-123",
            templateID: "python",
            state: "running",
            cpuCount: 2,
            memoryMB: 4096,
            startedAt: "2026-12-11T00:00:00Z",
          },
        ]);
      }
      if (method === "GET" && url.pathname === "/sandboxes/sbx-123") {
        return jsonResponse({
          sandboxID: "sbx-123",
          templateID: "python",
          domain: "e2b.app",
          envdAccessToken: envdToken,
          state: "running",
          cpuCount: 2,
          memoryMB: 4096,
        });
      }
      if (method === "DELETE" && url.pathname === "/sandboxes/sbx-123") {
        return new Response(null, { status: 204 });
      }
    }

    if (url.origin === "https://sandbox.e2b.app") {
      assert.equal(headers.get("e2b-sandbox-id"), "sbx-123");
      assert.equal(headers.get("e2b-sandbox-port"), "49983");
      assert.equal(headers.get("x-access-token"), envdToken);

      if (method === "POST" && url.pathname === "/process.Process/Start") {
        assert.equal(headers.get("content-type"), "application/connect+json");
        assert.equal(headers.get("connect-protocol-version"), "1");
        const reqFrame = decodeSingleConnectFrame(init.body);
        assert.equal(reqFrame.flags, 0);
        assert.equal(reqFrame.json.process.cmd, "/bin/bash");
        assert.deepEqual(reqFrame.json.process.args, ["-l", "-c", "python -c 'print(4)'"]);

        const responseBytes = concatBytes([
          encodeConnectFrame({ event: { data: { stdout: Buffer.from("4\n").toString("base64") } } }),
          encodeConnectFrame({ event: { data: { stderr: Buffer.from("warn\n").toString("base64") } } }),
          encodeConnectFrame({ event: { end: { exitCode: 0, exited: true } } }),
          encodeConnectFrame({}, 2),
        ]);
        return new Response(responseBytes, {
          status: 200,
          headers: { "content-type": "application/connect+json" },
        });
      }
      if (method === "POST" && url.pathname === "/files") {
        const filePath = url.searchParams.get("path");
        const content = new TextDecoder().decode(init.body);
        storedFiles.set(filePath, content);
        return jsonResponse([{ name: "a.txt", path: filePath, type: "file" }]);
      }
      if (method === "GET" && url.pathname === "/files") {
        const filePath = url.searchParams.get("path");
        return new Response(storedFiles.get(filePath) ?? "", { status: 200 });
      }
    }

    throw new Error(`Unexpected request: ${method} ${url}`);
  };

  const ctx = {
    credentials: { E2B_API_KEY: apiKey },
    fetch: mockFetch,
    redact: (text) => redactSecrets(text, [apiKey]),
  };

  const handle = await e2bAdapter.create(
    { vcpu: 2, memoryGiB: 4, timeoutMinutes: 30, image: "python" },
    ctx,
  );
  assert.equal(handle.providerId, "sbx-123");

  const execRes = await handle.exec("python -c 'print(4)'");
  assert.equal(execRes.stdout, "4\n");
  assert.equal(execRes.stderr, "warn\n");
  assert.equal(execRes.exitCode, 0);
  assert.equal(typeof execRes.durationMs, "number");

  await handle.files.write("/tmp/a.txt", "hello e2b");
  assert.equal(await handle.files.read("/tmp/a.txt"), "hello e2b");

  const listed = await e2bAdapter.list(ctx);
  assert.equal(listed.length, 1);
  assert.equal(listed[0].providerId, "sbx-123");

  const fetched = await e2bAdapter.get("sbx-123", ctx);
  assert.equal(await fetched.files.read("/tmp/a.txt"), "hello e2b");

  await handle.stop();
  assert.ok(seen.some((req) => req.method === "DELETE" && req.url.endsWith("/sandboxes/sbx-123")));
});

test("e2bAdapter redacts both E2B_API_KEY and envdAccessToken on HTTP failures", async () => {
  const apiKey = makeSentinel("e2b-key");
  const envdToken = makeSentinel("e2b-envd");
  const ctx = {
    credentials: { E2B_API_KEY: apiKey },
    fetch: async (input) => {
      const url = new URL(String(input));
      if (url.pathname === "/v2/sandboxes") {
        return jsonResponse({ sandboxID: "sbx-1", envdAccessToken: envdToken }, 201);
      }
      return new Response(`failed for ${apiKey} and ${envdToken}`, { status: 403 });
    },
    redact: (text) => redactSecrets(text, [apiKey]),
  };

  const handle = await e2bAdapter.create({ vcpu: 1, memoryGiB: 1 }, ctx);
  await assert.rejects(
    () => handle.files.read("/etc/hosts"),
    (err) => {
      assert.equal(err.message.includes(apiKey), false);
      assert.equal(err.message.includes(envdToken), false);
      return true;
    },
  );
});

test("daytonaAdapter supports create, proxy URL lookup, exec, files read/write, list, get, stop via mocked HTTP", async () => {
  const apiKey = makeSentinel("daytona");
  const storedFiles = new Map();
  let deleted = false;
  let proxyLookups = 0;

  const mockFetch = async (input, init = {}) => {
    const url = new URL(String(input));
    const method = (init.method ?? "GET").toUpperCase();
    const headers = new Headers(init.headers);
    assert.equal(headers.get("authorization"), `Bearer ${apiKey}`);

    if (url.origin === "https://custom.daytona.example") {
      if (method === "POST" && url.pathname === "/api/sandbox") {
        const body = JSON.parse(String(init.body));
        assert.deepEqual(body, {
          cpu: 2,
          memory: 4,
          ttlMinutes: 30,
          buildInfo: { dockerfileContent: "FROM python:3.12-slim\n" },
        });
        return jsonResponse({ id: "day-1", state: "started", cpu: 2, memory: 4 });
      }
      if (method === "GET" && url.pathname === "/api/sandbox/day-1/toolbox-proxy-url") {
        proxyLookups++;
        return jsonResponse({ url: "https://proxy.daytona.example/toolbox" });
      }
      if (method === "GET" && url.pathname === "/api/sandbox") {
        return jsonResponse({
          items: [{ id: "day-1", state: "started", cpu: 2, memory: 4 }],
          nextCursor: null,
        });
      }
      if (method === "GET" && url.pathname === "/api/sandbox/day-1") {
        return jsonResponse({
          id: "day-1",
          state: "started",
          cpu: 2,
          memory: 4,
          toolboxProxyUrl: "https://proxy.daytona.example/toolbox",
        });
      }
      if (method === "DELETE" && url.pathname === "/api/sandbox/day-1") {
        deleted = true;
        return new Response(null, { status: 204 });
      }
    }

    if (url.origin === "https://proxy.daytona.example") {
      if (method === "POST" && url.pathname === "/toolbox/day-1/process/execute") {
        const body = JSON.parse(String(init.body));
        assert.equal(body.command, "echo ok");
        return jsonResponse({ exitCode: 0, result: "ok\n" });
      }
      if (method === "POST" && url.pathname === "/toolbox/day-1/files/upload-v2") {
        assert.ok(init.body instanceof FormData);
        const file = init.body.get("file");
        assert.ok(file instanceof Blob);
        storedFiles.set(url.searchParams.get("path"), await file.text());
        return new Response(null, { status: 200 });
      }
      if (method === "GET" && url.pathname === "/toolbox/day-1/files/download") {
        return new Response(storedFiles.get(url.searchParams.get("path")) ?? "", { status: 200 });
      }
    }

    throw new Error(`Unexpected request: ${method} ${url}`);
  };

  const ctx = {
    credentials: {
      DAYTONA_API_KEY: apiKey,
      DAYTONA_API_URL: "https://custom.daytona.example/api",
    },
    fetch: mockFetch,
    redact: (text) => redactSecrets(text, [apiKey]),
  };

  const handle = await daytonaAdapter.create(
    { vcpu: 2, memoryGiB: 4, timeoutMinutes: 30, image: "python:3.12-slim" },
    ctx,
  );
  assert.equal(handle.providerId, "day-1");

  const execRes = await handle.exec("echo ok");
  assert.equal(execRes.stdout, "ok\n");
  assert.equal(execRes.stderr, "");
  assert.equal(execRes.exitCode, 0);

  await handle.files.write("/tmp/note.txt", "hello daytona");
  assert.equal(await handle.files.read("/tmp/note.txt"), "hello daytona");
  assert.equal(proxyLookups, 1);

  const listed = await daytonaAdapter.list(ctx);
  assert.equal(listed.length, 1);
  assert.equal(listed[0].providerId, "day-1");

  const fetched = await daytonaAdapter.get("day-1", ctx);
  assert.equal(await fetched.files.read("/tmp/note.txt"), "hello daytona");

  await handle.stop();
  assert.equal(deleted, true);
});

test("daytonaAdapter rejects images containing newlines", async () => {
  const apiKey = makeSentinel("daytona");
  await assert.rejects(
    () =>
      daytonaAdapter.create(
        { vcpu: 1, memoryGiB: 1, image: "python:3.12\nRUN evil" },
        {
          credentials: { DAYTONA_API_KEY: apiKey },
          fetch: async () => {
            throw new Error("should not call fetch");
          },
          redact: (t) => t,
        },
      ),
    /newline/i,
  );
});

test("modalAdapter wraps modal 0.12.0 SDK client contract and converts vCPU to physical cores", async () => {
  const tokenId = makeSentinel("modal-id");
  const tokenSecret = makeSentinel("modal-secret");
  const calls = [];
  const files = new Map();
  let closed = 0;

  const makeMockSandbox = (sandboxId) => ({
    sandboxId,
    filesystem: {
      async writeText(data, remotePath) {
        calls.push({ op: "writeText", data, remotePath });
        files.set(remotePath, data);
      },
      async readText(remotePath) {
        return files.get(remotePath) ?? "";
      },
    },
    async exec(command, params) {
      calls.push({ op: "exec", command, params });
      return {
        stdout: { async readText() { return "4\n"; } },
        stderr: { async readText() { return ""; } },
        async wait() { return 0; },
      };
    },
    async terminate() {
      calls.push({ op: "terminate", sandboxId });
    },
  });

  const adapter = createModalAdapter({
    loadModal: async () => ({
      ModalClient: class {
        constructor(params) {
          assert.deepEqual(params, { tokenId, tokenSecret });
          this.apps = {
            async fromName(name, opts) {
              calls.push({ op: "fromName", name, opts });
              return { name };
            },
          };
          this.images = {
            fromRegistry(tag) {
              calls.push({ op: "fromRegistry", tag });
              return { tag };
            },
          };
          this.sandboxes = {
            async create(_app, _image, params) {
              calls.push({ op: "create", params });
              return makeMockSandbox("sb-modal-1");
            },
            async fromId(id) {
              return makeMockSandbox(id);
            },
            async *list() {
              yield makeMockSandbox("sb-modal-1");
            },
          };
        }
        close() {
          closed++;
        }
      },
    }),
  });

  const ctx = {
    credentials: { MODAL_TOKEN_ID: tokenId, MODAL_TOKEN_SECRET: tokenSecret },
    fetch: globalThis.fetch,
    redact: (text) => redactSecrets(text, [tokenId, tokenSecret]),
  };

  const handle = await adapter.create(
    { vcpu: 2, memoryGiB: 4, timeoutMinutes: 15, image: "python:3.12-slim" },
    ctx,
  );
  assert.equal(handle.providerId, "sb-modal-1");
  const createCall = calls.find((c) => c.op === "create");
  assert.deepEqual(createCall.params, { cpu: 1, memoryMiB: 4096, timeoutMs: 900_000 });

  const execRes = await handle.exec("python -c 'print(4)'", { cwd: "/work", timeoutSeconds: 10 });
  assert.equal(execRes.stdout, "4\n");
  assert.equal(execRes.exitCode, 0);
  const execCall = calls.find((c) => c.op === "exec");
  assert.deepEqual(execCall.command, ["/bin/sh", "-lc", "python -c 'print(4)'"]);
  assert.deepEqual(execCall.params, { workdir: "/work", timeoutMs: 10_000 });

  await handle.files.write("/tmp/m.txt", "hello modal");
  const writeCall = calls.find((c) => c.op === "writeText");
  assert.equal(writeCall.data, "hello modal");
  assert.equal(writeCall.remotePath, "/tmp/m.txt");
  assert.equal(await handle.files.read("/tmp/m.txt"), "hello modal");

  const listed = await adapter.list(ctx);
  assert.equal(listed.length, 1);
  assert.equal(listed[0].providerId, "sb-modal-1");

  const fetched = await adapter.get("sb-modal-1", ctx);
  assert.equal(fetched.providerId, "sb-modal-1");

  await handle.stop();
  await fetched.stop();
  assert.equal(closed, 3);
});

test("modalAdapter explains how to install optional peer package when missing", async () => {
  const adapter = createModalAdapter({
    loadModal: async () => {
      const err = new Error("Cannot find package 'modal'");
      err.code = "ERR_MODULE_NOT_FOUND";
      throw err;
    },
  });

  await assert.rejects(
    () =>
      adapter.create(
        { vcpu: 2, memoryGiB: 4 },
        {
          credentials: {
            MODAL_TOKEN_ID: makeSentinel("id"),
            MODAL_TOKEN_SECRET: makeSentinel("sec"),
          },
          fetch: globalThis.fetch,
          redact: (t) => t,
        },
      ),
    /npm install modal/,
  );
});
