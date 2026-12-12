# Changelog

All notable changes to `agent-hub-bridges` are recorded here. Format follows
[Keep a Changelog 1.1.0](https://keepachangelog.com/en/1.1.0/) (`Added` →
`Changed` → `Deprecated` → `Removed` → `Fixed` → `Security`). The project
adheres loosely to [Semantic Versioning](https://semver.org/); breaking
changes between minor versions are possible until `v1.0.0`.

## [Unreleased]

### Added — bridge-gemini2: Antigravity CLI runner (issue #572 M2 PR 2)

- agy 1.5.30 の一回実行用に `--probe` を追加。標準入力で渡した prompt に対する JSONL の終了状態、usage、tool の開始と終了、agent-hub の返信結果を読み取る。
- 席の HOME の `.gemini/config/mcp_config.json` に `serverUrl` と participant・tenant のヘッダーを設定する。PAT は mode 0600 の設定ファイルに書き、agy の環境変数から外す。席の HOME で Antigravity CLI にログインして使う。

### Added — bridge-gemini2: 骨組み (issue #572 M2 PR 1)

- 新しい module `bridge-gemini2`。フラグ (`--participant`、`--gemini-auth=login|api-key`、`--gemini-api-key-file`)、席の HOME の準備 (起動のたびに `settings.json` を書き直す。login ならホストの `~/.gemini/oauth_creds.json` を席へコピーする。gemini-cli は rename で更新するので symlink にしない)、subprocess の env の組み立てだけ。runner・worker・delivery は後続の PR。起動しても終了コード 3 で止まり、便は取らない。
- `settings.json` に PAT・API key の実値は書かず、header は `${VAR}` の参照にする。shell tool への env は `environmentVariableRedaction` で `GITHUB_PAT`・`GEMINI_API_KEY` を落とす (gemini-cli 0.73.0 のソース読み。実接続は PR 2 で確かめる)。
- CI の go test 対象に追加。release・deploy の対象には、動くようになる PR 4 で足す。

### Changed — bridge-claude2: `--delivery` の既定を `pull` にする (issue #562)

- 既定が `push` から `pull` に変わる。bridge は本文を載せず起こすだけで、席が `get_messages` / `get_thread` で引く。従来の挙動は `--delivery push` か `export AGENT_HUB_DELIVERY=push` で戻せる。`pull` ではスレッドの文脈を bridge が引かないので、`AGENT_HUB_CONTEXT_STAGE=thread|root` は効かない。

### Fixed — bridge-claude2: detach 周りの小さな改善 5 件 (issue #551)

- 見届け役を起動できなかった記録 (pid なし) を、重複の判定で走行中とみなさない。再試行が `already running pid=0` で止まらない。
- 引き継いだ detach の文は最初のターンの prompt にだけ載せる (継続ターンで毎回出て、終わった後も「走行中」と出ていた)。
- spool のロックは、記録を書き終えたらすぐ外す (`describeDetachScope` の待ちの間、`adoptDetaches` を止めない)。
- 引き継いだ detach (`adopted`) は、新しいタスクの待ちの対象にしない。結果は、終わっていればそのタスクに渡る。長く走る前の処理で、新しいタスクの最初のターンが止まらない。
- 引き継いだ detach は、同じコマンドを同じ cwd で `detach` し直すと `adopted` が外れ、そのタスクが終わりを待つ対象に戻る (引き継ぎの案内文もそう書く)。待つだけのときに、ターンを使い切らずに済む。
- spool の dir が無い席の `adoptDetaches` は、WARN を出さずに戻る。それ以外のロック失敗は WARN のまま。

### Fixed — bridge-codex2: 同じ detach を重ねて起動しない (issue #549 項目 2)

- 同じ依頼主・同じ cwd・同じコマンド (argv の完全一致) の `detach` が走行中なら、新しく起動せず既存の id を返す (結果の便は今回の依頼に宛て直す)。bridge-claude2 (#547) と同じ挙動。spool の dir ロック (`.lock`) の下で判定する。
- 既定は「拒否」ではなく「合流」(終了コード 0、出力に `already running`)。非 0 にすると席が失敗と取り、コマンドの綴りを変えて再起動して抑止をすり抜けるため。
- 範囲外: 完了マーカー・待ちの間のターン不消費 (codex2 に永続タスクのループが無い)、再開時の引き継ぎ (項目 3)。別に判断する。

### Fixed — bridge-claude2: detach の結果が起動元のタスクに戻り、同じ検査が重ねて起動されない (issue #547)

- 永続化タスク (完了マーカー有効) は、そのタスクが流した `detach` が走行中のあいだ、再プロンプトせずに終わるのを待つ。待つ間はターンも時間予算も使わず (上限 4 時間)、終わったら結果を次のターンの prompt に載せる。通常の受信便の後ろには並ばない。
- 同じ席・同じ依頼主・同じ cwd・同じコマンド (argv の完全一致) の `detach` が走行中なら、新しく起動せず既存の id を返す (結果の便は今回の依頼に宛て直す)。spool の dir ロック (`.lock`) の下で判定する。
- 永続化タスクの始めに、同じ依頼主の未回収 (`.notified` なし) の detach を spool から照合して prompt に載せる。走行中のものは id・コマンドを示し、終了済みのものは結果を渡す (便は出したことにする)。
- bridge-codex2 にも同じ形 (detach の便がループの空きを待つ) がある。本 PR の対象外。別の issue で扱う。

### Added — bridge-claude2 / bridge-codex2: `--gh-read-token-file` (issue #545 R1-b)

内側のプロセスの GitHub 認証を、読み取り専用の鍵だけにする flag (既定 off。off のとき env は変わらない)。on のとき spawn ごとに鍵ファイル (絶対 path・mode 0600) を読み、`GH_TOKEN` を鍵の値に差し替え (`GITHUB_TOKEN` は消す)、`GH_CONFIG_DIR` を `<journal dir>/gh-read/<participant>` の空の dir にして、共有の `hosts.yml` (書き込みの token) に `gh` が届かないようにする。鍵ファイルが無い・mode 違い・空のときは書き込みの token に戻らず、`GH_TOKEN` なしで spawn して ERROR を出す。`GITHUB_APP_*` (IAT) と同時指定、または相対 path のときは起動しない。設計: `docs/design-github-gateway.md` §3.6・§10.1。

### Fixed — github-gateway: 判定の途中で落ちた依頼を再起動のたびに再判定しない (issue #540)

起動時 (`recover`) に、前の起動が判定の途中で落ちて `queued` のまま残った行を `interrupted` で断り (`decision=denied`・返信を残す)、再配送されても既読にするだけにした。判定そのものが落ちる依頼で、`request_ttl` (既定 30 分) まで再起動が繰り返されるのを止める。却下は監査に残り、誤って断った場合は送り手が送り直せば足りる。

### Fixed — github-gateway: footer の描画の確認が表でメモリを使い切る (issue #538)

GFM の表は、本文の行の足りないセルを列数まで空のセルで埋めるので、セルの数が 列 × 行 になる (3000 列 × 15000 行の 42,004 字で 4 GiB を超えた)。確認に使う parser の表を、goldmark v1.8.7 の `extension/table.go` を写して本文の行を埋めないものに替えた (`internal/gateway/table.go`)。確認は semaphore で同時 1 件にした。確認の結果は変わらない (写し元との比較の試験あり)。

### Added — github-gateway: GitHub ゲートウェイ peer の骨格 (issue #407 I1)

`packages/github-gateway` (Go)。非エージェント peer `@github` が DM の `/` コマンドを受け、表 (`policy.yaml`) で判定し、owner ごとの鍵 (構成 C0) で実行して SQLite に監査を残す。実行できる op は `/ping` と `issue.comment` だけ。既存の bridge の動作は変わらない (まだ起動していない)。

### Added — bridge-claude2: 永続化タスクの中だけの `--resume` (issue #514)

`ENABLE_PERSISTENT_TASK_RESUME=true` (既定は無効) で、継続ターンが同じタスクの前のターンの CLI session を `--resume` する。完了マーカー (`ENABLE_PERSISTENT_TASK_COMPLETION_MARKER=true`) が有効なときだけ効く (無効なら起動ログに warning)。
- session id はタスクの中だけで持つ。次のタスクには引き継がない。段 `root` の対応表にも書かない
- resume したターンの継続プロンプトには元のタスクを付けない
- assistant イベントの前に query が失敗したら、同じターンを fresh で 1 回だけやり直す (ログ: `[persistent] resume failed, falling back to fresh`)。停止・usage limit・`SubprocessTimeout` ではやり直さない (issue #517)
- `--resume` した query の `total_cost_usd` は session の累計で返るので、span の `gen_ai.usage.cost_usd` は前のターンとの差分にする。返った session id が resume した id と違うときは付けない。CLI が返した生の値は `[persistent] turn session` のログに出す (issue #517)

### Changed — bridge-claude2: 完了マーカーの UUID 処理を SDK の `taskcompletion` に置き換え (issue #514)

bridge の自前実装 (`extractCompletionUUID` / `generateTaskUUID` / `validateUUIDv4`) を削除し、SDK の `ExtractCompletionUUID` / `GenerateTaskUUID` を使う。マーカーの形式と判定は変わらない。

### Added — bridge-codex2: token usage と tool ごとの child span (issue #512)

root span の `gen_ai.usage.*` に `turn.completed.usage` の値を載せ、`tool.<name>` の child span を出す (属性は #510 と同じ)。
- `tool.name` は `command_execution` / `file_change` / `web_search`、MCP は `mcp__<server>__<tool>`
- `input_tokens` は cache read を含まない (bridge-claude2 と同じ)。resume した便は thread の累計から前回分を引く。前回の累計は `CODEX_HOME/.bridge_thread_usage.json` に保存する
- 値が分からない便 (`turn.completed` が無い、resume したのに前回の累計が無い) は `gen_ai.usage.*` を付けない。`turn.completed` が出なかった便の分は、同じ thread の次の便に含まれる
- `cost_usd` と実応答モデル名は codex の JSONL に無いので付けない
- 段 `root` の累積 token に実数が入るようになる

### Added — bridge-claude2: tool_use ごとの child span (issue #510)

root span の下に `tool.<name>` の span を出す (`message.id` / `tool.name` / `tool.args.<key>` / `duration_ms`)。`tool_result` が来なかった tool_use は出さない。
- `tool.args.<key>` の値は、列挙した引数 (path / command / url / pattern / 宛先・message ID など) だけを出し、それ以外は `***`。Python 版 (機密らしい key 名だけを伏せる) より厳しい
- 機密らしい文字列を含む値は丸ごと `***`。`command` は 2 行目以降・heredoc・空白を含む引用符の中身を落とし、`url` は userinfo / query / fragment を落とす
- 値の検出はパターン一致なので、形の決まっていない secret は拾えない

### Fixed — systemd: bridge-claude2 の unit テンプレートと手順書

- `TimeoutStopSec` を 30 から 2220 に延長。30 秒では drain (最大 2160 秒) の途中で強制終了される
- `ExecStart` の `"${BRIDGE_WORKDIR:-}"` / `"${BRIDGE_DISPLAY_NAME:-}"` を `${VAR}` に修正。systemd は `${VAR:-}` を展開せず、文字列のまま引数に渡す
- 手順書の idle timeout の env 名を、bridge が読む `IDLE_TIMEOUT_SECONDS` に修正

### Added — client-litellm: LiteLLM 経由の stateless クライアント (issue #503)

repo 直下の独立した Python package `client-litellm/`。旧 `agent-hub-client-litellm` の復元ではなく新規実装。
- 1 便 = 1 completion。send の成功後にだけ ack する。推論ホスト停止などの間の便は未読のまま残す
- 同じ host の二重起動は flock で拒否する。別の host の二重起動は防げない
- 既存の bridge と server に変更はない

### Fixed — bridge-codex2: systemd 管理下の bridge が restart / stop すると detach の処理も止まる (issue #505)

detach の見届け役が、処理を起動する前に自分を `systemd --user` の scope (`agent-hub-detach-<id>.scope`) に移す。bridge-claude2 の #502 と同じ対処。
- bridge の unit (KillMode 等) は変えない。codex はこれまでどおり unit と一緒に止まる
- 動作の変化: bridge の unit を stop しても detach の処理は止まらない (`XDG_RUNTIME_DIR=/run/user/<uid> systemctl --user stop 'agent-hub-detach-<id>.scope'` で個別に止める)
- unit の memory.max / cpu.max と同じ値を scope ごとに付ける
- 移せないときは従来どおり走らせ、detach の表示と処理の出力に warning を出す。`AGENT_HUB_DETACH_SCOPE=off` で無効
- systemd で起動していない環境 (macOS 等) の動作は変わらない
- scope の Description に "(codex)" を含めて識別しやすくした

### Fixed — bridge-claude2: systemd 管理下の bridge が restart / idle 終了すると detach の処理も止まる (issue #502)

detach の見届け役が、処理を起動する前に自分を `systemd --user` の scope (`agent-hub-detach-<id>.scope`) に移す。
- bridge の unit (KillMode 等) は変えない。claude はこれまでどおり unit と一緒に止まる
- 動作の変化: bridge の unit を stop しても detach の処理は止まらない (`XDG_RUNTIME_DIR=/run/user/<uid> systemctl --user stop 'agent-hub-detach-<id>.scope'` で個別に止める)
- unit の memory.max / cpu.max と同じ値を scope ごとに付ける
- 移せないときは従来どおり走らせ、detach の表示と処理の出力に warning を出す。`AGENT_HUB_DETACH_SCOPE=off` で無効
- systemd で起動していない環境 (macOS 等) と bridge-codex2 の動作は変わらない

### Fixed — bridge-claude2: 内側の `mark_as_read(all=true)` で別の bridge の便が消える / 二重に渡る (issue #497)

内側の claude の `mark_as_read(all=true)` を PreToolUse フックで deny する。`message_id` / `message_ids` の指定は従来どおり使える。
- deny した呼び出しは「残りの便を自分側の既読とみなす」判定に数えない
- 手動セッションの `all=true` は対象外

### Added — bridge-claude2: 同じ handle の別の bridge が先に取った便を claude に渡さない (issue #497、段階 1)

hub の `mark_as_read` が返す `newly_marked` が false なら渡さない。
- 自分側が付けた既読 (limit 復帰時の便、内側の claude の `mark_as_read(all=true)`) は区別して従来どおり渡す
- `newly_marked` を返さない hub、`mark_as_read` がエラーのときは従来どおり渡す
- スラッシュコマンドは対象外
- agent-hub-sdk を更新 (3 module)。bridge-codex2 / bridge-tmux の動作は変わらない

### Fixed — systemd: tenant / model / display-name が渡らない、停止手順が直接起動の bridge に当たらない

- `generate-systemd-env.sh --tenant` は bridge が読まない `BRIDGE_TENANT` を書いていた。`AGENT_HUB_TENANT` に変更 (指定すると fleet.env より優先される)
- `--model` (`AGENT_HUB_MODEL`) と `--display-name` (`BRIDGE_DISPLAY_NAME`) を追加。unit は `--display-name` を渡す
- `docs/idle-restart-rollout.md` §3.3 の検索を `-participant` / `--participant` の両方に対応
- 配置済みの unit と env ファイルは自動では変わらない。反映には unit の置き換えと env への追記が必要

### Fixed — bridge-claude2: 通常の依頼で detach が起動できない / 返信なしの差し戻しが効かない (issue #395, #393)

#451 で `handleOne` が `runPromptReport` を通らず `runPersistentTask` を呼ぶようになり、処理中の依頼が ctx に載らなくなっていた。
- `runPersistentTask` で `withInbound` を呼び、`AGENT_HUB_DETACH_SESSION` / `AGENT_HUB_DETACH_CAUSED_BY` を claude に渡す
- 完了マーカーが無効 (既定) のとき `withReplyCheck` を載せ、Stop フックの差し戻しを効かせる。有効なときは載せない (途中ターンを差し戻さないため)
- テスト追加: `persistent_ctx_test.go`

### Fixed — bridge-claude2: warm idle タイマーが発火しない / 発火しても終わらない (issue #483)

空の inbox の safety-net poll でも idle タイマーを戻していたため発火せず、発火しても再接続して終わらなかった。修正は 47d84ee。
- SSE ループでは便を処理したときだけリセットする。limit 休眠明けのリセットは残す
- `errIdleTimeout` を `runWorker` で検出して終了する
- テスト追加: `runworker_idle_test.go` (6 ケース)

### Added — bridge-claude2: detach ファイルの自動削除機能 (issue #424)

便を出し終わった (`.notified` がある) detach ファイルを指定日数経過後に自動削除する。
未配送のファイル (`.notified` なし) は削除されず、次回 bridge 起動時に配送される。

- 環境変数 `AGENT_HUB_DETACH_RETENTION_DAYS` で保持期間を設定可能 (デフォルト 7 日)
- `cleanupOldDetachFiles` 関数を `deliverDetachNotices` から定期的に呼び出し
- `.notified` フラグがついてから指定日数経過したファイル (`.json`, `.log`, `.done.json`, `.notified`) を削除
- `.done.json` が無い (LOST) 場合は開始時刻から判定
- `retentionDays <= 0` のときは削除を無効化
- テスト追加: `TestCleanupOldDetachFiles_*` (3 ケース)

### Fixed — TestDetach_LostSupervisor_ChildStillRunning が子プロセスを残す問題 (issue #474)

`TestDetach_LostSupervisor_ChildStillRunning` が子プロセスを残す問題を修正。
テストが終了しても、gate ファイルを待つ bash ループが残り続けていた。

- テスト終了時に `defer` でプロセスグループ全体に SIGKILL を送るように変更
- 修正対象: `bridge-claude2/cmd/bridge/detach_test.go` と `bridge-codex2/cmd/bridge/detach_test.go`
- これにより、テストを繰り返し実行してもプロセスが蓄積しなくなる

関連: #476 (52 個の残プロセスの根本原因)

### Fixed — bridge-codex2: detach spool・journal・codex-home を tenant で分離 (issue #436)

bridge-codex2 の記録ファイル・ディレクトリ（journal / detach spool / codex-home）が
tenant で分離されていなかった問題を修正。bridge-claude2 の実装に合わせて、tenant 指定時は
`<tenant>__<user>` をキーとして使用するようにした。

- **tenant 指定時のキー**: `<tenant>__<user>` を記録ファイル・ディレクトリ名に使用
  （例: `kaz__bot.journal`, `~/.agent-hub/codex-home/kaz__bot/`）
- **tenant 未指定時**: 従来どおり `<user>` のみを使用（後方互換性維持）
- **旧ファイルからの自動移行**: tenant 指定時、起動時に旧名（`<user>` のみ）の記録があれば
  新名（`<tenant>__<user>`）に自動移行し、旧ファイルは `.pre-tenant` として退避
- **対象**: journal ファイル、detach spool ディレクトリ、codex-home ディレクトリの 3 箇所
- **tenant validation**: パス区切り文字を含む tenant 名は起動時にエラー

実装箇所:
- `statefile.go`: 新規作成（stateKey(), validateTenantForFileName(), migrateStateFiles()）
- `main.go`: tenant validation 追加、JournalDir フィールド追加、CodexHomeDir / DetachDir を
  stateKey() ベースに変更、migrateStateFiles() 呼び出し追加
- `journal.go`: newJournal() のコメント更新（key パラメータは user または tenant__user）
- `worker.go`: loadCursor() / saveCursor() / newJournal() を cfg.stateKey() に変更
- `*_test.go`: テストコードを cfg.stateKey() に統一
- `statefile_test.go`: 新規作成（tenant 分離のテスト）

関連: #430（レビューで指摘された Minor 1）、#288（claude2 の tenant 分離実装）

## [0.3.7] — 2026-11-29

### Added — bridge-claude2: warm idle タイムアウト（アイドル時の graceful shutdown）(issue #453)

メッセージ処理がないまま一定時間経過したら自動的に graceful shutdown する機能を追加。
fleet が稼働状況を監視して次の便が来たら再起動する前提で、使われていない bridge プロセスを
長時間維持しないための warm idle 戦略。

- **デフォルト 900 秒（15 分）のアイドルタイムアウト**: メッセージ処理が 15 分間ない場合、
  graceful shutdown する（exit code 0）。
- **環境変数 `IDLE_TIMEOUT_SECONDS` で設定可能**: 0 で無効化、正の数値で秒数指定。
  負の値はエラー。
- **メッセージ処理時にタイマーをリセット**: startup catchup / 通常メッセージ処理 / 
  limit resume のいずれかでメッセージを処理したら idle タイマーをリセット。
- **graceful shutdown**: idle timeout 時は `runGracefulDrain()` を呼び出して
  compact → 未処理メッセージ確認 → exit (issue #178 と同じ終了パス)。
- **完了マーカー機能（issue #252）と共存**: idle timeout は永続化タスクの完了マーカー機能と
  独立して動作する。永続化タスクで複数ターン処理中でも、ターン間の待機時間が idle timeout を
  超えたら終了する。

実装箇所:
- `main.go`: `Config.IdleTimeout` フィールド追加、`resolveIdleTimeout()` 実装
- `worker.go`: `runHubSession` に idle timer 追加、SSE ループに idle timeout ケース追加
- `main_test.go`: `TestResolveIdleTimeout` 追加

関連: #252（永続化タスクの完了マーカー機能）
## [0.3.6] — 2026-11-29

### Changed — agent-hub-sdk を最新版に更新 (issue #340)

bridge-claude2 / bridge-codex2 / bridge-tmux の agent-hub-sdk/go を
v0.0.0-20261129025621-9a057306d53b (2026-11-29) に更新。GetThread メソッドが
実装され、threadctx.go (段 2) で使用可能になった。

- bridge-claude2/go.mod: SDK pin を 2026-10-18 → 2026-11-29 に更新
- bridge-codex2/go.mod: 同上
- bridge-tmux/go.mod: 同上
- go mod tidy 実行済み、ビルド確認済み

依存: kishibashi3/agent-hub-sdk commit 9a057306d53b
関連: #340 (段 2 実装)、#338 (epic)

### Changed — Python bridge 6 種の auto 返信 prefix を `(auto) <bridge-type> error:` にそろえる (issue #275 ②)

claude / gemini / codex / client_codex / a2a は `(自動応答) …`、claude_p は `(auto) …` と、
bridge ごとに prefix がばらばらだった。bridge-claude2 の `autoErrorPrefix` と同じ形にそろえる。
後ろに続くエラー本文は変えていない。

- 各 worker に `_AUTO_ERROR_PREFIX` を置く (`bridge-claude` / `bridge-claude-p` / `bridge-gemini` /
  `bridge-codex` / `client-codex` / `bridge-a2a`)。
- 前提として、bridge-claude2 の `isAutoErrorEcho` を `(auto) ` の前方一致に広げてある (#279)。
  稼働中の Python bridge は、respawn するまで古い prefix を送り続ける。
- legacy の `(自動応答)` 判定の削除 (③) は、operator が respawn を確認するまで保留する。

### Fixed — bridge-claude2: workdir 不在時の auto 返信にも echo guard / 送信元別 cooldown を掛ける (issue #272)

workdir 不在時の `(自動応答) bridge の workdir が存在しません: …` は `handleOne` 冒頭で
早期 return しており、#267 の cooldown にも `isAutoErrorEcho` にも掛からなかった。
@scheduler の bounce 等と #267 と同型で往復しうる。

- auto 返信の全経路 (claude 起動失敗 / workdir 不在) を `sendAutoErrorReply` に集約し、
  echo guard → 送信元別 cooldown → 送信の順を共通化。
- workdir 不在の返信も prefix を `autoErrorPrefix` (`(auto) bridge-claude2 error:`) に統一。
- `isAutoErrorEcho` は Python 版 bridge (claude / gemini / codex / client_codex / a2a) が今も送る `(自動応答)` も
  echo と判定する。
- 回帰テスト: `cmd/bridge/autoreply_test.go` (workdir 不在 + bounce で auto 返信 1 回 /
  echo には 0 回)。

## [0.3.5] — 2026-09-16

### Fixed — bridge-claude2: spend/session limit 到達時は auto エラー返信せず reset 時刻まで休眠 (issue #268, #267)

claude 起動が "You've hit your session limit · resets 3pm (Asia/Tokyo)" 等で失敗すると、
bridge はその文字列を `(auto) bridge-claude2 error: …` として送信元へ DM していた。
受信側が「何か返す存在」(scheduler の bounce / 同じく limit 中の bridge) だと相互に
増幅し、2026-09-15〜16 に 3 回 (24 往復 / 234 往復 / 毎秒 70 通超) 発生、毎回 operator
が手で bridge を止めていた。server 変更不要の bridge 内対処のため patch bump。

- **limit 系エラーは auto 返信しない** (`detectLimit`): `session limit` / `spend limit` /
  `resets <time>` を含む claude 起動失敗は送信元へ DM せず `limitReachedError` で
  呼び出し側へ休眠を指示する (`cmd/bridge/limit.go`)。
- **reset 時刻まで inbox 取得を停止** (`limitSleeper`): `resets 6:50pm (Asia/Tokyo)` を
  parse し、その時刻 +1 分まで SSE push / safety-net poll を無視して `get_messages` を
  呼ばない。hub の queue に未読が残り、復帰後に順次処理する。bridge プロセスと SSE
  (`is_online=true`) は維持するため **fleet watchdog を止める必要がない** (PID 生存 +
  cmdline 突合で running 判定されるので起こし直されない)。
- **display_name に休眠状態を反映**: `… (sleeping until 18:50 JST: spend limit)` で
  `register` し直し、復帰時に元へ戻す。休眠中の reconnect も休眠名で再登録。
- **parse 不能な limit 系エラーは 30 分の固定休眠** にフォールバック。reset 時刻が
  「1 時間以内の過去」(反映遅れ / 時計ずれ) の場合も翌日扱いにせず 30 分 fallback。
- **`(auto) bridge-claude2 error:` で始まる inbound には auto 返信しない**
  (`isAutoErrorEcho`): limit 以外の失敗 (timeout / crash) でも bridge ⇄ bridge の
  相互反射を止める二重防御 (issue #267 対処 2)。送信文言と判定 prefix は
  `autoErrorPrefix` 定数で共有。
- limit に当たったメッセージ (MarkAsRead 済み) と同バッチの残りは in-memory で
  deferred し、復帰後に hub 未読より先に処理する。reconnect をまたいで保持。
  休眠中の SIGTERM は compact / drain を行わず deferred ID を WARN で残して exit。
- 休眠開始 / 復帰は `[limit] entering sleep` / `[limit] woke up` の INFO 1 行ずつ。
- 回帰テスト: `cmd/bridge/limit_test.go` (parse / 判定 / display_name / echo 判定)、
  `cmd/bridge/worker_limit_test.go` (fake claude + mock hub で auto 返信 0 件・休眠遷移・
  cursor 非前進・通常エラーの auto 返信は従来どおり)。
- **auto エラー返信を送信元ごとに 10 分に 1 回へ制限** (`autoReplyLimiter`, issue #267):
  limit 以外の失敗 (MCP config 破損 / claude CLI 不在 / 恒常的な crash 等) でも、送信元が
  「受け取ったら必ず何か返す存在」(@scheduler の自由文 bounce / 他 bridge の auto 返信 /
  自動応答 peer) だと同じ構造で往復する。往復は bridge が返信して初めて次の周回が始まる
  ので、同一送信元への 2 回目以降を cooldown 内で抑止すれば相手の挙動に依存せず
  1 往復で止まる。人間 / 通常 peer への 1 回目の auto 返信は従来どおり。抑止時は
  `auto error reply suppressed by per-sender cooldown` を WARN で残す。cooldown は
  reconnect をまたいで保持 (`claudeRunner` に保持)。
- issue #267 対処 1 (caused_by チェーン抑止) は不採用: Go SDK の `SendMessage` が送信した
  message ID を返さないため、bridge 側で「自分の auto 返信への返信」を特定できない
  (SDK + server の変更が必要)。cooldown は相手が caused_by を伝播するかに依存しない。
- 回帰テスト追加: `cmd/bridge/autoreply_test.go` (limiter 単体 / bounce を返す fake sender
  に対して auto 返信が 1 回のみ・別送信元は影響なし)。

## [0.3.4] — 2026-09-12

### Deprecated — Python legacy bridge の削除期限を明記 (issue #254)

世代交代（Python → Go）の中間状態が長く、Deprecated 項目の削除期限が
「将来の minor」としか書かれていなかった（agent-hub エコシステム評価レポート
issue #319 W8）。具体的な削除予定バージョンを明記する。プロトコル・API 変更を
伴わないドキュメントのみの変更のため patch bump。

- **`[claude]` (Python, Claude Agent SDK 利用)**: `bridge-claude2` (Go) が
  stable の代替として存在するため **`v1.0.0` で削除予定**。
- **`[codex]` (Python resident, `codex` CLI 利用)**: `bridge-codex2` (Go,
  issue #186 で実装完了) を正本の resident 実装とし、**`v1.0.0` で削除予定**。
- **`[client_codex]`（stateless, 1 message = 1 subprocess）は削除対象外**:
  `[codex]`/`bridge-codex2` とは異なるカテゴリ（stateless client）で、
  `[claude_p]` が `bridge-claude2` と並存しているのと同じ位置づけ。
- 削除の実行自体はこの変更に含まない。ecosystem CLAUDE.md の段階的
  deprecation 手順（deprecated 化→運用ログで consumer 移行確認→flag off→削除）
  に従い、実行前に issue #254 で consumer 移行状況を確認する。
- agent-hub 側の `X-User-Id` header 削除期限 (issue #325) と方針・書式を揃えた。

## [0.3.3] — 2026-06-20

### Changed — bridge-claude2: GitHub 投稿 footer を真値注入 (issue #245)

peer が `gh` で PR / issue にコメントするときの規約 footer の `<model>` 欄を
内側 Claude が幻覚で埋めており (`fable-5` / `opus-4.8` / `sonnet-4.6` がバラバラ)、
observability を汚染していた。bridge が真値から footer を組成し、`formatPrompt` で
毎メッセージ内側 Claude に指示注入する方式に変更した。server 変更不要のため patch bump。

- **`formatPrompt` に footer 指示を常時注入**: GitHub 投稿・成果物テキスト作成時に
  付与すべき footer literal を毎メッセージ末尾に指示として渡す (`cmd/bridge/main.go`)。
- **footer は bridge が真値から組成** (`buildGitHubFooter`):
  `@<handle> [bridge-claude2 · <model>] (operator-supervised · <gh-login>/agent-hub)`
  - `<handle>` = `cfg.Participant`、`bridge-claude2` = `bridgeType` 定数 (自己同定の単一 source)
  - `<model>` = `--model` / `AGENT_HUB_MODEL`。**空なら model 欄ごと省略** (推測で埋めない)
  - `<gh-login>` = 起動時に `gh api user --jq .login` で解決。失敗時は login 部を省略
  - 唯一の固定リテラルは `agent-hub` ラベルのみ。個人固有名詞はソースに焼かない。
- **割り切り**: 強制 (hook/shim) ではなく per-message プロンプト指示。付け忘れたら
  「footer 欠落 (正直)」に倒れる。**present な footer は必ず真値・嘘ゼロ**を保証。
- 自己同定リテラル (`bridge-claude2`) を `bridgeType` 定数に集約 (起動バナー /
  MCP client name / temp file / telemetry tracer / footer の単一 source 化)。
- docs: `bridge-claude2/README.md` に footer 自動注入を標準ルールとして明記。

## [0.3.2] — 2026-06-19

### Fixed — installer first-chat 貫通 (user→participant rename 追従, issue #239 系)

2026-06-11 の cross-repo rename インシデント (user→participant 用語統一) で
bridges 側が取り残されており、installer の実機 E2E で first-chat が貫通しない
壊れが 2 件確定したため修正。go-bridge フリートは無関係 (Python bridges のみ)。

- **[Blocker] Bug4 — sdk connect 引数**: 全 bridge worker の
  `AgentHub.connect(user=...)` 呼び出しを `participant=...` に修正
  (claude / claude_p / gemini / slack / codex / client_codex / a2a の 7 worker)。
  agent-hub-sdk v0.9.0 は `connect(*, participant: str, ...)` を期待しており、
  旧 `user=` のままでは `TypeError: connect() got an unexpected keyword
  argument 'user'` で無限 reconnect していた。sdk v0.9.0 の実シグネチャを
  `inspect.signature` で確認した上で合わせた。
- **Bug3 — GitHub PAT env 名統一**: `_common.base_config` の PAT 読み出しを
  `AGENT_HUB_GITHUB_PAT` (エコシステム統一名) 優先に変更。旧名 `GITHUB_PAT` は
  deprecated alias として当面受理し、使用時に WARN を出す (段階的 deprecation、
  ハード破壊しない)。`load_github_pat()` ヘルパーを新設。
- `.env.example` / `README.md`: `AGENT_HUB_GITHUB_PAT` を正本として記載
  (旧名 alias の注記付き)。

### 調査済み事項

- **sdk v0.9.0 の connect シグネチャを実物で確認** (憶測なし):
  `(*, participant: str, tenant, display_name, url, pat, client_type)`。
  `user=` kwarg は存在しない。`.venv` の installed sdk == 0.9.0 で確認。
- **影響範囲の列挙**: `AgentHub.connect(user=...)` と `GITHUB_PAT` 読み出しは
  どちらも全 bridge 共通経路 (前者は各 worker、後者は `load_base_config` 1 箇所)
  のため、claude だけでなく 7 bridge 全てを一括修正 (片側更新による縮退回避)。
- 後方互換: `GITHUB_PAT` を alias 維持したため既存 env / 既存テストは無改変で
  green (705 passed)。

## [0.3.1] — 2026-06-11

### Added — agenthubctl restart コマンド (issue #235)

- **agenthubctl**: `restart @handle` / `restart --all` コマンドを追加。
  - `restart @handle`: 指定 bridge を stop (SIGTERM→SIGKILL) して re-spawn する
  - `restart --all`: `bridges.json` に登録された全 bridge を一括 restart する
  - `bridge spawn` 実行時に `~/.agent-hub/pids/bridge-<handle>.pid` を書き出すようになった。
    `restart` はこの PID ファイルを使って対象プロセスを特定する。
  - PID ファイルが存在しない場合 (= spawn 以外の方法で起動された bridge) は警告を出して spawn のみ実行する。

## [0.3.0] — 2026-06-10

### Added — GitHub App IAT モード (issue #73)

- **bridge-claude-p / client-codex / bridge-gemini**: `Engine.create()` 内で
  `IATManager.from_env()` を一度だけ呼び `self._iat_mgr` に保持するよう修正。
  従来は `_build_env()` を呼ぶたびに新規インスタンスを生成していたため、
  リクエストごとに GitHub API フェッチが発生していた (PR #228 Critical 修正)。
- **bridge-claude-p / client-codex / bridge-gemini**: `_build_env()` で
  `GITHUB_APP_*` 環境変数を子プロセス env から除外するよう修正 (秘密鍵漏洩防止)。
- `.env.example`: `GITHUB_APP_ID / GITHUB_APP_PRIVATE_KEY / GITHUB_APP_INSTALLATION_ID`
  の記載を追加、`AGENT_HUB_USER` → `AGENT_HUB_PARTICIPANT` 置換。
- `README.md`: `--user` → `--participant` 置換 (6 箇所)。

### Changed — AGENT_HUB_USER → AGENT_HUB_PARTICIPANT / --user → --participant (issue #224) **BREAKING**

- **全 bridge (claude / claude_p / gemini / slack / a2a / codex / client_codex)**:
  env var `AGENT_HUB_USER` を `AGENT_HUB_PARTICIPANT` に改名。
  CLI フラグ `--user` を `--participant` に変更。
- **`.env.example`**: `AGENT_HUB_USER=` → `AGENT_HUB_PARTICIPANT=`、コメント更新。
- **`scripts/stop-bridge.sh`**: `--user <handle>` フラグを `--participant <handle>` に改名。
  pgrep パターン (`--user` → `--participant`) を修正。
- **`README.md`**: 起動例コマンドの `--user` → `--participant` を全更新。
- version bump: `0.1.2` → `0.3.0` (agent-hub server minor 揃え — server v0.3.x との互換ペア)

> **移行**: `AGENT_HUB_USER=xxx` を設定している場合は `AGENT_HUB_PARTICIPANT=xxx` に変更。
> `.env` ファイル・systemd unit・起動スクリプトを更新してください。
> 後方互換 alias はありません。

Refs kishibashi3/agent-hub#285

## [0.1.2] — 2026-06-09

### Changed — X-Agent-Hub-Client ヘッダーを全 MCP リクエストに付与 (issue #280)

- **bridge-claude / bridge-gemini / bridge-slack / bridge-a2a**: `AgentHub.connect` に
  `client_type="agent-hub-bridge/<name>"` を追加。これにより全 MCP HTTP リクエストに
  `X-Agent-Hub-Client: agent-hub-bridge/<name>` ヘッダーが付与され、サーバーが
  worker mode を自動決定できる (agent-hub issue #276 / PR #279 対応)。
- `pyproject.toml`: SDK pin を `v0.7.0` → `v0.8.0` (agent-hub-sdk PR #48) に更新。
  SDK に `client_type` パラメータと `AGENT_HUB_CLIENT` env var サポートを追加。

## [0.1.1] — 2026-06-07

### Fixed

- **bridge-claude telemetry**: `emit_span` に `gen_ai.system = "anthropic"` 属性を追加 (issue #265)。
  otelite の `/api/genai/usage` はこの属性を LLM span の識別条件として使用するため、欠損すると
  集計が常に 0 を返していた。修正後は otelite の `by_model` / `by_system` 集計が正常に動作する。

## [Unreleased]

### Changed — M5 complete: legacy bridge repos archived (2026-05-21)

- `agent-hub-bridge-claude`, `agent-hub-bridge-slack`, `agent-hub-bridge-gemini` archived on GitHub.
  `agent-hub-bridges` monorepo is now the sole active implementation source.
- `README.md`, `docs/design.md`, `docs/migration.md` updated to reflect M5 completion.
  Bridge status table updated from M0 stubs to M1-M4 ✅. Milestone table completed.

### Changed — agent-hub-sdk pin v0.6.0 → v0.7.0 (inbox dedup fix)

- `pyproject.toml`: bumped SDK pin from `@v0.6.0` to `@v0.7.0`.
- v0.7.0 adds **inbox message dedup by ID** (`agent-hub-sdk` issue #31 / PR #32):
  prevents double-dispatch on SSE replay after reconnect. Works in tandem with
  server PR #118 (SSE replay filter at event-store layer).
- Backward compatible: no bridge code changes required.

### Changed — agent-hub-sdk pin bump v0.3.0 → v0.6.0 (issue #27, catch-up prerequisite)

- `pyproject.toml`: bumped `agent-hub-sdk @ ...@v0.3.0` to `@v0.6.0`. All
  bridge sub-packages now resolve against the SDK release that includes
  **M3 stateless + `hub.one_shot()`** (v0.4.0), **M4 TS port + install
  path fix** (v0.5.0), **M5 auto-register on `AgentHub.connect()`**
  (v0.6.0/M5), and **M6 `/restart` built-in + `set_restart_handler`**
  (v0.6.0/M6).
- This is a **prerequisite-only refactor**: no functional change in this
  PR. v0.3.0 → v0.6.0 is backward compatible — existing explicit
  `await hub.register()` calls in monorepo bridges remain harmless (the
  server-side `register` tool is idempotent), and the new `/restart`
  built-in is dormant when no `set_restart_handler` callback is
  registered.
- Motivation: catch-up port of post-`agent-hub-bridges#5` PRs that
  landed in legacy `agent-hub-bridge-claude` (PRs #7, #9, #10) and
  `agent-hub-bridge-slack` (PR #10) before the planned 2026-05-22
  archive. Those follow-up PRs require SDK M5 (drop redundant
  `hub.register()`) and M6 (`/restart` integration); see issue #27 for
  the dependency table.
- Subsequent catch-up PRs land separately:
  - `@bridges-impl`: bridge-slack `drop hub.register()` catch-up
  - `@bridge-claude-impl`: bridge-claude PR #7 (drop `hub.register()`),
    PR #9 (`/restart` + `ClaudeRunner`), PR #10 (Sonnet 4.6 model pin)

### Added — M4 bridge-a2a new implementation (issue #12, agent-hub#94 spec)

- `src/agent_hub_bridges/a2a/` is **new** (not a port) — a no-LLM A2A
  client bridge that fronts an external Agent2Agent agent to agent-hub
  as a peer. Per `kishibashi3/agent-hub#94` spec: pure protocol
  translator, no LLM engine, single-endpoint, scheduler-like structure.
- SDK selection: investigated PyPI candidates with operator approval
  (DM `8d540c65-...`). `a2a-python` 0.0.1 is an empty placeholder
  (Luke Hinds's name reservation); the correct package is **`a2a-sdk`
  1.0.3** — Google LLC official, Apache-2.0, repo `a2aproject/a2a-python`.
  Pinned in `[a2a]` extra as `a2a-sdk>=1.0.3,<2` + `httpx>=0.27` (the
  SDK's transport).
- Bridge flow:
  1. Start with `A2A_AGENT_URL` env (required) — single endpoint per
     `kishibashi3/agent-hub#94`; multi-endpoint is future scope.
  2. `A2ACardResolver(httpx_client, base_url, agent_card_path)` →
     `get_agent_card()` to fetch the agent's Agent Card.
  3. Open `a2a.client.create_client(card, ClientConfig(httpx_client=...))`.
  4. Register on agent-hub with `display_name` derived from
     `card.description` > `card.name` > `--user` fallback (= the new
     `_derive_display_name` helper in worker.py).
  5. Loop `hub.inbox()` — for each incoming hub message:
     - Build `SendMessageRequest(message=Message(role=ROLE_USER,
       parts=[Part(text=msg.body)], message_id=<uuid>))`.
     - Stream-iterate `Client.send_message(request)` and collect
       `StreamResponse` chunks.
     - Concatenate `response.message.parts[*].text` via the new
       `_extract_reply_text` helper. Non-text parts (raw / url / data /
       file) are dropped but a `_(non-text parts omitted: N)_` note is
       appended for ops visibility.
     - `hub.send(to=msg.sender, message=reply_text)` then `hub.ack`.
  6. On `Client.send_message` exception, fall back to a single
     `(自動応答) A2A agent でエラー: ...` notification to the sender so
     failures don't silently disappear.
- Refactored to use `_common/` helpers (same pattern as slack):
  - `BaseConfig` + `load_base_config` + `load_required_env` /
    `load_optional_env`; a2a `Config` adds `a2a_agent_url` (required) +
    `a2a_agent_card_path` (default `/.well-known/agent.json`) and
    inherits `workdir` as None (relay bridge).
  - `build_common_parser` + a2a-specific `--user` (optional, default
    fallback `'a2a-agent'`, env `AGENT_HUB_USER` middle tier — same as
    slack since both are workspace-singleton relays).
  - `run_with_reconnect` for outer reconnect — single-task lifecycle
    (claude/gemini-shaped, not the 3-task structure of slack).
  - `format_peer_message_prompt` is **not** used (no LLM, plain body
    forwarded verbatim).
- `tests/a2a/` (3 files, 26 cases): `test_config.py` (7 cases — env
  resolution, missing required env, card path override, frozen
  dataclass, display/tenant propagation), `test_cli.py` (7 cases —
  `--version`, `--user` default/env/cli precedence, missing
  `A2A_AGENT_URL`, missing `AGENT_HUB_URL`, `KeyboardInterrupt` exit
  130), `test_mapping.py` (12 cases — `_extract_reply_text` for
  single/multi/empty chunks, no-message field, non-text parts handling;
  `_build_send_message_request` minimal/distinct-ids/empty-body;
  `_derive_display_name` description/name/fallback precedence).
- `.env.example`: `A2A_AGENT_URL` + optional `A2A_AGENT_CARD_PATH`
  documented.
- M0 stub at `a2a/cli.py` removed.

**Note on live verification**: this PR ships unit tests + mocks only.
Integration testing against a real A2A agent endpoint requires a
public/staging A2A-compliant agent (operator follow-up after merge).

### Added — M3 bridge-gemini port + SDK migration + Protocol cleanup (issue #8)

- `src/agent_hub_bridges/gemini/` ports `agent-hub-bridge-gemini` (~1052
  LOC) **with the SDK migration done in the same PR** (operator-approved
  scope, DM `4556116c-...`). Behaviour is 1:1 with the legacy repo at the
  CLI / env / console-script level — same `--user` (required) /
  `--model` (gemini-specific) / `--display-name` / `--tenant` /
  `--workdir`, same env (`GEMINI_API_KEY`, `GEMINI_MODEL`,
  `GEMINI_CLI_PATH`, `GEMINI_CLI_TIMEOUT_S`, `GEMINI_MAX_RETRIES`,
  `GEMINI_BACKOFF_BASE_S`, `GEMINI_BACKOFF_CAP_S`, `AGENT_HUB_URL`,
  `GITHUB_PAT`), same console script name (`agent-hub-bridge-gemini`),
  same per-peer `gemini --session-id` mapping, same 429 retry/backoff
  semantics.
- **Dropped the legacy `hub.py` (= self-rolled `HubClient`, ~198 LOC)**.
  `worker.py` now uses `agent_hub_sdk.AgentHub` + `hub.inbox()` like
  bridge-claude / bridge-slack — the hand-rolled push/poll/heartbeat
  task-group is replaced by a single `async for msg in messages:` loop.
  The legacy `IncomingMessage` dataclass from `hub.py` is replaced by
  `agent_hub_sdk.IncomingMessage` everywhere.
- **Dropped `_IncomingMessageLike` Protocol from `_common/prompt.py`**
  (Minor 2 from PR #2 review). With all four bridges now on the SDK,
  the structural typing escape hatch is no longer needed —
  `format_peer_message_prompt` now takes `agent_hub_sdk.IncomingMessage`
  directly. `tests/common/test_smoke.py` swapped its `_FakeMessage`
  dataclass for a real `IncomingMessage` constructor.
- Refactored to use `_common/` helpers (same pattern as M1):
  - `BaseConfig` + `load_base_config` + `load_required_env` /
    `load_optional_env`; gemini `Config` adds `gemini_api_key`,
    `gemini_model`, `gemini_cli_path` and narrows `workdir` to
    required.
  - `build_common_parser` + gemini-specific `--user` (required) +
    `--model` (optional, env `GEMINI_MODEL` fallback, default
    `gemini-2.5-flash`).
  - `run_with_reconnect` for outer reconnect — gemini is now in the
    same single-task lifecycle as claude (= the legacy 2-task
    `_inbox_push_loop` + `_heartbeat_loop` collapses into one
    `async for` since the SDK handles both internally).
  - `format_peer_message_prompt` is reused for the prompt preamble;
    gemini adds its own "DM の sender に返せ / team broadcast 避けろ"
    suffix on top.
  - `summarize_exc` is used transitively via `run_with_reconnect`.
- gemini-specific code that stays in `gemini/`: `engine.py` (= 466 LOC
  `GeminiCLIEngine` — subprocess management, isolated HOME with
  per-bridge `.gemini/settings.json` for MCP config, 429 rate-limit
  detection + retry with `retryDelay` parsing + exponential backoff).
  Verbatim port, only `agent_hub_bridge_gemini` → `agent_hub_bridges.gemini`
  rename + a B904 fix (`raise ... from err` in the timeout path).
- `tests/gemini/` (3 existing + 1 new = 4 files): `test_config.py` (8
  cases, updated to match new fail-fast error format from
  `load_required_env`), `test_engine_retry.py` (24 cases, verbatim
  port), `test_engine_settings.py` (5 cases, verbatim port), and
  **new** `test_cli.py` (8 cases for parity with claude/slack:
  `--version`, `--user` required, missing env, `GEMINI_API_KEY`
  missing, happy-path `run_worker` invocation, `--model` env
  fallback, `KeyboardInterrupt` exit code 130).
- `tests/common/test_smoke.py`: 3 prompt tests updated to construct
  `IncomingMessage` directly (= Protocol removal side effect).
- M0 stub at `gemini/cli.py` removed.

### Added — M2 bridge-slack port (issue #6)

- `src/agent_hub_bridges/slack/` ports the M5_sdk-state of
  `agent-hub-bridge-slack` (~1336 LOC). Behaviour is 1:1 with the legacy
  repo — same CLI args (`--user` optional, default `slack-bot` with
  `AGENT_HUB_USER` env fallback), same env (`SLACK_BOT_TOKEN`,
  `SLACK_APP_TOKEN`, `SLACK_DEFAULT_CHANNEL`, `AGENT_HUB_URL`,
  `GITHUB_PAT`), same console script name (`agent-hub-bridge-slack`),
  same 3-task TaskGroup structure (slack handler / hub→slack relay /
  periodic resubscribe), same `ThreadContext` shared between Slack and
  hub sides, same M4 rate-limit-retry / error-visibility behaviour.
- `routing.py` (426 LOC), `slack_handler.py` (588 LOC), `worker.py` (151
  LOC) ported verbatim — only `agent_hub_bridge_slack` → `agent_hub_bridges.slack`
  rename. The 3-task structure (not the outer reconnect of claude/gemini)
  is kept inside `slack/`, intentionally not using
  `_common.reconnect.run_with_reconnect` — slack binds its 3 tasks to a
  single hub session lifetime by design.
- Refactored to use `_common/` helpers:
  - `BaseConfig` + `load_base_config` + `load_required_env` /
    `load_optional_env` for shared env loading; slack `Config` adds
    `slack_bot_token` / `slack_app_token` / `slack_default_channel` and
    inherits `workdir` as None.
  - `build_common_parser` for shared argparse args; only `--user`
    (optional, default `slack-bot`) is added in slack-specific CLI.
  - The `--workdir` arg accepted by the common parser is silently
    ignored by slack (backward compat for legacy systemd units that
    passed it).
- All 7 legacy slack tests ported (~118 cases): `test_routing.py`,
  `test_slack_handler.py`, `test_hub_to_slack.py`, `test_error_paths.py`,
  `test_thread_follow_up.py`, `test_resubscribe.py`,
  `test_list_participants.py`. Only mechanical changes: `agent_hub_bridge_slack`
  → `agent_hub_bridges.slack` import rename, and `_make_config()` helper
  fixtures gain `workdir=None` (= base inheritance).
- New slack-specific tests for parity with claude (`tests/slack/test_config.py`
  7 cases + `tests/slack/test_cli.py` 8 cases): env resolution, missing
  required env (`SLACK_BOT_TOKEN`/`SLACK_APP_TOKEN`/`AGENT_HUB_URL`/`GITHUB_PAT`),
  `--user` default-/env-/cli- resolution order, `--version` output,
  `KeyboardInterrupt` exit code 130, `--workdir` silently ignored.
- `pyproject.toml`: `tests/slack/**` per-file-ignores added for `N802`
  (mocks of Slack SDK's camelCase `chat_postMessage`), `N818` (test
  sentinel exceptions `_LoopExit` / `_Exc`), `RUF003` (full-width `＝`
  in legacy Japanese comments) — these are pre-existing legacy test
  patterns we intentionally do not rewrite during a 1:1 port.
- M0 stub at `slack/cli.py` (= "M0 stub. Real implementation lands in M2")
  removed.

### Added — M1 bridge-claude port (issue #3)

- `src/agent_hub_bridges/claude/` ports the M_sdk-state of
  `agent-hub-bridge-claude` (~437 LOC, agent-hub-sdk-based). Behaviour is
  1:1 with the legacy repo — same CLI args (`--user` required,
  `--display-name` / `--tenant` / `--workdir` optional), same env (`GITHUB_PAT`,
  `AGENT_HUB_URL`, `ANTHROPIC_API_KEY`), same console script name
  (`agent-hub-bridge-claude`), same Claude Agent SDK options
  (`bypassPermissions`, `setting_sources=["project", "local"]`), same
  per-peer `session_id` (= per-sender stateful context).
- Refactored to use `_common/` helpers:
  - `BaseConfig` + `load_base_config` for shared env loading; claude `Config`
    adds only `anthropic_api_key` and narrows `workdir` to required.
  - `build_common_parser` for shared argparse args; only `--user` (required)
    is added in claude-specific CLI.
  - `run_with_reconnect` replaces the hand-rolled outer `while True: try
    _run_hub_session ...` loop.
  - `format_peer_message_prompt` replaces claude's private `_format_prompt`.
  - `summarize_exc` (transitively used by `run_with_reconnect`) replaces
    claude's private `_summarize_exc`.
- claude-specific code that stays in `claude/` (= not extracted): the
  `_mcp_config_file` temp-file MCP config builder (= Claude SDK calls
  agent-hub via this file path so the PAT never appears in `ps`),
  `_build_options` (Claude Agent SDK options), `_format_message` (SDK
  message → log-line formatter).
- `tests/claude/` (15 new tests): `test_config.py` covers env resolution,
  CLI arg / env precedence, missing required env, bad workdir, frozen
  dataclass; `test_cli.py` covers `--version`, missing `--user`, missing
  env, happy-path `run_worker` invocation, and `KeyboardInterrupt` exit
  code 130.
- `tests/common/` strengthened (Suggestion 3 from PR #2 review):
  `test_base_config.py` (16 new tests) covers `load_required_env` /
  `load_optional_env` empty-string semantics, env override precedence,
  workdir resolution; `test_reconnect.py` (4 new tests) covers retry,
  `KeyboardInterrupt` propagation, `CancelledError` propagation,
  `BaseExceptionGroup` handling.
- M0 stub at `claude/cli.py` (= "M0 stub. Real implementation lands in M1")
  removed.

### Changed — SDK pin swap (issue #15 on agent-hub-sdk)

- `pyproject.toml`: swapped `agent-hub-sdk @ ...@f63a80e` (commit SHA) for
  `@v0.3.0` (annotated tag). The tag was created post-M0 by @sdk-impl
  (2026-05-19T22:05Z) and dereferences to the same commit `f63a80e`, so the
  resolved package is byte-identical — this is a discoverability-only swap.
  TODO comment removed since the trigger condition is satisfied.

### Added — M0 monorepo bootstrap (issue #1)

- `pyproject.toml` (hatchling) with extras `[claude]` / `[slack]` / `[gemini]`
  / `[a2a]` / `[all]` / `[dev]`. Core deps pinned to `agent-hub-sdk @
  git+...@v0.3.0`, `anyio>=4.0`, `python-dotenv>=1.0`.
- `src/agent_hub_bridges/` namespace package. Top-level `__init__.py` exposes
  `__version__` only — does **not** eager-import sub-packages, so installing
  one extra (e.g. `[slack]`) without others does not break `import
  agent_hub_bridges`.
- `_common/` internal helpers extracted from the 3 legacy bridges:
  - `base_config.BaseConfig` + `load_base_config()` — env (USER / PAT / URL
    / TENANT / WORKDIR) loader with fail-fast on missing required env.
  - `base_cli.build_common_parser()` — shared argparse args (`--display-name`,
    `--tenant`, `--workdir`, `--version`). `--user` left to each bridge since
    semantics differ (required vs default).
  - `reconnect.run_with_reconnect()` — outer `while True: try session ...`
    loop with backoff. Replaces the hand-rolled pattern in
    bridge-claude/bridge-gemini.
  - `exc.summarize_exc()` — 1-line repr for `BaseExceptionGroup` log output.
  - `prompt.format_peer_message_prompt()` — LLM-bridge peer message → user
    prompt formatter (used by claude + gemini, not by slack).
- `claude/` / `slack/` / `gemini/` / `a2a/` sub-packages with **stub CLI
  entry points** that print "M0 stub — real impl in MX" and exit 1. Real
  implementations land in M1-M4.
- Backward-compatible console scripts: `agent-hub-bridge-claude`,
  `agent-hub-bridge-slack`, `agent-hub-bridge-gemini`, `agent-hub-bridge-a2a`.
  Legacy systemd / supervisord units do not need to change.
- `docs/design.md` — monorepo rationale, layout, extras_require trade-offs,
  `_common/` extraction policy, milestone plan (M0 → M5).
- `docs/migration.md` — skeleton; each bridge port PR (M1-M3) will flesh
  out the bridge-specific notes.
- `.env.example` — combined env template across all bridges.
- `.github/workflows/ci.yml` — Python 3.11 + 3.12 matrix lint + test.
- `tests/common/` — smoke tests for `summarize_exc`, `format_peer_message_prompt`,
  `BaseConfig` loader.
- `README.md`, `LICENSE` (Apache-2.0), this `CHANGELOG.md`.

### Notes

- No PyPI publishing. Install via `pip install "agent-hub-bridges[<extra>] @
  git+..."`.
- Public API surface is intentionally just `__version__` plus per-bridge CLI
  entry points. The `_common/` package is internal (leading `_`).
- Each milestone (M1-M5) is one PR. Reviewer LGTM gates merge. Operator
  approval required for any breaking change (= legacy CLI removal etc).
