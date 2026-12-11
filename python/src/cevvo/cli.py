"""Command-line interface for cevvo (alias cvo)."""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from dataclasses import dataclass
import getpass
import json
import math
import os
from pathlib import Path
import re
import sys
from typing import Any, TextIO

from .client import Cevvo
from .config import (
    collect_known_secrets,
    default_config_path,
    get_provider_spec,
    remove_provider_keys,
    set_provider_keys,
)
from .gpu_router import assert_public_ssh_key
from .prices import format_usd
from .redact import create_redactor, sanitize_message
from .types import GpuLaunchPlan, GpuPricingMode, clean_number, is_number

_BOOLEAN_FLAGS = frozenset({"spot", "yes"})
_YES_RE = re.compile(r"^y(?:es)?$", re.IGNORECASE)
_WHITESPACE_RE = re.compile(r"\s+")
_TERMINAL_PUNCT_RE = re.compile(r"[.!?]$")

HELP_TEXT = """Usage:
  cevvo prices sandboxes [--kind K] [--max USD] [--limit N] [--json]
  cevvo prices gpus [CHIP] [--json]
  cevvo prices models [MODEL] [--maker M] [--limit N] [--json]
  cevvo providers [--json]
  cevvo keys set <provider> [--json]
  cevvo keys rm <provider> [--json]
  cevvo sandbox create [--cpu 2] [--mem 4] [--provider P] [--timeout 30] [--image IMG] [--need CAP] [--json]
  cevvo sandbox exec <id> -- <command...> [--json]
  cevvo sandbox ls [--json]
  cevvo sandbox stop <id> [--json]
  cevvo gpu launch --chip CHIP [--count 1] [--spot] [--provider P] [--region R] [--ssh-key PATH] [--image IMG] [--name NAME] [--yes] [--json]
  cevvo gpu ls [--json]
  cevvo gpu ssh <id> [--json]
  cevvo gpu stop <id> [--json]

Alias: cvo"""


@dataclass
class _ParsedArgs:
    positionals: list[str]
    flags: dict[str, list[str]]
    bool_flags: set[str]
    json: bool
    help: bool
    after_dash: list[str]


def _parse_args(argv: Sequence[str]) -> _ParsedArgs:
    positionals: list[str] = []
    flags: dict[str, list[str]] = {}
    bool_flags: set[str] = set()
    after_dash: list[str] = []
    as_json = False
    show_help = False
    i = 0
    total = len(argv)

    while i < total:
        token = argv[i]
        if token == "--":
            after_dash.extend(argv[i + 1 :])
            break
        if token == "--json":
            as_json = True
            i += 1
            continue
        if token in ("--help", "-h"):
            show_help = True
            i += 1
            continue
        if token == "-y":
            bool_flags.add("yes")
            i += 1
            continue
        if token.startswith("--"):
            eq = token.find("=")
            if eq == -1 and token[2:] in _BOOLEAN_FLAGS:
                bool_flags.add(token[2:])
                i += 1
                continue
            if eq != -1:
                key = token[2:eq]
                value = token[eq + 1 :]
            else:
                key = token[2:]
                nxt = argv[i + 1] if i + 1 < total else None
                if nxt is None or nxt == "--" or nxt.startswith("--"):
                    raise ValueError(f'Flag "--{key}" requires a value.')
                value = nxt
                i += 1
            flags.setdefault(key, []).append(value)
            i += 1
            continue
        positionals.append(token)
        i += 1

    return _ParsedArgs(
        positionals=positionals,
        flags=flags,
        bool_flags=bool_flags,
        json=as_json,
        help=show_help,
        after_dash=after_dash,
    )


def _assert_allowed_flags(
    parsed: _ParsedArgs,
    allowed: Sequence[str],
    allowed_bool: Sequence[str] = (),
) -> None:
    allowed_set = set(allowed)
    allowed_bool_set = set(allowed_bool)
    for key in parsed.flags:
        if key not in allowed_set:
            raise ValueError(f'Unknown flag "--{key}".')
    for key in parsed.bool_flags:
        if key not in allowed_bool_set:
            raise ValueError(f'Unknown flag "--{key}".')


def _last_flag(flags: Mapping[str, list[str]], name: str) -> str | None:
    values = flags.get(name)
    return values[-1] if values else None


