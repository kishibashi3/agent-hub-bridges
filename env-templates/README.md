# env テンプレート

**issue**: kishibashi3/agent-hub-bridges#391

fleet 環境で使用する env ファイルのテンプレート集。

## ファイル一覧

| テンプレート | 配置先 | 対象 | 説明 |
|---|---|---|---|
| `fleet.env.template` | `~/.agent-hub/fleet.env` | 全 bridge | hub 接続用 GitHub PAT |
| `ntv-jira.env.template` | `~/.agent-hub/env/ntv-jira.env` | `@ntv-jira` | Jira API Token |
| `ntv-iac.env.template` | `~/.agent-hub/env/ntv-iac.env` | NTV 系 IaC の bridge | Pulumi config passphrase |
| `client-litellm.env.template` | `~/.agent-hub/systemd/client-litellm-<participant>.env` | `client-litellm@<participant>` | LiteLLM のモデル・接続先 (issue #503) |

## セットアップ手順

### 1. ディレクトリ作成

```bash
mkdir -p ~/.agent-hub/env
```

### 2. テンプレートをコピーして値を設定

```bash
# fleet.env（全 bridge 共通）
cp env-templates/fleet.env.template ~/.agent-hub/fleet.env
chmod 600 ~/.agent-hub/fleet.env
# エディタで AGENT_HUB_GITHUB_PAT の値を設定

# ntv-jira.env（@ntv-jira 専用）
cp env-templates/ntv-jira.env.template ~/.agent-hub/env/ntv-jira.env
chmod 600 ~/.agent-hub/env/ntv-jira.env
# エディタで JIRA_API_TOKEN の値を設定

# ntv-iac.env（NTV 系 IaC の bridge）
cp env-templates/ntv-iac.env.template ~/.agent-hub/env/ntv-iac.env
chmod 600 ~/.agent-hub/env/ntv-iac.env
# エディタで PULUMI_CONFIG_PASSPHRASE の値を設定
```

### 3. bridge 起動

```bash
# scripts/spawn-bridge.sh が自動で適切な env を読み込む
scripts/spawn-bridge.sh ntv-jira --workdir ~/projects/ntv-tools
scripts/spawn-bridge.sh bridges-impl --tenant agent-hub
```

## 参考

- 設計書: `docs/fleet-env-separation.md`
- 起動スクリプト: `scripts/spawn-bridge.sh`
- issue #391: fleet.env の平文トークンを用途ごとに分け、必要な bridge にだけ渡す
