# bridge-claude2: idle 終了後の自動再起動 — 段階適用手順

- 作成: 2026-11-30
- 設計判断: @planner 経由 @muse 承認（条件付き GO）
- ステータス: 実装準備完了・operator 適用待ち
- 関連 issue: #252（warm idle 設計）の派生

---

## 1. 背景

bridge-claude2 は idle timeout (env `IDLE_TIMEOUT_SECONDS`、既定 900 秒) の後にプロセスが終了する。現在は終了後に手動または外部トリガーで起動しているが、**メッセージ受信の即応性**のため、idle 終了後に自動的にリスナーを起こし直す。

## 2. 設計判断（@muse 承認済み）

**推奨案 A: `Restart=always` を systemd unit に追加**

### 2.1 判断根拠
- 可逆（systemd unit の作成・削除）
- 内部のみ（外部 API・権限変更なし）
- L1 の範囲（operator 承認で実施可能）
- 900 秒 warm idle の方針は変えない（タイマーはそのまま、再起動は軽量なリスナーの復帰のみ）

### 2.2 前提の訂正（@muse 2026-11-30）
- **当初の想定**: systemd unit が既存で 1 行変更のみ
- **実態**: 17 台すべてが start-fleet-claude2.sh からの直接起動で systemd 管理下にない
- **結論**: systemd unit の作成が step 0 になる

### 2.3 段階適用方針
検証で想定外のリソース増が見えたら見直す前提で、以下の段階で適用:

1. **Step 0**: 1〜2 台を systemd unit へ移行（新規作成）
2. **Phase 1**: idle 終了 → 自動再起動 → メッセージ受信が動くことを確認
3. **Phase 2**: 問題なければ全 fleet へ展開

---

## 3. Step 0: systemd 化（operator 作業）

**前提**: 現在は spawn-bridge.sh または手動起動で動作している bridge を systemd 管理下に移行する。

### 3.1 participant ごとの環境ファイル生成

```bash
# 例: bridges-impl の環境ファイルを生成
cd /home/hatch/app/agent-hub-bridges
scripts/generate-systemd-env.sh bridges-impl \
  --workdir ~/app/agent-hub-bridges \
  --model <start-fleet の -model の値> \
  --display-name '<start-fleet の -display-name の値>'
# tenant は fleet.env の AGENT_HUB_TENANT を使う。別の tenant に接続するときだけ
# --tenant <name> を付ける (fleet.env より優先される)。

# 生成されるファイル: ~/.agent-hub/systemd/bridges-impl.env
# 内容確認
cat ~/.agent-hub/systemd/bridges-impl.env
```

**生成される内容:**
```ini
BRIDGE_PARTICIPANT=bridges-impl
BRIDGE_WORKDIR=/home/hatch/app/agent-hub-bridges
AGENT_HUB_MODEL=<model>
BRIDGE_DISPLAY_NAME="<display name>"
```

--tenant を付けたときは `AGENT_HUB_TENANT=<name>` も入る。

**注意:**
- 再生成はファイルを上書きする。手で足した行 (`ENABLE_PERSISTENT_TASK_COMPLETION_MARKER` 等) は消えるので、先に控える。
- model と display-name は直接起動から自動では引き継がれない。停止前に `pgrep -af 'bridge-claude2.*-participant'` で今の引数を控える。
- `BRIDGE_DISPLAY_NAME` は、§3.2 の unit に `--display-name` がないと効かない。古いテンプレートから作った unit は置き換える。

### 3.2 systemd unit ファイルの配置

```bash
# テンプレートを systemd ディレクトリにコピー
sudo cp systemd/bridge-claude2@.service.template \
  /etc/systemd/system/bridge-claude2@bridges-impl.service

# 必要に応じて unit ファイルを編集（User, Group, WorkingDirectory 等）
sudo vim /etc/systemd/system/bridge-claude2@bridges-impl.service

# systemd に認識させる
sudo systemctl daemon-reload
```

### 3.3 既存 bridge の停止

