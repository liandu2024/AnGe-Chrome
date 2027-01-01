# AnGe-Chrome 通用开放 REST API 规范 (`v1`)

**AnGe-Chrome** 是一个 100% 纯 Go 标准库构建的独立云端浏览器按需网关与真实 Chrome 诊断服务。任何外部系统（如 **Open-Box** 路由器控制面板、**AnGe-Panel** 导航工作台、自建监控探针、自动化巡检脚本或其他自托管面板）均可通过标准化 HTTP JSON API 实现：

1. **按需冷启与休眠编排**：无人使用时容器 `0 MB` 休眠，API 调用时秒级自动唤醒；
2. **真浏览器无痕排错诊断（`POST /api/v1/probe`）**：基于真实 Google Chrome 内核（真实 BoringSSL TLS/JA3/JA4 指纹、HTTP/2 & HTTP/3 协商、完整 V8 JS 执行引擎），在隔离无痕 `BrowserContext` 中采集重定向最终落地页、远端服务器 IP、DOM 标题与正文摘要、子资源失败明细、JS 控制台异常及 PNG 网页快照；
3. **30 秒免密桌面一键接管（`/launch?ticket=...`）**：遇到 Cloudflare 人机质询、登录验证码或复杂交互页面时，一行相对路径即可在浏览器弹出真实远程 Chrome 画面人工接管。

---

## 1. 认证、安全头与限流规则

### 1.1 Bearer API 密钥认证

所有 `/api/v1/*` 接口均要求携带后台签发的 `agc_*` 密钥或已启用的环境变量主密钥 `ANGE_CHROME_API_SECRET`。每枚密钥按其配置的精细权限范围（`browser:read`、`browser:launch`、`browser:control`、`browser:probe`）在所属命名空间内鉴权，缺少所需权限时返回 `403 insufficient_scope`；未指定权限的历史存量密钥及环境变量主密钥默认拥有全部 4 项权限。

```http
Authorization: Bearer <API_KEY>
Content-Type: application/json
```

> **安全边界**：所有 API 密钥均属于服务端到服务端（Server-to-Server / BFF）控制密钥，请勿硬编码在公开前端网页 JS 中。浏览器端应使用服务端换取的 30 秒一次性 `launchPath`（`/launch?ticket=...`）访问。

### 1.2 标准错误格式与状态码

JSON 请求体最多 64 KiB，须为单个完整对象。可省略请求体的接口仍接受空正文。选择工作区时，`userId`、`operatorId` 和 `workspaceKey` 不能为 `null`。

所有 API 响应均附带 `Cache-Control: no-store` 与 `Content-Type: application/json; charset=utf-8`。失败响应统一结构如下：

```json
{
  "error": "invalid_target_url",
  "message": "access to cloud metadata host \"metadata.google.internal\" is permanently blocked"
}
```

| HTTP 状态码 | `error` 枚举示例 | 触发原因与处理建议 |
| :---: | :--- | :--- |
| `400` | `invalid_json` / `invalid_target_url` / `invalid_wait_ms` / `invalid_timeout_ms` / `invalid_proxy_server` / `invalid_probe_options` / `invalid_keepalive` | 请求 JSON 格式错误、目标 URL 非 Web 协议或命中 SSRF 拦截、参数超出允许区间 |
| `401` | `unauthorized` | `Authorization: Bearer <secret>` 缺失、无效、已停用或过期 |
| `403` | `insufficient_scope` | 当前 API 密钥缺少该接口所需的精细权限 Scope（响应含 `requiredScope` 字段） |
| `405` | `method_not_allowed` | HTTP 方法不匹配（如对 `POST` 端点发起 `GET`） |
| `409` | `browser_not_ready` | 调用 `POST /api/v1/open` 且显式指定 `"wakeNow": false` 时，浏览器容器当前处于休眠态 |
| `429` | `capacity_reached` / `probe_concurrency_exceeded` | 活跃工作区达到上限且无法回收，或并发 `probe` 超过 `ANGE_CHROME_PROBE_MAX_CONCURRENCY`（默认 `2`）；请按 `Retry-After` 头退避重试 |
| `502` | `wake_failed` / `probe_failed` / `open_failed` / `cdp_list_failed` | 容器冷启动超时或内部 CDP 通信异常 |

