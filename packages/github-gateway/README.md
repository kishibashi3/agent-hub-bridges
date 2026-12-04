# github-gateway

GitHub への書き込みを受ける非エージェント peer `@github` (issue #407)。仕様は [`docs/design-github-gateway.md`](../../docs/design-github-gateway.md)。

実装は分けて入れている途中で、いまあるのは設定・表・鍵の読み込みと、その起動時の検証まで。**起動できる binary はまだ無い。**

## 設定

[`examples/config.yaml`](examples/config.yaml) と [`examples/policy.yaml`](examples/policy.yaml) を参照。

- `policy`: 表の path。手元のファイルを読む。監査の `policy_sha` に使う値は内容の sha256
- `policy_repo`: 表を置く repo。表の中身に関係なく書き込みを断る (`op-not-in-repo`)。必須
- `audit_db`: 監査の SQLite の path
- `request_ttl`: 依頼の有効期限 (既定 30m)
- `keys`: 構成 C0 (`provider: pat`、`kind: oauth`) だけ。token ファイルは mode 600

設定・表・鍵の読み込みは、次のどれかに当たると error になる: 未知の欄、2 つ目の YAML document、表の未知の op・役・owner、`push` の `branch_prefixes` の欠落、`@scheduler` の役、owner と鍵の対応の過不足、token ファイルの mode と中身。