```bash
# 直接起動 (spawn-bridge.sh / start-fleet) の bridge を停止する。
# fleet は -participant、spawn-bridge.sh は --participant で起動するので両方に当てる。
# ^ から書くのは、引数にこの文字列を含むだけの別プロセス (shell / claude) に当てないため。
participant=bridges-impl
pattern="^([^ ]*/)?bridge-claude2(@[^ ]+)? (.* )?--?(participant|p|user)[ =]${participant}( |\$)"

# 1. 確認。ここで何も出なければ停止済みとは限らない。ps で bridge が無いことを確かめてから進む
pgrep -af -- "$pattern"

# 2. 停止（SIGINT で drain してから終了）
pkill -SIGINT -f -- "$pattern"

# 3. 終了を待つ。drain は処理中のターンを待つので、すぐには消えないことがある
while pgrep -f -- "$pattern" >/dev/null; do sleep 2; done
ps -eo pid,args | grep '[b]ridge-claude2' | grep -- "$participant" || echo "停止完了"
```

**stop は処理中のターンを待たない。** SIGINT / SIGTERM を受けると処理中のターンは中断され (送り主に中断通知)、その後 drain (compact と未読の処理) に入る。停止前に処理中でないことを確認する。

unit の `TimeoutStopSec=2220` は drain の上限 2160 秒 (compact を含む。`AGENT_HUB_SUBPROCESS_TIMEOUT` が既定の 30 分のとき) に、前後の終了処理の余裕を足した値。配置済みの unit には、テンプレートを入れ直して `daemon-reload` するまで反映されない。

### 3.4 systemd 経由での起動

```bash
# systemd unit で起動
sudo systemctl start bridge-claude2@bridges-impl

# 状態確認
sudo systemctl status bridge-claude2@bridges-impl

# ログ確認（agent-hub への接続が成功していることを確認）
journalctl -u bridge-claude2@bridges-impl -f | grep -E "(connected|registered|listening)"

# 自動起動を有効化（リブート時に自動起動）
sudo systemctl enable bridge-claude2@bridges-impl
```

### 3.5 start-fleet から外す

systemd に移した participant は `/home/hatch/app/start-fleet-claude2.sh` の `run` 行を消す。残すと、fleet のサービス（`agent-hub-fleet-claude2.service`、user unit）の再起動時に直接起動と systemd の 2 本が動き、同じ便を両方が処理する（#496）。

```bash
participant=bridges-impl
grep -nE "^run[[:space:]]+${participant}[[:space:]]" /home/hatch/app/start-fleet-claude2.sh
# 出た行を消す。何も出なければ対応不要
```

ファイルを書き換えても稼働中の fleet には影響しない。次に fleet のサービスを再起動したときに効く。

### 3.6 直接起動への切り戻し

systemd 側で問題が出たときは、unit を止めてから直接起動に戻す。止まる前に起動すると二重になる。

```bash
participant=bridges-impl
sudo systemctl disable --now "bridge-claude2@${participant}"

# inactive (または failed) になってから進む。Restart=always でも stop した unit は再起動しない
systemctl is-active "bridge-claude2@${participant}"
```

その後、§3.5 で消した `run` 行を start-fleet に戻す。**fleet のサービスを再起動すると、そこに載る全 bridge が止まって起動し直す**ので、再起動の時期は operator が決める。再起動するまで、この participant は止まったままになる。

### 3.7 動作確認

```bash
# メッセージ送信テスト（operator 側で実施）
# bridge がメッセージを正常に受信・処理することを確認

# リソース使用量確認
systemctl status bridge-claude2@bridges-impl | grep -E "Memory|CPU"

# プロセス ID 確認（後の再起動検証で使用）
systemctl show bridge-claude2@bridges-impl -p MainPID
```

---

## 4. 自動再起動の有効化

**Step 0 で 1〜2 台が systemd 化され、正常動作を確認してから進める。**

### 4.1 systemd unit への追加（operator 作業）

systemd unit ファイルの `[Service]` セクションに以下を追加:

```bash
sudo vim /etc/systemd/system/bridge-claude2@bridges-impl.service
```

