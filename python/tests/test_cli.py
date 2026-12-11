from __future__ import annotations

import base64
import io
import json
from pathlib import Path
import re

import httpx
import pytest
import respx

from cevvo.cli import run
from helpers import (
    encode_connect_frame,
    make_sentinel,
    sample_gpus_response,
    sample_models_response,
    sample_prices_response,
)


def _invoke(
    argv: list[str],
    monkeypatch: pytest.MonkeyPatch,
    home: Path,
    *,
    env: dict[str, str] | None = None,
    stdin_text: str = "",
) -> tuple[int, str, str]:
    for key in (
        "CEVVO_API_KEY",
        "E2B_API_KEY",
        "E2B_DOMAIN",
        "DAYTONA_API_KEY",
        "DAYTONA_API_URL",
        "MODAL_TOKEN_ID",
        "MODAL_TOKEN_SECRET",
        "RUNPOD_API_KEY",
        "LAMBDA_API_KEY",
        "VAST_API_KEY",
    ):
        monkeypatch.delenv(key, raising=False)
    monkeypatch.setenv("HOME", str(home))
    for key, value in (env or {}).items():
        monkeypatch.setenv(key, value)
    out = io.StringIO()
    err = io.StringIO()
    code = run(argv, stdin=io.StringIO(stdin_text), stdout=out, stderr=err)
    return code, out.getvalue(), err.getvalue()


