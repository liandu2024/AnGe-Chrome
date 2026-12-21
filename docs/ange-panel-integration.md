# AnGe-Chrome × AnGe-Panel 对接协议与安全联动设计

* **Status:** Draft for Review（本阶段仅做协议与联动设计，不修改 `AnGe-Panel` 任何源码）
* **Date:** 2026-12-18
* **Reference Patterns:** 只读参考 `AnGe-Panel/router/system/openbox.go`、`AnGe-Panel/router/panel/openbox.go` 与 `AnGe-Panel/AGENTS.md`

---

## 一、与 AnGe-Panel 既有安全与交互范式对齐

`AnGe-Chrome` 在 `AnGe-Panel` 中的集成严格复用 `Open-Box` 联动已验证的工程与安全边界，避免引入第二套风格割裂的鉴权或交互体系：

1. **路由与访问控制对齐（参考 `router/system/openbox.go` 与 `router/panel/openbox.go`）**：
   * **管理面路由（`/api/system/chrome/*`）**：强制挂载 `NoStoreMiddleware`、`LoginInterceptor`、`AdminInterceptor`；敏感明文查看接口 `POST /instances/:id/reveal` **永久仅限管理员 Web 会话**（禁止 API Key 鉴权），并记录审计日志。
   * **运行态路由（`/api/chrome/*`）**：强制挂载 `NoStoreMiddleware` 与 `LoginInterceptor`，**严禁挂载 `PublicModeInterceptor`**（公开访客模式完全不可见且后端直接拒绝返回 `1000`），且**严禁注册进 `apikey.RouteRegistry`**（仅限已登录 Web 会话）。
2. **凭据加密封存对齐**：
   * `AnGe-Panel` 与 `AnGe-Chrome` 之间的高熵 `apiSecret` 经 `lib/secretseal.SealWithAAD` 本地 AES-256-GCM 封存落库，绑定独立 `purpose = "ange-chrome-secret"` 与实例级 AAD（`ange-chrome-instance-v1:<id>`），**永不下发给前端浏览器**，且永久排除在面板备份/导出 ZIP 包之外。
3. **前端交互铁律对齐（参考 `AnGe-Panel/AGENTS.md`）**：
   * **顶部浮动提示唯一原则**：所有连接测试、唤醒失败、休眠结果、参数校验提示一律走全局 `useMessage()` 顶部浮条（统一 `14px` 样式），**严禁**在卡片或表单内渲染向下撑开布局的内联 `<n-alert>` 横幅。
   * **小眼睛真实可用**：实例密钥框的小眼睛图标必须调用审计 `reveal` 接口查看明文（30 秒自动遮蔽）并支持一键复制，严禁渲染装饰性死图标。
   * **零浏览器原生弹窗**：删除实例、强制休眠确认等一律使用 Naive UI `useDialog()`，严禁 `alert` / `confirm` / `prompt`。

---

## 二、端到端安全鉴权与免密联动协议

### 2.1 核心安全目标

* **零二次密码**：用户在 `AnGe-Panel` 已登录的前提下，点击书签或云浏览器入口即可直达画面，无需再次输入 VNC/Selkies 密码。
* **零长期密钥暴露**：浏览器前端永远接触不到 `ANGE_CHROME_API_SECRET` 与上游 `UPSTREAM_BASIC_PASS`；URL 中不出现任何长期 Token。
* **源隔离（Origin Isolation）**：`AnGe-Chrome` 必须部署在独立子域名（或独立端口）上，与 `AnGe-Panel` 处于不同 Origin，防止云浏览器页面的任何异常脚本污染 `AnGe-Panel` 的会话 Cookie 或 `localStorage`。
* **防开放代理与防爆破**：网关仅反代固定本机环回上游 `127.0.0.1:3000`，对管理接口与 Ticket 兑换入口实施 IP 级失败限流。

