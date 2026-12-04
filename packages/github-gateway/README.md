# github-gateway

GitHub への書き込みを受ける非エージェント peer `@github` (issue #407)。仕様は [`docs/design-github-gateway.md`](../../docs/design-github-gateway.md)。

いまあるのは I1 (骨格) の範囲。実行できるのは `/ping` と `issue.comment` だけ。

## コマンド

```
/ping

/issue comment <owner>/<repo>#<n>
<本文>
```

- 1 行目は上の形だけを受ける (区切りは半角空白 1 つ)
- `/ping` は誰でも使える。他は表の `members` に無い送り主を `no-role` で断る
- 設計書 §3.1 の他の op は、表の判定まで行い、通るものは `bad-args` (未実装) で断る
- 投稿する本文からは footer に似た行を除き、末尾に `@<from> via @github` を付ける。footer を数える側は**本文の最後の行**を見ること (閉じていない code fence や HTML comment は本文側で作れる)
- `/` で始まらない DM も断るが、返信は送り主ごとに 10 分に 1 回 (返信の往復を止めるため。監査には全部残る)
- team 宛・broadcast は読み捨てる

## 起動

```sh
make build
AGENT_HUB_URL=... GITHUB_PAT=... ./github-gateway --config /path/to/config.yaml
./github-gateway --config /path/to/config.yaml --check   # 設定・表・鍵の検証だけ (GitHub に繋ぐ。監査 DB は触らない)
```

- `GITHUB_PAT` は hub への接続用。GitHub への書き込みには使わない
- `--participant` (既定 `github`) / `--display-name` / `--tenant` (既定 `AGENT_HUB_TENANT`)

## 設定

[`examples/config.yaml`](examples/config.yaml) と [`examples/policy.yaml`](examples/policy.yaml) を参照。

- `policy`: 表の path。起動時に 1 回読む (反映は再起動)。監査の `policy_sha` は内容の sha256
- `policy_repo`: 表を置く repo。表の中身に関係なく書き込みを断る (`op-not-in-repo`)。必須
- `audit_db`: 監査の SQLite。`<path>.lock` を取るので 1 プロセスだけが使える
- `request_ttl`: 依頼の有効期限 (既定 30m)。過ぎた依頼は `expired`
- `keys`: 構成 C0 (`provider: pat`、`kind: oauth`) だけ。token ファイルは mode 600。起動時に 1 回読む (入れ替えは再起動)

起動時の検証に 1 つでも通らなければ起動しない: 表 (未知の欄・op・役・owner、`push` の `branch_prefixes`、`@scheduler` の役)、owner と鍵の対応、token ファイル、token の持ち主が `account` と一致すること、対象 owner の repo が 1 つ読めること。

## 監査

テーブル `audit`、1 依頼 (`msg_id`) 1 行。列は設計書 §3.5 に `error_detail` (GitHub の応答の原文)・`reply`・`replied_at` を足したもの。

- `state`: `queued` → `running` → `done` / `failed` / `unknown`。断った依頼は `decision=denied`・`state=done`
- `running` のまま落ちた行は再実行せず `unknown` にして送り主に知らせる
- GitHub への書き込みは再試行しない。timeout・切断・5xx は `unknown`
- redirect は追わない (改名・移管した repo の旧名で、判定と別の repo に書かないため)

## 設計との差 (I1 の時点)

- 直列化は対象ごとのキューではなく、全体で 1 本 (届いた順に 1 件ずつ)
- 表は GitHub から取らず、手元のファイルを読む (表の置き場所が未定のため)
- 鍵の供給元は C0 だけ。`packages/github-client` (App の IAT) は使っていない
