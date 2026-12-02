"""LiteLLM 呼び出し。provider の違いはモデル名の prefix で LiteLLM が吸収する。"""

from __future__ import annotations

import os

# import 時の model cost map 取得 (外部への HTTP) を止め、同梱の表を使う。
os.environ.setdefault("LITELLM_LOCAL_MODEL_COST_MAP", "True")

import litellm
from agent_hub_sdk import IncomingMessage

from client_litellm.config import Config

litellm.telemetry = False


class InputRejectedError(Exception):
    """この入力は何度送っても通らない (長すぎる、content policy 等)。"""


class LLMUnavailableError(Exception):
    """推論ホスト停止・認証・設定ミス等。入力のせいとは言えないので便を残す。"""


# 便を既読にしてよいのは、入力が原因だと型で分かるものだけ。BadRequestError 全般は
# モデル名の誤り等の設定ミスでも出るので含めない (含めると未読の便がすべて消える)。
_INPUT_ERRORS = (litellm.ContextWindowExceededError, litellm.ContentPolicyViolationError)


async def complete(config: Config, msg: IncomingMessage) -> str:
    """1 便を 1 回の completion にする。履歴は持たない。"""
    system = f"{config.system_prompt}\n\n(Message from {msg.sender} to {msg.to})"
    try:
        response = await litellm.acompletion(
            model=config.model,
            messages=[
                {"role": "system", "content": system},
                {"role": "user", "content": msg.body},
            ],
            api_base=config.api_base,
            api_key=config.api_key,
            timeout=config.llm_timeout_s,
        )
    except _INPUT_ERRORS as exc:
        raise InputRejectedError(type(exc).__name__) from exc
    except Exception as exc:
        raise LLMUnavailableError(f"{type(exc).__name__}: {exc}") from exc
    return (response.choices[0].message.content or "").strip()
