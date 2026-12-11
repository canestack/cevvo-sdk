from __future__ import annotations

import base64
import json
from types import SimpleNamespace
from typing import Any

import httpx
import pytest
import respx

from cevvo import (
    AdapterContext,
    AdapterCreateRequest,
    create_modal_adapter,
    daytona_adapter,
    e2b_adapter,
    redact_secrets,
)
from helpers import decode_single_connect_frame, encode_connect_frame, make_sentinel


@respx.mock
def test_e2b_adapter_round_trip() -> None:
    api_key = make_sentinel("e2b")
    envd_token = make_sentinel("envd")
    stored_files: dict[str, str] = {}

    def _create(request: httpx.Request) -> httpx.Response:
        assert request.headers["x-api-key"] == api_key
        assert json.loads(request.content) == {
            "templateID": "python",
            "cpuCount": 2,
            "memoryMB": 4096,
            "timeout": 1800,
        }
        return httpx.Response(
            201,
            json={
                "sandboxID": "sbx-123",
                "templateID": "python",
                "domain": "e2b.app",
                "envdAccessToken": envd_token,
                "cpuCount": 2,
                "memoryMB": 4096,
            },
        )

    def _exec(request: httpx.Request) -> httpx.Response:
        assert request.headers["e2b-sandbox-id"] == "sbx-123"
        assert request.headers["e2b-sandbox-port"] == "49983"
        assert request.headers["x-access-token"] == envd_token
        assert request.headers["content-type"] == "application/connect+json"
        flags, payload = decode_single_connect_frame(request.content)
        assert flags == 0
        assert payload["process"]["cmd"] == "/bin/bash"
        assert payload["process"]["args"] == ["-l", "-c", "python -c 'print(4)'"]
        body = b"".join(
            [
                encode_connect_frame({"event": {"data": {"stdout": base64.b64encode(b"4\n").decode()}}}),
                encode_connect_frame({"event": {"data": {"stderr": base64.b64encode(b"warn\n").decode()}}}),
                encode_connect_frame({"event": {"end": {"exitCode": 0, "exited": True}}}),
                encode_connect_frame({}, flags=2),
            ]
        )
        return httpx.Response(200, content=body, headers={"content-type": "application/connect+json"})

    def _write(request: httpx.Request) -> httpx.Response:
        stored_files[request.url.params["path"]] = request.content.decode("utf-8")
        return httpx.Response(200, json=[{"name": "a.txt", "type": "file"}])

    def _read(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, text=stored_files.get(request.url.params["path"], ""))

    respx.post("https://api.e2b.app/v2/sandboxes").mock(side_effect=_create)
    respx.get("https://api.e2b.app/v2/sandboxes").mock(
        return_value=httpx.Response(
            200,
            json=[
                {
                    "sandboxID": "sbx-123",
                    "templateID": "python",
                    "state": "running",
                    "cpuCount": 2,
                    "memoryMB": 4096,
                    "startedAt": "2026-12-11T00:00:00Z",
                }
            ],
        )
    )
    respx.get("https://api.e2b.app/sandboxes/sbx-123").mock(
        return_value=httpx.Response(
            200,
            json={
                "sandboxID": "sbx-123",
                "templateID": "python",
                "domain": "e2b.app",
                "envdAccessToken": envd_token,
                "state": "running",
                "cpuCount": 2,
                "memoryMB": 4096,
            },
        )
    )
    delete_route = respx.delete("https://api.e2b.app/sandboxes/sbx-123").mock(
        return_value=httpx.Response(204)
    )
    respx.post("https://sandbox.e2b.app/process.Process/Start").mock(side_effect=_exec)
    respx.post("https://sandbox.e2b.app/files").mock(side_effect=_write)
    respx.get("https://sandbox.e2b.app/files").mock(side_effect=_read)

    with httpx.Client() as client:
        ctx = AdapterContext({"E2B_API_KEY": api_key}, client, lambda t: redact_secrets(t, [api_key]))
        handle = e2b_adapter.create(
            AdapterCreateRequest(vcpu=2, memory_gib=4, timeout_minutes=30, image="python"), ctx
        )
        assert handle.provider_id == "sbx-123"
        result = handle.exec("python -c 'print(4)'")
        assert result.stdout == "4\n"
        assert result.stderr == "warn\n"
        assert result.exit_code == 0

        handle.files.write("/tmp/a.txt", "hello e2b")
        assert handle.files.read("/tmp/a.txt") == "hello e2b"
        assert [s.provider_id for s in e2b_adapter.list(ctx)] == ["sbx-123"]
        assert e2b_adapter.get("sbx-123", ctx).files.read("/tmp/a.txt") == "hello e2b"
        handle.stop()
        assert delete_route.called