### 1.3 内置安全与资源保护机制

- **URL SSRF 防护**：所有接收网址的接口（`tickets`、`open`、`probe`）永久硬拦截非 `http`/`https` 协议、云厂商元数据地址（`169.254.0.0/16`、`fe80::/10`、`fd00:ec2::254`、`metadata.google.internal` 等）与非标准十六进制/十进制变形 IP；当 `ANGE_CHROME_ALLOW_PRIVATE_URLS=false` 时进一步阻断 RFC1918 私网、Loopback 与 CGNAT 网段。
- **登录限流**　管理与独立口令登录保留 IP 失败限流。Bearer 鉴权失败返回 401，无效启动票据跳转到错误页。两者均不会锁定来源 IP。
- **探针并发硬限流**：单个 Chrome 渲染进程与无痕上下文会消耗百兆级内存，网关默认限制最多 **`2` 个并发 `probe`**（可通过 `ANGE_CHROME_PROBE_MAX_CONCURRENCY` 调整，范围 `1..32`），超限立即无阻塞返回 `429 probe_concurrency_exceeded`。

---

### 1.4 会话与清理

`POST /api/v1/sessions/revoke` 接收 `{"userId":"u_1001"}`，注销当前命名空间中该用户的桌面会话、未兑换票据和活跃串流。后续新票据仍可登录。删除工作区后即使使用相同 ID 重建，原 Cookie 仍然失效。磁盘上的 Chrome 用户数据会保留。

管理员吊销密钥时，`DELETE /admin/api/keys/{id}` 返回 `cleanedWorkspaces` 和 `failedWorkspaces`。失败数大于零时，密钥已经吊销，请在概览中重试失败项。若命名空间仍有其他密钥，网关保留其工作区和策略。直接删除工作区时，若容器已回收但记录未能保存，返回 `500 workspace_record_delete_failed` 和 `containerRemoved: true`。浏览器用户目录会保留，可在存储恢复后重试。升级前的旧 Cookie 没有签发密钥标识，如需在共享命名空间作废旧会话，请执行工作区注销。

## 2. 接口契约全集

| 方法 | 路径 | 用途摘要 | 是否触发容器唤醒 / 刷新活跃计时 |
| :---: | :--- | :--- | :--- |
| `GET` | `/api/v1/whoami` | 当前 API Key 身份、生效命名空间策略摘要与 `capabilities` 能力协商列表 | 否（纯只读） |
| `GET` | `/api/v1/health` | 网关存活探针、驱动类型、容器状态与 `capabilities` 能力协商列表 | 否（纯只读，不影响闲置休眠） |
| `GET` | `/api/v1/status` | 详细生命周期快照（活跃桌面连接数、距离休眠倒计时、保活锁） | 否（纯只读，不影响闲置休眠） |
| `GET` | `/api/v1/tabs` | 查看主浏览器当前打开的页面标签列表（脱敏，不含内部调试地址） | 否（非 `READY` 时直接返回空数组） |
| `PUT` / `DELETE` | `/api/v1/workspaces/proxy` | **内存态热切工作区代理桥**（`verifyOnly` 双向连通自检、Managed Policy 零重启联动、解绑恢复直连） | 否（不触发唤醒；`READY` 时顺带冲刷网络缓存） |
| `GET` | `/api/v1/workspaces/telemetry` | **Browser 级全 Target 脱敏网络遥测**（`200` 域名环形快照或 `stream=1` `300ms` 节流 SSE 流） | 否（非 `READY` 时返回空快照；SSE 期间自动续期代理租约） |
| `POST` | `/api/v1/workspaces/telemetry/clear` | 清空工作区内存遥测域名表（保留全部 Cookie 与登录态，可选 `reload: true`） | 否 |
| `POST` | `/api/v1/workspaces/reload` | 当前活跃标签页可选清空网络缓存 + 硬刷新或历史后退/前进（`reload` / `back` / `forward`） | 否（要求 `READY`） |
| `POST` | `/api/v1/workspaces/reset` | **结束排错清痕并休眠**：清空 Cookie/缓存/站点存储、关闭多余页签、解绑代理桥并停止容器 | 立即清痕并进入 `SLEEPING` |
| `POST` | `/api/v1/open` | 在主浏览器打开目标网址（可按需自动唤醒） | 是 |
| `POST` | `/api/v1/probe` | **真浏览器排错诊断探针**（默认无痕隔离上下文，可选截图/指定代理/保留标签接管） | 是 |
| `POST` | `/api/v1/tickets` | 签发 30 秒一次性免密桌面访问票据（`/launch?ticket=...`） | 默认唤醒（`wakeNow` 可控） |
| `POST` | `/api/v1/wake` | 异步预热唤醒浏览器容器 | 是 |
| `POST` | `/api/v1/sleep` | 立即优雅刷盘关闭 Chrome 并停止浏览器容器（内存归零） | 立即休眠并清除保活锁 |
| `POST` | `/api/v1/keepalive` | 设置或清除（`minutes: 0`）临时免休眠保活锁 | 锁定保活截止时间 |

