# Test fixtures

Generated with ffmpeg / libx264 (`testsrc2`, 160x120, 15 fps):

```sh
# 2 s, Main profile, no B frames, GOP 15 -> 30 frames, IDR at 0 and 15
ffmpeg -f lavfi -i testsrc2=size=160x120:rate=15 -t 2 \
  -c:v libx264 -profile:v main -pix_fmt yuv420p -bf 0 -g 15 -keyint_min 15 \
  -sc_threshold 0 -x264-params repeat-headers=1 -f h264 160x120_15fps_gop15.h264

# 1 s, 4 slices per frame -> 15 frames, 60 slice NAL units
ffmpeg -f lavfi -i testsrc2=size=160x120:rate=15 -t 1 \
  -c:v libx264 -profile:v main -pix_fmt yuv420p -bf 0 -g 15 -keyint_min 15 \
  -sc_threshold 0 -x264-params repeat-headers=1:slices=4 -f h264 160x120_slices4.h264

# 1 s with B frames; Parse must reject it
ffmpeg -f lavfi -i testsrc2=size=160x120:rate=15 -t 1 \
  -c:v libx264 -profile:v main -pix_fmt yuv420p -bf 2 -g 15 -keyint_min 15 \
  -sc_threshold 0 -x264-params repeat-headers=1 -f h264 160x120_bframes.h264

# 3 frames, interlaced (frame_mbs_only_flag=0); Parse must reject it
ffmpeg -f lavfi -i testsrc2=size=160x120:rate=15 -frames:v 3 \
  -c:v libx264 -profile:v main -pix_fmt yuv420p -bf 0 -g 15 \
  -flags +ildct+ilme -x264-params repeat-headers=1 -f h264 160x120_interlaced.h264

# Snapshot of the first fixture (the default snapshot path of a source is its
# file with the extension replaced by .jpg)
ffmpeg -f lavfi -i testsrc2=size=160x120:rate=15 -frames:v 1 -q:v 5 160x120_15fps_gop15.jpg
```
