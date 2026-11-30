# 量子密备（BackVault）

[![CI](https://github.com/cbb199318/backvault/actions/workflows/ci.yml/badge.svg)](https://github.com/cbb199318/backvault/actions/workflows/ci.yml)
[![Docker](https://github.com/cbb199318/backvault/actions/workflows/docker.yml/badge.svg)](https://github.com/cbb199318/backvault/actions/workflows/docker.yml)

基于 [restic](https://restic.net/) 的**飞牛（fnOS）加密备份应用**。向导式创建备份任务，定时加密备份到**本机或外接硬盘、SMB / SFTP 共享、WebDAV、天翼云盘 / 115 网盘**，支持可视化浏览快照与精确还原。

> 一款为 NAS 打造的自托管、端到端加密的备份与还原工具。数据在本地用 restic 加密后再上传云端，云端只存放密文。

## 功能特性

- 🔐 **加密备份**：restic 仓库，密码随机生成，数据先加密后上传，云端无明文
- ☁️ **多目的地**：本机 / 外接硬盘（restic 原生 local）、SMB 共享、SFTP、WebDAV、天翼云盘 / 115 网盘，一份任务一个目的地，3-2-1 随便搭
- 💾 **本地仓库可带走**：仓库就是普通目录，拔下硬盘插到任何机器，`restic -r <目录> snapshots` 就能直接打开还原，不依赖本应用
- 🗂 **多存储空间**：自动识别 /vol1 ~ /vol9 上的家目录；某个卷不可访问时，设置页会写明原因，而不是让目录凭空消失
- 🗓 **定时调度**：内置调度器，按「每 N 天 / 每周 / 每日」周期自动备份
- 📊 **进度可视化**：备份任务卡片内嵌进度条（开始时间、已处理数据量），无需依赖 restic 原生日志
- 🧾 **日志精简视图**：restic 海量后台日志解析为关键节点时间轴 + 一行结果
- 🕐 **快照时间线**：可视化浏览历史快照，含相邻快照差异徽章（新增/修改/删除）
- ♻️ **精确还原**：五步向导（选任务 → 选快照 → 选文件 → 选目的地 → 冲突策略），文件树逐层下钻、目录整选
- 🖥️ **双端适配**：桌面左侧导航 + 任务卡片；手机顶部 Tab + 底部抽屉
- 📦 **双形态部署**：fnOS fpk 应用包 + Docker 镜像

## 备份目的地

向导第二步选目的地，五类任选：

| 类型 | 走什么 | 典型场景 |
|---|---|---|
| 本机 / 外接硬盘 | restic `local` 后端，仓库就是一个目录 | 3-2-1 里的「本地第二份」；移动硬盘冷备 |
| SMB 共享 | rclone `smb` | 家里已有的 Windows 共享、NAS 共享、路由器挂的 U 盘 |
| SFTP | rclone `sftp` | 另一台 Linux / NAS，走 SSH 免密或密码 |
| WebDAV | rclone `webdav` | 群晖 / 极空间 / Nextcloud / 坚果云 等直连 |
| 天翼云盘 / 115 | rclone `webdav`（经 OpenList 中转） | 云端异地一份，防本地全灭 |

保存前都会先验一次：本机目录真的写一个探针文件（不是只看权限位），SMB / SFTP 会临时写一个远端跑 `rclone lsd` 真连一次，测完即删。

**本地仓库的几条注意**

- restic 会在目录里放 `locks/`。同一块盘不要同时给两台机器当仓库：本机文件系统的锁可靠，网络共享上的锁不可靠
- 备份进程被强杀后可能留下过期锁（表现为「仓库已被锁定」），在任意机器上 `restic -r <目录> unlock` 即可，不影响快照
- 外接盘推荐 ext4 / btrfs / APFS 这类带权限位的本地文件系统；exFAT 能写，但还原出来的属主信息会丢
- 云存储挂载点（FUSE）只出现在目录选择器里，标着「云存储 · 只读」：可以当备份来源，不允许当仓库目标——restic 直接写 FUSE 会卡死

## 界面预览

### 备份任务

![备份任务列表](design/screenshots/01-backup-tasks.png)

向导式创建备份任务，任务卡片内嵌来源 → 目标流向与调度信息：

![创建备份任务](design/screenshots/02-create-task.png)

### 还原

还原历史列表，每条记录展示快照 / 目标 / 时间 / 结果：

![还原历史](design/screenshots/03-restore.png)

五步还原向导（选任务 → 选快照 → 选文件 → 选目的地 → 冲突策略）：

![新建还原向导](design/screenshots/04-restore-wizard.png)

## 技术栈

| 层 | 技术 |
|---|---|
| 后端 | Go（标准库 + `net/http`），Unix Socket 走 fnOS 统一网关 |
| 前端 | Vue 3 + Vite（无 UI 框架，纯手写组件） |
| 备份引擎 | restic 0.18 + rclone（stdio 后端） |
| 打包 | fnpack（fpk）+ Docker |

## 目录结构

```
encbackup-app/
├── backend/            # Go 后端（main.go，单文件）
│   ├── main.go
│   └── go.mod
├── frontend/           # Vue 3 前端
│   └── src/App.vue     # 主组件（含全部页面逻辑）
├── encbackup/          # fpk 应用包布局
│   ├── app/server/     # 后端二进制 + engines（restic/rclone）+ public（前端产物）
│   ├── cmd/main        # 生命周期脚本（start/stop/status）
│   ├── config/         # privilege / resource
│   ├── manifest        # 应用元信息
│   └── wizard/         # 安装向导（占位）
├── scripts/            # 工具脚本（gen_icons.py）
├── design/             # UI 设计预览 HTML（方案稿）
├── mock-*.html         # 交互 mock 预览
├── build.sh            # 一键构建脚本
├── Dockerfile          # Docker 镜像
└── docker-compose.yml  # Docker Compose 示例
```

## 快速开始

### 方式一：Docker 部署（推荐，跨平台）

```bash
# 1. 准备备份源目录，例如 ./backup-src
mkdir -p backup-src data

# 2. 修改 docker-compose.yml 里的 AUTH_PASS 为强密码

# 3. 启动：默认拉 GHCR 上的多架构镜像（linux/amd64 / linux/arm64 自动匹配宿主）
docker compose up -d

# 4. 浏览器访问 http://主机IP:5175，用 AUTH_USER/AUTH_PASS 登录
```

不想用 compose，也可以直接拉镜像跑（`ghcr.io/cbb199318/backvault:latest`，公开可拉，无需登录）：

```bash
docker run -d --name backvault \
  -p 5175:5175 \
  -e AUTH_USER=admin -e AUTH_PASS='换成你的强密码' \
  -v /要备份的目录:/src:ro \
  -v ./data:/data \
  ghcr.io/cbb199318/backvault:latest
```

> 镜像同时提供 `linux/amd64` 与 `linux/arm64`，`docker pull` 会自动挑对应架构。
> `latest` 跟随 master；打 tag 发版时会额外推出版本号标签（如 `:0.5.4`），需要锁版本时用版本号。

想自己构建镜像（离线环境 / 改过代码）：

```bash
./build.sh docker        # 组装 dist/docker/amd64 并本地构建 backvault:latest
docker compose up -d --build   # 记得把 compose 里的 image 改回 backvault:latest
```

### 方式二：fnOS fpk 应用包

> **免构建安装**：到 [Releases](https://github.com/cbb199318/backvault/releases) 下载对应架构的 fpk
> （x86_64 选 `-x86`，ARM64 选 `-arm`），在飞牛应用中心「手动安装」上传即可。
> 注意 `appcenter-cli install-fpk` 不支持原地升级，升级请走应用中心界面。
> 下面是自行构建的步骤。

```bash
# 1. 下载 restic / rclone 的 linux/amd64 二进制到 /tmp/encbin/
mkdir -p /tmp/encbin
#    restic:  https://github.com/restic/restic/releases
#    rclone:  https://github.com/rclone/rclone/releases
cp restic rclone /tmp/encbin/

# 2. 一键构建（前端 → Go 后端 → 组装 → fnpack 打包）
./build.sh

# 3. 产物 encbackup.fpk，在飞牛应用中心安装
```

> 构建需要：Node.js、Go、`fnpack` 工具（`../tools/fnpack`，或自行安装）。

### 本地开发

```bash
# 前端
cd frontend && npm install && npm run dev

# 后端（默认 Unix Socket 模式；本地调试可用 HOST/PORT 走 TCP）
cd backend && go run .
```

后端环境变量：

| 变量 | 默认 | 说明 |
|---|---|---|
| `HOST` / `PORT` | `0.0.0.0` / `5175` | TCP 监听（Docker 模式） |
| `TRIM_PKGVAR` | `./var` | 数据目录（config.json、日志、缓存） |
| `TRIM_APPDEST` | `.` | 应用安装目录 |
| `USER_ROOT` | `/vol1/1000` | Web 界面「我的文件」根目录 |
| `AUTH_USER` / `AUTH_PASS` | 空 | 非空时启用 HTTP Basic Auth |
| `ENGINES_DIR` | — | restic/rclone 二进制目录（Docker 用） |

## 架构说明

```
┌─────────────┐     ┌──────────────────┐     ┌──────────────┐
│   Web UI    │────▶│  Go 后端（网关）  │────▶│  restic CLI  │
│  (Vue 3)    │     │  net/http + Unix │     │  (stdio→rclone)│
└─────────────┘     │  Socket          │     └──────┬───────┘
                    └──────────────────┘            │
                                                    ▼
                                          rclone（WebDAV）
                                                    │
                                                    ▼
                                          天翼 / 115 / OpenList
```

- **加密链路**：restic 本地加密 → rclone stdio 后端 → WebDAV → 云盘。云盘只存密文。
- **调度**：后端内置定时器，备份任务按 cron 周期触发，进度经 restic JSON 输出解析。
- **还原**：浏览快照 → 浏览文件树（逐层下钻）→ 指定原位置或新路径 → 冲突策略 → 执行。

## 在线更新

飞牛应用商店审核周期较长，0.4.4 起应用内置在线更新通道：商店负责首次安装和需要改启动脚本/权限的大版本，其余版本走 GitHub Releases。

- **用户侧**：侧栏「检查更新」或顶部横幅 → 查看合并后的更新日志 → 立即更新。应用重启约 5 秒后页面自动刷新。
- **跨版本**：每次下载最新完整包；数据结构变化由 [backend/migrate.go](backend/migrate.go) 在启动时按顺序迁移，落后多少个版本都一步直达。
- **存放位置**：新版本解压到 `TRIM_PKGVAR/overlay/<版本>/`，[cmd/main](encbackup/cmd/main) 启动时若它比商店版本新就优先使用；商店升到同版本或更高后自动清除。
- **安全**：`latest.json` 用 ed25519 签名，公钥在 [backend/update_pubkey.go](backend/update_pubkey.go)，安装包 sha256 写在已签名的清单里，镜像站无法篡改。
- **回滚**：新版本启动后 15 秒内未转正（崩溃/断电）会自动切回上一个版本并还原配置；界面也可手动「恢复为商店版本」。
- **拦截**：清单里的 `min_from` / `min_store_version` 让过旧或需要新启动脚本的安装提示用户去商店更新。

发布流程：

```bash
# 首次：生成签名密钥（私钥在 ~/.config/encbackup/，务必离线备份，丢失后已装版本将收不到在线更新）
cd backend && go run ./cmd/updsign keygen

# 每次发布：先在 CHANGELOG.md 顶部写好新版本，再
./build.sh release
gh release create v0.4.5 dist/release/v0.4.5/* --latest
```

新增数据迁移时，只在 `migrations` 末尾追加、不要修改已发布的迁移；改了 `cmd/` 下的脚本或 `config/privilege` 时，发布时设置 `MIN_STORE=<该版本>`，让老商店版本的用户先走商店升级。

## 安全说明

- 仓库密码随机生成，仅存于本地数据目录（`TRIM_PKGVAR/config.json`），不上传云端
- 云盘 WebDAV 凭证仅存于本地 `rclone.conf`
- 请勿将本地数据目录（`data/`、`backup-*/`）提交到版本库或泄露，其中含真实凭据

## License

[MIT](./LICENSE)
