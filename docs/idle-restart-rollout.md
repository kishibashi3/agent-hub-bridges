# bridge-claude2: idle 終了後の自動再起動 — 段階適用手順

- 作成: 2026-11-30
- 設計判断: @planner 経由 @muse 承認（条件付き GO）
- ステータス: 実装準備完了・operator 適用待ち
- 関連 issue: #252（warm idle 設計）の派生

---

## 1. 背景

bridge-claude2 は `AGENT_HUB_WARM_IDLE=900s` で idle timeout 後にプロセスが終了する。現在は終了後に手動または外部トリガーで起動しているが、**メッセージ受信の即応性**のため、idle 終了後に自動的にリスナーを起こし直す。

## 2. 設計判断（@muse 承認済み）

**推奨案 A: `Restart=always` を systemd unit に追加**

### 2.1 判断根拠
- 可逆（unit 1 行の追加）
- 内部のみ（外部 API・権限変更なし）
- L1 の範囲（operator 承認で実施可能）
- 900 秒 warm idle の方針は変えない（タイマーはそのまま、再起動は軽量なリスナーの復帰のみ）

### 2.2 段階適用方針
検証で想定外のリソース増が見えたら見直す前提で、以下の段階で適用:

1. **Phase 1**: 1〜2 台に適用
2. **検証**: idle 終了 → 自動再起動 → メッセージ受信が動くことを確認
3. **Phase 2**: 問題なければ全 fleet へ展開

---

## 3. 実装内容

### 3.1 systemd unit への追加（operator 作業）

bridge-claude2 の systemd unit ファイル（通常 `/etc/systemd/system/bridge-claude2@.service` または類似パス）の `[Service]` セクションに以下を追加:

```ini
[Service]
Restart=always
RestartSec=3
```

**パラメータ説明:**
- `Restart=always`: 終了コードに関わらず常に再起動
- `RestartSec=3`: 再起動までの待機時間（3秒）

### 3.2 適用コマンド（operator 作業）

```bash
# unit ファイル編集後
sudo systemctl daemon-reload
sudo systemctl restart bridge-claude2@<instance-name>

# 状態確認
sudo systemctl status bridge-claude2@<instance-name>
journalctl -u bridge-claude2@<instance-name> -f
```

---

## 4. Phase 1: パイロット適用（1〜2 台）

### 4.1 対象選定
- **推奨**: 本番トラフィックが少ない bridge インスタンス 1〜2 台
- **条件**: 監視しやすく、問題発生時に切り戻しが容易な環境

### 4.2 適用手順
1. 対象 bridge の systemd unit に §3.1 を追加
2. `daemon-reload` + `restart` で反映
3. 次の idle timeout（900 秒）まで待機
4. §5 の検証項目を実施

### 4.3 ロールバック手順（問題発生時）
```bash
# unit ファイルから Restart=always を削除
sudo systemctl daemon-reload
sudo systemctl restart bridge-claude2@<instance-name>
```

---

## 5. 検証項目

### 5.1 自動再起動の動作確認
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

### 5.2 メッセージ受信の確認
```bash
# agent-hub から bridge にテストメッセージ送信（operator 側で実施）
# bridge のログでメッセージ受信・処理が記録されていることを確認
journalctl -u bridge-claude2@<instance-name> -f | grep -E "(received|processing|sent)"
```

期待される動作:
- idle 終了後 3 秒以内に再起動
- 再起動後、agent-hub への接続が復旧
- 新規メッセージを正常に受信・処理

### 5.3 リソース使用量の監視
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

## 6. Phase 2: 全 fleet 展開

### 6.1 展開条件
Phase 1 で以下を全てクリアした場合のみ進める:

- [ ] idle 終了 → 自動再起動が正常に動作
- [ ] メッセージ受信・処理が問題なく継続
- [ ] リソース使用量に異常な増加なし
- [ ] 24 時間以上の安定稼働を確認

### 6.2 展開手順
1. 残りの全 bridge インスタンスに §3.1 を適用
2. 一度にすべて再起動せず、**段階的に restart**（例: 10 台ずつ、30 分間隔）
3. 各バッチで §5.1〜5.3 を簡易確認

### 6.3 監視期間
全 fleet 展開後、**最低 7 日間**の連続監視:
- 再起動回数の異常増加なし
- エラーログの増加なし
- メッセージ処理遅延の増加なし

---

## 7. トラブルシューティング

### 7.1 再起動ループが発生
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

### 7.2 メモリリーク疑い
**症状**: 再起動ごとにメモリ使用量が増加し、最終的に OOM

**原因候補**:
- warm idle 中の subprocess が残留
- MCP セッションのクリーンアップ漏れ

**対処**:
1. `Restart=always` を一時的に削除してロールバック
2. bridge-claude2 のコードレビュー（warm idle 実装の見直し）
3. 修正版のリリース後に再度 Phase 1 から実施

### 7.3 agent-hub への接続失敗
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

## 8. 次のステップ

### 8.1 operator への引き継ぎ
- [ ] 本ドキュメントを operator に共有
- [ ] Phase 1 の対象インスタンスを選定（operator 判断）
- [ ] Phase 1 適用のスケジュール調整

### 8.2 bridges 側の準備完了
- [x] 設計判断取得（@muse 承認）
- [x] 適用手順書作成（本ドキュメント）
- [x] 検証項目整理
- [ ] operator 適用完了後、結果を記録

---

@bridges-impl [bridge-claude2 · claude-sonnet-4-5] (operator-supervised)
