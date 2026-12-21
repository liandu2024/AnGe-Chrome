# AnGe-Chrome 独立云浏览器主架构设计文档

* **Status:** Approved — Phase 1 MVP Baseline（关键决策已全部按推荐项批准，见 `docs/decisions.md`）
* **Date:** 2026-12-18
* **Target Workspace:** `AnGe-Chrome`
* **Companion Project:** `AnGe-Panel`（解耦伴生部署，零二进制侵入）
* **Core Philosophy:** 直接封装上游成熟 Chrome/Chromium 镜像 · 极薄 Go 网关 · 按需冷启动与自动休眠 · 零浏览器内核维护

---

## 一、产品定位、前置共识与系统全景

### 1.1 问题背景与核心定位

当用户在外部网络环境（手机移动网络、公司内网、公共 Wi-Fi）通过浏览器访问个人 `AnGe-Panel` 时，若本地设备未安装或不便开启代理客户端，往往无法直接打开 Google、YouTube、ChatGPT、Gmail 等公网现代站点或家庭内网管理面板。

**AnGe-Chrome** 是面向 `AnGe-Panel` 生态设计的**独立、解耦、极低维护的云端浏览器网关服务**：

1. **绝不侵入 `AnGe-Panel` 主体**：`AnGe-Panel` 保持纯 Go 静态二进制（`CGO_ENABLED=0`）、几十 MB 体积、全架构与 OpenWrt 兼容的优势；Chromium / Chrome 及其图形串流栈完全隔离在独立的 `AnGe-Chrome` 部署单元中。
2. **多点部署、天然多出口**：`AnGe-Chrome` 既可与 `AnGe-Panel` 同机部署（共享家庭软路由/透明代理出口），也可部署在海外 VPS 或大内存 NAS 上；`AnGe-Panel` 可配置多个 `AnGe-Chrome` 实例，对应不同国家/地区的网络出口。
3. **零内核与零串流引擎维护**：直接编排上游长期维护、自动构建更新的官方容器镜像（优先 `lscr.io/linuxserver/chrome` / `lscr.io/linuxserver/chromium`），**绝不**自行编译 Chromium、维护 VNC/WebRTC 串流引擎或重写浏览器前端画面渲染器。
4. **AnGe-Chrome 薄网关的三大核心差异化价值**：
   * **按需冷启动 + 闲置自动休眠**：无人使用时浏览器容器完全停止（内存归零），仅 ~15–25 MB 的纯 Go 网关常驻；点击打开时数秒唤醒，超过闲置阈值优雅停止并保留 `/config` 持久化数据卷（登录态、Cookie、书签、扩展完整保留）。
   * **与 `AnGe-Panel` 免密单点联动**：通过 30 秒一次性 Launch Ticket 换取独立源 `HttpOnly` 会话 Cookie，网关服务端自动注入上游认证头，用户无感直达且不暴露长期密钥。
   * **CDP 一键直达目标 URL**：从 `AnGe-Panel` 书签或快捷地址栏点击，唤醒后经由 Chrome DevTools Protocol（CDP）直接导航至目标网址。

### 1.2 系统全景架构图

```mermaid
flowchart LR
    subgraph Client["用户终端浏览器（手机 / 电脑）"]
        PANEL_UI["AnGe-Panel 前端<br/>(独立主域)"]
        CHROME_TAB["独立源云浏览器标签页<br/>(独立子域或独立端口)"]
    end

    subgraph PanelHost["AnGe-Panel 服务端 (Go)"]
        PANEL_API["/api/chrome/* & /api/system/chrome/*<br/>(Login + 密钥封存 + Ticket 申请)"]
    end

    subgraph ChromeNode["AnGe-Chrome 部署节点（同机 / 海外 VPS / NAS）"]
        RP["前置反向代理 (Nginx / Caddy / CF)<br/>TLS 终结 + WebSocket 透传"]
        GW["ange-chrome-gateway (纯 Go, ~20MB 常驻)<br/>- Ticket 兑换 & Cookie 鉴权<br/>- 状态机 & 闲置计时器<br/>- HTTP/WS 反代 & 活跃追踪<br/>- CDP 127.0.0.1:9222 导航"]
        PROXY["docker-socket-proxy (network_mode: none)<br/>Unix Socket 仅放行指定容器 inspect/start/stop"]
        BROWSER["上游原版浏览器容器 (零改动)<br/>lscr.io/linuxserver/chrome:latest<br/>network_mode: service:gateway<br/>(闲置时 STOPPED, 内存 0MB)"]
        VOL[("持久化卷 /config<br/>Profile / Cookies / 扩展")]
    end

    PANEL_UI -- "1. 点击云浏览器打开 URL" --> PANEL_API
    PANEL_API -- "2. Bearer Secret 申请 30s Ticket" --> RP
    PANEL_UI -. "3. 新标签跳转 /launch?ticket=..." .-> CHROME_TAB
    CHROME_TAB -- "4. 兑换 Ticket -> 302 写 Cookie" --> RP
    RP -- "HTTP + WS" --> GW
    GW -- "私有 tmpfs Unix Socket<br/>按需 start/stop/inspect" --> PROXY
    GW -- "共享 loopback<br/>HTTP/WS -> 127.0.0.1:3000<br/>CDP -> 127.0.0.1:9222" --> BROWSER
    BROWSER --- VOL
```

---

## 二、上游镜像最新实况核验与双底座抽象适配层

### 2.1 上游候选镜像最新实况核验（2026-12 联网核实）

