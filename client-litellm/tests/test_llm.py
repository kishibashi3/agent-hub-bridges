import litellm
import pytest

from client_litellm import llm
from client_litellm.config import load_config
from tests.fakes import message
from tests.test_config import ENV


def raising(exc):
    async def fake(**_kwargs):
        raise exc

    return fake


@pytest.mark.parametrize(
    ("error", "expected"),
    [
        (litellm.ContextWindowExceededError, llm.InputRejectedError),
        # 設定ミスでも出る型は、便を残す側に倒す。
        (litellm.BadRequestError, llm.LLMUnavailableError),
        (litellm.APIConnectionError, llm.LLMUnavailableError),
        (litellm.AuthenticationError, llm.LLMUnavailableError),
    ],
)
async def test_error_classification(monkeypatch, error, expected):
    exc = error(message="x", model="m", llm_provider="openai")
    monkeypatch.setattr(llm.litellm, "acompletion", raising(exc))
    with pytest.raises(expected):
        await llm.complete(load_config(env=ENV), message("1"))