def _parse_number_flag(flags: Mapping[str, list[str]], name: str) -> int | float | None:
    raw = _last_flag(flags, name)
    if raw is None:
        return None
    stripped = raw.strip()
    if not stripped:
        raise ValueError(f'Flag "--{name}" must be a valid number.')
    try:
        value = float(stripped)
    except ValueError:
        raise ValueError(f'Flag "--{name}" must be a valid number.') from None
    if not math.isfinite(value):
        raise ValueError(f'Flag "--{name}" must be a valid number.')
    return clean_number(value)


def _format_table(headers: Sequence[str], rows: Sequence[Sequence[str]]) -> str:
    widths = [
        max(len(header), *(len(row[col]) if col < len(row) else 0 for row in rows))
        if rows
        else len(header)
        for col, header in enumerate(headers)
    ]

    def _render(cols: Sequence[str]) -> str:
        return "  ".join(col.ljust(widths[idx]) for idx, col in enumerate(cols)).rstrip()

    lines = [_render(headers), "  ".join("-" * w for w in widths), *(_render(row) for row in rows)]
    return "\n".join(lines)


def _print_json(value: Any, stream: TextIO) -> None:
    stream.write(f"{json.dumps(value, indent=2)}\n")


def _print_key_value_record(record: Mapping[str, Any], stream: TextIO) -> None:
    rows: list[list[str]] = []
    for key, value in record.items():
        if isinstance(value, list):
            rows.append([str(key), f"{len(value)} item(s)"])
        elif isinstance(value, dict):
            rows.append([str(key), json.dumps(value, separators=(",", ":"))])
        elif value is None:
            rows.append([str(key), "-"])
        elif isinstance(value, bool):
            rows.append([str(key), "true" if value else "false"])
        else:
            rows.append([str(key), str(value)])
    stream.write(f"{_format_table(['FIELD', 'VALUE'], rows)}\n")


def _collect_prompt_values(
    prompts: Sequence[tuple[str, bool]],
    stdin: TextIO,
    stderr: TextIO,
) -> dict[str, str]:
    values: dict[str, str] = {}
    if not stdin.isatty():
        lines = [line.strip() for line in re.split(r"\r?\n", stdin.read())]
        for idx, (env_name, _) in enumerate(prompts):
            line = lines[idx] if idx < len(lines) else ""
            if line:
                values[env_name] = line
        return values

    for env_name, optional in prompts:
        suffix = " (optional, press Enter to skip)" if optional else ""
        try:
            answer = getpass.getpass(f"{env_name}{suffix}: ", stream=stderr).strip()
        except (KeyboardInterrupt, EOFError):
            stderr.write("\n")
            raise RuntimeError("Input cancelled.") from None
        if answer:
            values[env_name] = answer
    return values


def _read_ssh_public_key_file(raw_path: str) -> str:
    home = (os.environ.get("HOME") or "").strip() or (os.environ.get("USERPROFILE") or "").strip() or str(Path.home())
    expanded = str(Path(home) / raw_path[2:]) if raw_path.startswith("~/") else raw_path
    resolved = str(Path(expanded).resolve())
    try:
        content = Path(resolved).read_text(encoding="utf-8").strip()
    except OSError:
        raise RuntimeError(f"Could not read SSH public key file at {resolved}.") from None
    if not content:
        raise RuntimeError(f"SSH public key file at {resolved} is empty.")
    assert_public_ssh_key(content)
    return content


