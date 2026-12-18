# 0008. Google の承認を家に渡し、本人が許した呼び出しだけを一度再開する

- Date: 2026-12-18
- Status: Accepted

## Context

Google は同じ道具でも、予定の参加者やメールの宛先などに応じて実行前に本人の答えを求める。中継がフォームへの対応を申告しないと、承認が必要な呼び出しは断られる。中継は承認要求を受けても家に通信失敗を返してきた。家には本人の窓口があるが、Google に答えるには中継だけが持つ資格と元の呼び出しが要る。

家への一度の応答には 25 秒の制限がある。本人はその間に答えるとは限らない。答えを受け取ったことと、予定を作成できたことは別である。

## Decision

### 1. 上流の問いと元の呼び出しを固定する

家から答えを受け取れる中継は、MCP 2026-07-28 を選んだ OAuth の上流だけに `clientCapabilities` で form elicitation への対応を伝える。一覧でも呼び出しでも、版と必須ヘッダーの規則は変えない。

Gmail と Google Calendar の `tools/call` が `input_required` で一つの承認を求めたときだけ家に取り次ぐ。Google の問いと元の引数から、宛先全員を含む操作の内容と影響を示す。今回の選択肢に一度の許可と拒否がそろわない、または問いや許す範囲を示せない場合は失敗とし、再開しない。通信や機能の申告に関するエラーは承認要求として扱わない。

「いつも許す」は Google が今回、道具全体への許可を示したときに限る。同じアカウントと OAuth クライアントの同じ道具を使える他の住人や別の宛先にも効くことを伝える。宛先や対象に限る許可と取り違えない。次の呼び出しでも Google の判定に従い、中継は自動で答えない。

### 2. 依頼と回答を保存してから家に返す

守るのは本人のデータと実行を許す権限である。承認ごとに、家、上流と認証先、ログイン、元の名前と引数、Google の再開用の値 `requestState`、問い、選択肢と期限を結び付ける。token の更新ではログインの同一性を保ち、再ログイン後の資格には許可を引き継がない。

依頼、回答、結果は token と同じく PVC に置き、別の Secret（`mcp-relay-key`）の鍵で認証付き暗号を使って保護する。保存前に受け付けを返さない。読み出せない、または元の認可を確かめられないときは実行しない。資格と `requestState` は家にも住人にも渡さない。問い、表示内容、引数、回答、結果の本文、資格、再開用の値はログや CLI に出さない。

家の要求ごとに TokenReview を行う。元の家と上流に対して、依頼から 7 日以内で期限に達していない間だけ、その回の選択肢から一つの答えを受け付ける。期限の判定と回答の確定は分けない。無回答なら期限切れ、拒否なら受け付けた時点で拒否とする。Google に拒否を伝えられなくても許可には変えない。

### 3. 再開に着手したら送り直さない

家には実行完了を待たずに回答の受け付けを返す。許されたら、保存した名前と引数に `requestState` と今回の答えだけを加えて再開する。表示用の値から引数を組み直さない。新たな問いには答えを流用しない。

送信の直前に着手を保存する。再起動時には未着手の許可だけを再開する。着手後に結果を確かめられなければ、書き込みが済んだ可能性を示す `unknown` で終える。状態と結果を合わせて家の 8 MiB の上限を超える場合も同じである。

家が受領を返すまで確定した結果を保つ。受領後は依頼や結果の本文を削除し、同じ受領に再び応じられるように受領済みの印を残す。

### 本 ADR で決定しないこと

- 本人の認証、住人とオーナーの照合、結果の配送は家の「承認の窓口」で定める。
- 上流の選択と Google に許す権限は配置の管理者が README の「上流を準備する」に従って決める。

## Consequences

家は Google の資格を持たず、接続が途切れても結果だけを取り直せる。二重の書き込みを避ける代わりに、送信の直前に中継が止まると、実際には送らなかった場合も本人が結果を確かめる必要がある。受領されない記録と受領済みの印は PVC を使い続けるため、容量の管理が要る。

## Related ADRs

- Related: [ADR-0002 家の ServiceAccount だけを通す](0002-verify-the-house.md)
- Related: [ADR-0003 上流ごとに token を暗号化して PVC に持つ](0003-store-encrypted-tokens.md)
- Related: [ADR-0005 ログは呼び出し元と処理の記録に限る](0005-keep-secrets-out-of-logs.md)
- Related: [ADR-0007 OAuth の上流ごとに MCP の版を選ぶ](0007-select-mcp-protocol-per-oauth-server.md)（家から回答を受け取れるまでの制限が終わる）
- Related: [家の ADR-0133 住人の操作の承認は、オーナーが家の一つの窓口で答える](https://github.com/yuanying/penelope/blob/34c527b995b5d01d22c8f2b02928d661a4495c50/docs/adr/0133-answer-resident-approvals-at-one-house-desk.md)

## References

- [Google Workspace MCP「How form elicitation works」「Approval choices reference」「Handle approvals in headless agents」](https://developers.google.com/workspace/guides/mcp-elicitation)（2026-12-18 確認）
- [MCP 2026-07-28 Schema「InputRequiredResult」「CallToolRequestParams」](https://modelcontextprotocol.io/specification/2026-07-28/schema#inputrequiredresult)（2026-12-18 確認）
- [承認の窓口「中継が返す承認待ち」「家と中継の回答と結果」](https://github.com/yuanying/penelope/blob/34c527b995b5d01d22c8f2b02928d661a4495c50/docs/house/approvals.md)、[家の MCP「家から中継への要求」](https://github.com/yuanying/penelope/blob/34c527b995b5d01d22c8f2b02928d661a4495c50/docs/house/mcp.md#家から中継への要求)（2026-12-18 確認）
- [中継の `session.send` と `session.decode`](https://github.com/yuanying/mcp-relay/blob/1f7cd6a301e7c13ace260e755ccf0c22eb7c0f2e/internal/relay/mcp.go)、[`Handler.handle`](https://github.com/yuanying/mcp-relay/blob/1f7cd6a301e7c13ace260e755ccf0c22eb7c0f2e/internal/relay/handler.go)、[README「上流を準備する」](../../README.md#上流を準備する)（2026-12-18 確認）
