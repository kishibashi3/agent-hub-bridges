# E2E Retry Test Results

## 修正内容

テストスクリプトで間違ったcodex実行ファイルを指定していた問題を修正:
- 修正前: `codex-code-mode-host` (gRPCベースの別ツール、`exec`サブコマンドなし)
- 修正後: `/home/hatch/.local/bin/codex` (正しいcodex CLI)

## Test 2: 旧名 journal からの再送 → codex 返信成功

**実行日時**: 2026-11-30 07:22-07:24

**結果**: ✅ **成功**

### 成功した項目
- ✅ エントリのリプレイ成功
- ✅ ジャーナルが削除された
- ✅ バックアップが作成された (test2sender.journal.pre-tenant)
- ✅ レシピエントターンが実行された
- ✅ センダーがcodexリプライを受信した
  - 受信メッセージ: "E2E test successful" (期待通り)

### 備考
- codexセッションファイルは見つからなかったが、機能的には問題なし

## Test 4: A・B 同時稼働 → 実際の detach 実行 → 終了便は A のみ

**実行日時**: 2026-11-30 07:24-07:27

**結果**: ✅ **成功**

### 成功した項目
- ✅ 両方のブリッジが同時に稼働
- ✅ テナントAがdetachを実行 (実際のコマンド実行を確認)
- ✅ .notifiedファイルがテナントAのspoolに作成された
- ✅ detach通知がテナントAのログだけに記録された
- ✅ テナントBにはdetach活動なし (正しく分離されている)
- ✅ リクエスターがparticipantからリプライを受信
  - 受信メッセージ: "detach completed" (期待通り)

### detach実行の詳細
```
ID: 20261130T072459.678Z-29559099
Session: @test4requester
Caused By: 198a62ff-e4ce-4597-9318-0b419e7a0ae0
Exit Code: 0
```

## まとめ

両テストとも **すべての成功基準を満たし、完全に成功** しました。

修正箇所: test2-e2e-retry.sh および test4-e2e-retry.sh の12行目
```bash
# 修正前
export CODEX_CLI_PATH="codex-code-mode-host"

# 修正後
export CODEX_CLI_PATH="/home/hatch/.local/bin/codex"
```