def _handle_prices(parsed: _ParsedArgs, cv: Cevvo, stdout: TextIO) -> None:
    sub = parsed.positionals[1] if len(parsed.positionals) > 1 else None
    if sub == "sandboxes":
        _assert_allowed_flags(parsed, ("kind", "max", "limit"))
        kind = _last_flag(parsed.flags, "kind")
        max_usd = _parse_number_flag(parsed.flags, "max")
        limit = _parse_number_flag(parsed.flags, "limit")
        items = cv.prices.sandboxes(kind=kind, max=max_usd, limit=limit)
        if parsed.json:
            _print_json(items, stdout)
            return
        if not items:
            stdout.write("No matching sandboxes found.\n")
            return
        rows = [
            [
                s["slug"],
                s["name"],
                s["category"],
                format_usd(s.get("ref_2cpu_4gib_hour_usd")),
                format_usd(s.get("cpu_usd_per_vcpu_hour")),
                format_usd(s.get("ram_usd_per_gib_hour")),
                s["pricing_model"],
            ]
            for s in items
        ]
        table = _format_table(
            ["SLUG", "NAME", "CATEGORY", "2CPU/4GIB/H", "VCPU/H", "GIB/H", "MODEL"], rows
        )
        stdout.write(f"{table}\n")
        return

    if sub == "gpus":
        _assert_allowed_flags(parsed, ())
        chip = parsed.positionals[2] if len(parsed.positionals) > 2 else None
        if chip:
            detail = cv.prices.gpu(chip)
            if parsed.json:
                _print_json(detail, stdout)
                return
            offers = detail.get("offers")
            if isinstance(offers, list) and offers:
                rows = [
                    [
                        str(offer.get("cloud") or offer.get("provider") or "-"),
                        format_usd(offer["on_demand_usd"] if is_number(offer.get("on_demand_usd")) else None),
                        format_usd(offer["spot_usd"] if is_number(offer.get("spot_usd")) else None),
                    ]
                    for offer in offers
                ]
                stdout.write(f"{_format_table(['CLOUD', 'ON-DEMAND/H', 'SPOT/H'], rows)}\n")
                return
            _print_key_value_record(detail, stdout)
            return
        chips = cv.prices.gpus()
        if parsed.json:
            _print_json(chips, stdout)
            return
        rows = [
            [
                g["slug"],
                g["name"],
                g["memory"],
                str(g["clouds"]),
                (
                    f"{format_usd(g['on_demand_low_usd'])} ({g['on_demand_low_cloud'] or '-'})"
                    if g["on_demand_low_usd"] is not None
                    else "-"
                ),
                (
                    f"{format_usd(g['spot_low_usd'])} ({g['spot_low_cloud'] or '-'})"
                    if g["spot_low_usd"] is not None
                    else "-"
                ),
            ]
            for g in chips
        ]
        table = _format_table(
            ["SLUG", "CHIP", "MEMORY", "CLOUDS", "ON-DEMAND LOW", "SPOT LOW"], rows
        )
        stdout.write(f"{table}\n")
        return

    if sub == "models":
        _assert_allowed_flags(parsed, ("maker", "limit"))
        slug = parsed.positionals[2] if len(parsed.positionals) > 2 else None
        if slug:
            detail = cv.prices.model(slug)
            if parsed.json:
                _print_json(detail, stdout)
                return
            _print_key_value_record(detail, stdout)
            return
        maker = _last_flag(parsed.flags, "maker")
        limit = _parse_number_flag(parsed.flags, "limit")
        models = cv.prices.models(maker=maker, limit=limit)
        if parsed.json:
            _print_json(models, stdout)
            return
        if not models:
            stdout.write("No matching models found.\n")
            return
        rows = [
            [
                m["slug"],
                m["maker"],
                str(m["hosts"]),
                format_usd(m.get("input_low_usd")),
                format_usd(m.get("output_at_low_usd")),
                m.get("low_host") or "-",
            ]
            for m in models
        ]
        table = _format_table(
            ["SLUG", "MAKER", "HOSTS", "INPUT/1M", "OUTPUT/1M", "LOW HOST"], rows
        )
        stdout.write(f"{table}\n")
        return

    raise ValueError('Specify a price target: "sandboxes", "gpus", or "models".')


def _handle_providers(parsed: _ParsedArgs, cv: Cevvo, stdout: TextIO) -> None:
    _assert_allowed_flags(parsed, ())
    statuses = cv.providers()
    if parsed.json:
        _print_json([s.to_dict() for s in statuses], stdout)
        return
    rows = [
        [
            status.provider,
            status.kind,
            f"configured ({status.source})" if status.configured else "no key",
            ", ".join([*status.variables, *(f"{v}?" for v in status.optional_variables)]),
        ]
        for status in statuses
    ]
    stdout.write(f"{_format_table(['PROVIDER', 'KIND', 'STATUS', 'VARIABLES'], rows)}\n")


