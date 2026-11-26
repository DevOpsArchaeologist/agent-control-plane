#!/usr/bin/env bash
# Copyright 2026 Asis Sethi
# SPDX-License-Identifier: Apache-2.0

# Join the slides and the terminal recording into demo/out/demo.mp4 and
# demo/out/demo.gif. Needs Google Chrome (to render slides) and ffmpeg.
set -euo pipefail
cd "$(dirname "$0")"
CHROME=${CHROME:-"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
mkdir -p out
for s in 01-title 02-today 03-agentgw 04-end; do
  "$CHROME" --headless=new --disable-gpu --hide-scrollbars --force-device-scale-factor=1 \
    --window-size=1280,720 --screenshot="out/$s.png" "file://$PWD/slides/$s.html" >/dev/null 2>&1
done
clip() { # png seconds out
  ffmpeg -v error -y -loop 1 -t "$2" -i "$1" -vf "fps=30,format=yuv420p" -c:v libx264 -preset slow -crf 20 "$3"
}
clip out/01-title.png 4 out/c1.mp4
clip out/02-today.png 9 out/c2.mp4
clip out/03-agentgw.png 9 out/c3.mp4
ffmpeg -v error -y -i out/terminal.mp4 -vf "fps=30,scale=1280:720,format=yuv420p" -c:v libx264 -preset slow -crf 20 out/c4.mp4
clip out/04-end.png 4 out/c5.mp4
printf "file '%s'\n" c1.mp4 c2.mp4 c3.mp4 c4.mp4 c5.mp4 > out/list.txt
ffmpeg -v error -y -f concat -safe 0 -i out/list.txt -c copy -movflags +faststart out/demo.mp4
ffmpeg -v error -y -i out/demo.mp4 -vf "fps=8,scale=960:-1:flags=lanczos,split[a][b];[a]palettegen=max_colors=96[p];[b][p]paletteuse=dither=bayer" out/demo.gif
rm -f out/c?.mp4 out/list.txt
ls -lh out/demo.mp4 out/demo.gif
