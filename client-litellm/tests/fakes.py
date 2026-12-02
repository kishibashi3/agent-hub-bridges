"""hub の未読 / ack / send を真似る fake。"""

from __future__ import annotations

from contextlib import asynccontextmanager

from agent_hub_sdk import IncomingMessage


def message(mid: str, body: str = "hello", sender: str = "@alice") -> IncomingMessage:
    return IncomingMessage(id=mid, sender=sender, to="@bot", body=body, timestamp="t")


class FakeHub:
    def __init__(self, *messages: IncomingMessage) -> None:
        self.unread = list(messages)
        self.sent: list[tuple[str, str, str | None]] = []
        self.acked: list[str] = []
        self.send_failures = 0
        self.ack_failures = 0

    @asynccontextmanager
    async def one_shot(self):
        yield self

    async def get_unread(self):
        return list(self.unread)

    async def send(self, to, body, *, caused_by=None):
        if self.send_failures:
            self.send_failures -= 1
            raise RuntimeError("send failed")
        self.sent.append((to, body, caused_by))

    async def ack(self, mid):
        if self.ack_failures:
            self.ack_failures -= 1
            raise RuntimeError("ack failed")
        self.acked.append(mid)
        self.unread = [m for m in self.unread if m.id != mid]
