#!/usr/bin/env bash
#===============================================================================
# emby-panel Ubuntu 一键安装/升级脚本
#
# 用法：
#   sudo bash install.sh              # 交互式：全新安装；检测到已安装时询问是否升级
#   sudo bash install.sh --upgrade    # 已安装时直接升级（只换二进制，绝不触碰数据目录）
#   sudo bash install.sh --yes        # 非交互模式，自动确认所有提示
#
# 可选参数：
#   --repo URL      源码仓库地址（默认 https://github.com/JackLeiMinerProxy/emby-panel.git）
#   --branch NAME   分支名（默认 main）
#   --listen ADDR   监听地址（默认 0.0.0.0:4444，写入 systemd 单元）
#   --help          显示帮助
#
# 行为约定：
#   - 全新安装：装依赖 → 装 Go（如缺）→ 拉源码编译 → 建专用用户 embypanel →
#     安装 systemd 服务并启动 → 健康检查 → 提示主密钥与 /setup 初始化入口。
#   - 升级：先编译新二进制（现网不中断）→ 停服务 → 备份旧二进制 → 替换 → 启动 →
#     健康检查；任一步失败自动回滚旧二进制并重启。数据目录 /opt/emby-panel/data 绝不触碰。
#   - 在解压的源码目录内运行（脚本旁有 go.mod）则直接使用本地源码，不联网克隆。
#   - 网络受限时可先 export https_proxy=http://127.0.0.1:7890 再运行本脚本。
#   - 本脚本不做卸载；程序本身不依赖 systemd，无 systemd 环境会给出手动运行指引。
#===============================================================================
set -Eeuo pipefail

#--------------------------------- 常量与默认值 ---------------------------------
SERVICE_NAME="emby-panel"
INSTALL_DIR="/opt/emby-panel"
SRC_DIR="$INSTALL_DIR/src"
DATA_DIR="$INSTALL_DIR/data"
BIN_PATH="$INSTALL_DIR/emby-panel"
UNIT_PATH="/etc/systemd/system/emby-panel.service"
RUN_USER="embypanel"
REPO_URL="https://github.com/JackLeiMinerProxy/emby-panel.git"
BRANCH="main"
LISTEN_ADDR="0.0.0.0:4444"
LISTEN_SET=0
GO_VERSION="1.24.5"                     # 与开发验证一致的工具链版本
GO_MIRROR="https://golang.google.cn/dl" # 国内镜像优先
GO_FALLBACK="https://go.dev/dl"
export GOPROXY="${GOPROXY:-https://goproxy.cn,direct}"

UPGRADE=0
ASSUME_YES=0
ROLLBACK_ARMED=0
HAVE_SYSTEMD=0
USE_SYSTEMD=0
ARCH=""
HEALTH_URL=""

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
LOCAL_SRC=0
[[ -f "$SCRIPT_DIR/go.mod" ]] && LOCAL_SRC=1

#--------------------------------- 输出助手 ---------------------------------
if [[ -t 1 ]]; then
  C_RED=$'\033[31m'; C_GREEN=$'\033[32m'; C_YELLOW=$'\033[33m'; C_BLUE=$'\033[34m'; C_OFF=$'\033[0m'
else
  C_RED=""; C_GREEN=""; C_YELLOW=""; C_BLUE=""; C_OFF=""
fi
log()  { echo "${C_BLUE}[安装]${C_OFF} $*"; }
ok()   { echo "${C_GREEN}[完成]${C_OFF} $*"; }
warn() { echo "${C_YELLOW}[注意]${C_OFF} $*" >&2; }
die()  { echo "${C_RED}[失败]${C_OFF} $*" >&2; exit 1; }

usage() {
  # 打印文件头部注释作为帮助（跳过 shebang 与分隔线，遇到首个非注释行停止）
  awk 'NR==1{next} /^#=/{next} /^#/{sub(/^# ?/,""); print; next} {exit}' "${BASH_SOURCE[0]}"
  exit 0
}

# 失败时报告行号；升级中途失败自动回滚
on_error() {
  local line="$1"
  if [[ "$ROLLBACK_ARMED" == "1" ]]; then
    rollback
  fi
  die "脚本在第 $line 行执行失败"
}
trap 'on_error $LINENO' ERR

