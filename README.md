# network-camsim

開発環境向けのネットワークカメラシミュレータです。仮想カメラを任意の台数だけ立ち上げ、RTSP (RTP/RTCP) と ONVIF で応答します。

> ステータス: 設計段階です。設計の詳細は [docs/design.md](docs/design.md) を参照してください。

## 特徴 (予定を含む)

- 1 台ごとに独立した IP を持つ仮想カメラ (docker compose のブリッジネットワーク内, ip モード)
- RTSP で H.264 を配信 (TCP interleaved / UDP)
- ONVIF Profile S 相当の最小 API (デバイス情報、プロファイル、ストリーム URI、スナップショット)
- カメラごとの Digest 認証 (グローバル設定 + オーバーライド)
- CLI でカメラを追加・削除し、状態を確認 (`camsim add --count 10` など)
- 障害シミュレーション (オフライン、フリーズ、パケットロス、エラー応答など。`camsim fault` と設定ファイルのシナリオ)

## 使い方 (path モード, ローカル実行)

```sh
media/gen.sh                                          # サンプル映像を生成 (ffmpeg + libx264 が必要)
go run ./cmd/camsim serve -c deploy/camsim.example.yaml
ffplay -rtsp_transport tcp rtsp://admin:admin@127.0.0.1:8554/entrance/stream1
```

- `media/gen.sh [OUTPUT_DIR]` は `sample_1080p15.h264` と `.jpg` を書き出します (既定は `media/`)。`SIZE`、`FPS`、`DURATION` の環境変数で変更できます (例: `SIZE=1280x720 media/gen.sh`)
- カメラは `rtsp://<host>:8554/<name>/stream1` で配信されます。TCP interleaved と UDP ユニキャストに対応し、認証は Digest です
- ONVIF (Device / Media) は `http://<host>:8080/onvif/<name>/device_service`、スナップショットは `http://<host>:8080/<name>/snapshot.jpg` です。認証情報は RTSP と共通です (ONVIF は WS-Security UsernameToken か HTTP Digest、スナップショットは HTTP Digest)
- ONVIF の応答に含める URL のホストは、リクエストの `Host` ヘッダから作ります。`network.path.advertise_host` を設定するとそちらを使います
- Docker などでポートを公開するときは、RTSP (8554) をホスト側でも同じ番号で公開してください。`GetStreamUri` が返す URL のポートは、常に設定の `rtsp_port` です (HTTP 側の URL は、クライアントが接続したポートを使います。`advertise_host` を設定した場合は、どちらも設定値のポートになります)。詳しくは [docs/design.md](docs/design.md) の 4.3 を参照してください
- `Ctrl-C` (SIGINT) / SIGTERM で停止します

## 使い方 (ip モード, docker compose)

