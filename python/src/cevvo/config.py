"""Credential loading, mode-0600 config persistence, and local state storage."""

from __future__ import annotations

from collections.abc import Mapping
from dataclasses import dataclass
import json
import os
from pathlib import Path
import secrets as py_secrets
from typing import Any

from .types import (
    CredentialSource,
    ProviderKeyInput,
    ProviderKeyValues,
    ProviderName,
    ProviderSpec,
    ProviderStatus,
)

PROVIDERS: tuple[ProviderSpec, ...] = (
    ProviderSpec(
        id="e2b",
        label="E2B",
        kind="sandbox",
        phase=1,
        required_env=("E2B_API_KEY",),
        optional_env=("E2B_DOMAIN",),
        secret_env=("E2B_API_KEY",),
    ),
    ProviderSpec(
        id="daytona",
        label="Daytona",
        kind="sandbox",
        phase=1,
        required_env=("DAYTONA_API_KEY",),
        optional_env=("DAYTONA_API_URL",),
        secret_env=("DAYTONA_API_KEY",),
    ),
    ProviderSpec(
        id="modal",
        label="Modal",
        kind="sandbox",
        phase=1,
        required_env=("MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET"),
        optional_env=(),
        secret_env=("MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET"),
    ),
    ProviderSpec(
        id="runpod",
        label="RunPod",
        kind="gpu",
        phase=2,
        required_env=("RUNPOD_API_KEY",),
        optional_env=(),
        secret_env=("RUNPOD_API_KEY",),
    ),
    ProviderSpec(
        id="lambda",
        label="Lambda",
        kind="gpu",
        phase=2,
        required_env=("LAMBDA_API_KEY",),
        optional_env=(),
        secret_env=("LAMBDA_API_KEY",),
    ),
    ProviderSpec(
        id="vast",
        label="Vast.ai",
        kind="gpu",
        phase=2,
        required_env=("VAST_API_KEY",),
        optional_env=(),
        secret_env=("VAST_API_KEY",),
    ),
    ProviderSpec(
        id="cevvo",
        label="Cevvo",
        kind="prices",
        phase=1,
        required_env=("CEVVO_API_KEY",),
        optional_env=(),
        secret_env=("CEVVO_API_KEY",),
    ),
)

_PROVIDER_MAP: dict[str, ProviderSpec] = {spec.id: spec for spec in PROVIDERS}


def get_provider_spec(name: str) -> ProviderSpec:
    """Return metadata for a known provider id or raise ValueError."""
    key = name.strip().lower()
    spec = _PROVIDER_MAP.get(key)
    if spec is None:
        allowed = ", ".join(p.id for p in PROVIDERS)
        raise ValueError(f'Unknown provider "{name}". Valid providers: {allowed}.')
    return spec


def _resolve_home_dir(env: Mapping[str, str | None] | None = None) -> Path:
    if env is not None:
        raw_home = (env.get("HOME") or "").strip() or (env.get("USERPROFILE") or "").strip()
        if raw_home:
            return Path(raw_home)
    return Path.home()


def default_config_path(env: Mapping[str, str | None] | None = None) -> str:
    """Return the path to ~/.cevvo/config.json honoring HOME/USERPROFILE in env."""
    return str(_resolve_home_dir(env) / ".cevvo" / "config.json")


def default_state_path(env: Mapping[str, str | None] | None = None) -> str:
    """Return the path to ~/.cevvo/state.json honoring HOME/USERPROFILE in env."""
    return str(_resolve_home_dir(env) / ".cevvo" / "state.json")


def _write_restricted_json(file_path: str | os.PathLike[str], data: Any) -> None:
    target = Path(file_path)
    parent = target.parent
    parent.mkdir(parents=True, mode=0o700, exist_ok=True)
    try:
        os.chmod(parent, 0o700)
    except OSError:
        pass

    tmp_path = parent / f".{target.name}.{py_secrets.token_hex(6)}.tmp"
    payload = f"{json.dumps(data, indent=2)}\n".encode("utf-8")
    fd: int | None = None
    try:
        flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL
        fd = os.open(tmp_path, flags, 0o600)
        with os.fdopen(fd, "wb") as handle:
            fd = None
            handle.write(payload)
        os.chmod(tmp_path, 0o600)
        os.replace(tmp_path, target)
        os.chmod(target, 0o600)
    except BaseException:
        if fd is not None:
            try:
                os.close(fd)
            except OSError:
                pass
        try:
            tmp_path.unlink(missing_ok=True)
        except OSError:
            pass
        raise


