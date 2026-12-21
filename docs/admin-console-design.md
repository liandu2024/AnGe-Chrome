# AnGe-Chrome 独立管理后台（Admin Console）完整技术设计文档

* **Status:** Draft — Ready for Architecture & Stitch UI Review
* **Date:** 2026-12-18
* **Target Workspace:** `AnGe-Chrome`
* **Companion Docs:** [`docs/design.md`](./design.md) · [`docs/api.md`](./api.md)
* **Hard Invariants:** 100% 纯 Go 标准库（零第三方 `require`） · `scratch` 静态镜像 `< 15 MB` · 休眠态常驻内存 `< 10 MiB` · `gateway` 容器保持 `read_only: true`

---

## 一、设计背景、核心目标与入口隔离架构

### 1.1 背景与设计目标

随着 `AnGe-Chrome` 演进为面向任意外部系统（`AnGe-Panel`、`Open-Box` 真浏览器节点排错、自动化巡检脚本与独立自托管用户）的**通用云浏览器服务**，纯靠 SSH 登录服务器手改 `.env` 并重启容器已无法满足日常运维诉求：

1. **多系统接入需要独立具名 API Key 与最小权限隔离**：例如给 `AnGe-Panel` 授予全权接入，给 `Open-Box` 仅授予排错探针与接管票据权限，给监控脚本仅授予只读状态权限，且支持随时单枚停用、设有效期或吊销，互不牵连。
2. **真浏览器排错需要可视化交互实验室**：运维人员在排查软路由分流、Cloudflare 质询或白屏故障时，需要直接在网页表单输入 URL 与代理地址、实时预览 Chrome 渲染 PNG 快照、失败请求瀑布与 Console 报错，并能一键切入远程 Chrome 桌面人工接管。
3. **运行策略调整需要热生效与可审计**：调整闲置休眠时长、允许的探针代理白名单（`allowedProbeProxies`）、临时延长保活、查看谁在何时调用了探针或查看了密钥明文，都应当在可视化后台免重启完成。

为此，我们在**不破坏任何既有铁律（零外部依赖、`< 15 MB` 镜像、`< 10 MiB` 休眠内存、`read_only: true` 安全加固、云浏览器根路径 `/` 100% 纯净透传）**的前提下，内建轻量级独立管理后台 **AnGe-Chrome Admin Console**。

---

### 1.2 路由空间隔离与双会话域隔离（绝不侵入云浏览器画面）

上游 Selkies（及 KasmVNC）Web 客户端对根路径 `/`、静态资源以及 `/websockets`、`/api/websockets` 等根级相对路径有强假设。管理后台严格收敛在专属 `/admin` 命名空间下，与数据面和控制面形成**三平面正交隔离**：

```mermaid
flowchart TB
    subgraph Browser["管理员 / 调用方浏览器"]
        ADMIN_UI["管理后台 UI<br/>GET /admin (embed.FS 原生 ESM)"]
        DESKTOP_UI["云浏览器远程桌面<br/>GET / + WSS (Selkies 画面)"]
    end

    subgraph External["外部系统服务端 (AnGe-Panel / Open-Box / CLI)"]
        EXT_CALLER["Authorization: Bearer agc_..."]
    end

    subgraph Gateway["AnGe-Chrome 纯 Go 网关 (read_only: true, < 10 MiB 休眠内存)"]
        MUX["net/http 顶层路由分发与安全头"]
        ADMIN_PLANE["管理平面 (/admin & /admin/api/*)<br/>- 仅认 ange_chrome_admin_sid (Path=/admin)<br/>- 硬拒 API Key / 硬拒桌面普通 Cookie<br/>- 强制 X-AnGe-Admin: 1 防 CSRF + no-store"]
        OPEN_API["开放 API 平面 (/api/v1/*)<br/>- 仅认 Bearer API Key (多 Key + Scopes 校验)<br/>- 兼容 .env 主密钥平滑过渡"]
        STREAM_PLANE["画面串流平面 (/launch, /waking*, /)<br/>- 认 ange_chrome_sid (Path=/)<br/>- 剥离网关 Cookie 后反代 127.0.0.1:3000"]
        STORE["原子持久化层 (/data)<br/>- /data/seal.key (0600, AES-256-GCM 主密钥)<br/>- /data/state.json (0600, 原子写 + 内存缓存)"]
    end

    ADMIN_UI -- "Cookie: ange_chrome_admin_sid" --> MUX --> ADMIN_PLANE
    EXT_CALLER -- "Bearer agc_..." --> MUX --> OPEN_API
    DESKTOP_UI -- "Cookie: ange_chrome_sid" --> MUX --> STREAM_PLANE
    ADMIN_PLANE <--> STORE
    OPEN_API <--> STORE
```

#### 关键隔离红线

1. **URL 路径严格不冲突**：
   - `/admin`、`/admin/assets/*`：管理后台前端静态资源（由 Go `embed.FS` 内存直出）；
   - `/admin/api/*`：管理后台专属 JSON 接口；
   - `/api/v1/*`：面向外部系统的 Bearer API Key 接口；
   - `/launch`、`/waking*`、`/error`、`/login`、`/logout` 及兜底 `/`：100% 保持现有云浏览器画面串流与 Ticket 兑换行为不变。
2. **双 Cookie 会话域物理隔离（防越权提权）**：
   - **桌面会话 Cookie（既有）**：`ange_chrome_sid`（`Path=/`），由外部面板普通用户通过 `/launch?ticket=...` 兑换获得，**仅拥有访问云浏览器远程桌面的权限，访问 `/admin/api/*` 一律返回 `401`**。
   - **管理员会话 Cookie（新增）**：`ange_chrome_admin_sid`（`Path=/admin`；`HttpOnly; SameSite=Lax; Secure=auto`），仅在通过管理员口令登录 `/admin`（或首次初始化设密）后签发；由于 `Path=/admin`，浏览器在访问根路径 `/` 的 Selkies 画面或 WebSocket 时**甚至不会发送该 Cookie**，天然无需在反代层额外剥离（反代层仍同步把 `ange_chrome_admin_sid` 加入 `StripGatewayCookie` 双重保险）。
3. **`/admin/api/*` 永不接受 API Key**：
   - 即便持有拥有全部 4 项 `scopes` 的全权 `agc_*` API Key 或 `.env` 主密钥，调用任何 `/admin/api/*`（尤其是创建密钥、修改白名单、`reveal` 查看明文）一律直接返回 `403 {"error": "admin_session_required"}`。

---

### 1.3 首次启动初始化向导（Zero-CLI Setup）与口令优先级

为彻底告别「部署前必须先跑命令行算哈希、手填 3 个随机密钥到 `.env`」的繁琐流程，启用 `/data` 持久化卷后支持开箱即用初始化：

1. **基础密钥自动兜底（`.env` 变为可选）**：
   - 启动时首先加载或原子生成 `/data/seal.key`（32 字节 CSPRNG）。
   - 若环境变量未设置 `ANGE_CHROME_SESSION_SECRET`，网关自动使用 `HMAC-SHA256(sealKey, "ange-chrome-session-secret-v1")` 派生稳定的 32 字节会话签名密钥（重启不掉登录态）；若 `.env` 显式配置了 `ANGE_CHROME_SESSION_SECRET`，优先使用环境变量值。
   - `ANGE_CHROME_API_SECRET` 变为**可选**：未设置时，网关正常启动，由管理员进入 `/admin` 可视化创建具名 API Key。
