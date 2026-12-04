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
- 設計書 §3.1 の他の op は、表の判定まで行い、通るものは `bad-args` (未実装) で断る
- 投稿する本文からは footer に似た行を除き、末尾に `@<from> via @github` を付ける
  - 似た行は、`via @github` を含む行と `@<handle> [` を含む行 (行の途中も含む。直前が英数字のものは除かない)。全角・結合文字・見えない字・主な似た字・リンクの書き方は均してから判定する。似た字は全部は挙げきれないので、機械の判定には生の本文の最終行の完全一致を使う
  - 描画すると footer が末尾の段落にならない本文 (閉じていない `<!--`・`<details>`・コードブロックなど) と、footer を足して 65536 字を超える本文は `bad-args` で断る。描画は goldmark と HTML5 の parser で、GitHub そのものではない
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
- inbox は push の通知と 30 秒ごとの polling で読む。hub の session が壊れたら 5 秒おいて張り直す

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
- 監査に書けないときは実行せず、既読にもしない。`queued` のまま残った行の依頼は未読のままなので、再配送されたときに改めて判定する
- `running` のまま落ちた行は再実行せず `unknown` にして送り主に知らせる
- GitHub への書き込みは再試行しない。timeout・切断・5xx は `unknown`

## 設計との差 (I1 の時点)

- 直列化は対象ごとのキューではなく、全体で 1 本 (届いた順に 1 件ずつ)
- 表は GitHub から取らず、手元のファイルを読む
- 鍵の供給元は C0 だけ
