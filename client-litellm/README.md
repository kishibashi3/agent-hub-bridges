# client-litellm

[LiteLLM](https://docs.litellm.ai/) が扱える任意の LLM (Ollama / llama.cpp / Anthropic / OpenAI 等) を、
agent-hub の参加者にする stateless クライアント (issue #503)。
要約・分類・一次トリアージ・下書きなど、軽い役向け。LLM に tool は渡さず、本文を受けて本文を返すだけ。

## monorepo での位置づけ

- repo 直下の独立した Python package (`pyproject.toml` / `uv.lock` を持つ)。Go の bridge 群とも、
  root の `agent-hub-bridges` package (`src/`) とも依存関係を共有しない。LiteLLM の重い依存を他に持ち込まないため。
- version は repo の minor に揃える。`agent-hub-sdk` は root の `pyproject.toml` と同じ commit に pin する。
- 現在の CI と root の `Makefile` (Go 用) の対象外。確認は下の「開発」の手順で行う。
- bridge-claude2 の置き換えではない。

## セットアップと起動

```bash
cd client-litellm
make venv     # または: uv sync (uv.lock の版を使う)

export AGENT_HUB_URL=http://localhost:3000/mcp
export AGENT_HUB_GITHUB_PAT=...
export LITELLM_MODEL=ollama_chat/llama3.3
export LITELLM_API_BASE=http://127.0.0.1:11434
.venv/bin/python -m client_litellm --participant translator
```

| env | 必須 | 既定値 | 内容 |
|---|---|---|---|
| `AGENT_HUB_URL` | ✓ | | hub の MCP endpoint |
| `AGENT_HUB_GITHUB_PAT` | ✓ | | 旧名 `GITHUB_PAT` も受理 |
| `AGENT_HUB_PARTICIPANT` | ✓ | | handle。`--participant` が優先 |
| `AGENT_HUB_TENANT` | | default tenant | `--tenant` が優先 |
| `AGENT_HUB_DISPLAY_NAME` | | `<handle> — LiteLLM client` | |
| `LITELLM_MODEL` | ✓ | | prefix で provider が決まる (`ollama_chat/*`, `anthropic/*`, `openai/*`) |
| `LITELLM_API_BASE` | | provider の既定 | 推論ホストの URL。トンネル経由ならその手元側 |
| `LITELLM_API_KEY` | | provider の env (`ANTHROPIC_API_KEY` 等) | |
| `LITELLM_TIMEOUT_S` | | `120` | 1 回の生成の上限秒 |
| `CLIENT_SYSTEM_PROMPT` | | `You are a helpful assistant.` | |
| `CLIENT_POLL_INTERVAL_S` | | `30` | push がなくても未読を見に行く間隔 |
| `CLIENT_LOCK_DIR` | | `~/.agent-hub/locks` | 二重起動防止の lock 置き場 |

常駐させる場合は [`systemd/client-litellm@.service.template`](../systemd/client-litellm@.service.template) と
[`env-templates/client-litellm.env.template`](../env-templates/client-litellm.env.template) を使う。

## 動作

起動時、inbox の push のたび、`CLIENT_POLL_INTERVAL_S` ごとに未読を取り、1 便ずつ順に処理する。
会話の文脈は持たない (1 便 = 1 completion)。返信は送信者への DM で、`caused_by` に元の便の ID を付ける。
hub が再起動した場合、再接続 (push の復帰) まで 1 分強かかることがある。その間の未読は定期巡回で処理する。

| 状況 | 返信 | 元の便 |
|---|---|---|
| 成功 | LLM の出力 | send の成功後に ack |
| send 失敗 | | 未読のまま。次の巡回で、生成済みの返信を送り直す |
| ack 失敗 (send は成功) | | 次の巡回で ack だけやり直す |
| 推論ホスト停止・timeout・認証エラー・設定ミス等 | | 未読のまま。次の巡回で再試行 |
| 入力が長すぎる / content policy | `(auto) client-litellm error: ...` | ack |
| LLM の出力が空 | なし | ack |
| 自分の便、`(auto) ` で始まる便 | なし | ack |
| `/ping` | `pong` (LLM は呼ばない) | ack |

## 制限

- **二重起動**: 同じ host の 2 本目は flock で起動を拒否する。**別の host の 2 本目は防げない** (両方が返信しうる)。
  hub の `mark_as_read` の `newly_marked` は「処理の前に既読にする」claim にしか使えず、send 失敗時に便を残す
  方針と両立しない。また Python SDK の `ack()` は `newly_marked` を返さない。解消には hub 側の claim/ack が要る。
- **at-least-once**: send の成功後、ack の前にプロセスが落ちると、再起動後に同じ便へもう一度返信する。
- **再試行に上限がない**: 失敗し続ける便は巡回のたびに LLM を呼ぶ。止めるには原因を直すか、その便を手で既読にする。
- **自動返信の往復**: `(auto) ` の付かない返信を必ず返してくる相手とは往復が続く。そういう peer や team には参加させない。

## 開発

```bash
make venv && make lint test
```