def read_config_file(config_path: str | os.PathLike[str]) -> dict[str, str]:
    """Read string key-value pairs from config.json; missing file yields an empty dict."""
    path_str = str(config_path)
    try:
        raw = Path(config_path).read_text(encoding="utf-8")
    except FileNotFoundError:
        return {}
    except OSError:
        raise RuntimeError(f"Could not read config file at {path_str}.") from None

    try:
        parsed = json.loads(raw)
    except ValueError:
        raise RuntimeError(f"Config file at {path_str} is not valid JSON.") from None

    if not isinstance(parsed, dict):
        raise RuntimeError(f"Config file at {path_str} must contain a JSON object.")

    result: dict[str, str] = {}
    for key, value in parsed.items():
        if isinstance(value, str) and value.strip():
            result[str(key)] = value.strip()
    return result


@dataclass(frozen=True)
class SetKeysResult:
    provider: ProviderName
    saved_variables: list[str]


@dataclass(frozen=True)
class RemoveKeysResult:
    provider: ProviderName
    removed: bool
    removed_variables: list[str]

    def to_dict(self) -> dict[str, Any]:
        return {
            "provider": self.provider,
            "removed": self.removed,
            "removedVariables": list(self.removed_variables),
        }


def set_provider_keys(
    provider: str,
    values: Mapping[str, str | None],
    config_path: str | os.PathLike[str] | None = None,
) -> SetKeysResult:
    """Validate and save credentials for one provider with file mode 0600."""
    target = default_config_path() if config_path is None else config_path
    spec = get_provider_spec(provider)
    allowed = set(spec.required_env) | set(spec.optional_env)
    existing = read_config_file(target)
    saved_variables: list[str] = []

    for env_name, raw_value in values.items():
        if env_name not in allowed:
            raise ValueError(f'Variable "{env_name}" is not valid for provider "{spec.id}".')
        trimmed = raw_value.strip() if isinstance(raw_value, str) else ""
        if trimmed:
            existing[env_name] = trimmed
            saved_variables.append(env_name)

    missing_required = [env_name for env_name in spec.required_env if not existing.get(env_name)]
    if missing_required:
        joined = ", ".join(missing_required)
        raise ValueError(f"Missing required variable(s) for {spec.id}: {joined}.")

    _write_restricted_json(target, existing)
    return SetKeysResult(provider=spec.id, saved_variables=saved_variables)


def remove_provider_keys(
    provider: str,
    config_path: str | os.PathLike[str] | None = None,
) -> RemoveKeysResult:
    """Remove saved credentials for one provider from config.json."""
    target = Path(default_config_path() if config_path is None else config_path)
    spec = get_provider_spec(provider)
    existing = read_config_file(target)
    removed_variables: list[str] = []

    for env_name in (*spec.required_env, *spec.optional_env):
        if env_name in existing:
            del existing[env_name]
            removed_variables.append(env_name)

    if removed_variables or target.exists():
        _write_restricted_json(target, existing)

    return RemoveKeysResult(
        provider=spec.id,
        removed=bool(removed_variables),
        removed_variables=removed_variables,
    )


class LoadedCredentials:
    """Resolved credentials and status metadata with secrets excluded from repr."""

    __slots__ = ("by_provider", "statuses", "secrets")

    def __init__(
        self,
        by_provider: dict[str, ProviderKeyValues],
        statuses: list[ProviderStatus],
        secrets: list[str],
    ) -> None:
        self.by_provider = by_provider
        self.statuses = statuses
        self.secrets = secrets

    def __repr__(self) -> str:
        configured = [s.provider for s in self.statuses if s.configured]
        return f"LoadedCredentials(configured={configured!r})"


