"""CLI entrypoint と常駐ループ。

外側の長命 session は inbox の push を待つだけで、便の処理は Handler が one-shot session で行う。
SDK の `hub.inbox()` は使わない: 一度渡した ID を session 中は再び渡さないので、
送信に失敗して未読に残した便が reconnect まで再処理されない。
"""

from __future__ import annotations

import argparse
import logging
import sys
from functools import partial

import anyio
from agent_hub_sdk import AgentHub, HubSession

from client_litellm import __version__
from client_litellm.config import Config, load_config
from client_litellm.handler import Handler
from client_litellm.llm import complete
from client_litellm.lock import AlreadyRunningError, single_instance

logger = logging.getLogger("client_litellm")

# server はこの値の prefix から peer mode を stateless と決める (agent-hub#276)。
CLIENT_TYPE = "agent-hub-client/litellm"

_HEARTBEAT_INTERVAL_S = 60.0
_HEARTBEAT_TIMEOUT_S = 30.0
_RECONNECT_BACKOFF_S = 5.0


async def serve(hub: HubSession, handler: Handler, poll_interval_s: float) -> None:
    """起動時、push のたび、一定間隔ごとに drain する。session が死んだら例外で抜ける。"""
    # 容量 1: 処理中に何件 push が来ても、次の 1 巡にまとまる。
    wake_send, wake_recv = anyio.create_memory_object_stream[None](max_buffer_size=1)

    async def push_loop() -> None:
        async for _uri in hub.inbox_pushes():
            try:
                wake_send.send_nowait(None)
            except anyio.WouldBlock:
                pass
        raise ConnectionError("inbox push stream closed")

    async def heartbeat_loop() -> None:
        while True:
            await anyio.sleep(_HEARTBEAT_INTERVAL_S)
            with anyio.fail_after(_HEARTBEAT_TIMEOUT_S):
                await hub.heartbeat()

    await hub.subscribe_inbox()
    with wake_send, wake_recv:
        async with anyio.create_task_group() as tg:
            tg.start_soon(push_loop)
            tg.start_soon(heartbeat_loop)
            while True:
                try:
                    await handler.drain(hub)
                except Exception:
                    logger.exception("batch failed; unread messages stay on the hub")
                # push が届かなくても (推論ホストの復帰待ち、SSE の無言切断) 再試行する。
                with anyio.move_on_after(poll_interval_s):
                    await wake_recv.receive()


async def run(config: Config) -> None:
    handler = Handler(f"@{config.participant}", partial(complete, config))
    while True:
        try:
            async with AgentHub.connect(
                participant=config.participant,
                tenant=config.tenant,
                display_name=config.display_name,
                url=config.agent_hub_url,
                pat=config.github_pat,
                client_type=CLIENT_TYPE,
            ) as hub:
                logger.info("connected as @%s (model=%s)", config.participant, config.model)
                await serve(hub, handler, config.poll_interval_s)
        except Exception:
            logger.exception("hub session ended; reconnecting in %.0fs", _RECONNECT_BACKOFF_S)
        await anyio.sleep(_RECONNECT_BACKOFF_S)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(
        prog="agent-hub-client-litellm",
        description="Stateless agent-hub client backed by any LiteLLM model.",
    )
    parser.add_argument("--version", action="version", version=f"%(prog)s {__version__}")
    parser.add_argument("--participant", help="handle (@ なし)。env AGENT_HUB_PARTICIPANT")
    parser.add_argument("--tenant", help="tenant 名。env AGENT_HUB_TENANT")
    args = parser.parse_args(argv)

    logging.basicConfig(
        level=logging.INFO,
        format="%(asctime)s [%(levelname)s] %(name)s: %(message)s",
        stream=sys.stderr,
    )
    try:
        config = load_config(participant=args.participant, tenant=args.tenant)
        with single_instance(config):
            anyio.run(run, config)
    except (ValueError, AlreadyRunningError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2
    except KeyboardInterrupt:
        return 130
    return 0
