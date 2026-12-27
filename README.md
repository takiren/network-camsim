# network-camsim

開発環境向けのネットワークカメラシミュレータです。仮想カメラを任意の台数だけ立ち上げ、RTSP (RTP/RTCP) と ONVIF で応答します。

> ステータス: `path`、`ip`、`port` の 3 つのネットワークモードが使えます。設計の詳細は [docs/design.md](docs/design.md) を参照してください。

## 特徴

- 1 台ごとに独立した IP を持つ仮想カメラ (docker compose のブリッジネットワーク内, ip モード)
- RTSP で H.264 を配信 (TCP interleaved / UDP)
- ONVIF Profile S 相当の最小 API (デバイス情報、プロファイル、ストリーム URI、スナップショット)
- カメラごとの Digest 認証 (グローバル設定 + オーバーライド)
- CLI でカメラを追加・削除し、状態を確認 (`camsim add --count 10` など)
- 障害シミュレーション (オフライン、フリーズ、パケットロス、エラー応答など。`camsim fault` と設定ファイルのシナリオ)

## ネットワークモード

カメラの見せ方を、設定ファイルの `network.mode` で選びます (省略時は `path`)。

| モード | カメラの分け方 | 用途 | 使い方 |
|---|---|---|---|
| `path` | IP とポートを共有し、URL のパスで分ける | ローカル実行、Docker Desktop | [path モード](#使い方-path-モード-ローカル実行) |
| `ip` | カメラごとに IP を分ける | 運用上の標準 (Linux の Docker、OrbStack) | [ip モード](#使い方-ip-モード-docker-compose) |
| `port` | RTSP はパスで、ONVIF はカメラごとのポートで分ける | パスでカメラを分ける ONVIF URL を扱えないクライアント (ローカル実行、Docker Desktop) | [port モード](#使い方-port-モード) |

## 使い方 (path モード, ローカル実行)

```sh
media/gen.sh                                          # 配信用の映像を生成 (ffmpeg + libx264 が必要)
go run ./cmd/camsim serve -c deploy/camsim.example.yaml
ffplay -rtsp_transport tcp rtsp://admin:admin@127.0.0.1:8554/entrance/stream1
```

- `media/gen.sh [OUTPUT_DIR]` は、テストパターンの `sample_1080p15` と、経過時刻入りの `clock_1080p15` (それぞれ `.h264` と `.jpg`) を書き出します (既定は `media/`)。詳しくは「[配信する映像](#配信する映像)」を参照してください
- **camsim を更新したときは `media/gen.sh` を実行し直してください**。設定例が参照する映像 (`clock_1080p15.h264` など) が無いと、起動に失敗します
- カメラは `rtsp://<host>:8554/<name>/stream1` で配信されます。TCP interleaved と UDP ユニキャストに対応し、認証は Digest です
- ONVIF (Device / Media) は `http://<host>:8080/onvif/<name>/device_service`、スナップショットは `http://<host>:8080/<name>/snapshot.jpg` です。認証情報は RTSP と共通です (ONVIF は WS-Security UsernameToken か HTTP Digest、スナップショットは HTTP Digest)
- ONVIF の応答に含める URL のホストは、リクエストの `Host` ヘッダから作ります。`network.path.advertise_host` を設定するとそちらを使います
- Docker などでポートを公開するときは、RTSP (8554) をホスト側でも同じ番号で公開してください。`GetStreamUri` が返す URL のポートは、常に設定の `rtsp_port` です (HTTP 側の URL は、クライアントが接続したポートを使います。`advertise_host` を設定した場合は、どちらも設定値のポートになります)。詳しくは [docs/design.md](docs/design.md) の 4.3 を参照してください
- `Ctrl-C` (SIGINT) / SIGTERM で停止します

## 使い方 (ip モード, docker compose)

運用上の標準です。カメラ 1 台ごとに IP を持ち、実機と同じく `rtsp://<ip>/stream1` で見えます。Linux 上の Docker か、macOS の [OrbStack](https://orbstack.dev/) が必要です (Docker Desktop ではホストからカメラの IP に届きません。port モードか path モードを使ってください)。

```sh
docker compose -f deploy/compose.yaml up -d --build   # イメージのビルド時に映像も生成されます (更新後も --build を付ける)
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

ip モードは Linux でのみ動きます。macOS で `camsim serve` を直接実行する場合は path モードか port モードを使ってください。

## 使い方 (port モード)

カメラごとに ONVIF のポートを割り当てます。ONVIF の URL にカメラ名が入らないので、`http://<host>:<port>/onvif/device_service` の形しか受け付けないクライアントでも、ホストとポートだけでカメラを区別できます。root 権限は不要で、macOS や Docker Desktop でも動きます。

| | URL |
|---|---|
| ONVIF (Device / Media) | `http://<host>:<カメラのポート>/onvif/device_service`、`/onvif/media_service` |
| スナップショット | `http://<host>:<カメラのポート>/snapshot.jpg` |
| RTSP | `rtsp://<host>:8554/<name>/stream1` (path モードと同じく、全カメラで 1 ポートを共有) |

RTSP の URL は ONVIF の `GetStreamUri` が返すので、クライアントに登録するのは ONVIF の URL だけで済みます。認証は path モードと同じです。

### 設定

path モードの設定 ([deploy/camsim.example.yaml](deploy/camsim.example.yaml) など) の `network` を書き換えます。

```yaml
network:
  mode: port
  port:
    onvif_ports: 18001-18999   # カメラに割り当てる範囲 (既定値。省略可)

cameras:
  - name: gate
    count: 100                 # 書いた順に、空いている若い番号から自動で割り当て (18001..18100)
  - name: lobby
    count: 10
    onvif_port: 18501          # 固定。count と併用すると連番 (18501..18510)
```

```sh
go run ./cmd/camsim serve -c camsim.yaml
camsim status                                       # ONVIF 列に各カメラの URL
camsim add gate --count 10                          # 空いているポートを自動で割り当て
camsim add door --count 10 --onvif-port 18601       # 18601..18610 に固定。追加したカメラの RTSP と ONVIF の URL を表示
curl --digest -u admin:admin -o snap.jpg http://127.0.0.1:18001/snapshot.jpg
```

- 割り当ては設定だけで決まり、同じ設定なら常に同じ番号になります。固定ポートを先に確保するので、自動の割り当てと重なりません。ただし、設定のカメラを増減したり並べ替えたりすると、自動で割り当てた番号はずれます。番号を変えたくないカメラには `onvif_port` を指定してください
- カメラを削除するとポートは空き、次に追加するカメラに使われます。`camsim config export` が書き出すのは固定ポートだけです。自動で割り当てた番号は書き出さず、次の起動時に改めて割り当てます
- 固定ポートの重複や範囲外、範囲の不足、`network.path.rtsp_port` や `api.listen` が範囲に入っている場合は、起動時にエラーになります
- ほかのプログラムが使っているポートに当たると、番号をずらさずに、カメラ名とポートを示してエラーになります。そのプログラムを止めるか、`onvif_port` か `onvif_ports` を変えてください
- `listen_host`、`advertise_host`、`rtsp_port` は `network.path` のものを使います。`network.path.onvif_port` は使いません

### Docker Desktop

ポートを公開する compose と設定の例があります。

```sh
docker compose -f deploy/compose.port.yaml up -d --build
docker compose -f deploy/compose.port.yaml exec camsim camsim status
ffplay rtsp://admin:admin@127.0.0.1:8554/entrance/stream1
docker compose -f deploy/compose.port.yaml down
```

- 設定は [deploy/camsim.port.yaml](deploy/camsim.port.yaml) です。公開するのは ONVIF の 18001-18100 (カメラ 100 台分)、RTSP の 8554、Control API の 9000 です。範囲を変えるときは、`onvif_ports` と [deploy/compose.port.yaml](deploy/compose.port.yaml) の `ports` を同じ範囲にしてください
- RTSP のポートは、ホスト側でも同じ番号で公開してください (`GetStreamUri` が設定の `rtsp_port` を返すため)
- 映像は TCP だけで配信します (`rtsp.transports: [tcp]`)。UDP の RTP は、コンテナからホストのクライアントに届かないためです。UDP を先に試すクライアントも、多くは自動で TCP に切り替わります
- 既定では、ホスト自身からしか接続できません。ほかのマシンからカメラに接続するときは `CAMSIM_BIND=0.0.0.0 docker compose -f deploy/compose.port.yaml up -d` とします。Control API は認証がなくパスワードも返すので、この場合もホスト自身にだけ公開します

## 配信する映像

`media/gen.sh` は 2 種類のループ映像を作ります。設定例では、それぞれソース `default` と `clock` として登録してあります。

| ソース | ファイル | 内容 |
|---|---|---|
| `default` | `sample_1080p15` | 動きのあるテストパターン |
| `clock` | `clock_1080p15` | 静止した基準画像に、経過時刻 (`SS.mmm`) とフレーム番号 (`F nnn`) を焼き込んだもの。00.000 から始まり、10 秒でループします |

`clock` は次のような確認に使えます。

- **遅延**: `clock` のカメラを直接開いた `ffplay` と、確認したいアプリの画面を並べて撮影し、時刻の差を見ます (`ffplay` 自体のバッファの分は誤差になります)
- **フレーム落ち**: フレーム番号が飛ぶ
- **フリーズ**: 時刻が止まる (`camsim fault NAME --freeze` の確認にも)
- **ループの継ぎ目**: 09.933 の次が 00.000 になる

カメラごとに `source: clock` を指定するか、実行中に追加します。設定例では `back-door` が `clock` を使っています。

```yaml
cameras:
  - name: lobby
    source: clock
```

```sh
camsim add lobby --source clock
camsim add clock --count 10 --source clock
```

基準画像は `BASE_IMAGE` で差し替えられます (PNG や JPEG など、ffmpeg で読める画像)。縦横比を保って出力サイズに合わせ、余白は黒で埋めます。時刻は画面の下部中央に重なります。省略するとカラーバーになります。

```sh
BASE_IMAGE="$HOME/Pictures/entrance.jpg" media/gen.sh
SIZE=1280x720 FPS=30 DURATION=30 media/gen.sh    # sample_720p30.* と clock_720p30.*
```

- `SIZE` (縦横とも偶数、128x72 以上)、`FPS` (1〜1000 の整数)、`DURATION` (99 秒以下) は両方の映像に効きます。`SIZE` か `FPS` を変えるとファイル名も変わるので、設定の `sources.*.file` と `fps` も合わせてください
- 時刻は映像の生成時に焼き込んだ**経過時刻**で、現在時刻ではありません。同じソースを使うカメラには、すべて同じ時刻が映ります
- 映像は起動時に読み込みます。作り直したら `camsim serve` を再起動してください
- docker compose では、イメージに同梱した映像 (基準画像は既定のもの) を使います。自分で作った映像を使うときは、`media/gen.sh` の出力先を `camsim` サービスの `volumes` にマウントし、`sources.clock.file` をそのパスに変えてください

## 画像ディレクトリソース (MJPEG / 動的スナップショット)

ダミー動画の代わりに、指定したディレクトリ内の JPEG 画像 (`.jpg` / `.jpeg`) を一定間隔で切り替えながら配信できます。ONVIF のスナップショット (`GetSnapshotUri`) にはその時点で表示中の元 JPEG がそのまま返り、RTSP ストリームは同じ画像を MJPEG over RTP (RFC 2435) で配信します (実行時の `ffmpeg` は不要です)。

```yaml
sources:
  photos:
    dir: ./photos          # JPEG 画像が入ったディレクトリ (相対パスは設定ファイル基準)
    interval: 5s           # 画像の切り替え間隔 (既定: 5s)
    order: random          # random (既定、ランダムスライドショー) | sequential (ファイル名自然順)
    fps: 1                 # RTSP (MJPEG) の配信フレームレート (既定: 1)

cameras:
  - name: shop
    count: 3
    source: photos
```

- `order: random` のときは、同じ `dir` ソースを使う複数カメラそれぞれが独立したシャッフル順で切り替わるため、カメラごとに異なる画像が表示されます (1 周するまで同じ画像は重複しません)
- `order: sequential` のときは、同じソースを使うカメラがファイル名の自然順 (`img1.jpg`, `img2.jpg`, ..., `img10.jpg`) で同期して切り替わります
- 画像は切り替え時に 1 枚ずつ読み込むため、数百枚の画像があっても起動が速くメモリ消費を抑えられます
- PNG などの非 JPEG ファイルや隠しファイルは無視されます。RTSP (MJPEG) の配信時のみ、RFC 2435 の制約 (Baseline YUV420、幅・高さが 8 の倍数かつ最大 2040×2040) に収まるよう自動で正規化します (ONVIF スナップショットは元画像をそのまま返します)

## CLI (Control API)

`camsim serve` は Control API (REST) を起動し、`camsim` の CLI はそれを使ってカメラの状態を確認したり、カメラを追加・削除したり、障害を注入したりします。実行時に追加・削除したカメラはメモリ上にだけ保持し、デーモンを再起動すると設定ファイルの状態に戻ります。

```sh
camsim status                                   # 全体の状態とカメラ一覧 (ONVIF のポートも表示。-o json も可)
camsim status gate-01                           # 1 台の詳細 (実際に効いている設定、URL)
camsim add gate --count 10                      # gate-NN を 10 台。既存の gate-01..10 があれば gate-11..20
camsim add lobby --no-auth --source default     # 1 台。--user/--password、--ip、--onvif-port、--manufacturer/--model も指定可
camsim add -f cameras.yaml                      # 設定ファイルの cameras: と同じ形式で書いたファイルから (- で標準入力)
camsim remove 'gate-*' entrance                 # 名前かグロブで削除。--all で全台
camsim config export > camsim.yaml              # 現在の状態 (実行時に追加したカメラを含む) を設定ファイルとして書き出す
```

- `add` は、追加したカメラの名前、RTSP の URL、ONVIF の URL を表示します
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
