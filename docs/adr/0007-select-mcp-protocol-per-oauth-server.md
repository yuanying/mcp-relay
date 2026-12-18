# 0007. OAuth の上流ごとに MCP の版を選ぶ

- Date: 2026-12-18
- Status: Accepted

## Context

中継は道具の一覧を取るときと呼び出すときに、それぞれ `initialize` で上流と版を決めてきた。Google Workspace の MCP はこのセッションを持たず、要求ごとに版とクライアントの情報を受け取る。

Google の承認要求を調べる診断では、呼び出しの本文にだけメソッドと道具名を入れ、対応する HTTP ヘッダーを送っていなかった。MCP 2026-07-28 の Streamable HTTP では、必須ヘッダーの欠落や本文との不一致は `HeaderMismatch` である。上流は承認の要否にかかわらず HTTP 400 と `-32020` で要求を断る。

## Decision

OAuth の上流ごとに設定で MCP 2026-07-28 を選べるようにする。版の指定がなければ従来のセッションを使う。内部サービスは引き続きセッションを使う。未対応の版や廃止した診断の設定が残っていれば、運用者の意図と異なる動作を避けるため起動しない。版だけの変更では上流の接続先も権限も変わらないので、保存済みの OAuth の資格を引き続き使う。

2026-07-28 では `initialize` を送らない。上流の情報を事前に取得する必要もないので `server/discover` を送らない。一覧の各ページと呼び出しの `params._meta` に版、クライアント情報、対応する機能を入れる。版とメソッド、呼び出し時の道具名は標準の HTTP ヘッダーにも入れ、本文と一致させる。

中継が家から承認の回答を受け取って上流に伝えられるまでは、form elicitation への対応を名乗らない。`input_required` が返れば失敗の分類だけを記録して家に 502 を返す。診断は廃止し、承認の選択肢や継続用の情報を記録しない。

家は一覧を取得せずに道具を呼べる。中継は呼び出しのたびに一覧を取り直さず、引数をヘッダーに写す指定である `x-mcp-header` 注釈付きの道具には対応しない。2026-07-28 の一覧でこの注釈を見つけたら、道具を一覧から除かず、警告には道具名だけを記録する。引数、注釈の値、スキーマの中身は記録しない。上流に断られても版やヘッダーを変えて再送しない。

### 本 ADR で決定しないこと

- 各上流の版は配置の管理者が選ぶ。設定方法は README の「OAuth の上流ごとに MCP の版を選ぶ」に従う。
- 承認の提示と回答の受け付けは家の管理者が定める。中継は承認を代行しない。

## Consequences

従来のセッションを必要とする上流を変えずに、Google の一覧取得と呼び出しを同じ版にそろえられる。版の自動切り替えはないため、上流の対応が変わったときは管理者が設定を見直す。承認や引数のヘッダーが必要な呼び出しは、一覧に道具があっても失敗することがある。

## Related ADRs

- Related: [ADR-0001 家に代わって上流の道具を呼ぶ](0001-relay-house-tools.md)（初期化はセッションを使う上流に限る）
- Related: [ADR-0003 上流ごとに token を暗号化して PVC に持つ](0003-store-encrypted-tokens.md)
- Related: [ADR-0005 ログは呼び出し元と処理の記録に限る](0005-keep-secrets-out-of-logs.md)（診断時の例外は診断の廃止で適用しない。注釈の警告に限り一覧の道具名を記録する）
- Related: [ADR-0006 内部サービスには中継の ServiceAccount で接続し、道具の呼び出しに住人と部屋を添える](0006-authenticate-internal-services.md)

## References

- [Google Workspace MCP, Transport requirements](https://developers.google.com/workspace/guides/mcp-elicitation#transport-requirements)（2026-12-18 確認）
- [MCP 2026-07-28, Streamable HTTP, Request Metadata と Server Validation](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http#request-metadata)（2026-12-18 確認）
- [MCP 2026-07-28, Versioning and Compatibility](https://modelcontextprotocol.io/specification/2026-07-28/basic/versioning)（2026-12-18 確認）
- [中継の `session.tools`、`session.request`](https://github.com/yuanying/mcp-relay/blob/eb4a34f1eb6e11c4e017e3fe520d4500229acf39/internal/relay/mcp.go) と [`session.probeCall`](https://github.com/yuanying/mcp-relay/blob/eb4a34f1eb6e11c4e017e3fe520d4500229acf39/internal/relay/probe.go)（2026-12-18 確認）
- [中継の `Handler.handle`](https://github.com/yuanying/mcp-relay/blob/eb4a34f1eb6e11c4e017e3fe520d4500229acf39/internal/relay/handler.go) と [`Open`](https://github.com/yuanying/mcp-relay/blob/eb4a34f1eb6e11c4e017e3fe520d4500229acf39/internal/relay/store.go)（2026-12-18 確認）
- [README「OAuth の上流ごとに MCP の版を選ぶ」](../../README.md#oauth-の上流ごとに-mcp-の版を選ぶ)（2026-12-18 確認）
