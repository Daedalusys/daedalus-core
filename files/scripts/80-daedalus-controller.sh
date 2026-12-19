#!/bin/bash
# 80-daedalus-controller.sh:
#   Enable the controller runtime systemd unit (daedalus-host-controller.service).
#   Decoupled from the host unit (Wants= rather than Requires=): a controller
#   failure does not drag the host down.
#   Idempotent: systemctl enable writes the symlink during image build, and
#   systemd starts it automatically on later image boots.
set -euo pipefail

UNIT="daedalus-host-controller.service"

# The unit file itself is provided by files/system/usr/lib/systemd/system/ and
# build stage 0 has already cp -avf'd it to /; this step only ensures enable.
if [ ! -f "/usr/lib/systemd/system/$UNIT" ]; then
    echo "80-daedalus-controller.sh: 缺少 $UNIT unit 文件(应由 Stage 0 引入)" >&2
    exit 1
fi

systemctl enable "$UNIT"

echo "80-daedalus-controller.sh: $UNIT 已 enable"