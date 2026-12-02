"""同じ host で同じ handle を 2 本動かさないための flock。

別の host で動く 2 本目は防げない (hub 側の claim が必要)。README 参照。
"""

from __future__ import annotations

import fcntl
import hashlib
from collections.abc import Iterator
from contextlib import contextmanager

from client_litellm.config import Config


class AlreadyRunningError(RuntimeError):
    pass


@contextmanager
def single_instance(config: Config) -> Iterator[None]:
    key = f"{config.agent_hub_url}\0{config.tenant or ''}\0{config.participant}"
    digest = hashlib.sha256(key.encode()).hexdigest()[:12]
    config.lock_dir.mkdir(parents=True, exist_ok=True)
    path = config.lock_dir / f"client-litellm-{config.participant}-{digest}.lock"
    with path.open("a") as f:
        try:
            fcntl.flock(f, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise AlreadyRunningError(
                f"@{config.participant} is already running on this host (lock: {path})"
            ) from None
        yield
