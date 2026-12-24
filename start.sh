#!/usr/bin/env bash
# 全球网测 · 桌面版（Go）启动器：启动内嵌网页服务并用 Chrome --app 打开窗口
set -u
DIR="$(cd "$(dirname "$(readlink -f "$0")")" && pwd)"
BIN="$DIR/gnt-go"

if [ ! -x "$BIN" ]; then
  if command -v go >/dev/null 2>&1; then
    echo "首次运行，正在编译 gnt-go…" >&2
    (cd "$DIR" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o gnt-go .) || {
      echo "编译失败，请检查 Go 环境" >&2
      exit 1
    }
  else
    echo "缺少 $BIN：请从 Releases 下载对应架构的 gnt-go 放到本目录，或安装 Go 后重试" >&2
    exit 1
  fi
fi

exec "$BIN" web "$@"
