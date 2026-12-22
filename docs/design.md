# network-camsim 設計メモ

ステータス: Draft (2026-11-29)

## 1. 目的とスコープ

ネットワークカメラの実機を多数並べられない開発環境向けに、**仮想カメラを任意の台数だけ立ち上げられるシミュレータ** を作る。

### やること (Goals)

- RTSP でストリームを提供し、RTP/RTCP で H.264 映像を配信する
- ONVIF (Profile S 相当の最小サブセット) で、デバイス情報の取得とストリーム URI の取得に応答する
- 1 台ごとに独立したアドレス (IP) を持たせ、実機と同じ見え方にする
- CLI からカメラの追加・削除・状態確認を行う (`status` / `add` / `remove`)。複数台まとめての追加にも対応する
- 設定ファイルで、起動時に立ち上げるカメラを定義する
- グローバル設定 + カメラ単位のオーバーライド (認証・映像ソース・デバイス情報・障害設定)
- 障害シミュレーション (オフライン、フリーズ、パケットロス、エラー応答など)
- Docker / docker compose で配布する

### やらないこと (Non-goals, 少なくとも初期は)

- H.264 以外のコーデック (H.265, MJPEG) と音声
- リアルタイムエンコード、トランスコード、実行時の映像への文字焼き込み (生成時に焼き込んだ映像の配信は 5.1 を参照)
- ONVIF の PTZ・録画 (Profile G)・Analytics、および ONVIF 認証 (Conformance) への準拠
- RTSP マルチキャスト

## 2. 用語

| 用語 | 意味 |
|---|---|
| カメラ | シミュレータ上の仮想カメラ 1 台。名前 (一意) を持つ |
| エンドポイント | カメラに到達するための (IP, ポート, パス) の組 |
| ソース | 配信する H.264 エレメンタリストリーム。複数のカメラで共有する |
| デーモン | `camsim serve` で起動する常駐プロセス |
| フォールト | カメラ単位で注入する障害 |

## 3. 全体アーキテクチャ

```
                ┌──────────────────────── camsim serve (1プロセス) ────────────────────────┐
  camsim CLI ──▶│ Control API (REST)                                                         │
  (status/add/  │      │                                                                     │
   remove/fault)│      ▼                                                                     │
                │ Camera Manager ──── NetIf Manager (IP エイリアスの追加と削除, netlink)    │
                │      │                                                                     │
                │      ├─ Camera "entrance" ── RTSP Server ─┐                                 │
                │      │                       ONVIF Server ├─ Fault Injector               │
                │      │                       Snapshot     ┘                                 │
                │      ├─ Camera "gate-01"  ── ...                                           │
                │      └─ ...                                                                │
                │                                                                            │
                │ Media Source (共有) : H.264 AU をメモリ上でループ ─▶ 各カメラへファンアウト │
                └────────────────────────────────────────────────────────────────────────────┘
```

- **1 プロセス・1 コンテナで全カメラを扱う**。カメラ 1 台は goroutine の集まりに過ぎないので、コンテナを台数分立てる必要はない
- CLI は常駐デーモンの REST API を叩くクライアントとする。`camsim` という 1 つのバイナリで `serve` とクライアント系のサブコマンドを兼ねる
- 実装言語は Go。RTSP には `github.com/bluenviron/gortsplib` を使い、ONVIF は自前で実装する

## 4. ネットワークとエンドポイント

### 4.1 モード

| モード | エンドポイント | 用途 | 優先度 |
|---|---|---|---|
| `ip` | カメラごとに IP を持つ。RTSP は `<ip>:554`、ONVIF は `<ip>:80` | 標準。実機と同じ見え方になる | M3 |
| `path` | 1 つの IP とポートを共有し、パスで分ける | ホストで直接動かす開発時や、Docker Desktop 環境 | M1 |
| `port` | RTSP はパスで分け、ONVIF はカメラごとにポートを分ける | パス決め打ちの ONVIF クライアントを Docker Desktop で使う場合 | M5 の後 |

`path` モードは root 権限も NET_ADMIN も不要で、macOS 上で `go run` してもそのまま動く。このため実装は path → ip の順に進めるが、**運用上の標準は `ip` モード** とする。

### 4.2 `ip` モードの仕組み

docker compose のブリッジネットワークの中で、camsim コンテナが自分の eth0 に IP エイリアスを追加し、カメラごとにその IP で listen する。

```yaml
networks:
  camnet:
    name: camsim
    ipam:
      config:
        - subnet: 172.30.0.0/16
          ip_range: 172.30.0.0/24   # Docker が自動で割り当てる範囲。カメラ用のプールと重ならないようにする
          gateway: 172.30.0.1
```

