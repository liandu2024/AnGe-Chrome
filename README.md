<div align="center">
  <img src="./internal/web/brand/logo.svg" alt="AnGe-Chrome Logo" height="56" />
  <h1>AnGe-Chrome</h1>
  <p><strong>零内存休眠 · 多用户隔离的自托管云端浏览器按需网关与真浏览器诊断服务</strong></p>
  <p>
    <a href="https://github.com/liandu2024/AnGe-Chrome/releases"><code>v0.4.8</code></a>
    &nbsp;·&nbsp;
    <code>Go 1.24 Pure Stdlib</code>
    &nbsp;·&nbsp;
    <a href="https://github.com/liandu2024/AnGe-Chrome"><code>GHCR Multi-Arch (linux/amd64 | linux/arm64)</code></a>
    &nbsp;·&nbsp;
    <a href="./LICENSE"><code>MIT License</code></a>
  </p>
</div>

**AnGe-Chrome (`v0.4.8`)** 是基于 Go 标准库编写的云端浏览器按需网关、真实 Chrome 排错诊断与容器生命周期管理服务。

网关纯 Go 静态二进制约 `10 MB`（`go.mod` 无任何第三方 `require` 依赖，内嵌原生 ESM 管理前端，无 Node/npm 构建环节，待机常驻内存 `< 25 MB`），官方多架构容器镜像已直接预打包 4 套免费商用开源中文字体（`HarmonyOS Sans SC`、`MiSans`、`Noto Serif CJK SC`、`Inter`），开箱即用无需单独下载。服务直接编排上游官方 `lscr.io/linuxserver/chrome`（或 `chromium`）容器，不修改浏览器内核与 Selkies 串流引擎；外部系统（如 `AnGe-Panel`、`Open-Box` 路由器代理面板、巡检脚本或其他自托管服务）可通过按命名空间隔离的 HTTP JSON API 接入。