2. **管理员口令三级解析优先级**：
   - **优先级 1（最高）**：`/data/state.json` 中的 `admin.passwordHash`（管理员在初始化向导设置或在后台「运行设置」中修改后的 PBKDF2-SHA256 哈希，修改后**免重启立即生效**，并递增 `admin.passwordVersion` 使所有旧管理员 Cookie 即刻失效）。
   - **优先级 2（兼容回退）**：当 `state.json` 中 `admin.passwordHash` 为空，但 `.env` 配置了 `ANGE_CHROME_STANDALONE_PASSWORD_HASH` 时，直接采用该环境变量哈希作为 `/admin` 登录口令（老用户平滑升级无需重复初始化）。
   - **优先级 3（首次初始化态 `setupRequired = true`）**：两者均为空时，打开 `/admin` 自动渲染**「首次启动初始化向导」**：
     - 引导管理员设置高强度管理员口令（最少 8 位，密码框配备输入后可用的「小眼睛」明文切换与一键复制按钮）；
     - 提交 `POST /admin/api/auth/setup`（服务端互斥锁原子检查 `setupRequired == true`，写入 `admin.passwordHash` 后该接口永久关闭返回 `409 setup_already_completed`）；
     - 设密成功瞬间直接签发 `ange_chrome_admin_sid` 会话 Cookie 进入 `/admin` 概览页，并可一键创建首枚 API Key。

---

## 二、零外部依赖持久化与密钥封存设计（`/data` 卷）

### 2.1 容器只读加固下的 `/data` 挂载与权限模型

延续 `gateway` 容器现有的最高等级安全基线（`FROM scratch`、`user: "65534:65534"`、`read_only: true`、`cap_drop: [ALL]`、`no-new-privileges:true`），仅新增一个专属网关状态目录挂载，且**绝不挂载给 `browser` 或 `socket-proxy` 容器**：

```yaml
  gateway:
    # ... 保持现有 user: "65534:65534", read_only: true, cap_drop: [ALL] 不变
    volumes:
      - socket-proxy-run:/var/run/docker-proxy
      - ./data/gateway:/data
    environment:
      - ANGE_CHROME_DATA_DIR=/data
```

- **宿主机目录属主处理**：
  - `gateway` 以 `65534:65534`（`nobody:nogroup`）运行且无 `CAP_DAC_OVERRIDE` 能力，因此宿主机 `./data/gateway` 必须对 UID `65534` 可读写（推荐权限 `0700`，属主 `65534:65534`）。
  - `scripts/install.sh` 自动执行：`mkdir -p "${DEPLOY_DIR}/data/gateway" && chown 65534:65534 "${DEPLOY_DIR}/data/gateway" && chmod 700 "${DEPLOY_DIR}/data/gateway"`。
  - 若用户手动 `docker compose up -d` 导致 `./data/gateway` 被 Docker Daemon 默认创建为 `root:root 0755`，网关启动自检发现 `/data` 不可写时，在日志输出明确的一行修复命令：`chown -R 65534:65534 ./data/gateway && chmod 700 ./data/gateway`。

---

### 2.2 `/data/seal.key` 本地主密钥与 AES-256-GCM 域绑定封存

为实现「列表永不回显明文、点击小眼睛经管理员审计接口按需解密查看明文」，参考成熟 KMS 信封思路，将**封存主密钥（KEK）**与**状态数据文件**物理分离：

1. **主密钥生命周期（`/data/seal.key`）**：
   - 权限固定为 `0600`，内容为 `crypto/rand` 生成的 32 字节原始随机密钥（落盘编码为 `ange-seal-v1:<43字符Base64URL>` + `\n`，便于版本识别与完整性校验）。
   - **首次生成**：仅当 `os.Stat("/data/seal.key")` 返回 `os.ErrNotExist` 时，通过临时文件写入 + `fsync` + `os.Link` / 原子创建（防并发覆盖）生成。
   - **只读加载不静默覆盖（Fail-Closed）**：一旦 `/data/seal.key` 已存在但损坏或权限异常，加载报错并将所有已存密钥标记为 `sealState: "unreadable"`，**绝不静默生成新 `seal.key` 覆盖原文件**。
   - **流转与重置边界**：任何配置导出/备份接口绝不包含 `seal.key`；仅当管理员执行显式「恢复出厂设置」或手动删除 `/data` 时一并销毁。
   - 可选环境变量覆盖：支持高级部署通过 `ANGE_CHROME_SEAL_KEY`（≥ 32 字节）注入外部 KMS 主密钥。
2. **AES-256-GCM + AAD 行级绑定算法（`internal/store/seal.go`，纯标准库）**：
   - **子密钥派生**：`subKey = HMAC-SHA256(masterSealKey, "ange-chrome-apikey-aes256gcm-v1")`（32 字节）。
   - **加密过程 `SealAPIKey(plainKey, keyID string)`**：
     - 初始化 `aes.NewCipher(subKey)` → `cipher.NewGCM(block)`；
     - 由 `crypto/rand` 生成 12 字节随机 `nonce`；
     - 构造附加认证数据 **`aad = []byte("ange-chrome-apikey-v1:" + keyID)`**（将密文强绑定到唯一 `keyID`，即使有人手工篡改 `state.json` 把 Key A 的密文复制到 Key B 名下，GCM 认证标签校验也会立即失败拒绝解密！）；
     - 输出密文字符串：`"v1." + base64url(nonce) + "." + base64url(gcm.Seal(nil, nonce, []byte(plainKey), aad))`。
   - **解密过程 `UnsealAPIKey(sealed, keyID string)`**：严格校验 `"v1."` 前缀、12 字节 nonce 与 `aad` 标签，通过后返回明文。

---

### 2.3 `/data/state.json` 完整 Schema 与原子无损落盘机制

不引入 CGO SQLite 或第三方 KV 库，直接采用纯 Go 标准库实现进程内内存状态树 + **POSIX 原子替换落盘**：

#### 原子写入与防写放大流程

1. **配置与密钥写操作（强一致立即落盘）**：
   - 加互斥写锁 `store.mu.Lock()`；
   - 序列化格式化 JSON 至同目录随机临时文件 `/data/.state.json.tmp.<hex>`（`O_WRONLY|O_CREATE|O_EXCL`, `0600`）；
   - 调用 `tmpFile.Sync()` 确保数据块刷入磁盘介质，随后 `tmpFile.Close()`；
   - 调用 `os.Rename(tmpPath, "/data/state.json")` 原子替换目标文件，并对 `/data` 目录描述符执行一次 best-effort `dir.Sync()`（断电不损坏、永远不会出现半截空 JSON）。
