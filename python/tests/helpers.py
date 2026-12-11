"""Shared fixtures and binary framing helpers for unit tests."""

from __future__ import annotations

import copy
import json
import secrets
import struct
from typing import Any


def make_sentinel(label: str) -> str:
    """Generate a synthetic per-run token so no credential-like literal sits in tests."""
    return f"dummy-{label}-{secrets.token_hex(8)}"


def encode_connect_frame(payload: Any, flags: int = 0) -> bytes:
    body = json.dumps(payload, separators=(",", ":")).encode("utf-8")
    return struct.pack(">BI", flags, len(body)) + body


def decode_single_connect_frame(data: bytes) -> tuple[int, dict[str, Any]]:
    flags, length = struct.unpack_from(">BI", data, 0)
    payload = json.loads(data[5 : 5 + length].decode("utf-8"))
    return flags, payload


def sample_prices_response() -> dict[str, Any]:
    return copy.deepcopy(
        {
            "checked": "2026-12-10",
            "priced_on": "one sandbox, 2 vCPU and 4 GiB, running for one hour",
            "count": 4,
            "sandboxes": [
                {
                    "slug": "e2b",
                    "name": "E2B",
                    "category": "agent-sandbox",
                    "url": "https://e2b.dev",
                    "pricing_url": "https://e2b.dev/pricing",
                    "tagline": "Hosted Linux sandboxes.",
                    "status": "ga",
                    "open_source": "Apache-2.0",
                    "self_host": False,
                    "gpu": None,
                    "pricing_model": "usage+subscription",
                    "ref_2cpu_4gib_hour_usd": 0.1656,
                    "cpu_usd_per_vcpu_hour": 0.0504,
                    "ram_usd_per_gib_hour": 0.0162,
                    "session_usd_per_hour": None,
                    "per_call_usd": None,
                    "storage_usd_per_gib_month": 0,
                    "billing_increment": "per second",
                    "free_tier": "Hobby credit",
                    "free_credit_usd": 100,
                    "plans": [],
                    "isolation": "full-vm",
                    "cold_start": None,
                    "max_session": "1 hour",
                    "persistence": "Pause/resume saves filesystem and memory",
                    "sdks": ["JavaScript/TypeScript", "Python"],
                    "ref_working": None,
                    "sources": [],
                },
                {
                    "slug": "daytona",
                    "name": "Daytona",
                    "category": "agent-sandbox",
                    "url": "https://www.daytona.io",
                    "pricing_url": "https://www.daytona.io/pricing",
                    "tagline": "Per-second sandbox compute.",
                    "status": "ga",
                    "open_source": None,
                    "self_host": False,
                    "gpu": "Nvidia RTX 4090 $0.57/h (preemptible)",
                    "pricing_model": "usage",
                    "ref_2cpu_4gib_hour_usd": 0.15,
                    "cpu_usd_per_vcpu_hour": 0.045,
                    "ram_usd_per_gib_hour": 0.015,
                    "session_usd_per_hour": None,
                    "per_call_usd": None,
                    "storage_usd_per_gib_month": 0.0788,
                    "billing_increment": "per second",
                    "free_tier": "$200 free compute",
                    "free_credit_usd": 200,
                    "plans": [],
                    "isolation": "full-vm",
                    "cold_start": "under 90 ms",
                    "max_session": None,
                    "persistence": "Stop and archive to object storage",
                    "sdks": ["TypeScript", "Python"],
                    "ref_working": None,
                    "sources": [],
                },
                {
                    "slug": "modal-sandboxes",
                    "name": "Modal Sandboxes",
                    "category": "agent-sandbox",
                    "url": "https://modal.com",
                    "pricing_url": "https://modal.com/pricing",
                    "tagline": "Serverless sandboxes.",
                    "status": "ga",
                    "open_source": None,
                    "self_host": False,
                    "gpu": "Nvidia T4 $0.54/h",
                    "pricing_model": "usage+subscription",
                    "ref_2cpu_4gib_hour_usd": 0.238,
                    "cpu_usd_per_vcpu_hour": 0.071,
                    "ram_usd_per_gib_hour": 0.024,
                    "session_usd_per_hour": None,
                    "per_call_usd": None,
                    "storage_usd_per_gib_month": 0.09,
                    "billing_increment": "per second",
                    "free_tier": "Starter plan",
                    "free_credit_usd": 30,
                    "plans": [],
                    "isolation": None,
                    "cold_start": None,
                    "max_session": "24 hours",
                    "persistence": "Volumes $0.09/GiB-month",
                    "sdks": [],
                    "ref_working": None,
                    "sources": [],
                },
                {
                    "slug": "cloud-browser",
                    "name": "Cloud Browser",
                    "category": "browser",
                    "url": "https://example.com",
                    "pricing_url": "https://example.com/pricing",
                    "tagline": "Browser sessions.",
                    "status": "ga",
                    "open_source": None,
                    "self_host": False,
                    "gpu": None,
                    "pricing_model": "per-session",
                    "ref_2cpu_4gib_hour_usd": 0.12,
                    "cpu_usd_per_vcpu_hour": None,
                    "ram_usd_per_gib_hour": None,
                    "session_usd_per_hour": 0.12,
                    "per_call_usd": None,
                    "storage_usd_per_gib_month": None,
                    "billing_increment": "per minute",
                    "free_tier": None,
                    "free_credit_usd": None,
                    "plans": [],
                    "isolation": None,
                    "cold_start": None,
                    "max_session": None,
                    "persistence": None,
                    "sdks": [],
                    "ref_working": None,
                    "sources": [],
                },
            ],
        }
    )