def _handle_keys(parsed: _ParsedArgs, stdin: TextIO, stdout: TextIO, stderr: TextIO) -> None:
    _assert_allowed_flags(parsed, ())
    action = parsed.positionals[1] if len(parsed.positionals) > 1 else None
    provider = parsed.positionals[2] if len(parsed.positionals) > 2 else None
    config_path = default_config_path(os.environ)

    if action == "set":
        if not provider:
            raise ValueError('Specify a provider name, for example "cevvo keys set e2b".')
        spec = get_provider_spec(provider)
        prompts = [(name, False) for name in spec.required_env] + [
            (name, True) for name in spec.optional_env
        ]
        values = _collect_prompt_values(prompts, stdin, stderr)
        result = set_provider_keys(spec.id, values, config_path)
        if parsed.json:
            _print_json(
                {
                    "provider": result.provider,
                    "savedVariables": result.saved_variables,
                    "configPath": config_path,
                },
                stdout,
            )
            return
        stdout.write(
            f"Saved {', '.join(result.saved_variables)} for {result.provider} in {config_path} (mode 0600).\n"
        )
        return

    if action == "rm":
        if not provider:
            raise ValueError('Specify a provider name, for example "cevvo keys rm e2b".')
        rm_result = remove_provider_keys(provider, config_path)
        if parsed.json:
            _print_json(rm_result.to_dict(), stdout)
            return
        if not rm_result.removed:
            stdout.write(f"No saved key found for {rm_result.provider}.\n")
            return
        stdout.write(
            f"Removed {', '.join(rm_result.removed_variables)} for {rm_result.provider}.\n"
        )
        return

    raise ValueError('Specify a keys action: "set <provider>" or "rm <provider>".')


def _handle_sandbox(parsed: _ParsedArgs, cv: Cevvo, stdout: TextIO, stderr: TextIO) -> int:
    action = parsed.positionals[1] if len(parsed.positionals) > 1 else None

    if action == "create":
        _assert_allowed_flags(parsed, ("cpu", "mem", "provider", "timeout", "image", "need", "needs"))
        vcpu = _parse_number_flag(parsed.flags, "cpu")
        memory_gib = _parse_number_flag(parsed.flags, "mem")
        timeout_minutes = _parse_number_flag(parsed.flags, "timeout")
        provider = _last_flag(parsed.flags, "provider")
        image = _last_flag(parsed.flags, "image")
        raw_needs = list(parsed.flags.get("need", ()))
        for item in parsed.flags.get("needs", ()):
            raw_needs.extend(item.split(","))
        needs = [item.strip() for item in raw_needs if item.strip()]

        kwargs: dict[str, Any] = {
            "timeout_minutes": timeout_minutes,
            "provider": provider,
            "image": image,
            "needs": needs,
        }
        if vcpu is not None:
            kwargs["vcpu"] = vcpu
        if memory_gib is not None:
            kwargs["memory_gib"] = memory_gib
        sandbox = cv.sandboxes.create(**kwargs)
        if parsed.json:
            _print_json(sandbox.to_dict(), stdout)
            return 0
        stdout.write(
            f"Created {sandbox.id} on {sandbox.provider} ({format_usd(sandbox.usd_per_hour)}/h).\n"
        )
        if sandbox.route and sandbox.route.candidates:
            rows = [
                [
                    c.provider,
                    f"{clean_number(c.billed_vcpu)} vCPU / {clean_number(c.billed_memory_gib)} GiB",
                    format_usd(c.usd_per_hour),
                    c.status,
                    c.reason or "",
                ]
                for c in sandbox.route.candidates
            ]
            stdout.write(
                f"{_format_table(['PROVIDER', 'SIZE', 'USD/H', 'STATUS', 'NOTE'], rows)}\n"
            )
        return 0

    if action == "exec":
        _assert_allowed_flags(parsed, ("cwd", "timeout"))
        sandbox_id = parsed.positionals[2] if len(parsed.positionals) > 2 else None
        if not sandbox_id:
            raise ValueError(
                'Specify a sandbox id, for example "cevvo sandbox exec e2b:id -- ls".'
            )
        command_parts = parsed.after_dash if parsed.after_dash else parsed.positionals[3:]
        command = " ".join(command_parts).strip()
        if not command:
            raise ValueError(
                'Specify a command to run, for example "cevvo sandbox exec e2b:id -- ls".'
            )
        cwd = _last_flag(parsed.flags, "cwd")
        timeout_seconds = _parse_number_flag(parsed.flags, "timeout")
        sandbox = cv.sandboxes.get(sandbox_id)
        result = sandbox.exec(command, cwd=cwd, timeout_seconds=timeout_seconds)
        if parsed.json:
            _print_json(result.to_dict(), stdout)
            return 0
        if result.stdout:
            stdout.write(result.stdout)
        if result.stderr:
            stderr.write(result.stderr)
        return result.exit_code

    if action == "ls":
        _assert_allowed_flags(parsed, ())
        items = cv.sandboxes.list()
        if parsed.json:
            _print_json([item.to_dict() for item in items], stdout)
            return 0
        if not items:
            stdout.write("No running sandboxes found.\n")
            return 0
        rows = [
            [
                item.id,
                item.provider,
                item.status,
                (
                    f"{clean_number(item.vcpu)} vCPU / {clean_number(item.memory_gib)} GiB"
                    if item.vcpu is not None and item.memory_gib is not None
                    else "-"
                ),
                format_usd(item.usd_per_hour),
                item.image or "-",
            ]
            for item in items
        ]
        stdout.write(
            f"{_format_table(['ID', 'PROVIDER', 'STATUS', 'SIZE', 'USD/H', 'IMAGE'], rows)}\n"
        )
        return 0

    if action == "stop":
        _assert_allowed_flags(parsed, ())
        sandbox_id = parsed.positionals[2] if len(parsed.positionals) > 2 else None
        if not sandbox_id:
            raise ValueError('Specify a sandbox id, for example "cevvo sandbox stop e2b:id".')
        cv.sandboxes.stop(sandbox_id)
        if parsed.json:
            _print_json({"id": sandbox_id, "stopped": True}, stdout)
            return 0
        stdout.write(f"Stopped {sandbox_id}.\n")
        return 0

    raise ValueError('Specify a sandbox action: "create", "exec", "ls", or "stop".')