2. **高频运行态统计（内存原子累加 + 30s 惰性刷盘）**：
   - API Key 的 `callCount`、`lastUsedAt`、`lastUsedIp`、`lastCaller` 在内存中直接更新并置 `dirty = true`；
   - 后台每 **30 秒** 检查一次 `dirty` 标记合并落盘，且在网关收到 `SIGINT`/`SIGTERM` 优雅退出时强制执行一次 `store.Flush()`，既保证统计不丢失，又对磁盘/SSD 零写放大。

#### `/data/state.json` 完整 JSON 结构

```json
{
  "schemaVersion": 1,
  "updatedAt": 1766049600,
  "admin": {
    "passwordHash": "pbkdf2_sha256$210000$...",
    "passwordVersion": 2,
    "passwordUpdatedAt": 1766048000
  },
  "security": {
    "disableEnvMasterKey": false,
    "standaloneShareAdminPassword": true
  },
  "runtimeConfig": {
    "idleTimeoutSec": 900,
    "disconnectGraceSec": 120,
    "keepAliveMaxMin": 360,
    "allowPrivateUrls": true,
    "probeMaxConcurrency": 2,
    "allowedProbeProxies": [
      "127.0.0.1",
      "192.168.1.0/24"
    ]
  },
  "apiKeys": [
    {
      "id": "k_8f3a91c0b2e4",
      "name": "Open-Box 节点排错",
      "prefix": "agc_9xK2",
      "suffix": "m4P8",
      "keyHash": "7d865e959b2466918c9863afca942d0fb89d7c9ac0c99bafc3749504ded97730",
      "keyCipher": "v1.4fT9kLp2Q8xR1wYz.8Z7yX6wV5uT4sR3q...",
      "scopes": [
        "browser:read",
        "browser:probe",
        "browser:launch"
      ],
      "preset": "openbox_probe",
      "enabled": true,
      "expiresAt": null,
      "createdAt": 1766048200,
      "lastUsedAt": 1766049580,
      "lastUsedIp": "192.168.1.1",
      "lastCaller": "open-box",
      "callCount": 42
    }
  ],
  "auditLogs": [
    {
      "id": "aud_1766049580_01",
      "ts": 1766049580,
      "action": "key.reveal",
      "actor": "admin",
      "ip": "192.168.1.50",
      "target": "k_8f3a91c0b2e4 (Open-Box 节点排错)",
      "outcome": "ok",
      "detail": "mode=view"
    }
  ]
}
```

- **容量边界控制**：
  - `apiKeys` 上限 `50` 枚（防恶意刷爆内存）；
  - `auditLogs` 固定为容量 **`500` 条** 的环形队列（最新追加、超出自动淘汰最旧记录），单文件总大小恒定控制在 `< 200 KB`，网关加载与持久化耗时 `< 1 ms`，内存开销 `< 512 KB`。

---

## 三、多 API Key 权限体系、`.env` 平滑兼容与「小眼睛」铁律

### 3.1 密钥格式、精细权限范围（Scopes）与预设模板

- **生成格式**：`"agc_" + base64.RawURLEncoding.EncodeToString(rand32Bytes)`（总长 47 字符，256-bit 密码学熵）。
- **鉴权执行流（O(N) 恒时扫描，N ≤ 50，耗时 < 2 微秒）**：
  1. 提取 `Authorization: Bearer <token>`，计算一次 `incomingHash = sha256.Sum256([]byte(token))`；
  2. 若 `!security.disableEnvMasterKey && cfg.APISecret != ""`：先用 `subtle.ConstantTimeCompare([]byte(token), []byte(cfg.APISecret))` 比对 `.env` 主密钥，命中则授予全量 4 项 `scopes`；
  3. 遍历内存 `apiKeys` 切片，用 `subtle.ConstantTimeCompare(incomingHash[:], entry.KeyHashBytes[:])` 恒时匹配：
     - 未命中任何密钥 → 计入 IP 失败限流器并返回 `401 {"error": "unauthorized"}`；
     - 命中但 `!entry.Enabled` → 返回 `401 {"error": "api_key_disabled"}`；
     - 命中但 `entry.ExpiresAt != nil && now >= *entry.ExpiresAt` → 返回 `401 {"error": "api_key_expired"}`；
     - 命中有效密钥但当前接口所需 `scope` 不在 `entry.Scopes` 中 → **不计入 IP 密码爆破失败桶**，直接返回 `403 {"error": "insufficient_scope", "requiredScope": "browser:probe"}`。

#### 4 项精细权限 Scope × `/api/v1/*` 映射表

| Scope 标识符 | 权限名称 | 授权放行的 `/api/v1/*` 接口 | 风险等级与说明 |
| :--- | :--- | :--- | :--- |
| `browser:read` | **状态与标签只读** | `GET /api/v1/health`<br>`GET /api/v1/status`<br>`GET /api/v1/tabs` | 低风险：仅读取容器生命周期状态与脱敏标签页标题/URL，不唤醒容器 |
| `browser:launch` | **桌面票据与导航** | `POST /api/v1/tickets`<br>`POST /api/v1/open` | 高权限：可唤醒并在主浏览器打开页面、签发 30 秒免密桌面进入票据 |
| `browser:control` | **生命周期启停控制** | `POST /api/v1/wake`<br>`POST /api/v1/sleep`<br>`POST /api/v1/keepalive` | 中风险：可预热唤醒、设置免休眠保活锁或强制休眠切断现有桌面流 |
| `browser:probe` | **真浏览器排错探针** | `POST /api/v1/probe`（`keepTab=false`）<br>*注：若请求 `keepTab=true` 需同时具备 `browser:launch`* | 中风险：在无痕隔离 `BrowserContext` 中执行真实 Chrome 渲染诊断与截图 |

> **跨 Scope 组合边界强化**：当外部调用 `POST /api/v1/probe` 传入 `"keepTab": true` 时，因为该动作会在主浏览器保留标签页并签发一枚可进入远程桌面的 30 秒 `launchPath` 票据，服务端强制要求该 Key **同时具备 `browser:probe` 与 `browser:launch`**（否则返回 `403 {"error": "insufficient_scope", "requiredScope": "browser:launch"}`），防止仅有无痕探测权限的只读排错 Key 越权接管用户主浏览器会话！

#### 3 套开箱即用权限预设模板

| 预设 ID (`preset`) | UI 显示名称 | 默认包含 Scopes | 适用对接系统 |
| :--- | :--- | :--- | :--- |
| `full_access` | **全权接入（AnGe-Panel）** | `browser:read`, `browser:launch`, `browser:control`, `browser:probe` | `AnGe-Panel` 主面板（状态展示、书签直达、休眠保活、排错全支持） |
| `openbox_probe` | **排错诊断（Open-Box）** | `browser:read`, `browser:probe`, `browser:launch` | `Open-Box` 路由器面板（无痕节点诊断截图 + 验证码场景一键弹出桌面人工接管；若管理员不希望切桌面，可手动取消勾选 `browser:launch`） |
| `readonly_monitor` | **只读监控（Monitor）** | `browser:read` | Uptime Kuma / Prometheus / 状态巡检脚本 |

---

### 3.2 向后兼容 `.env` 主密钥与平滑迁移策略

