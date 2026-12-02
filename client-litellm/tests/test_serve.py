import anyio
import pytest

from client_litellm.handler import Handler
from client_litellm.main import serve
from tests.fakes import FakeHub, message


class PushHub(FakeHub):
    def __init__(self, *messages):
        super().__init__(*messages)
        self.push_send, self.push_recv = anyio.create_memory_object_stream[str](10)

    async def subscribe_inbox(self):
        pass

    async def inbox_pushes(self):
        async for uri in self.push_recv:
            yield uri

    async def heartbeat(self):
        pass


async def echo(msg):
    return msg.body


async def wait_acked(hub, count):
    with anyio.fail_after(2):
        while len(hub.acked) < count:
            await anyio.sleep(0.005)


async def test_drains_backlog_at_startup_and_on_push():
    hub = PushHub(message("1"))
    async with anyio.create_task_group() as tg:
        tg.start_soon(serve, hub, Handler("@bot", echo), 60.0)
        await wait_acked(hub, 1)
        hub.unread.append(message("2"))
        hub.push_send.send_nowait("inbox://@bot")
        await wait_acked(hub, 2)
        tg.cancel_scope.cancel()


async def test_poll_retries_without_push():
    hub = PushHub(message("1"))
    hub.send_failures = 1
    async with anyio.create_task_group() as tg:
        tg.start_soon(serve, hub, Handler("@bot", echo), 0.01)
        await wait_acked(hub, 1)
        tg.cancel_scope.cancel()


async def test_closed_push_stream_ends_session():
    hub = PushHub()
    hub.push_send.close()
    with pytest.raises(ExceptionGroup) as info, anyio.fail_after(2):
        await serve(hub, Handler("@bot", echo), 60.0)
    assert info.group_contains(ConnectionError)