def _handle_gpu(parsed: _ParsedArgs, cv: Cevvo, stdin: TextIO, stdout: TextIO, stderr: TextIO) -> None:
    action = parsed.positionals[1] if len(parsed.positionals) > 1 else None

    if action == "launch":
        _assert_allowed_flags(
            parsed,
            ("chip", "count", "provider", "region", "ssh-key", "image", "name"),
            ("spot", "yes"),
        )
        raw_chip = _last_flag(parsed.flags, "chip")
        chip = raw_chip.strip() if raw_chip else ""
        if not chip:
            raise ValueError('Specify a GPU chip, for example "cevvo gpu launch --chip h100-sxm".')
        count = _parse_number_flag(parsed.flags, "count")
        pricing: GpuPricingMode = "spot" if "spot" in parsed.bool_flags else "on-demand"
        auto_yes = "yes" in parsed.bool_flags
        provider = _last_flag(parsed.flags, "provider")
        region = _last_flag(parsed.flags, "region")
        image = _last_flag(parsed.flags, "image")
        name = _last_flag(parsed.flags, "name")
        ssh_key_path = _last_flag(parsed.flags, "ssh-key")
        ssh_public_key = _read_ssh_public_key_file(ssh_key_path) if ssh_key_path else None
        prompt_stream = stderr if parsed.json else stdout

        def _on_notice(message: str) -> None:
            stderr.write(f"{message}\n")
            stderr.flush()

        def _confirm(plan: GpuLaunchPlan) -> bool:
            price_label = (
                f"{format_usd(plan.usd_per_hour)}/hr"
                if plan.usd_per_hour is not None
                else "unknown hourly price"
            )
            region_note = f" in {plan.region}" if plan.region else ""
            if not parsed.json or not auto_yes:
                prompt_stream.write(
                    f"Chosen cloud: {plan.provider} ({plan.count}x {plan.chip}, {plan.pricing}{region_note}) at {price_label}.\n"
                )
                prompt_stream.flush()
            if auto_yes:
                return True
            prompt = (
                f"Launch for {format_usd(plan.usd_per_hour)}/hr? [y/N] "
                if plan.usd_per_hour is not None
                else "Launch with unknown hourly price? [y/N] "
            )
            prompt_stream.write(prompt)
            prompt_stream.flush()
            try:
                line = stdin.readline()
            except KeyboardInterrupt:
                return False
            return bool(_YES_RE.match(line.strip()))

        kwargs: dict[str, Any] = {
            "chip": chip,
            "pricing": pricing,
            "provider": provider,
            "region": region,
            "image": image,
            "name": name,
            "ssh_public_key": ssh_public_key,
            "on_notice": _on_notice,
            "confirm": _confirm,
        }
        if count is not None:
            kwargs["count"] = count
        gpu = cv.gpus.launch(**kwargs)
        if parsed.json:
            _print_json(gpu.to_dict(), stdout)
            return
        gpu_label = f"{gpu.count if gpu.count is not None else (count if count is not None else 1)}x {gpu.chip or chip}"
        stdout.write(
            f"Launched {gpu.id} on {gpu.provider} ({gpu_label}, {format_usd(gpu.usd_per_hour)}/hr, status: {gpu.status}).\n"
        )
        if gpu.ssh is not None:
            stdout.write(f"SSH: {gpu.ssh.command}\n")
        if gpu.route and gpu.route.candidates:
            rows = [
                [
                    c.provider,
                    f"{c.count}x {c.chip} ({c.pricing})",
                    format_usd(c.usd_per_hour),
                    c.status,
                    c.reason or "",
                ]
                for c in gpu.route.candidates
            ]
            stdout.write(
                f"{_format_table(['PROVIDER', 'GPU', 'USD/H', 'STATUS', 'NOTE'], rows)}\n"
            )
        return

    if action == "ls":
        _assert_allowed_flags(parsed, ())
        items = cv.gpus.list()
        if parsed.json:
            _print_json([item.to_dict() for item in items], stdout)
            return
        if not items:
            stdout.write("No GPU machines found.\n")
            return
        rows = [
            [
                item.id,
                item.provider,
                item.status,
                f"{item.count}x {item.chip}" if item.count is not None and item.chip else (item.chip or "-"),
                format_usd(item.usd_per_hour),
                item.region or "-",
                item.ssh.command if item.ssh is not None else "-",
            ]
            for item in items
        ]
        stdout.write(
            f"{_format_table(['ID', 'PROVIDER', 'STATUS', 'GPU', 'USD/H', 'REGION', 'SSH'], rows)}\n"
        )
        return

    if action == "ssh":
        _assert_allowed_flags(parsed, ())
        gpu_id = parsed.positionals[2] if len(parsed.positionals) > 2 else None
        if not gpu_id:
            raise ValueError('Specify a GPU id, for example "cevvo gpu ssh runpod:id".')
        gpu = cv.gpus.get(gpu_id)
        if gpu.ssh is None:
            raise RuntimeError(
                f"SSH details are not ready yet for {gpu.id} (status: {gpu.status})."
            )
        if parsed.json:
            _print_json(
                {"id": gpu.id, "provider": gpu.provider, "status": gpu.status, **gpu.ssh.to_dict()},
                stdout,
            )
            return
        stdout.write(f"{gpu.ssh.command}\n")
        return

    if action == "stop":
        _assert_allowed_flags(parsed, ())
        gpu_id = parsed.positionals[2] if len(parsed.positionals) > 2 else None
        if not gpu_id:
            raise ValueError('Specify a GPU id, for example "cevvo gpu stop runpod:id".')
        cv.gpus.stop(gpu_id)
        if parsed.json:
            _print_json({"id": gpu_id, "stopped": True}, stdout)
            return
        stdout.write(f"Stopped {gpu_id}.\n")
        return

    raise ValueError('Specify a gpu action: "launch", "ls", "ssh", or "stop".')


