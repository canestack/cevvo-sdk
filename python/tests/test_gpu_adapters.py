from __future__ import annotations

import json

import httpx
import pytest
import respx

from cevvo import (
    AdapterContext,
    GpuAdapterLaunchRequest,
    GpuAvailabilityRequest,
    lambda_adapter,
    redact_secrets,
    runpod_adapter,
    vast_adapter,
)
from helpers import make_sentinel


def _make_ctx(credentials: dict[str, str], client: httpx.Client) -> AdapterContext:
    secrets = list(credentials.values())
    return AdapterContext(credentials, client, lambda t: redact_secrets(t, secrets))


@respx.mock
def test_runpod_adapter_round_trip() -> None:
    api_key = make_sentinel("runpod")
    pub_key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestRunpodKey test"
    recorded: list[tuple[str, str, dict | None]] = []

    def _handler(request: httpx.Request) -> httpx.Response:
        assert request.headers["authorization"] == f"Bearer {api_key}"
        body = json.loads(request.content) if request.content else None
        path = request.url.path
        query = request.url.query.decode("utf-8")
        recorded.append((request.method, f"{path}?{query}" if query else path, body))

        if request.method == "GET" and path == "/v2/catalog/gpus":
            return httpx.Response(
                200,
                json={
                    "gpus": [
                        {
                            "id": "NVIDIA H100 80GB HBM3",
                            "name": "H100 SXM",
                            "memory": 80,
                            "secure": True,
                            "community": True,
                            "price": {"secure": 2.69, "community": 1.99},
                            "maxCount": {"secure": 8, "community": 4},
                            "availability": "HIGH",
                            "dataCenters": [{"id": "US-TX-3", "availability": "HIGH"}],
                        },
                        {
                            "id": "NVIDIA H100 PCIe",
                            "name": "H100 PCIe",
                            "memory": 80,
                            "secure": True,
                            "community": False,
                            "price": {"secure": 1.5, "community": 0},
                            "maxCount": {"secure": 8, "community": 0},
                            "availability": "HIGH",
                        },
                        {
                            "id": "NVIDIA B200",
                            "name": "B200",
                            "memory": 192,
                            "secure": True,
                            "community": False,
                            "price": {"secure": 5.5, "community": 0},
                            "maxCount": {"secure": 8, "community": 0},
                            "availability": "NONE",
                        },
                    ]
                },
            )
        if request.method == "POST" and path == "/v2/pods":
            assert body is not None
            return httpx.Response(
                201,
                json={
                    "id": "pod-rp-1",
                    "name": body["name"],
                    "status": "RUNNING",
                    "image": body["image"],
                    "cloud": body["cloud"],
                    "dataCenterId": "US-TX-3",
                    "gpu": body["gpu"],
                    "cost": 3.98,
                    "ssh": {
                        "direct": {
                            "host": "203.0.113.10",
                            "port": 41022,
                            "username": "root",
                            "command": "ssh root@203.0.113.10 -p 41022",
                        },
                        "proxy": {"host": "ssh.runpod.io", "port": 22, "username": "pod-rp-1-token"},
                    },
                    "createdAt": "2026-12-11T00:00:00Z",
                },
            )
        if request.method == "GET" and path == "/v2/pods/pod-rp-1":
            return httpx.Response(
                200,
                json={
                    "id": "pod-rp-1",
                    "status": "RUNNING",
                    "gpu": {"id": "NVIDIA H100 80GB HBM3", "count": 2},
                    "cost": 3.98,
                    "ssh": {"direct": {"host": "203.0.113.10", "port": 41022, "username": "root"}},
                },
            )
        if request.method == "GET" and path == "/v2/pods/pod-rp-stopped":
            return httpx.Response(
                200,
                json={
                    "id": "pod-rp-stopped",
                    "status": "EXITED",
                    "gpu": {"id": "NVIDIA H100 80GB HBM3", "count": 1},
                    "cost": 1.99,
                    "ssh": {"direct": {"host": "203.0.113.10", "port": 41022, "username": "root"}},
                },
            )
        if request.method == "GET" and path == "/v2/pods":
            if not request.url.params.get("cursor"):
                return httpx.Response(
                    200,
                    json={
                        "pods": [
                            {"id": "pod-rp-1", "status": "RUNNING", "gpu": {"id": "NVIDIA H100 80GB HBM3", "count": 2}, "cost": 3.98},
                            {"id": "pod-cpu-only", "status": "RUNNING", "cost": 0.1},
                        ],
                        "pagination": {"hasNextPage": True, "nextCursor": "cur-2"},
                    },
                )
            return httpx.Response(
                200,
                json={
                    "pods": [
                        {"id": "pod-rp-2", "status": "PROVISIONING", "gpu": {"id": "NVIDIA GeForce RTX 4090", "count": 1}, "cost": 0.31},
                    ],
                    "pagination": {"hasNextPage": False, "nextCursor": None},
                },
            )
        if request.method == "DELETE" and path == "/v2/pods/pod-rp-1":
            return httpx.Response(204)
        return httpx.Response(500, text=f"bad token {api_key}")

    respx.route(host="api.runpod.io").mock(side_effect=_handler)

    with httpx.Client() as client:
        ctx = _make_ctx({"RUNPOD_API_KEY": api_key}, client)
        avail = runpod_adapter.check_availability(
            GpuAvailabilityRequest(chip="h100-sxm", count=2, pricing="on-demand"), ctx
        )
        assert avail.available is True
        assert avail.usd_per_gpu_hour == 1.99
        assert avail.usd_per_hour == 3.98

        avail8 = runpod_adapter.check_availability(
            GpuAvailabilityRequest(chip="h100-sxm", count=8, pricing="on-demand"), ctx
        )
        assert avail8.available is True
        assert avail8.usd_per_gpu_hour == 2.69
        assert avail8.usd_per_hour == 21.52

        assert (
            runpod_adapter.check_availability(
                GpuAvailabilityRequest(chip="b200", count=1, pricing="on-demand"), ctx
            ).available
            is False
        )
        spot = runpod_adapter.check_availability(
            GpuAvailabilityRequest(chip="h100-sxm", count=1, pricing="spot"), ctx
        )
        assert spot.available is False
        assert "on-demand" in (spot.reason or "")

        handle = runpod_adapter.launch(
            GpuAdapterLaunchRequest(
                chip="h100-sxm", count=2, pricing="on-demand", ssh_public_key=pub_key, target=avail.target
            ),
            ctx,
        )
        assert handle.provider_id == "pod-rp-1"
        assert handle.ssh is not None
        assert handle.ssh.port == 41022
        create_body = next(b for m, p, b in recorded if m == "POST" and p == "/v2/pods")
        assert create_body is not None
        assert create_body["cloud"] == "COMMUNITY"
        assert create_body["startSsh"] is True
        assert create_body["env"] == {"PUBLIC_KEY": pub_key}
        assert not any("/ssh-keys" in p for _, p, _ in recorded)

        fetched = runpod_adapter.get("pod-rp-1", ctx)
        assert fetched.ssh is not None
        assert fetched.ssh.command == "ssh -p 41022 root@203.0.113.10"
        assert runpod_adapter.get("pod-rp-stopped", ctx).ssh is None

        assert [p.provider_id for p in runpod_adapter.list(ctx)] == ["pod-rp-1", "pod-rp-2"]
        handle.stop()
        assert any(m == "DELETE" and p == "/v2/pods/pod-rp-1" for m, p, _ in recorded)

        with pytest.raises(RuntimeError) as exc_info:
            runpod_adapter.get("missing-pod", ctx)
        assert api_key not in str(exc_info.value)
        assert "[REDACTED]" in str(exc_info.value)