1. **老部署零中断升级**：已通过 `.env` 配置了 `ANGE_CHROME_API_SECRET` 的存量实例升级后，原密钥无需任何操作继续拥有全量 `/api/v1/*` 权限。
2. **后台可视化呈现与一键退役开关**：
   - 在 `/admin` 的「API 密钥管理」列表顶部，固定展示一条带 `ENV` 徽标的特殊卡片：**「环境变量主密钥（`ANGE_CHROME_API_SECRET`）」**，显示脱敏掩码（如 `agc_8K2p••••v9Q1`）、自本次进程启动以来的调用次数与最近调用时间。
   - 卡片右侧提供 **「仅允许后台创建的 API Key（停用环境变量主密钥）」** 开关（对应 `state.json` 的 `security.disableEnvMasterKey`）：管理员在后台为 `AnGe-Panel` 和 `Open-Box` 分别签发独立细粒度密钥并替换完成后，只需打开该开关，`.env` 中的宽泛主密钥即刻失效（无需手改 `.env` 重建容器）。

---

### 3.3 密钥与口令「小眼睛」显隐 + 一键复制全局铁律

严格执行以下交互与安全准则，零例外：

1. **已保存 API Key 的「小眼睛」+ 复制**：
   - `GET /admin/api/keys` 列表响应仅含 `maskedKey: "agc_9xK2••••m4P8"`，绝不含明文或 `keyCipher`。
   - 点击某行密钥的「小眼睛」按钮 → 前端发起 `POST /admin/api/keys/{id}/reveal`（`{"action": "view"}`）→ 后端校验管理员 Web 会话 Cookie 与 CSRF 头、通过 `seal.key` 解封明文、**强制写入一条 `key.reveal` 安全审计日志**、以 `Cache-Control: no-store` 返回明文 → 前端将该行切换为**可直接鼠标拖选的等宽明文框**，并启动 **30 秒倒计时自动恢复脱敏掩码**（切换页面或再次点击小眼睛立即清空内存明文）。
   - 点击「复制」按钮 → 若当前已处于明文展开态则直接同步写入剪贴板；若处于遮蔽态则请求 `POST /admin/api/keys/{id}/reveal`（`{"action": "copy"}`）写入剪贴板并通过顶部浮条提示「密钥已复制到剪贴板」（若局域网纯 HTTP 环境下浏览器拦截了异步剪贴板写入，则自动展开该行明文并全选，提示按 `Ctrl/Cmd+C` 复制，绝不静默失败）。
   - 若因用户迁移了 `state.json` 但丢失了 `/data/seal.key` 导致 `sealState == "unreadable"`：小眼睛按钮置灰并在悬浮提示中明确说明「本地封存主密钥已变更，无法还原旧明文（不影响该 Key 继续鉴权），如需明文请重新创建并替换」。
2. **管理员密码框的「小眼睛」+ 复制**：
   - 在首次初始化页、`/admin` 登录页以及「修改管理员密码」表单中：
     - **所有用户输入口令的输入框**在输入非空字符后，右侧均呈现真实可用的「小眼睛（切换 `type="text"` / `type="password"`）」与「一键复制」图标按钮（复用 `internal/web/templates/login.html` 已验证的交互模型）。
     - **绝不在空白占位框或不可逆哈希的只读占位符上放置装饰性死眼睛图标**（管理员密码以单向 `PBKDF2-SHA256` 存储，不设服务端密码 `reveal`）。
3. **全局 UI 反馈铁律**：
   - 所有操作成功、表单校验失败、限流告警统一使用**视口顶部居中浮动提示条（Top Floating Toast，`14px` 字号）**，严禁在卡片或表单内插入向下撑开布局的告警横幅。
   - 所有危险操作（吊销删除 API Key、立即休眠切断在线桌面、停用环境变量主密钥）一律使用自定义模态确认框，**严禁调用浏览器原生 `alert` / `confirm` / `prompt`**。

---

## 四、四大后台功能模块交互与 `/admin/api/*` 完整 HTTP 契约

所有 `/admin/api/*` 接口统一遵循以下全局约定：
- **认证要求**：除初始化状态查询（`GET /admin/api/auth/status`）、首次设密（`POST /admin/api/auth/setup`，仅未初始化时开放）和登录（`POST /admin/api/auth/login`）外，其余全部接口**强制校验有效的 `ange_chrome_admin_sid` Cookie**（同时核对 `claims.PwdVer == state.Admin.PasswordVersion`）；若请求携带 `Authorization: Bearer` 试图以 API Key 调用，直接返回 `403 {"error": "admin_session_required"}`。
- **CSRF 与缓存控制**：所有写请求（`POST` / `PUT` / `PATCH` / `DELETE`）强制要求自定义请求头 `X-AnGe-Admin: 1` 并校验 `Origin`（若存在）与当前 `Host` 同源；全部响应强制附带 `Cache-Control: no-store`。

### 4.0 认证与首次初始化接口（`/admin/api/auth/*`）

| 方法与路径 | 用途 | 请求体 JSON | 响应 `200 OK` JSON |
| :--- | :--- | :--- | :--- |
| `GET /admin/api/auth/status` | 前端首屏探测初始化与登录状态 | 无 | `{"setupRequired": false, "authenticated": true, "passwordSource": "state" \| "env" \| "none", "version": "0.3.0"}` |
| `POST /admin/api/auth/setup` | 首次启动初始化管理员密码（仅 `setupRequired==true` 时可用，完成后永久返回 `409`） | `{"password": "<>=8位强口令>"}` | 种下 `ange_chrome_admin_sid` Cookie，返回 `{"ok": true}`，写入审计 `auth.setup` |
| `POST /admin/api/auth/login` | 管理员口令登录（受 IP 滑窗防爆破保护：5 分钟 10 次失败锁 10 分钟） | `{"password": "..."}` | 种下 `ange_chrome_admin_sid` Cookie，返回 `{"ok": true}`，写入审计 `auth.login` |
| `POST /admin/api/auth/logout` | 退出管理后台 | 无 | 清除 `ange_chrome_admin_sid`（`Path=/admin, MaxAge=-1`），返回 `{"ok": true}` |
| `PUT /admin/api/auth/password` | 在线修改管理员密码（递增 `passwordVersion` 踢掉旧会话，并原地换发新 Cookie） | `{"currentPassword": "...", "newPassword": "..."}` | 换发新版本 `ange_chrome_admin_sid`，返回 `{"ok": true}`，写入审计 `auth.password_change` |

---

### 4.1 模块一：概览与生命周期控制（Overview & Lifecycle Control）

#### 界面信息架构
1. **顶部核心指标四联卡**：
   - **容器运行状态**：`SLEEPING`（休眠零内存）/ `WAKING`（冷启唤醒中）/ `READY`（就绪运行中）/ `DRAINING`（刷盘休眠中）/ `ERROR`，配状态呼吸灯与最近错误摘要；
   - **在线桌面连接**：当前活跃串流 WebSocket 连接数 `activeWs` 与最后活跃时间；
   - **自动休眠倒计时**：实时递减展示 `sleepInSec`（当 `activeWs > 0` 时显示「桌面在线保活中」，设置保活锁时显示保活截止时间）；
   - **服务底座信息**：版本号、驱动类型（`selkies` / `kasmvnc`）、目标容器名、已启用 API Key 数量。