@respx.mock
def test_e2b_adapter_redacts_api_key_and_envd_token() -> None:
    api_key = make_sentinel("e2b-key")
    envd_token = make_sentinel("e2b-envd")
    respx.post("https://api.e2b.app/v2/sandboxes").mock(
        return_value=httpx.Response(201, json={"sandboxID": "sbx-1", "envdAccessToken": envd_token})
    )
    respx.get("https://sandbox.e2b.app/files").mock(
        return_value=httpx.Response(403, text=f"failed for {api_key} and {envd_token}")
    )

    with httpx.Client() as client:
        ctx = AdapterContext({"E2B_API_KEY": api_key}, client, lambda t: redact_secrets(t, [api_key]))
        handle = e2b_adapter.create(AdapterCreateRequest(vcpu=1, memory_gib=1), ctx)
        with pytest.raises(RuntimeError) as exc_info:
            handle.files.read("/etc/hosts")
        assert api_key not in str(exc_info.value)
        assert envd_token not in str(exc_info.value)


@respx.mock
def test_daytona_adapter_round_trip() -> None:
    api_key = make_sentinel("daytona")
    stored: dict[str, str] = {}

    def _create(request: httpx.Request) -> httpx.Response:
        assert request.headers["authorization"] == f"Bearer {api_key}"
        assert json.loads(request.content) == {
            "cpu": 2,
            "memory": 4,
            "ttlMinutes": 30,
            "buildInfo": {"dockerfileContent": "FROM python:3.12-slim\n"},
        }
        return httpx.Response(200, json={"id": "day-1", "state": "started", "cpu": 2, "memory": 4})

    def _upload(request: httpx.Request) -> httpx.Response:
        body_text = request.content.decode("utf-8", errors="replace")
        assert 'name="file"' in body_text
        assert "hello daytona" in body_text
        stored[request.url.params["path"]] = "hello daytona"
        return httpx.Response(200)

    def _download(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, text=stored.get(request.url.params["path"], ""))

    respx.post("https://custom.daytona.example/api/sandbox").mock(side_effect=_create)
    proxy_route = respx.get("https://custom.daytona.example/api/sandbox/day-1/toolbox-proxy-url").mock(
        return_value=httpx.Response(200, json={"url": "https://proxy.daytona.example/toolbox"})
    )
    respx.get("https://custom.daytona.example/api/sandbox").mock(
        return_value=httpx.Response(
            200, json={"items": [{"id": "day-1", "state": "started", "cpu": 2, "memory": 4}], "nextCursor": None}
        )
    )
    respx.get("https://custom.daytona.example/api/sandbox/day-1").mock(
        return_value=httpx.Response(
            200,
            json={
                "id": "day-1",
                "state": "started",
                "cpu": 2,
                "memory": 4,
                "toolboxProxyUrl": "https://proxy.daytona.example/toolbox",
            },
        )
    )
    delete_route = respx.delete("https://custom.daytona.example/api/sandbox/day-1").mock(
        return_value=httpx.Response(204)
    )
    respx.post("https://proxy.daytona.example/toolbox/day-1/process/execute").mock(
        return_value=httpx.Response(200, json={"exitCode": 0, "result": "ok\n"})
    )
    respx.post("https://proxy.daytona.example/toolbox/day-1/files/upload-v2").mock(side_effect=_upload)
    respx.get("https://proxy.daytona.example/toolbox/day-1/files/download").mock(side_effect=_download)

    with httpx.Client() as client:
        ctx = AdapterContext(
            {"DAYTONA_API_KEY": api_key, "DAYTONA_API_URL": "https://custom.daytona.example/api"},
            client,
            lambda t: redact_secrets(t, [api_key]),
        )
        handle = daytona_adapter.create(
            AdapterCreateRequest(vcpu=2, memory_gib=4, timeout_minutes=30, image="python:3.12-slim"),
            ctx,
        )
        assert handle.provider_id == "day-1"
        exec_res = handle.exec("echo ok")
        assert exec_res.stdout == "ok\n"
        assert exec_res.exit_code == 0
        handle.files.write("/tmp/note.txt", "hello daytona")
        assert handle.files.read("/tmp/note.txt") == "hello daytona"
        assert proxy_route.call_count == 1
        assert [s.provider_id for s in daytona_adapter.list(ctx)] == ["day-1"]
        assert daytona_adapter.get("day-1", ctx).files.read("/tmp/note.txt") == "hello daytona"
        handle.stop()
        assert delete_route.called


