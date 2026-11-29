# Phase 2 永続化タスク 手動テスト手順

## 概要

`runPersistentTask` の動作を手動で確認するためのテスト手順。

## 前提条件

- bridge-claude2 がビルド済み
- agent-hub サーバーが起動済み
- 環境変数が適切に設定されている

## テストケース 1: 複数ターン動作確認

### 目的
ターン 2, 3 への遷移が正常に動くことを確認する。

### 手順

1. 環境変数を設定:
```bash
export ENABLE_PERSISTENT_TASK_COMPLETION_MARKER=true
export PERSISTENT_MAX_TURNS=5
export PERSISTENT_TIME_BUDGET_MINUTES=10
```

2. bridge を起動:
```bash
./bridge-claude2 \
  --participant test-worker \
  --model claude-sonnet-4-5
```

3. hub 経由でタスクを送信（例: @planner から）:
```
@test-worker へ以下のタスクを送信:
「カウントダウンを 3 から始めて、各ターンで 1 ずつ減らしてください。0 になったら完了マーカーを出力してください。」
```

4. 期待される動作:
   - ターン 1: "3" と出力
   - ターン 2: "2" と出力
   - ターン 3: "1" と出力
   - ターン 4: "0" と出力し、`TASK_COMPLETION_UUID: <uuid>` を出力
   - bridge がタスク完了を検出して終了

### 確認ポイント

- [ ] 各ターンで slog に `[persistent] turn starting` が出力される
- [ ] ターン番号が 1, 2, 3, 4 と増える
- [ ] 完了マーカー検出時に `[persistent] task completed successfully` が出力される
- [ ] hub に完了通知が送信される

## テストケース 2: UUID mismatch 検出

### 目的
完了マーカーの UUID が不一致の場合、warn を出して継続することを確認する。

### 手順

1. 環境変数を設定:
```bash
export ENABLE_PERSISTENT_TASK_COMPLETION_MARKER=true
export PERSISTENT_MAX_TURNS=5
```

2. 誤 UUID を含むファイルを準備:
```bash
echo "TASK_COMPLETION_UUID: 11111111-1111-1111-1111-111111111111" > /tmp/wrong-uuid.txt
```

3. bridge を起動:
```bash
./bridge-claude2 \
  --participant test-worker \
  --model claude-sonnet-4-5
```

4. hub 経由でタスクを送信（例: @planner から）:
```
@test-worker へ以下のタスクを送信:
「カウントダウンを 4 から始めてください。各ターンで 1 ずつ減らし、
2 になったら Bash tool で `cat /tmp/wrong-uuid.txt` を実行してファイルの内容を出力してください。
その後、ターンを続け、0 になったら完了マーカーを出力してください。」
```

5. 期待される動作:
   - ターン 1: "4" と出力
   - ターン 2: "3" と出力、継続
   - ターン 3: "2" と出力し、Bash tool で `/tmp/wrong-uuid.txt` を cat（誤 UUID 11111111... を出力）
   - slog に `[persistent] completion marker UUID mismatch — ignoring` が出力
   - ターン 4: "1" と出力、継続
   - ターン 5: "0" と出力し、正しい UUID で完了マーカーを出力
   - タスク完了

### 確認ポイント

- [ ] UUID mismatch 時に warn が出力される（expected: <正しいUUID> / got: 11111111...）
- [ ] タスクが継続される（ターン 3 以降も実行される）
- [ ] 正しい UUID で完了する

## テストケース 3: 予算超過エスカレーション (max turns)

### 目的
最大ターン数に達した場合、L1 エスカレーションが発火することを確認する。

### 手順

1. 環境変数を設定:
```bash
export ENABLE_PERSISTENT_TASK_COMPLETION_MARKER=true
export PERSISTENT_MAX_TURNS=2
export PERSISTENT_TIME_BUDGET_MINUTES=10
```

2. bridge を起動:
```bash
./bridge-claude2 \
  --participant test-worker \
  --model claude-sonnet-4-5
```

3. hub 経由でタスクを送信（例: @planner から）:
```
@test-worker へ以下のタスクを送信:
「カウントダウンを 10 から始めて、各ターンで 1 ずつ減らしてください。0 になったら完了マーカーを出力してください。」
```