2. **快捷控制动作栏**：
   - **`[ 打开云浏览器 ↗ ]`**（主按钮）：调用 `POST /admin/api/browser/launch` 签发一枚 30 秒一次性 `launchPath` 并新标签页打开真实远程 Chrome 桌面；
   - **`[ 立即唤醒 ]`** / **`[ 立即休眠 ]`**（当 `activeWs > 0` 时点击「立即休眠」弹出自定义模态确认框提醒将断开当前在线远程桌面）；
   - **`[ 延长保活 ]`** 快捷胶囊：`+1 小时`、`+3 小时`、`取消保活锁`。
3. **主浏览器标签页速览与直达投送**：
   - 顶部「快速在云浏览器中打开网址」输入框 + `[ 投送打开 ]` / `[ 投送并进入桌面 ↗ ]`；
   - 下方展示当前主浏览器已打开的 `type == "page"` 标签页列表（标题、URL、一键复制链接；休眠态显示温和空状态提示，不自动唤醒容器）。

#### 接口契约

| 方法与路径 | 说明 | 请求体 | 响应 `200 OK` 核心字段 |
| :--- | :--- | :--- | :--- |
| `GET /admin/api/overview` | 聚合网关状态、生命周期快照与当前标签页（前端在前台时每 3s 轮询，切后台暂停） | 无 | `{"version": "0.3.0", "driver": "selkies", "targetContainer": "ange-chrome-browser", "publicUrl": "...", "status": { /* StatusSnapshot */ }, "tabs": [{"id": "...", "title": "...", "url": "..."}], "activeKeysCount": 3}` |
| `POST /admin/api/browser/launch` | 为当前管理员签发 30s 一次性桌面进入路径 | `{"targetUrl"?: "https://www.google.com"}` | `{"launchPath": "/launch?ticket=...", "state": "READY"}`（审计 `browser.launch`） |
| `POST /admin/api/browser/open` | 按需唤醒并在主浏览器后台打开指定网址 | `{"url": "https://www.google.com"}` | `{"ok": true, "state": "READY", "url": "..."}`（审计 `browser.open`） |
| `POST /admin/api/browser/wake` | 异步触发容器冷启动唤醒 | `{}` | `{"state": "WAKING"}`（审计 `browser.wake`） |
| `POST /admin/api/browser/sleep` | 立即刷盘关闭 Chrome 并停止容器 | `{}` | `{"state": "SLEEPING"}`（审计 `browser.sleep`） |
| `POST /admin/api/browser/keepalive` | 设置或清除（`minutes: 0`）免休眠保活锁 | `{"minutes": 60}` | `{"keepAliveUntil": 1766053200}`（审计 `browser.keepalive`） |

---

### 4.2 模块二：API 密钥管理（API Keys & Quick Integration）

#### 界面信息架构
1. **环境变量主密钥兼容横条（仅当 `.env` 设置了 `ANGE_CHROME_API_SECRET` 时显示）**：
   - 展示 `ENV 主密钥`、脱敏掩码 `agc_xxxx••••xxxx`、`[👁 查看]`、`[📋 复制]`、全权限徽标与累计调用统计；
   - 右侧独立开关：**「仅允许后台创建的 API Key（忽略环境变量主密钥）」**（切换时自定义弹窗确认，实时更新 `security.disableEnvMasterKey`）。
2. **具名 API Key 表格 / 卡片列表**：
   - 每行包含：名称、状态徽标（正常 / 已停用 / 已过期 / 即将到期）、脱敏密钥框 + **真实可用「小眼睛」切换（30s 自动遮蔽）+ 一键复制**、已授权 `scopes` 标签组、最近调用信息（相对时间 + 来源 IP + `caller` + 累计次数）、启停开关、`[ 接入代码 ]`、`[ 编辑 ]`、`[ 吊销删除 ]`。
3. **新建 / 编辑密钥模态框**：
   - 密钥名称（必填，1–64 字符，如 `Open-Box 软路由排错`）；
   - 权限预设单选卡（点击自动联动下方 Scopes 复选框）：`全权接入（AnGe-Panel）` / `排错诊断（Open-Box）` / `只读监控` / `自定义`；
   - 4 项精细 `scopes` 复选框（每个选项附带所含 API 端点提示）；
   - 有效期选择：`永不过期` / `30 天` / `90 天` / `1 年`（编辑态支持延长或改为永不过期，不支持篡改密钥值本身）。
4. **一键对接配置生成器抽屉/弹窗**：
   - 选中某枚 Key 后，提供三个标签页：**`Open-Box 排错接入`**、**`AnGe-Panel 云浏览器接入`**、**`cURL / CLI 调试`**；
   - 自动拼好当前网关访问地址与所选接口示例，默认填入脱敏占位符，点击「复制完整命令（含真实密钥）」时按需调用一次 `reveal` 拼入剪贴板。

#### 接口契约

| 方法与路径 | 说明 | 请求体 | 响应 `200 OK` 核心字段 |
| :--- | :--- | :--- | :--- |
| `GET /admin/api/keys` | 获取环境变量主密钥状态与全部后台密钥列表（严格脱敏） | 无 | `{"envMasterKey": {"configured": true, "disabled": false, "maskedKey": "agc_a1B2••••z9Y8", "callCount": 12, "lastUsedAt": 1766049000}, "keys": [{"id": "k_...", "name": "...", "maskedKey": "agc_9xK2••••m4P8", "sealState": "ok", "scopes": [...], "preset": "openbox_probe", "enabled": true, "expiresAt": null, "expired": false, "createdAt": ..., "lastUsedAt": ..., "lastUsedIp": "...", "lastCaller": "open-box", "callCount": 42}]}` |
| `POST /admin/api/keys` | 创建新 API Key（生成 32B 随机密钥，AES-256-GCM+AAD 封存落盘） | `{"name": "Open-Box 排错", "scopes": ["browser:read","browser:probe","browser:launch"], "expiresInDays": 0}` | `{"item": { /* 脱敏 DTO */ }, "secret": "agc_..."}`（创建瞬间回传一次明文，后续一律走 `/reveal`；审计 `key.create`） |
| `PATCH /admin/api/keys/{id}` | 修改名称、启停状态、权限 `scopes` 或有效期 | `{"name"?: "...", "enabled"?: false, "scopes"?: [...], "expiresInDays"?: 90}` | `{"item": { /* 更新后脱敏 DTO */ }}`（审计 `key.update`） |
| `DELETE /admin/api/keys/{id}` | 永久吊销并从 `state.json` 硬删除该密钥 | 无 | `{"ok": true}`（立即失效；审计 `key.delete`） |
| `POST /admin/api/keys/{id}/reveal` | **审计按需解密明文接口**（支持具名 `k_*` 或 `env_master`；限流 20 次/分钟，`no-store`） | `{"action": "view" \| "copy"}` | `{"id": "k_...", "secret": "agc_..."}`（**强制落盘审计 `key.reveal`**） |
| `PUT /admin/api/keys/env-policy` | 切换是否停用 `.env` 环境变量主密钥 | `{"disableEnvMasterKey": true}` | `{"disableEnvMasterKey": true}`（审计 `key.env_policy`） |

