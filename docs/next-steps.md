# AnGe-Chrome 演进记录与实施路线图

* **Date:** 2026-12-18（v0.3.0 状态同步：2026-12-21）
* **Milestone Summary:** Phase 1 MVP 在测试宿主机完成端到端验收（休眠态 `< 10 MiB`、冷启约 `11s`、休眠约 `4s`、内置 HTTPS `:8443` + WSS `101` 画面交互达标）；Phase 2（`AnGe-Panel` 联动、`/admin` 内建控制台、多用户隔离容器池、插件/字体/双轨更新中心）与 CI / 一键安装升级脚本均已在 `v0.3.0` 落地。

本文档保留早期架构演进拆分的 3 条工作流记录，供后续多节点部署与性能调优参考。

---

## 路线 A（已在 v0.3.0 完成对接底座）：Phase 2 — `AnGe-Panel` 深度联动

将 `AnGe-Chrome` 接入 `AnGe-Panel`，实现从面板书签直接通过云浏览器免密打开目标站点、零二次输密、查看运行状态/一键休眠与多地区节点切换。

### 1. `AnGe-Panel` 后端对接要点（对齐 `Open-Box` 安全范式）
* **数据模型**：新增 `models/cloudBrowserInstance.go`（表 `cloud_browser_instance`，上限 8 个实例，含 `PublicURL`、`InternalURL`、`ApiSecretSealed`、`SecretPrefix`/`SecretSuffix`、`AllowUserUse`、`IsDefault`、`InsecureSkipVerify`、`AllowLoopback`），在 `initialize/database/connect.go` 注册 `AutoMigrate`。
* **管理面接口**（`router/system/chrome.go` + `api/api_v1/system/chrome.go`）：
  * `GET/POST/PUT/DELETE /api/system/chrome/instances` + `/sort` + `/test-draft` + `/:id/test` + `/:id/reveal`
  * 强制 `NoStoreMiddleware` + `LoginInterceptor` + `AdminInterceptor`；`reveal` 永久仅限管理员 Web 会话并记审计日志；`apiSecret` 使用 `lib/secretseal.SealWithAAD` 加密封存且排除出备份导出包。
* **运行态接口**（`router/panel/chrome.go` + `api/api_v1/panel/chrome.go`）：
  * `GET /api/chrome/instances`、`GET /api/chrome/instances/:id/status`、`POST /api/chrome/instances/:id/launch`、`POST /api/chrome/instances/:id/sleep`、`POST /api/chrome/instances/:id/keepalive`
  * 强制 `NoStoreMiddleware` + `LoginInterceptor`，**严禁**挂载 `PublicModeInterceptor` 与 API Key 访问。
* **后端单测**：新增 `api/api_v1/system/chrome_test.go` 与 `api/api_v1/panel/chrome_test.go`（覆盖权限隔离、封存/解密、Ticket 拼装、SSRF 防护）。

### 2. `AnGe-Panel` 前端对接要点
* 沿用 `Swiss Editorial Studio`（Deep Teal）设计体系：
  1. 设置中心 → **「云浏览器」实例管理页**（`src/components/apps/CloudBrowserManage/`）：卡片列表 + 弹窗编辑 + 密钥小眼睛查看（30s 自动遮蔽）与一键复制 + 测试连接按钮（结果走顶部 `useMessage()` 浮条）。
  2. 首页书签右键 / 悬浮菜单 → **「在云浏览器中打开」**（单实例直开，多实例展开节点子菜单，点击即向后端申请 30s Ticket 并新标签页免密直达）。
  3. 首页顶栏轻量 **云浏览器状态 Popover**：展示各实例 `SLEEPING / WAKING / READY`、休眠倒计时、快捷输入网址直达、一键「立即休眠」「延长 1 小时」。

---

## 路线 B（已在 v0.3.0 完成）：仓库工程化、CI 镜像发布与一键部署/升级脚本

1. GitHub Actions 自动化校验与多架构镜像发布：
   - `.github/workflows/ci.yml`：纯标准库零依赖校验、全部部署/升级/字体/init 脚本 `bash -n` 检查、管理台原生 ESM `node --check`、`go vet`、`go test -race` 及 `linux/amd64` / `linux/arm64` 交叉编译。
   - `.github/workflows/docker-publish.yml`：Tag 推送自动构建并发布多架构（`linux/amd64` + `linux/arm64`）最小镜像 `ghcr.io/liandu2024/ange-chrome:latest`。
2. 一键安装与平滑升级脚本：
   - `scripts/install.sh`：自动探测宿主机 `docker.sock` GID、准备持久化目录与权限、自动选择空闲端口并拉起服务。
   - `scripts/upgrade.sh`：支持宿主机一键平滑升级 `gateway` 与 `socket-proxy` 以及注册 `systemd timer` / `cron` 定时自动更新。

---

## 路线 C：公网正式 HTTPS 反代与多地区节点扩展

将目标节点的访问方式从「局域网 IP 自签证书」扩展到「公网正式域名证书 + 多出口节点」：

1. 为目标节点分配独立子域（例如 `chrome.example.com`），通过 Nginx / Caddy / Lucky / Cloudflare Tunnel 反代至宿主机监听地址（如 `192.168.1.100:8088` 或本机 `127.0.0.1:8088`，透传 WebSocket 且对 `/waking/events` 关闭代理缓冲），随后在目标节点的 `.env` 中填入 `ANGE_CHROME_PUBLIC_URL=https://chrome.example.com`（可按需关闭 `8443` 或仅作内网备用）。
2. 如需多个地区出口（如日本/新加坡/美国 VPS），在目标 2C2G+ 节点部署同一套 Compose 并绑定对应独立子域，即可在 `AnGe-Panel` 中切换不同出口实例。
3. 可选硬件编解码增强：在具备核显或独显的目标宿主机上按需挂载 `/dev/dri` 以降低高帧率视频播放时的 CPU 占用。
