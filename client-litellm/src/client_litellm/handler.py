"""未読の便を 1 巡処理する: get_unread → LLM → send → ack。

ack は返信の send が成功した後にだけ行う (at-least-once)。送れなかった便は未読のまま
hub に残り、次の巡回で再び取れる。
"""

from __future__ import annotations

import logging
from collections.abc import Awaitable, Callable

from agent_hub_sdk import HubSession, IncomingMessage

from client_litellm.llm import InputRejectedError, LLMUnavailableError

logger = logging.getLogger(__name__)

# 自動返信の prefix。各 bridge 共通で、受信側は前方一致で echo と判定する (issue #275)。
AUTO_PREFIX = "(auto) "
_ERROR_PREFIX = f"{AUTO_PREFIX}client-litellm error:"

Completer = Callable[[IncomingMessage], Awaitable[str]]


class Handler:
    """reconnect をまたいで 1 つを使い回す。

    持つのは配送の途中経過だけで、会話の文脈は持たない。プロセスを再起動すると消えるが、
    失われるのは便ではなく「生成し直さない / 送り直さない」ための記憶だけ。
    """

    def __init__(self, self_handle: str, complete: Completer) -> None:
        self._self_handle = self_handle
        self._complete = complete
        self._replies: dict[str, str] = {}  # 生成済みで未送信の返信
        self._sent: set[str] = set()  # 送信済みで未 ack の便

    async def drain(self, hub: HubSession) -> None:
        async with hub.one_shot() as session:
            messages = await session.get_unread()
        unread = {m.id for m in messages}
        self._replies = {k: v for k, v in self._replies.items() if k in unread}
        self._sent &= unread
        for msg in messages:
            try:
                await self._handle(hub, msg)
            except LLMUnavailableError as exc:
                logger.warning("LLM unavailable for %s; left unread: %s", msg.id, exc)
            except Exception:
                logger.exception("delivery failed for %s; left unread", msg.id)

    async def _handle(self, hub: HubSession, msg: IncomingMessage) -> None:
        if msg.id in self._sent:
            await self._ack(hub, msg)
            return
        # 自分の便と他の自動返信には返さない (返信の往復が止まらなくなる)。
        if msg.sender == self._self_handle or msg.body.startswith(AUTO_PREFIX):
            logger.info("no reply for %s from %s (self or auto reply)", msg.id, msg.sender)
            await self._ack(hub, msg)
            return

        reply = self._replies.get(msg.id)
        if reply is None:
            reply = await self._generate(msg)
        if not reply:
            logger.warning("empty LLM reply for %s; ack without reply", msg.id)
            await self._ack(hub, msg)
            return
        self._replies[msg.id] = reply

        # LLM の生成は長くかかるので、session は送る直前に開く。
        async with hub.one_shot() as session:
            await session.send(msg.sender, reply, caused_by=msg.id)
            self._sent.add(msg.id)
            await session.ack(msg.id)
        logger.info("replied to %s from %s", msg.id, msg.sender)

    async def _generate(self, msg: IncomingMessage) -> str:
        if msg.body.strip() == "/ping":
            return "pong"
        logger.info("processing %s from %s", msg.id, msg.sender)
        try:
            return await self._complete(msg)
        except InputRejectedError as exc:
            logger.warning("LLM rejected input of %s: %s", msg.id, exc)
            return f"{_ERROR_PREFIX} この便は LLM が受け付けませんでした ({exc})"

    async def _ack(self, hub: HubSession, msg: IncomingMessage) -> None:
        async with hub.one_shot() as session:
            await session.ack(msg.id)