---

### 2.1 `GET /api/v1/health` & `GET /api/v1/whoami` — 健康检查与能力协商

- **`GET /api/v1/health`（Scope: `browser:read`）响应 `200 OK`**：
  ```json
  {
    "ok": true,
    "version": "0.4.8",
    "driver": "selkies",
    "poolEnabled": true,
    "targetContainer": "ange-chrome-browser",
    "state": "SLEEPING",
    "capabilities": [
      "workspace_proxy_v1",
      "cdp_telemetry_v1",
      "embed_proxy_v1",
      "workspace_reset_v1"
    ]
  }
  ```
  - `state` 取值：`SLEEPING` | `WAKING` | `READY` | `DRAINING` | `ERROR`。
  - `GET /api/v1/whoami`（任意有效 API Key 即可调用）同样返回上述 `capabilities` 数组，并附带 `keyId`、`namespace`、`effectiveNamespace`、`scopes`、`defaultUiMode`、`newTabMediaPolicy`、`singleTabMode` 等元数据，供上游面板做无副作用双向能力协商。

---

### 2.2 `GET /api/v1/status` — 生命周期运行态快照

- **响应 `200 OK`**：
  ```json
  {
    "state": "READY",
    "activeWs": 1,
    "lastActiveAt": 1766048100,
    "idleTimeoutSec": 900,
    "disconnectGraceSec": 120,
    "sleepInSec": 895,
    "keepAliveUntil": null,
    "lastError": ""
  }
  ```
  - 当管理后台或 `ANGE_CHROME_IDLE_TIMEOUT=0` 关闭自动休眠时，`idleTimeoutSec` 为 `0` 且 `sleepInSec` 为 `null`（容器唤醒后常驻运行，仍支持调用 `POST /api/v1/sleep` 手动立即休眠）。

---

### 2.3 `GET /api/v1/tabs` — 查询当前主浏览器标签页

- **行为**：
  - 当容器处于 `SLEEPING` / `WAKING` / `DRAINING` 时，**不会**唤醒容器，立即返回 `200 OK` 及空数组 `tabs: []`；
  - 当容器处于 `READY` 时，查询本机环回 CDP `/json/list` 并过滤 `type == "page"`，仅输出脱敏字段 `id`、`title`、`url`（**绝不暴露 `webSocketDebuggerUrl`**）。
- **响应 `200 OK`**：
  ```json
  {
    "state": "READY",
    "tabs": [
      {
        "id": "E41F8A9C2B...",
        "title": "Google",
        "url": "https://www.google.com/"
      }
    ]
  }
  ```

---

### 2.4 `POST /api/v1/open` — 在主浏览器打开目标网址

- **请求体**：
  ```json
  {
    "url": "https://www.google.com",
    "wakeNow": true
  }
  ```
  - `url`（必填）：目标 Web 网址；
  - `wakeNow`（可选，默认 `true`）：若容器正在休眠则同步唤醒并在就绪后打开页面（若主浏览器仅有 1 个空白起始标签页会自动原地复用）；若设为 `false` 且容器未处于 `READY`，返回 `409 browser_not_ready`。