4. 期待される動作:
   - ターン 1: "10" と出力
   - ターン 2: "9" と出力
   - 最大ターン数 (2) に達する
   - slog に `[persistent] task budget exhausted — escalating to L1` が出力
   - hub に L1 エスカレーション通知が送信される

### 確認ポイント

- [ ] 最大ターン数に達する
- [ ] `max turns exhausted (2 turns)` のメッセージが出力される
- [ ] L1 エスカレーション通知が hub に送信される
- [ ] エラーで終了する

## テストケース 4: 予算超過エスカレーション (time budget)

### 目的
時間予算を超過した場合、L1 エスカレーションが発火することを確認する。

### 手順

1. 環境変数を設定:
```bash
export ENABLE_PERSISTENT_TASK_COMPLETION_MARKER=true
export PERSISTENT_MAX_TURNS=100
export PERSISTENT_TIME_BUDGET_MINUTES=1
```

2. bridge を起動:
```bash
./bridge-claude2 \
  --participant test-worker \
  --model claude-sonnet-4-5
```

3. hub 経由でタスクを送信（例: @planner から）:
```
@test-worker へ以下のタスクを送信:
「各ターンで 30 秒待機してから、カウントを出力してください。10 ターン続けてください。」
```

4. 期待される動作:
   - ターン 1: 30 秒待機後 "1" と出力
   - ターン 2: 30 秒待機後 "2" と出力
   - 1 分の時間予算を超過
   - slog に `[persistent] task budget exhausted — escalating to L1` が出力
   - hub に L1 エスカレーション通知が送信される

### 確認ポイント

- [ ] 時間予算を超過する
- [ ] `time budget exhausted (1.0 minutes)` のメッセージが出力される
- [ ] L1 エスカレーション通知が hub に送信される
- [ ] エラーで終了する

## テストケース 5: 完了マーカー機能無効時の動作

### 目的
feature flag が無効の場合、永続化パスに入らず通常の単発処理として動作することを確認する。

### 手順

1. 環境変数を設定（ENABLE_PERSISTENT_TASK_COMPLETION_MARKER を設定しない）:
```bash
unset ENABLE_PERSISTENT_TASK_COMPLETION_MARKER
export PERSISTENT_MAX_TURNS=3
```

2. bridge を起動:
```bash
./bridge-claude2 \
  --participant test-worker \
  --model claude-sonnet-4-5
```

3. hub 経由でタスクを送信（例: @planner から）:
```
@test-worker へ以下のタスクを送信:
「カウントダウンを 3 から始めてください。」
```

4. 期待される動作:
   - slog に `[persistent] starting task (completion marker disabled)` が出力される
   - 完了マーカーに関する指示がプロンプトに含まれない
   - **1 ターンで終了**する（永続化ループに入らない）
   - hub に処理結果が送信される（通常の単発処理と同じ）
   - L1 エスカレーションは発生しない

### 確認ポイント

- [ ] slog に `starting task (completion marker disabled)` が出力される
- [ ] 完了マーカーに関する指示がプロンプトに含まれない
- [ ] 1 ターンで終了する（継続ターンに入らない）
- [ ] L1 エスカレーションが発生しない（通常の単発処理として完了）

## ログ確認方法

```bash
# リアルタイムでログを確認
journalctl -u agent-hub-bridge-claude2 -f

# または bridge を foreground で起動
./bridge-claude2 --participant test-worker --model claude-sonnet-4-5
```

## トラブルシューティング

### bridge が起動しない

- agent-hub サーバーが起動しているか確認
- 環境変数が正しく設定されているか確認
- `--participant` と `--model` が指定されているか確認

### 完了マーカーが検出されない

- `ENABLE_PERSISTENT_TASK_COMPLETION_MARKER=true` が設定されているか確認
- slog で `[persistent] starting task with completion marker` が出力されているか確認
- Claude が実際にマーカーを出力しているか確認（stdout/stderr）

### L1 エスカレーションが発火しない

- `PERSISTENT_MAX_TURNS` と `PERSISTENT_TIME_BUDGET_MINUTES` が適切に設定されているか確認
- slog で `[persistent] task budget exhausted` が出力されているか確認
