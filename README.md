# mcp-relay

kutara house から受けた道具の一覧取得と呼び出しを上流の MCP サーバーに取り次ぎます。
OAuth の上流にはオーナーの資格で、内部サービスには中継の ServiceAccount で接続します。
在室と道具の許可は家が確かめます。中継は家以外の要求を断り、上流の鍵を家にも住人にも渡しません。

**実際の Google と COROS への接続は、本番で本人と初めて確かめます。** テストはローカルの偽の TokenReview、OAuth、MCP サーバーを使います。

## Pod を準備する

1. [設定例](config.example.json) を複製し、使わない上流を削除します。`house` に家の ServiceAccount の完全な名前を指定します。
   `audience` は中継専用にし、家の projected ServiceAccount token の audience と合わせます。
   家には中継の HTTPS オリジンとその token のファイルだけを指定します。
2. 中継専用の ServiceAccount を作ります。ClusterRole で `authentication.k8s.io` の `tokenreviews` に `create` だけを許し、ClusterRoleBinding で結びます。
   中継は標準の ServiceAccount マウントの CA と token を使って `https://kubernetes.default.svc` に問い合わせます。Secret の読み書き権限は要りません。
3. 設定を `/etc/mcp-relay/config.json` にマウントします。場所を変える場合は Pod の環境変数 `MCP_RELAY_CONFIG` を指定します。
   家が信頼する証明書と秘密鍵を `tls_cert` と `tls_key` にマウントします。中継は HTTPS の 8443 番で待ちます。証明書や設定を変えたら Pod を作り直します。
4. OAuth の上流を使う場合は、`key_file` に暗号学的乱数の **32 バイトのバイナリ**を別の Secret からマウントします。改行や Base64 の文字列を含めません。
   `/data` に PVC をマウントし、UID 65532 が `data_dir` を作成できるようにします。
   ファイルロック、同じディレクトリでの rename と fsync が使えるボリュームが必要です。鍵や PVC を失うと再ログインが必要です。保存した承認や結果も復元できません。
5. 次節の手順で上流を準備します。イメージ `ghcr.io/yuanying/mcp-relay:<tag>` を 1 Pod、更新方式 Recreate で動かします。
   同じ PVC で複数の `serve` を同時に動かさないでください。終了時は要求、承認後の呼び出し、token 更新を待つため、Pod の終了猶予は 70 秒以上を確保してください。
   既定のコマンドは `/mcp-relay serve` です。ログイン前でも起動できます。Pod の exec と port-forward は管理者に限ってください。

## 上流を準備する

上流ごとに `kind` を指定します。省略時は `oauth` です。OAuth の上流は HTTPS に限り、住人と部屋の ID を送りません。

### OAuth の上流ごとに MCP の版を選ぶ

[設定例](config.example.json)では `gmail` と `calendar` に `"protocol": "2026-07-28"` を指定します。
中継はセッションを作らず、一覧の各ページと呼び出しに版・メソッド・クライアント情報を付けます。
呼び出しでは道具名も HTTP ヘッダーと本文でそろえます。
`protocol` を省くと、従来どおり `initialize` で `2025-11-25`、`2025-06-18`、`2025-03-26` のいずれかを選びます。
未対応の版や、廃止した `elicitation_probe` があれば起動しません。

`2026-07-28` では次のように動きます。