- **响应 `200 OK`**：
  ```json
  {
    "ok": true,
    "state": "READY",
    "url": "https://www.google.com",
    "singleTabMode": false
  }
  ```

---

### 2.5 `POST /api/v1/probe` — 真浏览器排错诊断接口（核心接口）

专为弥补传统 HTTP/TCP 探针（`curl` / `sing-box urltest` / `mihomo delay`）无法检测 **真实 Chrome TLS 指纹拦截、JavaScript 重定向、Cloudflare Turnstile / WAF 质询页、流媒体/AI 站点地区封锁提示页、前端静态资源加载失败** 的盲区而设计。

- **请求体**：
  ```json
  {
    "url": "https://www.google.com",
    "waitMs": 2000,
    "timeoutMs": 20000,
    "screenshot": false,
    "proxyServer": "",
    "keepTab": false,
    "caller": "open-box"
  }
  ```

| 字段 | 类型 | 默认值 | 约束与说明 |
| :--- | :---: | :---: | :--- |
| `url` | `string` | 必填 | 待诊断网址（经 `ValidateTargetURL` 校验） |
| `waitMs` | `int` | `1500` | 页面 `Page.loadEventFired` 触发后额外等待 JS 渲染与异步请求的毫秒数，范围 `[0, 10000]` |
| `timeoutMs` | `int` | `20000` | 单次探针执行超时（不含容器首次冷启动耗时），范围 `[3000, 45000]` |
| `screenshot` | `bool` | `false` | 是否抓取渲染完成后的视口 PNG 截图（Base64 编码返回于 `screenshotBase64`） |
| `proxyServer` | `string` | `""` | 可选单次隔离代理（格式：`<scheme>://<host>:<port>`，协议支持 `http`、`https`、`socks5`、`socks4`）。默认放行所有合法代理地址（云元数据与链路本地网段始终硬拦截）；不可与 `keepTab: true` 同时使用 |
| `keepTab` | `bool` | `false` | `false`（默认）：创建无 Cookie 的隔离无痕 `BrowserContext`，探测完毕立即销毁上下文与标签页，零状态残留、不污染主浏览器；`true`（要求 `proxyServer == ""`）：在主浏览器打开并保留该标签页，同时在响应中签发 30 秒一次性 `launchPath` 供人工一键接管 |
| `caller` | `string` | `""` | 调用方标识（如 `"open-box"`、`"ange-panel"`、`"cli"`），用于接管票据会话标记 |

- **响应 `200 OK`**：
  ```json
  {
    "ok": true,
    "url": "https://www.google.com",
    "finalUrl": "https://www.google.com/",
    "status": 200,
    "statusText": "OK",
    "mimeType": "text/html",
    "remoteIp": "142.250.xxx.xxx",
    "title": "Google",
    "textSnippet": "Google 搜索 手气不错 ...",
    "elapsedMs": 1420,
    "failedRequests": [],
    "consoleErrors": [],
    "screenshotBase64": "",
    "launchPath": ""
  }
  ```
  - **字段解读**：
    - `ok`：主文档导航无底层网络错误（如 `net::ERR_PROXY_CONNECTION_FAILED`）且主文档 HTTP 状态码位于 `200..399` 时为 `true`；若目标站点返回 `403`（如 WAF 拦截页）或连接重置，HTTP 接口本身仍返回 `200 OK`，同时 `ok` 为 `false`，并完整附带拦截页的 `status`、`title`、`textSnippet`、`failedRequests` 与可选 `screenshotBase64`。
    - 主文档在等待期限内没有 HTTP 响应时，返回 `ok=false` 和 `status=0`，诊断信息见 `failedRequests`。
    - `finalUrl`：经历 301/302 跳转及前端 `history` / `location` 跳转后的真实地址（可用于识别是否被重定向至 `/sorry/index`、`/cdn-cgi/challenge` 或地区不支持落地页）。
    - `remoteIp`：Chrome 实际建连的远端 IP（走透明代理/FakeIP 或 SOCKS5 远端解析时反映连接出口特征）。
    - `textSnippet`：渲染后 `document.body.innerText` 去首尾空白的前 600 字符摘要。
    - `failedRequests`：最多前 20 条加载失败或 HTTP ≥ 400 的请求（含 `url`、`type`、`status`、`errorText`）。
    - `consoleErrors`：最多前 20 条 `console.error` 与未捕获 `Runtime.exceptionThrown` 错误信息。
    - `launchPath`：当 `keepTab: true` 时返回 `/launch?ticket=<30s一次性票据>`，拼接到 AnGe-Chrome 外部访问根地址后即可在浏览器直接打开远程桌面。

