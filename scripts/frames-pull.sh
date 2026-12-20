#!/bin/bash
# Copy the frame collector's frames and labels from the Pi to the laptop
# (garaged-vision, docs/v2.md section 2), for training the door-state model.
# Only new files move: each run sends what the laptop doesn't have yet.
#
#   scripts/frames-pull.sh                  # to ./ml/data/frames (git-ignored)
#   scripts/frames-pull.sh /some/other/dir
#   GARAGE_HOST=garage-lan scripts/frames-pull.sh
#
# The frames show the family and their cars: they stay on the Pi and this
# laptop (and a private Colab session while training), never git or AWS.
# tar over SSH, not rsync, so it runs from Git Bash on Windows too.
set -euo pipefail

HOST=${GARAGE_HOST:-garage}
REPO=$(cd "$(dirname "$0")/.." && pwd)
DEST=${1:-$REPO/ml/data/frames}
mkdir -p "$DEST"

# What the laptop already has (relative paths), so the Pi sends only the rest.
have=$(cd "$DEST" && find . -type f \( -name '*.jpg' -o -name '*.jsonl' \) | sed 's|^\./||' | sort)
echo "$have" | ssh "$HOST" 'set -euo pipefail
    cd /var/lib/garaged-vision
    sort > /tmp/frames-have.txt
    # Labels files grow all day: always send them. Frames: only new ones.
    { find labels -name "*.jsonl"; find frames -name "*.jpg" | sort | comm -23 - /tmp/frames-have.txt; } > /tmp/frames-send.txt
    rm -f /tmp/frames-have.txt
    echo "sending $(wc -l < /tmp/frames-send.txt) files" >&2
    tar -cf - -T /tmp/frames-send.txt
    rm -f /tmp/frames-send.txt' | tar -C "$DEST" -xf -
echo "frames in $DEST: $(find "$DEST/frames" -name '*.jpg' 2>/dev/null | wc -l)"
