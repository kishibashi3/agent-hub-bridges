# 文脈の段 3 (root) 設計書

## 概要

issue #341 の実装。鎖の root ごとに engine セッションを resume する仕組み（文脈の段 3）を提供する。

## 目的

- 同じ鎖（因果連鎖）内の便が同じ engine セッションを共有することで、context の再送を削減する
- 累積 token が閾値を超えた場合は段 2（文脈を添えるが resume しない）に自動的に fall back する
- gap（鎖の途中で他の便が割り込んだ場合）を検出して記録する

## 設計

### データ構造

#### sessionEntry

root ごとの engine セッション情報を保持する。

```go
type sessionEntry struct {
    SessionID        string    // engine の session ID（codex のみ、claude は空）
    CumulativeTokens int       // この root の累積入力 token
    LastUsedAt       time.Time // 最終使用日時
    LastCompletedMsg string    // 最後に完了した便 ID（gap 検出用）
}
```

#### rootSessionStore

対応表 (root ID → sessionEntry) を管理し、JSON ファイルに永続化する。

- codex: `$CODEX_HOME/.bridge_root_sessions.json`
- claude: `~/.claude/.bridge_root_sessions_{user}_{tenant}.json`

### アルゴリズム

各便の処理時に以下を実行：

1. **root ID の特定**
   - `caused_by` が空 → この便自身が root
   - `caused_by` が空でない → `get_thread(limit=1)` で root を取得

2. **対応表の確認**
   - root ID で sessionEntry を検索
   - 無ければ新規エントリを作成

3. **ガード条件の確認**
   - 累積 token が閾値を超えているか判定
   - 超えていれば段 2 に fall back

4. **gap 検出**
   - `LastCompletedMsg` が空でなく、`caused_by` と一致しない場合は gap と判定
   - gap がある場合は警告ログを出力（resume は継続）

5. **engine の実行**
   - codex: `SessionID` で resume（新規の場合は空文字列）
   - claude: resume 機能が無いため SessionID は使用しない

6. **対応表の更新**
   - 新しい入力 token を加算
   - `LastCompletedMsg` を現在の便 ID に更新
   - `LastUsedAt` を更新
   - JSON ファイルに保存

### ガード条件

累積入力 token が以下の閾値を超えた場合、段 2 に fall back する：

| bridge | 閾値 | 根拠 |
|--------|------|------|
| bridge-codex2 | 800,000 | codex の窓サイズは約 1M token (実測)。余裕を持って 80% で段 2 に fall back。長大な鎖が窓サイズを超えて context loss を起こすのを防ぐ。 |
| bridge-claude2 | 160,000 | claude の窓サイズは 200k token。同じく 80% で段 2 に fall back。 |

閾値を超えた場合、次の便から段 2（文脈を添えるが resume しない）として動作する。これにより、engine の窓サイズを超過してセッションが破綻するのを防ぐ。

### context stage の切り替え

環境変数 `AGENT_HUB_CONTEXT_STAGE` で段を制御：

- `none` (段 0): 文脈を添えない、resume しない
- `minimal` (段 1): 文脈を添えない、resume する（codex のみ）
- `thread` (段 2): 文脈を添える、resume しない
- `root` (段 3): 文脈を添える、root ごとに resume する（codex のみ）

## 実装詳細

### 新規ファイル

- `bridge-codex2/cmd/bridge/rootsession.go`
- `bridge-claude2/cmd/bridge/rootsession.go`

### 変更ファイル

#### contextstage.go

- `contextStageRoot` を追加
- `resolveContextStage()` を更新して `contextStageRoot` を認識
- `logContextStage()` を更新して、段 3 でも thread context config を出力

#### runner.go

- `rootStore`, `currentRootResult`, `lastUsage` フィールドを追加
- `newCodexRunner()` / `newClaudeRunner()` で段 3 の場合は `rootStore` を初期化
- `continuesSession()` を更新して段 3 も `true` を返す（codex のみ）
- `buildArgs()` を更新して、段 3 の場合は `rootStore` から `SessionID` を取得して resume
- `buildResumeArgsForRoot()` を新規追加（codex のみ）

#### worker.go

- `handleOne()` で段 3 の場合は `resolveRootSession()` を呼び出して `currentRootResult` を設定
- 段 3 でも thread context を添える
- `query()` の後に `updateRootSessionAfterQuery()` を呼び出して対応表を更新
- `updateRootSessionAfterQuery()` を新規追加：累積 token を加算、`LastCompletedMsg` を更新

## 制限事項

### bridge-codex2

- codex は token usage を JSON イベントとして出力しないため、累積 token は基本的に 0
- 将来、prompt の長さから概算するか、codex の出力から抽出する処理を追加する必要がある
- codex の session ID を取得する処理は未実装。`readOutput()` で session ID を抽出する処理を追加する必要がある

### bridge-claude2

- claude には resume 機能が無いため、`SessionID` は常に空
- 累積 token の記録とガード条件の判定のみに使用

## 完了条件

- [x] contextstage.go に contextStageRoot を追加
- [x] rootsession.go を新規作成（両 bridge）
- [x] runner.go を拡張（両 bridge）
- [x] worker.go を拡張（両 bridge）
- [x] env で段 2/段 3 を切り替え可能
- [x] ビルドが通る

## 参照

- issue #341: 文脈の段 3 (root) の実装
- commit 8364c84: feat: 文脈の段 3 (root) — 鎖の root ごとに engine セッションを resume する
