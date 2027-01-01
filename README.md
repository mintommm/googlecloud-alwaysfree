# Always Free Google Cloud Infrastructure & Automation

Google Cloud Platform (GCP)のAlways Free（無料枠）インスタンス上で常駐稼働するDiscordコントローラーBot (`apps/minecraft-controller`)、マネーフォワードME家計簿明細の自動蓄積パイプライン (`apps/moneyforwardme-to-bigquery`)、およびそれらを支えるインフラ定義（Terraform）を管理するモノレポリポジトリ。

---

## システムアーキテクチャとインフラ設計根拠 (Why)

```mermaid
graph TD
    subgraph GCE_ALWAYS_FREE ["常駐 GCE インスタンス (always_free: e2-micro / Always Free $0.00)"]
        BOT["apps/minecraft-controller<br/>(Discord Bot / Go 1.26)"]
        TIMER["systemd timer<br/>(moneyforward-sync.timer: 毎朝07:00 JST)"]
        TRIGGER["/usr/local/bin/trigger-moneyforwardme-to-bigquery.sh<br/>(MemoryMax=256M 保護)"]
        TIMER -->|起動| TRIGGER
    end

    subgraph MINECRAFT_SYS ["Minecraft システム"]
        USER_MC[プレイヤー] -->|Discord コマンド| BOT
        BOT -->|DDNS 自動更新| CF[Cloudflare API]
        BOT -->|Webhook リッスン :80| GH_CONFIG[設定リポジトリ Webhook]
        BOT -->|1時間サイレントバックアップ| GCS[GCS バケット (5世代バージョニング)]
        BOT -->|Compute Engine REST API / VPC内部SSH| GCE_MC[minecraft01 (Bedrock Server: c4d-highcpu-2)]
    end

    subgraph MONEYFORWARD_SYS ["マネーフォワードME 自動蓄積パイプライン"]
        TRIGGER -->|POST / (OIDC IDトークン認証)| RUN["Cloud Run (apps/moneyforwardme-to-bigquery)<br/>Playwright / Python 3.13"]
        RUN -->|セッション取得・自動延長保存| SM["Secret Manager<br/>(mf-session-cookie)"]
        RUN -->|CSVダウンロード (当月・先月・前々月)| MF[マネーフォワードME]
        RUN -->|row_hash による MERGE アペンド| BQ["BigQuery (moneyforward dataset)<br/>raw_transactions / v_transactions_latest"]
        RUN -->|実行結果通知| DISCORD[Discord Webhook]
    end
```

### 2つのGCEインスタンスの役割分離とコスト最適化
- **常駐Botインスタンス (`always_free`)**:
  - `e2-micro` / `us-central1-a` / Debian 12 / GCP Always Free（無料枠）。
  - 24時間常駐し、Discordコマンド受信、Cloudflare DDNS更新、外部設定リポジトリからのWebhook受信を担当。
- **Minecraftサーバーインスタンス (`minecraft01`)**:
  - `c4d-highcpu-2`（2 vCPU / 3 GB RAM） / `asia-northeast1-b` / `10 GB hyperdisk-balanced`（無料ベースライン `3,000 IOPS`・`140 MiB/s` 固定）/ `GVNIC` / Container-Optimized OS (`cos-stable`) / `TICK_DISTANCE=10` / オンデマンド運用（プレイ中のみ起動）。
  - `e2-micro`で動かさない理由: `e2-micro`（1GB RAM）ではBedrockサーバーがメモリ不足でクラッシュするため、必要なリソースを持つインスタンスをプレイ時のみ起動してコストを抑える。
  - サービスアカウント構成: `always_free`と`minecraft01`の双方にCompute Engineデフォルトサービスアカウント（`cloud-platform`スコープ）を付与し、起動時のGCS自動リストア・バックアップ退避・Cloud Logging出力を行う。

