#!/bin/sh
# Generates the bundled videos for camsim (docs/design.md, section 5.1).
#
# Usage: media/gen.sh [OUTPUT_DIR]
#
# Writes into OUTPUT_DIR (default: the directory of this script):
#
#   sample_1080p15.h264, .jpg   moving test pattern (ffmpeg's testsrc2)
#   clock_1080p15.h264, .jpg    still image with the elapsed time (SS.mmm) and
#                               the frame number (F nnn) burned in; starts at
#                               00.000, so it restarts there on every loop
#
# The videos are H.264 Annex-B, Main profile, no B frames, 1-second GOP,
# SPS/PPS repeated before every IDR. The .jpg is the first frame, used as the
# snapshot. Requires ffmpeg with libx264 (drawtext and fonts are not needed).
# ffmpeg is only needed at build time, not at run time.
#
# Environment:
#
#   SIZE        WIDTHxHEIGHT, both even, at least 128x72 (default 1920x1080)
#   FPS         integer, 1 to 1000 (default 15)
#   DURATION    seconds, above 0 and up to 99 (default 10)
#   BASE_IMAGE  image to put behind the clock, scaled to fit SIZE with its
#               aspect ratio kept and padded with black (default: color bars)
#
# The output names follow SIZE and FPS (SIZE=1280x720 -> sample_720p15.*,
# clock_720p15.*).
set -eu

out_dir=${1:-$(dirname "$0")}
size=${SIZE:-1920x1080}
fps=${FPS:-15}
duration=${DURATION:-10}
base_image=${BASE_IMAGE:-}

die() {
	echo "gen.sh: $*" >&2
	exit 1
}

# is_uint STRING: true for a positive integer without leading zeros.
is_uint() {
	case $1 in
	'' | 0* | *[!0-9]*) return 1 ;;
	esac
}

# Check everything before writing any file.
width=${size%%x*}
height=${size#*x}
{ [ "$size" = "${width}x${height}" ] && is_uint "$width" && is_uint "$height"; } ||
	die "SIZE must be WIDTHxHEIGHT (e.g. 1280x720): \"$size\""
[ $((width % 2)) -eq 0 ] && [ $((height % 2)) -eq 0 ] ||
	die "SIZE must have an even width and height: \"$size\""
[ "$width" -ge 128 ] && [ "$height" -ge 72 ] ||
	die "SIZE must be at least 128x72 for the clock to fit: \"$size\""
# Above 1000 fps, consecutive frames would show the same millisecond.
is_uint "$fps" && [ "$fps" -le 1000 ] ||
	die "FPS must be an integer from 1 to 1000: \"$fps\""
case $duration in
'' | . | *[!0-9.]* | *.*.*) die "DURATION must be a number of seconds: \"$duration\"" ;;
esac
awk -v d="$duration" 'BEGIN { exit !(d > 0 && d <= 99) }' ||
	die "DURATION must be above 0 and at most 99 seconds (the clock shows SS.mmm): \"$duration\""

command -v ffmpeg >/dev/null 2>&1 || die "ffmpeg not found"
if [ -n "$base_image" ]; then
	{ [ -f "$base_image" ] && [ -r "$base_image" ]; } ||
		die "BASE_IMAGE not found or not readable: \"$base_image\""
	ffmpeg -nostdin -hide_banner -loglevel error \
		-i "file:$base_image" -map 0:v:0 -frames:v 1 -f null - ||
		die "BASE_IMAGE is not an image ffmpeg can decode: \"$base_image\""
fi
mkdir -p "$out_dir"

# encode NAME INPUT_OPTIONS...: encodes to NAME.h264 and writes its first frame
# to NAME.jpg.
encode() {
	name=$1
	shift
	ffmpeg -nostdin -hide_banner -loglevel error -y \
		"$@" -t "$duration" \
		-c:v libx264 -profile:v main -pix_fmt yuv420p -bf 0 \
		-g "$fps" -keyint_min "$fps" -sc_threshold 0 \
		-x264-params repeat-headers=1 -f h264 "$out_dir/$name.h264"
	ffmpeg -nostdin -hide_banner -loglevel error -y \
		-i "$out_dir/$name.h264" -frames:v 1 "$out_dir/$name.jpg"
	echo "wrote $out_dir/$name.h264 and $out_dir/$name.jpg"
}