---

### 2.6 `POST /api/v1/tickets` — 签发 30 秒一次性免密桌面票据

- **请求体**：
  ```json
  {
    "targetUrl": "https://www.google.com",
    "operatorId": "",
    "caller": "open-box",
    "wakeNow": true,
    "keepAliveMin": 0
  }
  ```
  - `targetUrl`（可选）：兑换票据后自动打开的目标网址（留空则仅打开当前浏览器桌面）；
  - `operatorId` / `caller`（可选）：操作者或调用系统标识（`operatorId` 为空时自动回退采用 `caller`）；
  - `wakeNow`（可选，默认 `true`）：签票瞬间即并发异步触发容器唤醒；
  - `keepAliveMin`（可选，默认 `0`）：顺带设置临时免休眠分钟数（上限 `ANGE_CHROME_KEEPALIVE_MAX_MIN`）。
- **响应 `200 OK`**：
  ```json
  {
    "ticket": "t1_...",
    "expiresIn": 30,
    "state": "WAKING",
    "launchPath": "/launch?ticket=t1_...",
    "singleTabMode": false
  }
  ```
  外部前端只需在新窗口打开 `<ANGE_CHROME_PUBLIC_URL> + data.launchPath`，网关验证一次性票据后立即 `302` 剥离 URL 票据、种下独立源 `HttpOnly` 会话 Cookie，若容器正在冷启动则自动展示 SSE 实时进度等待页，就绪后无缝切入远程 Chrome 桌面。

---

### 2.7 `POST /api/v1/wake`、`POST /api/v1/sleep`、`POST /api/v1/keepalive`

唤醒和休眠均接受空请求体或 JSON 对象。传入 `{"userId":"alice"}` 可选择工作区。省略 `userId` 时沿用 `operatorId`，两者均未指定时使用当前命名空间的 `_shared`。JSON 格式错误或 ID 类型错误会返回 `400 invalid_json`，不会改变任何工作区状态。

- `POST /api/v1/wake` 成功返回 `200 OK`，状态为 `WAKING` 或 `READY`。
- `POST /api/v1/sleep` 会主动断开远程流，调用 CDP `Browser.close` 刷盘后停止容器并清除保活锁。成功返回 `200 OK`，状态为 `SLEEPING`。
- `POST /api/v1/keepalive` 接受 `{"minutes":60}`，返回 `{"keepAliveUntil":1766051700}`。传入 `{"minutes":0}` 清除保活，响应字段为 `null`。

容量达到上限时，容器池仅回收没有活跃桌面连接、没有在途探针、也没有有效保活锁的空闲工作区。没有可回收工作区时，新唤醒请求会收到容量不足错误。

---

### 2.8 `PUT / DELETE /api/v1/workspaces/proxy` — 内存态热切代理桥与零重启策略同步