@respx.mock
def test_cli_prices_providers_keys_and_sandbox(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    secret = make_sentinel("cli-e2b")
    fail_echo = False

    respx.get("https://api.cevvo.ai/v1/prices").mock(
        return_value=httpx.Response(200, json=sample_prices_response())
    )
    respx.get("https://api.cevvo.ai/v1/gpus").mock(
        return_value=httpx.Response(200, json=sample_gpus_response())
    )
    respx.get("https://api.cevvo.ai/v1/models").mock(
        return_value=httpx.Response(200, json=sample_models_response())
    )

    def _create_sb(_: httpx.Request) -> httpx.Response:
        if fail_echo:
            return httpx.Response(500, text=f"upstream rejected {secret}")
        return httpx.Response(201, json={"sandboxID": "sbx-cli-1", "cpuCount": 2, "memoryMB": 4096})

    respx.post("https://api.e2b.app/v2/sandboxes").mock(side_effect=_create_sb)
    respx.get("https://api.e2b.app/sandboxes/sbx-cli-1").mock(
        return_value=httpx.Response(200, json={"sandboxID": "sbx-cli-1", "state": "running"})
    )
    respx.post("https://sandbox.e2b.app/process.Process/Start").mock(
        return_value=httpx.Response(
            200,
            content=encode_connect_frame(
                {"event": {"data": {"stdout": base64.b64encode(b"hi from cli\n").decode()}}}
            )
            + encode_connect_frame({"event": {"end": {"exitCode": 0}}}),
        )
    )
    respx.get("https://api.e2b.app/v2/sandboxes").mock(
        return_value=httpx.Response(200, json=[{"sandboxID": "sbx-cli-1", "state": "running"}])
    )
    respx.delete("https://api.e2b.app/sandboxes/sbx-cli-1").mock(return_value=httpx.Response(204))

    code, out, err = _invoke(["providers"], monkeypatch, tmp_path)
    assert code == 0, err
    assert re.search(r"e2b\s+sandbox\s+no key", out)
    assert re.search(r"daytona\s+sandbox\s+no key", out)
    assert re.search(r"modal\s+sandbox\s+no key", out)
    assert re.search(r"runpod\s+gpu\s+no key", out)

    code, out, _ = _invoke(
        ["prices", "sandboxes", "--kind", "agent-sandbox", "--limit", "2", "--json"],
        monkeypatch,
        tmp_path,
    )
    assert code == 0 and len(json.loads(out)) == 2

    code, out, _ = _invoke(["prices", "sandboxes", "--limit", "3", "--json"], monkeypatch, tmp_path)
    assert [s["slug"] for s in json.loads(out)] == ["cloud-browser", "daytona", "e2b"]

    code, out, _ = _invoke(["prices", "gpus", "--json"], monkeypatch, tmp_path)
    assert json.loads(out)[0]["slug"] == "rtx-4090"

    code, out, _ = _invoke(["prices", "models", "--maker", "DeepSeek", "--json"], monkeypatch, tmp_path)
    assert len(json.loads(out)) == 1

    code, out, err = _invoke(["keys", "set", "e2b", "--json"], monkeypatch, tmp_path, stdin_text=f"{secret}\n")
    assert code == 0, err
    assert secret not in out and secret not in err
    assert json.loads(out)["provider"] == "e2b"
    assert ((tmp_path / ".cevvo" / "config.json").stat().st_mode & 0o777) == 0o600

    code, out, _ = _invoke(["providers", "--json"], monkeypatch, tmp_path)
    assert secret not in out
    e2b_status = next(p for p in json.loads(out) if p["provider"] == "e2b")
    assert e2b_status["configured"] is True and e2b_status["source"] == "config"

    code, out, _ = _invoke(["sandbox", "create", "--cpu", "2", "--mem", "4", "--json"], monkeypatch, tmp_path)
    assert code == 0 and secret not in out
    created = json.loads(out)
    assert created["id"] == "e2b:sbx-cli-1" and created["route"]["chosen"] == "e2b"

    code, out, _ = _invoke(
        ["sandbox", "exec", "e2b:sbx-cli-1", "--json", "--", "echo", "hi", "--json"],
        monkeypatch,
        tmp_path,
    )
    assert code == 0
    assert json.loads(out)["stdout"] == "hi from cli\n"
    assert json.loads(out)["exitCode"] == 0

    code, out, _ = _invoke(["sandbox", "ls", "--json"], monkeypatch, tmp_path)
    assert code == 0 and json.loads(out)[0]["id"] == "e2b:sbx-cli-1"

    code, out, _ = _invoke(["sandbox", "stop", "e2b:sbx-cli-1", "--json"], monkeypatch, tmp_path)
    assert code == 0 and json.loads(out) == {"id": "e2b:sbx-cli-1", "stopped": True}

    fail_echo = True
    code, out, err = _invoke(["sandbox", "create"], monkeypatch, tmp_path)
    assert code != 0
    assert secret not in out and secret not in err
    assert "[REDACTED]" in err
    assert len(err.strip().splitlines()) == 1

    code, out, _ = _invoke(["keys", "rm", "e2b", "--json"], monkeypatch, tmp_path)
    assert code == 0 and json.loads(out)["removed"] is True


@respx.mock
def test_cli_gpu_launch_confirm_and_management(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    runpod_key = make_sentinel("cli-runpod")
    cevvo_key = make_sentinel("cli-cevvo")
    pub_key_path = tmp_path / "id_ed25519.pub"
    pub_key_path.write_text("ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestCliKey test\n", encoding="utf-8")
    launches = 0
    fail_echo = False

    respx.get("https://api.cevvo.ai/v1/gpus/h100-sxm").mock(
        return_value=httpx.Response(
            200,
            json={"slug": "h100-sxm", "offers": [{"cloud": "RunPod", "on_demand_usd": 1.99, "sold_as": [1]}]},
        )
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

    pod_payload = {
        "id": "pod-cli-1",
        "status": "RUNNING",
        "gpu": {"id": "NVIDIA H100 80GB HBM3", "count": 1},
        "cost": 1.99,
        "ssh": {"direct": {"host": "203.0.113.20", "port": 40022, "username": "root"}},
    }

    def _launch(_: httpx.Request) -> httpx.Response:
        nonlocal launches
        if fail_echo:
            return httpx.Response(500, text=f"bad key {runpod_key}")
        launches += 1
        return httpx.Response(201, json=pod_payload)

    respx.post("https://api.runpod.io/v2/pods").mock(side_effect=_launch)
    respx.get("https://api.runpod.io/v2/pods").mock(
        return_value=httpx.Response(200, json={"pods": [pod_payload], "pagination": {"hasNextPage": False}})
    )
    respx.get("https://api.runpod.io/v2/pods/pod-cli-1").mock(
        return_value=httpx.Response(200, json=pod_payload)
    )
    respx.delete("https://api.runpod.io/v2/pods/pod-cli-1").mock(return_value=httpx.Response(204))

    code, _, err = _invoke(["gpu", "launch", "--chip", "h100-sxm"], monkeypatch, tmp_path)
    assert code != 0
    assert len(err.strip().splitlines()) == 1
    assert "CEVVO_API_KEY" in err

    for reply in ("n\n", ""):
        code, out, err = _invoke(
            ["gpu", "launch", "--chip", "h100-sxm"],
            monkeypatch,
            tmp_path,
            env={"CEVVO_API_KEY": cevvo_key, "RUNPOD_API_KEY": runpod_key},
            stdin_text=reply,
        )
        assert code != 0
        assert "Chosen cloud: runpod" in out
        assert "Launch for $1.99/hr? [y/N]" in out
        assert launches == 0
        assert runpod_key not in out and runpod_key not in err

    code, out, err = _invoke(
        ["gpu", "launch", "--chip", "h100-sxm"],
        monkeypatch,
        tmp_path,
        env={"CEVVO_API_KEY": cevvo_key, "RUNPOD_API_KEY": runpod_key},
        stdin_text="y\n",
    )
    assert code == 0, err
    assert "Launched runpod:pod-cli-1" in out
    assert "ssh -p 40022 root@203.0.113.20" in out
    assert launches == 1

    code, out, err = _invoke(
        ["gpu", "launch", "--chip", "h100-sxm", "--ssh-key", str(pub_key_path), "--yes", "--json"],
        monkeypatch,
        tmp_path,
        env={"RUNPOD_API_KEY": runpod_key},
    )
    assert code == 0
    assert "CEVVO_API_KEY is not set" in err
    assert "Launch for" not in out
    assert runpod_key not in out
    payload = json.loads(out)
    assert payload["id"] == "runpod:pod-cli-1"
    assert payload["usdPerHour"] == 1.99
    assert payload["route"]["priceSource"] == "provider"

    code, out, _ = _invoke(["gpu", "ls", "--json"], monkeypatch, tmp_path, env={"RUNPOD_API_KEY": runpod_key})
    assert code == 0 and json.loads(out)[0]["id"] == "runpod:pod-cli-1"

    code, out, _ = _invoke(["gpu", "ssh", "runpod:pod-cli-1"], monkeypatch, tmp_path, env={"RUNPOD_API_KEY": runpod_key})
    assert code == 0 and out.strip() == "ssh -p 40022 root@203.0.113.20"

    code, out, _ = _invoke(
        ["gpu", "ssh", "runpod:pod-cli-1", "--json"], monkeypatch, tmp_path, env={"RUNPOD_API_KEY": runpod_key}
    )
    assert code == 0 and json.loads(out)["port"] == 40022

    code, out, _ = _invoke(
        ["gpu", "stop", "runpod:pod-cli-1", "--json"], monkeypatch, tmp_path, env={"RUNPOD_API_KEY": runpod_key}
    )
    assert code == 0 and json.loads(out) == {"id": "runpod:pod-cli-1", "stopped": True}

    fail_echo = True
    code, out, err = _invoke(
        ["gpu", "launch", "--chip", "h100-sxm", "--yes"],
        monkeypatch,
        tmp_path,
        env={"RUNPOD_API_KEY": runpod_key},
    )
    assert code != 0
    assert runpod_key not in out and runpod_key not in err
    assert "[REDACTED]" in err
