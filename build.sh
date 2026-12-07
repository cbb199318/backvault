#!/bin/bash
# 加密备份 - 一键构建：前端 → Go 后端(linux/amd64) → 组装 fpk 包目录 → fnpack 打包
#
#   ./build.sh            构建 fpk（上架飞牛应用商店）
#   ./build.sh docker     构建 Docker 镜像
#   ./build.sh release    构建在线更新包（amd64 + arm64）并签名 latest.json，
#                         产物在 dist/release/v<版本>/，最后打印 gh release 命令
#     可选环境变量：MIN_FROM（默认 0.4.4）、MIN_STORE（默认 0.4.4）、
#                   UPDATE_KEY（默认 ~/.config/encbackup/update_ed25519.key）
set -euo pipefail
cd "$(dirname "$0")"

APPDIR="encbackup"
# 默认用仓库自带的 fnpack；需要签名打包时用官方 1.3.x（带 cert 子命令）：
#   FNPACK=/Volumes/WorkSSD/workspace/tools/fnpack ./build.sh
FNPACK="${FNPACK:-../tools/fnpack}"

echo "== 1/4 前端构建 (Vue3 + Vite) =="
(cd frontend && npm install --silent && npm run build)

echo "== 2/4 后端构建 (Go → linux/amd64) =="
# 版本号从 manifest 读取并注入二进制，避免 /api/status 暴露写死的老版本
VERSION="$(sed -n 's/^[[:space:]]*version[[:space:]]*=[[:space:]]*//p' "${APPDIR}/manifest" | head -n1 | tr -d ' "\r')"
if [ -z "${VERSION}" ]; then echo "manifest 里读不到 version"; exit 1; fi
echo "   版本号：${VERSION}"
mkdir -p "${APPDIR}/app/server/public" "${APPDIR}/app/server/engines"
(cd backend && GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -ldflags="-s -w -X main.appVersion=${VERSION}" -o ../${APPDIR}/app/server/encbackup-server .)

echo "== 3/5 组装静态资源 =="
rm -rf "${APPDIR}/app/server/public"
cp -R frontend/dist "${APPDIR}/app/server/public"
echo "${VERSION}" > "${APPDIR}/app/server/VERSION"
chmod +x "${APPDIR}/cmd/main" "${APPDIR}/app/server/encbackup-server"

if [ "${1:-fpk}" = "release" ]; then
  echo "== 在线更新包 =="
  REL="dist/release/v${VERSION}"
  rm -rf "${REL}" && mkdir -p "${REL}"
  for ARCH in amd64 arm64; do
    STAGE="$(mktemp -d)"
    (cd backend && GOOS=linux GOARCH=${ARCH} CGO_ENABLED=0 go build -ldflags="-s -w -X main.appVersion=${VERSION}" -o "${STAGE}/encbackup-server" .)
    cp -R frontend/dist "${STAGE}/public"
    echo "${VERSION}" > "${STAGE}/VERSION"
    chmod 755 "${STAGE}/encbackup-server"
    COPYFILE_DISABLE=1 tar -czf "${REL}/encbackup-${VERSION}-linux-${ARCH}.tar.gz" -C "${STAGE}" encbackup-server VERSION public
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

echo "== 4/5 引擎二进制 (restic + rclone, linux/amd64) =="
BIN_SRC="${ENGBIN:-/tmp/encbin}"
for f in restic rclone; do
  if [ ! -x "${BIN_SRC}/${f}" ]; then
    echo "缺少 ${BIN_SRC}/${f}，请先下载 linux/amd64 二进制"; exit 1
  fi
  cp "${BIN_SRC}/${f}" "${APPDIR}/app/server/engines/${f}"
  chmod +x "${APPDIR}/app/server/engines/${f}"
done
ls -lh "${APPDIR}/app/server/engines/"

echo "== 5/5 打包 =="
if [ "${1:-fpk}" = "docker" ]; then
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
"${FNPACK}" build --directory "${APPDIR}"

ls -lh *.fpk