- **功能分类**：`browser:control`
- **`PUT /api/v1/workspaces/proxy` 请求体**：
  ```json
  {
    "userId": "openbox-diag",
    "proxyServer": "<socks5-or-http-upstream-with-optional-user:pass>",
    "ttlSec": 180,
    "allowPrivate": false,
    "verifyOnly": false
  }
  ```
  - `proxyServer`：支持 `socks5` 与 `http` 上游（可内嵌 `user:pass@host:port`），默认放行所有合法代理地址（云元数据与链路本地网段始终硬拦截，不可达返回 `502 upstream_proxy_unreachable`）。
  - `verifyOnly: true`：仅验证网关到上游代理的 TCP / 握手可达性，不修改工作区代理绑定与 Managed Policy，返回脱敏地址 `{ "ok": true, "verified": true, "upstream": "..." }`。
  - `verifyOnly: false`：在网关侧绑定/原子热更新本地免密 SOCKS5 代理桥（主动切断存量在途连接，迫使 Chrome 立即放弃旧 HTTP/2 连接池），同时将 `ProxySettings`、`QuicAllowed: false`、`WebRtcIPHandling: "disable_non_proxied_udp"` 写入命名空间 `ange-chrome.json`，Chrome `inotify` 1 秒内零重启热生效。所有日志与响应均自动抹除账密。
  - 同一代理续租时，若策略文件同步失败，返回 `500 proxy_policy_sync_failed`，保留原监听器和连接，后续可重试。全局或命名空间策略禁止访问私网后，已开启私网访问的代理桥会立即关闭旧连接并应用限制。重新放宽策略后，须再次显式请求 `allowPrivate: true` 才能启用。
- **`DELETE /api/v1/workspaces/proxy`**：立即解绑当前命名空间代理桥、切断在途连接并从 `ange-chrome.json` 移除代理策略恢复直连。租约到期（且无活跃桌面 WebSocket）或工作区 `sleep`/`reset` 后空闲时亦会自动解绑回收。

---

### 2.9 `GET /api/v1/workspaces/telemetry`、`/telemetry/clear`、`/reload`、`/reset`

- **`GET /api/v1/workspaces/telemetry?userId=...&stream=1&sinceSeq=0`（Scope: `browser:read`）**：
  - 通过 Browser 级 `Target.setAutoAttach(flatten: true)` 对 `page`、`iframe`（跨源 OOPIF）、`worker`、`service_worker`、`shared_worker` 开启零载荷缓冲 `Network.enable`；
  - 彻底丢弃 URL 内嵌账密、Query 参数、Fragment、Headers、Cookies 与 Body，仅按规范化小写域名聚合到最多 `200` 个域名的有界环形表（满额时优先淘汰最早且 `failCount == 0` 的域名，每个域名最多保留 3 条脱敏 `samplePaths`）；
  - 非 `READY` 且非 SSE 请求时绝不触发唤醒，直接返回 `{ "state": "SLEEPING", "seq": 0, "activeUrl": "", "activeTitle": "", "domains": [] }`；
  - 当传入 `stream=1`（或 `Accept: text/event-stream`）时，按 `300ms` 节流推送 `event: telemetry` JSON 帧，每 `15s` 发送 `: keepalive`，并在连接期间自动调用 `proxyBridge.Touch(ns)` 续期代理租约。SSE 首帧提供完整快照。收到 `reset: true` 时，应以该帧替换本地域名列表。
- **`POST /api/v1/workspaces/telemetry/clear`（Scope: `browser:control`）**：仅清空内存遥测域名表（保留浏览器全部 Cookie 与登录态），可选 `"reload": true` 顺带刷新当前页面，返回 `{ "ok": true, "seq": <newSeq> }`。清空成功但刷新失败时，返回 `502 cdp_reload_failed`，`seq` 仍为清空后的序号。
- **`POST /api/v1/workspaces/reload`（Scope: `browser:control`）**：支持 `{ "userId": "...", "ignoreCache": true, "clearBrowserCache": true, "action": "reload" | "back" | "forward" }` 驱动网络缓存清理、硬刷新或历史后退/前进。
- **`POST /api/v1/workspaces/reset`（Scope: `browser:control`）**：当工作区处于 `READY` 时经 CDP 执行 `Network.clearBrowserCookies`、`Network.clearBrowserCache`、`Storage.clearDataForOrigin` 并关闭多余页签，清空遥测缓冲、解绑空闲命名空间代理桥后调用 `SleepNow` 停止容器，返回 `{ "ok": true, "state": "SLEEPING" }`。站点存储清理仅覆盖当前打开的 HTTP(S) 页面源。若清痕失败，仍尝试休眠。休眠成功但清痕未完成时返回 `502 cdp_reset_failed` 和 `state: "SLEEPING"`。