- camsim 本体のアドレスは `172.30.0.10` に固定する (API もここで提供する)
- カメラ用の IP プールは `172.30.1.0/24` (設定で変更可)。Docker の `ip_range` の外側なので、他のコンテナに割り当てられる IP とは衝突しない
- カメラを追加したら netlink で `ip addr add <ip>/<prefix> dev eth0` を実行し、削除したら `ip addr del` で外す。起動時には、プール内に残っている古いエイリアスを掃除する
- コンテナには `cap_add: [NET_ADMIN]` が必要
- RTSP の 554 番と ONVIF の 80 番は特権ポートだが、コンテナ内の root で動かすので問題ない
- netlink の操作は Linux でのみ行う。それ以外の OS ではビルドタグでスタブにして、`ip` モードを指定したら起動時にエラーにする

#### 到達性 (検証済み)

| クライアントの場所 | 到達可否 |
|---|---|
| 同じ compose ネットワーク内のコンテナ | ◎ 全環境 |
| Linux ホスト (素の Docker) | ◎ ホスト側にブリッジの NIC があるため、コンテナ IP へ直接ルーティングできる |
| macOS ホスト + OrbStack | ◎ 2026-11-29 に検証済み。エイリアス IP への TCP (HTTP)、UDP、ICMP がいずれも Mac から到達した (`bridgeNNN` に経路が載る) |
| macOS / Windows ホスト + Docker Desktop | ✕ VM の中で閉じている。`path` / `port` モードでポートを公開するか、`docker-mac-net-connect` などを使う |

- 他の compose プロジェクトのクライアントは、`camsim` ネットワークに `external: true` で参加させる
- サブネットは `172.16.0.0/12` を丸ごと使わず、`/16` 程度に絞る。Docker の標準プール (172.17〜) や VPN と衝突しやすいため。すべて設定で変更できるようにする

### 4.3 `path` / `port` モードでの URL の組み立て

コンテナの外から見えるホスト名は、コンテナ内からは分からない。そこで ONVIF の応答 (XAddr や `GetStreamUri` の URL) では、**リクエストの HTTP `Host` ヘッダからホスト部分を作る** ことを既定にする。設定で `advertise_host` を指定した場合はそちらを優先する。

| モード | RTSP URL | ONVIF device service |
|---|---|---|
| ip | `rtsp://172.30.1.5/stream1` | `http://172.30.1.5/onvif/device_service` |
| path | `rtsp://<host>:8554/<name>/stream1` | `http://<host>:8080/onvif/<name>/device_service` |
| port | `rtsp://<host>:8554/<name>/stream1` | `http://<host>:<カメラのポート>/onvif/device_service` |

- `advertise_host` が空のとき、HTTP の URL (XAddr、スナップショット) には `Host` ヘッダの値を **ポートごと** そのまま使う。クライアントが実際に到達した host:port なので、HTTP のポートをマッピングで付け替えても使える
- RTSP の URL (`GetStreamUri`) は、`Host` のホスト部分に設定の `rtsp_port` を付ける。外側の RTSP ポートは知りようがないため、`-p 18554:8554` のように RTSP のポートを付け替えると、返す URL がそのままでは使えない。RTSP は外側でも同じ番号で公開する
- `advertise_host` を指定した場合、ポートはどちらも設定値 (`path` モードは `onvif_port`、`port` モードはカメラのポート。RTSP は `rtsp_port`) になる。したがって、ホスト側でも同じ番号で公開する必要がある
- `Host` が空、またはホスト部が空や角かっこ無しの IPv6 など使えない値のときは、接続のローカルアドレスを使う
- `ip` モードでは `Host` ヘッダを使わず、常にカメラの IP と設定のポート (`onvif.port` / `rtsp.port`) で URL を作る。既定のポート (80 / 554) は URL から省く

### 4.4 `port` モードの仕組み

パスでカメラを振り分ける ONVIF URL を受け付けないクライアントのためのモード。カメラごとに HTTP サーバを 1 つ立て、`network.path.listen_host` の別々のポートで listen する。パスは `ip` モードと同じ (`/onvif/device_service`、`/onvif/media_service`、`/snapshot.jpg`)。

- RTSP は `path` モードのサーバをそのまま使い、1 ポートを共有する。`GetStreamUri` が完全な URL を返すので、カメラごとに分ける必要がなく、公開するポートも増えない
- `network.path` の `listen_host` / `advertise_host` / `rtsp_port` を共用する。`network.path.onvif_port` の共有 HTTP サーバは起動せず、衝突の検証対象からも外す
- ポートは `network.port.onvif_ports` の範囲から、カメラを書いた順に若い番号を割り当てる。`onvif_port` で固定したものを先に確保し、自動の割り当てには使わない
- 割り当ては設定を解決する段階で決める (バインドの成否には依存しない)。このため同じ設定なら常に同じ番号になる。ほかのプロセスがポートを使っていても、番号をずらさずにカメラ名とポートを含むエラーにする
- 実行時の追加では、稼働中のカメラと、同じリクエストの固定ポートを避けて割り当てる。削除したカメラのポートは、設定で固定したものも含めてすぐに空きになる (`ip` モードの固定 IP と違い、取り置かない)
- 自動で割り当てた番号は `config export` に含めない (`ip` モードのプールの IP と同じ)
- Docker Desktop では `deploy/compose.port.yaml` を使う (14 章)。コンテナからホストへの UDP の RTP は届かないので、TCP だけにする

