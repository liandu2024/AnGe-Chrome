# AnGe-Chrome 关键架构决策清单（已全部批准）

* **Status:** Approved (2026-12-18)
* **Date:** 2026-12-18
* **审批结论：** **AD-1 至 AD-5 已全部按推荐项批准**，作为 Phase 1 MVP 代码实现与 `deploy/docker-compose.yml` 生产编排模板的正式基线。

---

## AD-1：容器按需启停编排方式与 Docker Socket 权限策略 — 【已按推荐项批准】

* **背景**：要实现“无人用时浏览器内存归零、打开时数秒冷启动”，网关必须能启停浏览器运行态，同时满足“绝不魔改上游镜像、最小化宿主机安全暴露面”。

| 选项 | 核心机制 | 优点 | 缺点 / 风险 |
| :--- | :--- | :--- | :--- |
| **选项 A（已批准）**：Compose 多容器 + 最小权限 `wollomatic/socket-proxy`（Unix Socket 隔离） | 上游镜像 100% 原版不改动；网关不直接挂载宿主机 `docker.sock`，通过纯 Go `wollomatic/socket-proxy`（`network_mode: "none"` + `-proxysocketendpoint`）在仅挂载给 `socket-proxy` 与 `gateway` 的私有 `tmpfs` 卷上暴露过滤后的 Unix Socket，正则白名单**仅放行单个指定容器的 `inspect/start/stop`**，并配合 `browser` `network_mode: "service:gateway"` 共享环回 | 零上游维护成本；免疫上游 s6/Wayland 重构；无 `create`/`exec` 权限，无法容器逃逸；`browser` 即使共享网关网络命名空间也完全触碰不到 Unix Socket 控制面；常驻总内存 < 30MB；天然解决 Chrome 136+ CDP 仅监听 `127.0.0.1` | 需通过 Docker Compose 编排 3 个轻量服务（`socket-proxy` + `gateway` + `browser`）；需在真实宿主机核验 `service:gateway` 反复启停与 Unix Socket 权限 |
| **选项 B**：单容器薄封装（`FROM <上游镜像>` 塞入 Go 网关） | 自建轻量镜像，网关在容器内直接启停 s6 子进程 | 单容器 `docker run` 部署最简单；零 `docker.sock` 接触 | 深度耦合上游 `s6-overlay` 内部结构，上游大改即失效（违背极致低维护目标）；网关与浏览器共享进程空间安全隔离弱 |
| **选项 C**：网关直接挂载 `/var/run/docker.sock`（跳过 Socket Proxy） | 2 个容器（`gateway` + `browser`），网关直接调宿主机 Socket | 少 1 个 8MB 容器，配置略简 | 一旦网关出现漏洞等同于宿主机 root 权限，安全基线偏弱 |

* **批准结论**：**已按推荐项（选项 A）批准**。默认生产模板启用 `wollomatic/socket-proxy` Unix Socket 隔离模式，同时 `gateway` 代码层兼容 `unix://` 与 TCP 地址。

---

## AD-2：默认浏览器底座镜像与零 Dockerfile 中文字体策略 — 【已按推荐项批准】

* **背景**：联网实核显示，`lscr.io/linuxserver/chrome` 与 `lscr.io/linuxserver/chromium` 均已全面迁移至 **Selkies**（原生支持 WebSocket+WebCodecs、Opus 音频、剪贴板、端到端中文 IME），且 **`linuxserver/chrome` 已原生支持 `amd64` 与 `arm64`**；而 `kasmweb/chrome` 独立运行缺失音频与文件传输且仅 `amd64`。

| 选项 | 默认镜像 | 中文字体方案 | 优点 | 缺点 |
| :--- | :--- | :--- | :--- | :--- |
| **选项 A（已批准）** | `lscr.io/linuxserver/chrome:latest`（通过 `.env` `BROWSER_IMAGE` 一键切换 `linuxserver/chromium:latest`） | 默认启用官方 `DOCKER_MODS=linuxserver/mods:universal-package-install` + `INSTALL_PACKAGES=fonts-noto-cjk`，并附注释支持 `./fonts` 本地只读挂载 | 正版 Google Chrome（媒体/DRM 兼容性最好）、双架构（`amd64`/`arm64`）全覆盖、零 Dockerfile、首次创建安装后日常复启秒级跳过 | 首次 `compose up` 需从外网 apt 拉取约 100MB 字体包（国内无代理宿主机可切换 `./fonts` 离线挂载） |
| **选项 B** | `lscr.io/linuxserver/chromium:latest` 为默认 | 同上 | 纯开源、镜像略小 ~100MB | 缺少部分 Google Chrome 专有媒体解码器（如部分 DRM 流媒体） |
| **选项 C** | 仍以 `linuxserver/chrome` 为默认 | 默认不装 Mod，要求用户手动下载思源黑体放入 `./fonts` 卷 | 首次启动极快、完全离线 | 增加首次部署手动准备字体文件的步骤 |