@respx.mock
def test_lambda_adapter_round_trip() -> None:
    api_key = make_sentinel("lambda")
    jupyter_secret = make_sentinel("jupyter")
    pub_key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestLambdaKey test"
    recorded: list[tuple[str, str, dict | None]] = []

    def _handler(request: httpx.Request) -> httpx.Response:
        assert request.headers["authorization"] == f"Bearer {api_key}"
        body = json.loads(request.content) if request.content else None
        path = request.url.path
        recorded.append((request.method, path, body))

        if request.method == "GET" and path == "/api/v1/instance-types":
            return httpx.Response(
                200,
                json={
                    "data": {
                        "gpu_8x_h100_sxm5": {
                            "instance_type": {
                                "name": "gpu_8x_h100_sxm5",
                                "description": "8x H100 (80 GB SXM5)",
                                "gpu_description": "H100 (80 GB SXM5)",
                                "price_cents_per_hour": 2392,
                                "specs": {"vcpus": 208, "memory_gib": 1800, "storage_gib": 22000, "gpus": 8},
                            },
                            "regions_with_capacity_available": [{"name": "us-east-1"}],
                        },
                        "gpu_1x_a10": {
                            "instance_type": {
                                "name": "gpu_1x_a10",
                                "description": "1x A10 (24 GB PCIe)",
                                "gpu_description": "A10 (24 GB PCIe)",
                                "price_cents_per_hour": 75,
                                "specs": {"vcpus": 30, "memory_gib": 200, "storage_gib": 1400, "gpus": 1},
                            },
                            "regions_with_capacity_available": [],
                        },
                    }
                },
            )
        if request.method == "GET" and path == "/api/v1/ssh-keys":
            return httpx.Response(200, json={"data": []})
        if request.method == "POST" and path == "/api/v1/ssh-keys":
            assert body is not None
            return httpx.Response(200, json={"data": {"id": "key-1", "name": body["name"], "public_key": body["public_key"]}})
        if request.method == "POST" and path == "/api/v1/instance-operations/launch":
            return httpx.Response(200, json={"data": {"instance_ids": ["inst-lam-1"]}})
        if request.method == "GET" and path == "/api/v1/instances/inst-lam-1":
            return httpx.Response(
                200,
                json={
                    "data": {
                        "id": "inst-lam-1",
                        "status": "active",
                        "ip": "198.51.100.42",
                        "region": {"name": "us-east-1"},
                        "instance_type": {
                            "name": "gpu_8x_h100_sxm5",
                            "description": "8x H100 (80 GB SXM5)",
                            "gpu_description": "H100 (80 GB SXM5)",
                            "price_cents_per_hour": 2392,
                            "specs": {"gpus": 8},
                        },
                        "image": {"id": "img-1", "family": "lambda-stack-24-04"},
                        "jupyter_token": jupyter_secret,
                        "jupyter_url": f"https://jupyter.example/?token={jupyter_secret}",
                    }
                },
            )
        if request.method == "GET" and path == "/api/v1/instances":
            if not request.url.params.get("page_token"):
                return httpx.Response(
                    200,
                    json={"data": [{"id": "inst-lam-1", "status": "active", "ip": "198.51.100.42"}], "page_token": "p2"},
                )
            return httpx.Response(200, json={"data": [{"id": "inst-lam-2", "status": "booting"}], "page_token": None})
        if request.method == "POST" and path == "/api/v1/instance-operations/terminate":
            return httpx.Response(200, json={"data": {"terminated_instances": [{"id": "inst-lam-1"}]}})
        return httpx.Response(403, text=f"denied {api_key}")

    respx.route(host="cloud.lambda.com").mock(side_effect=_handler)

    with httpx.Client() as client:
        ctx = _make_ctx({"LAMBDA_API_KEY": api_key}, client)
        wrong = lambda_adapter.check_availability(
            GpuAvailabilityRequest(chip="h100-sxm", count=1, pricing="on-demand"), ctx
        )
        assert wrong.available is False
        assert "8x" in (wrong.reason or "")
        assert (
            lambda_adapter.check_availability(
                GpuAvailabilityRequest(chip="a10", count=1, pricing="on-demand"), ctx
            ).available
            is False
        )
        assert (
            lambda_adapter.check_availability(
                GpuAvailabilityRequest(chip="h100-sxm", count=8, pricing="spot"), ctx
            ).available
            is False
        )
        avail = lambda_adapter.check_availability(
            GpuAvailabilityRequest(chip="h100-sxm", count=8, pricing="on-demand"), ctx
        )
        assert avail.available is True
        assert avail.usd_per_hour == 23.92
        assert avail.usd_per_gpu_hour == 2.99
        assert avail.region == "us-east-1"

        handle = lambda_adapter.launch(
            GpuAdapterLaunchRequest(
                chip="h100-sxm",
                count=8,
                pricing="on-demand",
                ssh_public_key=pub_key,
                image="lambda-stack-24-04",
                target=avail.target,
            ),
            ctx,
        )
        assert handle.provider_id == "inst-lam-1"
        assert handle.ssh is not None
        assert handle.ssh.command == "ssh ubuntu@198.51.100.42"
        assert jupyter_secret not in repr(vars(handle))
        launch_body = next(b for _, p, b in recorded if p == "/api/v1/instance-operations/launch")
        assert launch_body is not None
        assert launch_body["image"] == {"family": "lambda-stack-24-04"}
        assert len(launch_body["ssh_key_names"]) == 1

        assert [i.provider_id for i in lambda_adapter.list(ctx)] == ["inst-lam-1", "inst-lam-2"]
        handle.stop()
        term_body = next(b for _, p, b in recorded if p == "/api/v1/instance-operations/terminate")
        assert term_body == {"instance_ids": ["inst-lam-1"]}

        with pytest.raises(RuntimeError) as exc_info:
            lambda_adapter.get("bad-id", ctx)
        assert api_key not in str(exc_info.value)
        assert "[REDACTED]" in str(exc_info.value)