---

### 4.3 模块三：排错探针实验室（Browser Probe Lab）

#### 界面信息架构
采用桌面端左右双栏（窄屏自动上下堆叠）工作台布局，让管理员在浏览器里零代码体验 `POST /api/v1/probe` 的全部威力：

1. **左栏：诊断参数表单**：
   - **目标 URL**：输入框（默认填入 `https://www.google.com`）；
   - **可选单次代理（`proxyServer`）**：输入框 + 已放行白名单快捷下拉提示（如当前 `allowedProbeProxies` 已配置 `127.0.0.1, 192.168.1.0/24`，下方提示允许的网段；若当前白名单为空，输入框旁提供「前往运行设置配置代理白名单 →」快捷跳转）；
   - **等待 JS 渲染（`waitMs`）**：默认 `1500 ms`（`0–10000 ms`）；
   - **总超时（`timeoutMs`）**：默认 `20000 ms`（`3000–45000 ms`）；
   - **抓取网页 PNG 截图**：开关（实验室默认开启 `true`）；
   - 操作按钮：**`[ 开始无痕诊断 ]`** 与 **`[ 在云浏览器中打开并手动接管 ↗ ]`**。
2. **右栏：结构化诊断报告与实时截图**：
   - **概览指标条**：`OK / FAIL` 状态胶囊、HTTP 状态码（如 `200 OK` 或 `403 Forbidden`）、端到端耗时 `1420 ms`、远端连接 IP `remoteIp`；
   - **重定向链路**：若 `finalUrl != url`，醒目展示 `原始 URL → 最终落地 finalUrl`；
   - **渲染画面快照**：直接展示 `screenshotBase64` PNG 图像（点击可全屏放大检查 Cloudflare 盾、地区拦截文案或排版错乱），右上角附 `[ 下载 PNG ]` 与 **`[ 转交云浏览器手动接管 ↗ ]`**（点击后调用 `POST /admin/api/browser/launch` 带上目标 URL 直接进入交互式远程 Chrome 过验证码）；
   - **DOM 标题与正文摘要（`title` & `textSnippet`）** + **失败子资源表（`failedRequests`）** + **JS 控制台报错列表（`consoleErrors`）** + **原始 JSON 响应折叠面板（支持一键复制 cURL 命令）**。

#### 接口契约
- **`POST /admin/api/probe`**：
  - 请求体与响应体结构与开放接口 `POST /api/v1/probe` 完全一致（共享同一个 `s.probeSem` 并发信号量与 `cdp.ValidateProbeProxyServer` 白名单校验，自动按需唤醒容器，写入审计日志 `probe.admin_run`）。

---

### 4.4 模块四：运行设置与安全审计（Settings & Security Audit）

#### 界面信息架构
1. **分区 A：动态热生效配置（保存即写入 `/data/state.json` 并热更新内存组件，零容器重启）**：
   - **生命周期与省电策略**：
     - 闲置自动休眠超时 `idleTimeoutSec`（单位分钟/秒输入，范围 `60s–86400s`，默认 `15 分钟`）；
     - 移动端断线重连宽限期 `disconnectGraceSec`（范围 `0s–1800s`，默认 `120 秒`）；
     - 临时保活最大允许时长 `keepAliveMaxMin`（范围 `5–1440 分钟`，默认 `360 分钟`）。
   - **网络与真浏览器探针安全边界**：
     - 允许访问内网/私有地址 `allowPrivateUrls`（开关，云元数据 `169.254.0.0/16` 等无论开关状态永久硬拦截）；
     - 探针最大并发数 `probeMaxConcurrency`（范围 `1–16`，默认 `2`）；
     - **探针动态代理白名单 `allowedProbeProxies`**：可视化标签列表编辑器（如添加 `127.0.0.1`、`192.168.1.0/24`、`openbox.lan:7890`；清空即彻底禁止外部通过 API 动态传入 `proxyServer`）。
2. **分区 B：管理员安全口令修改**：
   - 当前管理员密码、新密码（≥ 8 位）、确认新密码（输入非空字符后均带真实可用「小眼睛」显隐与一键复制）；修改成功后递增 `passwordVersion` 吊销其他浏览器旧会话。
3. **分区 C：底层基础设施只读信息卡（明确标注需通过宿主机 `.env` 修改后重启生效）**：
   - 只读展示当前进程的 `LISTEN`、`TLS_LISTEN`、`TLS_HOSTS`、`PUBLIC_URL`、`DRIVER`、`DOCKER_ADDR`、`TARGET_CONTAINER`、`DATA_DIR`，避免用户疑惑哪些配置可热改、哪些属于容器网络层参数。
4. **分区 D：安全审计日志（环形最近 500 条）**：
   - 支持按动作类别过滤（`全部` / `登录与口令` / `API 密钥与明文查看` / `容器启停` / `排错探针` / `配置变更`）及关键词搜索，展示时间、事件类型、操作主体（`admin` 或 API Key 名称/`caller`）、客户端 IP、目标对象与结果。

#### 接口契约

| 方法与路径 | 说明 | 请求 / 响应核心结构 |
| :--- | :--- | :--- |
| `GET /admin/api/settings` | 读取当前生效的动态配置与底层只读环境快照 | 响应：`{"runtime": {"idleTimeoutSec": 900, "disconnectGraceSec": 120, "keepAliveMaxMin": 360, "allowPrivateUrls": true, "probeMaxConcurrency": 2, "allowedProbeProxies": ["127.0.0.1"]}, "readonlyEnv": {"listen": ":8080", "tlsListen": ":8443", "tlsHosts": [...], "publicUrl": "...", "driver": "selkies", "targetContainer": "ange-chrome-browser", "dataDir": "/data"}}` |
| `PUT /admin/api/settings` | 校验、原子持久化并热更新运行时配置 | 请求：同 `runtime` 对象；后端调用 `cdp.ValidateProbeProxyAllowlist` 校验白名单，原子更新 `lifecycle.Manager`、`cdp.Client` 与 `Server` 并发限流器；写入审计 `settings.update` |
| `GET /admin/api/audit` | 查询内存环形审计日志（倒序） | Query：`?category=key&q=open-box&limit=100`；响应：`{"total": 48, "items": [{"id": "...", "ts": 1766049580, "action": "key.reveal", "actor": "admin", "ip": "...", "target": "...", "outcome": "ok", "detail": "..."}]}` |

---

## 五、安全纵深边界设计（会话、CSRF、限流与隐私脱敏）

