#!/bin/bash
# 加密备份 - 一键构建：前端 → Go 后端(linux/{amd64,arm64}) → 组装 fpk 包目录 → fnpack 打包
#
#   ./build.sh            构建 fpk（上架飞牛应用商店，linux/amd64）
#   ARCH=arm64 ./build.sh 构建 ARM（aarch64）fpk：encbackup-<版本>-arm.fpk
#   ./build.sh --rebuild-fe 强制重跑前端构建
#   ./build.sh docker     构建 Docker 镜像
#   ./build.sh release    构建在线更新包（amd64 + arm64）并签名 latest.json，
#                         产物在 dist/release/v<版本>/，最后打印 gh release 命令
#     可选环境变量：MIN_FROM（默认 0.4.4）、MIN_STORE（默认 0.4.4）、
#                   UPDATE_KEY（默认 ~/.config/encbackup/update_ed25519.key）
set -euo pipefail
cd "$(dirname "$0")"

APPDIR="encbackup"
# 默认用官方 1.3.3（带签名）；仓库里的 ../tools/fnpack 是 1.2.3，没有签名能力，
# 用它打出来的包没有 META-INF，应用中心会直接拒装。
if [ -z "${FNPACK:-}" ]; then
  for cand in \
    "/Volumes/WorkSSD/workspace/归档项目/tools/fnpack" \
    "/Volumes/WorkSSD/workspace/tools/fnpack"; do
    if [ -x "${cand}" ]; then FNPACK="${cand}"; break; fi
  done
fi
FNPACK="${FNPACK:-../tools/fnpack}"
if [ ! -x "$FNPACK" ]; then
  echo "⚠ 官方 fnpack 不可执行（$FNPACK）→ 回落 ../tools/fnpack（无签名能力，包会被拒装）" >&2
  FNPACK="../tools/fnpack"
fi

# 架构：amd64（x86，默认）/ arm64（arm）
ARCH="${ARCH:-amd64}"
REBUILD_FE=0
for arg in "$@"; do
  case "$arg" in
    --rebuild-fe) REBUILD_FE=1 ;;
    --arch=*)     ARCH="${arg#*=}" ;;
  esac
done
case "$ARCH" in
  x86|x86_64|amd64) ARCH=amd64 ;;
  arm|arm64|aarch64) ARCH=arm64 ;;
  *) echo "未知架构：$ARCH（支持 amd64 / arm64）" ; exit 1 ;;
esac
if [ "$ARCH" = "arm64" ]; then PLATFORM=arm; SUFFIX="-arm"; else PLATFORM=x86; SUFFIX=""; fi

if [ "$REBUILD_FE" = "1" ] || [ ! -f frontend/dist/index.html ]; then
  echo "== 1/5 前端构建 (Vue3 + Vite) =="
  (cd frontend && npm install --silent && npm run build)
else
  echo "== 1/5 前端产物已存在，跳过（--rebuild-fe 可强制重建） =="
fi

echo "== 2/5 后端构建 (Go → linux/${ARCH}) =="
# 版本号从 manifest 读取并注入二进制，避免 /api/status 暴露写死的老版本
VERSION="$(sed -n 's/^[[:space:]]*version[[:space:]]*=[[:space:]]*//p' "${APPDIR}/manifest" | head -n1 | tr -d ' "\r')"
if [ -z "${VERSION}" ]; then echo "manifest 里读不到 version"; exit 1; fi
echo "   版本号：${VERSION}"

# 输出包目录：arm 用独立目录，不动 x86 组装目录；manifest 的 platform 在这里改成 arm
if [ "${1:-fpk}" = "release" ]; then
  PKG="${APPDIR}"
elif [ "$ARCH" = "arm64" ]; then
  PKG="build/arm64/${APPDIR}"
  rm -rf "$PKG"
  mkdir -p "$PKG"
  rsync -a --exclude 'app/server' --exclude 'app/bin' "./${APPDIR}/" "${PKG}/"
  sed -i '' "s/^platform=.*/platform=${PLATFORM}/" "${PKG}/manifest"
  mkdir -p "${PKG}/app/server/engines" "${PKG}/app/bin"
else
  PKG="${APPDIR}"
fi

mkdir -p "${PKG}/app/server/public" "${PKG}/app/server/engines"
(cd backend && GOOS=linux GOARCH=${ARCH} CGO_ENABLED=0 go build -ldflags="-s -w -X main.appVersion=${VERSION}" -o ../${PKG}/app/server/encbackup-server .)

echo "== 3/5 组装静态资源 =="
rm -rf "${PKG}/app/server/public"
cp -R frontend/dist "${PKG}/app/server/public"
echo "${VERSION}" > "${PKG}/app/server/VERSION"
chmod +x "${PKG}/cmd/main" "${PKG}/app/server/encbackup-server"

