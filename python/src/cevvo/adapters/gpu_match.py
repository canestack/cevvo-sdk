"""GPU chip normalization and SSH endpoint formatting helpers."""

from __future__ import annotations

from collections.abc import Sequence
from dataclasses import dataclass
import math
import re

from ..types import GpuSshInfo, is_number


@dataclass(frozen=True)
class VastGpuQuery:
    names: list[str]
    min_ram_mb: int | None = None
    max_ram_mb: int | None = None


_VAST_GPU_MAP: dict[str, tuple[tuple[str, ...], int | None, int | None]] = {
    "gb200-nvl72": (("GB200 NVL", "GB200_NVL", "GB200"), None, None),
    "b300": (("B300",), None, None),
    "b200": (("B200",), None, None),
    "gh200": (("GH200 SXM", "GH200_SXM", "GH200"), None, None),
    "h200": (("H200", "H200 SXM", "H200_SXM", "H200 NVL", "H200_NVL"), None, None),
    "h100-sxm": (("H100 SXM", "H100_SXM"), None, None),
    "h100-pcie": (("H100 PCIE", "H100_PCIE"), None, None),
    "h100-nvl": (("H100 NVL", "H100_NVL"), None, None),
    "a100-80-gb": (("A100 SXM4", "A100_SXM4", "A100 PCIE", "A100_PCIE"), 75_000, None),
    "a100-40-gb": (("A100 SXM4", "A100_SXM4", "A100 PCIE", "A100_PCIE"), None, 45_000),
    "mi355x": (("MI355X",), None, None),
    "mi325x": (("MI325X",), None, None),
    "mi300x": (("MI300X",), None, None),
    "l40s": (("L40S",), None, None),
    "l40": (("L40",), None, None),
    "l4": (("L4",), None, None),
    "a40": (("A40",), None, None),
    "a10g": (("A10G",), None, None),
    "a10": (("A10",), None, None),
    "rtx-pro-6000": (
        ("RTX PRO 6000", "RTX_PRO_6000", "RTX PRO 6000 WS", "RTX PRO 6000 S"),
        None,
        None,
    ),
    "rtx-6000-ada": (("RTX 6000Ada", "RTX_6000Ada", "RTX 6000 Ada"), None, None),
    "rtx-a6000": (("RTX A6000", "RTX_A6000"), None, None),
    "rtx-a5000": (("RTX A5000", "RTX_A5000"), None, None),
    "rtx-a4000": (("RTX A4000", "RTX_A4000"), None, None),
    "rtx-5090": (("RTX 5090", "RTX_5090"), None, None),
    "rtx-4090": (("RTX 4090", "RTX_4090"), None, None),
    "rtx-3090": (("RTX 3090", "RTX_3090"), None, None),
    "v100": (("Tesla V100", "V100", "V100S"), None, None),
    "t4": (("Tesla T4", "T4"), None, None),
}

_NON_ALNUM_RE = re.compile(r"[^a-z0-9]+")
_SIMPLE_PATTERNS: tuple[tuple[re.Pattern[str], str], ...] = (
    (re.compile(r"\bmi355x\b"), "mi355x"),
    (re.compile(r"\bmi325x\b"), "mi325x"),
    (re.compile(r"\bmi300x\b"), "mi300x"),
    (re.compile(r"\bl40s\b"), "l40s"),
    (re.compile(r"\bl40\b"), "l40"),
    (re.compile(r"\bl4\b"), "l4"),
    (re.compile(r"\ba40\b"), "a40"),
    (re.compile(r"\ba10g\b"), "a10g"),
    (re.compile(r"\ba10\b"), "a10"),
    (re.compile(r"\brtx pro 6000\b"), "rtx-pro-6000"),
    (re.compile(r"\b6000\s*ada\b"), "rtx-6000-ada"),
    (re.compile(r"\ba6000\b"), "rtx-a6000"),
    (re.compile(r"\ba5000\b"), "rtx-a5000"),
    (re.compile(r"\ba4000\b"), "rtx-a4000"),
    (re.compile(r"\b5090\b"), "rtx-5090"),
    (re.compile(r"\b4090\b"), "rtx-4090"),
    (re.compile(r"\b3090\b"), "rtx-3090"),
    (re.compile(r"\bv100s?\b"), "v100"),
    (re.compile(r"\bt4\b"), "t4"),
)


