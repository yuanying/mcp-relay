# 0004. 本人が Pod の中でログインする

- Date: 2026-12-17
- Status: Accepted

## Context

OAuth の認可は本人のブラウザで行い、token はクラスタの中で使う。手元で token を取得すると、本人がその値を Pod へ運ぶ必要がある。家にログインの口は要らない。

## Decision

中継と同じ Pod で、本人が上流を選んでログイン用のコマンドを動かす。ブラウザの戻り先は loopback だけに開き、本人が port-forward で届ける。毎回 state で開始した手続きと照合し、PKCE でその手続きだけが認可コードを交換できるようにする。照合や交換に失敗したら保存しない。

クライアントは事前登録したものを Secret で渡すか、上流に動的に登録する。再ログインも取り消しも上流ごとに行う。取り消しの単位がプロジェクトなら上流ごとにプロジェクトを分ける。

### 本 ADR で決定しないこと

- 上流ごとのクライアントの準備は README のログイン手順で扱う。

## Consequences

token を手で運ばずに済み、家から資格を書き換える道もない。本人には Pod でのコマンド実行とポート転送の権限が要る。

## Related ADRs

- Related: [ADR-0003 上流ごとに token を暗号化して PVC に持つ](0003-store-encrypted-tokens.md)
- Related: [ADR-0005 ログは呼び出し元と処理の記録に限る](0005-keep-secrets-out-of-logs.md)

## References

- [RFC 8252, Loopback Interface Redirection](https://www.rfc-editor.org/rfc/rfc8252#section-7.3)（2026-12-17 確認）
- [RFC 7636, Protocol](https://www.rfc-editor.org/rfc/rfc7636#section-4)（2026-12-17 確認）
- [Google OAuth, Token revocation](https://developers.google.com/identity/protocols/oauth2/web-server#tokenrevoke)（2026-12-17 確認）
- [Google Workspace MCP, Quick setup for personal use](https://developers.google.com/workspace/guides/configure-mcp-servers#quick-setup)（2026-12-17 確認）
