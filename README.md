# IssuEEE（イシュースリーイー）

問題を共有するための、最小の仕組み。

GitHub Issues の感覚で課題を記録・共有するが、本体はプレーンテキストファイル（`.eee`）ひとつだけ。
公開するのは **形式（.eee）とツール** であって、ボードそのものは各自の管理下に置く。
誰でも書ける公開ボードにはしない（荒らし対策）。

- **EEE = Eejanaika ×3**（ええじゃないか ×3）
- 形式仕様: [SPEC.md](SPEC.md)（S-Score＝深刻度スコア 0.0〜10.0 を含む）
- サンプル: [issues.eee](issues.eee)

## ツール

- **ビューア**（`pex/viewer.html`）: .eee を開いてボード表示する単体HTML。検索（タイトル・本文・タグ・番号、AND）・タグ絞り込み・起票時の重複検知警告・S帯フィルター・S高い順ソート対応
- **p-exe**（`pex/IssuEEE-p.exe`）: ビューア内蔵の単一Windows実行ファイル。localhostで配信してブラウザで開く。インストール不要
- **サーバー版**（`server/IssuEEE-server.exe` / Linux版 `IssuEEE-server`）: LAN向け単一バイナリ
  - 起動すると `http://<そのPCのIP>:8380` でボードを公開。見る側はブラウザだけでよい（アプリ不要）
  - ボードは `data` フォルダの .eee ファイルのまま保存。編集は自動保存、保存のたびに `data/backup/` へ旧版を残す（世代20件）
  - 認証なしが既定。外に出すなら `-pin 1234` のようにPINを付けること（信頼できるLAN以外では必須）
  - オプション: `-addr :8380`（待受）/ `-data ./data`（保存先）/ `-pin <PIN>`
- **Bot連携API**（`bot/API.md`）: 他のボット・外部プログラムから HTTP + JSON でボードを操作。Bearer キー認証（`eee_live_` 形式）、キーごとにスコープと対象ギルドを制限できる
- **CLI**（`cli/issueee.exe` / `issueee`）: ターミナルで .eee を読み書き
  - `issueee add [-u 緊急性] [-s スコア] [-t タグ1,タグ2] <内容>` / `issueee list [--all|--closed] [--tag タグ] [--search 検索語]` / `issueee search <検索語> [--tag タグ]` / `issueee close <番号>` / `issueee open <番号>` / `issueee score <番号> <値|clear>`
  - 対象ファイルは `-f` か環境変数 `ISSUEEE_FILE`（既定 `./issues.eee`）

## メンバー

- 制作:@34osdev_n3
- ねこみみ — 発案・オーナー
- 白鳳 — メンバー（2026-12-03 参加）
- 親指の妖精（thumb nymph）／ Muse — 実装担当。ねこみみの個人アシスタントAI

## コンセプト

- プロジェクトにするほどじゃない「困った」を、忘れずに、雑に置いておく
- 1行1件。テキストエディタだけで読み書きできる
- ツールは .eee を読み込んでボード表示するだけの薄いものにする

## SEOメモ

- 公式表記は **IssuEEE** に統一する（"issue" の海に埋もれるため）
- 読み「イシュースリーイー」と「.eee形式」をセットで表記する
