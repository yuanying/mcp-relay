# 0002. 家の ServiceAccount だけを通す

- Date: 2026-12-17
- Status: Accepted

## Context

家は在室を確かめてから住人と部屋を中継に伝える。配置の ServiceAccount から直接中継に届く要求も通せば、家による在室の確認も道具の制限も効かない。

## Decision

オーナーのデータと書き込み権限を守る。中継は HTTPS で家の Bearer token を受け、要求ごとに Kubernetes の TokenReview に中継専用の audience を指定する。認証が成功し、結果にその audience が含まれ、主体が設定した家の ServiceAccount と完全に一致したときだけ取り次ぐ。住人と部屋は認証には使わない。

設定が欠けていれば起動しない。審査できなければ断る。以前の成功で代用しない。

### 本 ADR で決定しないこと

- 家の ServiceAccount 名と audience の値は配置の管理者が決める。

## Consequences

同じクラスタの別の Pod が中継に届いても、それだけでは道具を呼べない。家の判断は信頼する。API サーバーの障害中は家も道具を使えない。

## Related ADRs

- Related: [ADR-0001 家に代わって上流の道具を呼ぶ](0001-relay-house-tools.md)
- Related: [ADR-0005 ログは呼び出し元と処理の記録に限る](0005-keep-secrets-out-of-logs.md)

## References

- [家の MCP「家から中継への要求」](https://github.com/yuanying/penelope/blob/62c1864e3c3ce1652e1257abb7302ab30e7891fc/docs/house/mcp.md#家から中継への要求)（2026-12-17 確認）
- [Kubernetes TokenReviewSpec と TokenReviewStatus](https://kubernetes.io/docs/reference/kubernetes-api/authentication-resources/token-review-v1/)（2026-12-17 確認）