### 2.2 30 秒一次性 Launch Ticket 免密联动时序

```mermaid
sequenceDiagram
    autonumber
    actor User as 用户浏览器 (手机/电脑)
    participant PanelFE as AnGe-Panel 前端
    participant PanelBE as AnGe-Panel Go 后端
    participant ChromeGW as AnGe-Chrome 网关 (独立源)
    participant Browser as 上游 Chrome/Selkies (127.0.0.1)

    User->>PanelFE: 点击书签「云浏览器打开」(目标 URL)
    PanelFE->>PanelBE: POST /api/chrome/instances/:id/launch { targetUrl }
    Note over PanelBE: 校验 LoginInterceptor + 实例权限<br/>+ URL 白名单 + Unseal apiSecret
    PanelBE->>ChromeGW: POST /api/v1/tickets<br/>Authorization: Bearer <apiSecret><br/>{ targetUrl, operatorId, wakeNow: true }
    Note over ChromeGW: 恒时比对 Secret + 校验 URL<br/>生成 256-bit 随机 Ticket (TTL=30s, 单次)<br/>异步触发容器唤醒 (若当前 SLEEPING)
    ChromeGW-->>PanelBE: 200 { ticket, expiresIn: 30, state: "WAKING" }
    PanelBE-->>PanelFE: 200 { launchUrl: "<publicUrl>/launch?ticket=..." }
    PanelFE->>User: window.open(launchUrl, "_blank", "noopener")

    User->>ChromeGW: GET /launch?ticket=<opaque>
    Note over ChromeGW: 原子取出并销毁 Ticket (用完即焚)<br/>签发 HMAC 会话 Cookie (HttpOnly; Secure; SameSite=Lax)<br/>附加 Cache-Control: no-store
    alt 浏览器已 READY
        ChromeGW->>Browser: CDP 复用空白页/新建标签导航至 targetUrl
        ChromeGW-->>User: 302 Found -> / (URL 彻底剥离 ticket)
    else 浏览器正在 WAKING
        ChromeGW-->>User: 302 Found -> /waking?req=<shortId> (剥离 ticket)
        User->>ChromeGW: GET /waking/events (SSE 监听唤醒进度)
        ChromeGW->>Browser: 等待 3000 & 9222 就绪 -> CDP 导航 targetUrl
        ChromeGW-->>User: SSE event: ready
        User->>ChromeGW: window.location.replace("/")
    end

    User->>ChromeGW: GET / & WebSocket Upgrade (携带会话 Cookie)
    Note over ChromeGW: 校验 Cookie 签名与有效期<br/>服务端自动注入 Authorization: Basic <上游凭据><br/>activeWS 计数 +1
    ChromeGW->>Browser: 透传 HTTP / WebSocket 至 127.0.0.1:3000
    Browser-->>User: 实时渲染网页画面与音频
```

### 2.3 鉴权与会话关键安全细节