## 5. メディア

### 5.1 ソース

- 入力は **H.264 Annex-B のエレメンタリストリーム (`.h264`)** と fps の指定。コンテナ形式 (MP4) の読み込みは後回しにする
- 条件: 先頭が SPS/PPS 付きの IDR であること、B フレームを含まないこと、GOP が短いこと (推奨 1 秒)。読み込み時に検証し、満たさなければエラーにする
- 起動時にアクセスユニット (AU) 単位に分割し、全体をメモリに載せる
- 標準のサンプル映像は ffmpeg (`testsrc2` など) で生成するスクリプトを `media/` に置き、Docker イメージのビルド時に生成して同梱する。ffmpeg はビルド時にだけ使い、実行時には不要

```sh
ffmpeg -f lavfi -i testsrc2=size=1920x1080:rate=15 -t 10 \
  -c:v libx264 -profile:v main -bf 0 -g 15 -keyint_min 15 -sc_threshold 0 \
  -x264-params repeat-headers=1 -f h264 sample_1080p15.h264
ffmpeg -i sample_1080p15.h264 -frames:v 1 sample_1080p15.jpg
```

- 同じスクリプトで、静止した基準画像に経過時刻 (`SS.mmm`) とフレーム番号を焼き込んだ `clock_1080p15` も生成し、サンプル設定にソース `clock` として登録する。遅延、フレーム落ち、フリーズ、ループの継ぎ目を目で確認するためのもの
  - 焼き込みは**生成時**に行い、配信時は他のソースと同じくエンコードしない。そのため、表示するのは現在時刻ではなくループ先頭からの経過時刻 (フレーム番号 n に対して `floor(n * 1000 / fps)` ミリ秒) で、同じソースを使うカメラにはすべて同じ時刻が映る
  - 先頭フレームが 00.000 なので、ループするとそのまま 00.000 に戻る。表示が `SS.mmm` のため、長さは 99 秒までとする
  - 数字は 7 セグメント風に `drawbox` で描く (`enable` の式でフレームごとに点灯を切り替える)。`drawtext` の無い ffmpeg でも動き、フォントにも依存しない
  - 基準画像は環境変数 `BASE_IMAGE` で差し替えられる (縦横比を保って縮小・拡大し、余白は黒)。省略時は ffmpeg の `smptehdbars`

### 5.2 配信の仕組み

- **ソース単位の 1 つのクロックで AU を順番に送り出し**、そのソースを使うすべてのカメラへファンアウトする。エンコードは行わないので、台数が増えても CPU 負荷はほとんど増えない
- ファイルの終端まで来たら先頭に戻る。タイムスタンプは単調増加させ続ける (`n * 90000 / fps`)
- 新しく接続したクライアントへは、次の IDR から送り始める
- RTP の SSRC・シーケンス番号・タイムスタンプのオフセットは、カメラ (セッション) ごとに独立して持つ
- RTCP Sender Report は gortsplib に任せる

### 5.3 スナップショット

- ソースごとに用意した静止 JPEG をそのまま返す (既定ではソースと同名の `.jpg`)。デコーダは持たない
- `ip` モードでは `http://<ip>/snapshot.jpg`、`path` モードでは `http://<host>:8080/<name>/snapshot.jpg`、`port` モードでは `http://<host>:<カメラのポート>/snapshot.jpg` で提供する
- 認証は RTSP と同じ認証情報で、HTTP Digest のみ (Basic は受け付けない)
- `snapshot` を明示した場合はファイルが無いと起動エラーにする。既定のパスに無い場合は警告を出し、そのソースのカメラはスナップショットなしになる (`GetSnapshotUri` は `ter:ActionNotSupported`)

## 6. RTSP

- サーバは gortsplib を使う。`ip` モードでは、カメラごとに 1 つのサーバインスタンスをそのカメラの IP にバインドする。`path` モードと `port` モードでは 1 つのサーバでパスによって振り分ける
- 対応するメソッド: OPTIONS / DESCRIBE / SETUP / PLAY / TEARDOWN / GET_PARAMETER (キープアライブ用)
- トランスポート: **TCP interleaved (必須)** と UDP ユニキャスト。UDP のサーバポートは `ip` モードではカメラ IP ごとに 8000/8001 番 (設定可)
- ストリームのパス: `/stream1` (メインストリーム)。サブストリーム `/stream2` は後回し
- SDP には SPS/PPS から作った `sprop-parameter-sets` と `profile-level-id` を載せる
- 認証は Digest (第 9 章を参照)

## 7. ONVIF

ONVIF は制御と検出のための規格で、映像そのものは RTSP/RTP で流れる。camsim の ONVIF の役割は、**デバイスとして見つかり、`GetStreamUri` で RTSP URL を返すこと** に絞る。

### 7.1 最小 API (M4)

**Device Service** (`/onvif/device_service`)

