#!/bin/sh
# Generates the bundled sample video for camsim (design memo section 5.1).
#
# Usage: media/gen.sh [OUTPUT_DIR]
#
# Writes sample_1080p15.h264 (H.264 Annex-B, Main profile, no B frames,
# 1-second GOP, SPS/PPS repeated before every IDR) and sample_1080p15.jpg
# (the first frame, used as the snapshot) into OUTPUT_DIR (default: the
# directory of this script). Requires ffmpeg with libx264. ffmpeg is only
# needed at build time, not at run time.
#
# SIZE, FPS and DURATION can be overridden through the environment; the
# output names follow them (e.g. SIZE=1280x720 -> sample_720p15.*).
set -eu

out_dir=${1:-$(dirname "$0")}
size=${SIZE:-1920x1080}
fps=${FPS:-15}
duration=${DURATION:-10}
name="sample_${size#*x}p${fps}"

command -v ffmpeg >/dev/null 2>&1 || {
	echo "gen.sh: ffmpeg not found" >&2
	exit 1
}
mkdir -p "$out_dir"

ffmpeg -hide_banner -loglevel error -y \
	-f lavfi -i "testsrc2=size=${size}:rate=${fps}" -t "$duration" \
	-c:v libx264 -profile:v main -pix_fmt yuv420p -bf 0 \
	-g "$fps" -keyint_min "$fps" -sc_threshold 0 \
	-x264-params repeat-headers=1 -f h264 "$out_dir/$name.h264"

ffmpeg -hide_banner -loglevel error -y \
	-i "$out_dir/$name.h264" -frames:v 1 "$out_dir/$name.jpg"

echo "wrote $out_dir/$name.h264 and $out_dir/$name.jpg"