def _read_explicit_value(
    spec: ProviderSpec,
    env_name: str,
    api_key: str | None,
    keys: ProviderKeyInput | None,
) -> str | None:
    if spec.id == "cevvo" and env_name == "CEVVO_API_KEY" and api_key and api_key.strip():
        return api_key.strip()
    if not keys:
        return None
    entry = keys.get(spec.id)
    if entry is None:
        return None
    if isinstance(entry, str):
        if len(spec.required_env) == 1 and spec.required_env[0] == env_name and entry.strip():
            return entry.strip()
        return None
    value = entry.get(env_name)
    if isinstance(value, str) and value.strip():
        return value.strip()
    return None


def load_credentials(
    *,
    api_key: str | None = None,
    keys: ProviderKeyInput | None = None,
    env: Mapping[str, str | None] | None = None,
    config_path: str | os.PathLike[str] | None = None,
) -> LoadedCredentials:
    """Load credentials with precedence: explicit options > env > config.json."""
    active_env: Mapping[str, str | None] = os.environ if env is None else env
    resolved_config_path = (
        default_config_path(active_env) if config_path is None else str(config_path)
    )
    file_values = read_config_file(resolved_config_path)

    by_provider: dict[str, ProviderKeyValues] = {}
    statuses: list[ProviderStatus] = []
    secret_set: set[str] = set()

    for spec in PROVIDERS:
        resolved: ProviderKeyValues = {}
        required_sources: set[str] = set()

        for env_name in (*spec.required_env, *spec.optional_env):
            explicit_val = _read_explicit_value(spec, env_name, api_key, keys)
            raw_env = active_env.get(env_name)
            env_val = raw_env.strip() if isinstance(raw_env, str) and raw_env.strip() else None
            raw_file = file_values.get(env_name)
            file_val = raw_file.strip() if isinstance(raw_file, str) and raw_file.strip() else None

            if env_name in spec.secret_env:
                if explicit_val:
                    secret_set.add(explicit_val)
                if env_val:
                    secret_set.add(env_val)
                if file_val:
                    secret_set.add(file_val)

            is_required = env_name in spec.required_env
            if explicit_val:
                resolved[env_name] = explicit_val
                if is_required:
                    required_sources.add("option")
            elif env_val:
                resolved[env_name] = env_val
                if is_required:
                    required_sources.add("env")
            elif file_val:
                resolved[env_name] = file_val
                if is_required:
                    required_sources.add("config")

        configured = all(bool(resolved.get(env_name)) for env_name in spec.required_env)
        source: CredentialSource = "none"
        if configured:
            if required_sources == {"option"}:
                source = "option"
            elif "env" in required_sources and "config" in required_sources:
                source = "env+config"
            elif "env" in required_sources or "option" in required_sources:
                source = "env"
            elif "config" in required_sources:
                source = "config"

        by_provider[spec.id] = resolved
        statuses.append(
            ProviderStatus(
                provider=spec.id,
                label=spec.label,
                kind=spec.kind,
                phase=spec.phase,
                configured=configured,
                source=source,
                variables=list(spec.required_env),
                optional_variables=list(spec.optional_env),
            )
        )

    return LoadedCredentials(by_provider=by_provider, statuses=statuses, secrets=list(secret_set))


def collect_known_secrets(
    env: Mapping[str, str | None] | None = None,
    config_path: str | os.PathLike[str] | None = None,
) -> list[str]:
    """Gather all configured secret values from env and config.json for error redaction."""
    active_env: Mapping[str, str | None] = os.environ if env is None else env
    resolved_config_path = (
        default_config_path(active_env) if config_path is None else str(config_path)
    )
    found: set[str] = set()
    secret_names = {name for spec in PROVIDERS for name in spec.secret_env}
    for name in secret_names:
        val = active_env.get(name)
        if isinstance(val, str) and val.strip():
            found.add(val.strip())
    try:
        file_values = read_config_file(resolved_config_path)
    except RuntimeError:
        file_values = {}
    for name in secret_names:
        val = file_values.get(name)
        if isinstance(val, str) and val.strip():
            found.add(val.strip())
    return list(found)