| API | 備考 |
|---|---|
| GetSystemDateAndTime | 認証なしで応答する。クライアントはこれで時刻を合わせてから WS-Security のトークンを作る |
| GetCapabilities / GetServices | 各サービスの XAddr を返す。パスやポートの割り当てはここで吸収できる |
| GetServiceCapabilities | 最小限の固定値 |
| GetDeviceInformation | メーカー名、モデル名、ファームウェア、シリアル番号、ハードウェア ID (カメラ単位で設定可) |
| GetScopes | 名前や場所など。WS-Discovery でも使う |
| GetNetworkInterfaces / GetHostname / GetDNS / GetNTP | VMS が追加時に呼ぶことがあるので固定値を返す。MAC アドレスはカメラ名から生成したローカル管理アドレス |

**Media Service ver10** (`/onvif/media_service`)

| API | 備考 |
|---|---|
| GetProfiles / GetProfile | プロファイル `main` を 1 つ |
| GetStreamUri | RTSP URL を返す (RTP-Unicast / RTSP / HTTP のいずれの指定でも同じ URL) |
| GetSnapshotUri | スナップショットの URL を返す |
| GetVideoSources / GetVideoSourceConfigurations / GetVideoSourceConfiguration | ソースの解像度 |
| GetVideoEncoderConfigurations / GetVideoEncoderConfiguration / GetVideoEncoderConfigurationOptions | H.264、解像度、fps、GOP。設定変更系の API は Fault を返す |

**共通**

- 未対応のアクションには SOAP Fault `ter:ActionNotSupported` を返す。これを正しく返せば、多くのクライアントは諦めて先へ進む
- Media2 (ver20) は `GetServices` に載せない。載せると新しめのクライアントがそちらを使い始めるため。H.265 と一緒に後で対応する
- PTZ と Events は後回し。Events (PullPoint) は、障害シミュレーションや疑似的な動体検知イベントと組み合わせる候補

### 7.2 実装方針

- SOAP 1.2 (`application/soap+xml`)。SOAP 1.1 で来ても受け付ける
- リクエストは `Body` 直下にある最初の要素のローカル名でディスパッチする。WSDL からのコード生成はしない
- レスポンスは `text/template` で XML を組み立てる (名前空間 `s`, `tds`, `trt`, `tt`, `ter`, `wsse`, `wsu`)
- 認証については 9.2 を参照

### 7.3 WS-Discovery (後回し)

- UDP マルチキャスト `239.255.255.250:3702` で `Probe` を受信し、カメラごとに `ProbeMatch` (XAddr と Scopes) を返す。起動時と追加時に `Hello`、削除時に `Bye` を送る
- 同じ L2 内でしか届かない。compose ネットワーク内では動くはず。macOS (OrbStack) のホストから届くかは、実装時に検証する
- 設定 `onvif.discovery: true` で有効にする

## 8. 障害シミュレーション (M5)

### 8.1 フォールトの種類

| フォールト | 内容 |
|---|---|
| `offline` | RTSP と ONVIF が応答しなくなる。`mode: refuse` (既定。既存のセッションを切断し、以後の接続は最初のリクエストに応答せずに切断する) と `mode: blackhole` (接続は受けるが応答しない。既存のセッションは残るが映像は止まる)。スナップショットにも効く |
| `disconnect` | 既存のセッションを TEARDOWN せずに一度だけ切断する (再接続は受け付ける) |
| `freeze` | セッションは維持したまま RTP の送信を止める (RTCP は継続) |
| `loss` | RTP パケットを確率的に捨てる。`rate`、`burst` (連続して捨てる長さ) |
| `jitter` / `delay` | 送信を遅らせる。`delay` と `jitter` の幅。順序は入れ替えない。`base + jitter` は 30 秒まで |
| `idr_only` | IDR だけを送って実質的に低 fps にする。fps を任意の値に下げる機能は、別の fps でエンコードしたソースへの切り替えで後から実現する |
| `ts_jump` | RTP タイムスタンプを不連続にする。`offset` (既定 10 秒) の分だけずらし、解除すると元に戻る |
| `rtsp_error` | 指定したメソッドに指定したステータス (例: DESCRIBE に 503) を返す |
| `auth_fail` | 正しい認証情報でも認証失敗として扱う。RTSP は 401。ONVIF は失敗した方式に応じた応答 (HTTP Digest または資格情報なしなら 401 + `WWW-Authenticate`、WS-Security なら 400 + `ter:NotAuthorized`)。PRE_AUTH アクションには効かない。スナップショットは 401 |
| `onvif_error` / `onvif_delay` | ONVIF の応答を Fault にする、または遅らせる (アクション単位で指定可) |
| `clock_skew` | `GetSystemDateAndTime` の時刻をずらす (WS-Security の時刻ずれ検証のテスト用) |

パラメータは次のとおり。API の body と設定ファイルで共通で、書かれていないものは既定値になる。時間は `500ms` や `1h30m` の形式の文字列で書く。