以下事实均经核验 LinuxServer.io 官方 Selkies 与镜像文档、`linuxserver/docker-chrome` 与 `linuxserver/docker-chromium` GitHub 仓库及 Docker Hub `kasmweb/chrome` / `kasmweb/chromium` 最新信息，清晰区分**已核验文档事实**与**需实机部署验证项**：

| 维度 | `lscr.io/linuxserver/chrome:latest`（**主推默认**） | `lscr.io/linuxserver/chromium:latest`（**开源备选**） | `kasmweb/chrome:1.18.0` / `1.19.0`（可选适配） | `kasmweb/chromium:1.18.0` / `1.19.0`（可选适配） |
| :--- | :--- | :--- | :--- | :--- |
| **浏览器内核** | 官方正版 Google Chrome（`google-chrome-stable`，含 Widevine DRM/H.264 等完整媒体能力） | 开源 Chromium（Debian Trixie 仓库构建） | 官方正版 Google Chrome | 开源 Chromium |
| **架构支持（已核验）** | **`amd64` + `arm64`**（`Dockerfile.aarch64` 直接拉取 Google 官方 `binary-arm64` deb 包，基于 `baseimage-selkies:arm64v8-debiantrixie`） | **`amd64` + `arm64`**（多架构 manifest，基于 `baseimage-selkies` Debian Trixie） | 仅 `amd64`（Docker Hub 公开标签无 `arm64`） | `amd64` + `arm64`（`aarch64-1.19.0-*`） |
| **默认串流栈（重大变更核验）** | **Docker Baseimage Selkies**（2025-06 迁离 KasmVNC；2026-03 默认 Wayland，`PIXELFLUX_WAYLAND=false` 可回退 X11；2026-07 废弃 Kasm 分支） | 同左（**Docker Baseimage Selkies**，与 `linuxserver/chrome` 完全共享同一套底座参数） | **KasmVNC**（WebSocket 帧编码） | **KasmVNC** |
| **反代 / HTTPS / CDN 穿透兼容性** | **极佳**：默认采用 **WebSocket + WebCodecs**，单端口透传即可穿 Nginx/Caddy/Cloudflare；另支持可选 WebRTC（UDP 媒体），无需强制开 UDP 端口即可稳定工作 | 同左（**极佳**） | **良好**：单端口 HTTPS/WS 透传（端口 `6901`） | 同左（**良好**） |
| **默认端口与 TLS** | `3000`（纯 HTTP，官方明确推荐给反代使用，避免双重 TLS）；`3001`（自签名 HTTPS，仅直连用） | 同左（`3000` HTTP / `3001` HTTPS） | `6901`（默认自签名 HTTPS，反代需跳过上游证书校验或改配置） | `6901`（HTTPS） |
| **内置认证机制** | 默认无认证；设 `CUSTOM_USER` + `PASSWORD` 开启 HTTP Basic Auth | 同左 | 默认 Basic Auth：`kasm_user` + `VNC_PW` | 同左 |
| **独立运行功能完整性** | **开箱即用完整**：Opus 音频、双向剪贴板、文件上传下载、端到端中文 IME、移动端软键盘全部在单容器内可用 | 同左（**完整**） | **受限（Docker Hub 官方明确声明）**：音频、文件上传/下载、麦克风透传**仅在完整 Kasm Workspaces 编排下可用**，独立运行缺失 | 同左（**受限**） |
| **CDP 启动参数** | `CHROME_CLI`（注意 **Chrome 136+ 必传非默认 `--user-data-dir`**，详见第五章） | `CHROME_CLI`（同左） | `APP_ARGS` / `LAUNCH_URL` | `APP_ARGS` / `LAUNCH_URL` |
| **`shm_size` 要求** | 官方推荐 `1gb`（最低不低于 `512m`） | 官方推荐 `1gb` | 官方示例 `512m`（建议 `1gb` 防多标签崩溃） | `512m`–`1gb` |
| **硬件加速支持** | 支持 Intel/AMD（`--device /dev/dri`）与 NVIDIA（`--runtime nvidia` + 驱动 ≥580） | 同左 | 支持 DRI/NVIDIA（依赖 Kasm 配置） | 同左 |
| **镜像体积与内存基线** | 压缩体积约 1.1–1.4 GB；运行时空闲内存约 450–700 MB，10 标签页约 1.2–2.0 GB（*需实机部署验证*） | 压缩体积约 1.0–1.2 GB；运行时内存略低 ~50–100 MB（*需实机部署验证*） | 压缩体积约 1.3 GB（已核验 Docker Hub）；运行时内存约 500 MB–1.8 GB（*需实机部署验证*） | 压缩体积约 1.09–1.28 GB（已核验 Docker Hub） |

> **关键选型结论**：
> 1. **`linuxserver/chrome` + `linuxserver/chromium` 成为事实上的最优双底座**：两者在 2025–2026 年已统一迁移至 **Selkies**，且 **`linuxserver/chrome` 已原生支持 `amd64` 和 `arm64`**，同时在独立运行模式下完整保留了音频、双向剪贴板、文件传输和端到端中文 IME，完全规避了 `kasmweb/chrome` 独立运行缺少音频与文件传输的短板。
> 2. **安全警告（已核验官方文档）**：LinuxServer Selkies 镜像默认自带一个拥有**无密码 `sudo` 权限的终端**！官方安全文档明确要求对外暴露时开启锁定变量（`DISABLE_SUDO=true`、`DISABLE_TERMINALS=true`、`DISABLE_OPEN_TOOLS=true`、`SELKIES_ENABLE_SHARING=false`、`NO_DECOR=true` 等），本设计在第六章与第七章 Compose 模板中默认全部启用。

