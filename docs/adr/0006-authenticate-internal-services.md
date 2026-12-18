# 0006. 内部サービスには中継の ServiceAccount で接続し、道具の呼び出しに住人と部屋を添える

- Date: 2026-12-18
- Status: Accepted

## Context

書斎に置く本棚の MCP サーバーはクラスタ内で動き、OAuth の認可サーバーを持たない。感想の書き手を住人ごとに区別したいが、道具の引数は呼び手が決める。引数に書かれた名前では書き手を確かめられない。

家は在室と道具の許可を確かめ、住人と部屋の ID を引数とは別に中継に渡す。中継は家を認証するが、OAuth の上流にはこの ID を渡していない。

## Decision

中継の設定で明示した上流だけを内部サービスとして扱う。種類を省いた上流には、ADR-0001 の Decision（家に代わって上流の道具を呼ぶ）どおり OAuth の資格を使う。OAuth の上流には住人と部屋の ID を送らない。同じ上流に内部サービスと OAuth の設定が混ざっていれば起動しない。

内部サービスには中継自身の ServiceAccount の token を Bearer として送る。中継は送信ごとに、Pod に投影された token を読み直す。家の token は転送しない。

内部サービスに直接接続する場合は、上流専用の audience を指定する。内部サービスは TokenReview でその audience と中継の ServiceAccount の完全一致を確かめられた要求だけを受け付ける。

Penelope の ADR-0132 の Decision 項 4（家は取り次ぎ、上流の鍵は別の中継サービスが持つ）に従い、家から中継への要求は変えない。住人と部屋の ID は原則として中継までとし、内部サービスの `tools/call` にだけ両 ID を伝える。中継が家を認証した後、本文から両 ID を取り出し、専用の HTTP ヘッダーに入れる。家から届いたヘッダーは写さず、どの上流でも道具の引数に ID を足さない。

HTTPS の証明書を検証し、独自の CA は指定した上流だけで信頼する。平文の HTTP は、内部サービスのホスト名が `.svc` または `.svc.cluster.local` で終わる場合に限る。宛先の条件を外れた設定や指定した CA を読めない設定では起動しない。token の取得や認証に失敗しても、別の資格で代用せず、道具を呼び直さない。ログに token やヘッダーを写さず、認証済みの呼び出しには引き続き住人と部屋の ID を記録する。

### 認証を前段に任せる内部サービス（2026-12-18 追記）

本棚の MCP はクラスタの外からも HTTPS で使えるように、認証を担う gated の後ろに置く。認証を前段に任せる場合は、上流専用ではなく前段の audience を指定して token を投影する。中継のコードも設定の形式も変えない。`kind` は `internal` のまま、`token_file` でこの token を指定する。`ca_file` を省くと、中継はシステムのルート証明書で接続先の証明書を検証する。

前段は token を確かめ、上流に token を渡さずに認証した主体を伝える。`Kutara-Resident` と `Kutara-Room` は書き換えずに渡す。上流は前段の主張を検証し、`sub` が中継の ServiceAccount 名と完全に一致したときだけ要求を受け付け、両ヘッダーを信頼する。確認できなければ要求を断る。本棚が検証するのは gated が発行した `Gated-Assertion` である。

上流専用の audience と違い、前段の audience を持つ token は前段の後ろにあるすべての上流の認証に使える。そのため、前段が中継の ServiceAccount に許す宛先は、対象の上流の道具の呼び出し口だけに限る。gated の `NetworkRoleBinding` では本棚の `/mcp` だけを許し、ほかの宛先への許可を足さない。

### 本 ADR で決定しないこと

- 上流の宛先、CA、audience、どの部屋でどの道具を許すかは配置の管理者が決める。
- 設定欄とヘッダーの名前は README の「内部サービス（本棚）」で定める。

## Consequences

本棚は住人の資格や OAuth の認可サーバーを持たずに書き手を区別できる。その代わり、内部サービスには誰がどの部屋から呼んだかが分かる。上流は中継の認証と家の在室判断を信頼する。平文の経路では token や ID の盗聴と改ざんを防げないため、配置側で経路を保護する必要がある。

## Related ADRs

- Related: [ADR-0001 家に代わって上流の道具を呼ぶ](0001-relay-house-tools.md)（OAuth による接続と ID の非送信は OAuth の上流に適用する）
- Related: [ADR-0002 家の ServiceAccount だけを通す](0002-verify-the-house.md)
- Related: [ADR-0005 ログは呼び出し元と処理の記録に限る](0005-keep-secrets-out-of-logs.md)
- Related: [Penelope ADR-0132 家の MCP の道具は、置いた部屋にいるエージェントだけが使える](https://github.com/yuanying/penelope/blob/75cae14e78c0a4bbfa1f4fb4f676e510541e33ea/docs/adr/0132-offer-house-mcp-tools-only-in-their-rooms.md)

## References

- 本棚アプリの中継への申し送り「なぜ」「頼みたい変更」節（bookshelf-app の `notes/relay-handoff.md`、2026-12-18 確認）
- [家の MCP「家から中継への要求」](https://github.com/yuanying/penelope/blob/75cae14e78c0a4bbfa1f4fb4f676e510541e33ea/docs/house/mcp.md#家から中継への要求)（2026-12-18 確認）
- [中継の `Handler.handle`](https://github.com/yuanying/mcp-relay/blob/01aa77a3558e6be214b507b87779997a5f0ae2cd/internal/relay/handler.go) と [`session.request`](https://github.com/yuanying/mcp-relay/blob/01aa77a3558e6be214b507b87779997a5f0ae2cd/internal/relay/mcp.go)（2026-12-18 確認）
- [Kubernetes「ServiceAccount token volume projection」](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#serviceaccount-token-volume-projection) と [TokenReviewSpec、TokenReviewStatus](https://kubernetes.io/docs/reference/kubernetes-api/authentication-resources/token-review-v1/)（2026-12-18 確認）
- [README「内部サービス（本棚）」](../../README.md#内部サービス本棚)（2026-12-18 確認）
- 本棚アプリからの申し送り「本棚の MCP」（penelope のタスク記録 `PROGRESS.md`、2026-12-18 確認）
- [中継の `validURL` と `config.openServers`](https://github.com/yuanying/mcp-relay/blob/1f7cd6a301e7c13ace260e755ccf0c22eb7c0f2e/cmd/mcp-relay/config.go) と [`internalService.tools`](https://github.com/yuanying/mcp-relay/blob/1f7cd6a301e7c13ace260e755ccf0c22eb7c0f2e/internal/relay/internal.go)（2026-12-18 確認）