> **官方推荐联动 — [AnGe-Panel](https://panel.angeworld.cc)（[官网](https://panel.angeworld.cc) · [GitHub](https://github.com/liandu2024/AnGe-Panel)）**
>
> 颜值+体验双天花板的网站书签收藏导航系统，原生支持一键免密唤起 AnGe-Chrome 云浏览器。在 AnGe-Chrome 后台签发一枚 `AnGe-Panel` 模板密钥并填入面板后台，即可直接从书签卡片按应用窗口无栏模式或完整浏览器模式按需唤醒独立云端工作区。

---

## 界面预览

<p align="center">
  <img src="./docs/screenshots/overview.png" alt="概览控制台与多用户隔离动态容器池（浅色主题）" width="100%" />
  <br />
  <sub>概览控制台与多用户隔离动态容器池（浅色主题）</sub>
</p>

<table>
  <tr>
    <td width="50%" align="center" valign="top">
      <img src="./docs/screenshots/settings-dark.png" alt="基础设置、全局圆角与四种无栏沉浸模式（深色主题）" width="100%" />
      <br />
      <sub>基础设置、全局圆角与四种无栏沉浸模式（深色主题）</sub>
    </td>
    <td width="50%" align="center" valign="top">
      <img src="./docs/screenshots/keys.png" alt="多 API 密钥管理与按应用独立策略覆盖" width="100%" />
      <br />
      <sub>多 API 密钥管理与按应用独立策略覆盖</sub>
    </td>
  </tr>
  <tr>
    <td width="50%" align="center" valign="top">
      <img src="./docs/screenshots/fonts.png" alt="开箱即用的内置开源中文字体、自备字体上传与悬浮滚动条" width="100%" />
      <br />
      <sub>开箱即用的内置开源中文字体、自备字体上传与悬浮滚动条</sub>
    </td>
    <td width="50%" align="center" valign="top">
      <img src="./docs/screenshots/updates.png" alt="关于与双轨更新中心（云端 Chrome 自动更新 + 网关升级）" width="100%" />
      <br />
      <sub>关于与双轨更新中心（云端 Chrome 自动更新 + 网关升级）</sub>
    </td>
  </tr>
</table>

---

## 一、核心功能

### 1. 多应用 / 多用户隔离动态容器池

- **两级隔离工作区**：默认启用动态容器池（`ANGE_CHROME_POOL_ENABLED=true`），按 `API Key 命名空间 (namespace) + 用户标识 (userId)` 派生受控容器 `ange-chrome-u-<slug>` 与独立持久化目录 `./data/users/<slug>/`，物理隔离不同应用与不同用户的 Chrome Profile、Cookie、LocalStorage、扩展数据及登录态。
- **按需唤醒与零内存休眠**：所有浏览器容器仅接入内部桥接网络 `ange-chrome-net`，不向宿主机映射任何端口。无人访问超过闲置阈值（默认 `15m`，叠加移动端断线重连宽限期 `120s`；设为 `0` 可关闭自动休眠）后，网关先经 CDP `Browser.close` 刷盘再发送 `SIGTERM` 停止容器，停止后浏览器内存占用归零；下次访问时按需自动唤醒。
- **并发配额与按 API Key 策略覆盖**：支持在后台热调整最大并发运行容器数（`maxActiveBrowsers`，默认 `2`，范围 `1..16`），并支持为每枚 API Key（命名空间）独立覆盖默认界面模式、无栏方式、单页签模式、新页签媒体策略、桌面通知、滚动条样式、跨源嵌入白名单（`frameAncestors`）、Google 账号同步与扩展启用列表。

### 2. 多模式沉浸浏览体验

- **四种无栏沉浸方式 + 标准带栏模式**：除保留完整原生地址栏与标签栏的标准模式（`standard`）外，沉浸无栏模式（`immersive`）提供四种实现方式：
  - `app`（应用窗口，默认推荐）：通过容器内受令牌保护的启动器以原生 `--app` 窗口打开目标页，隐藏浏览器顶栏且不裁切网页可视区域，配套顶部收起式轻量多页签切换壳；
  - `crop`（顶部裁切）：在前端宿主壳层隐藏远端顶栏区域；
  - `fullscreen`（全屏模式）：以 `--start-fullscreen` 运行页面视口；
  - `kiosk`（Kiosk 模式）：以 `--kiosk` 单窗口全屏锁定运行。
- **新页签媒体策略与移动端适配**：支持配置后台新开页签音视频策略（默认 `pause` 自动暂停非当前激活的新开页签媒体播放，或设为 `autoplay` 允许自动播放），并支持移动端视口与触控自动适配（`mobileAutoAdapt`）。
- **单页签模式与标准模式热切换**：支持全局或按 API Key 开启严格单页签模式（`singleTabMode`，默认关闭），通过页面 DOM/JS 与 Browser 级 CDP 双层拦截将链接跳转和弹窗收敛在唯一页签内完成；从沉浸无栏切换回标准带栏模式时自动恢复原生窗口与地址栏。
- **局域网明文 HTTP 与 WebKit 音视频降级**：在局域网明文 HTTP 源或 WebKit/iOS Safari 等非安全上下文环境下，自动启用 Selkies JPEG 视频流与 `AudioBufferSourceNode` 音频回退播放，无需强制配置受信任 HTTPS 证书即可正常浏览。

### 3. 内建管理控制台（`/admin`）

- **独立管理平面与零 CLI 初始化**：`/admin` 与 `/admin/api/*` 仅接受独立 HMAC 子密钥签名的 `ange_chrome_admin_sid` Cookie（`Path=/admin`），拒绝任何 Bearer API Key 与普通桌面会话 `ange_chrome_sid` 访问；所有管理写请求都要求 `X-AnGe-Admin: 1` 头，并在提供 `Origin` 或 `Referer` 时校验来源主机和端口。首次部署无需命令行预生成哈希，打开 `/admin` 即可通过初始化向导设置管理员口令。新设或修改口令时，长度须为 8–128 个 Unicode 码点。
- **界面定制与多语言**：支持跟随系统 / 简体中文 / 繁體中文 / English 三语词典切换、浅色 / 深色 / 跟随系统主题切换，以及 `0px–28px` 全局界面圆角比例调节。
- **多 API Key 鉴权与本地封存**：支持签发最多 50 枚具名 `agc_*` 密钥，按四项精细权限范围（`browser:read`、`browser:launch`、`browser:control`、`browser:probe`）独立授权，内置 `AnGe-Panel 全权`、`Open-Box 排错` 与 `自定义` 模板（未指定权限的历史存量密钥默认保持全部 4 项权限兼容）。密钥明文使用 `/data/seal.key` 派生的 AES-256-GCM 密钥并以 `KeyID` 作为 AAD 本地加密封存；列表接口仅返回脱敏掩码，管理员点击小眼睛查看明文时受独立速率限制（20 次/分钟）、强制写入 `KEY_REVEAL` 审计记录，并在 30 秒后自动恢复遮蔽。
- **真浏览器排错实验室与安全审计**：内置可视化排错工作台（对应开放接口 `POST /api/v1/probe`），可在无 Cookie 隔离 `BrowserContext` 中按可选 `proxyServer` 测试目标 URL，采集最终重定向 URL、HTTP 状态码、远端 IP、标题与正文摘要、失败子资源、Console 报错与 PNG 网页截图，或通过 `keepTab: true` 签发 30 秒一次性 `launchPath`（`/launch?ticket=...`）转交远程 Chrome 桌面人工处理验证码；内置 500 条定长环形审计日志。

### 4. 通用 Chrome 插件、预置开源字体与滚动条管理

- **通用插件管理**：内置 AdGuard 广告拦截预设，支持输入 32 位扩展 ID 或 Chrome 应用商店链接添加扩展，通过 Chrome 官方 `ExtensionInstallForcelist` 托管策略实时下发至 `/chrome-policy`；支持将独立主工作区已配置好的扩展状态自动快照为模板供新用户工作区初始化复用，并支持按 API Key 独立勾选启用的扩展。
- **预置开源中文字体与流式上传**：官方多架构镜像已直接预打包 5 套免费商用开源字体（`HarmonyOS Sans SC`、`MiSans`、`Noto Serif CJK SC`、`Inter`、`JetBrains Mono`），网关启动时通过固定 `32 KiB` 流式缓冲自动原子同步至共享字体卷 `builtin/` 目录（零 Go 二进制内存膨胀），并支持在后台流式上传自备版权字体文件（`.ttf` / `.otf` / `.ttc` / `.otc`，单文件上限 `128 MiB`，纯 Go 解析 SFNT/TTC `name`/`OS/2`/`post` 表识别中英文字体族名与等宽属性）。管理台支持独立选择中文、西文/数字和等宽兜底字体（西文留空跟随中文，等宽默认自动优先 `SF Mono` / `JetBrains Mono`）。容器内 `99-ange-fonts.conf` 仅配置 `sans-serif`、`system-ui`、`serif`、`monospace`、`ui-monospace` 通用字体族兜底链并校准中文 `500` 字重至常规字重，不覆盖网页显式声明的 `font-family` 与 `@font-face`。
- **滚动条样式**：支持通过 `--enable-features=OverlayScrollbar` 启用非侵入式悬浮滚动条（`overlay`，默认，不挤压视口宽度）与经典常驻滚动条（`classic`），可全局设置或按 API Key 独立覆盖。

### 5. 关于与双轨更新中心（`/admin#/about?updates`）

- **云端 Chrome 浏览器更新**：在「关于 → 更新」页签（`/admin#/about?updates`）中，网关通过纯 Go OCI Registry v2 客户端直接查询远端 `lscr.io/linuxserver/chrome` 多架构摘要与完整镜像构建版本号（含 `-ls` 构建后缀，无需预先拉取大镜像）。支持后台一键拉取镜像、配置每日/每周低峰时段自动检查更新，以及可选自动清理未被任何容器引用的无标签旧镜像（`force=false`）。更新完成后仅平滑重建休眠态与零连接空闲容器，当前存在活跃连接的用户会话不受中断，待其断开休眠后下次唤醒自动切换至新镜像；当前已是最新版本时，前后端双重拦截重复拉取。
- **AnGe-Chrome 网关更新**：后台自动比对当前网关版本与 GitHub Releases 最新版本，并提供宿主机升级命令一键复制；配合宿主机 `scripts/upgrade.sh` 可手动平滑更新 `gateway` 与 `socket-proxy`（完整保留 `.env`、`./data/*` 与运行中的浏览器容器），或注册 `systemd timer` / `/etc/cron.d` 定时自动升级。新版网关启动时会自动将二进制内嵌的 `10-clean-chrome-locks.sh`、`20-chrome-keepalive.sh` 与镜像内置开源字体原子同步至对应数据卷。

### 6. 零重启工作区代理桥、CDP 脱敏遥测与双模受控嵌入

- **零重启工作区代理桥（`proxybridge`）**：通过 `PUT / DELETE /api/v1/workspaces/proxy` 为指定命名空间绑定或热切换 `socks5` / `http` 上游代理（默认放行所有合法代理地址，支持 `verifyOnly` 连通性预检）。网关在本地维护免密 SOCKS5 代理桥并同步写入 Chrome Managed Policy（同时关闭 QUIC 与非代理 WebRTC UDP），切换或解绑时即时切断存量在途连接，无需重启浏览器容器，租约到期或工作区休眠后自动回收。
- **Browser 级多 Target 脱敏 CDP 遥测与清痕重置**：通过 `GET /api/v1/workspaces/telemetry`（支持快照与 `stream=1` 节流 SSE 流）跨 `page`、跨源 `iframe` 及各类 `Worker` 聚合脱敏域名访问与失败统计（剥离账密、Query、Cookie 与请求体，环形上限 `200` 域名）；配套 `/telemetry/clear`、`/reload`（硬刷新 / 前进 / 后退）及 `/reset`（清空 Cookie/缓存/站点存储、解绑代理并休眠）。
- **双模受控嵌入与反代兼容**：支持跨源受控 `<iframe>`（`AppPolicy.frameAncestors` 动态下发 CSP 与 CHIPS `Partitioned` Cookie）以及同源零拷贝子路径反代（`X-AnGe-Embed-*` HMAC-SHA256 验签、`<base>` 与子路径重写垫片、排错轻量流档位）；管理后台支持受信任反代 `X-Forwarded-Host` 与非标端口 CSRF 校验，API 密钥页接入地址自动跟随当前浏览器地址栏。

---

## 二、安全架构基线

- **纯标准库与最小只读容器**：网关基于 `go 1.24` 纯标准库静态编译（`CGO_ENABLED=0`，原生交叉编译支持 `linux/amd64` 与 `linux/arm64`），运行于 `FROM scratch`，以 `65534:65534`（`nobody`）、`read_only: true`、`cap_drop: [ALL]`、`no-new-privileges:true`、`mem_limit: 96m` 运行。
- **Unix Socket 物理隔离与最小正则白名单**：网关不直接挂载 `/var/run/docker.sock`，而是通过 `ghcr.io/wollomatic/socket-proxy:1`（`network_mode: "none"` + `64KB` `noexec,nosuid,nodev` 私有 `tmpfs` Unix Socket）访问受控接口。`socket-proxy` 正则白名单仅放行：
  - `GET`：`/_ping`、容器列表与受控容器 `ange-chrome-gateway` / `ange-chrome-browser` / `ange-chrome-u-[a-z0-9-]+` 状态查询、本地镜像列表与镜像元数据查询；
  - `POST`：创建用户浏览器容器、受控浏览器容器 `start` / `stop`、以及 `images/create` 镜像拉取；
  - `DELETE`：仅限 `ange-chrome-u-[a-z0-9-]+` 容器回收，以及按 `sha256` 摘要且 `force=false` 的未引用旧镜像清理；
  - 代理规则不包含 `exec`、`attach`、`volumes`、`networks`。网关 Docker 客户端在创建容器前校验名称符合 `^ange-chrome-u-[a-z0-9-]+$`，删除镜像时固定使用 `force=false`。Compose 中的代理正则允许省略查询参数，不能单独保证创建请求包含受控名称。
- **调试端口阻断与反 SSRF 校验**：浏览器容器串流端口与 CDP 调试端口不对宿主机暴露，且网关反代层对 `/json*`、`/devtools*` 直接返回 `403 Forbidden`。所有外部传入的目标 URL 与 `proxyServer` 均经过协议限制、非标准 IP 编码拦截与云厂商链路本地元数据网段（`169.254.0.0/16`、`fe80::/10`、`fd00:ec2::254` 等）永久拦截；已鉴权 API Key 可自由指定合法的 `socks5`/`http` 动态上游 `proxyServer`，无需配置白名单。
- **上游桌面权限锁定**：默认对浏览器容器注入 `DISABLE_SUDO=true`、`DISABLE_TERMINALS=true`、`DISABLE_OPEN_TOOLS=true`、`HARDEN_KEYBINDS=true`、`NO_DECOR=true`、`SELKIES_ENABLE_SHARING=false`、`SELKIES_ENABLE_COLLAB=false`。

相关设计文档：
- `docs/admin-console-design.md` — 管理控制台（`/admin`）与持久化封存设计
- `docs/api.md` — 开放 REST API 规范与 `Open-Box` 排错联动示例
- `docs/design.md` — 早期主架构设计基线
- `docs/ange-panel-integration.md` — `AnGe-Panel` 对接协议说明
- `docs/decisions.md` — 架构决策记录

---

## 三、快速部署与升级

### 1. 一键脚本部署（推荐）

宿主机需预先安装 Docker Engine 与 Docker Compose v2 插件（在线单行方式需 `curl`，克隆源码方式需 `git`）。`scripts/install.sh` 会自动检查运行环境、探测 `/var/run/docker.sock` 所属组 GID、创建并设置 `${INSTALL_DIR}/deploy/data/{gateway,chrome-policy,fonts,users,browser-config}` 目录权限（网关使用 `65534:65534`，Linux 非 root 安装需能设置对应目录 ACL 或预先设置好所有权）、生成完整编排与 `0600` 权限 `.env`（默认 HTTP 开放 API 绑定 `127.0.0.1:8088`，内置自签 HTTPS 绑定 `0.0.0.0:8443`）、按需同步 `scripts/upgrade.sh` 并启动服务。

**方式一：免克隆单行在线部署（推荐）**

默认部署（HTTP 开放 API 仅绑定本机 `127.0.0.1:8088`，HTTPS 管理后台与桌面绑定 `0.0.0.0:8443`）：

```bash
curl -fsSL https://raw.githubusercontent.com/liandu2024/AnGe-Chrome/main/scripts/install.sh | sudo bash
```

自定义监听地址与端口（例如向局域网其他机器直接开放 HTTP 开放 API `0.0.0.0:8088` 与 HTTPS `0.0.0.0:8443`）：

```bash
curl -fsSL https://raw.githubusercontent.com/liandu2024/AnGe-Chrome/main/scripts/install.sh | sudo bash -s -- --http-bind 0.0.0.0:8088 --https-bind 0.0.0.0:8443
```

**方式二：克隆仓库部署（适合阅读源码或本地构建镜像）**

```bash
git clone https://github.com/liandu2024/AnGe-Chrome.git
cd AnGe-Chrome
chmod +x scripts/install.sh
sudo ./scripts/install.sh
```

指定安装目录并使用本地源码构建网关镜像：

```bash
sudo ./scripts/install.sh --dir /opt/ange-chrome --build
```

使用开源 Chromium 镜像并指定宿主机监听端口：

```bash
sudo ./scripts/install.sh --chromium --http-port 8088 --https-port 8443
```

部署完成后，打开终端输出的 `/admin` 地址即可初始化管理员口令并签发具名 API Key。已部署环境下也可再次执行 `install.sh` 传入 `--http-bind`、`--https-bind`、`--tls-hosts` 或 `--public-url` 增量更新监听配置（自动保留原有会话密钥与容器密码）。

### 2. 手动 Docker Compose 部署

步骤 1：克隆仓库、准备目录权限，并自动探测写入宿主机 `DOCKER_GID` 与随机 `UPSTREAM_BASIC_PASS`：

```bash
git clone https://github.com/liandu2024/AnGe-Chrome.git
cd AnGe-Chrome/deploy
cp .env.example .env
chmod 600 .env

# 自动将宿主机 docker.sock 真实 GID 与 24 字节随机密码写入 .env
DOCKER_SOCK_GID="$(stat -c '%g' /var/run/docker.sock)"
RANDOM_PASS="$(head -c 24 /dev/urandom | od -An -tx1 | tr -d ' \n')"
sed -i "s/^DOCKER_GID=.*/DOCKER_GID=${DOCKER_SOCK_GID}/" .env
sed -i "s/^UPSTREAM_BASIC_PASS=.*/UPSTREAM_BASIC_PASS=${RANDOM_PASS}/" .env

# 为无特权 gateway (UID 65534) 准备持久化状态、托管策略、共享字体与多用户工作区目录
mkdir -p ./data/gateway ./data/chrome-policy ./data/fonts/builtin ./data/fonts/custom ./data/users ./data/browser-config
sudo chown -R 65534:65534 ./data/gateway ./data/chrome-policy ./data/fonts
sudo chmod 700 ./data/gateway
sudo chmod 755 ./data/chrome-policy ./data/fonts ./data/fonts/builtin ./data/fonts/custom
```

如需调整监听地址或端口（`GATEWAY_BIND` / `GATEWAY_TLS_BIND`），可在此时编辑 `.env`；确认无误后执行步骤 2。

步骤 2：预拉取动态容器池所需的浏览器镜像并启动服务（不启动旧版单容器服务）：

```bash
sudo docker compose --profile legacy-single pull --policy missing browser
sudo docker compose up -d
```

### 3. 内置开源中文字体说明（开箱即用）

使用官方镜像（`ghcr.io/liandu2024/ange-chrome:latest`）或执行 `docker build` 构建时，`HarmonyOS Sans SC`、`MiSans`、`Noto Serif CJK SC` 与 `Inter` 四套免费商用开源中文字体已直接内置打包进镜像 `/builtin-fonts`，首次启动自动同步到 `./data/fonts/builtin/`，**无需再手动下载字体**。

`deploy/scripts/download-fonts.sh` 仅在无 Docker 直接裸机编译运行网关时作为可选离线补齐脚本保留：

```bash
# 仅在无 Docker 直接裸机运行编译后的网关二进制时按需执行：
./deploy/scripts/download-fonts.sh --dir /path/to/data/fonts
```

### 4. 升级与定时自动更新

- **云端 Chrome 镜像升级**：直接登录 `/admin#/about?updates`（关于 → 更新），点击「检查更新」与「立即更新」，或在页面内开启每日/每周低峰自动更新与旧镜像自动清理（独立保存至 `PUT /admin/api/updates/settings`）。
- **网关与 Socket-Proxy 升级**：在宿主机执行 `scripts/upgrade.sh`，脚本会自动同步 `deploy/docker-compose.yml`（原文件备份为 `.bak`）、拉取最新 `gateway` 与 `socket-proxy` 镜像并平滑重建，不影响 `./data/*`、`.env` 及运行中的浏览器容器。

手动平滑升级网关与 `socket-proxy`（可按需追加 `--if-changed`）：

```bash
cd /opt/ange-chrome && sudo ./scripts/upgrade.sh
```

开启每周日 `04:00` 宿主机定时自动升级（优先注册 `systemd timer`，无 `systemd` 环境自动回退 `/etc/cron.d`）：

```bash
cd /opt/ange-chrome && sudo ./scripts/upgrade.sh --enable-auto-update --weekly --weekday 0 --time 04:00
```

查看当前版本与自动升级状态：

```bash
cd /opt/ange-chrome && ./scripts/upgrade.sh --status
```

关闭并移除宿主机定时自动升级：

```bash
cd /opt/ange-chrome && sudo ./scripts/upgrade.sh --disable-auto-update
```

---

## 四、开放 API 与功能分类速查表

所有 `/api/v1/*` 接口使用 `Authorization: Bearer <agc_*>` 鉴权，支持在 `/admin`「API 密钥」页签发多枚具名 `agc_*` 密钥（同时兼容环境变量 `ANGE_CHROME_API_SECRET`）。

**升级提示**　从 v0.4.2 起，所有有效密钥都具有全部四项浏览器权限，包括历史上仅授予部分权限的密钥。表中的 Scope 仅用于标识功能。请检查旧密钥的持有者，按需停用或吊销。密钥不能登录管理后台。

**工作区清理**　注销会断开工作区串流，作废已签发的 Cookie 和待兑换票据。删除工作区还会移除池容器和工作区记录。吊销命名空间最后一枚密钥时，网关自动清理关联工作区，失败项可在概览重试。以上操作保留磁盘上的 Chrome 配置和登录态。同一命名空间和用户 ID 再次使用时会复用原目录，请勿将该组合转给其他用户。

| 方法与路径 | 功能分类 | 功能说明 |
| :--- | :--- | :--- |
| `GET /api/v1/whoami` | 任意有效 API Key | 返回当前密钥 ID、名称、有效命名空间（`namespace`）、已授权 `scopes`、`capabilities` 与生效应用策略摘要 |
| `GET /api/v1/health` | `browser:read` | 网关存活检查、版本号（`0.4.8`）、驱动类型、池模式状态、默认工作区状态与 `capabilities` 能力列表 |
| `GET /api/v1/status` | `browser:read` | 查询工作区生命周期快照（支持 `?userId=...`，含活跃 WS 连接数、休眠倒计时、保活截止时间） |
| `GET /api/v1/tabs` | `browser:read` | 查询指定工作区当前打开的页面标签列表（脱敏 `id`、`title`、`url`，休眠态不触发唤醒） |
| `PUT / DELETE /api/v1/workspaces/proxy` | `browser:control` | 零重启热切/验证/解绑工作区 SOCKS5 代理桥并同步 Chrome 托管策略 |
| `GET /api/v1/workspaces/telemetry` | `browser:read` | Browser 级多 Target 脱敏网络遥测快照与 `stream=1` 节流 SSE 流 |
| `POST /api/v1/workspaces/telemetry/clear` | `browser:control` | 清空内存遥测域名表（保留 Cookie 与登录态，可选 `reload: true`） |
| `POST /api/v1/workspaces/reload` | `browser:control` | 驱动当前活跃页签清缓存硬刷新或历史后退/前进（`reload` / `back` / `forward`） |
| `POST /api/v1/workspaces/reset` | `browser:control` | 排错结束一键清痕：清空 Cookie/缓存/站点存储、关闭多余页签、解绑代理并休眠 |
| `POST /api/v1/tickets` | `browser:launch` | 按密钥命名空间与可选 `userId` / `uiMode` / `targetUrl` 签发 30 秒一次性免密桌面票据（`/launch?ticket=...`） |
| `POST /api/v1/open` | `browser:launch` | 按需唤醒对应工作区并在浏览器中打开目标网址 |
| `POST /api/v1/sessions/revoke` | `browser:launch` 或 `browser:control` | 吊销当前密钥命名空间下指定 `userId` 工作区的已签发桌面会话并立即断开活跃连接（保留浏览器磁盘登录态） |
| `POST /api/v1/wake` | `browser:control` | 异步预热唤醒对应工作区浏览器容器 |
| `POST /api/v1/sleep` | `browser:control` | 立即断开活跃流、经 CDP `Browser.close` 刷盘并停止对应工作区容器释放内存 |
| `POST /api/v1/keepalive` | `browser:control` | 设置（`minutes > 0`）或清除（`minutes: 0`）对应工作区的临时免休眠保活锁 |
| `POST /api/v1/probe` | `browser:probe` | 真浏览器无痕排错诊断：隔离 `BrowserContext`、可选 `proxyServer`、PNG `screenshot` 及 `keepTab` 桌面接管票据 |

---

## 五、常用环境变量参考

| 变量名 | 默认值 | 必填 | 说明 |
| :--- | :--- | :---: | :--- |
| `ANGE_CHROME_DATA_DIR` | `/data` | 否 | 网关持久化目录（存放 `0600` 的 `seal.key`、`state.json` 及自动同步的 `init/` 脚本） |
| `ANGE_CHROME_FONTS_DIR` | `/fonts` | 否 | 共享字体根目录（含 `builtin/` 开源字体与 `custom/` 后台上传字体） |
| `ANGE_CHROME_BUNDLED_FONTS_DIR` | `/builtin-fonts` | 否 | 镜像内预打包开源字体只读目录（启动时流式自动同步至 `FONTS_DIR/builtin`，不存在时自动跳过） |
| `ANGE_CHROME_POLICY_DIR` | 空（Compose 设 `/chrome-policy`） | 否 | Chrome 托管策略共享目录（各命名空间独立 JSON，容器只读挂载热生效） |
| `ANGE_CHROME_STATELESS` | `false` | 否 | 设为 `true` 时启用纯内存无状态模式（此时 `API_SECRET` 与 `SESSION_SECRET` 均必填，在线持久化变更返回 `409`） |
| `ANGE_CHROME_API_SECRET` | 空 | 仅无状态必填 | 可选环境变量主密钥（空或 ≥ 32 字节；推荐留空并在 `/admin` 签发具名密钥） |
| `ANGE_CHROME_SESSION_TTL` | `12h` | 否 | 会话有效期，最短 `1s` |
| `ANGE_CHROME_SESSION_SECRET` | 空（由 `seal.key` 自动派生） | 仅无状态必填 | 会话签名主密钥（空或 ≥ 32 字节） |
| `ANGE_CHROME_POOL_ENABLED` | `true` | 否 | 是否启用多应用/多用户按需动态容器池（设为 `false` 并配合 `--profile legacy-single` 可回退旧单容器模式） |
| `ANGE_CHROME_GATEWAY_CONTAINER` | `ange-chrome-gateway` | 否 | 网关容器名称，供宿主机挂载探测使用。仅在宿主机直接运行网关时显式设为空字符串，使用本地数据目录。 |
| `ANGE_CHROME_POOL_NETWORK` | `ange-chrome-net` | 否 | 网关与动态用户浏览器容器互通的 Docker 桥接网络名称 |
| `ANGE_CHROME_MAX_ACTIVE_BROWSERS` | `2` | 否 | 初始最大并发运行浏览器容器数（范围 `1..16`，可在 `/admin` 热更新） |
| `ANGE_CHROME_DEFAULT_UI_MODE` | `immersive` | 否 | 初始默认界面模式：`immersive` 或 `standard`（可在 `/admin` 全局或按 Key 覆盖） |
| `ANGE_CHROME_LISTEN` | `:8080` | 否 | 网关容器内 HTTP 监听地址 |
| `ANGE_CHROME_TLS_LISTEN` | 空（Compose 设 `:8443`） | 否 | 内置 HTTPS 监听地址（强制 HTTP/1.1 以兼容 WebSocket Upgrade） |
| `ANGE_CHROME_TLS_CERT` / `ANGE_CHROME_TLS_KEY` | 空 | 否 | 自定义 TLS 证书与私钥路径；留空时自动在内存生成 ECDSA P-256 自签证书 |
| `ANGE_CHROME_TLS_HOSTS` | 空 | 否 | 自签证书附加 SAN 列表（逗号分隔局域网 IP 或域名） |
| `ANGE_CHROME_PUBLIC_URL` | 空 | 否 | 可选外部访问根地址（推荐默认留空，后台接入地址自动跟随当前浏览器地址栏；按需填写时用于补充自签证书 SAN 等场景） |
| `ANGE_CHROME_DRIVER` | `selkies` | 否 | 上游远程桌面底座驱动：`selkies`（默认）或 `kasmvnc` |
| `ANGE_CHROME_DOCKER_ADDR` | `socket-proxy:2375`（Compose 设 `unix:///var/run/docker-proxy/docker.sock`） | 否 | Docker Socket Proxy 连接地址 |
| `ANGE_CHROME_IDLE_TIMEOUT` | `15m` | 否 | 初始闲置自动休眠时长（设为 `0` 关闭自动休眠；可在 `/admin` 热更新） |
| `ANGE_CHROME_DISCONNECT_GRACE` | `120s` | 否 | 初始断线重连宽限期（可在 `/admin` 热更新） |
| `ANGE_CHROME_KEEPALIVE_MAX_MIN` | `360` | 否 | 单次保活锁最大允许分钟数（可在 `/admin` 热更新） |
| `ANGE_CHROME_ALLOW_PRIVATE_URLS` | `true` | 否 | 是否允许访问私网地址（云厂商元数据网段始终硬拦截；可在 `/admin` 热更新） |
| `ANGE_CHROME_PROBE_MAX_CONCURRENCY` | `2` | 否 | 真浏览器探针最大并发数（范围 `1..32`；可在 `/admin` 热更新） |
| `ANGE_CHROME_STANDALONE_PASSWORD_HASH` | 空 | 否 | 可选预置管理员与 `/login` 直连登录口令的 PBKDF2-SHA256 哈希 |

---

## 六、本地构建与离线校验

```bash
go vet ./...
go test -race -count=1 ./...
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ange-chrome ./cmd/ange-chrome
for file in scripts/*.sh deploy/scripts/*.sh deploy/init/*.sh internal/initscripts/*.sh; do
  bash -n "$file" || exit 1
done
bash scripts/test-deploy.sh
for file in internal/web/admin/*.js internal/web/admin/views/*.js internal/web/testdata/*.js internal/web/testdata/*.mjs; do
  node --check "$file" || exit 1
done
```

如已安装 Chrome，可额外运行隔离的浏览器测试。将环境变量设为本机 Chromium 或 Chrome 可执行文件的路径。测试使用临时用户目录和本机回环服务，覆盖管理台交互、标签页刷新、探针隔离、截图、Cookie 和站点存储清理。

```bash
ANGE_CHROME_WEB_TEST_BROWSER="/Applications/Google Chrome.app/Contents/MacOS/Google Chrome" \
  go test -race -count=1 -run 'Test(AdminBrowser|LocalChromeWorkspace)$' ./internal/web ./internal/cdp
```

---

## 七、交流社区与安格生态

### 社区与交流

- **YouTube 频道（安格视界）**：[https://www.youtube.com/@Ange-Digital-Life](https://www.youtube.com/@Ange-Digital-Life)
- **安格视界 Telegram 群**：[https://t.me/angeworld2024](https://t.me/angeworld2024)
- **安格超市（VPS / 住宅 IP / 账号）**：[https://blog.angeworld.cc/market](https://blog.angeworld.cc/market)

### 安格生态产品

| 产品 | 入口 | 说明 |
| :--- | :--- | :--- |
| **AnGe-Panel** | [官网](https://panel.angeworld.cc) · [GitHub](https://github.com/liandu2024/AnGe-Panel) | 颜值+体验双天花板的网站书签收藏导航系统，原生支持一键免密唤起 AnGe-Chrome 云浏览器 |
| **Open-Box** | [GitHub](https://github.com/liandu2024/Open-Box) | 路由器双核代理面板，可对接 AnGe-Chrome 真浏览器探针 |
| **OPENDOOR** | [官网](https://ai.opendoor.sbs) | 按需付费 AI 接口 |
| **DownMan** | [官网](https://downman.sbs) | 极速下载工具 |
| **TOPIP** | [官网](https://topip.sbs) | 纯净住宅 IP |

---

## 八、Star 增长趋势

<a href="https://github.com/liandu2024/AnGe-Chrome">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=liandu2024/AnGe-Chrome&type=Date&theme=dark" />
    <source media="(prefers-color-scheme: light)" srcset="https://api.star-history.com/svg?repos=liandu2024/AnGe-Chrome&type=Date" />
    <img alt="AnGe-Chrome Star History Chart" src="https://api.star-history.com/svg?repos=liandu2024/AnGe-Chrome&type=Date" width="100%" />
  </picture>
</a>

---

## 九、开源协议

本项目基于 [MIT License](./LICENSE) 开源发布。