@respx.mock
def test_vast_adapter_round_trip() -> None:
    api_key = make_sentinel("vast")
    pub_key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestVastKey test"
    recorded: list[tuple[str, str, dict | None]] = []

    def _handler(request: httpx.Request) -> httpx.Response:
        assert request.headers["authorization"] == f"Bearer {api_key}"
        body = json.loads(request.content) if request.content else None
        path = request.url.path
        recorded.append((request.method, path, body))

        if request.method == "POST" and path == "/api/v0/bundles":
            return httpx.Response(
                200,
                json={
                    "offers": [
                        {"id": 202, "gpu_name": "H100 SXM", "num_gpus": 1, "dph_total": 2.15, "min_bid": 1.55, "rentable": True, "geolocation": "US-CA"},
                        {"id": 101, "gpu_name": "H100_SXM", "num_gpus": 1, "dph_total": 1.85, "min_bid": 1.32, "rentable": True, "geolocation": "DE"},
                    ]
                },
            )
        if request.method == "GET" and path == "/api/v0/ssh":
            return httpx.Response(200, json=[])
        if request.method == "POST" and path == "/api/v0/ssh":
            return httpx.Response(200, json={"success": True, "key": {"id": 7}})
        if request.method == "PUT" and path == "/api/v0/asks/101":
            return httpx.Response(200, json={"success": True, "new_contract": 9001})
        if request.method == "GET" and path == "/api/v0/instances/9001":
            return httpx.Response(
                200,
                json={
                    "instances": {
                        "id": 9001,
                        "actual_status": "running",
                        "gpu_name": "H100_SXM",
                        "num_gpus": 1,
                        "dph_total": 1.32,
                        "is_bid": True,
                        "geolocation": "DE",
                        "image_uuid": "pytorch/pytorch:latest",
                        "ssh_host": "ssh4.vast.ai",
                        "ssh_port": 35124,
                    }
                },
            )
        if request.method == "GET" and path == "/api/v0/instances/9002":
            return httpx.Response(
                200,
                json={
                    "instances": {
                        "id": 9002,
                        "cur_state": "running",
                        "public_ipaddr": "192.0.2.55",
                        "ports": {"22/tcp": [{"HostIp": "0.0.0.0", "HostPort": "22022"}]},
                    }
                },
            )
        if request.method == "GET" and path == "/api/v1/instances":
            if not request.url.params.get("after_token"):
                return httpx.Response(200, json={"instances": [{"id": 9001, "actual_status": "running"}], "next_token": "tok-2"})
            return httpx.Response(200, json={"instances": [{"id": 9002, "cur_state": "running"}], "next_token": None})
        if request.method == "DELETE" and path == "/api/v0/instances/9001":
            return httpx.Response(200, json={"success": True})
        return httpx.Response(401, text=f"invalid {api_key}")

    respx.route(host="console.vast.ai").mock(side_effect=_handler)

    with httpx.Client() as client:
        ctx = _make_ctx({"VAST_API_KEY": api_key}, client)
        on_demand = vast_adapter.check_availability(
            GpuAvailabilityRequest(chip="h100-sxm", count=1, pricing="on-demand"), ctx
        )
        assert on_demand.available is True
        assert on_demand.usd_per_hour == 1.85
        assert recorded[0][2] is not None and recorded[0][2]["type"] == "ondemand"

        spot = vast_adapter.check_availability(
            GpuAvailabilityRequest(chip="h100-sxm", count=1, pricing="spot"), ctx
        )
        assert spot.available is True
        assert spot.usd_per_hour == 1.32
        assert recorded[1][2] is not None and recorded[1][2]["type"] == "bid"

        handle = vast_adapter.launch(
            GpuAdapterLaunchRequest(
                chip="h100-sxm", count=1, pricing="spot", ssh_public_key=pub_key, target=spot.target
            ),
            ctx,
        )
        assert handle.provider_id == "9001"
        assert handle.pricing == "spot"
        assert handle.ssh is not None
        assert handle.ssh.command == "ssh -p 35124 root@ssh4.vast.ai"

        ssh_idx = next(i for i, (m, p, _) in enumerate(recorded) if m == "POST" and p == "/api/v0/ssh")
        ask_idx = next(i for i, (m, p, _) in enumerate(recorded) if m == "PUT" and p == "/api/v0/asks/101")
        assert ask_idx > ssh_idx
        assert recorded[ask_idx][2] is not None and recorded[ask_idx][2]["price"] == 1.32

        direct = vast_adapter.get("9002", ctx)
        assert direct.ssh is not None
        assert direct.ssh.command == "ssh -p 22022 root@192.0.2.55"

        assert [i.provider_id for i in vast_adapter.list(ctx)] == ["9001", "9002"]
        handle.stop()
        assert any(m == "DELETE" and p == "/api/v0/instances/9001" for m, p, _ in recorded)

        with pytest.raises(RuntimeError) as exc_info:
            vast_adapter.get("9999", ctx)
        assert api_key not in str(exc_info.value)
        assert "[REDACTED]" in str(exc_info.value)
