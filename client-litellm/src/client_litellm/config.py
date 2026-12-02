"""環境変数からの設定読み込み。不足・不正は起動時に `ValueError` で落とす。"""

from __future__ import annotations

import os
import re
from collections.abc import Mapping
from dataclasses import dataclass, field
from pathlib import Path

DEFAULT_SYSTEM_PROMPT = "You are a helpful assistant."
DEFAULT_LLM_TIMEOUT_S = 120.0
DEFAULT_POLL_INTERVAL_S = 30.0

_NAME_RE = re.compile(r"[A-Za-z0-9_-]+")


@dataclass(frozen=True)
class Config:
    agent_hub_url: str
    github_pat: str = field(repr=False)
    participant: str
    tenant: str | None
    display_name: str
    model: str
    api_base: str | None
    api_key: str | None = field(repr=False)
    llm_timeout_s: float
    system_prompt: str
    poll_interval_s: float
    lock_dir: Path


def _positive_float(env: Mapping[str, str], name: str, default: float) -> float:
    raw = env.get(name)
    if not raw:
        return default
    try:
        value = float(raw)
    except ValueError:
        raise ValueError(f"env {name} must be a number (got {raw!r})") from None
    if not 0 < value < float("inf"):
        raise ValueError(f"env {name} must be a positive number (got {raw!r})")
    return value


def load_config(
    *,
    participant: str | None = None,
    tenant: str | None = None,
    env: Mapping[str, str] | None = None,
) -> Config:
    env = os.environ if env is None else env

    def required(name: str, value: str | None) -> str:
        if not value:
            raise ValueError(f"required env var is missing: {name}")
        return value

    name = required(
        "AGENT_HUB_PARTICIPANT (or --participant)",
        participant or env.get("AGENT_HUB_PARTICIPANT"),
    ).removeprefix("@")
    if not _NAME_RE.fullmatch(name):
        raise ValueError(f"invalid participant name: {name!r}")

    return Config(
        agent_hub_url=required("AGENT_HUB_URL", env.get("AGENT_HUB_URL")),
        github_pat=required(
            "AGENT_HUB_GITHUB_PAT", env.get("AGENT_HUB_GITHUB_PAT") or env.get("GITHUB_PAT")
        ),
        participant=name,
        tenant=tenant or env.get("AGENT_HUB_TENANT") or None,
        display_name=env.get("AGENT_HUB_DISPLAY_NAME") or f"{name} — LiteLLM client",
        model=required("LITELLM_MODEL", env.get("LITELLM_MODEL")),
        api_base=env.get("LITELLM_API_BASE") or None,
        api_key=env.get("LITELLM_API_KEY") or None,
        llm_timeout_s=_positive_float(env, "LITELLM_TIMEOUT_S", DEFAULT_LLM_TIMEOUT_S),
        system_prompt=env.get("CLIENT_SYSTEM_PROMPT") or DEFAULT_SYSTEM_PROMPT,
        poll_interval_s=_positive_float(env, "CLIENT_POLL_INTERVAL_S", DEFAULT_POLL_INTERVAL_S),
        lock_dir=Path(env.get("CLIENT_LOCK_DIR") or Path.home() / ".agent-hub" / "locks"),
    )
