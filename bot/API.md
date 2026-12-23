# IssuEEE Bot API

他のボット・外部プログラムから、IssuEEE のボード（ギルドごと）を
HTTP + JSON で操作するためのAPIです。
Discord上の `!issueee` 連携コマンドは Muse AI 専用の経路として残り、
こちらは連携先ごとにキーを発行して使う汎用経路です。

制作:@34osdev_n3

## 認証

すべての `/api/v1/...` は Bearer キーが必要です。

```
Authorization: Bearer eee_live_<43文字>
```

キーは必ず **`eee_live_` から始まる52文字**です（Googleの `AIza…` のように
決まった接頭辞を持ちます）。後ろの43文字は256bitランダムの base64url です。
接頭辞があるので、漏れたときにIssuEEEのキーだと分かり、
シークレットスキャンでも `eee_live_[A-Za-z0-9_-]{43}` で拾えます。
**形式に合わないキーは、設定に書いても無効**になります
（接頭辞の無い旧形式キーはローテーションしてください）。

キーはサーバー側の環境変数で発行します。**キーを設定しないとAPI自体が起動しません**
（無認証で公開される事故防止）。

### キーの発行（サーバー管理者）

連携先ごとに1つ発行し、名前で区別します。生成は専用コマンドでどうぞ。

```sh
issueee-bot genkey
# eee_live_…（52文字）が1つ表示される。その場で環境変数へ入れること

# openssl でも同じ形式を作れる
printf 'eee_live_%s\n' "$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=\n')"
```

設定方法は2通りあります。

```sh
# 簡易形式: 名前:キー[:read|:write] をカンマ区切り。スコープ省略時は write
ISSUEEE_API_KEYS="muse-ai:eee_live_…,viewer:eee_live_…:read"

# JSON形式: 操作できるギルドをキーごとに制限できる（推奨）
ISSUEEE_API_KEYS_JSON='[{"name":"muse-ai","key":"eee_live_…","scopes":["read","write"],"guilds":["<guild_id>"]}]'
```

- `read` … 一覧・検索・取得・重複チェックのみ
- `write` … 起票・変更・close/open も可（read を含む）
- `guilds` … 書いたギルドだけ操作できる。省略すると全ギルド可
- キーの失効は、環境変数から消して再デプロイ（再起動）するだけです
- ローテーションは、新しい `eee_live_…` を発行して両側の環境変数を差し替え、再デプロイするだけです。旧キーはその時点で使えなくなります
- キーはチャットやリポジトリに書かないこと。連携先には安全な経路で渡すこと

### 待受アドレス

`ISSUEEE_API_ADDR`（例 `:8383`）→ 無ければ `:$PORT` → 無ければ `:8383`。

Railway では `$PORT` が自動で入ります。同じプロジェクトの他サービスからは
private networking（`http://<service>.railway.internal:$PORT`）で届くので、
外部公開しなくてもボット同士の連携ができます。
外部から使う場合は公開ドメインを付け、**必ず HTTPS 経由**でキーを送ってください。

## エンドポイント

ギルドは `/setup` 済みであることが前提です（未設定は `404 guild_not_setup`）。

| メソッド | パス | 権限 | 内容 |
|---|---|---|---|
| GET | `/healthz` | 不要 | 死活確認 `{"ok":true,"service":"issueee"}` |
| GET | `/api/v1/me` | read | 自分のキー名・スコープ・対象ギルド・`key_prefix`（`eee_live_`） |
| GET | `/api/v1/guilds/{guild_id}/issues` | read | 一覧。`?status=open\|closed\|all`（既定 open）、`?q=<検索語>`（空白区切りAND、本文・タグ・番号）、`?tag=<タグ>` |
| POST | `/api/v1/guilds/{guild_id}/issues` | write | 起票 |
| POST | `/api/v1/guilds/{guild_id}/duplicates` | read | 重複チェックだけ（起票しない） |
| GET | `/api/v1/guilds/{guild_id}/issues/{number}` | read | 1件取得 |
| PATCH | `/api/v1/guilds/{guild_id}/issues/{number}` | write | 部分変更 |
| POST | `/api/v1/guilds/{guild_id}/issues/{number}/close` | write | closed にする |
| POST | `/api/v1/guilds/{guild_id}/issues/{number}/open` | write | open に戻す |