| 安全维度 | 具体防护机制 |
| :--- | :--- |
| **管理员会话签名与即时吊销** | Cookie 名固定为 `ange_chrome_admin_sid`，设置 `Path=/admin; HttpOnly; SameSite=Lax; Secure=<HTTPS自动开启>`；签名密钥采用独立域派生 `HMAC-SHA256(sessionMasterSecret, "ange-chrome-admin-cookie-v1")`（与桌面 `ange_chrome_sid` 签名密钥密码学隔离，即使篡改 Cookie 名也绝无可能互通！）；载荷包含 `pwdVer`，修改密码立即令所有旧 Cookie 失效。 |
| **双重 CSRF 防护** | 1. Cookie `SameSite=Lax` 阻断跨站子资源附带；<br>2. 所有 `/admin/api/*` 非 `GET`/`HEAD` 请求强制校验自定义头 `X-AnGe-Admin: 1`（跨站 `<form>` 无法伪造自定义头，触发浏览器 CORS 预检而网关绝不返回跨源 `Access-Control-Allow-Origin`）；<br>3. 若请求含 `Origin` 头，强制核对 `Origin` 的 `host` 与 `r.Host` 完全一致，不一致立即返 `403 csrf_origin_mismatch`。 |
| **分级防爆破与 `reveal` 限流** | 1. `/admin/api/auth/login` 与 `/api/v1/*` 鉴权失败共享 `auth.RateLimiter`（默认 5 分钟内 10 次失败锁定该 IP 10 分钟，返回 `429` + `Retry-After`）；<br>2. `POST /admin/api/keys/{id}/reveal` 额外部署独立滑动限流桶（每 IP 每分钟最多 20 次），每次调用无论 `view` 或 `copy` 均强制落盘不可关闭的 `key.reveal` 审计记录。 |
| **防点击劫持与反缓存** | 继承网关全局响应头 `X-Frame-Options: DENY`、`Content-Security-Policy: frame-ancestors 'none'`、`X-Content-Type-Options: nosniff`、`Referrer-Policy: no-referrer`；`/admin` 与 `/admin/api/*` 统一附加 `Cache-Control: no-store`。 |
| **审计日志敏感参数脱敏** | 审计日志记录 `probe` 或 `open` 的目标 URL 时，自动剥离 Query String 中的敏感凭据参数（如 `?token=...`、`?key=...`、`?password=...` 替换为 `***`），且**绝不在任何日志、错误信息或审计记录中打印 `agc_*` 明文、管理员口令或 `seal.key` 字节**。 |

---

## 六、前端工程化选型与零膨胀打包策略

### 6.1 两种候选方案量化对比

| 评估维度 | **方案 A：纯原生模块化 ESM + 现代 CSS Variables 内嵌 `embed.FS`（主推）** | 方案 B：Vite + Vue 3 / React 打包静态 `dist/` 内嵌 `embed.FS` |
| :--- | :--- | :--- |
| **构建工具链与离线可复现性** | **100% 零 Node / 零 npm 依赖**：`go build ./cmd/ange-chrome` 一步直出完整后台，`Dockerfile` 保持单阶段 `golang:1.24-alpine` → `FROM scratch` | 需在 `Dockerfile` 与 GitHub Actions 引入 `node:22` 构建阶段与 `package-lock.json` / `pnpm-lock.yaml`，破坏单工具链纯粹性 |
| **静态资源与镜像体积增量** | 4 个模块 + 样式 + SVG 图标总计约 **65–95 KB**（未压缩），`scratch` 镜像保持 **~12.2 MB**（远低于 `< 15 MB` 红线） | 运行时框架 + UI 组件库通常增加 **250 KB–1.2 MB**，且易随依赖升级膨胀 |
| **休眠态网关内存占用** | `embed.FS` 直接映射只读 `.rodata` 段，零堆拷贝，休眠态常驻内存保持 **`< 10 MiB`** | 同为静态文件体积略高，对服务端内存影响小，但构建期容器内存需求翻倍 |
| **安全供应链与代码可审计性** | **零前端第三方供应链攻击面**，所有 DOM 文本绑定统一走 `textContent` 防 XSS，几百行清晰原生模块可逐行审计 | 引入数百个间接 npm 开发包，需长期维护 Dependabot 安全告警 |
| **与 Google Stitch 视觉稿衔接效率** | **1:1 无损落地**：Stitch 生成的 `Swiss Editorial Studio` HTML 结构与 CSS Tokens 可直接拆分进原生模板与组件模块，无需二次改写为框架组件语法 | 需将 HTML/CSS 重新拆解改写为单文件 `.vue`/`.tsx` 组件并对齐 UI 库样式覆盖 |
| **维护复杂度边界** | 本后台仅包含 4 个结构清晰的运维视图（概览、密钥表、探针表单、配置与审计表），无复杂嵌套路由或跨几十页状态同步，原生 ESM 模块化完全游刃有余 | 仅在未来演化为数十个复杂图形交互页面的大型 SaaS 控制台时才有收益 |

### 6.2 明确主推方案：方案 A（模块化原生 ESM + `Swiss Editorial Studio` 设计系统）

**结论**：强烈推荐采用 **方案 A**。它与 `AnGe-Chrome` 既有的 `internal/web/templates/{login,waking,error}.html` 一脉相承，彻底保住「**单 `go build` 命令、零第三方依赖、12 MB 极简镜像**」的核心工程品牌。

#### 视觉设计系统规范（供 Stitch 视觉出图与后续落码对齐）

- **美学基调**：`Swiss Editorial Studio`（高对比排印、克制留白、1px 精细分割线、零浮夸渐变与零 Emoji 图标，全部采用 `1.7px` 线宽单线条 SVG）。
- **色彩令牌（自动跟随系统深浅色 + 手动明暗切换开关）**：
  - 亮色模式：`--bg: #FAFAFA`、`--surface: #FFFFFF`、`--border: #E4E4E7`、`--ink: #18181B`、`--accent: #0F766E`（Deep Teal）；
  - 暗色模式：`--bg: #0B0C0E`、`--surface: #141519`、`--border: rgba(255,255,255,0.09)`、`--ink: #F4F4F5`、`--accent: #2DD4BF`；
  - 等宽数据（密钥掩码、耗时、IP、状态码、日志时间戳）：`font-variant-numeric: tabular-nums` + 系统等宽字体栈。
- **响应式布局**：桌面端采用顶部精简导航栏（或左侧紧凑边栏 `220px`）+ `1120px` 居中主内容工作区；移动端自动折叠为顶部分段标签栏。

---

## 七、代码目录规划、测试矩阵与待拍板决策项

### 7.1 拟新增 / 扩展的目录与文件蓝图（评审通过后实施）