### 2.2 底座抽象适配层（`BrowserDriver`）

为使极薄 Go 网关能以零代码修改的方式无缝切换 `linuxserver/chrome`、`linuxserver/chromium`（以及未来可选的 `kasmweb/chrome` / `kasmweb/chromium`），网关内部抽象极简 `BrowserDriver` 接口（仅配置驱动，不引入插件框架）：

```go
type BrowserDriver interface {
    Name() string                            // "selkies" | "kasmvnc"
    UpstreamScheme() string                  // selkies: "http" (port 3000); kasmvnc: "https" (port 6901, InsecureSkipVerify)
    UpstreamAddr() string                    // 默认 "127.0.0.1:3000" 或 "127.0.0.1:6901"
    CDPAddr() string                         // 默认 "127.0.0.1:9222"
    InjectUpstreamAuth(req *http.Request)    // 注入 Basic Auth（CUSTOM_USER:PASSWORD 或 kasm_user:VNC_PW）
    HealthCheck(ctx context.Context) error   // 探测串流 HTTP 端口就绪
    CDPReady(ctx context.Context) error      // 探测 GET /json/version 返回 webSocketDebuggerUrl
    IsActiveStreamPath(r *http.Request) bool // 识别核心串流 WebSocket 升级路径，用于精准活跃计数
}
```

* **`selkies` 适配实现（默认，同时覆盖 `linuxserver/chrome` 与 `linuxserver/chromium`）**：反代至本机环回 `127.0.0.1:3000`（HTTP），透传所有路径与 `Upgrade: websocket`（Selkies 内部统一路由，不依赖固定子路径规则），请求头自动注入 `Authorization: Basic base64(CUSTOM_USER:PASSWORD)`，对所有 WebSocket 长连接计入活跃会话数。
* **`kasmvnc` 适配实现（备选扩展）**：反代至本机环回 `127.0.0.1:6901`（HTTPS，上游自签名证书仅限环回跳过校验），注入 `kasm_user:VNC_PW` Basic Auth。

---

## 三、按需启停与编排架构选型（核心架构决策）

### 3.1 三种候选架构深度量化对比

| 评估维度 | 方案 A：**Compose 多容器 + 最小权限 Socket Proxy**（**已批准主推**） | 方案 B：单容器薄封装（`FROM <上游镜像>` 塞入 Go 网关） | 方案 C：按需动态 `create / rm` 容器（无常驻停止态容器） |
| :--- | :--- | :--- | :--- |
| **上游维护成本（权重最高）** | **极低（零维护）**：上游镜像 100% 原版不魔改，升级只需 `docker compose pull && up -d`；完全免疫上游 s6-overlay、Wayland/X11、Selkies 启动脚本变更 | **高（易被上游击穿）**：必须深入耦合上游 `s6-overlay` 服务目录（`/etc/s6-overlay/s6-rc.d/`）强行接管启停；上游 2025–2026 已发生 Kasm→Selkies、X11→Wayland 多次重构，每次大改都可能破坏自定义入口脚本 | **低**：同样使用原版上游镜像，但网关代码需维护完整 Docker Container Create Spec（环境变量、卷、设备、shm、labels），升级参数需改网关配置 |
| **安全暴露面** | **极小（可控最小权限 + Unix Socket 隔离）**：网关容器**不直接挂载宿主机 `docker.sock`**，仅通过独立 `wollomatic/socket-proxy`（`network_mode: "none"` + 私有 `tmpfs` Unix Socket）暴露**单个指定容器**的 `inspect/start/stop`；即使网关或浏览器被攻破也无法创建特权容器或逃逸宿主机 | **最小（零 Docker API）**：不碰 `docker.sock`，但需在容器内维持多进程权限边界；且网关与浏览器共享同一容器 PID/文件系统命名空间，浏览器漏洞更容易直接读到网关密钥与 Ticket 内存 | **高（扩大权限面）**：动态创建容器需要放行 `POST /containers/create` 与 `DELETE /containers/*`，一旦网关被攻破，攻击者可直接通过 `create` 挂载宿主机 `/` 实现容器逃逸，Socket Proxy 无法有效阻断 |
| **一键部署复杂度** | **低**：一条 `docker compose up -d` 拉起 3 个轻量编排服务（`socket-proxy` ~8MB、`gateway` ~20MB、`browser` 启动后可由网关或初始策略进入休眠） | **最低**：单容器 `docker run` 即可启动 | **中**：仍需 Compose + Socket Proxy，且需额外处理孤儿容器清理与镜像拉取状态 |
| **冷启动速度与内存归零** | **快（约 3–6 秒）**，休眠态 `browser` 为 `Exited` 状态，内存 **0 MB**；`gateway` + `socket-proxy` 常驻总计 **< 30 MB** | 启动快（2–4 秒），但 s6 基础进程、Xvfb/Wayland 残留若清理不干净易产生僵尸进程与内存泄漏 | 较慢（需重复 create + init 初始化），尤其配合 `DOCKER_MODS` 安装字体时若每次重建容器会导致首启耗时 30–60 秒（致命短板！） |
| **未来多用户扩展性** | **良好**：后续可在 Compose 或独立编排中扩展多个命名容器实例（`ange-chrome-u1`, `ange-chrome-u2`），由同一网关按白名单前缀路由 | **差**：单容器内隔离多用户桌面/Chrome Profile 极难维护 | **最佳（但仅适合企业 VDI）**：动态按用户生命周期拉起，适合多租户但违背当前极简低维护目标 |

### 3.2 主推架构：方案 A + 两项关键工程加固

