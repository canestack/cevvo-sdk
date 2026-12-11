from __future__ import annotations

import json
import os
from pathlib import Path
from urllib.parse import quote

from cevvo import (
    AsyncCevvo,
    Cevvo,
    load_credentials,
    redact_secrets,
    remove_provider_keys,
    set_provider_keys,
)
from helpers import make_sentinel


def test_set_and_remove_provider_keys_enforce_0600(tmp_path: Path) -> None:
    config_dir = tmp_path / ".cevvo"
    config_path = config_dir / "config.json"
    config_dir.mkdir(mode=0o755)
    config_path.write_text("{}\n", encoding="utf-8")
    os.chmod(config_dir, 0o755)
    os.chmod(config_path, 0o644)

    e2b_val = make_sentinel("e2b-file")
    daytona_val = make_sentinel("daytona-file")

    set_provider_keys("e2b", {"E2B_API_KEY": e2b_val}, config_path)
    set_provider_keys("daytona", {"DAYTONA_API_KEY": daytona_val}, config_path)

    assert (config_path.stat().st_mode & 0o777) == 0o600
    assert (config_dir.stat().st_mode & 0o777) == 0o700

    removed = remove_provider_keys("e2b", config_path)
    assert removed.removed is True
    assert removed.removed_variables == ["E2B_API_KEY"]
    assert (config_path.stat().st_mode & 0o777) == 0o600

    loaded = load_credentials(env={}, config_path=config_path)
    assert "E2B_API_KEY" not in loaded.by_provider["e2b"]
    assert loaded.by_provider["daytona"]["DAYTONA_API_KEY"] == daytona_val


def test_env_overrides_config_and_merges_multi_variable_provider(tmp_path: Path) -> None:
    config_path = tmp_path / ".cevvo" / "config.json"
    file_e2b = make_sentinel("e2b-from-file")
    env_e2b = make_sentinel("e2b-from-env")
    modal_id = make_sentinel("modal-id")
    modal_secret = make_sentinel("modal-secret")

    set_provider_keys("e2b", {"E2B_API_KEY": file_e2b}, config_path)
    set_provider_keys(
        "modal",
        {"MODAL_TOKEN_ID": modal_id, "MODAL_TOKEN_SECRET": modal_secret},
        config_path,
    )

    loaded = load_credentials(
        env={"E2B_API_KEY": env_e2b, "MODAL_TOKEN_ID": modal_id},
        config_path=config_path,
    )
    assert loaded.by_provider["e2b"]["E2B_API_KEY"] == env_e2b
    by_id = {s.provider: s for s in loaded.statuses}
    assert by_id["e2b"].source == "env"
    assert by_id["modal"].configured is True
    assert by_id["modal"].source == "env+config"
    assert file_e2b in loaded.secrets
    assert env_e2b in loaded.secrets

    partial = load_credentials(
        env={"MODAL_TOKEN_ID": modal_id},
        config_path=tmp_path / "missing.json",
    )
    assert next(s for s in partial.statuses if s.provider == "modal").configured is False


def test_keys_never_appear_in_providers_to_dict_repr_or_vars(tmp_path: Path) -> None:
    secret = make_sentinel("never-leak")
    with Cevvo(
        api_key=secret,
        keys={"e2b": secret},
        env={"HOME": str(tmp_path), "DAYTONA_API_KEY": secret},
    ) as cv:
        acv = AsyncCevvo(
            api_key=secret,
            keys={"e2b": secret},
            env={"HOME": str(tmp_path), "DAYTONA_API_KEY": secret},
        )
        serialized = "\n".join(
            [
                json.dumps([s.to_dict() for s in cv.providers()]),
                json.dumps(cv.to_dict()),
                repr(cv),
                str(cv),
                repr(vars(cv)),
                repr(vars(cv.prices)),
                repr(vars(cv.sandboxes)),
                repr(vars(cv.gpus)),
                repr(acv),
                json.dumps(acv.to_dict()),
            ]
        )
        assert secret not in serialized


def test_redact_secrets_handles_raw_and_url_encoded() -> None:
    raw = f"{make_sentinel('enc')}/+?"
    encoded = quote(raw, safe="-_.!~*'()")
    out = redact_secrets(f"raw={raw} enc={encoded}", [raw])
    assert raw not in out
    assert encoded not in out
    assert out == "raw=[REDACTED] enc=[REDACTED]"
