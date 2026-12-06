#!/bin/sh
set -eu

# The Linux device SDK needs a machine ID that survives container replacement.
if [ ! -s /etc/machine-id ]; then
    dbus-uuidgen --ensure=/var/lib/douyin-open-cli/machine-id || echo '扫码所需的 machine-id 无法初始化，请检查 CLI 数据卷的写权限。' >&2
fi
exec /app/douyinLive "$@"