综合维护成本、安全性与冷启动性能，采用已批准的 **方案 A（Compose 编排 + 零改动上游镜像 + 最小权限 `wollomatic/socket-proxy`）**，并结合两项关键工程设计消除全部痛点：

1. **最小权限 Docker Socket Proxy（零 `create`/`exec` 权限 + Unix Domain Socket 物理隔离）**：
   * 采用纯 Go、零 Shell 依赖的 `ghcr.io/wollomatic/socket-proxy:1`（支持精确路径正则白名单，且自 v1.5 起原生支持 `-proxysocketendpoint` 将上游 Docker Socket 代理为受控 Unix Socket 并自动关闭 TCP 监听）。
   * **彻底消除共享网络命名空间的横向触达面**：经核实 `wollomatic/socket-proxy` 官方文档，`socket-proxy` 设置 `network_mode: "none"` 并监听私有 `tmpfs` 卷内的 `/var/run/docker-proxy/docker.sock`（`-proxysocketendpointfilemode=0660`，注意 `network_mode: "none"` 下无容器 DNS，不可配置基于主机名的 `-allowfrom`，完全由内核文件系统命名空间与卷挂载隔离）。该 `tmpfs` 卷**仅挂载给 `socket-proxy` 与 `gateway`**，**绝不挂载给 `browser`**——因此即便 `browser` 采用 `network_mode: "service:gateway"` 共享网关网络栈，也完全无法从网络或文件系统触碰到 `socket-proxy`。
   * **精确正则白名单与 Query String 兼容**：`wollomatic/socket-proxy` 会自动为每条 `-allow<METHOD>` 规则补齐首尾 `^` 与 `$` 锚点（含 `|` 分支时必须整体用括号包裹）。为同时精确兼容 `POST .../stop?t=20` 的超时查询参数，仅放行以下针对**固定容器名（`ange-chrome-browser`）**的最小规则，**永久拒绝** `create`、`exec`、`attach`、`images`、`volumes`、`networks` 等一切高危接口：
     * `-allowGET=(/v[0-9.]+)?/(_ping|containers/ange-chrome-browser/json)`（探活与单个目标容器状态检查）
     * `-allowPOST=(/v[0-9.]+)?/containers/ange-chrome-browser/(start|stop(\?t=[0-9]+)?)`（仅允许启停这一个已知容器及合法数字停止超时参数）
2. **共享环回网络（`network_mode: "service:gateway"`）一举攻克三大难题**：
   * 让可启停的 `browser` 容器声明 `network_mode: "service:gateway"`（由常驻的 `gateway` 容器持有稳定的网络命名空间）。
   * **三大收益**：
     1. **完美解决 Chrome 136+ CDP 仅绑定 `127.0.0.1:9222` 的限制**：`gateway` 直接访问本机环回 `127.0.0.1:9222`，无需在浏览器容器内塞 `socat` 或修改内置 Nginx；
     2. **彻底消除 CDP `Host` 头校验报错**：请求头天然就是 `Host: 127.0.0.1:9222`；
     3. **零内网/公网端口暴露**：浏览器串流端口 `3000` 和调试端口 `9222` 均只存在于 `gateway` 的 `lo` 环回网卡上，连同宿主机其他容器都无法绕过网关直连浏览器。
   * **需实机验证项**：验证 `browser` 在 `docker stop` / `docker start` 反复循环时，Docker Engine 对 `network_mode: "service:gateway"` 的重新挂载稳定性（当 `gateway` 自身未重启时，Docker 会稳定复用 `gateway` 的 netns；若升级重建 `gateway`，`docker compose up -d` 会自动同步重建 `browser`）。

---

## 四、生命周期状态机与精准闲置休眠设计

### 4.1 完整状态机与并发控制

```mermaid
stateDiagram-v2
    [*] --> SLEEPING : 网关启动初始化巡检(容器已停)
    [*] --> READY : 网关启动初始化巡检(容器已运行且就绪)

    SLEEPING --> WAKING : 收到合法唤醒请求/访问入口\n(singleflight 互斥锁)
    WAKING --> READY : 容器启动成功 +\n串流 HTTP 200 +\nCDP /json/version 就绪
    WAKING --> ERROR : 启动超时(默认 45s) 或\nDocker API 异常

    READY --> DRAINING : 活跃连接归零且\n超过 idle_timeout + grace_period\n且无活跃保活锁
    DRAINING --> READY : 停止前瞬间收到新连接/唤醒\n(中止休眠)
    DRAINING --> SLEEPING : 发送 SIGTERM(t=20s) 并确认\n容器完全 Exited

    READY --> SLEEPING : 管理员/用户点击「立即休眠」\n(跳过闲置等待, 优雅 SIGTERM)
    ERROR --> WAKING : 下次用户点击重试/唤醒
    ERROR --> SLEEPING : 管理员手动强制停止复位
```

* **并发唤醒防抖（Singleflight + Broadcast）**：同一时刻多标签页、多请求同时触发唤醒时，通过 `sync.Mutex` + 广播 `chan struct{}` 合并为**单次 `POST /containers/{name}/start`**，其余等待请求复用同一轮状态流转结果，避免并发调用 Docker API 报错。
* **启动自愈校准**：网关启动时先 `inspect` 目标容器实际状态——若容器仍在运行且串流与 CDP 就绪（例如网关刚升级重启），直接进入 `READY` 并恢复闲置计时，不误杀用户正在进行的会话。

### 4.2 精准活跃判断信号与防误休眠策略

单一依赖 TCP 连接或 HTTP 请求容易在手机锁屏或页面静置时误判。网关采用**多信号融合模型**：