| フォールト | パラメータ |
|---|---|
| `offline` | `mode`: `refuse` (既定) / `blackhole` |
| `disconnect` / `freeze` / `idr_only` / `auth_fail` | なし (`{}`) |
| `loss` | `rate`: 捨てる割合 (0〜1, 必須)。`burst`: 1 回に連続して捨てるパケット数 (既定 1) |
| `delay` | `base`: 遅延。`jitter`: 前後のゆらぎ幅。合計で 30 秒まで |
| `ts_jump` | `offset`: ずらす時間 (負も可。既定 10 秒) |
| `rtsp_error` | `status`: 300〜599 (必須)。`method`: RTSP のメソッド名 (省略時は全メソッド。未知の名前はエラー) |
| `onvif_error` | `actions`: 対象のアクション名のリスト (省略時は全アクション)。`reason`: Fault の理由の文字列 |
| `onvif_delay` | `delay`: 遅らせる時間 (必須)。`actions`: `onvif_error` と同じ |
| `clock_skew` | `offset`: ずらす時間 (負も可, 必須) |

- `actions` の名前は検証しない。camsim が対応していないアクションにもフォールトは効くので、未知の名前にも意味があるため
- `after`、`for` と上記の時間は 100 年までに制限する (時刻の計算のオーバーフローを防ぐため)

### 8.2 注入する箇所

- 映像経路: ソース → [カメラ単位: freeze / idr_only / ts_jump] → [セッション単位: loss / delay] → 送信
- 制御経路: RTSP と ONVIF のハンドラの入口に、フォールトをチェックするミドルウェアを置く
- `offline`、`freeze`、`idr_only` で映像を止めたり間引いたりした後は、次の IDR から再開する
- `delay` が終わるか短くなったときは、溜まっていた映像をまとめて送らずに読み飛ばし、次の IDR から再開する。クライアントからは映像とタイムスタンプが先へ飛んで見えるが、シーケンス番号は途切れない (パケットロスにはならない)。遅延中に送信時刻が重なった映像は、RTSP の送信キューが溢れないように間隔を空けて送る
- `blackhole` の間、RTSP のリクエストは最長 30 秒保持し、過ぎたら応答せずに切断する。応答を待っている間はクライアントの切断を検知できないため、上限がないと、再接続を繰り返すクライアントの接続が溜まり続ける。HTTP (ONVIF とスナップショット) は切断を検知できるので、クライアントが待つ限り保持する。再生中の既存のセッションも、クライアントがキープアライブ (`GET_PARAMETER` など) を送ると、そのリクエストが同じように保持され、30 秒後に接続が切れる
- `refuse` は TCP の接続自体は受け付けてから切断する (`ECONNREFUSED` にはならない)。`path` モードではサーバを全カメラで共有しているためで、`ip` モードと `port` モードも同じ動作に揃える
- `path` モードでは (`port` モードの RTSP も同じ)、リクエストの URL からカメラを決める。`OPTIONS *` のようにカメラを特定できないものにはフォールトが効かない
- OPTIONS と TEARDOWN への `rtsp_error` は、処理は行ったうえで応答だけを差し替える
- ネットワーク層 (`tc netem`) は使わない。アプリ層で注入するので、TCP interleaved でも「カメラが RTP を落とした」状況を再現できる

### 8.3 指定方法

- CLI (`camsim fault`) と API で、実行時に注入または解除する。`for` で持続時間を指定でき、時間が過ぎたら自動で解除される
- 注入は種類ごとに上書きする (別の種類のフォールトはそのまま残る)。シナリオと同じ種類を注入した場合は、注入した方が優先される
- 解除の対象は実行時に注入したものだけで、設定ファイルのシナリオは止まらない
- `disconnect` は一度だけの出来事なので、`status` には表示されない
- 設定ファイルにはシナリオとして書く (`after` = 起動または追加からの経過時間)

```yaml
faults:
  loop: true          # シナリオを最後まで実行したら繰り返す
  steps:
    - after: 60s
      offline: { mode: refuse }
      for: 30s
    - after: 120s
      loss: { rate: 0.05 }
      for: 60s
```

## 9. 認証

### 9.1 設定

- `defaults.auth` にグローバルの認証設定を書き、カメラ単位で上書きできる
- `auth: none` を指定したカメラは認証を無効にする
- RTSP と ONVIF で同じ認証情報を使う

### 9.2 方式

- RTSP: Digest (MD5)。設定で Basic も許可できる
- ONVIF: WS-Security UsernameToken (PasswordDigest = `Base64(SHA1(nonce + created + password))` と PasswordText)。HTTP Digest で来た場合も受け付ける
- `GetSystemDateAndTime`、`GetCapabilities`、`GetServices`、`GetHostname` などの PRE_AUTH アクションは認証なしで応答する
- `Created` の時刻ずれの許容幅は既定で 5 分 (設定可)。nonce の再利用は検出する

## 10. 設定ファイル

### 10.1 例