- 一覧と呼び出しの `clientCapabilities` で form elicitation への対応を伝えます。[Google の承認](#google-の承認)以外の `input_required` は 502 です。
- `inputSchema` に [`x-mcp-header` 注釈](https://modelcontextprotocol.io/specification/2026-07-28/basic/transports/streamable-http#custom-headers-from-tool-parameters)がある道具には対応しません。
  一覧には残し、警告には道具名だけを記録します。呼び出し時は引数を `Mcp-Param-*` に写さないため、上流が `-32020` で断ることがあります。

### 内部サービス（本棚）

書斎の本棚に直接接続する例です。中継の `servers` に次の項目を追加します。
[gated を経由する場合](docs/adr/0006-authenticate-internal-services.md#認証を前段に任せる内部サービス2026-12-18-追記)は、gated の audience で token を投影し、中継には本棚の `/mcp` だけを許します。
[家の設定](https://github.com/yuanying/penelope/blob/main/docs/house/config.md#部屋に置く-mcp-サーバー)では `mcp.servers` に同じ ID と許す道具を登録し、書斎の `mcp_servers` に `"bookshelf"` を追加します。

```json
{
  "id": "bookshelf",
  "kind": "internal",
  "url": "https://bookshelf.home.svc/mcp",
  "token_file": "/var/run/bookshelf/token",
  "ca_file": "/etc/bookshelf/ca.crt"
}
```

1. 中継の Pod に上流専用の [projected ServiceAccount token](https://kubernetes.io/docs/tasks/configure-pod-container/configure-service-account/#serviceaccount-token-volume-projection) をマウントします。
   volume の `serviceAccountToken.audience` を上流と合わせます。例は `bookshelf` です。中継は上流への HTTP 要求ごとに `token_file` を読み直し、`Authorization: Bearer` で送ります。
2. HTTPS で独自の CA を使う場合は `ca_file` に PEM 形式の証明書をマウントします。この上流の検証にはそのファイルの CA だけを使います。省略時はシステムの CA を使います。
   平文では token と呼び出し内容が経路上で読めます。経路を保護できる場合に限り、`ca_file` を省いて `http://bookshelf.home.svc:8080/mcp` のように指定できます。
   HTTP を許すのはホスト名が `.svc` または `.svc.cluster.local` で終わる内部サービスだけです。
3. 上流は TokenReview で自分専用の audience と中継の ServiceAccount 名の完全一致を確かめます。確認できなければ要求を断ります。
   `tools/call` では、家が確かめた住人と部屋の ID が `Kutara-Resident` と `Kutara-Room` に届きます。本棚は引数ではなく、このヘッダーで書き手を決めます。
   中継は道具の引数に ID を足しません。一覧取得や初期化には両ヘッダーを付けません。

内部サービスは MCP `2025-11-25`、`2025-06-18`、`2025-03-26` のセッションに対応します。
OAuth の設定欄があれば起動しません。`login` と `revoke` も受け付けません。

### Gmail と Google Calendar

1. [Google Workspace の Personal mode](https://developers.google.com/workspace/guides/configure-mcp-servers#quick-setup) で、本人がサービスごとに別のプロジェクトを用意します。
   [Google の取り消し](https://developers.google.com/identity/protocols/oauth2/web-server#tokenrevoke)は同じプロジェクトの全クライアントに及びます。ほかのアプリとも共有しないでください。
2. それぞれの API と MCP サービスを有効にします。Desktop または Web の OAuth クライアントを作り、「このクライアントを AI 搭載エージェントに使用する」を選びます。
   Web の場合は `http://127.0.0.1:43123/callback` をリダイレクト URI に登録します。
3. クライアントごとに `client_id` と `client_secret` の文字列を直下に持つ JSON オブジェクトを Secret から `client_file` にマウントします。
   ダウンロードした JSON に `installed` や `web` の階層があれば、その中の 2 項目だけを使います。値をリポジトリに入れないでください。

設定例のスコープは [Google の一覧](https://developers.google.com/workspace/guides/configure-mcp-servers) に従います。
[Gmail](https://developers.google.com/workspace/gmail/api/reference/mcp) は送信・転送・返信のない Self-mode です。フィルター用のスコープは要求しません。
[Calendar](https://developers.google.com/workspace/calendar/api/guides/configure-mcp-server) はカレンダー一覧、空き時間、予定の読み書きを許します。書き込み先のカレンダーは限定しません。

### COROS

設定例は米国の実ホスト `mcpus.coros.com` を使います。アカウントの地域が違う場合は、その上流の全 URL を同じ地域にそろえます。
`login` が戻り先を含めて公開クライアントを動的登録します。client secret や device code は不要です。

## ログインと取り消し

本人の端末で、同じ Pod に対して操作します。例の `relay` と `mcp-relay-0` を実際の namespace と Pod 名に置き換えます。

1. 端末を 1 つ開き、次のコマンドを実行したままにします。

   ```sh
   kubectl -n relay port-forward --address 127.0.0.1 pod/mcp-relay-0 43123:43123
   ```

2. 別の端末で 1 件ずつ実行します。毎回、表示された `http://127.0.0.1:43123/login` を同じ端末のブラウザで開き、本人が認可します。
   10 分以内に戻ると端末に `Login complete.` と出ます。コードや token の貼り付けは要りません。

   ```sh
   kubectl -n relay exec -it mcp-relay-0 -- /mcp-relay login gmail
   kubectl -n relay exec -it mcp-relay-0 -- /mcp-relay login calendar
   kubectl -n relay exec -it mcp-relay-0 -- /mcp-relay login coros
   ```

3. port-forward を Ctrl-C で止めます。再ログインも同じ手順です。Pod の再起動は不要です。

取り消すには対象の ID を指定します。port-forward は不要です。

```sh
kubectl -n relay exec -it mcp-relay-0 -- /mcp-relay revoke gmail
```

上流で取り消しに成功してからローカルの組を削除します。失敗した場合は上流のアカウント設定でも認可を確認してください。
再ログインだけでは古い認可の取り消しにはなりません。`protocol` だけを変える場合は取り消しも再ログインも不要です。
それ以外の上流の設定を変える前に、古い設定のまま取り消してください。暗号文は接続先やスコープなどと結び付いているため、変更後には読み出せません。

## 家からの要求

[家から中継への要求](https://github.com/yuanying/penelope/blob/main/docs/house/mcp.md#家から中継への要求) に従い、`Authorization: Bearer` と JSON 本文を送ります。
`id` は英小文字で始まる英小文字と数字の組です。上流へは要求ごとに Streamable HTTP で接続します。

| POST | 本文 | 成功時の JSON |
| --- | --- | --- |
| `/v1/servers/<id>/tools/list` | `{}` | 全ページの `{"tools":[...]}` |
| `/v1/servers/<id>/tools/call` | `{"resident_id":"fern","room_id":"workroom","name":"list_events","arguments":{}}` | `content` と、あれば `structuredContent`、`isError` |

- token 不正は 401、別の主体は 403、審査不能は 503 です。不正な本文は 400、未登録の上流は 404、64 KiB 超の本文は 413 です。
- 上流の認証・通信失敗と全ページ合計で 8 MiB 超の応答は 502、認証と全ページを含め 25 秒で 504 です。家は 30 秒待ちます。
- OAuth の上流では access token の残りが 1 分以下なら送る前に更新します。上流の 401 では次の要求のために更新します。更新開始後は家が接続を切っても、独立した 15 秒の期限で新しい組を取得し、保存します。
- どちらの上流でも、書き込みの二重実行を避けるため道具を自動で呼び直しません。
- 道具自身の失敗は 200 の `isError: true` です。ログには HTTP の結果と、認証済みの呼び出しの住人・部屋・上流・道具を記録します。

### Google の承認

Gmail と Google Calendar の `tools/call` で Google が本人に承認を求めた場合だけ、家に `202` と[承認待ち](https://github.com/yuanying/penelope/blob/main/docs/house/approvals.md#中継が返す承認待ち)を返します。家は同じ上流と承認 ID を使い、要求ごとに家の Bearer token を送ります。

| 要求 | 本文 | 成功 |
| --- | --- | --- |
| `POST /v1/servers/<server>/approvals/<id>/answer` | `{"choice":"once"}` など、その回の選択肢を一つ | `202`、`choice` と `answered_at`。実行結果は別に取得します。 |
| `GET /v1/servers/<server>/approvals/<id>` | なし | `200`、[状態と結果](https://github.com/yuanying/penelope/blob/main/docs/house/approvals.md#状態の読み方) |
| `POST /v1/servers/<server>/approvals/<id>/ack` | `{}` | `204`。同じ受領を繰り返しても `204` です。 |

- 期限は依頼から 7 日です。Google が示した一度の許可 `once`、拒否 `deny` がそろわなければ問いを取り次ぎません。道具全体への許可があるときだけ `always` も選べます。同じ Google アカウントと OAuth クライアントでその道具を使う他の住人や、別の宛先にも効きます。
- 知らない ID や上流は 404、不正な選択は 400、期限切れや回答済みの依頼への回答、結果が出る前の受領は 409 です。回答の応答が途切れたら、再送せずに状態を読みます。
- 許可を受けた中継は元の呼び出しを一度だけ再開します。拒否の通知が失敗しても `denied` のままです。無回答なら `expired` です。再開に着手した後に結果を確認できない場合や、状態と結果を合わせて 8 MiB を超えた場合は `unknown` です。書き込みが済んでいないか本人が確かめてください。
- `data_dir` に `<server>.enc.approval-<id>` を作り、token と同じ `key_file` で一件ずつ暗号化します。再起動後も未着手の許可を処理します。再ログイン後の資格で古い依頼は実行しません。家や上流の設定を変える前に、承認と結果の受領を済ませてください。
- 受領後は本文を消し、受領済みの印を残します。未受領の結果と印のために PVC の空きを確保してください。古いバックアップを復元してそのまま起動すると、実行済みの許可が未着手に戻る危険があります。[ADR-0008](docs/adr/0008-resume-google-tools-on-owner-approval.md) に判断の理由があります。

## 開発

`make help` で一覧を表示します。`make test` は Go だけで動きます。`make lint` と `make vuln` は go.mod のツールを使います。
`make build` で実行ファイル、`make image` でローカルのイメージを作れます。[設計判断](docs/adr/) も参照してください。

`vX.Y.Z` タグで GitHub Release と GHCR に公開します。初回は手動のタグが必要です。
月曜日の週次処理は、前のタグ以降の変更が Renovate のみでリリース対象に差分がある場合にパッチ版を出します。