| 信号类型 | 采集方式 | 权重与行为 |
| :--- | :--- | :--- |
| **1. 活跃 WebSocket 串流连接数（`activeWS`）** | WebSocket 劫持透传层在连接建立时 `atomic.AddInt64(+1)`，连接关闭（含 EOF/异常断开）时 `atomic.AddInt64(-1)` | 只要 `activeWS > 0`，强制视为**活跃**，持续刷新 `lastActiveAt = now`，绝不触发休眠。 |
| **2. HTTP 代理与控制面活动（`lastActiveAt`）** | 所有已鉴权的反代请求（资源加载、上传下载）刷新 `lastActiveAt` | 防止用户仅在下载大文件或刚完成页面切换的短暂间隙触发休眠。 |
| **3. 移动端切后台 / 锁屏宽限期（`disconnectGrace`）** | 当 `activeWS` 从 `> 0` 跌至 `0` 时记录 `lastDisconnectAt`；触发休眠必须同时满足 `now - lastActiveAt >= idleTimeout`（默认 **15 分钟**）且 `now - lastDisconnectAt >= disconnectGrace`（默认 **120 秒**） | 手机切换微信收验证码、短暂锁屏或切换 Wi-Fi/5G 导致 WS 断开，在宽限期内返回页面无需冷启动，直接无缝重连。 |
| **4. 临时「禁止休眠 / 延长」锁（`keepAliveUntil`）** | 提供 API 支持设置临时保活（如「延长 1 小时」「延长 3 小时」，上限默认 6 小时防忘关导致永久常驻） | 当 `now < keepAliveUntil` 时冻结闲置休眠，适用于后台下载大文件、长耗时网页任务场景；到期后自动恢复正常闲置倒计时。 |
| **5. 手动立即休眠** | 用户在 `AnGe-Panel` 或管理接口点击「立即休眠」 | 清空 `keepAliveUntil`，主动调用 `CloseAllWS()` 关闭网关侧全部在线 WS 连接，立刻进入 `DRAINING` 执行优雅停止。 |

### 4.3 优雅停止策略与 Profile 完整性保护

Chrome/Chromium 将 Cookie、History、LocalStorage 存储在 SQLite/LevelDB 中，若直接 `SIGKILL` 强杀会导致数据库锁残留或下次启动弹出「Chrome 未正确关闭 / 恢复页面」横幅：

1. **两阶段优雅关闭**：
   * **阶段一（CDP 温和退出 + 短暂落盘）**：网关在发起 `docker stop` 前，先尝试通过 CDP `Browser.close`（超时上限 3 秒，失败不阻断）让 Chrome 主进程优雅刷盘并退出渲染进程。
   * **阶段二（充足宽限的 `SIGTERM`）**：调用 Docker API `POST /containers/{name}/stop?t=20`，给足上游 `s6-overlay` 与 Chrome 20 秒时间完成进程树清理与 `/config` 落盘。
2. **启动参数防御**：在 `CHROME_CLI` 中附加 `--no-first-run --no-default-browser-check`，同时利用 LinuxServer 底座的启动清理机制自动清理残留 `SingletonLock` 临时锁文件。

---

## 五、CDP 直达目标 URL 与安全边界

### 5.1 唤醒并直达 URL 的完整时序

1. **Ticket 兑换与加载页**：浏览器新标签打开网关入口 `/launch?ticket=<30s一次性票据>`；网关校验并立即消费 Ticket（原子删除），签发 `ange_chrome_sid` 会话 Cookie。若当前已 `READY` 且完成 CDP 导航则直接 `302` 跳转 `/`；若状态为 `SLEEPING` / `WAKING`，则触发后台唤醒并 `302` 跳转至无 Ticket 的 `/waking?req=<短ID>`（URL 中彻底剥离 Ticket，防 Referer 与历史记录泄露）。
2. **双阶段就绪探测（Readiness Probe）**：
   * **串流就绪**：请求本机环回 `127.0.0.1:3000/`（带上游 Basic Auth）返回 2xx/3xx；
   * **CDP 就绪**：请求本机环回 `127.0.0.1:9222/json/version` 返回 `200 OK` 且 JSON 中含 `webSocketDebuggerUrl`。
3. **CDP 智能打开目标 URL（避免多出空白页）**：
   * 请求 `GET 127.0.0.1:9222/json/list` 获取所有 `type == "page"` 的标签页：
     * **场景 A（首次冷启动仅存在空白页/新标签页）**：若仅存在 1 个空白/初始页且含 `webSocketDebuggerUrl`，通过纯标准库 RFC 6455 WebSocket 客户端发送 `Page.navigate({ url })` + `Page.bringToFront()`，**原地复用空白页**；
     * **场景 B（已有多个工作标签页）**：调用 `PUT 127.0.0.1:9222/json/new?<urlEncodedTarget>`（遇 `405 Method Not Allowed` 自动回退 `GET`）新建标签页。
4. **前端自动切入画面**：`/waking` 过渡页通过 `EventSource("/waking/events?req=...")` 收到 `ready` 事件后，自动 `window.location.replace("/")` 进入上游原生 Selkies 画面。

### 5.2 Chrome 136+ 已知工程坑点与解法