### 動的IP運用とDNS伝播確認
- **静的IPを使わない理由**: Always Freeでは停止中のインスタンスに紐づく未使用静的IPに課金が発生するため、エフェメラル動的外部IPを採用。
- **自己修復DDNS**: 起動時にGCEメタデータサーバー（`Metadata-Flavor: Google`）から外部IPを取得し、Cloudflare APIで`alwaysfree.krmtn.org`（`Proxied: true`）を自動更新。
- **DNS反映確認付き起動通知**:
  `minecraft01`起動時はワールド切替・ルール適用・実反映検証がすべて完了してから`minecraft.krmtn.org`（`Proxied: false`, `TTL: 60秒`）を更新し、公開DNS（`1.1.1.1`）で名前解決の伝播を確認したうえで起動操作者へ`@メンション`通知を送信する（未設定ワールドへのフライング入場とDNSキャッシュ遅延による接続失敗を防止）。

---

## Discord Bot (`apps/minecraft-controller/`) の設計判断

- **実装言語**: Go 1.26。
- **GCE REST API直接呼び出しによる省CPUポーリング**:
  - `e2-micro`上で`gcloud compute instances describe`（Pythonプロセス）を高頻度で起動するとCPU負荷が高騰するため、GCEメタデータサーバーからOAuth2トークンを取得してCompute Engine v1 REST APIを直接呼び出し、インスタンス稼働状態（`status`）と外部IP（`natIP`）を照会する。
  - `minecraft01`が停止中（`TERMINATED`）の間はポーリング間隔を30秒に緩和し、稼働中のストリーム再接続時は5秒間隔で試行する。また、外部要因でインスタンスが停止していた場合はSticky Panelを自動的に停止中表示へ自己修復する。
- **Discord Gateway WebSocket死活監視（Watchdog）**:
  - 長期稼働中にDiscord GatewayのWebSocket接続が切断されたままプロセスが残存する事象を防ぐため、1分周期で`startDiscordWatchdog`が接続状態とAPI応答（`dg.User("@me")`）を確認する。
  - 切断検知時は再接続を試行し、3回連続で失敗した場合はプロセスを終了して`systemd`（`Restart=always`）による自動再起動へ委譲する。また、シャットダウン時のスラッシュコマンド削除（`ApplicationCommandDelete`）は行わず、登録済みコマンド定義を維持する。
- **Sticky Panel (`Minecraft Server`) ＆ Discordプレゼンス連動**:
  - チャンネルに最新1枚のパネルを自動維持。Bot起動時に通知チャンネルの直近30件から既存パネルを自動検出し、起動完了・停止完了・ワールド切替完了・エラー停止時および`/panel`実行時は旧パネルを削除して最下部に再掲、プレイヤー参加/退出・自動停止カウント開始・`🔄 更新` / `/status`押下時はインプレース編集でノイズを抑える。
  - パネル上の4ボタン（`▶ 起動` / `⏹ 停止` / `💾 バックアップ` / `🔄 更新`）はサーバー状態に連動して有効/無効が切り替わり、排他操作ロック（`TryBeginOperation`）で多重実行を物理的に防止。操作受付・`/status`確認等はEphemeral応答を活用する。
  - 通常通知から内部インフラ用語（GCE / TERMINATED / GCS / `.tar.gz` / GitOps）や起動本文中の生IPアドレスを排除し、緊急用の生IPは**稼働中のみ**パネルフッターに小さく表示（`minecraft.krmtn.org:19132 | IP: <ip>`）。
  - Discordカスタムステータス（プレゼンス）も稼働状態・ワールド名・参加人数と自動連動させる。