```yaml
version: 1

api:
  listen: 0.0.0.0:9000     # 既定値は 127.0.0.1:9000。compose ではこのように 0.0.0.0 を明示する

network:
  mode: ip                 # ip | path | port
  ip:
    interface: eth0
    pool: 172.30.1.0/24
    prefix_len: 16         # エイリアスに付けるプレフィックス長 (ネットワーク側に合わせる)
  path:
    listen_host: 0.0.0.0
    advertise_host: ""     # 空なら HTTP の Host ヘッダから作る
    rtsp_port: 8554
    onvif_port: 8080       # port モードでは使わない
  port:                    # port モードでは path の listen_host / advertise_host / rtsp_port も使う
    onvif_ports: 18001-18999   # カメラに割り当てる ONVIF のポートの範囲

rtsp:
  port: 554                # ip モードで使う
  udp_rtp_port: 8000       # RTCP はこの +1
  transports: [tcp, udp]

onvif:
  port: 80                 # ip モードで使う
  discovery: false
  auth_time_tolerance: 5m

sources:
  default:
    file: /usr/share/camsim/media/sample_1080p15.h264
    fps: 15
    snapshot: /usr/share/camsim/media/sample_1080p15.jpg

defaults:
  source: default
  auth:
    user: admin
    password: admin
  device:
    manufacturer: CamSim
    model: VirtualCam-1
    firmware: 0.1.0
  faults: {}

cameras:
  - name: entrance
  - name: gate
    count: 10              # gate-01 .. gate-10 に展開される
    auth:
      password: gatepass   # user は defaults から引き継ぐ
  - name: back-door
    ip: 172.30.1.50        # 固定 IP (省略時はプールから自動で割り当て)
    auth: none
    faults:
      steps:
        - after: 60s
          offline: {}
          for: 30s
```

### 10.2 ルール

- **マージ**: マップはフィールド単位で深くマージする (カメラ > defaults)。リストは丸ごと置き換える。`auth: none` は無効化を意味する特別な値
- **`count` による展開**: `name` に `count` を付けると、`<name>-<NN>` に展開される。ゼロ埋めの桁数は `max(2, countの桁数)`。展開後の名前で一意であることを検証する
- **名前**: `[a-z0-9][a-z0-9-]*` (URL のパスやホスト名にそのまま使えるもの)
- **IP**: 固定 IP はプールの内側にあることと、重複していないことを検証する。自動割り当てはプール内の空きを若い順に使う
- **ONVIF のポート** (`port` モード): カメラの `onvif_port` で固定する。`count` と併用すると、その番号からの連番になる。固定ポートは `network.port.onvif_ports` の内側にあることと、重複していないことを検証する。範囲がカメラの台数に足りない場合と、`network.path.rtsp_port` か `api.listen` のポートが範囲に入っている場合もエラーにする (実行時に追加するカメラとも衝突しないように、使用中の番号だけでなく範囲全体を避ける)。`port` モード以外では無視する
- **シリアル番号とハードウェア ID**: 省略時はカメラ名から決定的に生成する (再起動しても変わらない)
- 起動時に設定全体を検証し、エラーがあれば起動しない
- **`api.listen`**: 既定値は `127.0.0.1:9000` (ローカルからのみ)。compose などでコンテナの外から叩く場合は `0.0.0.0:9000` を明示する (12 章)

## 11. CLI

```
camsim serve  [-c camsim.yaml]
camsim status [NAME] [-o table|json]
camsim add    [NAME] [--count N] [--source S] [--ip IP] [--onvif-port PORT]
              [--user U --password P | --no-auth]
              [--manufacturer M --model M]
              [-f cameras.yaml]
camsim remove NAME|GLOB... | --all
camsim fault  NAME|GLOB... [--offline[=refuse|blackhole]] [--freeze] [--disconnect]
              [--loss RATE] [--delay D --jitter D] [--idr-only]
              [--rtsp-error METHOD=CODE] [--auth-fail] [--clock-skew D]
              [--for DURATION] | --clear
camsim config export        # 現在の状態 (実行時に追加したカメラを含む) を YAML で出力する
camsim version
```

- 接続先の API は `--api` > 環境変数 `CAMSIM_API` > `http://127.0.0.1:9000` の優先順位で決める
- `add NAME --count 10` で `NAME-01..10` を作る。同じ名前のカメラがすでにあれば、続きの番号から作る (例: `gate-11..20`)。`NAME` を省略した場合は `cam`
- `add` は、追加したカメラの名前、RTSP の URL、ONVIF の URL を 1 行ずつ出力する
- `add --onvif-port` は `port` モードの固定ポート。`--count` と併用すると連番になる
- `add -f` は、設定ファイルの `cameras:` と同じ形式で書いたファイルからまとめて追加する
- `remove` と `fault` はシェルのグロブ形式で対象を指定できる (例: `'gate-*'`)。マッチしたカメラ名を出力する
- `fault` の `--offline` の値は `=` でつなぐ (`--offline=blackhole`)。`--rtsp-error` は `CODE` だけを書くと全メソッドが対象になる。`ts_jump`、`onvif_error`、`onvif_delay` と `loss` の `burst` に対応するフラグはないので、API か設定ファイルで指定する
- 終了コード: 0 = 成功、1 = エラー、2 = 引数の誤り、3 = API に接続できない

`status` の出力イメージ:

```
camsim 0.1.0  mode=ip  uptime=2h13m  api=0.0.0.0:9000
cameras: 12 (running 11, faulted 1)  sessions: 5  tx: 42.1 Mbps

NAME      ADDRESS     RTSP                       ONVIF                                   ONVIF PORT  STATE    CLIENTS  FAULT
entrance  172.30.1.1  rtsp://172.30.1.1/stream1  http://172.30.1.1/onvif/device_service  80          running  1        -
gate-01   172.30.1.2  rtsp://172.30.1.2/stream1  http://172.30.1.2/onvif/device_service  80          faulted  0        loss 5% (25s left)
...
```

`ONVIF PORT` は ONVIF のサービスが待ち受けるポート (ONVIF がないカメラは `-`)。URL ではポート 80 を省略するので、別の列に表示する。

`status NAME` を指定すると、そのカメラの詳細 (実際に効いている設定、セッション一覧、送信統計、フォールトのスケジュール) を表示する。

フォールトが効いているカメラは `STATE` が `faulted` になり、`running` の台数には含めない。

## 12. Control API

REST + JSON。認証はない (開発用ツールなので、外部には公開しない前提)。

- `api.listen` の既定値は `127.0.0.1:9000`。compose では設定で `0.0.0.0:9000` を明示する
- **API は認証なしで、カメラのパスワードも返す** (`status NAME` と `config export`)。信頼できないネットワークに公開しないこと
- POST と PUT の body は `Content-Type: application/json` または `application/yaml` に限る (それ以外は 415)。ブラウザから preflight なしで送れる形式を拒否し、CSRF を防ぐ

| メソッド | パス | 内容 |
|---|---|---|
| GET | `/api/v1/status` | 全体の状態とカメラ一覧 |
| GET | `/api/v1/cameras` | カメラ一覧 |
| POST | `/api/v1/cameras` | 追加。body は設定ファイルの camera 要素の配列 (`count` 可)。名前、固定 IP、ONVIF のポートが使用中のときと、ONVIF のポートが足りないときは 409 |
| GET | `/api/v1/cameras/{name}` | 詳細 |
| DELETE | `/api/v1/cameras/{name}` | 削除 |
| DELETE | `/api/v1/cameras?match=<glob>` | まとめて削除 |
| PUT | `/api/v1/cameras/{name}/fault` | フォールトの注入。body は `faults.steps` の要素から `after` を除いたもの (例: `{"loss": {"rate": 0.05}, "for": "30s"}`) |
| DELETE | `/api/v1/cameras/{name}/fault` | 実行時に注入したフォールトの解除 |
| GET | `/api/v1/config` | 現在の状態を設定ファイルの形式で返す |

- カメラの `state` は `running` などのライフサイクルの状態。ただし、稼働中でフォールトが効いているカメラは `"faulted"` になる。`/api/v1/status` の `summary` では `running` に数えず、`faulted` に数える
- カメラの情報には `onvif_port` (ONVIF のサービスが待ち受けるポート。ONVIF がないカメラでは省略) を含める
- カメラの情報には `faults` (効いているフォールトの種類、パラメータ、由来、残り時間) を含める。詳細にはシナリオ (`scenario`) も含める。PUT / DELETE の応答は、そのカメラの情報
- グロブによる `fault` の対象指定は、CLI がカメラ一覧を取得して展開する
- `GET /api/v1/config` には設定のシナリオだけを含め、実行時に注入したフォールトは含めない
- compose では API は camsim コンテナ自身の IP (`172.30.0.10:9000`) で listen する (`api.listen: 0.0.0.0:9000`)。ホストからは、OrbStack や Linux なら直接、Docker Desktop なら `127.0.0.1:9000` を公開して叩く
- コンテナ内からなら `docker compose exec camsim camsim status` でも使える

## 13. 状態の永続化

- 実行時に追加・削除したカメラは **メモリ上にだけ保持する**。デーモンを再起動すると、設定ファイルに書かれた状態に戻る (テスト環境の再現性を優先するため)
- 実行時の状態を残したい場合は `camsim config export > camsim.yaml` で書き出す

## 14. Docker / compose

- Dockerfile はマルチステージにする: (1) ffmpeg で映像 (`sample_*` と `clock_*`) を生成 (2) Go でビルド (3) 実行用の最小イメージ (`distroless/static` または alpine)
- netlink は Go のライブラリ (`vishvananda/netlink`) から直接操作するので、`iproute2` は不要

```yaml
# deploy/compose.yaml
services:
  camsim:
    image: ghcr.io/takiren/network-camsim:latest
    command: ["serve", "-c", "/etc/camsim/camsim.yaml"]
    cap_add: [NET_ADMIN]
    volumes:
      - ./camsim.yaml:/etc/camsim/camsim.yaml:ro
    networks:
      camnet:
        ipv4_address: 172.30.0.10
    # Docker Desktop で使う場合だけ公開する
    # ports: ["127.0.0.1:9000:9000", "127.0.0.1:8554:8554", "127.0.0.1:8080:8080"]

networks:
  camnet:
    name: camsim
    ipam:
      config:
        - subnet: 172.30.0.0/16
          ip_range: 172.30.0.0/24
          gateway: 172.30.0.1
```