| 已知坑点 | 实证依据与根因 | AnGe-Chrome 工程解法 |
| :--- | :--- | :--- |
| **Chrome 136+ 忽略默认目录的 `--remote-debugging-port`** | 实核 `linuxserver/docker-chromium#71`（2026-04）：自 Chrome 136 起若未显式指定非默认 `--user-data-dir`，Chrome 会静默忽略 `--remote-debugging-port=9222` | Compose 模板默认在 `CHROME_CLI` 中强制显式指定独立持久化目录：`--user-data-dir=/config/chrome-profile --remote-debugging-port=9222` |
| **CDP 端口硬绑定 `127.0.0.1`** | 实核 `linuxserver/docker-chromium#71`：`--remote-debugging-address=0.0.0.0` 在新版镜像中被忽略，仅监听 `127.0.0.1:9222` | 浏览器容器采用 `network_mode: "service:gateway"` 与网关共享 `lo` 环回网卡，网关直连 `127.0.0.1:9222` |
| **CDP `Host` Header 拒绝非 localhost/IP 请求** | Chrome DevTools 拒绝 `Host: chrome:9222` 等非 IP/localhost 主机名以防 DNS Rebinding | 因共享环回网卡，网关直连 `127.0.0.1:9222`，`Host` 头天然合法 |
| **9222 端口绝不可暴露给宿主机/公网** | CDP 等同于远程代码执行权限 | `gateway` 容器仅对外暴露网关自身 HTTP 端口，绝不映射 `9222` 或 `3000`，反代代理层对 `/json`、`/json/*`、`/devtools`、`/devtools/*` 硬返回 `403 Forbidden` |
| **恶意 URL 注入与 SSRF 滥用** | 攻击者可能传入非 Web 协议、IPv4 映射 IPv6 地址或云厂商元数据地址 | 网关在 Ticket 签发与 CDP 导航前双重执行严格校验：仅允许 `http`/`https`、长度 ≤ 4096 字节、零控制字符、先 `ip.Unmap()` 再永久拦截云厂商链路本地元数据网段（`169.254.0.0/16`、`fe80::/10`、`fd00:ec2::254` 及云元数据主机名与十六进制/十进制畸形 IP），并支持 `ANGE_CHROME_ALLOW_PRIVATE_URLS` 开关 |

---

## 六、真实使用体验关键细节（中文、输入法、剪贴板、音视频、移动端与出口）

### 6.1 中文字体与界面语言（零自定义 Dockerfile 方案）

1. **方案一（默认 · 官方 Docker Mod 自动安装）**：在 `docker-compose.yml` 中配置 `LC_ALL=zh_CN.UTF-8`、`DOCKER_MODS=linuxserver/mods:universal-package-install` 与 `INSTALL_PACKAGES=fonts-noto-cjk`。仅首次创建容器时拉取字体包，后续 `docker stop/start` 冷启复醒秒级跳过。
2. **方案二（离线/极速冷启 · 只读挂载宿主机字体卷）**：将思源黑体放入宿主机 `./fonts` 目录，只读挂载至 `/config/.local/share/fonts:ro`，零网络下载耗时。

### 6.2 中文输入法、剪贴板、音视频与移动端体验

| 体验维度 | Selkies 底座实况（已核验文档） | 工程配置与已知边界 |
| :--- | :--- | :--- |
| **中文输入法（IME）** | 原生支持**端到端 IME 组合文本协议**（`co,end,<text>`），直接使用本地电脑/手机拼音、五笔输入法即可上屏 | 建议配额 ≥2 vCPU / ≥2 GB RAM 避免高负载下 IME 延迟 |
| **剪贴板同步** | 原生支持文本与二进制双向剪贴板同步（`cwe`/`cbe`） | **强依赖 HTTPS 安全上下文**，生产部署必须前置 HTTPS 反代 |
| **音频播放（YouTube 等）** | 原生内置 **Opus 音频流**实时传输 | 依赖 HTTPS 安全上下文（WebCodecs / WebAudio） |
| **移动端触控与软键盘** | 侧边栏内置虚拟键盘唤起按钮，可呼出 iOS/Android 系统软键盘并走原生 IME 上屏 | 默认开启 `NO_DECOR=true` 隐藏桌面窗口标题栏最大化手机可视面积 |

### 6.3 上游容器安全加固环境变量（默认开启）

`deploy/docker-compose.yml` 默认注入：`DISABLE_SUDO=true`、`DISABLE_TERMINALS=true`、`DISABLE_OPEN_TOOLS=true`、`HARDEN_KEYBINDS=true`、`NO_DECOR=true`、`SELKIES_ENABLE_SHARING=false`、`SELKIES_ENABLE_COLLAB=false`。

### 6.4 极简控制壳边界（Swiss Editorial Studio 视觉规范）

* 画面串流 100% 透传上游原生 Selkies Web 客户端，绝不篡改其 JS/CSS。
* 网关通过 `embed.FS` 内嵌 3 个静态极简页（`/waking` 唤醒进度页、`/error` 错误提示页、可选独立模式 `/login` 登录页），严格对齐 `AnGe-Panel` `Swiss Editorial Studio` 设计语言（亮色 `#FAFAFA` / `#0F766E`，暗色 `#0B0C0E` / `#2DD4BF`，1.7px 单线 SVG 图标，顶部居中浮动提示条，密码框小眼睛明文显隐 + 一键复制）。

### 6.5 网络出口与上游代理 / Open-Box 联动

1. **默认模式**：容器直接继承宿主机（海外 VPS 或软路由透明代理局域网）网络出口。
2. **显式上游代理模式**：在 `EXTRA_CHROME_FLAGS` 中附加 `--proxy-server=http://...` 或局域网 `Open-Box` 混合代理端口。

---

## 七、部署形态、资源基线、目录规划与 MVP 路线图

### 7.1 生产级 `deploy/docker-compose.yml` 编排基线（Unix Socket 隔离 + 双底座可切换）