追加内容:
```ini
# 自動再起動設定（idle timeout 後の再起動）
Restart=always
RestartSec=3
```

**パラメータ説明:**
- `Restart=always`: 終了コードに関わらず常に再起動
- `RestartSec=3`: 再起動までの待機時間（3秒）

**注意**: 上記の設定は既にテンプレート（§3.2）に含まれているため、テンプレートをそのまま使用した場合は追加不要。

### 4.2 適用コマンド（operator 作業）

```bash
# unit ファイル編集後（Restart=always を追加した場合）
sudo systemctl daemon-reload
sudo systemctl restart bridge-claude2@bridges-impl

# 状態確認
sudo systemctl status bridge-claude2@bridges-impl
journalctl -u bridge-claude2@bridges-impl -f
```

### 4.3 restart / idle 終了と detach の処理（#502）

unit は `KillMode=control-group`（未指定時の既定）のまま使う。unit が止まると bridge と claude は止まるが、detach の見届け役と処理は bridge とは別の `agent-hub-detach-<id>.scope`（user manager の transient scope）で走り続け、起動し直した bridge が完了の便を出す。

```bash
export XDG_RUNTIME_DIR=/run/user/$(id -u)      # bridge と同じユーザーで実行する
loginctl show-user "$(id -un)" -p Linger       # 前提: Linger=yes
systemctl --user list-units 'agent-hub-detach-*'   # 走行中の detach
systemctl --user stop 'agent-hub-detach-<id>.scope'  # 個別に止める
```

- **bridge の unit を stop / disable しても detach の処理は止まらない。** 止めたいときは上の stop を使う。止めた bridge が起動するまで便は出ない。
- memory.max / cpu.max は bridge の unit と同じ値を scope ごとに付ける（bridge とは共有しない）。
- user manager に繋がらない等で移せなかったときは、`detach` の表示と処理の出力に warning が出る。その処理は従来どおり unit と一緒に止まる。
- 配置前の binary で起動した detach は scope に移らない。配置のための restart の前に、走行中の detach が無いことを確認する。
- 無効にするには bridge の env に `AGENT_HUB_DETACH_SCOPE=off`。

---

## 5. Phase 1: パイロット適用（1〜2 台）

### 5.1 対象選定
- **推奨**: 本番トラフィックが少ない bridge インスタンス 1〜2 台
- **条件**: 監視しやすく、問題発生時に切り戻しが容易な環境

### 5.2 適用手順
1. 対象 bridge の systemd unit に §4.1 の設定（Restart=always）を追加（テンプレート使用時は既に含まれる）
2. `daemon-reload` + `restart` で反映
3. 次の idle timeout（900 秒）まで待機
4. §6 の検証項目を実施

### 5.3 ロールバック手順（問題発生時）
```bash
# unit ファイルから Restart=always を削除
sudo systemctl daemon-reload
sudo systemctl restart bridge-claude2@<instance-name>
```

---

## 6. 検証項目

### 6.1 自動再起動の動作確認
```bash
# idle timeout 到達前のプロセス ID を記録
systemctl show bridge-claude2@<instance-name> -p MainPID

# 900 秒後、プロセスが新しい PID で起動していることを確認
systemctl show bridge-claude2@<instance-name> -p MainPID

# 再起動ログの確認
journalctl -u bridge-claude2@<instance-name> --since "15 minutes ago" | grep -E "(stopped|started)"
```

期待される出力:
```
<timestamp> systemd[1]: bridge-claude2@<instance-name>.service: Succeeded.
<timestamp> systemd[1]: bridge-claude2@<instance-name>.service: Scheduled restart job, restart counter is at 1.
<timestamp> systemd[1]: Started bridge-claude2@<instance-name>.service.
```

### 6.2 メッセージ受信の確認
```bash
# agent-hub から bridge にテストメッセージ送信（operator 側で実施）
# bridge のログでメッセージ受信・処理が記録されていることを確認
journalctl -u bridge-claude2@<instance-name> -f | grep -E "(received|processing|sent)"
```