def _is_valid_state_entry(entry: Any) -> bool:
    return (
        isinstance(entry, dict)
        and isinstance(entry.get("id"), str)
        and isinstance(entry.get("provider"), str)
        and isinstance(entry.get("providerId"), str)
        and isinstance(entry.get("createdAt"), str)
    )


def read_state(state_path: str | os.PathLike[str]) -> dict[str, list[dict[str, Any]]]:
    """Read shared ~/.cevvo/state.json records (same camelCase format as the TypeScript CLI)."""
    try:
        raw = Path(state_path).read_text(encoding="utf-8")
        parsed = json.loads(raw)
    except (OSError, ValueError):
        return {"sandboxes": [], "gpus": []}

    if not isinstance(parsed, dict):
        return {"sandboxes": [], "gpus": []}

    raw_sandboxes = parsed.get("sandboxes")
    raw_gpus = parsed.get("gpus")
    sandboxes = [e for e in raw_sandboxes if _is_valid_state_entry(e)] if isinstance(raw_sandboxes, list) else []
    gpus = [e for e in raw_gpus if _is_valid_state_entry(e)] if isinstance(raw_gpus, list) else []
    return {"sandboxes": sandboxes, "gpus": gpus}


def record_sandbox_state(state_path: str | os.PathLike[str], entry: Mapping[str, Any]) -> None:
    """Insert or replace one sandbox entry in state.json without storing secrets."""
    state = read_state(state_path)
    safe_entry: dict[str, Any] = {
        "id": entry["id"],
        "provider": entry["provider"],
        "providerId": entry["providerId"],
        "createdAt": entry["createdAt"],
    }
    for key in ("vcpu", "memoryGiB", "image", "usdPerHour"):
        if key in entry and (entry[key] is not None or key == "usdPerHour"):
            safe_entry[key] = entry[key]
    next_items = [s for s in state["sandboxes"] if s["id"] != safe_entry["id"]]
    next_items.append(safe_entry)
    _write_restricted_json(state_path, {"sandboxes": next_items, "gpus": state["gpus"]})


def remove_sandbox_state(state_path: str | os.PathLike[str], full_id: str) -> None:
    """Remove a sandbox entry from state.json if present."""
    if not Path(state_path).exists():
        return
    state = read_state(state_path)
    next_items = [s for s in state["sandboxes"] if s["id"] != full_id]
    if len(next_items) != len(state["sandboxes"]):
        _write_restricted_json(state_path, {"sandboxes": next_items, "gpus": state["gpus"]})


def record_gpu_state(state_path: str | os.PathLike[str], entry: Mapping[str, Any]) -> None:
    """Insert or replace one GPU entry in state.json without storing secrets."""
    state = read_state(state_path)
    safe_entry: dict[str, Any] = {
        "id": entry["id"],
        "provider": entry["provider"],
        "providerId": entry["providerId"],
        "createdAt": entry["createdAt"],
    }
    for key in ("chip", "count", "pricing", "region", "image", "usdPerHour", "usdPerGpuHour"):
        if key in entry and (entry[key] is not None or key in ("usdPerHour", "usdPerGpuHour")):
            safe_entry[key] = entry[key]
    next_items = [g for g in state["gpus"] if g["id"] != safe_entry["id"]]
    next_items.append(safe_entry)
    _write_restricted_json(state_path, {"sandboxes": state["sandboxes"], "gpus": next_items})


def remove_gpu_state(state_path: str | os.PathLike[str], full_id: str) -> None:
    """Remove a GPU entry from state.json if present."""
    if not Path(state_path).exists():
        return
    state = read_state(state_path)
    next_items = [g for g in state["gpus"] if g["id"] != full_id]
    if len(next_items) != len(state["gpus"]):
        _write_restricted_json(state_path, {"sandboxes": state["sandboxes"], "gpus": next_items})