* **批准结论**：**已按推荐项（选项 A）批准**。默认 `lscr.io/linuxserver/chrome:latest` + 官方字体 Mod，`deploy/.env.example` 与 `deploy/docker-compose.yml` 预留一键切换 `chromium` 与本地 `./fonts` 离线只读挂载注释。

---

## AD-3：闲置休眠阈值与移动端断线宽限期默认值 — 【已按推荐项批准】

* **背景**：休眠太快会导致用户切去收验证码/看微信回来又要冷启动；休眠太慢会增加内存占用。

| 选项 | `IDLE_TIMEOUT`（无活跃后休眠） | `DISCONNECT_GRACE`（断线重连宽限） | 适用体感 |
| :--- | :---: | :---: | :--- |
| **选项 A（已批准）** | **15 分钟** | **120 秒（2 分钟）** | 兼顾手机短暂切后台/锁屏不误杀与低内存占用，适合绝大多数 VPS / NAS |
| **选项 B（激进省内存）** | 5 分钟 | 60 秒 | 适合极紧缺的 1–2 GB 小内存 VPS，但离开片刻回来需重新等待 3–6 秒唤醒 |
| **选项 C（宽松常驻）** | 30 分钟 | 180 秒 | 适合大内存 NAS（≥8 GB），减少频繁启停 |

* **批准结论**：**已按推荐项（选项 A）批准**。锁定默认配置 `ANGE_CHROME_IDLE_TIMEOUT=15m`、`ANGE_CHROME_DISCONNECT_GRACE=120s`，并配套 `/api/v1/keepalive` 保活延长与 `/api/v1/sleep` 立即休眠能力。

---

## AD-4：独立源访问形态与 HTTPS 终结策略 — 【已按推荐项批准】

* **背景**：Selkies 依赖 WebCodecs、Clipboard API、WebAudio，**强要求客户端通过 HTTPS 访问**；且为了隔离安全边界，`AnGe-Chrome` 必须与 `AnGe-Panel` 处于不同 Origin。

| 选项 | 部署方式 | 优点 | 缺点 |
| :--- | :--- | :--- | :--- |
| **选项 A（已批准）**：独立子域名 + 外部反代终结 HTTPS | `AnGe-Chrome` 网关仅监听纯 HTTP（如宿主机 `127.0.0.1:8088` -> 容器 `:8080`），由用户现有 Nginx / Caddy / Lucky / Cloudflare Tunnel 统一分配独立子域并终结 TLS + 透传 WebSocket 与无缓冲 SSE | 符合 Homelab 与 VPS 标准实践；零证书重复管理；网关保持极简（无 ACME 状态文件）；与 Cloudflare/Nginx 完美兼容 | 用户需为云浏览器配置一条独立子域名反代规则（`deploy/` 目录提供开箱即用 Nginx 与 Caddy 配置模板） |
| **选项 B**：网关内置可选自签/ACME HTTPS | 网关额外内置 TLS 证书管理与 ACME 续签 | 无需外部反代即可独立暴露 | 增加网关代码复杂度与证书持久化状态；80/443 端口易与宿主机已有反代冲突 |

* **批准结论**：**已按推荐项（选项 A）批准**。网关默认纯 HTTP 监听并支持 `ANGE_CHROME_TRUST_PROXY=true` 解析 `X-Forwarded-Proto` / `X-Forwarded-For`，随附 `deploy/nginx-example.conf` 与 `deploy/caddy-example.Caddyfile`。

---

## AD-5：AnGe-Panel 商业授权归属与多用户 Profile 隔离策略 — 【已按推荐项批准】

* **背景**：明确产品分层与多账号数据隔离边界。

| 维度 | 选项 1（已批准 MVP 路径） | 选项 2（备选） |
| :--- | :--- | :--- |
| **商业授权分层** | **归属 AnGe-Panel Pro 专享**（与 `Open-Box` 联动、`OIDC`、`API Key` 保持一致，新增 `Features.CloudBrowser`；未激活/过期同样执行非破坏性保留与允许删除清理） | 社区版免费开放（仅限制单实例，Pro 解锁多实例） |
| **多用户 Profile 隔离** | **Phase 1–2 单实例共享 Profile，默认仅管理员可用**（`allowUserUse` 默认 `false`，避免普通家庭成员看到管理员在云浏览器中登录的 Google/ChatGPT 账号）；Phase 3 再按需扩展多容器 Profile 隔离 | Phase 1 即支持为每个 Panel 用户动态创建独立容器与 Profile（会显著增加编排复杂度与 Socket 权限面，需放开 `containers/create`） |

* **批准结论**：**已按推荐项（选项 1）批准**。Phase 1 `AnGe-Chrome` 保持独立纯粹、零授权耦合；Phase 2 对接 `AnGe-Panel` 时按 Pro 专享特性位与默认仅管理员可用（`allowUserUse=false`）落地。