```text
AnGe-Chrome/
├── internal/
│   ├── store/                        # [新建] 零依赖 /data 持久化与密钥封存包
│   │   ├── seal.go                   # /data/seal.key 生成加载 + AES-256-GCM (KeyID AAD) 加解密
│   │   ├── state.go                  # /data/state.json 数据模型、原子写盘、30s 惰性统计刷盘、环形审计队列
│   │   ├── apikey.go                 # agc_* 生成、SHA-256 恒时鉴权、4 项 Scopes 判定、.env 主密钥兼容
│   │   └── store_test.go             # 断电原子写、AAD 防篡改、Scope 矩阵、环形淘汰与并发 -race 单测
│   ├── admin/                        # [新建] /admin/api/* 管理后台控制器包
│   │   ├── session.go                # ange_chrome_admin_sid (Path=/admin) 独立域 HMAC 会话与 CSRF 校验中间件
│   │   ├── handlers.go               # auth / overview / browser / keys (+reveal) / probe / settings / audit
│   │   └── admin_test.go             # 首次初始化防重入、双 Cookie 隔离、API Key 禁调管理口、reveal 审计测试
│   ├── web/
│   │   ├── web.go                    # [扩展] 增加 ServeAdminAsset 挂载 /admin 静态资源树
│   │   └── admin/                    # [新建] embed.FS 原生模块化管理后台前端
│   │       ├── index.html            # 单页壳（含首次初始化 / 登录 / 四大工作台视图容器）
│   │       ├── styles/
│   │       │   ├── tokens.css        # Swiss Editorial Studio 亮暗双色设计令牌
│   │       │   └── admin.css         # 响应式布局、表格、模态框、顶部浮动 Toast 样式
│   │       └── js/
│   │           ├── app.js            # 入口路由状态机、深浅色切换、前后台可见性轮询节流
│   │           ├── api.js            # 统一附加 X-AnGe-Admin: 1、401 登录态跳转与顶栏 Toast 错误提示
│   │           ├── components.js     # 自定义确认 Modal、30s 自动遮蔽小眼睛+一键复制组件、顶部 Toast
│   │           └── views/
│   │               ├── overview.js   # 概览四联卡、唤醒/休眠/保活控制、主浏览器标签页与快捷投送
│   │               ├── keys.js       # 多 Key CRUD、ENV 主密钥开关、小眼睛 reveal、接入代码生成器
│   │               ├── probe.js      # 真浏览器排错实验室（表单、PNG 快照放大、失败请求表、桌面接管）
│   │               └── settings.js   # 热生效配置编辑器（含代理白名单 Tag 输入）、改密与 500 条审计日志
│   ├── config/config.go              # [扩展] 新增 ANGE_CHROME_DATA_DIR (默认 /data)，允许有 /data 时免配 API_SECRET
│   ├── lifecycle/manager.go          # [扩展] 新增 UpdateRuntimeOptions() 支持热更新休眠/宽限期/保活上限
│   ├── cdp/client.go                 # [扩展] 新增 SetAllowPrivateURLs() 支持原子热更新内网 URL 策略
│   └── server/server.go              # [扩展] 挂载 /admin*、接入 store 多 Key Scope 鉴权与动态并发上限信号量
└── deploy/
    ├── docker-compose.yml            # [扩展] gateway 新增 - ./data/gateway:/data
    └── ../scripts/install.sh         # [扩展] 自动创建并 chown 65534:65534 ./data/gateway (0700)，输出 /admin 地址
```

### 7.2 核心安全与功能测试验收矩阵（实施阶段必过）

1. **双会话与 API Key 越权阻断测试**：验证持有 `/launch` 兑换的普通桌面 `ange_chrome_sid` 或持有全权 `agc_*` API Key 均**无法**访问任何 `/admin/api/*`（返回 `401`/`403`）；验证缺失 `X-AnGe-Admin: 1` 或跨源 `Origin` 的写请求一律返回 `403`。
2. **首次初始化单次原子门禁测试**：并发发起 5 个 `POST /admin/api/auth/setup`，断言仅 1 个成功返回 `200` 并落盘口令哈希，其余 4 个及后续调用均返回 `409 setup_already_completed`。
3. **密钥封存 AAD 隔离与审计 `reveal` 测试**：验证篡改 `state.json` 将 Key A 的 `keyCipher` 移至 Key B 后 `reveal` 拒绝解密；验证每次 `reveal` 均返回 `Cache-Control: no-store` 并在 `auditLogs` 留下不可抹除记录；验证缺失 `seal.key` 时不静默覆盖且不影响既有 Key 的 SHA-256 鉴权。
4. **精细 `scopes` 与 `.env` 主密钥开关测试**：逐一验证 `browser:read` / `browser:launch` / `browser:control` / `browser:probe` 四类权限边界（含 `probe` 传 `keepTab=true` 时必须同时具备 `browser:launch`），以及开启 `disableEnvMasterKey` 后 `.env` 主密钥立即失效。
5. **配置热重载与断电原子落盘测试**：验证在线修改 `allowedProbeProxies`、`probeMaxConcurrency`、`idleTimeoutSec` 后无需重启立即对下一次请求生效，且高频调用 `/api/v1/health` 不会触发同步磁盘写放大。

---

### 7.3 待用户拍板的 4 个轻量决策项（Open Decisions）

在主代理使用 Google Stitch 生成管理后台前端视觉稿供您确认的同时，请一并拍板以下 4 个细节（若无特殊偏好，可直接回复「全部按推荐项」）：

| 编号 | 决策点 | 候选选项 | 推荐方案与理由 |
| :---: | :--- | :--- | :--- |
| **OD-1** | **独立桌面 `/login` 口令与 `/admin` 管理员口令的关系** | **A.** 默认共用同一管理员口令（提供开关「允许无 Ticket 时通过 `/login` 口令直接打开云浏览器」，默认关闭，仅通过 `/admin` 或 API Ticket 进入桌面）<br>**B.** 维护两套完全独立的管理员密码与桌面访客密码 | **推荐 A**：单人/小团队自托管场景维护一套管理员口令心智最轻；管理员平时进 `/admin` 点「打开云浏览器」即可免输密一键拉起桌面，同时提供开关控制是否对外暴露 `/login` 直连入口，兼顾极简与安全。 |
| **OD-2** | **未挂载 `/data` 持久化卷时的网关启动策略** | **A.** 强要求 `/data` 可写（不可写时启动报错并打印一行 `chown 65534:65534` 修复指引，除非显式设 `ANGE_CHROME_STATELESS=true` 退回纯 `.env` 无后台写模式）<br>**B.** 发现 `/data` 不可写时自动静默退化为内存临时模式（容器重启丢失后台创建的 Key） | **推荐 A（Fail-Fast）**：若静默退化为内存模式，管理员在后台辛苦创建并配置到 `Open-Box` / `AnGe-Panel` 的 API Key 会在下次升级容器时突然全部丢失！默认快速失败并给出明确修复命令（同时保留显式 `STATELESS=true` 给纯无状态场景）最稳妥。 |
| **OD-3** | **后台「排错探针实验室」使用未在白名单内的 `proxyServer` 时的行为** | **A.** 与外部开放 API 保持一致校验白名单，但在输入框旁提供「一键加入白名单并开始诊断」快捷按钮<br>**B.** 管理员在后台实验室测试时彻底绕过 `allowedProbeProxies` 白名单限制 | **推荐 A**：既避免管理员测试通了之后外部 `Open-Box` 调用却因忘记加白名单报 `403` 的割裂感，又通过「一键加入白名单并诊断」消除了来回切页面配置的摩擦。 |
| **OD-4** | **前端技术栈最终确认** | **A.** 纯原生模块化 ESM + 现代 CSS Variables 内嵌 `embed.FS`（零 Node 依赖、`12 MB` 镜像、单 `go build` 构建）<br>**B.** Vite + Vue 3 工程化构建 `dist/` 内嵌 `embed.FS` | **推荐 A**：完美契合 `AnGe-Chrome` 100% 纯标准库与极简容器基因，且与 Stitch 生成的 `Swiss Editorial Studio` 界面代码 1:1 贴合。 |
