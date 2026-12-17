# 0003. 上流ごとに token を暗号化して PVC に持つ

- Date: 2026-12-17
- Status: Accepted

## Context

中継はオーナーが許した権限を、Pod の再起動をまたいで使う。OAuth の更新で新しい refresh token が返ると、古いものが無効になる場合がある。複数の要求が同じ古い組を読んで更新を競ってはならない。

## Decision

上流ごとに access token と refresh token、期限、クライアントの識別子を一組として認証付き暗号で保護する。暗号文は永続ボリューム（PVC）に置き、鍵は別の Secret で渡す。別の上流への移し替え、改ざん、鍵の欠落を許さず、読めなければ送らない。

同じ上流の更新、ログイン結果の保存、取り消しは互いに排他とする。利用前に期限が近ければ更新し、上流が 401 を返したときも次の要求のために更新する。新しい refresh token が無ければ元のものを保つ。新しい組を一緒に保存してから古い組と入れ替える。保存に失敗した組で道具を呼ばない。

### 本 ADR で決定しないこと

- 鍵の作成と PVC の管理は配置の管理者が担う。

## Consequences

中継に Secret の書き換え権限を与えずに済む。鍵と PVC の両方を読める者は token を使える。発行から保存までの間に停止すると再ログインが必要になることがある。

## Related ADRs

- Related: [ADR-0001 家に代わって上流の道具を呼ぶ](0001-relay-house-tools.md)
- Related: [ADR-0004 本人が Pod の中でログインする](0004-login-inside-the-pod.md)
- Related: [ADR-0005 ログは呼び出し元と処理の記録に限る](0005-keep-secrets-out-of-logs.md)

## References

- [RFC 6749, Refreshing an Access Token](https://www.rfc-editor.org/rfc/rfc6749#section-6)（2026-12-17 確認）
- [llm-proxy「書き換えは atomic に」](https://github.com/yuanying/llm-proxy/blob/main/docs/adr/0002-token-storage-and-refresh.md)（2026-12-17 確認）
