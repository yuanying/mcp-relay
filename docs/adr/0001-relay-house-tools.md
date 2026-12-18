# 0001. 家に代わって上流の道具を呼ぶ

- Date: 2026-12-17
- Status: Accepted

## Context

家とは、どの住人がどの部屋にいて、そこでオーナーのどの道具を使えるかを決めるサービスである。家は上流の鍵を持たずに道具の一覧と呼び出し結果を必要とする。予定の登録など、同じ要求を繰り返すと結果が変わる道具もある。

## Decision

中継は家から上流の ID を受け、設定で決めた接続先にだけ OAuth の資格で接続する。MCP の初期化と一覧の全ページの取得、または指定された道具の呼び出しを引き受ける。住人と部屋の ID や家のヘッダーは送らない。道具の許可は家に任せる。

未登録の上流には送らない。時間と大きさに上限を置き、途中までの一覧は返さない。道具自身が返す失敗は結果として渡す。通信や認証の失敗は区別して返し、呼び出しを自動で再送しない。

### 本 ADR で決定しないこと

- 部屋と道具の組み合わせは家の管理者が家の設定で決める。

## Consequences

家も住人も上流の鍵を持たずに済む。中継が止まると家の道具は使えない。通信が切れた場合、書き込みが済んだかは呼び手が確かめる。

## Related ADRs

- Related: [ADR-0002 家の ServiceAccount だけを通す](0002-verify-the-house.md)
- Related: [ADR-0003 上流ごとに token を暗号化して PVC に持つ](0003-store-encrypted-tokens.md)
- Related: [ADR-0005 ログは呼び出し元と処理の記録に限る](0005-keep-secrets-out-of-logs.md)
- Related: [ADR-0006 内部サービスには中継の ServiceAccount で接続し、道具の呼び出しに住人と部屋を添える](0006-authenticate-internal-services.md)
- Related: [ADR-0007 OAuth の上流ごとに MCP の版を選ぶ](0007-select-mcp-protocol-per-oauth-server.md)

## References

- [家の MCP「家から中継への要求」](https://github.com/yuanying/penelope/blob/62c1864e3c3ce1652e1257abb7302ab30e7891fc/docs/house/mcp.md#家から中継への要求)（2026-12-17 確認）
- [家の設定「部屋に置く MCP サーバー」](https://github.com/yuanying/penelope/blob/62c1864e3c3ce1652e1257abb7302ab30e7891fc/docs/house/config.md)（2026-12-17 確認）
- [MCP Transports, Streamable HTTP](https://modelcontextprotocol.io/specification/2025-11-25/basic/transports)（2026-12-17 確認）
