# 量子密备（BackVault）

[![CI](https://github.com/cbb199318/backvault/actions/workflows/ci.yml/badge.svg)](https://github.com/cbb199318/backvault/actions/workflows/ci.yml)
[![Docker](https://github.com/cbb199318/backvault/actions/workflows/docker.yml/badge.svg)](https://github.com/cbb199318/backvault/actions/workflows/docker.yml)

基于 [restic](https://restic.net/) 的**飞牛（fnOS）加密备份应用**。向导式创建备份任务，定时加密备份到**本机或外接硬盘、SMB / SFTP 共享、WebDAV、天翼云盘 / 115 网盘**，支持可视化浏览快照与精确还原。

> 一款为 NAS 打造的自托管、端到端加密的备份与还原工具。数据在本地用 restic 加密后再上传云端，云端只存放密文。

## 功能特性

- 🔐 **加密备份**：restic 仓库，密码随机生成，数据先加密后上传，云端无明文
- ☁️ **多目的地**：本机 / 外接硬盘（restic 原生 local）、SMB 共享、SFTP、WebDAV、天翼云盘 / 115 网盘，再加一个「自定义 rclone 远端」把 rclone 支持的所有存储都打开，一份任务一个目的地，3-2-1 随便搭
- 💾 **本地仓库可带走**：仓库就是普通目录，拔下硬盘插到任何机器，`restic -r <目录> snapshots` 就能直接打开还原，不依赖本应用
- 🗂 **多存储空间**：自动识别 /vol1 ~ /vol9 上的家目录；某个卷不可访问时，设置页会写明原因，而不是让目录凭空消失
- 🗓 **定时调度**：内置调度器，按「每 N 天 / 每周 / 每日」周期自动备份
- 📊 **进度可视化**：备份任务卡片内嵌进度条（开始时间、已处理数据量），无需依赖 restic 原生日志
- 🧾 **日志精简视图**：restic 海量后台日志解析为关键节点时间轴 + 一行结果
- 🕐 **快照时间线**：可视化浏览历史快照，含相邻快照差异徽章（新增/修改/删除）
- ♻️ **精确还原**：五步向导（选任务 → 选快照 → 选文件 → 选目的地 → 冲突策略），文件树逐层下钻、目录整选
- 📁 **挂载浏览历史版本**：`restic mount` 只读挂载，历史快照变成普通目录，用文件管理器 / SMB / 命令行直接翻，找单个文件不必整份还原
- 🔔 **备份结果通知**：邮件、企业微信 / 钉钉 / 飞书群机器人、自定义 Webhook；成功 / 部分成功 / 失败分开推，失败消息带「下一步做什么」
- 🩺 **仓库完整性体检**：`restic check` 核对索引与数据包是否对得上，手动 + 每 7 天自动，坏了会报警
- 🧭 **诊断日志**：记录每次界面操作与接口结果（谁、什么路径、什么错误），设置页可直接看、一键导出诊断包；遇到「看不到某个目录」时，授权清单、存储空间探测结论、ACL 是否放行都摊在一份报告里
- 🔓 **易用模式（可选不设密码）**：不用记密码，换台电脑装上 restic 加 `--insecure-no-password` 就能直接读；数据仍然是加密的，只是钥匙不带口令
- 🧯 **灾备恢复包**：一键导出 `恢复说明.txt` + `restore.sh` / `restore.cmd`，NAS 崩了、换机器了，照着文件用 restic 就能把文件取回来，不需要飞牛也不需要本应用
- 🖥️ **双端适配**：桌面左侧导航 + 任务卡片；手机顶部 Tab + 底部抽屉
- 📦 **双形态部署**：fnOS fpk 应用包 + Docker 镜像

## 备份目的地

向导第二步选目的地，六类任选：

| 类型 | 走什么 | 典型场景 |
|---|---|---|
| 本机 / 外接硬盘 | restic `local` 后端，仓库就是一个目录 | 3-2-1 里的「本地第二份」；移动硬盘冷备 |
| SMB 共享 | rclone `smb` | 家里已有的 Windows 共享、NAS 共享、路由器挂的 U 盘 |
| SFTP | rclone `sftp` | 另一台 Linux / NAS，走 SSH 免密或密码 |
| WebDAV | rclone `webdav` | 群晖 / 极空间 / Nextcloud / 坚果云 等直连 |
| 天翼云盘 / 115 | rclone `webdav`（经 OpenList 中转） | 云端异地一份，防本地全灭 |
| 自定义 rclone 远端 | rclone，配置段由你自己粘贴 | OneDrive、Google Drive、Backblaze B2、S3 兼容存储（R2 / MinIO / 腾讯云 COS）……rclone 认的都能接 |

保存前都会先验一次：本机目录真的写一个探针文件（不是只看权限位），SMB / SFTP / 自定义远端会临时写一个远端跑 `rclone lsd` 真连一次，测完即删。

**本地仓库的几条注意**

- restic 会在目录里放 `locks/`。同一块盘不要同时给两台机器当仓库：本机文件系统的锁可靠，网络共享上的锁不可靠
- 备份进程被强杀后可能留下过期锁（表现为「仓库已被锁定」），在任意机器上 `restic -r <目录> unlock` 即可，不影响快照
- 外接盘推荐 ext4 / btrfs / APFS 这类带权限位的本地文件系统；exFAT 能写，但还原出来的属主信息会丢
- 云存储挂载点（FUSE）只出现在目录选择器里，标着「云存储 · 只读」：可以当备份来源，不允许当仓库目标——restic 直接写 FUSE 会卡死

## 各家网盘怎么接

| 网盘 | 接法 | 说明 |
|---|---|---|
| 天翼云盘 | OpenList → WebDAV | 应用里直接选「天翼云盘」，填 OpenList 地址与账号 |
| 115 网盘 | OpenList → WebDAV | 同上；115 经 OpenList 写入偶发 405，应用会给出可操作提示 |
| 百度网盘 / 阿里云盘 | OpenList → WebDAV | 同上；列表里的品牌标识按目录名自动识别，也可手动指定 |
| 群晖 / 极空间 / Nextcloud / 坚果云 | WebDAV 直连 | 填服务器地址 + 账号密码，保存前会真连一次 |
| OneDrive / Google Drive / Backblaze B2 / S3 兼容 / FTP / WebDAV 变种 | 自定义 rclone 远端 | 在任意机器上 `rclone config` 生成配置段，粘进应用 |
| 任意 Linux / NAS | SFTP | 密码或私钥二选一，私钥填应用能读到的绝对路径 |
| Windows 共享 / 路由器 U 盘 | SMB | 需要共享名与账号 |
| 移动硬盘 / 本机盘 | 本机 / 外接硬盘 | 仓库就是普通目录，拔盘后可用 restic 直接打开 |

### 走 OpenList 中转

OpenList（AList 的活跃分支）把天翼、115、百度、阿里云盘统一暴露成一个 WebDAV 接口，应用再通过 WebDAV 连它：

1. 在飞牛的应用中心装 OpenList（或任意一台常开的机器上跑），登录后台，把网盘逐个授权挂上
2. OpenList 默认监听 `5244`，WebDAV 地址形如 `http://192.168.31.x:5244/dav`
3. 应用里「添加备份目的地 → WebDAV」，地址填上面那个，账号密码用 OpenList 的
4. OpenList 会把每个挂载点暴露成顶层目录，所以云端目录选 `115/飞牛加密备份` 这样带网盘名的一级路径

> 这条路的数据要过 OpenList 转一手。仓库本身仍是 restic 端到端加密的，OpenList 只看到密文，但 OpenList 的账号密码等于这把钥匙的钥匙，别用弱密码。

### 自定义 rclone 远端

`rclone` 有 70 个后端，应用不可能为每一种都写一个表单，所以留了这个口子——**rclone 认的，这里就能接**：

1. 在任意装了 rclone 的机器上跑 `rclone config`，按向导配好一个远端（也可以直接编辑已有的 `rclone.conf`）
2. 把 `rclone.conf` 里 `[远端名]` 那一整段复制出来，例如：

   ```ini
   [my-s3]
   type = s3
   provider = Cloudflare
   access_key_id = xxxx
   secret_access_key = xxxx
   endpoint = https://xxxx.r2.cloudflarestorage.com
   ```

3. 应用里「添加备份目的地 → 自定义 rclone 地址」，把这段粘进去，填远端内的路径（如 `backup/restic`），点「测试连接」确认能列目录，保存

几个要点：

- **密码必须是密文**：rclone 的 `pass` 字段存的是 `rclone obscure` 之后的字符串，写明文会在备份时失败。弹窗里有个「密码是明文？」输入框，填明文点「转成密文」，会自动替换配置段里的 `pass` 行
- **配置段不回显**：保存后编辑这个目的地时文本框是空的（里面有 token，不给浏览器）。留空即沿用已保存的配置，只有要换账号时才重新粘贴
- **无浏览器的授权类网盘**（Google Drive、OneDrive 等）需要在有浏览器的机器上完成 OAuth，再把生成的段落复制过来；token 过期后同样要回去重新授权
- 段名会原样保留（`my-s3`），撞名或含中文时自动改成 `cus-xxxxxx`；删除该目的地时，只属于它的段落会一起清掉

## 与飞牛官方备份怎么配合

飞牛自带的备份功能解决的是「顺手」：插上外接盘点一下、把相册同步到百度或阿里云盘，开箱即用。它不解决的问题是**加密**和**换地方**——官方备份写到云盘上的是明文原件，而且目的地只在几家固定合作方里选。

两者的分工建议是：

| | 飞牛官方备份 | 量子密备 |
|---|---|---|
| 目标 | 日常顺手、给家人用 | 抗勒索、抗误删、抗整机丢失 |
| 加密 | 无（云端是明文原件） | restic 端到端加密，云端只有密文 |
| 目的地 | 外接盘、百度、阿里等固定几家 | 本机 / 外接盘 / SMB / SFTP / WebDAV / 天翼 / 115 / 任意 rclone 远端 |
| 历史版本 | 覆盖式同步为主 | 快照式，可回滚到任意一次备份的任意文件 |
| 恢复 | 必须用飞牛 | 任意机器装 restic 就能打开，不依赖飞牛 |

**推荐组合**：

1. 官方备份继续管「相册、文档随手同步到云盘」——这部分要的是方便，不是可回滚
2. 量子密备管「重要目录每天一份加密快照」，目的地挑一个和官方备份不重合的地方（比如官方走百度，这里走 115 或另一块外接盘）
3. 定期在**另一台**机器上演练一次恢复：拷出仓库目录（或装上 restic 连上 WebDAV / SFTP），`restic snapshots` 能列出快照、`restic restore` 能还原，这份备份才算真的存在

也就是说：官方备份是「同步」，量子密备是「快照 + 加密 + 可脱离飞牛恢复」。两者不冲突，也不要互相替代——同一份数据被同一个错误同时毁掉两次，是备份最常见的死法。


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
- **诊断日志不含密码**：日志在写入前就对 `password / token / secret / cookie / key` 类字段和 URL 里的 `user:pass@` 做替换，请求体（含仓库密码、WebDAV 密码、rclone 配置）从不记录。导出包里会有目录路径、账号名、任务与仓库名称——这些是定位问题必需的，分享前请自行判断

## 赞赏

这个项目是业余时间写的，不收费、没有广告，也没有需要付费解锁的功能。如果它帮你保住了数据、省下了折腾的时间，可以用微信扫码请我喝杯咖啡——完全自愿，不打赏也一样能一直用。

<img src="docs/donate/wechat.png" alt="微信赞赏码" width="240">

（这是微信赞赏码，扫码直接赞赏，不用加好友。）

## License

[MIT](./LICENSE)