def test_daytona_adapter_rejects_newline_in_image() -> None:
    with httpx.Client() as client:
        ctx = AdapterContext({"DAYTONA_API_KEY": make_sentinel("daytona")}, client, lambda t: t)
        with pytest.raises(ValueError, match="newline"):
            daytona_adapter.create(
                AdapterCreateRequest(vcpu=1, memory_gib=1, image="python:3.12\nRUN evil"), ctx
            )


def test_modal_adapter_wraps_python_sdk_and_converts_vcpu_to_cores() -> None:
    token_id = make_sentinel("modal-id")
    token_secret = make_sentinel("modal-secret")
    calls: list[tuple[str, Any]] = []
    files: dict[str, str] = {}
    closed = 0

    class _FakeClient:
        def close(self) -> None:
            nonlocal closed
            closed += 1

    def _make_sb(object_id: str) -> Any:
        def _write_text(data: str, remote_path: str) -> None:
            calls.append(("write_text", (data, remote_path)))
            files[remote_path] = data

        def _read_text(remote_path: str) -> str:
            return files.get(remote_path, "")

        def _exec(*args: str, **kwargs: Any) -> Any:
            calls.append(("exec", (args, kwargs)))
            return SimpleNamespace(
                stdout=SimpleNamespace(read=lambda: "4\n"),
                stderr=SimpleNamespace(read=lambda: ""),
                wait=lambda: 0,
            )

        def _terminate() -> None:
            calls.append(("terminate", object_id))

        return SimpleNamespace(
            object_id=object_id,
            filesystem=SimpleNamespace(write_text=_write_text, read_text=_read_text),
            exec=_exec,
            terminate=_terminate,
        )

    def _from_credentials(tid: str, tsec: str) -> _FakeClient:
        assert (tid, tsec) == (token_id, token_secret)
        return _FakeClient()

    fake_modal = SimpleNamespace(
        Client=SimpleNamespace(from_credentials=_from_credentials),
        App=SimpleNamespace(lookup=lambda name, **kw: {"name": name}),
        Image=SimpleNamespace(from_registry=lambda tag: {"tag": tag}),
        Sandbox=SimpleNamespace(
            create=lambda **kw: (calls.append(("create", kw)), _make_sb("sb-modal-1"))[1],
            from_id=lambda sid, **kw: _make_sb(sid),
            list=lambda **kw: [_make_sb("sb-modal-1")],
        ),
    )

    adapter = create_modal_adapter(load_modal=lambda: fake_modal)
    with httpx.Client() as client:
        ctx = AdapterContext(
            {"MODAL_TOKEN_ID": token_id, "MODAL_TOKEN_SECRET": token_secret},
            client,
            lambda t: redact_secrets(t, [token_id, token_secret]),
        )
        handle = adapter.create(
            AdapterCreateRequest(vcpu=2, memory_gib=4, timeout_minutes=15, image="python:3.12-slim"),
            ctx,
        )
        assert handle.provider_id == "sb-modal-1"
        create_kw = dict(calls)["create"]
        assert create_kw["cpu"] == 1
        assert create_kw["memory"] == 4096
        assert create_kw["timeout"] == 900

        exec_res = handle.exec("python -c 'print(4)'", cwd="/work", timeout_seconds=10)
        assert exec_res.stdout == "4\n"
        assert exec_res.exit_code == 0
        assert dict(calls)["exec"] == (("/bin/sh", "-lc", "python -c 'print(4)'"), {"workdir": "/work", "timeout": 10})

        handle.files.write("/tmp/m.txt", "hello modal")
        assert dict(calls)["write_text"] == ("hello modal", "/tmp/m.txt")
        assert handle.files.read("/tmp/m.txt") == "hello modal"
        assert [s.provider_id for s in adapter.list(ctx)] == ["sb-modal-1"]
        fetched = adapter.get("sb-modal-1", ctx)
        handle.stop()
        fetched.stop()
        assert closed == 3


def test_modal_adapter_missing_package_message() -> None:
    def _missing() -> Any:
        raise ModuleNotFoundError("No module named 'modal'", name="modal")

    adapter = create_modal_adapter(load_modal=_missing)
    with httpx.Client() as client:
        ctx = AdapterContext(
            {"MODAL_TOKEN_ID": make_sentinel("id"), "MODAL_TOKEN_SECRET": make_sentinel("sec")},
            client,
            lambda t: t,
        )
        with pytest.raises(RuntimeError, match=r"cevvo\[modal\]"):
            adapter.create(AdapterCreateRequest(vcpu=2, memory_gib=4), ctx)