#--------------------------------- 参数解析 ---------------------------------
while [[ $# -gt 0 ]]; do
  case "$1" in
    --upgrade) UPGRADE=1; shift ;;
    --yes|-y)  ASSUME_YES=1; shift ;;
    --repo)    [[ $# -ge 2 ]] || die "--repo 需要参数"; REPO_URL="$2"; shift 2 ;;
    --branch)  [[ $# -ge 2 ]] || die "--branch 需要参数"; BRANCH="$2"; shift 2 ;;
    --listen)  [[ $# -ge 2 ]] || die "--listen 需要参数"; LISTEN_ADDR="$2"; LISTEN_SET=1; shift 2 ;;
    --help|-h) usage ;;
    *) die "未知参数：$1（--help 查看用法）" ;;
  esac
done

#--------------------------------- 交互确认 ---------------------------------
# ask "提示" "Y|N"（默认答案）；--yes 时一律视为确认
ask() {
  local prompt="$1" def="${2:-N}" ans hint
  (( ASSUME_YES )) && return 0
  [[ "$def" == "Y" ]] && hint="[Y/n]" || hint="[y/N]"
  [[ -e /dev/tty ]] || die "非交互环境无法确认，请加 --yes 参数"
  read -r -p "$prompt $hint " ans < /dev/tty || ans=""
  ans="${ans:-$def}"
  [[ "$ans" =~ ^[Yy] ]]
}

#--------------------------------- 环境检查 ---------------------------------
check_env() {
  [[ $EUID -eq 0 ]] || die "请用 sudo 运行：sudo bash install.sh"
  command -v apt-get >/dev/null 2>&1 || die "本脚本面向 Ubuntu/Debian（需要 apt-get），其他系统请参考 docs/部署文档.md 手动部署"
  if [[ -f /etc/os-release ]] && ! grep -qiE 'ubuntu|debian' /etc/os-release; then
    warn "检测到非 Ubuntu/Debian 系统，脚本仍会尝试继续（依赖 apt-get）"
  fi
  case "$(uname -m)" in
    x86_64)  ARCH="amd64" ;;
    aarch64) ARCH="arm64" ;;
    *) die "不支持的 CPU 架构：$(uname -m)（仅支持 x86_64 / aarch64）" ;;
  esac
  if [[ -d /run/systemd/system ]] && command -v systemctl >/dev/null 2>&1; then
    HAVE_SYSTEMD=1
  fi
  # 解析监听地址，推导健康检查 URL
  local host port
  host="${LISTEN_ADDR%:*}"
  port="${LISTEN_ADDR##*:}"
  [[ "$port" =~ ^[0-9]+$ ]] && (( port >= 1 && port <= 65535 )) || die "非法监听地址：$LISTEN_ADDR"
  [[ -z "$host" || "$host" == "0.0.0.0" ]] && host="127.0.0.1"
  HEALTH_URL="http://$host:$port/"
}

# 全新安装前预检端口（被其他进程占用则提前报错，避免服务启动后才失败）
port_precheck() {
  local port="${LISTEN_ADDR##*:}"
  if (exec 3<>"/dev/tcp/127.0.0.1/$port") 2>/dev/null; then
    die "端口 $port 已被占用（LISTEN_ADDR=$LISTEN_ADDR）。请先释放端口，或用 --listen 指定其他地址"
  fi
}

