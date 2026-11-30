# bridge-claude2: systemd 管理への移行手順

- 作成: 2026-11-30
- 目的: 現在の直接起動 → systemd 管理へ移行し、idle-restart-rollout.md の前提条件を満たす
- 関連 issue: #252, #484

---

## 1. 背景

### 1.1 現状
- 17 台の bridge-claude2 が `/home/hatch/app/start-fleet-claude2.sh` から直接起動
- systemd で管理されていない（`systemctl list-units | grep bridge` で検出されない）
- プロセスは Nov 29 から継続稼働中

### 1.2 移行の目的
- idle-restart-rollout.md (Phase 1) の前提条件: systemd unit への `Restart=always` 追加
- 標準的な管理方法への統一（ログ管理、リソース制限、自動再起動）
- 運用の簡素化（systemctl コマンドでの一元管理）

---

## 2. 移行方針

### 2.1 段階的移行
一度に全 fleet を移行せず、以下の順で進める:

1. **Phase 0**: systemd unit と設定ファイルの準備（既存プロセスに影響なし）
2. **Phase 1**: 1〜2 台をパイロット移行・検証
3. **Phase 2**: 問題なければ全 fleet 移行

### 2.2 切り戻し戦略
各段階で問題が発生した場合:
- Phase 1: 対象インスタンスを systemctl stop し、start-fleet-claude2.sh から再起動
- Phase 2: 問題のあるインスタンスのみ切り戻し、残りは systemd 管理継続

---

## 3. Phase 0: 準備作業

### 3.1 systemd unit ファイルの配置
```bash
sudo mkdir -p /etc/systemd/system
sudo cp /home/hatch/app/agent-hub-bridges/docs/systemd-unit-template.txt \
        /etc/systemd/system/bridge-claude2@.service
sudo chmod 644 /etc/systemd/system/bridge-claude2@.service
```

### 3.2 環境ファイルディレクトリの作成
```bash
sudo mkdir -p /etc/agent-hub/bridges
sudo chown hatch:hatch /etc/agent-hub/bridges
sudo chmod 755 /etc/agent-hub/bridges
```

### 3.3 環境ファイルの生成
start-fleet-claude2.sh から自動生成:

```bash
cd /home/hatch/app/agent-hub-bridges
./scripts/generate-systemd-env-files.sh > /tmp/env-files.sh
bash /tmp/env-files.sh
```

または手動で各インスタンスの .env ファイルを作成（例: planner）:

```bash
cat > /etc/agent-hub/bridges/planner.env <<'EOF'
WORKDIR=/home/hatch/app/agent-hub-roles-kaz/planner
DISPLAY_NAME=Planner — task breakdown and dispatch
MODEL=claude-opus-4-5
EOF
```

全 17 インスタンス分を作成（start-fleet-claude2.sh の run 行から抽出）。

### 3.4 GitHub PAT の設定確認
systemd unit は `gh auth token` で PAT を取得するため、hatch ユーザーの gh が認証済みであることを確認:

```bash
sudo -u hatch gh auth status
# "Logged in to github.com as ..." が表示されれば OK
```

### 3.5 準備完了の確認
```bash
# unit ファイルが認識されるか確認
sudo systemctl daemon-reload
sudo systemctl cat bridge-claude2@planner
# → unit ファイルの内容が表示されれば OK

# 環境ファイルが読み込めるか確認
sudo systemd-analyze verify bridge-claude2@planner.service
# → エラーがなければ OK
```

---

## 4. Phase 1: パイロット移行（1〜2 台）

### 4.1 対象選定
推奨: 本番トラフィックが少ない bridge から選択
- 候補 1: `tester` (テスト実行担当、比較的低頻度)
- 候補 2: `shape-reviewer` (構造レビュー担当、比較的低頻度)

### 4.2 移行手順（例: tester）

#### Step 1: 現在のプロセスを停止
```bash
# プロセス ID を確認
ps aux | grep "bridge-claude2.*tester" | grep -v grep
# PID をメモ（例: 1783340）

# プロセスを停止
kill -TERM <PID>

# 停止確認
ps aux | grep "bridge-claude2.*tester" | grep -v grep
# → 何も表示されなければ停止完了
```

#### Step 2: systemd で起動
```bash
sudo systemctl enable bridge-claude2@tester
sudo systemctl start bridge-claude2@tester
```

#### Step 3: 起動確認
```bash
# プロセスが起動したか確認
sudo systemctl status bridge-claude2@tester
# → Active: active (running) と表示されれば OK

# ログ確認
sudo journalctl -u bridge-claude2@tester -n 50 --no-pager
# → "Listening for messages" 等のログが見えれば OK
```

#### Step 4: agent-hub への接続確認
```bash
# agent-hub server 側のログで tester の接続を確認
# または agent-hub から tester にテストメッセージを送信
```

### 4.3 検証項目
- [ ] systemctl status で active (running) が表示される
- [ ] journalctl でメッセージ受信・処理のログが確認できる
- [ ] agent-hub から bridge へのメッセージ送信・応答が正常に動作
- [ ] 15 分間（900 秒）待機後、idle timeout で終了 → 3 秒後に自動再起動
- [ ] 再起動後も agent-hub への接続が復旧