if [ "${1:-fpk}" = "release" ]; then
  echo "== 在线更新包 =="
  REL="dist/release/v${VERSION}"
  rm -rf "${REL}" && mkdir -p "${REL}"
  for A in amd64 arm64; do
    STAGE="$(mktemp -d)"
    (cd backend && GOOS=linux GOARCH=${A} CGO_ENABLED=0 go build -ldflags="-s -w -X main.appVersion=${VERSION}" -o "${STAGE}/encbackup-server" .)
    cp -R frontend/dist "${STAGE}/public"
    echo "${VERSION}" > "${STAGE}/VERSION"
    chmod 755 "${STAGE}/encbackup-server"
    COPYFILE_DISABLE=1 tar -czf "${REL}/encbackup-${VERSION}-linux-${A}.tar.gz" -C "${STAGE}" encbackup-server VERSION public
    rm -rf "${STAGE}"
  done
  (cd backend && go run ./cmd/updsign release \
    -key "${UPDATE_KEY:-~/.config/encbackup/update_ed25519.key}" \
    -version "${VERSION}" \
    -min-from "${MIN_FROM:-0.4.4}" \
    -min-store "${MIN_STORE:-0.4.4}" \
    -base-url "https://github.com/cbb199318/backvault/releases/download/v${VERSION}" \
    -changelog ../CHANGELOG.md \
    -out "../${REL}" ../${REL}/encbackup-${VERSION}-linux-*.tar.gz)
  ls -lh "${REL}"
  echo ""
  echo "检查无误后发布（latest.json 必须挂在最新的 Release 上，客户端靠 releases/latest/download/latest.json 找它）："
  echo "  gh release create v${VERSION} ${REL}/* --title v${VERSION} --notes-file <(sed -n '/^## ${VERSION}/,/^## /p' CHANGELOG.md | sed '\$d') --latest"
  exit 0
fi

echo "== 4/5 引擎二进制 (restic + rclone, linux/${ARCH}) =="
if [ "$ARCH" = "arm64" ]; then BIN_SRC="${ENGBIN:-build/cache/engines-arm64}"; else BIN_SRC="${ENGBIN:-/tmp/encbin}"; fi
for f in restic rclone; do
  if [ ! -x "${BIN_SRC}/${f}" ]; then
    echo "缺少 ${BIN_SRC}/${f}，请先准备 linux/${ARCH} 二进制"; exit 1
  fi
  cp "${BIN_SRC}/${f}" "${PKG}/app/server/engines/${f}"
  chmod +x "${PKG}/app/server/engines/${f}"
done
ls -lh "${PKG}/app/server/engines/"

# 确认包内二进制架构与目标一致，别把 x86 塞进 arm 包（反之亦然）
for b in "${PKG}/app/server/encbackup-server" "${PKG}/app/server/engines/restic" "${PKG}/app/server/engines/rclone"; do
  desc="$(file -b "$b")"
  case "$ARCH" in
    arm64) case "$desc" in *"ARM aarch64"*) ;; *) echo "架构不符：$b → $desc" >&2; exit 1 ;; esac ;;
    amd64) case "$desc" in *"x86-64"*) ;; *) echo "架构不符：$b → $desc" >&2; exit 1 ;; esac ;;
  esac
done

echo "== 5/5 打包 =="
if [ "${1:-fpk}" = "docker" ]; then
  if [ "$ARCH" != "amd64" ]; then echo "docker 分支只支持 amd64（当前 ARCH=${ARCH}）"; exit 1; fi
  # Dockerfile 按 dist/docker/<arch>/ 取产物（多架构靠 buildx 设 TARGETARCH）。
  # 本地只组装 amd64：arm64 的 restic/rclone 要另外下载，交给 CI 做。
  ARCH_DIR="dist/docker/amd64"
  echo "   → 组装 Docker 产物（linux/amd64 → ${ARCH_DIR}）"
  rm -rf "${ARCH_DIR}" && mkdir -p "${ARCH_DIR}/engines"
  cp "${APPDIR}/app/server/encbackup-server" "${ARCH_DIR}/"
  cp "${APPDIR}/app/server/engines/restic" "${APPDIR}/app/server/engines/rclone" "${ARCH_DIR}/engines/"
  cp -R "${APPDIR}/app/server/public" "${ARCH_DIR}/public"
  echo "   → Docker 镜像"
  # APK_MIRROR 可选：国内网络 apk 慢时用 APK_MIRROR=https://mirrors.ustc.edu.cn ./build.sh docker
  docker build ${APK_MIRROR:+--build-arg APK_MIRROR="${APK_MIRROR}"} -t backvault:latest .
  echo ""
  echo "镜像构建完成：backvault:latest"
  echo "运行示例："
  echo "  docker run -d --name backvault -p 5175:5175 \\"
  echo "    -v \$(pwd)/data:/data -v /你的备份目录:/src:ro \\"
  echo "    -e AUTH_USER=admin -e AUTH_PASS=改成强密码 -e USER_ROOT=/src \\"
  echo "    backvault:latest"
  exit 0
fi

echo "   → fnpack"
OUT="encbackup-${VERSION}${SUFFIX}.fpk"
# fnpack 输出的文件名固定是 <appname>.fpk（cwd 下）。不要再去比对目录里「多了哪个 fpk」，
# 那样会把别的旧包当成新产物挪走。先删掉同名旧输出，打完只认这一个文件。
RAW="${APPDIR}.fpk"
rm -f "${RAW}" "$OUT"
"${FNPACK}" build --directory "${PKG}"
[ -f "${RAW}" ] || { echo "fnpack 没有产出 ${RAW}"; exit 1; }
mv -f "${RAW}" "$OUT"
# 未签名 = 装不上，且应用中心只报「安装失败」不留原因。这里先拦住。
if ! tar -tf "$OUT" 2>/dev/null | grep -q '^META-INF/'; then
  echo "✗ 包内没有 META-INF，说明没签名。检查 FNPACK 是不是官方 1.3.3（当前：${FNPACK}）" >&2
  exit 1
fi
echo "    签名已复核（META-INF 存在）"
ls -lh "$OUT"