def normalize_tokens(raw: str) -> str:
    """Lowercase and collapse non-alphanumeric separators to single spaces."""
    return _NON_ALNUM_RE.sub(" ", raw.strip().lower()).strip()


def canonical_chip_slug(raw: str) -> str | None:
    """Map a Cevvo chip slug or provider label onto a canonical slug."""
    s = normalize_tokens(raw)
    if not s:
        return None
    if re.search(r"\bgb200\b", s):
        return "gb200-nvl72"
    if re.search(r"\bb300\b", s):
        return "b300"
    if re.search(r"\bb200\b", s):
        return "b200"
    if re.search(r"\bgh200\b", s):
        return "gh200"
    if re.search(r"\bh200\b", s):
        return "h200"
    if re.search(r"\bh100\b", s):
        if re.search(r"\bnvl\b", s):
            return "h100-nvl"
        if re.search(r"\bpcie\b", s):
            return "h100-pcie"
        if re.search(r"\bsxm[45]?(?:gdr)?\b", s) or re.search(r"\b80\s*gb?\s*hbm3\b", s):
            return "h100-sxm"
        return "h100"
    if re.search(r"\ba100\b", s):
        if re.search(r"\b40\s*gb?\b", s):
            return "a100-40-gb"
        if re.search(r"\b80\s*gb?\b", s):
            return "a100-80-gb"
        return "a100"
    for pattern, slug in _SIMPLE_PATTERNS:
        if pattern.search(s):
            return slug
    return None


def matches_chip_slug(requested_chip: str, candidates: Sequence[str | None]) -> bool:
    """Return True if any provider chip label matches the requested chip slug."""
    req_norm = normalize_tokens(requested_chip)
    if not req_norm:
        return False
    req_canon = canonical_chip_slug(requested_chip)
    for raw in candidates:
        if not raw:
            continue
        if normalize_tokens(raw) == req_norm:
            return True
        if req_canon is not None and canonical_chip_slug(raw) == req_canon:
            return True
    return False


def vast_gpu_query(chip: str) -> VastGpuQuery:
    """Return Vast.ai gpu_name filter values and optional VRAM bounds in MiB/MB."""
    key = canonical_chip_slug(chip) or chip.strip().lower()
    mapped = _VAST_GPU_MAP.get(key)
    if mapped is not None:
        names, min_ram_mb, max_ram_mb = mapped
        return VastGpuQuery(names=list(names), min_ram_mb=min_ram_mb, max_ram_mb=max_ram_mb)
    spaced = re.sub(r"[-_]+", " ", chip.strip()).upper()
    underscored = re.sub(r"\s+", "_", spaced)
    return VastGpuQuery(names=[spaced] if spaced == underscored else [spaced, underscored])


def format_ssh_info(
    user: str,
    host: str,
    port: int | float = 22,
    explicit_command: str | None = None,
) -> GpuSshInfo:
    """Build structured SSH endpoint details and command string."""
    clean_user = user.strip()
    clean_host = host.strip()
    clean_port = math.trunc(port) if is_number(port) and port > 0 else 22
    explicit = explicit_command.strip() if isinstance(explicit_command, str) else ""
    command = explicit or (
        f"ssh {clean_user}@{clean_host}"
        if clean_port == 22
        else f"ssh -p {clean_port} {clean_user}@{clean_host}"
    )
    return GpuSshInfo(host=clean_host, port=clean_port, user=clean_user, command=command)


def normalize_ssh_public_key(public_key: str) -> str:
    """Normalize an OpenSSH public key to algorithm + base64 body for deduplication."""
    parts = public_key.strip().split()
    return f"{parts[0]} {parts[1]}" if len(parts) >= 2 else public_key.strip()