| 安全环节 | 具体实现约束 |
| :--- | :--- |
| **后端间认证（Panel BE → Chrome GW）** | 请求头携带 `Authorization: Bearer <apiSecret>`（至少 32 字节随机高熵 Base64URL 字符串，前缀建议 `agc_` 便于脱敏识别），服务端使用 `crypto/subtle.ConstantTimeCompare` 校验；所有 `/api/v1/*` 强制返回 `Cache-Control: no-store`。 |
| **一次性 Launch Ticket 规范** | 32 字节 `crypto/rand` 生成，Base64URL 无填充编码；**TTL 固定 30 秒**；内存 `sync.Mutex` Map 存储并定时清理；`/launch` 兑换时执行**原子 `LoadAndDelete`**，重放第二次立即返回 `401` 跳转 `/error`。 |
| **独立源会话 Cookie 规范** | Cookie 名 `ange_chrome_sid`；格式 `<base64(payload)>.<hmac_sha256>`（`payload` 含 `sid`、`operatorId`、`iat`、`exp`）；属性强制 `HttpOnly; SameSite=Lax; Path=/`，在 HTTPS 环境下强制开启 `Secure`（仅当明确配置开发模式 `INSECURE_COOKIE=true` 时才允许纯 HTTP 调试）；默认有效期 **12 小时**（可配），过期后引导回 `AnGe-Panel` 一键重新免密拉起。 |
| **剥离 Ticket 防泄露** | `/launch?ticket=...` 绝不直接渲染包含外链或子资源的 HTML，而是立刻返回 `302 Found` 跳转 `/` 或 `/waking?req=...`，配合响应头 `Referrer-Policy: no-referrer` 与 `Cache-Control: no-store`，确保 Ticket 不会残留在浏览器地址栏、收藏夹或 Referer 中。 |
| **上游认证自动注入** | 网关向 `127.0.0.1:3000` 转发前强制覆盖 `Authorization: Basic ...` 请求头，并剥离客户端发来的 `ange_chrome_sid` Cookie，防止网关会话 Cookie 泄露给上游容器进程。 |
| **防暴力破解与点击劫持** | 对 `/api/v1/*`（认证失败）与 `/launch`（无效 Ticket）按客户端真实 IP 实施滑动窗口限流（例如 5 分钟内失败 10 次锁定 10 分钟，返回 `429`）；所有页面默认附加 `X-Frame-Options: DENY` 与 `Content-Security-Policy: frame-ancestors 'none'`，禁止被第三方网页 iframe 嵌套劫持。 |
| **独立运行模式（可选）** | 若用户在未部署 `AnGe-Panel` 时单独使用 `AnGe-Chrome`，可显式配置 `ANGE_CHROME_STANDALONE_PASSWORD_HASH`（bcrypt/argon2id）启用独立登录页签发同一套会话 Cookie；在 `AnGe-Panel` 联动模式下**默认关闭独立密码登录**，收窄攻击面。 |

---

## 三、AnGe-Chrome 对外 HTTP API 契约

### 3.1 管理与控制接口（需 `Authorization: Bearer <apiSecret>`）

| 方法与路径 | 用途 | 请求体 / 查询参数 | 成功响应（`200 OK`） |
| :--- | :--- | :--- | :--- |
| `GET /api/v1/health` | 连通性探活（供 `AnGe-Panel` 测试连接） | 无 | `{ "ok": true, "version": "0.1.0", "driver": "selkies", "targetContainer": "ange-chrome-browser", "state": "SLEEPING" }` |
| `GET /api/v1/status` | 获取实时生命周期与资源状态 | 无 | `{ "state": "READY", "activeWs": 1, "lastActiveAt": 1766000000, "idleTimeoutSec": 900, "disconnectGraceSec": 120, "sleepInSec": 840, "keepAliveUntil": null, "lastError": "" }` |
| `POST /api/v1/tickets` | 申请 30s 一次性免密启动票据（可选同步触发唤醒） | `{ "targetUrl": "https://...", "operatorId": "u_1", "wakeNow": true, "keepAliveMin": 0 }` | `{ "ticket": "<opaque>", "expiresIn": 30, "state": "WAKING", "launchPath": "/launch?ticket=..." }` |
| `POST /api/v1/wake` | 仅手动唤醒容器（不签发 Ticket） | 无 | `{ "state": "WAKING" \| "READY" }` |
| `POST /api/v1/sleep` | 立即优雅休眠（主动断开 WS 并 `SIGTERM` 停止） | 无 | `{ "state": "DRAINING" \| "SLEEPING" }` |
| `POST /api/v1/keepalive` | 临时延长保活 / 取消保活 | `{ "minutes": 60 }`（`0` 表示清除保活锁，上限 `360`） | `{ "keepAliveUntil": 1766003600 \| null }` |

### 3.2 浏览器端交互入口（独立源）