### 課題オブジェクト

```json
{
  "guild_id": "1575676791593369681",
  "number": 4,
  "status": "open",
  "urgency": "高",
  "score": 7.5,
  "score_band": "高",
  "github_issue": 42,
  "tags": ["バグ", "Wi-Fi"],
  "text": "Wi-Fiが繋がらない"
}
```

`score` / `github_issue` は無いとき `null`、`tags` は無いとき `[]` です。

### 起票

```sh
curl -X POST "$ISSUEEE_API_URL/api/v1/guilds/$GUILD_ID/issues" \
  -H "Authorization: Bearer $ISSUEEE_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: <再送しても同じ値>" \
  -d '{"text":"Wi-Fiが繋がらない","urgency":"高","score":7.5,"tags":["バグ","Wi-Fi"]}'
```

- `text` 必須（改行は空白に潰され、1000文字で切られます）
- `urgency` は `無` / `低` / `高`（既定 `低`）、`score` は 0.0〜10.0
- `notify: false` を付けると Discord 監視チャンネルへの通知と議論スレッド作成を省きます
  （既定は通知あり。通常起票と同じ姿でチャンネルに出ます）
- 応答は `201 {"issue": {...}, "created": true, "duplicates": [...]}`。
  `duplicates` は重複検知で似ていると判定した既存課題（類似度付き）で、
  警告だけで起票は止まりません
- `Idempotency-Key` ヘッダーを付けると、同じキーでの再送は二重起票せず
  最初の課題を `200 {"created": false, ...}` で返します（24時間有効）。
  ネットワーク再試行するボットは付けることを推奨します

### 変更（PATCH）

送ったフィールドだけ変わります。全部検証してから適用するので、半端には変わりません。

```json
{"status":"closed","reason":"直した","urgency":"低","score":null,"tags":["バグ"],"add_tags":["要確認"]}
```

- `status` … `open` / `closed`。`reason` はフォーラムの状態タグ判定
  （「重複」「ミス起票」等なら解決済みにしない）に使われます
- `score` … 数値で設定、`null` で解除
- `tags` … 置き換え、`add_tags` … 追加（既存は残る）
- 状態が実際に変わったときだけ、Discord の ✅・スレッド・フォーラムタグ・
  GitHub 同期まで通常コマンドと同じ反映が走ります

### close / open

```sh
curl -X POST "$ISSUEEE_API_URL/api/v1/guilds/$GUILD_ID/issues/4/close" \
  -H "Authorization: Bearer $ISSUEEE_API_KEY" \
  -d '{"reason":"解決を確認した"}'
```

本文は省略可。既にその状態なら `200 {"changed": false, ...}` で何も起きません。

### エラー

```json
{"error": {"code": "unauthorized", "message": "有効なAPIキーがありません"}}
```

| HTTP | code | 意味 |
|---|---|---|
| 400 | `bad_request` | 入力が不正 |
| 401 | `unauthorized` | キーが無い・違う |
| 403 | `forbidden` | スコープ不足、または対象外ギルド |
| 404 | `guild_not_setup` / `not_found` | ギルド未設定 / 課題が無い |
| 429 | `rate_limited` | 120回/分（キーごと）を超えた |
| 500 | `internal` | サーバー側の失敗 |

## Node.js の例

```js
const res = await fetch(`${process.env.ISSUEEE_API_URL}/api/v1/guilds/${guildId}/issues`, {
  method: "POST",
  headers: {
    Authorization: `Bearer ${process.env.ISSUEEE_API_KEY}`,
    "Content-Type": "application/json",
    "Idempotency-Key": messageId, // 再送対策に元のメッセージID等
  },
  body: JSON.stringify({ text: "不具合の内容", urgency: "高", tags: ["バグ"] }),
});
const data = await res.json();
if (!res.ok) throw new Error(data.error.message);
console.log(`#${data.issue.number} として起票しました`);
```
