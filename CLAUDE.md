# mcp-relay

- 設計判断は [docs/adr/](docs/adr/) にあります。家との契約は [家の MCP](https://github.com/yuanying/penelope/blob/main/docs/house/mcp.md#家から中継への要求) に合わせます。
- `cmd/mcp-relay` が設定と Pod 内の CLI、`internal/relay` が認証、OAuth、保存、MCP を扱います。部屋と道具の許可は家が決めます。
- TokenReview を省略する経路や、家が URL を指定する経路を作りません。失敗した呼び出しを自動で再送しません。
- 引数、結果、認可コード、資格、外部のエラー本文をログや CLI に出しません。鍵と Secret はコミットしません。
- 守る振る舞いをテスト名に書き、先に失敗を確認します。`make test` はループバックの偽サーバーだけを使います。実アカウントの試験は本人と別に行います。
- `make help` が入口です。変更後は `make fmt-check vet lint test tidy vuln` を通し、tidy 後の差分を確認します。
