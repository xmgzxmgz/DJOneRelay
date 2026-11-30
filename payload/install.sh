#!/bin/sh
# ============================================================================
# ModemRelay 模块侧安装脚本（busybox sh 兼容）
#
# 用法: sh install.sh [SRC]
#   SRC = 刷机器在模块上的暂存目录，默认 /data/modemrelay-setup
#
# 约定：业务文件（modemrelay-device / run.sh / token / server / portmap /
# 内核模块等）由刷机器直接推到最终路径 /data/modemrelay/，本脚本只负责：
#   1) 装开机自启（rootfs 只读，需先 remount rw）
#   2) 权限复核
#   3) 清理暂存目录（/data 空间极其有限，不留副本）
#   4) 校验 token 是否就位
#
# 设计要点（踩坑经验，改前想清楚）：
#   - 换正在运行的二进制会 ETXTBSY，必须先停进程再覆盖
#   - /data 一般只有十几 MB，任何"先解包再安装"的双份占用都可能写爆
#     —— 所以刷机器直推最终路径，本脚本不做文件搬运
#   - 日志只追加不轮转，需要就地截断（保 inode）
# ============================================================================
set -e

SRC="${1:-/data/modemrelay-setup}"
DST=/data/modemrelay
LOG="$DST/log/install.log"

say() { printf '%s %s\n' "$(date '+%Y-%m-%dT%H:%M:%S%z')" "$*" | tee -a "$LOG"; }

[ -d "$SRC" ] || { echo "暂存目录不存在：$SRC"; exit 1; }
mkdir -p "$DST/log"

say "== 0/5 停旧进程（覆盖运行中的二进制会 ETXTBSY）=="
if [ -f "$DST/.device.pid" ]; then
    old=$(cat "$DST/.device.pid" 2>/dev/null)
    [ -n "$old" ] && kill "$old" 2>/dev/null || true
    rm -f "$DST/.device.pid"
fi
/etc/init.d/modemrelay stop >/dev/null 2>&1 || true

say "== 1/5 权限复核 =="
[ -x "$DST/modemrelay-device" ] || { say "❌ 缺少 $DST/modemrelay-device，安装中止"; exit 1; }
chmod 755 "$DST/modemrelay-device" "$DST/modemrelay-agent" "$DST/run.sh" 2>/dev/null || true
# 可选的内核模块 / 语音运行时（运营方按需放，本仓库不内置任何闭源模块）
chmod 644 "$DST/kernel/"*.ko "$DST/voice-runtime/"* 2>/dev/null || true
# 若模块需要加载内核模块（如语音桥），在这里集中处理；没有就跳过
if [ -d "$DST/kernel" ] && ls "$DST/kernel/"*.ko >/dev/null 2>&1; then
    for ko in "$DST/kernel/"*.ko "$DST/voice-runtime/"*.ko; do
        [ -f "$ko" ] || continue
        grep -q "$(basename "$ko")" /proc/modules 2>/dev/null && continue
        insmod "$ko" 2>/dev/null && say "  insmod $(basename "$ko")" || say "  ⚠ insmod $(basename "$ko") 失败（继续）"
    done
fi

say "== 2/5 装开机自启（rootfs 只读，先 remount）=="
mount -o remount,rw / 2>/dev/null || true
cp -f "$SRC/etc/modemrelay.init" /etc/init.d/modemrelay
chmod 755 /etc/init.d/modemrelay
ln -sfn ../init.d/modemrelay /etc/rc5.d/S99zz_modemrelay
mount -o remount,ro / 2>/dev/null || true
ls -l /etc/init.d/modemrelay /etc/rc5.d/S99zz_modemrelay >>"$LOG" 2>&1 || true

say "== 3/5 清理暂存目录 =="
case "$SRC" in
    /data/modemrelay-setup|/data/modemrelay-setup/)
        rm -rf "$SRC" && say "  已删 $SRC" ;;
    *)
        say "  跳过（SRC=$SRC 不在暂存路径上）" ;;
esac

say "== 4/5 配置校验 =="
if [ -f "$DST/token" ]; then
    say "  token 已写入（$(wc -c <"$DST/token") 字节）"
else
    say "  ⚠ 未找到 token，隧道不会启动"
fi
[ -f "$DST/server" ] && say "  服务端: $(cat "$DST/server")"
[ -f "$DST/portmap" ] && say "  端口映射: $(tr '\n' ' ' <"$DST/portmap")"

say "== 5/5 安装完成，重启模块后生效 =="
df -k /data 2>/dev/null | awk 'NR==2 {print "  /data 剩余 " $4 "KB"}' | tee -a "$LOG"