運用上の標準です。カメラ 1 台ごとに IP を持ち、実機と同じく `rtsp://<ip>/stream1` で見えます。Linux 上の Docker か、macOS の [OrbStack](https://orbstack.dev/) が必要です (Docker Desktop ではホストからカメラの IP に届きません。path モードを使ってください)。

```sh
docker compose -f deploy/compose.yaml up -d --build   # イメージのビルド時にサンプル映像も生成されます
docker compose -f deploy/compose.yaml logs camsim     # 割り当てられた IP と URL を確認
ffplay rtsp://admin:admin@172.30.1.1/stream1          # ホスト (Linux / OrbStack) から直接
docker compose -f deploy/compose.yaml down
```

- 設定は [deploy/camsim.yaml](deploy/camsim.yaml) です (compose が `/etc/camsim/camsim.yaml` にマウントします)。編集したら `docker compose -f deploy/compose.yaml restart camsim` で反映します
- 設定ファイルは other から読める権限 (`0644` など) にしてください。compose は `cap_drop: [ALL]` で動かすため、コンテナ内の root でも、別の uid が所有する `0600` のファイルは読めず `permission denied` で起動に失敗します (パスワードを他のユーザーから隠したい場合は、ホスト側で親ディレクトリを 0700 などにしてください。この回避策は、compose.yaml のように設定ファイルを**ファイル単位で** bind mount している場合に限って成り立ちます。bind mount はコンテナ側からホストのディレクトリを辿らないためです。ディレクトリごとマウントすると、0700 のディレクトリはコンテナ内から読めません)
- compose ネットワーク `camsim` は `172.30.0.0/16` で、camsim 本体は `172.30.0.10` です。カメラの IP は `network.ip.pool` (`172.30.1.0/24`) から、設定に書いた順に若い番号を割り当てます (`ip:` で固定も可)。camsim がコンテナの `eth0` に IP エイリアスとして追加するため、`cap_add: [NET_ADMIN]` が必要です
- 各カメラは `<ip>:554` で RTSP、`<ip>:8000/8001` で UDP の RTP/RTCP を使います
- ONVIF (Device / Media) は `http://<ip>/onvif/device_service` と `http://<ip>/onvif/media_service`、スナップショットは `http://<ip>/snapshot.jpg` です (`onvif.port`、既定 80)。認証は path モードと同じです。ONVIF の応答に含める URL は、`Host` ヘッダに関係なくカメラの IP で作ります (`GetStreamUri` は `rtsp://<ip>/stream1`)

  ```sh
  curl --digest -u admin:admin -H 'Content-Type: application/soap+xml' \
    -d '<s:Envelope xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Body><GetStreamUri xmlns="http://www.onvif.org/ver10/media/wsdl"><ProfileToken>main</ProfileToken></GetStreamUri></s:Body></s:Envelope>' \
    http://172.30.1.1/onvif/media_service
  curl --digest -u admin:admin -o snap.jpg http://172.30.1.1/snapshot.jpg
  ```
- 起動時に、前回の実行で残ったプール内のエイリアスを掃除します。停止時 (SIGTERM) にはエイリアスを外します
- 別の compose プロジェクトのアプリからは、`camsim` ネットワークに参加させて使います

  ```yaml
  services:
    your-app:
      networks: [camsim]
  networks:
    camsim:
      external: true
  ```

- `deploy/e2e.sh` は compose で起動し、別コンテナから `ffprobe` で複数のカメラを、`curl` で ONVIF とスナップショットを確認する E2E テストです (CI でも実行します)

ip モードは Linux でのみ動きます。macOS で `camsim serve` を直接実行する場合は path モードを使ってください。

## CLI (Control API)

`camsim serve` は Control API (REST) を起動し、`camsim` の CLI はそれを使ってカメラの状態を確認したり、カメラを追加・削除したり、障害を注入したりします。実行時に追加・削除したカメラはメモリ上にだけ保持し、デーモンを再起動すると設定ファイルの状態に戻ります。

```sh
camsim status                                   # 全体の状態とカメラ一覧 (ONVIF のポートも表示。-o json も可)
camsim status gate-01                           # 1 台の詳細 (実際に効いている設定、URL)
camsim add gate --count 10                      # gate-NN を 10 台。既存の gate-01..10 があれば gate-11..20
camsim add lobby --no-auth --source default     # 1 台。--user/--password、--ip、--manufacturer/--model も指定可
camsim add -f cameras.yaml                      # 設定ファイルの cameras: と同じ形式で書いたファイルから (- で標準入力)
camsim remove 'gate-*' entrance                 # 名前かグロブで削除。--all で全台
camsim config export > camsim.yaml              # 現在の状態 (実行時に追加したカメラを含む) を設定ファイルとして書き出す
```

- 接続先の API は `--api` > 環境変数 `CAMSIM_API` > `http://127.0.0.1:9000` の順で決まります
- API の listen アドレスは設定の `api.listen` です。既定値は `127.0.0.1:9000` (ローカルからのみ) です。**API には認証がなく、カメラのパスワードも返します**。信頼できないネットワークには公開しないでください
- 終了コード: 0 = 成功、1 = エラー、2 = 引数の誤り、3 = API に接続できない

docker compose (ip モード) では、[deploy/camsim.yaml](deploy/camsim.yaml) で `api.listen: 0.0.0.0:9000` を指定しているので、コンテナ内からもホストからも使えます。

```sh
docker compose -f deploy/compose.yaml exec camsim camsim status
docker compose -f deploy/compose.yaml exec camsim camsim add gate --count 10
docker compose -f deploy/compose.yaml exec camsim camsim remove 'gate-*'
camsim --api http://172.30.0.10:9000 status    # ホスト (Linux / OrbStack) から
```

## 障害シミュレーション

`camsim fault` で、動いているカメラに障害を注入します。対象は名前かグロブで指定し、`--for` を付けるとその時間だけ続きます。

```sh
camsim fault entrance --offline --for 30s                        # 30 秒間オフライン (接続しても応答せずに切断)
camsim fault entrance --offline=blackhole                        # 接続は受けるが応答しない
camsim fault 'gate-*' --loss 0.05 --delay 200ms --jitter 50ms    # 5% のパケットロスと遅延
camsim fault entrance --freeze                                   # セッションを保ったまま映像だけ止める
camsim fault entrance --disconnect                               # 既存のセッションを一度だけ切断
camsim fault entrance --rtsp-error DESCRIBE=503 --auth-fail      # エラー応答、認証失敗
camsim fault entrance --clock-skew -10m                          # ONVIF の時刻をずらす
camsim fault 'gate-*' --clear                                    # 注入した障害を解除
camsim status                                                    # FAULT 列に現在の障害と残り時間
```

設定ファイルにシナリオを書くと、カメラの起動 (または追加) と同時に開始します。`defaults.faults` に書くと全カメラに適用され、カメラごとに `faults:` で置き換えられます。

```yaml
cameras:
  - name: entrance
    faults:
      loop: true                  # 最後まで実行したら繰り返す (各 step に for が必要)
      steps:
        - after: 60s              # 起動からの経過時間
          offline: {mode: refuse}
          for: 30s
        - after: 120s
          onvif_error: {actions: [GetProfiles], reason: "sensor broken"}
          loss: {rate: 0.05, burst: 3}
          for: 60s
```

- `--clear` で解除されるのは実行時に注入した障害だけで、シナリオは動き続けます
- API では `PUT /api/v1/cameras/{name}/fault` に step と同じ形式 (`after` を除く) を送ります。`ts_jump`、`onvif_error`、`onvif_delay`、`loss` の `burst` には CLI のフラグがないため、API かシナリオで指定してください

  ```sh
  curl -X PUT -H 'Content-Type: application/json' -d '{"onvif_delay": {"delay": "3s"}, "for": "1m"}' \
    http://127.0.0.1:9000/api/v1/cameras/entrance/fault
  ```

種類とパラメータの一覧は [docs/design.md](docs/design.md) の 8 章を参照してください。

## License

Apache License 2.0
