# 加密备份 - Docker 镜像（restic/rclone 引擎 + Go 后端 + Web UI）
#
# 多架构：镜像按目标架构读取 dist/docker/<arch>/。
#   - docker build（单架构）：TARGETARCH 默认 amd64，读 dist/docker/amd64/
#   - buildx --platform linux/amd64,linux/arm64：buildx 自动设置 TARGETARCH，
#     两个架构分别读 dist/docker/amd64 与 dist/docker/arm64
#
# 产物由下面两处组装（不要在 Dockerfile 里编译，保持镜像层可复现、离线可建）：
#   ./build.sh docker           本地 amd64
#   .github/workflows/docker.yml  CI 双架构 + 推 GHCR
#
# 运行示例：
#   docker run -d --name backvault \
#     -p 5175:5175 \
#     -v $(pwd)/data:/data \
#     -v /你的备份源目录:/src:ro \
#     -e AUTH_USER=admin -e AUTH_PASS=请改成强密码 \
#     -e USER_ROOT=/src \
#     backvault:latest
#
# 说明：
#   - /data 存放 config.json、rclone.conf、日志、缓存（升级镜像不丢数据）
#   - USER_ROOT 是 Web 界面「我的文件」的根目录，指向挂载进来的备份源
#   - AUTH_PASS 非空时启用 HTTP Basic Auth 登录（裸端口暴露必须设置）

FROM alpine:3.20

ARG TARGETARCH=amd64
# 国内构建可以换源救急：docker build --build-arg APK_MIRROR=https://mirrors.ustc.edu.cn
# 默认走官方 CDN：镜像源偶发索引/签名不同步，会让整个构建莫名其妙地挂在 apk add 上
ARG APK_MIRROR=""

RUN set -eux; \
    if [ -n "$APK_MIRROR" ]; then \
      sed -i "s#https://dl-cdn.alpinelinux.org#${APK_MIRROR}#g" /etc/apk/repositories; \
    fi; \
    apk add --no-cache ca-certificates tzdata; \
    adduser -D -u 1000 backup

WORKDIR /app
COPY dist/docker/${TARGETARCH}/encbackup-server ./encbackup-server
COPY dist/docker/${TARGETARCH}/engines/ ./engines/
COPY dist/docker/${TARGETARCH}/public/ ./public/
RUN chmod +x ./encbackup-server ./engines/*

ENV TRIM_PKGVAR=/data \
    HOST=0.0.0.0 \
    PORT=5175

VOLUME /data
EXPOSE 5175

USER backup
ENTRYPOINT ["/app/encbackup-server"]
