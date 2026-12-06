# github-gateway

GitHub への書き込みを受ける非エージェント peer `@github` (issue #407)。仕様は [`docs/design-github-gateway.md`](../../docs/design-github-gateway.md)。

いまあるのは I1 (骨格) の範囲。実行できる op は `/ping` と `issue.comment` だけ。まだ起動していない (実物の hub と GitHub に繋いだ確認はしていない)。

## コマンド

```
/ping

/issue comment <owner>/<repo>#<n>
<本文>
```

- 1 行目は上の形だけを受ける (区切りは半角空白 1 つ)
- `/ping` は誰でも使える。他は表の `members` に無い送り主を `no-role` で断る
- 設計書 §3.1 の `/issue …`・`/pr …`・`/push` の他の op は、表の判定まで行い、通るものは `bad-args` (未実装) で断る。`/propose` (段 2) と `token.read` (S3 の前) はコマンドとして読まないので、表の判定まで行かず `bad-args` と使い方を返す
- 投稿する本文からは footer に似た行を除き、末尾に `@<from> via @github` を付ける
  - 似た行は、`via @github` を含む行と `@<handle> [` を含む行 (行の途中も含む。メールアドレスの形、つまり `@` の直前が英数字で後ろが `.` を含む domain のものは除かない)。全角・結合文字・見えない字・主な似た字・リンクの書き方は均してから判定する。似た字は全部は挙げきれないので、機械の判定には生の本文の最終行の完全一致を使う。1 行ずつ判定するので、行をまたいで描画上つながる書き方は除けない。返信には除いた行の番号 (コマンドの次の行が 1 行目) を書く
  - 描画すると footer が末尾の段落にならない本文 (閉じていない `<!--`・`<details>`・コードブロック、参照している脚注など) と、footer を足して 65536 字を超える本文は `bad-args` で断る。描画は goldmark と HTML5 の parser で、GitHub そのものではない。表は goldmark の拡張のうち、本文の行の足りないセルを埋める所だけを除いた写し (`internal/gateway/table.go`) で描くので、メモリは本文の長さに比例する。確認は同時に 1 件ずつ行う (#538)
- `/` で始まらない DM も断るが、返信は送り主ごとに 10 分に 1 回 (返信の往復を止めるため。監査には全部残る)
- team 宛・broadcast は読み捨てる

## 起動

```sh
make build
AGENT_HUB_URL=... GITHUB_PAT=... ./github-gateway --config /path/to/config.yaml
./github-gateway --config /path/to/config.yaml --check   # 設定・表・鍵の検証だけ (GitHub に繋ぐ。監査 DB は触らない)
```

- `GITHUB_PAT` は hub への接続用。GitHub への書き込みには使わない
- `--participant` (既定 `github`) / `--display-name` / `--tenant` (既定 `AGENT_HUB_TENANT`) / `--version`
- inbox は push の通知と 30 秒ごとの polling で読む。接続や inbox の処理が error になったら、5 秒おいて session を張り直す
- hub の再起動後は、error にならずに push だけが止まることがある。その場合は github-gateway を再起動するまで 30 秒ごとの polling で動く ([agent-hub-sdk#98](https://github.com/kishibashi3/agent-hub-sdk/issues/98))

## 設定

[`examples/config.yaml`](examples/config.yaml) と [`examples/policy.yaml`](examples/policy.yaml) を参照。

- `policy`: 表の path。手元のファイルを読む。監査の `policy_sha` に使う値は内容の sha256
- `policy_repo`: 表を置く repo。表の中身に関係なく書き込みを断る (`op-not-in-repo`)。必須
- `audit_db`: 監査の SQLite の path
- `request_ttl`: 依頼の有効期限 (既定 30m)
- `keys`: 構成 C0 (`provider: pat`、`kind: oauth`) だけ。token ファイルは mode 600

設定・表・鍵の読み込みは、次のどれかに当たると error になる: 未知の欄、2 つ目の YAML document、表の未知の op・役・owner、`push` の `branch_prefixes` の欠落、`@scheduler` の役、owner と鍵の対応の過不足、token ファイルの mode と中身。

起動時の検証は、上に加えて token の持ち主が `account` と一致することと、対象 owner の repo が 1 つ読めることを確かめる。

## 監査

テーブル `audit`、1 依頼 (`msg_id`) 1 行。列は設計書 §3.5 に `error_detail` (GitHub の応答の原文)・`reply`・`replied_at` を足したもの。

- `state`: `queued` → `running` → `done` / `failed` / `unknown`。断った依頼は `decision=denied`・`state=done`
- 実行の前に監査に書けないときは実行せず、既読にもしない。`queued` のまま残った行の依頼は未読のままなので、同じプロセスの中で再配送されたときは改めて判定する。プロセスが判定の途中で落ちた場合は、次の起動のときに残った `queued` の行を `interrupted` で断って返信を残す (再判定しない。判定そのものが落ちる依頼で再起動が期限まで繰り返されるのを防ぐ、#540)。再配送されても既読にするだけで、必要なら送り手が送り直す
- ゲートウェイ以外が依頼を既読にした場合 (`flush_messages`、手での `mark_as_read`、同じ handle で別の監査 DB を使うプロセス) は再配送されず、`queued` の行は残ったまま返信もしない。次の起動のときに、`queued` の行を断って返信を残す。有効期限を過ぎていれば `expired`、期限内なら `interrupted`。期限は受信時刻 (`received_at`) で測る
- 起動時に断る行のうち、24 時間より前に受けたものには返信しない。op の無い行 (`/` で始まらない便と、op を読めない `/` コマンド) への返信は、1 回の起動につき送り主ごとに 1 通 (送った相手はメモリにだけ持つので、途中で落ちると次の起動でもう 1 通返すことがある)
- GitHub に送った後で結果を監査に書けないときは、書き込みは済んでいることがある。行は `running` で残り、下の扱いになる
- GitHub が鍵を拒んだ (401、rate limit でない 403) 依頼は `decision=allowed`・`state=failed`・`deny_reason=key-unavailable`
- `running` のまま落ちた行は再実行せず `unknown` にして送り主に知らせる
- GitHub への書き込みは再試行しない。timeout・切断・5xx は `unknown`

## 設計との差 (I1 の時点)

- 直列化は対象ごとのキューではなく、全体で 1 本 (届いた順に 1 件ずつ)
- 表は GitHub から取らず、手元のファイルを読む
- 鍵の供給元は C0 だけ