- `deploy/compose.port.yaml` は Docker Desktop 向けの `port` モードの例 (設定は `deploy/camsim.port.yaml`)。`NET_ADMIN` も固定サブネットも使わず、ONVIF のポートの範囲と RTSP のポートを公開する
  - ポートはコンテナの内外で同じ番号にする。RTSP は `GetStreamUri` が設定の番号を返すため、ONVIF は `status` の表示と合わせるため
  - Docker はポートを 1 つずつ設定するので、既定の 999 個ではなく 100 個 (18001-18100) に絞る
  - 既定では 127.0.0.1 にだけ公開する。環境変数 `CAMSIM_BIND` でカメラの公開先を変えられるが、認証のない Control API は常に 127.0.0.1 に固定する
- イメージを公開するまでは、`deploy/compose.yaml` は `build:` でローカルにビルドし、`image: network-camsim:dev` とタグを付ける。公開後に上記の `ghcr.io/takiren/network-camsim` に切り替える
- 実際の `deploy/compose.yaml` では、ハードニングとして `cap_drop: [ALL]` + `cap_add: [NET_ADMIN, NET_BIND_SERVICE]`、`no-new-privileges`、`read_only` も付ける

テスト対象のアプリを別の compose プロジェクトから参加させる例:

```yaml
services:
  your-app:
    networks: [camsim]
networks:
  camsim:
    external: true
```

## 15. ディレクトリ構成 (予定)

```
cmd/camsim/            エントリポイント (serve とクライアント系のサブコマンド, cobra)
internal/config/       読み込み、マージ、展開、検証
internal/camera/       Camera Manager と各カメラのライフサイクル
internal/media/        H.264 ソースの読み込み、AU のループ、ファンアウト
internal/rtsp/         gortsplib のラッパー (全モード共通)
internal/onvif/        SOAP のディスパッチ、ハンドラ、テンプレート、WS-Security
internal/netif/        IP エイリアスの管理 (netlink, linux のみ。他の OS はスタブ)
internal/fault/        フォールトの定義、スケジューラ、注入
internal/api/          REST サーバ
internal/client/       CLI 用の API クライアント
media/                 サンプル映像の生成スクリプト
deploy/                Dockerfile, compose.yaml, サンプル設定
docs/                  設計ドキュメント
```

主な依存ライブラリ: `bluenviron/gortsplib` (RTSP), `bluenviron/mediacommon` (H.264 のパース), `spf13/cobra` (CLI), `goccy/go-yaml` (YAML), `vishvananda/netlink` (IP エイリアス)。

## 16. テスト方針

- **ユニットテスト**: 設定のマージと展開、名前の採番、IP の割り当て、WS-Security の digest、SOAP のディスパッチ、フォールトのスケジューラ
- **結合テスト (Go)**: gortsplib のクライアントで DESCRIBE から PLAY まで行い、RTP を受信できること (TCP と UDP)、Digest 認証が効くこと。ONVIF は `use-go/onvif` のクライアントで `GetProfiles` から `GetStreamUri` まで。`port` モードは 100 台を起動し、各カメラが自分のポートで応答すること
- **E2E (Linux CI)**: compose で `ip` モードを立ち上げ、別のコンテナから `ffprobe` で各カメラの RTSP を確認する。ONVIF (`GetDeviceInformation`、`GetCapabilities`、`GetStreamUri` で得た URL への接続) とスナップショットを `curl` で確認する
- **手動確認**: VLC / ffplay、ONVIF Device Manager、実際に使っている VMS

## 17. マイルストーン

| # | 内容 |
|---|---|
| M1 | 設定の読み込み、H.264 ソースのループ、`path` モードの RTSP (TCP と UDP)、`camsim serve` |
| M2 | Control API と CLI (`status` / `add` / `remove`、`--count`、グロブ指定)、カメラごとの Digest 認証 |
| M3 | `ip` モード (netlink)、Dockerfile と compose、サンプル映像の同梱 |
| M4 | ONVIF の最小 API とスナップショット |
| M5 | 障害シミュレーション (CLI とシナリオ) |
| M5 の後 | `port` モード |
| M6 以降 | WS-Discovery、サブストリーム、MP4 入力、Media2 と H.265、Events |

## 18. 未決事項

- [ ] 想定する最大台数とスループットの目標 (例: 1080p15 × 100 台)。M1 の後に計測して決める
- [ ] 実行時の映像への文字焼き込み (カメラ名や現在時刻) の要否。ループ先頭からの経過時刻は、生成時に焼き込んだ `clock` (5.1) で足りる。カメラごとに違う内容や現在時刻が必要になったら、カメラ単位でエンコードするオプションとして検討する
- [ ] Control API に簡易的な認証 (トークン) を付けるか
- [ ] 実行時の状態の永続化 (第 13 章の方針で十分か)
- [ ] RTSP のパスを実機のメーカーに似せるプリセット (例: `/Streaming/Channels/101` 形式) を持つか