---

### 2.10 双模受控嵌入（跨源 `AppPolicy.frameAncestors` + 同源 `X-AnGe-Embed-*` HMAC 反代协议）

1. **跨源受控 `<iframe>` 模式（`AppPolicy.frameAncestors`）**：
   - 在命名空间独立策略中配置 `frameAncestors`（合法 Origin 列表，禁止 `*` 通配符）后，该命名空间下的浏览器响应移除 `X-Frame-Options: DENY`，改为输出 `Content-Security-Policy: frame-ancestors 'self' <origins...>`；
   - 在 HTTPS 请求（或受信任反代 `X-Forwarded-Proto: https`）下签发 `ange_chrome_sid` 时自动附加 `SameSite=None; Secure; Partitioned`（CHIPS 分区 Cookie），未配置 `frameAncestors` 的常规命名空间保持 `X-Frame-Options: DENY` 与 `SameSite=Lax` 不变。
2. **同源零拷贝反代模式（`X-AnGe-Embed-*`）**：
   - 上游同源面板剥离路径前缀（如 `/_chrome`）反代到网关时附加 `X-AnGe-Embed-Prefix: /_chrome`、`X-AnGe-Embed-Ts`（Unix 秒，`±300s` 防重放）、`X-AnGe-Embed-User`、可选 `X-AnGe-Embed-Key-Id` 以及 `X-AnGe-Embed-Sig`（以有效的 `agc_*` 密钥全文作为 HMAC-SHA256 key 对 `prefix + "\n" + ts + "\n" + userId` 计算的 hex 或 base64url 签名）；
   - 验签通过后免 `/launch?ticket=` 二次跳转直通工作区会话，输出 `Content-Security-Policy: frame-ancestors 'self'`，内部 `302` 跳转自动冠以 `embedPrefix`，并在 HTML `<head>` 注入 `<base href="/_chrome/">` 与同源子路径重写微垫片（覆盖 `fetch`、`XMLHttpRequest`、`WebSocket`、`EventSource`、`sendBeacon`、`history`）；
   - 携带 `X-AnGe-Embed-Profile: troubleshoot`（或同源 `embedPrefix` 激活时）自动下发排错轻量高清晰流档位（`15 fps`、`2 Mbps`、`videoCrf: 26`、`usePaintOver: true`、`paintOverCrf: 14`）。

---

## 3. 典型场景：与 Open-Box 联动做真浏览器节点排错

在软路由代理运维（如 **Open-Box**）中，经常出现 **`urltest` 延迟测试显示 60ms 绿灯，但用户实际浏览器打不开网页** 的棘手情况（常见原因：出口 IP 被 Cloudflare 弹盾、搜索引擎触发 `/sorry` 验证码、AI 站点提示地区不支持、QUIC/MTU 黑洞导致大包 JS 卡死、分流规则把关键静态 CDN 分流到了错误的出口）。

通过对接 AnGe-Chrome，Open-Box 可以提供 **「一键真浏览器诊断 + 远程桌面接管」** 两段式闭环体验：

### 第一步：部署准备（无需配置代理白名单）

`v0.4.1` 起已取消动态上游代理白名单限制，已鉴权 API Key 可在诊断时由 Open-Box 直接指定路由器本地或内网代理端口，开箱即用（云元数据与链路本地网段仍受底层硬拦截保护）。

### 第二步：后台自动无痕诊断（`keepTab: false`）

用户在 Open-Box 面板点击某个节点或目标站点的「真浏览器排错」按钮，Open-Box Go 后端调用 `POST /api/v1/probe`：

```bash
curl -sS -X POST "${ANGE_CHROME_ENDPOINT}/api/v1/probe" \
  -H "Authorization: Bearer ${ANGE_CHROME_API_SECRET}" \
  -H "Content-Type: application/json" \
  -d '{
    "url": "https://www.google.com",
    "waitMs": 2500,
    "timeoutMs": 25000,
    "screenshot": true,
    "proxyServer": "socks5://openbox.lan:7890",
    "keepTab": false,
    "caller": "open-box"
  }'
```

