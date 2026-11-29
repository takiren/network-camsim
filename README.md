# network-camsim

開発環境向けのネットワークカメラシミュレータです。仮想カメラを任意の台数だけ立ち上げ、RTSP (RTP/RTCP) と ONVIF で応答します。

> ステータス: 設計段階です。設計の詳細は [docs/design.md](docs/design.md) を参照してください。

## 特徴 (予定)

- 1 台ごとに独立した IP を持つ仮想カメラ (docker compose のブリッジネットワーク内)
- RTSP で H.264 を配信 (TCP interleaved / UDP)
- ONVIF Profile S 相当の最小 API (デバイス情報、プロファイル、ストリーム URI、スナップショット)
- カメラごとの Digest 認証 (グローバル設定 + オーバーライド)
- CLI でカメラを追加・削除し、状態を確認 (`camsim add --count 10` など)
- 障害シミュレーション (オフライン、フリーズ、パケットロス、エラー応答など)

## 使い方 (path モード, ローカル実行)

```sh
media/gen.sh                                          # サンプル映像を生成 (ffmpeg + libx264 が必要)
go run ./cmd/camsim serve -c deploy/camsim.example.yaml
ffplay -rtsp_transport tcp rtsp://admin:admin@127.0.0.1:8554/entrance/stream1
```

- `media/gen.sh [OUTPUT_DIR]` は `sample_1080p15.h264` と `.jpg` を書き出します (既定は `media/`)。`SIZE`、`FPS`、`DURATION` の環境変数で変更できます (例: `SIZE=1280x720 media/gen.sh`)
- カメラは `rtsp://<host>:8554/<name>/stream1` で配信されます。TCP interleaved と UDP ユニキャストに対応し、認証は Digest です
- `Ctrl-C` (SIGINT) / SIGTERM で停止します

## 使い方 (予定, docker compose)

```sh
docker compose -f deploy/compose.yaml up -d
docker compose -f deploy/compose.yaml exec camsim camsim status
docker compose -f deploy/compose.yaml exec camsim camsim add gate --count 10
docker compose -f deploy/compose.yaml exec camsim camsim remove 'gate-*'
```

## License

Apache License 2.0
