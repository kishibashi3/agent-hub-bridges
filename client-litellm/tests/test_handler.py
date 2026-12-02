import pytest

from client_litellm.handler import Handler
from client_litellm.llm import InputRejectedError, LLMUnavailableError
from tests.fakes import FakeHub, message


class Completer:
    def __init__(self, *results):
        self.results = list(results)
        self.calls = []

    async def __call__(self, msg):
        self.calls.append(msg.id)
        result = self.results.pop(0)
        if isinstance(result, Exception):
            raise result
        return result


async def test_reply_then_ack():
    hub, llm = FakeHub(message("1")), Completer("hi")
    await Handler("@bot", llm).drain(hub)
    assert hub.sent == [("@alice", "hi", "1")]
    assert hub.acked == ["1"]


async def test_send_failure_keeps_unread_and_retries_without_regenerating():
    hub, llm = FakeHub(message("1")), Completer("hi")
    hub.send_failures = 1
    handler = Handler("@bot", llm)
    await handler.drain(hub)
    assert hub.acked == []
    await handler.drain(hub)
    assert hub.sent == [("@alice", "hi", "1")]
    assert hub.acked == ["1"]
    assert llm.calls == ["1"]


async def test_ack_failure_does_not_resend():
    hub, llm = FakeHub(message("1")), Completer("hi")
    hub.ack_failures = 1
    handler = Handler("@bot", llm)
    await handler.drain(hub)
    await handler.drain(hub)
    assert len(hub.sent) == 1
    assert hub.acked == ["1"]


async def test_llm_unavailable_keeps_unread_and_continues_batch():
    hub = FakeHub(message("1"), message("2"))
    llm = Completer(LLMUnavailableError("down"), "two", "one")
    handler = Handler("@bot", llm)
    await handler.drain(hub)
    assert hub.acked == ["2"]
    await handler.drain(hub)
    assert hub.acked == ["2", "1"]
    assert [body for _, body, _ in hub.sent] == ["two", "one"]


async def test_rejected_input_replies_auto_error_and_acks():
    hub, llm = FakeHub(message("1")), Completer(InputRejectedError("ContextWindowExceededError"))
    await Handler("@bot", llm).drain(hub)
    assert hub.sent[0][1].startswith("(auto) client-litellm error:")
    assert hub.acked == ["1"]


async def test_empty_reply_acks_without_send():
    hub = FakeHub(message("1"))
    await Handler("@bot", Completer("")).drain(hub)
    assert hub.sent == []
    assert hub.acked == ["1"]


@pytest.mark.parametrize(
    "msg", [message("1", sender="@bot"), message("1", body="(auto) bridge error: x")]
)
async def test_self_and_auto_messages_are_not_answered(msg):
    hub, llm = FakeHub(msg), Completer()
    await Handler("@bot", llm).drain(hub)
    assert (hub.sent, llm.calls, hub.acked) == ([], [], ["1"])


async def test_ping_skips_llm():
    hub, llm = FakeHub(message("1", body=" /ping ")), Completer()
    await Handler("@bot", llm).drain(hub)
    assert hub.sent == [("@alice", "pong", "1")]
    assert llm.calls == []
