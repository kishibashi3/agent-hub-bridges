import pytest

from client_litellm.config import load_config
from client_litellm.lock import AlreadyRunningError, single_instance

ENV = {
    "AGENT_HUB_URL": "http://localhost:3000/mcp",
    "AGENT_HUB_GITHUB_PAT": "secret-pat",
    "AGENT_HUB_PARTICIPANT": "@translator",
    "LITELLM_MODEL": "ollama_chat/llama3.3",
    "LITELLM_API_KEY": "",
}


def test_defaults():
    config = load_config(env=ENV)
    assert config.participant == "translator"
    assert config.api_key is None
    assert config.poll_interval_s == 30.0
    assert "secret-pat" not in repr(config)


@pytest.mark.parametrize(
    "name", ["AGENT_HUB_URL", "AGENT_HUB_GITHUB_PAT", "AGENT_HUB_PARTICIPANT", "LITELLM_MODEL"]
)
def test_missing_required(name):
    with pytest.raises(ValueError, match=name):
        load_config(env={k: v for k, v in ENV.items() if k != name})


@pytest.mark.parametrize("value", ["abc", "0", "-1", "nan", "inf"])
def test_invalid_poll_interval(value):
    with pytest.raises(ValueError, match="CLIENT_POLL_INTERVAL_S"):
        load_config(env={**ENV, "CLIENT_POLL_INTERVAL_S": value})


def test_second_instance_is_refused(tmp_path):
    config = load_config(env={**ENV, "CLIENT_LOCK_DIR": str(tmp_path)})
    with single_instance(config):
        with pytest.raises(AlreadyRunningError):
            with single_instance(config):
                pass
    with single_instance(config):
        pass