#--------------------------------- 依赖与工具链 ---------------------------------
ensure_deps() {
  local missing=()
  command -v git  >/dev/null 2>&1 || missing+=(git)
  command -v curl >/dev/null 2>&1 || missing+=(curl)
  [[ -f /etc/ssl/certs/ca-certificates.crt ]] || missing+=(ca-certificates)
  if (( ${#missing[@]} > 0 )); then
    log "安装系统依赖：${missing[*]}"
    export DEBIAN_FRONTEND=noninteractive
    apt-get update -qq || warn "apt 源更新失败，尝试继续安装"
    apt-get install -y -qq "${missing[@]}"
    ok "系统依赖安装完成"
  fi
}

version_ge() { # version_ge A B：A >= B 时返回 0
  [[ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -n1)" == "$2" ]]
}

ensure_go() {
  local v=""
  if command -v go >/dev/null 2>&1; then
    v="$(go version | awk '{print $3}' | sed 's/^go//')"
  elif [[ -x /usr/local/go/bin/go ]]; then
    export PATH="/usr/local/go/bin:$PATH"
    v="$(go version | awk '{print $3}' | sed 's/^go//')"
  fi
  if [[ -n "$v" ]] && version_ge "$v" "1.22"; then
    ok "检测到 Go $v（满足 ≥1.22）"
    return 0
  fi
  [[ -n "$v" ]] && warn "已装 Go $v 低于 1.22，将安装 Go $GO_VERSION"
  install_go
}

install_go() {
  local tarball="go${GO_VERSION}.linux-${ARCH}.tar.gz" tmp
  tmp="$(mktemp -d)"
  log "下载 Go $GO_VERSION（$ARCH，镜像优先）…"
  if ! curl -fsSL --retry 2 -o "$tmp/$tarball" "$GO_MIRROR/$tarball"; then
    warn "国内镜像下载失败，回退官方源 $GO_FALLBACK"
    curl -fsSL --retry 2 -o "$tmp/$tarball" "$GO_FALLBACK/$tarball"
  fi
  # 官方 SHA256 校验：旧的 .sha256 端点如今返回 HTML 重定向页，已不可用；
  # 改从官方发布清单 JSON 提取哈希（镜像与官网均有同名接口，返回 HTML 时视为不可用并回退）
  local expected="" src
  for src in "$GO_MIRROR" "$GO_FALLBACK"; do
    if curl -fsSL --max-time 60 -o "$tmp/dl.json" "$src/?mode=json&include=all" 2>/dev/null \
       && grep -q '"files"' "$tmp/dl.json"; then
      # 去掉空白展平后按对象切行，提取目标安装包的 sha256 字段
      expected="$(tr -d ' \n\r\t' < "$tmp/dl.json" | tr '{' '\n' \
        | grep -F "\"filename\":\"$tarball\"" \
        | grep -oE '"sha256":"[a-f0-9]{64}"' | grep -oE '[a-f0-9]{64}' | head -n1 || true)"
      [[ -n "$expected" ]] && break
    fi
  done
  if [[ -n "$expected" ]]; then
    (cd "$tmp" && echo "$expected  $tarball" | sha256sum -c -) \
      || die "Go 安装包 SHA256 校验失败，已中止（请检查网络是否被劫持）"
    ok "Go 安装包校验通过"
  else
    warn "未能获取官方校验和，跳过校验（下载走 HTTPS，请确认网络可信）"
  fi
  if [[ -d /usr/local/go ]]; then
    mv /usr/local/go "/usr/local/go.old.$(date +%s)"
    warn "旧 /usr/local/go 已改名保留为 /usr/local/go.old.*"
  fi
  tar -C /usr/local -xzf "$tmp/$tarball"
  rm -rf "$tmp"
  export PATH="/usr/local/go/bin:$PATH"
  echo 'export PATH=/usr/local/go/bin:$PATH' > /etc/profile.d/golang.sh
  ok "Go $(go version | awk '{print $3}') 安装完成（PATH 已写入 /etc/profile.d/golang.sh）"
}

ensure_user() {
  if ! id "$RUN_USER" >/dev/null 2>&1; then
    useradd --system --home-dir "$INSTALL_DIR" --shell /usr/sbin/nologin --user-group "$RUN_USER"
    ok "已创建专用系统用户 $RUN_USER（nologin，服务不以 root 运行）"
  fi
}

#--------------------------------- 源码与编译 ---------------------------------
ensure_source() { # $1=fetch（允许联网拉取/更新）
  if (( LOCAL_SRC )); then
    SRC_DIR="$SCRIPT_DIR"
    ok "使用本地源码：$SRC_DIR"
    return 0
  fi
  mkdir -p "$INSTALL_DIR"
  if [[ -d "$SRC_DIR/.git" ]]; then
    if [[ "$1" == "fetch" ]]; then
      log "更新源码（git pull --ff-only）…"
      git -c safe.directory="$SRC_DIR" -C "$SRC_DIR" pull --ff-only origin "$BRANCH" \
        || die "源码更新失败（如有本地改动请自行处理）；现网服务未受影响"
    fi
  else
    log "克隆源码仓库：$REPO_URL（分支 $BRANCH）…"
    if ! git clone --depth 1 --branch "$BRANCH" "$REPO_URL" "$SRC_DIR"; then
      warn "克隆失败：如网络受限，请先 export https_proxy=http://127.0.0.1:7890 再重试"
      die "无法获取源码"
    fi
  fi
}

build_binary() { # $1=输出路径（绝对）
  log "编译 emby-panel（CGO_ENABLED=0 GOARCH=$ARCH；首次需下载 Go 依赖，请耐心等待）…"
  (cd "$SRC_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH="$ARCH" \
    go build -trimpath -ldflags "-s -w" -o "$1" ./cmd/emby-panel)
  ok "编译完成：$1"
}

#--------------------------------- systemd ---------------------------------
write_unit() {
  cat > "$UNIT_PATH" <<EOF
[Unit]
Description=Emby 用户自助管理面板（内嵌 PostgreSQL，零配置）
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$RUN_USER
Group=$RUN_USER
WorkingDirectory=$INSTALL_DIR
Environment=DATA_DIR=$DATA_DIR
Environment=LISTEN_ADDR=$LISTEN_ADDR
ExecStart=$BIN_PATH
Restart=always
RestartSec=3
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=full
ProtectHome=true
LimitNOFILE=65535
StandardOutput=journal
StandardError=journal
SyslogIdentifier=emby-panel

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
}

service_active() {
  (( USE_SYSTEMD )) || return 1
  systemctl is-active --quiet "$SERVICE_NAME"
}

# 等待 HTTP 就绪；服务进入 failed 状态时提前失败并展示日志
wait_http() { # $1=重试次数 $2=间隔秒
  local tries="$1" interval="$2" i code
  for ((i = 1; i <= tries; i++)); do
    code="$(curl -s -o /dev/null -w '%{http_code}' --max-time 3 "$HEALTH_URL" 2>/dev/null || true)"
    case "$code" in
      200|301|302|303|307|308) ok "健康检查通过（HTTP $code）"; return 0 ;;
    esac
    if (( USE_SYSTEMD )) && systemctl is-failed "$SERVICE_NAME" >/dev/null 2>&1; then
      warn "服务进入失败状态，最近日志："
      journalctl -u "$SERVICE_NAME" -n 30 --no-pager || true
      return 1
    fi
    if (( i % 10 == 0 )); then
      log "等待服务就绪…（$i/$tries；首次启动需下载内嵌 PostgreSQL 二进制并初始化数据库）"
    fi
    sleep "$interval"
  done
  return 1
}

#--------------------------------- 回滚（仅升级） ---------------------------------
rollback() {
  trap - ERR
  ROLLBACK_ARMED=0
  warn "正在回滚到旧二进制（数据目录不受影响）…"
  if [[ -f "$BIN_PATH.bak" ]]; then
    cp -a "$BIN_PATH.bak" "$BIN_PATH"
    chown "$RUN_USER:$RUN_USER" "$BIN_PATH" || true
    if (( USE_SYSTEMD )); then
      systemctl start "$SERVICE_NAME" || true
      if wait_http 30 2; then
        ok "回滚完成，旧版本已恢复运行"
      else
        warn "回滚后健康检查仍未通过，请查看日志：journalctl -u $SERVICE_NAME -n 50 --no-pager"
      fi
    fi
  else
    warn "未找到旧二进制备份（$BIN_PATH.bak），无法自动回滚"
  fi
}

#--------------------------------- 全新安装 ---------------------------------
do_install() {
  port_precheck
  ensure_deps
  ensure_go
  mkdir -p "$INSTALL_DIR" "$DATA_DIR"
  ensure_user
  ensure_source fetch
  build_binary "$INSTALL_DIR/emby-panel.new"
  mv "$INSTALL_DIR/emby-panel.new" "$BIN_PATH"
  chmod 0755 "$BIN_PATH"
  chown -R "$RUN_USER:$RUN_USER" "$INSTALL_DIR"
  if (( HAVE_SYSTEMD )); then
    USE_SYSTEMD=1
    write_unit
    systemctl enable "$SERVICE_NAME" >/dev/null 2>&1
    log "启动服务并等待就绪（首次启动需下载内嵌 PostgreSQL 二进制）…"
    systemctl restart "$SERVICE_NAME"
    wait_http 90 3 || die "服务启动失败或健康检查未通过，请查看：journalctl -u $SERVICE_NAME -n 100 --no-pager"
  else
    warn "未检测到 systemd，跳过服务安装。请手动以专用用户运行（不要以 root 运行）："
    echo "  sudo -u $RUN_USER DATA_DIR=$DATA_DIR LISTEN_ADDR=$LISTEN_ADDR $BIN_PATH"
  fi
  print_install_info
}

#--------------------------------- 升级 ---------------------------------
do_upgrade() {
  ensure_deps
  ensure_go
  # 1) 更新源码并编译新二进制——此阶段现网服务不受任何影响
  ensure_source fetch
  if (( LOCAL_SRC )); then
    warn "本地源码模式：请确认已自行更新源码后再升级"
  fi
  build_binary "$INSTALL_DIR/emby-panel.new"
  # 2) 停服务 → 备份 → 替换 → 启动；此后任一步失败自动回滚
  if (( HAVE_SYSTEMD )) && [[ -f "$UNIT_PATH" ]]; then
    USE_SYSTEMD=1
  fi
  ROLLBACK_ARMED=1
  if (( USE_SYSTEMD )); then
    log "停止服务…"
    systemctl stop "$SERVICE_NAME"
  else
    warn "未使用 systemd：请先自行停止正在运行的面板进程"
    ask "已停止旧进程，继续替换二进制？" "N" || { ROLLBACK_ARMED=0; die "已取消升级"; }
  fi
  if [[ -f "$BIN_PATH" ]]; then
    cp -a "$BIN_PATH" "$BIN_PATH.bak"
    ok "旧二进制已备份：$BIN_PATH.bak"
  fi
  mv "$INSTALL_DIR/emby-panel.new" "$BIN_PATH"
  chmod 0755 "$BIN_PATH"
  chown "$RUN_USER:$RUN_USER" "$BIN_PATH"
  if (( LISTEN_SET )); then
    if (( USE_SYSTEMD )); then
      write_unit
      ok "已按 --listen 更新 systemd 单元"
    else
      warn "--listen 仅在 systemd 模式生效；手动运行时请自行传入 LISTEN_ADDR"
    fi
  fi
  if (( USE_SYSTEMD )); then
    log "启动新版本…"
    systemctl start "$SERVICE_NAME"
    if ! wait_http 45 2; then
      warn "新版本健康检查未通过，自动回滚"
      rollback
      die "升级失败，已回滚到旧版本（数据目录未触碰）"
    fi
  fi
  ROLLBACK_ARMED=0
  ok "升级完成！数据目录 $DATA_DIR 未做任何改动；旧二进制备份保留在 $BIN_PATH.bak"
  echo "  主密钥不会重新打印（重启自动读取 $DATA_DIR/master.key）"
  echo "  查看状态：systemctl status $SERVICE_NAME；查看日志：journalctl -u $SERVICE_NAME -f"
}

#--------------------------------- 安装完成提示 ---------------------------------
print_install_info() {
  local ip keyline
  ip="$(hostname -I 2>/dev/null | awk '{print $1}' || true)"
  ip="${ip:-服务器IP}"
  echo
  ok "安装完成！"
  echo "  访问地址：http://$ip:${LISTEN_ADDR##*:}"
  echo "  首次访问自动跳转 /setup → 创建首位管理员 → 登录页（创建后 /setup 永久 404）"
  echo "  登录后在「系统配置」页填写 Emby 地址/API Key、TMDB Key 等（全部存数据库）"
  if (( USE_SYSTEMD )); then
    keyline="$(journalctl -u "$SERVICE_NAME" --no-pager -n 500 2>/dev/null | grep -m1 '^PANEL_MASTER_KEY=' || true)"
    if [[ -n "$keyline" ]]; then
      echo
      echo "  ★ 首次启动主密钥（请立即完整复制保存，重启后不再打印）："
      echo "$keyline"
      echo "  密钥文件：$DATA_DIR/master.key（权限 600，请另行离线备份；丢失则存量密文不可解密）"
      echo "  保存后建议清理 journal 中的密钥痕迹：journalctl --rotate && journalctl --vacuum-time=1s"
    else
      echo "  主密钥文件：$DATA_DIR/master.key（如尚未生成，请查看 journalctl -u $SERVICE_NAME -n 100 --no-pager）"
    fi
    echo "  常用命令：systemctl status|restart|stop $SERVICE_NAME；journalctl -u $SERVICE_NAME -f"
  fi
  echo "  数据目录：$DATA_DIR（全部业务数据与主密钥；升级只换二进制，绝不触碰此目录）"
  echo "  备份方法：停服务后复制整个 $DATA_DIR 目录"
}

#--------------------------------- 主流程 ---------------------------------
main() {
  check_env
  echo "============================================================"
  echo " emby-panel 一键安装/升级（Ubuntu）"
  echo " 安装目录：$INSTALL_DIR    数据目录：$DATA_DIR"
  echo " 运行用户：$RUN_USER    监听：$LISTEN_ADDR    架构：$ARCH"
  echo "============================================================"
  local installed=0
  [[ -f "$BIN_PATH" || -f "$UNIT_PATH" ]] && installed=1
  if (( installed )); then
    if (( UPGRADE )) || ask "检测到已安装（$BIN_PATH）。是否升级到最新版本？（只换二进制，数据不动，失败自动回滚）" "N"; then
      do_upgrade
    else
      log "已取消，未做任何改动"
      exit 0
    fi
  else
    if (( UPGRADE )); then
      die "未检测到已安装，无法升级；去掉 --upgrade 参数执行全新安装"
    fi
    if (( LOCAL_SRC )); then
      log "源码来源：本地目录 $SCRIPT_DIR"
    else
      log "源码来源：$REPO_URL（分支 $BRANCH）"
    fi
    ask "确认开始全新安装？" "Y" || { log "已取消，未做任何改动"; exit 0; }
    do_install
  fi
}

main