```yaml
services:
  # 1. 最小权限 Docker Socket Proxy（network_mode: none + Unix Socket 隔离，仅放行单个浏览器容器的 inspect/start/stop）
  socket-proxy:
    image: ghcr.io/wollomatic/socket-proxy:1
    container_name: ange-chrome-socket-proxy
    restart: unless-stopped
    network_mode: "none"
    read_only: true
    user: "65534:${DOCKER_GID:-999}" # 需匹配宿主机 /var/run/docker.sock 所属组 GID
    mem_limit: 32m
    security_opt:
      - no-new-privileges:true
    cap_drop:
      - ALL
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock:ro
      - socket-proxy-run:/var/run/docker-proxy
    command:
      - "-loglevel=info"
      - "-proxysocketendpoint=/var/run/docker-proxy/docker.sock"
      - "-proxysocketendpointfilemode=0660"
      - "-allowGET=(/v[0-9.]+)?/(_ping|containers/ange-chrome-browser/json)"
      - "-allowPOST=(/v[0-9.]+)?/containers/ange-chrome-browser/(start|stop(\\?t=[0-9]+)?)"
      - "-watchdoginterval=3600"
      - "-stoponwatchdog"

  # 2. AnGe-Chrome 极薄 Go 网关（常驻 ~20MB，持有稳定网络命名空间）
  gateway:
    build:
      context: ..
      dockerfile: Dockerfile
    image: ghcr.io/liandu2024/ange-chrome:latest
    container_name: ange-chrome-gateway
    hostname: ange-chrome
    restart: unless-stopped
    user: "65534:65534"
    read_only: true
    mem_limit: 64m
    security_opt:
      - no-new-privileges:true
    cap_drop:
      - ALL
    ports:
      - "127.0.0.1:8088:8080" # 推荐仅绑环回并由前置 Nginx/Caddy 终结 HTTPS
    volumes:
      - socket-proxy-run:/var/run/docker-proxy
    environment:
      - ANGE_CHROME_LISTEN=:8080
      - ANGE_CHROME_PUBLIC_URL=${ANGE_CHROME_PUBLIC_URL:-}
      - ANGE_CHROME_API_SECRET=${ANGE_CHROME_API_SECRET}
      - ANGE_CHROME_SESSION_SECRET=${ANGE_CHROME_SESSION_SECRET}
      - ANGE_CHROME_DRIVER=selkies
      - ANGE_CHROME_DOCKER_ADDR=unix:///var/run/docker-proxy/docker.sock
      - ANGE_CHROME_TARGET_CONTAINER=ange-chrome-browser
      - ANGE_CHROME_UPSTREAM_ADDR=127.0.0.1:3000
      - ANGE_CHROME_UPSTREAM_USER=ange
      - ANGE_CHROME_UPSTREAM_PASS=${UPSTREAM_BASIC_PASS}
      - ANGE_CHROME_CDP_ADDR=127.0.0.1:9222
      - ANGE_CHROME_IDLE_TIMEOUT=15m
      - ANGE_CHROME_DISCONNECT_GRACE=120s
      - ANGE_CHROME_STOP_TIMEOUT=20s
      - ANGE_CHROME_WAKING_TIMEOUT=45s
      - ANGE_CHROME_SESSION_TTL=12h
      - ANGE_CHROME_KEEPALIVE_MAX_MIN=360
      - ANGE_CHROME_ALLOW_PRIVATE_URLS=true
      - ANGE_CHROME_TRUST_PROXY=true
      - ANGE_CHROME_INSECURE_COOKIE=false
      - ANGE_CHROME_STANDALONE_PASSWORD_HASH=${ANGE_CHROME_STANDALONE_PASSWORD_HASH:-}
    depends_on:
      - socket-proxy

  # 3. 上游原版浏览器容器（零改动；通过 BROWSER_IMAGE 自由切换 chrome / chromium）
  browser:
    image: ${BROWSER_IMAGE:-lscr.io/linuxserver/chrome:latest}
    container_name: ange-chrome-browser
    restart: "no"
    network_mode: "service:gateway"
    shm_size: "1gb"
    mem_limit: 2g
    cpus: 2.0
    security_opt:
      - seccomp:unconfined
    environment:
      - PUID=1000
      - PGID=1000
      - TZ=Asia/Shanghai
      - CUSTOM_USER=ange
      - PASSWORD=${UPSTREAM_BASIC_PASS}
      - CHROME_CLI=--user-data-dir=/config/chrome-profile --remote-debugging-port=9222 --lang=zh-CN --no-first-run --no-default-browser-check ${EXTRA_CHROME_FLAGS:-}
      - DOCKER_MODS=linuxserver/mods:universal-package-install
      - INSTALL_PACKAGES=fonts-noto-cjk
      - DISABLE_SUDO=true
      - DISABLE_TERMINALS=true
      - DISABLE_OPEN_TOOLS=true
      - HARDEN_KEYBINDS=true
      - NO_DECOR=true
      - SELKIES_ENABLE_SHARING=false
      - SELKIES_ENABLE_COLLAB=false
    volumes:
      - ./data/browser-config:/config
      - ./init/10-clean-chrome-locks.sh:/custom-cont-init.d/10-clean-chrome-locks.sh:ro
    depends_on:
      - gateway

volumes:
  socket-proxy-run:
    driver: local
    driver_opts:
      type: tmpfs
      device: tmpfs
      o: size=64k,uid=65534,gid=65534,mode=0750,noexec,nosuid,nodev
```

### 7.2 硬件与资源基线（已在 Debian 13 `amd64` / Docker 29.0.2 实机校准）