Open-Box 即可在诊断弹窗中直观呈现：
- **真实 HTTP 状态与最终 URL**：例如 `status: 403`、`title: "Just a moment..."`（一眼确认命中 Cloudflare 质询）或重定向到了风控验证页；
- **子资源故障定位**：从 `failedRequests` 一眼看出是主站不通，还是某个静态 CDN 的 JS 脚本加载超时（`net::ERR_TIMED_OUT`）导致白屏；
- **真实渲染画面**：直接将 `data:image/png;base64,${screenshotBase64}` 渲染在诊断报告卡片内，所见即所得，且无痕 `BrowserContext` 已自动销毁，零 Cookie 残留。

### 第三步：遇到验证码或复杂页面，一键弹出真 Chrome 人工接管（`keepTab: true`）

当诊断发现目标站点需要手动完成一次人机验证、同意 Cookie 横幅或交互式登录调试（走默认透明代理路由）时，Open-Box 调用：

```bash
curl -sS -X POST "${ANGE_CHROME_ENDPOINT}/api/v1/probe" \
  -H "Authorization: Bearer ${ANGE_CHROME_API_SECRET}" \
  -H "Content-Type: application/json" \
  -d '{
    "url": "https://www.google.com",
    "waitMs": 1000,
    "keepTab": true,
    "caller": "open-box"
  }'
```

将返回的 `launchPath`（如 `/launch?ticket=t1_...`）拼接到 AnGe-Chrome 外部访问根地址并在新标签页打开，用户无需输入任何密码即可直接进入刚才已打开该网页的真实 Chrome 远程桌面完成交互；关闭页面闲置 15 分钟后，AnGe-Chrome 自动优雅刷盘休眠回 `0 MB`。

---

## 4. Go 标准库客户端接入示例

以下示例仅使用 Go 标准库，可直接复制到 `Open-Box`、`AnGe-Panel` 或任何 Go 服务中：

```go
package chromeclient

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type Client struct {
	BaseURL   string
	APISecret string
	HTTP      *http.Client
}

type ProbeRequest struct {
	URL         string `json:"url"`
	WaitMs      int    `json:"waitMs,omitempty"`
	TimeoutMs   int    `json:"timeoutMs,omitempty"`
	Screenshot  bool   `json:"screenshot,omitempty"`
	ProxyServer string `json:"proxyServer,omitempty"`
	KeepTab     bool   `json:"keepTab,omitempty"`
	Caller      string `json:"caller,omitempty"`
}

type FailedRequest struct {
	URL       string `json:"url"`
	Type      string `json:"type"`
	Status    int    `json:"status"`
	ErrorText string `json:"errorText"`
}

type ProbeResponse struct {
	OK               bool            `json:"ok"`
	URL              string          `json:"url"`
	FinalURL         string          `json:"finalUrl"`
	Status           int             `json:"status"`
	StatusText       string          `json:"statusText"`
	MimeType         string          `json:"mimeType"`
	RemoteIP         string          `json:"remoteIp"`
	Title            string          `json:"title"`
	TextSnippet      string          `json:"textSnippet"`
	ElapsedMs        int64           `json:"elapsedMs"`
	FailedRequests   []FailedRequest `json:"failedRequests"`
	ConsoleErrors    []string        `json:"consoleErrors"`
	ScreenshotBase64 string          `json:"screenshotBase64"`
	LaunchPath       string          `json:"launchPath"`
}

func (c *Client) Probe(ctx context.Context, reqBody ProbeRequest) (*ProbeResponse, error) {
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 60 * time.Second}
	}
	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, err
	}

	endpoint := strings.TrimRight(c.BaseURL, "/") + "/api/v1/probe"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.APISecret)
	req.Header.Set("Content-Type", "application/json")

	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		var apiErr struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&apiErr)
		return nil, fmt.Errorf("ange-chrome probe HTTP %d (%s): %s", resp.StatusCode, apiErr.Error, apiErr.Message)
	}

	var out ProbeResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out, nil
}
```