def sample_gpus_response() -> dict[str, Any]:
    return {
        "checked": "2026-12-10",
        "unit": "USD per GPU-hour",
        "count": 2,
        "chips": [
            {
                "slug": "rtx-4090",
                "name": "RTX 4090",
                "maker": "NVIDIA",
                "memory": "24 GB GDDR6X",
                "unit": "GPU",
                "clouds": 3,
                "on_demand_low_usd": 0.07,
                "on_demand_low_cloud": "Vast.ai",
                "on_demand_high_usd": 0.89,
                "on_demand_high_cloud": "RunPod",
                "spot_low_usd": 0.16,
                "spot_low_cloud": "Salad",
                "url": "https://cevvo.ai/gpus/rtx-4090/",
            },
            {
                "slug": "h100-sxm",
                "name": "H100 SXM",
                "maker": "NVIDIA",
                "memory": "80 GB HBM3",
                "unit": "GPU",
                "clouds": 5,
                "on_demand_low_usd": 1.99,
                "on_demand_low_cloud": "RunPod",
                "on_demand_high_usd": 3.49,
                "on_demand_high_cloud": "Lambda",
                "spot_low_usd": 1.49,
                "spot_low_cloud": "Vast.ai",
                "url": "https://cevvo.ai/gpus/h100-sxm/",
            },
        ],
    }


def sample_models_response() -> dict[str, Any]:
    return {
        "fetched": "10 Dec 2026",
        "unit": "USD per million tokens",
        "count": 2,
        "models": [
            {
                "slug": "deepseek-v4-1-flash-1017",
                "id": "deepseek/deepseek-v4.1-flash-1017",
                "name": "DeepSeek V4.1 Flash 1017",
                "maker": "DeepSeek",
                "context": 1048576,
                "open_weights": 1,
                "hosts": 60,
                "input_low_usd": 0.02,
                "output_at_low_usd": 0.2,
                "low_host": "ExampleHost",
                "input_high_usd": 0.6,
                "high_host": "OtherHost",
                "url": "https://cevvo.ai/models/deepseek-v4-1-flash-1017/",
            },
            {
                "slug": "glm-5-3",
                "id": "z-ai/glm-5.3",
                "name": "GLM 5.3",
                "maker": "Z.ai",
                "context": 1048576,
                "open_weights": 1,
                "hosts": 50,
                "input_low_usd": 0.0697,
                "output_at_low_usd": 1.4,
                "low_host": "ExampleHost",
                "input_high_usd": 2.1,
                "high_host": "OtherHost",
                "url": "https://cevvo.ai/models/glm-5-3/",
            },
        ],
    }