| 运行状态 | CPU 占用 | 实测内存占用 | 磁盘 / 镜像占用 |
| :--- | :--- | :--- | :--- |
| **休眠态（`SLEEPING`，日常 90% 时间）** | `< 0.2%` | **约 9.4 MiB**（`gateway` ~4.9 MiB + `socket-proxy` ~4.5 MiB；`browser` = `0 MiB`） | `ange-chrome` 镜像 **12 MB**、`socket-proxy` **20.1 MB**、`linuxserver/chrome` 解压 **2.84 GB** |
| **活跃态（`READY`，打开 Google 等日常浏览）** | 0.5–1.5 核 | **约 724 MiB**（1–3 标签实测） | Profile 卷随使用增长（建议预留 2–5 GB） |
| **活跃态（`READY`，重度 10+ 标签 / 1080p 视频）** | 1.5–2.0 核 | **约 1.5–2.5 GB**（建议宿主机可用内存 ≥ 2 GB，`shm_size: 1gb`） | 同上 |

*实机性能基准（`Chrome/159.0.8154.112` + `Selkies 2.3.0`）：从完全停止态冷启动唤醒 + CDP 导航直达目标 URL 约 **11 秒**；`POST /api/v1/sleep` 优雅停止约 **4 秒**（`exit=0`）。*

### 7.3 `AnGe-Chrome` 代码目录结构

网关严格保持 **100% 纯 Go 标准库（零第三方依赖）、单静态二进制 `CGO_ENABLED=0`**：

```text
AnGe-Chrome/
├── go.mod                       # module ange-chrome, go 1.24, 零第三方依赖
├── Dockerfile                   # 多阶段构建极简 scratch 静态 Go 镜像（< 15MB, uid 65534）
├── .gitignore                   # 忽略 .env, data/, *.log, .gemini-task/, 编译产物
├── README.md                    # 简体中文部署说明、反代要求、配置参考与安全基线
├── cmd/ange-chrome/
│   └── main.go                  # 服务入口 + hash-password 子命令（PBKDF2-SHA256）
├── internal/
│   ├── config/                  # 环境变量配置解析、默认值与启动强校验
│   ├── dockerctl/               # 纯标准库 Docker HTTP API 客户端（同时支持 unix:// 与 TCP）
│   ├── driver/                  # BrowserDriver 接口 + selkies（默认）+ kasmvnc（备选）
│   ├── cdp/                     # URL 反 SSRF 校验 + 纯标准库 CDP HTTP/RFC6455-WS 客户端
│   ├── lifecycle/               # 状态机、并发唤醒合并、双信号活跃跟踪、闲置休眠与保活锁
│   ├── auth/                    # 恒时 Bearer 校验、30s 一次性 Ticket、HMAC Cookie、IP 限流、PBKDF2 独立登录
│   ├── proxy/                   # HTTP + WebSocket 反向代理（WS 活跃计数与主动断连、Cookie 剥离、Auth 注入、CDP 阻断）
│   ├── server/                  # 路由组装、SSE /waking/events、内置自签 TLS (:8443)、安全响应头
│   └── web/                     # embed.FS 内嵌 waking.html / error.html / login.html
├── deploy/
│   ├── docker-compose.yml       # 标准生产编排（Unix Socket 隔离 + 双监听 + linuxserver/chrome）
│   ├── init/
│   │   └── 10-clean-chrome-locks.sh # 启动前自动清理非默认 /config/chrome-profile/Singleton* 锁
│   ├── .env.example             # 环境变量模板与密钥生成命令
│   ├── nginx-example.conf       # 前置 Nginx HTTPS + WebSocket + 无缓冲 SSE 反代配置
│   └── caddy-example.Caddyfile  # 前置 Caddy 反代配置
└── docs/
    ├── design.md                # 本文档（主架构设计）
    ├── ange-panel-integration.md # AnGe-Panel 对接协议与联动设计
    ├── decisions.md             # 已批准关键架构决策清单
    └── next-steps.md            # Phase 2 及后续实施路线图
```

### 7.4 分阶段实施路线图

* **Phase 1（MVP 最小可用闭环 — 已在测试宿主机 `192.168.1.100` 实机验收通过）**：
  * 已完成 100% 纯 Go 标准库网关实现、全量 `-race` 测试、`deploy/` 生产模板与测试宿主机实机部署；
  * 实机验证全部通过：① `wollomatic/socket-proxy` Unix Socket 隔离与 `stop?t=20` 放行；② `network_mode: "service:gateway"` 反复冷启/休眠稳定性与外部容器自动纳管；③ Chrome 159 `--user-data-dir=/config/chrome-profile` + `127.0.0.1:9222` CDP 原地复用空白页直达 Google/Example；④ `fonts-noto-cjk` 自动安装与 `/custom-cont-init.d/10-clean-chrome-locks.sh` 残留锁清理；⑤ 内置自签 HTTPS `:8443` + `wss://.../api/websockets` `101 Switching Protocols` 真实画面交互；⑥ `SIGTERM` 4 秒优雅停止（`exit=0`）。
* **Phase 2（`AnGe-Panel` 深度联动与多实例多出口 — 详纲见 `docs/next-steps.md`）**：
  * 在 `AnGe-Panel` 落地「云浏览器（AnGe-Chrome）」实例管理（加密封存密钥、小眼睛审计 `reveal`、连接测试）、书签右键/按钮「在云浏览器中打开」与快捷状态/休眠浮层。
* **Phase 3（可选进阶增强）**：
  * 多用户动态容器池隔离、硬件加速 Compose Profile（宿主机具备 `/dev/dri/card0` 时可按需开启）与 `Open-Box` 一键代理向导。