| 方法与路径 | 鉴权方式 | 行为说明 |
| :--- | :--- | :--- |
| `GET /launch?ticket=...` | 一次性 Ticket | 消费 Ticket → 写入 `ange_chrome_sid` Cookie → 若 `READY` 则 CDP 导航后 `302 /`；否则 `302 /waking?req=<id>` |
| `GET /waking?req=...` | 会话 Cookie | 返回内嵌静态唤醒过渡页（展示启动阶段与错误重试按钮） |
| `GET /waking/events?req=...` | 会话 Cookie | SSE 推送状态变更（`starting` → `waiting_stream` → `waiting_cdp` → `navigating` → `ready` / `error`） |
| `GET /error?code=...` | 无（静态错误页） | 展示脱敏错误说明（票据过期、会话失效、唤醒超时等）与返回引导 |
| `POST /logout` | 会话 Cookie | 清除 `ange_chrome_sid` Cookie 并断开当前会话 |
| `ANY /*` | 会话 Cookie | 校验通过后注入上游 Basic Auth，透传 HTTP 与 WebSocket 至 `127.0.0.1:3000`（明确阻断 `/json/*` 等 CDP 路径）；无 Cookie 时跳转 `/error?code=session_required` |

---

## 四、AnGe-Panel 侧对接规划（设计蓝图，本阶段不修改源码）

### 4.1 数据模型设计（`models/cloudBrowserInstance.go`）

采用单数表名 `cloud_browser_instance`（遵循 `AnGe-Panel` Gorm 约定），上限 **8 个**实例，支持同机与跨机多出口：

| 字段 | 类型 | 说明 |
| :--- | :--- | :--- |
| `Name` | `varchar(64)` | 实例显示名（如「香港出口」「家庭软路由」「东京 VPS」） |
| `RegionTag` | `varchar(32)` | 可选地区/用途标签（如 `JP`、`US`、`LAN`） |
| `PublicURL` | `varchar(255)` | **浏览器可访问的独立源 HTTPS 入口**（用于拼装前端跳转的 `launchUrl`） |
| `InternalURL` | `varchar(255)` | **可选 · 后端直连地址**（当 `AnGe-Panel` 与 `AnGe-Chrome` 同机/同内网部署时，后端调 `/api/v1/*` 可走内网直连减少公网绕行；留空则默认使用 `PublicURL`） |
| `ApiSecretSealed` | `text`（`json:"-"`） | 经 `lib/secretseal.SealWithAAD` 封存的 `apiSecret` 密文 |
| `SecretPrefix` / `SecretSuffix` | `varchar(16)` / `varchar(8)` | 列表脱敏展示用掩码（如 `agc_9xK2••••m4P8`） |
| `Enabled` / `IsDefault` | `bool` | 启停状态与默认出口标记 |
| `AllowUserUse` | `bool` | 是否允许普通已登录成员使用（默认 `false`，仅管理员可用，可按实例显式开启） |
| `SortOrder` | `int` | 多实例排序权重 |
| `InsecureSkipVerify` / `AllowLoopback` | `bool` | 复用与 `Open-Box` 一致的 SSRF / Loopback（默认 `false`）与自签名 TLS 豁免选项 |

### 4.2 AnGe-Panel 后端路由规划

* **管理面（`router/system/chrome.go`）**：挂载 `NoStoreMiddleware` + `LoginInterceptor` + `AdminInterceptor`：
  * `GET /api/system/chrome/instances`（脱敏列表）
  * `POST /api/system/chrome/instances`（新增，校验上限 8、URL/SSRF、封存密钥）
  * `PUT /api/system/chrome/instances/:id`（更新，留空密钥保持原密文）
  * `DELETE /api/system/chrome/instances/:id`（物理硬删擦除密文）
  * `POST /api/system/chrome/instances/sort`（排序）
  * `POST /api/system/chrome/test-draft` & `POST /api/system/chrome/instances/:id/test`（调用 `AnGe-Chrome` `/api/v1/health` 验证连通性、版本与底座类型）
  * `POST /api/system/chrome/instances/:id/reveal`（**仅限管理员 Web 会话**，`no-store`，审计日志，供前端小眼睛查看与复制）
