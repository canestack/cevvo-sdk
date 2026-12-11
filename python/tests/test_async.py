from __future__ import annotations

import base64
from collections.abc import AsyncIterator
from pathlib import Path
from types import SimpleNamespace
from typing import Any

import httpx
import respx

from cevvo import AsyncCevvo, AsyncAdapterContext, AdapterCreateRequest, create_async_modal_adapter
from helpers import encode_connect_frame, make_sentinel, sample_prices_response


@respx.mock
async def test_async_cevvo_prices_sandbox_and_gpu_lifecycle(tmp_path: Path) -> None:
    e2b_key = make_sentinel("async-e2b")
    runpod_key = make_sentinel("async-runpod")

    respx.get("https://api.cevvo.ai/v1/prices").mock(
        return_value=httpx.Response(200, json=sample_prices_response())
    )
    respx.post("https://api.e2b.app/v2/sandboxes").mock(
        return_value=httpx.Response(201, json={"sandboxID": "sbx-async-1", "cpuCount": 2, "memoryMB": 4096})
    )
    respx.post("https://sandbox.e2b.app/process.Process/Start").mock(
        return_value=httpx.Response(
            200,
            content=encode_connect_frame({"event": {"data": {"stdout": base64.b64encode(b"ok\n").decode()}}})
            + encode_connect_frame({"event": {"end": {"exitCode": 0}}}),
        )
    )
    respx.post("https://sandbox.e2b.app/files").mock(return_value=httpx.Response(200, json=[]))
    respx.get("https://sandbox.e2b.app/files").mock(return_value=httpx.Response(200, text="async-data"))
    sb_delete = respx.delete("https://api.e2b.app/sandboxes/sbx-async-1").mock(
        return_value=httpx.Response(204)
    )

    respx.get("https://api.runpod.io/v2/catalog/gpus").mock(
        return_value=httpx.Response(
            200,
            json={
                "gpus": [
                    {
                        "id": "NVIDIA H100 80GB HBM3",
                        "name": "H100 SXM",
                        "secure": True,
                        "community": True,
                        "price": {"secure": 2.69, "community": 1.99},
                        "maxCount": {"secure": 8, "community": 4},
                        "availability": "HIGH",
                    }
                ]
            },
        )
    )
    respx.post("https://api.runpod.io/v2/pods").mock(
        return_value=httpx.Response(
            201,
            json={
                "id": "pod-async-1",
                "status": "RUNNING",
                "gpu": {"id": "NVIDIA H100 80GB HBM3", "count": 1},
                "cost": 1.99,
            },
        )
    )
    pod_delete = respx.delete("https://api.runpod.io/v2/pods/pod-async-1").mock(
        return_value=httpx.Response(204)
    )

    async def _confirm(_: Any) -> bool:
        return True

    async with AsyncCevvo(
        env={"HOME": str(tmp_path), "E2B_API_KEY": e2b_key, "RUNPOD_API_KEY": runpod_key}
    ) as cv:
        cheapest = await cv.prices.sandboxes(limit=1)
        assert cheapest[0]["slug"] == "cloud-browser"

        async with await cv.sandboxes.create(vcpu=2, memory_gib=4) as sb:
            assert sb.id == "e2b:sbx-async-1"
            await sb.files.write("/tmp/x.txt", "async-data")
            assert await sb.files.read("/tmp/x.txt") == "async-data"
            res = await sb.exec("echo ok")
            assert res.stdout == "ok\n"
        assert sb_delete.called

        async with await cv.gpus.launch(chip="h100-sxm", confirm=_confirm) as machine:
            assert machine.id == "runpod:pod-async-1"
            assert machine.usd_per_hour == 1.99
        assert pod_delete.called


async def test_async_modal_adapter_uses_aio() -> None:
    closed = 0

    def _with_aio(async_fn: Any) -> Any:
        def _sync_forbidden(*args: Any, **kwargs: Any) -> Any:
            raise AssertionError("expected .aio method to be called")

        _sync_forbidden.aio = async_fn
        return _sync_forbidden

    async def _close() -> None:
        nonlocal closed
        closed += 1

    fake_client = SimpleNamespace(close=_with_aio(_close))

    async def _read_out() -> str:
        return "hi\n"

    async def _read_err() -> str:
        return ""

    async def _wait() -> int:
        return 0

    async def _exec(*args: str, **kwargs: Any) -> Any:
        return SimpleNamespace(
            stdout=SimpleNamespace(read=_with_aio(_read_out)),
            stderr=SimpleNamespace(read=_with_aio(_read_err)),
            wait=_with_aio(_wait),
        )

    async def _write_text(data: str, remote_path: str) -> None:
        assert (data, remote_path) == ("hello", "/tmp/a.txt")

    async def _read_text(remote_path: str) -> str:
        return "hello"

    async def _terminate() -> None:
        return None

    fake_sb = SimpleNamespace(
        object_id="sb-am-1",
        exec=_with_aio(_exec),
        filesystem=SimpleNamespace(write_text=_with_aio(_write_text), read_text=_with_aio(_read_text)),
        terminate=_with_aio(_terminate),
    )

    async def _list_stream(**kwargs: Any) -> AsyncIterator[Any]:
        yield fake_sb

    fake_modal = SimpleNamespace(
        Client=SimpleNamespace(from_credentials=_with_aio(lambda tid, tsec: _async_val(fake_client))),
        App=SimpleNamespace(lookup=_with_aio(lambda name, **kw: _async_val({"name": name}))),
        Image=SimpleNamespace(from_registry=lambda tag: {"tag": tag}),
        Sandbox=SimpleNamespace(
            create=_with_aio(lambda **kw: _async_val(fake_sb)),
            from_id=_with_aio(lambda sid, **kw: _async_val(fake_sb)),
            list=_with_aio(_list_stream),
        ),
    )

    adapter = create_async_modal_adapter(load_modal=lambda: fake_modal)
    async with httpx.AsyncClient() as client:
        ctx = AsyncAdapterContext(
            {"MODAL_TOKEN_ID": make_sentinel("id"), "MODAL_TOKEN_SECRET": make_sentinel("sec")},
            client,
            lambda t: t,
        )
        handle = await adapter.create(AdapterCreateRequest(vcpu=2, memory_gib=4), ctx)
        assert handle.provider_id == "sb-am-1"
        assert (await handle.exec("echo hi")).stdout == "hi\n"
        await handle.files.write("/tmp/a.txt", "hello")
        assert await handle.files.read("/tmp/a.txt") == "hello"
        assert [s.provider_id for s in await adapter.list(ctx)] == ["sb-am-1"]
        await handle.stop()
        assert closed == 2


async def _async_val(value: Any) -> Any:
    return value