- **Cloud Logging無料枠永続化 ＆ `log/slog`統一（`/logs`廃止）**:
  - チャットボット上の`/logs`検索コマンドは廃止し、調査はエージェントや運用者がCloud Logging（`gcloud logging read` / Logs Explorer）または稼働中サーバーへ直接アクセスして行う責務分離を採用。
  - **Bot構造化ログ（`always_free`）**: `e2-micro`（1GB RAM）のメモリ保護のためOps Agentは導入せず、Go標準`log/slog`（英語メッセージ＋`component`等の構造化属性）のカスタム`teeSlogHandler`で`stdout`（`journald`）とCloud Logging API（`cloud.google.com/go/logging`, `logID="minecraft-controller"`, `jsonPayload` + `Severity`）へ非同期バッチ送信する（初期化/APIエラー時は`stdout`のみで動作継続するフェイルオープン設計）。
  - **Minecraftサーバーログ（`minecraft01`）**: COSメタデータ`google-logging-enabled = "true"`により組み込み`fluent-bit`がDockerの`json-file`ログを`cos_containers`へ自動転送する（既存の`docker logs`依存処理を維持するためドライバは`json-file`のまま維持）。`fluent-bit`の`in_systemd`既知不具合（[`fluent/fluent-bit#12778`](https://github.com/fluent/fluent-bit/issues/12778)）による毎秒の非WAL SQLite書込増幅を抑えるため、`minecraft-startup.sh`で`in_systemd`のカーソルDB 4件（`docker.log.db` / `system.log.db` / `audit.log.db` / `journal.db`）のみを`tmpfs`（`/run/google-fluentbit/`）へ退避し、通常停止時に`ExecStopPost`でアトミックに書き戻す（`containers.log.db`はWALモードのためディスク上のまま維持）。併せて`/var/log/journal`を`64M / 7d`へvacuumする。Cloud Logging無料枠（50 GiB/月・30日保持）内で運用し、課金防止のため`google-monitoring-enabled`は有効化しない。
  - **リソース定期計測ログ（無料枠）**: `google-monitoring-enabled`を有効化せずにホスト／コンテナの実負荷を追うため、`minecraft01`稼働中は常設SSHストリーム1本で1分ごとにメモリ（キャッシュ除外）・cgroup基準のコンテナCPU／メモリ／PIDs／OOM／再起動回数・`/mnt/stateful_partition`ディスク残量・ロードアベレージ・全体／プロセス別ディスク書込増分を`logID="minecraft-controller"`（`component="metrics"`）へ構造化出力する。ワールド容量（`du`）は起動時・5分ごと・停止直前に取得し、停止直前スナップショットもフェイルオープンで記録する。
- **Deferred Ack応答コマンド送信 (`/cmd <command>`)**:
  - Bedrockサーバーのstdoutは他プレイヤーのチャットログと混線しパースが不安定なため、実行結果のパースを行わず送信完了のAckをEmbedで応答する。Discordの3秒応答タイムアウトを防ぐため、先に`InteractionResponseDeferredChannelMessageWithSource`で応答を受け付けた上でSSH実行し、`FollowupMessageCreate`で結果を返す。
- **10分無人自動シャットダウン ＆ 起動時オンライン人数同期**:
  - ログストリーム監視により、プレイヤー退出で0人になった時点から10分で自動停止タイマー（`triggerEmptyServerTimerLocked`）を起動し、退出通知とパネル上の予定時刻表示（`HH:MM JST 自動停止予定`）へ統合して案内する。
  - Bot起動時およびストリーム接続確立時に`syncOnlinePlayersDirect`（`send-command "list"`）を実行して実オンライン人数を照合する。プレイヤーが存在する場合はタイマーを解除して再デプロイ時の誤停止を防ぎ、0人であった場合はその時点から10分自動停止タイマーを起動して無人稼働の放置を防ぐ。
- **ストリーミングバックアップ基盤 ＆ GCSバージョニング**:
  - 1時間ごとのサイレント定期実行＋手動`/backup`＋停止時実行＋ワールド切替時退避。
  - Minecraftの`/data/server.properties`（`level-name`）から現在稼働中のワールドIDを取得し、`google/cloud-sdk:alpine`コンテナ標準搭載の`gzip`（`tar -czf -`）による標準出力パイプラインで`gs://${project_id}-minecraft-backup/world-data-<world_id>.tar.gz`へワールド別に直接ストリーミング保存する。
  - GCSバケットのバージョニングを最新5世代（`num_newer_versions = 5, with_state = "ARCHIVED"`）に制限し、容量超過課金を防止。
- **GitOps Webhook Hot Reload ＆ フェイルクローズ型ルール検証**:
  - Cloudflare Proxy（`https://alwaysfree.krmtn.org/webhook`）経由でポート`80/webhook`（環境変数`WEBHOOK_PORT`で変更可）にてHTTP POSTを受信。`X-Hub-Signature-256`によるHMAC-SHA256署名検証（`http.MaxBytesReader` 1MB制限）。
  - GCE上の`/opt/minecraft-controller/config-repo`で`git pull origin main`を実行し、`worlds.yaml`をパース。
  - `active_world`（必須）が`worlds[].id`に存在しない、`defaults.settings`に未定義のキーがある等の不整合は、Discordへエラー通知を送信して反映を中断する。
  - `worlds.yaml`の`active_world`と`minecraft01`上の`/data/server.properties`（`level-name`）を照合し、異なる場合はBedrock Dedicated Serverの通常手順に従ってワールドを切り替える: コンテナ停止 ➔ 旧ワールドのGCS退避（失敗時は中断） ➔ `server.properties`の`level-name` / `level-seed`を書き換え ➔ コンテナ削除 ➔ `google_metadata_script_runner startup`で`minecraft-startup.sh`を再実行（必要ならGCSリストア）。
  - **実反映検証＋リトライ＋フェイルクローズ**: サーバー起動時（`/start`）およびワールド切り替え後は、`google-startup-scripts.service`の完了とBedrockサーバーの`"Server started."`ログ出力を待機した上で、単一SSHセッション内のバッチ送信（`sleep 0.3`間隔）によりアクティブワールドのルール（`difficulty`, `gamerule`）を反映し、直後の`docker logs`増分から全ルールの適用完了メッセージを照合検証する。送信エラー・不一致時は**最大3回**（3秒→6秒バックオフ）再試行する。
    - **起動時・ワールド切替時の3回失敗（および切替後の起動待機タイムアウト）**: 未設定ワールドへの入場を防ぐため**フェイルクローズ**（起動時はDNSを更新せずコンテナ＋GCEインスタンスを自動停止、ワールド切替時はコンテナを即時停止）し、Discordへ赤色エラーEmbedを通知する。
    - **同一ワールドHot Reload時の3回失敗**: プレイ中の強制切断を避けるため、ゲーム内`say`警告＋Discord赤色アラートEmbedのみ通知する。

---

## マネーフォワードME to BigQuery パイプライン (`apps/moneyforwardme-to-bigquery/`) の設計判断

- **GCEとCloud Runのハイブリッド構成（コスト ＆ メモリ最適化）**:
  - GCE上で直接ブラウザを動かさない理由: 常駐インスタンス`always_free`はメモリ1GB（`e2-micro`）であり、Headless Chromiumを起動するとDiscord Botを巻き込んでOOM（メモリ枯渇）クラッシュするため。
  - Cloud RunのAlways Free枠（月180,000 vCPU秒 / 360,000 GiB秒 / 200万リクエスト）を活用し、ブラウザ処理を外部委譲。
- **スライディングセッション自動延長ループ**:
  - マネーフォワードME（有料プラン）の本体セッション（`_moneybook_session`）は1年間の有効期限を持つ。
  - Cloud Run上の`sync.py`は、CSV取得完了ごとに最新のブラウザストレージ状態（`context.storage_state()`）を取得し、Secret Manager（`mf-session-cookie`）に新しいバージョンとして自動保存したうえで古いバージョンを破棄（`DESTROYED`）する。これによりアクセスごとに有効期限を延長しつつ、アクティブバージョン数をAlways Free無料枠（月6バージョン）以内に維持する。
- **行ハッシュ (`row_hash`) ＋ `MERGE` による重複除外アペンド**:
  - クレジットカードの確定遅延や過去明細修正を追従するため、日次定期実行では当月・先月・前々月の計3ヶ月分をエクスポート。
  - 各明細の全カラム値を結合したSHA256ハッシュ（`row_hash`）を生成し、BigQueryの`MERGE`文（`WHEN NOT MATCHED THEN INSERT`）により未変更行をスキップしてデータ重複を防止。
- **GCE `systemd timer` による定期実行とメモリ保護**:
  - 毎朝07:00 JST（`OnCalendar=*-*-* 07:00:00 Asia/Tokyo`、マネーフォワードMEの夜間メンテナンス01:00〜06:00 JSTを回避）に`systemd timer`で自律起動。
  - `MemoryMax=256M`のcgroupsメモリ上限を設定し、同居するDiscord Botをメモリ圧迫から保護。
  - 実行成否や次回予定時刻は`systemctl list-timers`、詳細ログは`journalctl -u moneyforward-sync.service`で管理。
- **手元PC用 初回ログインスクリプト (`manual_refresh_session.py`)**:
  - PEP 723（インラインスクリプトメタデータ）準拠。手元PCでブラウザを立ち上げて2段階認証（MFA）を人間が突破し、取得されたCookieをSecret Managerへ同期。

---

## インフラ・テスト・CI/CDの設計判断

- **Terraformファイル分割（影響範囲の局所化）**:
  - リプレイス禁止のMinecraftインフラ（`main.tf`）と、マネーフォワード連携（`moneyforwardme-to-bigquery.tf`）を分離。
  - `always_free`の`startup-script`定義もlocals経由で`moneyforwardme-to-bigquery.tf`に集約し、`main.tf`への変更を最小限に抑制。
- **ファイアウォール設定 (`firewall.tf`)**:
  ポート`80/tcp`・`8080/tcp`（Cloudflare経由のGitHub Webhook受信用）、ポート`22/tcp`（GCP IAP `35.235.240.0/20`からのSSH用）、ポート`19132/tcp`（Minecraft Bedrock NetherNetシグナリング用）、ポート`19132/udp`・`19140-19155/udp`（Minecraft Bedrockゲーム通信用）、およびVPC内部通信（`10.128.0.0/9`）のINGRESS通信を許可。
- **起動時自動ディザスタリカバリ ＆ NetherNet構成 (`minecraft-startup.sh`)**:
  コンテナ起動時に永続ボリューム内の`/data/server.properties`から`level-name`と`level-seed`を読み取り（未作成時は`kiseki`）、`/data/worlds/<level-name>`が存在しない場合はGCSバケットから該当ワールドの最新バックアップアーカイブ（`world-data-<level-name>.tar.gz`、フォールバックとして`.tar.xz`）を自動ダウンロード・解凍して復旧。`itzg/minecraft-bedrock-server:latest`の最新イメージを`docker pull`（および不要なdanglingイメージを整理）した上で、GCEメタデータサーバーからインスタンスの外部IPv4アドレスを取得し、`TRANSPORT=nethernet`および`SERVER_UDP_PORTS="<external_ip>:19140-19155:19140-19155"`を指定してコンテナを起動。
- **コンテナログ容量制限 ＆ Cloud Logging転送**: Dockerドライバは`json-file`（`max-size=30m, max-file=3`）を維持してディスク枯渇を防ぎつつ、`minecraft01`のCOSメタデータ`google-logging-enabled = "true"`で`cos_containers`へ無料枠内で転送（`google-monitoring-enabled`は未設定）。起動時に`minecraft-startup.sh`で`fluent-bit`の`in_systemd`カーソルDB 4件を`tmpfs`（`/run/google-fluentbit/`）へ退避（`ExecStopPost`で停止時書き戻し、失敗時は自動ロールバック）し、ローカルの`/var/log/journal`を`64M / 7d`へ整理する。
- **Podman / Docker / Native テストランナー (`test-terraform.sh`)**:
  - 公式コンテナイメージ（`docker.io/hashicorp/terraform:1.11.4`）を`podman` → `docker` → ネイティブ`terraform` CLIの順で自動選択し、同一のテストを実行可能。
  - リポジトリルートを`/workspace`へマウントし（`fmt -check`時は`:ro`）、`-backend=false`および各`*.tftest.hcl`先頭の`mock_provider "google" {}`により、GCP認証情報なしで`../apps/`配下のファイルハッシュ参照（`filesha1`）および`override_during = plan`を検証。
- **ネイティブ仕様アサーション (`*.tftest.hcl`)**:
  - `main_test.tftest.hcl`: バックアップバケット、ファイアウォール、デプロイ一時バケット、`minecraft01`のSSHメタデータ・サービスアカウントスコープ・NetherNetネットワーク設定・Cloud Logging有効化＆Monitoring無効化・C4D/Hyperdisk/`GVNIC`/`TICK_DISTANCE=10`設定の検証（全7件）。
  - `moneyforwardme-to-bigquery_test.tftest.hcl`: BigQueryデータセット・テーブル・重複排除ビュー、Secret Manager、Cloud Runサービス、IAM最小権限、GCE `systemd timer`設定の検証（全5件）。
- **CI 品質ゲート (`.github/workflows/ci.yml` ＆ デプロイ前検証)**:
  - `pull_request` / `workflow_dispatch` で Go（`go vet`・`go test -race`・Linux amd64 ビルド）、Python & Shell（`make test-moneyforwardme-to-bigquery`）、Terraform（`1.11.4`: `fmt -check`・`validate`・`test`）の全3スイートを実行。
  - `main` への `push` 時は重複実行を避けるためパス単位で発火させる（`deploy-minecraft.yml` は `apps/minecraft-controller/**`、`deploy-infra.yml` は `infrastructure/**` と `apps/moneyforwardme-to-bigquery/**`、`ci.yml` は `apps/moneyforwardme-to-bigquery/**` と `.github/workflows/ci.yml`）。デプロイワークフロー側でも適用前に検証を実行する。

---

## ローカル開発 ＆ テスト手順 (`Makefile`)

テストターゲットはモジュールごとに分離・独立しています：

```bash
# 全モジュールのテストを一括実行
make test

# モジュール別: Minecraft Controller (Go Bot: 25件)
make test-minecraft-controller

# モジュール別: マネーフォワードME to BigQuery (Python & Shell)
make test-moneyforwardme-to-bigquery
make test-moneyforwardme-to-bigquery-python  # pytest (35件)
make test-moneyforwardme-to-bigquery-shell   # bash (13件)

# モジュール別: インフラ (Terraform 品質ゲート)
make test-infra                             # 全インフラテスト (12件)
make test-infra-minecraft                   # Minecraft & コアインフラテスト (7件)
make test-infra-moneyforwardme-to-bigquery  # マネーフォワードMEインフラテスト (5件)
```

---

## マネーフォワードMEパイプラインの運用手順

### 初回セッションCookie登録（人間作業）
手元PC（ブラウザ操作可能な環境）で以下を実行し、マネーフォワードMEにログインします：
```bash
cd apps/moneyforwardme-to-bigquery
uv run manual_refresh_session.py
```
ブラウザが起動したらログイン（2段階認証含む）を完了させます。家計簿ホーム画面が表示されると自動検知され、最新のCookie JSONがGoogle Cloud Secret Manager（`mf-session-cookie`）に保存されます。

### GCE上での手動バックフィル（過去月一括取得）
過去の任意期間を遡ってBigQueryに蓄積したい場合は、GCE `always_free`上で引数を指定してトリガースクリプトを実行します：
```bash
# 単月のみバックフィル (例: 2024年5月)
/usr/local/bin/trigger-moneyforwardme-to-bigquery.sh 2024-05

# 期間指定バックフィル (例: 2024年1月 〜 2024年12月)
/usr/local/bin/trigger-moneyforwardme-to-bigquery.sh 2024-01 2024-12
```
既存の明細と重複する行は`row_hash`により自動スキップされ、未取得の明細のみがクリーンにアペンドされます。
