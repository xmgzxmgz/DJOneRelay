#!/bin/sh
# ============================================================================
# ModemRelay 守护循环（模块侧）
#
# modemrelay-device 退出后 5 秒拉起；对 OOM（rc=137/Go fatal error）也能自愈。
# 由 /etc/init.d/modemrelay 用 setsid 启动，脱离调用者会话。
# ============================================================================
BASE=/data/modemrelay
DAEMON="$BASE/modemrelay-device"
AGENT="$BASE/modemrelay-agent"
LOG="$BASE/log/device.log"

export GOMEMLIMIT=9MiB
export GOGC=25
export GOMAXPROCS=1

mkdir -p "$BASE/log"

# 日志就地截断（: > 保留 inode，正在追加的 fd 继续有效）。
# /data 通常只有十几 MB，不截会把整卷写满。
cap_log() {
    test -f "$LOG" || return 0
    sz=$(wc -c <"$LOG" 2>/dev/null)
    case "$sz" in ''|*[!0-9]*) return 0 ;; esac
    test "$sz" -gt 524288 || return 0
    : >"$LOG" 2>/dev/null || true
}

# agent 循环：控制面 + 语音（独立守护，掉线自拉起）
if [ -x "$AGENT" ]; then
    (
        while :; do
            cap_log
            printf '%s agent start\n' "$(date '+%Y-%m-%dT%H:%M:%S%z')" >>"$LOG"
            "$AGENT" >>"$LOG" 2>&1
            printf '%s agent exited rc=$?, retry in 5s\n' "$(date '+%Y-%m-%dT%H:%M:%S%z')" >>"$LOG"
            sleep 5
        done
    ) &
fi

while :; do
    cap_log
    printf '%s tunnel start server=%s\n' \
        "$(date '+%Y-%m-%dT%H:%M:%S%z')" "$(cat "$BASE/server" 2>/dev/null)" >>"$LOG"
    "$DAEMON" >>"$LOG" 2>&1
    rc=$?
    printf '%s tunnel exited rc=%s, retry in 5s\n' \
        "$(date '+%Y-%m-%dT%H:%M:%S%z')" "$rc" >>"$LOG"
    sleep 5
done
