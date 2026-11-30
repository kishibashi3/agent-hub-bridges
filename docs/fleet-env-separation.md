# fleet.env トークン分離の設計

**issue**: kishibashi3/agent-hub-bridges#391  
**目的**: fleet.env の平文トークンを用途ごとに分け、必要な bridge にだけ渡す

## 背景

現状の問題点:
- `~/.agent-hub/fleet.env` に用途の違うトークン・パスワードが同居
- fleet の全 bridge が同じファイルから env を受け取る
- 不要なトークンも全 bridge に渡っている（セキュリティリスク）

## 調査結果

### キーごとの利用先

| キー | 利用先 | 必要な bridge |
|---|---|---|
| `GITHUB_PAT` | hub 認証 | **全 bridge** |
| `JIRA_API_TOKEN` | Jira API 呼び出し | **`@ntv-jira` のみ** |
| `PULUMI_CONFIG_PASSPHRASE` | Pulumi stack 復号 | **NTV 系 IaC を触る bridge**（`@ntv-log-analyzer` 確認済み、`@cae-coder` / `@ntv-backend-coder` 要確認） |
| `GITHUB_PAT_2` | 未使用 | **削除可能** |
| `GHCR_TOKEN` | 未使用 | **削除可能** |
| `DEVIN_TOKEN` | 未使用 | **削除可能** |
| `HERMOS_USER` / `HERMOS_PASSWORD` | 未使用（綴り違い） | **削除可能** |

### bridge → claude の env 伝播

`bridge-claude2/cmd/bridge/runner.go` の実装:
- line 447: `env := os.Environ()` で親プロセス（bridge）の環境変数をすべて継承
- line 461: `cmd.Env = append(env, ...)` で claude subprocess に渡す

**結論**: bridge が持っている環境変数が、claude にもすべて渡される。  
したがって、bridge 起動時に必要な env だけを設定すれば、claude にも必要な env だけが渡る。

## 設計

### env ファイル構成

```
~/.agent-hub/
  fleet.env           # 全 bridge 共通（GITHUB_PAT のみ）
  env/                # グループ/participant 別 env ディレクトリ
    ntv-jira.env      # JIRA_API_TOKEN
    ntv-iac.env       # PULUMI_CONFIG_PASSPHRASE
    <participant>.env # participant 専用 env（オプション）
```

### env の読み込み順序

1. `fleet.env`: 全 bridge 共通（GITHUB_PAT）
2. グループ別 env: 用途ごとのトークン
   - `@ntv-jira` → `env/ntv-jira.env`
   - `@ntv-log-analyzer`, `@cae-coder`, `@ntv-backend-coder` → `env/ntv-iac.env`
3. participant 専用 env: `env/<participant>.env`（オプション）

### 起動方法

#### 標準スクリプト使用（推奨）

```bash
# scripts/spawn-bridge.sh を使う（自動で適切な env を読み込む）
scripts/spawn-bridge.sh ntv-jira --workdir ~/projects/ntv-tools
scripts/spawn-bridge.sh bridges-impl --workdir ~/app/agent-hub-bridges
```

#### 手動起動

```bash
# 共通 env を読み込む
source ~/.agent-hub/fleet.env

# 必要に応じてグループ env を読み込む
case "$PARTICIPANT" in
  ntv-jira)
    source ~/.agent-hub/env/ntv-jira.env
    ;;
  ntv-log-analyzer|cae-coder|ntv-backend-coder)
    source ~/.agent-hub/env/ntv-iac.env
    ;;
esac

# bridge を起動
bridge-claude2 --participant "$PARTICIPANT" --workdir /path/to/workdir
```

## 移行手順（operator 作業）

### 1. env ファイルの分離

```bash
# env ディレクトリを作成
mkdir -p ~/.agent-hub/env

# グループ別 env を作成
# ntv-jira.env
cat > ~/.agent-hub/env/ntv-jira.env <<'EOF'
JIRA_API_TOKEN=<現在の値>
EOF
chmod 600 ~/.agent-hub/env/ntv-jira.env

# ntv-iac.env
cat > ~/.agent-hub/env/ntv-iac.env <<'EOF'
PULUMI_CONFIG_PASSPHRASE=<現在の値>
EOF
chmod 600 ~/.agent-hub/env/ntv-iac.env

# fleet.env から不要なキーを削除
# 残すのは GITHUB_PAT (または AGENT_HUB_GITHUB_PAT) のみ
```

### 2. bridge 起動方式の変更

既存の起動スクリプト・systemd unit 等を `scripts/spawn-bridge.sh` を使うように変更:

```bash
# 変更前
bridge-claude2 --participant ntv-jira --workdir /path/to/workdir

# 変更後
scripts/spawn-bridge.sh ntv-jira --workdir /path/to/workdir
```

### 3. 実機確認

```bash
# 全 bridge を restart
# 各 bridge のプロセス env を確認
cat /proc/<pid>/environ | tr '\0' '\n' | grep -E 'GITHUB_PAT|JIRA|PULUMI'

# 期待される結果:
# - 全 bridge: GITHUB_PAT または AGENT_HUB_GITHUB_PAT が存在
# - @ntv-jira のみ: JIRA_API_TOKEN が存在
# - NTV 系 IaC の bridge のみ: PULUMI_CONFIG_PASSPHRASE が存在
# - その他の bridge: JIRA_API_TOKEN / PULUMI_CONFIG_PASSPHRASE が**存在しない**
```

### 4. 動作確認

```bash
# 各 bridge が hub に接続できることを確認
# 各トークンを使う操作が通ることを確認:
# - @ntv-jira: Jira API 呼び出し
# - @ntv-log-analyzer 等: pulumi up / pulumi preview
```

## 完了条件（issue #391 より）

- [x] 6 キーの利用先一覧が issue に残っている
- [ ] 各トークンが必要な bridge の env にだけ渡っている（実機の `/proc/<pid>/environ` で確認）
- [ ] fleet 全 bridge が restart 後に hub に接続し、各トークンを使う操作が通る

## 後方互換性

- 既存の `fleet.env` をそのまま使う起動方式も引き続き動作する
- `spawn-bridge.sh` は env ファイルが見つからない場合は warning を出してスキップする
- bridge 自体のコード変更は不要（起動方式のみの変更）

## セキュリティ考慮事項

- 各 env ファイルは mode 600 (owner のみ読み書き可) で管理
- 不要なトークンは削除可能（`GITHUB_PAT_2`, `GHCR_TOKEN`, `DEVIN_TOKEN`, `HERMOS_*`）
- `.bashrc` にも同じトークンが export されている場合は、そちらも整理する必要がある（issue #391 調査結果より）

## 参考

- issue #391: fleet.env の平文トークンを用途ごとに分け、必要な bridge にだけ渡す
- issue #73: GitHub App IAT モード（bridge が bot identity で PR/issue 操作）
- issue #398: `gh` トークンの scope 整理（別 issue）
