# 0005. ログは呼び出し元と処理の記録に限る

- Date: 2026-12-17
- Status: Accepted

## Context

家からは住人、部屋、道具、引数が一緒に届く。誰がどの部屋から呼んだかを調べるのに、メールの内容や token は必要ない。一方、家に返す 502 だけでは、上流が HTTP で要求を断ったのか、道具の結果を返さずに中継に別の要求を送ったのかを区別できない。

## Decision

中継は認証済みの呼び出しについて住人と部屋の ID、上流、道具の名前と処理の成否を記録する。認証前は身元を記録しない。

上流とのやり取りに失敗したときは、中継が決めた分類で失敗の種類を記録する。上流から記録してよいのは HTTP 状態コード、パラメーターを除いたメディア型、JSON-RPC エラーの数値コード、上流からの要求のメソッド名だけとする。取り出せない値は省く。

要求と結果の本文、引数、ヘッダーそのもの、認可の途中の値、token、client secret はログに出さない。失敗時も外部のエラー本文や例外の文字列はログや家への応答に写さない。

### 本 ADR で決定しないこと

- ログの保管期間と閲覧権限は配置の管理者が決める。

## Consequences

権限の利用を追い、失敗の種類を区別できる。ログから引数や上流のエラーの詳細は再現できない。住人の行動は分かるためログの閲覧者も限る必要がある。

## Related ADRs

- Related: [ADR-0001 家に代わって上流の道具を呼ぶ](0001-relay-house-tools.md)
- Related: [ADR-0002 家の ServiceAccount だけを通す](0002-verify-the-house.md)
- Related: [ADR-0003 上流ごとに token を暗号化して PVC に持つ](0003-store-encrypted-tokens.md)
- Related: [ADR-0004 本人が Pod の中でログインする](0004-login-inside-the-pod.md)

## References

- [中継の `Handler.handle`（v0.1.0）](https://github.com/yuanying/mcp-relay/blob/2e30be52631bc97297cc09128fc28903283c1151/internal/relay/handler.go) と [`session.send`、`event`（v0.1.0）](https://github.com/yuanying/mcp-relay/blob/2e30be52631bc97297cc09128fc28903283c1151/internal/relay/mcp.go)（2026-12-17 確認）
- [家の MCP「家から中継への要求」](https://github.com/yuanying/penelope/blob/62c1864e3c3ce1652e1257abb7302ab30e7891fc/docs/house/mcp.md#家から中継への要求)（2026-12-17 確認）
- [llm-proxy「書かないもの」](https://github.com/yuanying/llm-proxy/blob/main/docs/adr/0005-keeping-secrets-out-of-logs.md)（2026-12-17 確認）