# clock_filters: prints the drawbox filters that draw the clock panel, for
# frame number n at $fps:
#
#   SS.mmm   floor(n * 1000 / fps) milliseconds
#   F nnn    n
#
# The digits are seven-segment digits. Each segment is one box, enabled on the
# frames whose digit lights it. All coordinates are even, so the boxes line up
# with the subsampled chroma planes of yuv420p.
clock_filters() {
	awk -v W="$width" -v H="$height" -v fps="$fps" -v duration="$duration" '
	function even(v) { return 2 * int(v / 2) }
	function box(x, y, w, h, color, enable) {
		printf "%sdrawbox=x=%d:y=%d:w=%d:h=%d:color=%s:t=fill%s", sep, x, y, w, h, color,
			(enable == "" ? "" : ":enable=\047" enable "\047")
		sep = ","
	}
	# segment(S, X, Y, T, ...): segment S (1..7 = a..g) of a digit of
	# 5T x 9T at X, Y.
	#
	#    aaa
	#   f   b
	#    ggg
	#   e   c
	#    ddd
	function segment(s, x, y, t, color, enable) {
		if (s == 1) box(x, y, 5 * t, t, color, enable)
		if (s == 2) box(x + 4 * t, y, t, 5 * t, color, enable)
		if (s == 3) box(x + 4 * t, y + 4 * t, t, 5 * t, color, enable)
		if (s == 4) box(x, y + 8 * t, 5 * t, t, color, enable)
		if (s == 5) box(x, y + 4 * t, t, 5 * t, color, enable)
		if (s == 6) box(x, y, t, 5 * t, color, enable)
		if (s == 7) box(x, y + 4 * t, 5 * t, t, color, enable)
	}
	# digit(VALUE, DIV, ...): the decimal digit floor(VALUE / DIV) mod 10,
	# where VALUE is an expression of n.
	function digit(value, div, x, y, t, color,    s) {
		for (s = 1; s <= 7; s++)
			segment(s, x, y, t, color,
				sprintf("mod(floor(%d/pow(2,mod(floor(%s/%d),10))),2)", mask[s], value, div))
	}
	BEGIN {
		# Segments a..g lit by the digits 0..9; bit D of mask[S] is set
		# when digit D lights segment S.
		split("1111110 0110000 1101101 1111001 0110011 1011011 1011111 1110000 1111111 1111011", lit, " ")
		for (d = 0; d <= 9; d++)
			for (s = 1; s <= 7; s++)
				mask[s] += substr(lit[d + 1], s, 1) * 2 ^ d

		# Digits of the frame number: enough for the last frame, at least 3.
		digits = 3
		while (10 ^ digits < duration * fps) digits++

		# T and U are the segment thickness of the time and of the frame
		# number. The time is 31T wide; the panel adds 2T on each side.
		T = W * 0.8 / 35
		if (T > H * 0.4 / 19.5) T = H * 0.4 / 19.5
		T = even(T); if (T < 2) T = 2
		U = even(T / 2); if (U < 2) U = 2
		time_w = 31 * T
		frame_w = (6 * digits + 7) * U    # "F", a space of 3U, the digits
		panel_w = (time_w > frame_w ? time_w : frame_w) + 4 * T
		panel_h = 15 * T + 9 * U
		px = even((W - panel_w) / 2)
		py = even(H - panel_h - H * 0.06)
		box(px, py, panel_w, panel_h, "0x101010")

		x = px + even((panel_w - time_w) / 2)
		y = py + 2 * T
		ms = "floor(n*1000/" fps ")"
		digit(ms, 10000, x, y, T, "white")
		digit(ms, 1000, x + 6 * T, y, T, "white")
		box(x + 12 * T, y + 8 * T, T, T, "white")
		digit(ms, 100, x + 14 * T, y, T, "white")
		digit(ms, 10, x + 20 * T, y, T, "white")
		digit(ms, 1, x + 26 * T, y, T, "white")

		x = px + even((panel_w - frame_w) / 2)
		y += 11 * T
		segment(1, x, y, U, "0xffd040")
		segment(5, x, y, U, "0xffd040")
		segment(6, x, y, U, "0xffd040")
		segment(7, x, y, U, "0xffd040")
		x += 8 * U
		for (i = digits - 1; i >= 0; i--) {
			digit("n", 10 ^ i, x, y, U, "0xffd040")
			x += 6 * U
		}
	}'
}

encode "sample_${height}p${fps}" -f lavfi -i "testsrc2=size=${size}:rate=${fps}"

# Repeat the first frame of the base image at $fps, then draw the clock on it.
filters="scale=w=${width}:h=${height}:force_original_aspect_ratio=decrease:out_range=tv,\
pad=w=${width}:h=${height}:x=(ow-iw)/2:y=(oh-ih)/2,setsar=1,format=yuv420p,\
loop=loop=-1:size=1,settb=1/${fps},setpts=N,$(clock_filters)"
if [ -n "$base_image" ]; then
	set -- -i "file:$base_image" -map 0:v:0
else
	set -- -f lavfi -i "smptehdbars=size=${size}:rate=${fps}"
fi
encode "clock_${height}p${fps}" "$@" -vf "$filters" -r "$fps"