def run(
    argv: Sequence[str],
    *,
    stdin: TextIO | None = None,
    stdout: TextIO | None = None,
    stderr: TextIO | None = None,
    client_factory: type[Cevvo] = Cevvo,
) -> int:
    """Execute CLI arguments and return a POSIX exit status code."""
    in_stream = sys.stdin if stdin is None else stdin
    out_stream = sys.stdout if stdout is None else stdout
    err_stream = sys.stderr if stderr is None else stderr
    try:
        parsed = _parse_args(argv)
        command = parsed.positionals[0] if parsed.positionals else None
        if parsed.help or not command or command == "help":
            out_stream.write(f"{HELP_TEXT}\n")
            return 0
        if command == "keys":
            _handle_keys(parsed, in_stream, out_stream, err_stream)
            return 0
        with client_factory() as cv:
            if command == "prices":
                _handle_prices(parsed, cv, out_stream)
                return 0
            if command == "providers":
                _handle_providers(parsed, cv, out_stream)
                return 0
            if command == "sandbox":
                return _handle_sandbox(parsed, cv, out_stream, err_stream)
            if command == "gpu":
                _handle_gpu(parsed, cv, in_stream, out_stream, err_stream)
                return 0
        raise ValueError(f'Unknown command "{command}". Run "cevvo --help" for usage.')
    except Exception as err:
        redact = create_redactor(collect_known_secrets(os.environ))
        line = _WHITESPACE_RE.sub(" ", sanitize_message(err, redact)).strip()
        sentence = line if _TERMINAL_PUNCT_RE.search(line) else f"{line}."
        err_stream.write(f"{sentence}\n")
        return 1


def main(argv: Sequence[str] | None = None) -> int:
    """Console entry point for cevvo and cvo."""
    return run(sys.argv[1:] if argv is None else argv)


if __name__ == "__main__":
    raise SystemExit(main())