* **运行态（`router/panel/chrome.go`）**：挂载 `NoStoreMiddleware` + `LoginInterceptor`（**严禁 `PublicModeInterceptor`**，**严禁 API Key 访问**）：
  * `GET /api/chrome/instances`（返回当前用户可用实例的精简列表，不含 `InternalURL` 与密钥掩码）
  * `GET /api/chrome/instances/:id/status`（透传查询 `SLEEPING/WAKING/READY`、在线连接数与剩余休眠时间）
  * `POST /api/chrome/instances/:id/launch`（接收 `{ targetUrl }`，校验 URL 白名单后向 `AnGe-Chrome` 申请 30s Ticket 并返回 `{ launchUrl }`）
  * `POST /api/chrome/instances/:id/sleep`（手动立即休眠）
  * `POST /api/chrome/instances/:id/keepalive`（延长保活，如 1 小时 / 3 小时）

### 4.3 AnGe-Panel 前端交互落点（遵循 `AGENTS.md` 铁律）

1. **设置中心 → 「云浏览器」管理页（`CloudBrowserManage`）**：
   * 位于系统设置中心管理员分组，采用与 `OpenBoxManage` / `OidcManage` 一致的卡片列表 + `RoundCardModal` 编辑弹窗；
   * 密钥框配真实可用的「小眼睛」查看（30s 自动遮蔽）与一键复制；
   * 测试连接、保存、删除结果一律走顶部全局 `useMessage()`，删除确认走 `useDialog()`。
2. **首页书签与快捷入口**：
   * **书签右键菜单 / 悬浮快捷动作**：当存在至少 1 个可用云浏览器实例时，书签菜单新增「在云浏览器中打开」（多实例时二级菜单可选具体地区出口，默认走 `isDefault` 实例）；点击后由后端申请 Ticket 并在新标签页打开独立源云浏览器并直达该书签 URL。
   * **首页顶栏轻量状态弹窗（Popover）**：点击云浏览器图标可一眼看到各实例状态（休眠中 / 运行中 · 剩余 12 分钟休眠）、快捷输入任意网址直达、或一键点击「立即休眠」「延长 1 小时」。

---

## 五、多实例与多地区出口编排

解耦架构天然支持用户在 `AnGe-Panel` 中同时接入多台 `AnGe-Chrome` 节点：

| 实例示例 | 部署位置 | 典型用途 | 网络出口 | 休眠策略建议 |
| :--- | :--- | :--- | :--- | :--- |
| **家庭主路由出口** | 与 `AnGe-Panel` 同机（NAS / 软路由宿主机） | 访问家庭内网服务（PVE、ESXi、路由器后台）及共享家庭透明代理 | 宿主机默认出口（或指向 `Open-Box` 局域网代理端口） | `IDLE_TIMEOUT=15m`，`ALLOW_PRIVATE_URLS=true` |
| **东京出口** | 日本海外 VPS（2C2G） | 访问对节点地区/纯净度敏感的海外 AI 与流媒体服务 | VPS 原生直出 | `IDLE_TIMEOUT=10m`，`ALLOW_PRIVATE_URLS=false` |
| **美国出口** | 美国海外 VPS（2C2G） | 访问仅限美区的站点与开发者工具 | VPS 原生直出 | `IDLE_TIMEOUT=10m`，`ALLOW_PRIVATE_URLS=false` |

每个实例独立维护自己的 `/config` 数据卷（独立登录态与 Cookie）、独立的 `apiSecret` 与独立的休眠计时器，互不干扰；闲置节点全部处于 `SLEEPING` 零浏览器内存状态。