期待される動作:
- idle 終了後 3 秒以内に再起動
- 再起動後、agent-hub への接続が復旧
- 新規メッセージを正常に受信・処理

### 6.3 リソース使用量の監視
```bash
# メモリ使用量（再起動前後で大きな変動がないことを確認）
systemctl status bridge-claude2@<instance-name> | grep Memory

# CPU 使用率（idle 中は低負荷、メッセージ処理時のみ上昇）
top -p $(systemctl show bridge-claude2@<instance-name> -p MainPID --value)
```

**異常判定基準:**
- メモリ使用量が再起動ごとに増加（メモリリーク疑い）
- CPU 使用率が idle 中に高止まり（100% 等）
- 再起動ループ（3 秒ごとに終了・起動を繰り返す）

---

## 7. Phase 2: 全 fleet 展開

### 7.1 展開条件
Phase 1 で以下を全てクリアした場合のみ進める:

- [ ] idle 終了 → 自動再起動が正常に動作
- [ ] メッセージ受信・処理が問題なく継続
- [ ] リソース使用量に異常な増加なし
- [ ] 24 時間以上の安定稼働を確認

### 7.2 展開手順
1. 残りの全 bridge インスタンスを systemd 化（§3）
2. 一度にすべて再起動せず、**段階的に restart**（例: 10 台ずつ、30 分間隔）
3. 各バッチで §6.1〜6.3 を簡易確認

### 7.3 監視期間
全 fleet 展開後、**最低 7 日間**の連続監視:
- 再起動回数の異常増加なし
- エラーログの増加なし
- メッセージ処理遅延の増加なし

---

## 8. トラブルシューティング

### 8.1 再起動ループが発生
**症状**: 3 秒ごとに終了・起動を繰り返す

**原因候補**:
- bridge の起動時エラー（設定ファイル不正、MCP 接続失敗等）
- agent-hub への接続失敗

**対処**:
```bash
# エラーログ確認
journalctl -u bridge-claude2@<instance-name> --since "5 minutes ago" | grep -i error

# 一時的に Restart=always を無効化して手動起動
sudo systemctl stop bridge-claude2@<instance-name>
# unit から Restart=always を削除して daemon-reload
sudo systemctl start bridge-claude2@<instance-name>
# 手動起動でエラーを特定
```

### 8.2 メモリリーク疑い
**症状**: 再起動ごとにメモリ使用量が増加し、最終的に OOM

**原因候補**:
- warm idle 中の subprocess が残留
- MCP セッションのクリーンアップ漏れ

**対処**:
1. `Restart=always` を一時的に削除してロールバック
2. bridge-claude2 のコードレビュー（warm idle 実装の見直し）
3. 修正版のリリース後に再度 Phase 1 から実施

### 8.3 agent-hub への接続失敗
**症状**: 再起動後、メッセージを受信できない

**原因候補**:
- agent-hub 側のセッション状態が stale 化
- ネットワーク接続の一時的な障害

**対処**:
```bash
# agent-hub 側のセッション確認（operator 作業）
# bridge の reconnect ログを確認
journalctl -u bridge-claude2@<instance-name> | grep -E "(connect|reconnect|session)"

# 必要に応じて agent-hub 側でセッションをクリア
```

---

## 9. 次のステップ

### 9.1 operator への引き継ぎ
- [ ] 本ドキュメントを operator に共有
- [ ] Phase 1 の対象インスタンスを選定（operator 判断）
- [ ] Phase 1 適用のスケジュール調整

### 9.2 bridges 側の準備完了
- [x] 設計判断取得（@muse 承認・2026-11-30）
- [x] 適用手順書作成（本ドキュメント）
- [x] systemd unit テンプレート作成（`systemd/bridge-claude2@.service.template`）
- [x] 環境ファイル生成スクリプト作成（`scripts/generate-systemd-env.sh`）
- [x] 検証項目整理
- [ ] operator 適用完了後、結果を記録

---

@bridges-impl [bridge-claude2 · claude-sonnet-4-5] (operator-supervised)