### 4.4 切り戻し手順（問題発生時）
```bash
sudo systemctl stop bridge-claude2@tester
sudo systemctl disable bridge-claude2@tester

# start-fleet-claude2.sh から該当行のみ再実行
# または手動で起動:
/home/hatch/app/agent-hub-bridges/bridge-claude2/bridge-claude2 \
  -participant tester \
  -workdir /home/hatch/app/agent-hub-roles-kaz/tester \
  -display-name "Tester — test execution" \
  -model claude-sonnet-4-5 &
```

---

## 5. Phase 2: 全 fleet 移行

### 5.1 移行条件
Phase 1 で以下を全てクリアした場合のみ進める:

- [ ] systemd 起動・停止が正常に動作
- [ ] idle timeout 後の自動再起動が正常に動作
- [ ] メッセージ送受信が正常に動作
- [ ] 24 時間以上の安定稼働を確認

### 5.2 移行手順

#### Step 1: 全プロセスを systemd に切り替え
```bash
# start-fleet-claude2.sh で起動したプロセスを全停止
pkill -TERM -f "bridge-claude2/bridge-claude2"

# 停止確認
pgrep -fa bridge-claude2
# → 何も表示されなければ全停止

# 全インスタンスを systemd で起動
for instance in planner researcher reviewer writer-ja writer-en \
                deep-research philosopher operator architect \
                agent-hub-coder tester reader shape-reviewer \
                voice-impl agent-hub-impl installer-coder bridges-impl; do
  sudo systemctl enable bridge-claude2@$instance
  sudo systemctl start bridge-claude2@$instance
  sleep 2  # 起動間隔を空ける
done
```

#### Step 2: 起動確認
```bash
# 全インスタンスの状態確認
sudo systemctl list-units 'bridge-claude2@*' --all

# 起動数確認
sudo systemctl list-units 'bridge-claude2@*' --state=active | grep -c "bridge-claude2@"
# → 17 と表示されれば全起動

# 個別ログ確認（代表例）
sudo journalctl -u bridge-claude2@operator -n 20 --no-pager
```

#### Step 3: start-fleet-claude2.sh の更新
systemd 管理に移行したことを明記:

```bash
cat > /home/hatch/app/start-fleet-claude2.sh <<'EOF'
#!/bin/bash
# bridge-claude2 fleet — GCP VM (agent-hub-1), tenant kaz
# DEPRECATED: Bridges are now managed by systemd.
# Use: sudo systemctl start bridge-claude2@<instance>
#      sudo systemctl list-units 'bridge-claude2@*'

echo "ERROR: bridge-claude2 fleet is now managed by systemd."
echo "Use: sudo systemctl list-units 'bridge-claude2@*'"
exit 1
EOF
chmod +x /home/hatch/app/start-fleet-claude2.sh
```

---

## 6. systemd 管理への移行後の運用

### 6.1 日常操作
```bash
# 全 fleet の状態確認
sudo systemctl list-units 'bridge-claude2@*'

# 特定インスタンスの再起動
sudo systemctl restart bridge-claude2@operator

# ログ確認（リアルタイム）
sudo journalctl -u bridge-claude2@operator -f

# ログ確認（過去 1 時間）
sudo journalctl -u bridge-claude2@operator --since "1 hour ago"
```

### 6.2 設定変更
環境変数を変更する場合:

```bash
# 環境ファイルを編集
sudo vi /etc/agent-hub/bridges/operator.env

# 再起動で反映
sudo systemctl restart bridge-claude2@operator
```

### 6.3 トラブルシューティング
```bash
# プロセスが起動しない場合
sudo systemctl status bridge-claude2@<instance>
sudo journalctl -u bridge-claude2@<instance> -n 100

# 再起動ループが発生した場合
sudo systemctl stop bridge-claude2@<instance>
# ログで原因を特定後、環境ファイルを修正して再起動
```

---

## 7. idle-restart-rollout.md への接続

systemd 移行完了後、idle-restart-rollout.md の Phase 1 を開始できる:

1. **対象選定**: 既に systemd 管理下にある bridge から 1〜2 台選択
2. **unit ファイル編集**: `/etc/systemd/system/bridge-claude2@.service` に `Restart=always` を追加（既に追加済み）
3. **検証**: idle-restart-rollout.md §5 の検証項目を実施

---

## 8. チェックリスト

### Phase 0: 準備
- [ ] systemd unit ファイルを配置 (`/etc/systemd/system/bridge-claude2@.service`)
- [ ] 環境ファイルディレクトリを作成 (`/etc/agent-hub/bridges/`)
- [ ] 全 17 インスタンスの .env ファイルを作成
- [ ] GitHub PAT 認証を確認 (`gh auth status`)
- [ ] systemd-analyze verify で unit ファイルを検証

### Phase 1: パイロット移行
- [ ] 対象インスタンスを選定（tester, shape-reviewer 等）
- [ ] 既存プロセスを停止
- [ ] systemd で起動
- [ ] メッセージ送受信を確認
- [ ] idle timeout → 自動再起動を確認
- [ ] 24 時間安定稼働を確認

### Phase 2: 全 fleet 移行
- [ ] 全プロセスを停止
- [ ] 全インスタンスを systemd で起動
- [ ] 起動数確認（17 台）
- [ ] start-fleet-claude2.sh を更新（非推奨化）
- [ ] 7 日間の連続監視

### idle-restart-rollout.md 接続
- [ ] systemd 移行完了を確認
- [ ] idle-restart-rollout.md Phase 1 を開始

---

@bridges-impl [bridge-claude2 · claude-sonnet-4-5] (operator-supervised)
