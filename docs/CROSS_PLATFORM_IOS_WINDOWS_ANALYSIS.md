# Phone AI Audit — 跨平台扩展分析（iOS 端 + Windows 端 + 多主机协同架构）

> **目标**：在现有「原生 Android App + Go 中转服务（Relay）+ Mac 守护进程（`mac-agent`）」体系基础上，补齐 **iOS 原生客户端**（1:1 复刻 Android 全部核心体验）与 **Windows 桌面端**（1:1 复刻 Mac 全部核心能力），并将中转层平滑升级为 **多主机路由架构**，最终实现完整的 **2 × 2 跨平台遥控矩阵**：
> - **Android 手机 → 控制 macOS / Windows（支持多台电脑同时在线与一键切换）**
> - **iOS 手机 → 控制 macOS / Windows（支持锁屏快捷审批、实时终端、文件与 Git、用量看板）**

---

## 1. 现有架构盘点与跨平台核心瓶颈

基于对当前代码库（`v2.7.3`）的逐模块审计，现有三大组件的跨平台复用度与阻塞点如下：

| 现有组件 | 当前规模 / 形态 | 跨平台复用度 | 跨平台改造核心阻塞点 |
| :--- | :--- | :--- | :--- |
| **`relay/`**（Go 中转服务） | Go 单二进制 + SQLite WAL，常驻内存 ~15–25 MiB | **极高（~90%）** | 1. `Hub` 当前仅支持**单台桌面主机**（`h.mac *wsClient`），第二台主机连入会将第一台踢下线；<br>2. 缺少面向 iOS 后台锁屏触达的 **APNs 推送模块**与设备 Token 注册表。 |
| **`mac-agent/`**（桌面守护 + Hook + CLI + HUD） | Go 1.25（4 个直接依赖）+ Swift AppKit 悬浮窗（548 行）+ Zsh 脚本 | **高（~75% 业务逻辑可共享）** | 约 25% 平台耦合层强绑定 macOS：`creack/pty` + `tmux`、Unix Socket、`launchd`、`ioreg`、`caffeinate`、Swift AppKit HUD、`security` Keychain、`sips`/`textutil`/`~/.Trash`、`/usr/bin/git` 硬编码、`syscall.Flock`。 |
| **`android/`**（移动端） | 原生 Kotlin + Jetpack Compose（UI 约 8,600 行）+ WebView 静态资源 | **协议 100% 复用，WebView 资源 100% 复用，UI 需 iOS 原生实现** | iOS 严格禁止普通 App 后台常驻 WebSocket，无法照搬 Android `ForegroundService` 无推送保活模型，**锁屏审批必须引入 APNs**。 |

---

## 2. 总体架构升级：多主机协同（Multi-Host）与全端拓扑

### 2.1 目标系统拓扑（2 × 2 矩阵）

```mermaid
flowchart TD
    subgraph Mobile["移动端（支持多台手机同时在线）"]
        AND["Android App<br/>Kotlin + Compose<br/>ForegroundService WSS 常驻"]
        IOS["iOS App<br/>SwiftUI + UIKit<br/>前台 WSS + 后台 APNs 锁屏审批"]
    end

    subgraph Cloud["中转服务 ai-audit-relay (Go, MemoryMax=64M)"]
        API["REST / WSS 网关<br/>支持 ?host_id=... 路由"]
        HUB["Multi-Host Hub<br/>hosts: map[host_id]*HostConn<br/>apps: map[app_id]*AppConn"]
        APNS["APNs HTTP/2 推送器<br/>ES256 .p8 JWT · 锁屏快捷审批"]
        DB[("SQLite WAL<br/>hosts / approvals / messages<br/>device_push_tokens / notes")]
        API --- HUB
        HUB --- DB
        HUB --> APNS
    end

    subgraph Desktop["桌面端（统一 Go 核心 + 平台适配层，支持多机并发在线）"]
        MAC["macOS Host (darwin)<br/>launchd · tmux · Keychain<br/>ioreg · caffeinate · Swift HUD"]
        WIN["Windows Host (windows)<br/>交互任务/托盘 · ConPTY 会话池<br/>Credential Manager · Win32 API · Win HUD"]
    end

    AND <== "HTTPS / WSS" ==> API
    IOS <== "HTTPS / WSS" ==> API
    APNS -. "Apple Push (Time-Sensitive)" .-> IOS
    HUB <== "反向加密 WSS 隧道 (host_id=mac-1)" ==> MAC
    HUB <== "反向加密 WSS 隧道 (host_id=win-1)" ==> WIN
```

### 2.2 中转层（`relay/`）多主机升级方案（向后兼容旧版）

1. **多主机连接池（替代单槽 `h.mac`）**
   - 将 `Hub` 中的 `mac *wsClient` 升级为 `hosts map[string]*hostConn`，每台主机维护独立的 `host_id`、`hostname`、`display_name`、`os`（`darwin`/`windows`/`linux`）、`arch`、`capabilities`、`awake`、`last_seen_at`、`sessions`、`fsStreams`、`rpcWaiters`、`termStreams`。
   - 接入协议兼容现有 `/api/v1/ws/mac`（并新增语义更清晰的别名 `/api/v1/ws/host`）：
     - 握手消息 `mac.hello` / `host.hello` 增加 `host_id`、`os`、`arch`、`capabilities` 字段；
     - 未携带 `host_id` 的旧版 `mac-agent` 自动回退 `host_id = hostname`（或 `"default"`），实现**零破坏平滑升级**。
   - **鉴权模型**：
     - 基础版：复用 `HOST_TOKEN`（向后兼容 `MAC_TOKEN`）+ 各主机配置文件中持久化唯一 `host_id`；同 `host_id` 重连顶替旧连接，不同 `host_id` 并存。
     - 进阶版（可选）：支持 `HOST_TOKENS` 按主机分配独立凭证，单台电脑泄漏可单独吊销。

2. **路由与 API 兼容设计**
   - 所有指向桌面端的接口新增可选参数 `host_id`（不传时默认路由至「唯一在线主机」或最近活跃主机，旧版 App 继续可用）：
     - `GET /api/v1/status`：新增 `hosts: []HostSummary` 数组，同时保留顶层 `mac_online` / `tmux_sessions` 兼容字段。
     - `GET /api/v1/terminals/sessions?host_id=...`、`GET /api/v1/terminals/agy-profiles?host_id=...`、`DELETE /api/v1/terminals/sessions/{name}?host_id=...`
     - `GET /api/v1/ws/terminal`：客户端 `open` 帧新增 `host_id` 字段。
     - `GET /api/v1/fs/*`、`GET /api/v1/git/*`、`GET /api/v1/usage`：均透传 `host_id`（`usage` 还可扩展 `?host_id=all` 做多机汇总视图）。
   - **SQLite 增量迁移**（无停机 `ALTER TABLE`）：
     - `approvals`、`messages`、`terminal_audits` 新增 `host_id`、`host_name`、`host_os` 字段；
     - `terminal_notes` 主键升级为 `(host_id, session_name)`，避免 Mac 与 Windows 同名会话备注互相覆盖；
     - 审批决策（`/decide`、`/hold`）按 `approval.host_id` 精准回发到发起审批的那台 Mac 或 Windows 主机；
     - 新增 `push_devices` 表存储 iOS APNs `device_token`、`platform`、`bundle_id`、`env`（`sandbox`/`production`）、`updated_at`。

3. **移动端多主机交互设计（Android + iOS 统一）**
   - **全局主机切换胶囊**：在 `终端`、`文件`、`用量`、`控制` 页顶栏提供 iOS 风格胶囊下拉/分段切换器（如 `MacBook Pro · macOS ●` / `Work PC · Windows ●`），仅一台主机在线时自动收敛为状态副标题，不增加操作负担。
   - **统一消息与审批流**：`消息` Tab 聚合全部主机的审批与通知，卡片顶部展示主机平台徽标（`Mac` / `Win`）；点击「进入终端」或「打开目标文件」时自动携带该消息的 `host_id` 精准跳转。

---

## 3. Windows 端详细技术方案（复刻 `mac-agent`）

### 3.1 代码组织策略：统一核心 + Go Build Tags（拒绝分叉复制）

强烈建议**不要**新建独立复制仓库，而是将现有 `mac-agent/` 重构为跨平台 **Desktop Agent**（可保留原目录或平滑升级模块结构，编译产出 `darwin/{arm64,amd64}` 与 `windows/{amd64,arm64}`）：

- **100% 跨平台共享层（~75% 代码）**：
  - 反向 WSS 隧道、心跳、断线重连、RPC 分发、流式分片（`cmd/ai-audit-agent`）
  - 三大 AI Hook 协议解析与风控评估（`internal/adapters`、`internal/risk`、`internal/proto`）
  - 文件系统核心逻辑、乐观锁、Excel (`excelize`)、PPTX 大纲、Git 命令封装（`internal/fsengine`、`internal/gitengine`）
  - 增量用量扫描引擎、聚合缓存、本机 Web 看板（`internal/usage`）
  - `agy` 账号元数据结构、到期状态机、配额关联（`internal/agyauth/manager.go` 核心逻辑）
  - `agywatch` 权限提示识别状态机（`internal/agywatch/parser.go`）
- **平台抽象层（`*_darwin.go` / `*_windows.go`）**：将 12 处 OS 差异封装到极薄的接口后面。

### 3.2 逐模块平台差异与 Windows 复刻方案

| 模块 | macOS 现有实现 | Windows 复刻实现 | 风险与关键细节 |
| :--- | :--- | :--- | :--- |
| **1. 远程终端与同屏复用**（`internal/term`） | `creack/pty` + `tmux`（支持手机与 Mac 共享同一终端画面、断线保活、关窗自动清理） | **核心方案：基于 Windows 原生 `ConPTY` 内置轻量会话多路复用器（`winmux`）**（详情见 §3.3）+ **可选自动发现 WSL2 `tmux` 会话** | Windows 无原生 `tmux`，`creack/pty` 仅支持 Unix。内置 ConPTY 多路复用器是实现「手机新建终端 → 电脑弹 Windows Terminal 同屏交互」且零重依赖的最优解。 |
| **2. 电脑端同步弹窗终端** | `open -a Terminal <.command>` | 优先拉起 **Windows Terminal (`wt.exe`)**，回退 `powershell.exe` / `cmd.exe`，执行 `ai-tmux.exe attach <sess>` | 需在交互用户会话内启动；监听控制台关闭事件通知守护进程在无手机挂载时销毁会话。 |
| **3. 本机 IPC（Hook ↔ Agent）** | Unix Domain Socket (`~/.local/run/ai-audit.sock`) | **Windows Named Pipe** (`\\.\pipe\ai-audit-<sid>`)，通过 `github.com/Microsoft/go-winio` 暴露标准 `net.Listener` 承载原 HTTP-over-IPC 路由 | Named Pipe 无需开放本地 TCP 端口、不触发 Windows Defender 防火墙弹窗、支持当前用户 SID ACL 隔离；`ai-audit-hook.exe` 零逻辑改动。 |
| **4. 后台常驻守护** | `launchd` (`~/Library/LaunchAgents/*.plist`，运行于 `gui/<uid>`) | **任务计划程序（Task Scheduler）用户登录触发任务** + 守护进程以 `-ldflags="-H=windowsgui"` 编译隐藏控制台 + **轻量系统托盘图标**（显示在线状态、一键打开用量网页/重启/退出） | **关键避坑**：绝不能用普通 SYSTEM Windows Service（Session 0 隔离），否则无法弹审批悬浮窗、无法弹终端、无法读取桌面键鼠空闲时间及当前用户凭据库！ |
| **5. 空闲与锁屏检测**（`internal/idle`） | `ioreg` 查 `HIDIdleTime` 与 `CGSSessionScreenIsLocked` | Win32 API（纯 Go `golang.org/x/sys/windows`，零 CGO）：<br>- 空闲时间：`user32!GetLastInputInfo` + `kernel32!GetTickCount64`<br>- 锁屏状态：`user32!OpenInputDesktop` + `wtsapi32!WTSRegisterSessionNotification` 监听 `WTS_SESSION_LOCK/UNLOCK` | 比 macOS 派生 `ioreg` 子进程更轻、延迟 < 1ms。 |
| **6. 防休眠守护**（`internal/awake`） | `/usr/bin/caffeinate -dimsu` | `kernel32!SetThreadExecutionState(ES_CONTINUOUS \| ES_SYSTEM_REQUIRED \| ES_DISPLAY_REQUIRED)`（在 `runtime.LockOSThread()` 专用 goroutine 上维护） | 零外部进程、退出自动恢复系统休眠。 |
| **7. 桌面悬浮审批窗**（`prompt/`） | Swift AppKit 独立程序 `ai-audit-prompt`（548 行） | 独立轻量 `ai-audit-prompt.exe`：<br>- **推荐方案**：**C# / WPF（.NET 8/9 Self-Contained 或系统自带 .NET Framework 4.8 WPF，零额外安装包！）** 实现与 macOS 视觉一致的右下角置顶无边框圆角悬浮审批卡（暗色毛玻璃、高危红框、倒计时、输入理由暂停三端同步）；<br>- **备选方案**：Go + WebView2 轻量悬浮窗。 | **跨进程控制协议升级**：Windows 不支持 `SIGUSR1`/`SIGUSR2`，将「远程暂停/恢复/关闭弹窗」升级为通过 **stdin 持续管道发送 NDJSON 指令**（`{"cmd":"pause"}` / `{"cmd":"resume"}` / `{"cmd":"close"}`），Mac 与 Windows 统一这套双向管道协议！ |
| **8. `agy` 多账号凭据库**（`internal/agyauth`） | macOS Keychain (`/usr/bin/security`) | **Windows Credential Manager**（Win32 `advapi32!CredReadW` / `CredWriteW` / `CredDeleteW`，受当前用户 DPAPI 保护） | 1. 同用户进程静默读写，**天然无 macOS Keychain 的 ACL 弹窗问题**；<br>2. **Phase 0 必测**：在 Windows 真机登录一次 `agy` 后执行 `cmdkey /list`，核实 `agy` 实际使用的 `TargetName`（如 `gemini:antigravity`）、编码格式及是否受 Credential Manager 2560 字节上限影响；<br>3. 文件锁 `syscall.Flock` 拆分为 `flock_unix.go` / `flock_windows.go`（`windows.LockFileEx`）。 |
| **9. 系统代理探测** | `scutil --proxy` + `~/.zshrc` | 环境变量 + 注册表 `HKCU\Software\Microsoft\Windows\CurrentVersion\Internet Settings`（`ProxyEnable` / `ProxyServer` / `ProxyOverride`） | 兼容 Clash Verge / v2rayN / 系统代理，零外部进程。 |
| **10. AGY 审批守卫**（`internal/agywatch`） | 轮询 `tmux capture-pane` + `send-keys` | 直接读取内置 ConPTY 多路复用器的 **虚拟屏幕文本缓冲**（`CapturePane`），复用 100% 现有 `ParsePermissionPrompt()`，决策后向对应 ConPTY 写入 `\r` / 方向键 | 零外部命令轮询，响应延迟可降至 ~50ms。 |
| **11. 远程文件引擎**（`internal/fsengine`） | `rg`、`/usr/bin/sips`、`/usr/bin/textutil`、`pdftoppm`/`pdfinfo`、`~/.Trash` | - **路径沙箱**：支持多盘符根目录（如 `D:\code`）、大小写不敏感前缀校验、拒绝 `\\server\share` UNC 路径；<br>- **图片缩放**：改用纯 Go 解码缩放（`image/jpeg` + `golang.org/x/image/draw` + WebP 支持）替代 `/usr/bin/sips`，**Mac/Win 统一零外部依赖**；<br>- **Word `.docx`**：纯 Go 解析 ZIP/XML 转干净 HTML（替代 `/usr/bin/textutil`），或前端 Mammoth.js 渲染；<br>- **PDF 渲染**：内置便携 `poppler`（`pdftoppm.exe` / `pdfinfo.exe`）或 `pdfium` 动态库；<br>- **回收站**：Win32 `SHFileOperationW(FO_DELETE, FOF_ALLOWUNDO)` 移入系统回收站；<br>- **代码搜索**：优先调用 `rg.exe`，未安装时优雅回退纯 Go 并发搜索。 | 所有子进程必须设置 `syscall.SysProcAttr{HideWindow: true}`，杜绝 Windows 终端黑框闪烁。 |
| **12. Git 与用量统计**（`gitengine` / `usage`） | `/usr/bin/git`；扫描 `~/.claude` / `~/.codex` / `~/.gemini`；Claude OAuth 读 Keychain | - `git` 改为 `exec.LookPath("git")` + `Program Files\Git\cmd\git.exe` 探测 + `HideWindow: true`；<br>- 日志路径基于 `os.UserHomeDir()`（`%USERPROFILE%\.claude\projects` 等）高复用，需在 Windows 实测确认三大 CLI 实际落盘目录与 `credentials.json` 位置；<br>- `agy_quota.go` 文件锁抽离跨平台实现。 | 约 95% 代码直接复用。 |
| **13. 安装、Hook 接线与 CLI 补全** | `install.sh` + Zsh 补全 + `ai-tmux` shell 脚本 | **提供 `ai-audit.exe install` 原生安装命令**（免除 PowerShell `ExecutionPolicy` 拦截）+ 可选 `install.ps1`；写入三大 AI `hooks.json`/`settings.json` 时正确处理 Windows 绝对路径转义与引号；提供 PowerShell `Register-ArgumentCompleter` 动态补全脚本；`ai-tmux.exe` 为 Go 原生编译，在 PowerShell / CMD / Git Bash 下体验一致。 | 同时将 `ai-task-title` 能力内化进 Go 二进制（避免 Windows 依赖 Python3 脚本）。 |

### 3.3 Windows ConPTY 会话多路复用器（`winmux`）深度设计

这是 Windows 端复刻 Mac 体验最核心的模块。设计思路如下：

```mermaid
flowchart LR
    subgraph Agent["ai-audit-agent.exe (Session Pool)"]
        PTY["ConPTY 实例<br/>(powershell / claude / codex / agy)"]
        VT["轻量 VT100 屏幕缓冲 + 64KB 环形输出缓冲<br/>(供重连回放 & agywatch 抓屏)"]
        HUB_S["多客户端广播器<br/>Client A: 手机 WSS 流<br/>Client B: 本机 ai-tmux.exe (Named Pipe)"]
        PTY <--> HUB_S
        PTY --> VT
    end

    WT["Windows Terminal (wt.exe)<br/>运行 ai-tmux.exe attach <name>"] <-->|"Named Pipe 双向字节流"| HUB_S
    PHONE["Android / iOS 手机 xterm.js"] <-->|"WSS 加密隧道"| HUB_S
```

- **电脑主动启动 AI**：用户在 PowerShell/Git Bash 执行 `ai-tmux agy` / `ai-tmux claude` / `ai-tmux codex`：
  1. `ai-tmux.exe` 通过 Named Pipe 请求 `ai-audit-agent.exe` 创建（或复用）一个 ConPTY 会话（带工作目录、环境变量、代理、`agy` 账号切号）；
  2. `ai-tmux.exe` 立即进入 Raw Console Mode 并 attach 到该会话，电脑端无感使用；
  3. 手机端会话列表自动出现该会话，随时一键切入同屏围观和输入！
- **手机新建终端（可选 `agy` 账号）**：
  1. 手机下发 `term.open(mode="new_agy", agy_account="268zhb", cwd="D:\\work")`；
  2. `ai-audit-agent.exe` 持锁切换 Windows Credential Manager → 创建 ConPTY 会话跑 `agy` → 立即流式回传手机 xterm.js；
  3. 同步调用 `wt.exe new-tab ai-tmux.exe attach <sess>`（未装 Windows Terminal 时回退 `cmd /c start ai-tmux.exe attach <sess>`）在电脑端弹出同步窗口；
  4. **窗口/进程生命周期对齐 v2.7.2**：AI 正常退出时自动销毁会话并关闭本机窗口；电脑窗口被叉掉且无手机挂载时通过 Win32 Job Object 干净终止整棵子进程树，不留孤儿进程。
- **WSL2 兼容增强**：若用户习惯在 WSL2 Ubuntu 中运行 `claude`/`codex`/`agy` + `tmux`，`term` 模块可增加可选开关探测 `wsl.exe tmux list-panes -a`，将 WSL2 会话与原生 ConPTY 会话统一呈现在手机列表中！

---

## 4. iOS 端详细技术方案（复刻 Android 端）

### 4.1 技术栈选型对比

| 维度 | 方案 A：原生 SwiftUI + UIKit（推荐） | 方案 B：Flutter / React Native | 方案 C：Compose Multiplatform (KMP) |
| :--- | :--- | :--- | :--- |
| **开发与维护成本** | **最优**：Android 端（9,184 行）不动；SwiftUI 天生契合现有仿 iOS 极简设计语言，预计 ~4,500–5,500 行即可完整复刻 | 需全量重写移动端或维护两套完全不同框架，反而增加复杂度 | Android 侧大量深度绑定 Android API（FGS/MediaStore/ExoPlayer/OriginOS），迁移重构成本极高 |
| **WebView 资源复用** | **100% 复用**现有 `xterm.js`、`addon-fit.js`、`highlight.js`、`marked.js` 及全部 HTML 模板 | 需经 WebView 插件二次桥接，触摸/键盘焦点问题多 | 同左 |
| **后台锁屏审批 (APNs)** | **原生一等公民**：Swift 直接编写 `UNNotificationCategory`、内联输入回复、Notification Service Extension、Live Activities | 仍必须全部写原生 Swift Extension 与 AppDelegate 桥接 | 仍必须全部写原生 Swift |
| **流式音视频与文档** | 原生 `AVPlayer` + `PDFKit` + `QLPreviewController` + `UIActivityViewController`，丝滑低内存 | 依赖第三方插件，自定义鉴权 HTTP 206 Range 踩坑多 | 同左 |
| **App 体积与流畅度** | **< 8 MB**，120Hz ProMotion 原生丝滑 | 30–50 MB，额外渲染引擎开销 | 30–40 MB，iOS 生态成熟度不如 SwiftUI |

**结论**：采用 **原生 SwiftUI（iOS 16+）+ 少量 UIKit 桥接（`WKWebView`、`AVPlayer`、扫码、系统分享）**，与现有原生 Android 共享 `shared/web-assets/` 静态资源和同一套 Relay 协议。

### 4.2 核心难点攻坚：iOS 后台推送与锁屏快捷审批

Android 靠 `ForegroundService` 在后台维持 WSS 长连接；而 **iOS 退后台约 30 秒后系统会冻结进程并断开 Socket**，因此 iOS 必须采用 **「前台 WSS 实时流 + 后台 APNs 唤醒与交互通知」双通道架构**：

```mermaid
sequenceDiagram
    participant Host as Mac / Windows Agent
    participant Relay as 阿里云 Relay (+APNs Sender)
    participant Apple as Apple APNs (HTTP/2)
    participant iOS as iPhone (锁屏/后台)

    Host->>Relay: approval.create (host_id, agent, summary, risk, expires_at)
    par 前台在线通道
        Relay-->>iOS: WSS approval.created（若 App 在前台）
    and 后台锁屏通道
        Relay->>Apple: HTTP/2 POST /3/device/{token}<br/>interruption-level: time-sensitive<br/>category: APPROVAL_ACTION<br/>apns-collapse-id: approval-{id}
        Apple-->>iOS: 锁屏弹出高优审批通知（穿透专注模式）
    end

    Note over iOS: 用户在锁屏长按/下拉通知，直接点「允许」或「拒绝并输入理由」
    iOS->>Relay: AppDelegate/UNUserNotificationCenter 后台静默请求<br/>POST /api/v1/approvals/{id}/decide (Bearer APP_TOKEN)
    Relay-->>Host: WSS approval.decision (decided_by="ios_app")
    Relay->>Apple: 静默推送更新/撤销通知（若多端联动）
```

1. **Relay 侧新增 APNs 推送模块（极简、低内存）**
   - 使用 Apple 官方 **Token-Based Authentication（`.p8` 私钥 + Key ID + Team ID + Bundle ID）**，纯 Go 标准库 `crypto/ecdsa` + `net/http` (HTTP/2) 实现，**无需引入重型 SDK，内存增量 < 2 MB**；
   - 新增接口：`POST /api/v1/devices/push-token`（App 启动与 Token 刷新时上报）与 `DELETE /api/v1/devices/push-token`；
   - 推送策略：
     - `approval.created`：`apns-priority: 10`，`interruption-level: "time-sensitive"`（需开启 `Time Sensitive Notifications` 能力，在专注模式下也能秒达），带 `category: "APPROVAL_ACTION"`（或高危开启门禁时 `APPROVAL_HIGH_RISK`）；
     - `approval.updated`：发静默后台推送（`apns-push-type: background`, `content-available: 1`）并带 `resolved_approval_id`，由 iOS 清理通知中心已失效审批（避免用户在电脑点完允许后手机锁屏还残留旧卡片）；
     - `message.created`：普通任务完成推送（`interruption-level: "active"`），带 `tmux_session`、`host_id`，点击直接跳进对应主机终端。
2. **iOS 锁屏快捷审批动作（完全对齐 Android）**
   - `APPROVAL_ACTION` 类别注册 3 个动作：
     - `允许`（`options: []`，后台静默调 `/decide`，不解锁不拉起 App）
     - `拒绝`（`UNTextInputNotificationAction`，锁屏直接弹出键盘输入拒绝理由，点发送后台提交）
     - `退回电脑`（`options: []`，后台静默交回桌面端）
   - `APPROVAL_HIGH_RISK` 类别（当开启「高危需打开 App 确认」时）：仅提供 `打开确认`（`options: [.foreground, .authenticationRequired]`），解锁并进入 App 触发 Face ID 确认。
   - **可选增强（Phase 2）**：接入 **Live Activities（灵动岛 + 锁屏实时倒计时）**，直观展示待审批剩余秒数与「输入中已暂停」状态。
3. **关于 Apple 开发者账号与分发的现实说明**
   - **推荐路径（完整体验）**：个人 Apple Developer 账号（$99/年）→ 支持 **APNs 正式推送** + **Time Sensitive 通知** + **TestFlight 90 天免重签安装**（后续也可按需上架 App Store）。
   - **零成本过渡路径（无付费账号时）**：免费 Apple ID 个人签名**无法开启 APNs 权限**且每 7 天过期一次；若短期不买开发者账号，可在 Relay 侧加一个可选 Webhook（转发到 **Bark** 或 **ntfy iOS** 仅做锁屏唤醒，点击通知通过 URL Scheme 拉起自签 iOS App 审批），但会缺失「锁屏通知栏直接点允许/拒绝」。

### 4.3 iOS 客户端功能 1:1 复刻清单（对照 Android `v2.7.3`）

| 模块 | Android 现有实现 | iOS 原生复刻方案 |
| :--- | :--- | :--- |
| **导航与视觉体系** | 仿 iOS 5-Tab（消息 / 终端 / 文件 / 用量 / 控制）、明暗主题 | 原生 SwiftUI `TabView` + `ColorScheme`（系统/浅色/深色）+ `NavigationStack` + 原生 `SF Symbols`，并新增顶部多主机切换胶囊 |
| **配置与安全存储** | `SharedPreferences` (`ConfigStore.kt`) | 服务器地址与偏好存 `UserDefaults`（App Group 共享给 Notification Extension），**`app_token` 存入 iOS Keychain** |
| **生物识别门禁** | `androidx.biometric` | `LocalAuthentication`（`LAContext`：Face ID / Touch ID + 锁屏密码回退） |
| **扫码配对** | ZXing `ScanContract` | `AVCaptureSession`（或 iOS 16+ `DataScannerViewController`）直接识别 `ai-audit pair` 二维码 |
| **实时终端 (`TerminalScreen`)** | WebView + `xterm.js` + 可拖动 3 页悬浮手柄 + 7 行虚拟全键盘 + 中文提示词条 + 原屏/适屏 + 横竖屏 + 新建终端选 `agy` 账号 Sheet | `WKWebView` **100% 复用** `assets/terminal/*`（`WKScriptMessageHandler` 桥接 `onReady`/`onInput`/`onResize`）；原生 SwiftUI 复刻可拖动悬浮手柄、完整虚拟全键盘（粘滞 Ctrl/Alt/Shift/Fn/符号层）、中文提示词条、`NewTerminalSheet`（选主机、工作目录、`agy` 账号、到期二次确认、Shell） |
| **文件浏览与搜索** | `FilesScreen.kt`（面包屑、排序、收藏、文件名/`rg` 搜索、新建/重命名/废纸篓） | SwiftUI `List` + `searchable` + 上下文菜单，完整复用 `/api/v1/fs/*` |
| **多格式纯内存预览 & 编辑** | - 代码/Markdown/Diff/Word：`WebView` 静态 HTML<br>- 图片：手势缩放轮播<br>- PDF：逐页图 + 跳页<br>- Excel：二维冻结表头 + 单元格编辑<br>- 音视频：`Media3 ExoPlayer` Range 206 流 | - 代码/Markdown/Diff/Word：`WKWebView` **100% 复用** `assets/viewer/*`<br>- 图片：`UIScrollView` / SwiftUI 双指缩放 + `TabView(.page)` 左右切换<br>- PDF：逐页流式图 + 原生手势缩放（兼顾大文件零整包下载）<br>- Excel：二维双向滚动冻结表头 + 单元格弹窗编辑 + SHA256 乐观锁<br>- 音视频：`AVPlayer` + 自定义 `AVAssetResourceLoaderDelegate`（注入 `Authorization: Bearer` 头走 HTTP 206 Range 流式播放） |
| **文件分片下载与保存** | `FileDownloadManager.kt`（2MB 分片 Range → Android `MediaStore` Download） | `URLSession` 2MB 分片 Range 下载到临时目录 → `UIDocumentPickerViewController` / `UIActivityViewController` 一键存入 iOS「文件」App、相册或 AirDrop 分享，下载完成/取消自动清理临时文件 |
| **Git 工作台** | `GitWorkbenchScreen.kt` + `DiffViewerScreen.kt` | 完整复刻仓库横幅、红绿 Diff（复用 `diff.html`）、勾选批量 Commit、受保护分支确认 Push、Pull、Log、丢弃改动 |
| **用量与配额看板** | `UsageScreen.kt`（KPI、多账号独立配额与倒计时、模型明细、14 天堆叠柱图） | 原生 SwiftUI + **Apple `Charts` 框架**绘制 14 天堆叠柱状图（iOS 16+ 原生支持点击交互），并支持切换单主机 / 多主机汇总 |
| **控制与自检中心** | `ControlScreen.kt`（连接状态、审批模式、超时、开关、OriginOS 保活体检） | 完整复刻全部开关与模式；将 OriginOS 电池保活体检替换为 **iOS 通知与 APNs 推送状态自检**（通知权限、Time-Sensitive 权限、APNs Token 注册状态、一键发送测试推送） |

### 4.4 本机构建环境现状与前置准备

经实测当前开发机状态：
- 当前 Mac 仅安装了 `CommandLineTools`（Swift 6.4.2），**尚未安装完整的 `/Applications/Xcode.app`**。
- 启动 iOS 编码与真机调试前需准备：
  1. 从 App Store 或 Apple Developer 下载安装 **Xcode**（提供 iOS SDK、Simulator 与 `xcodebuild`）；
  2. 确认 Apple 开发者账号方案（是否启用 $99/年 Apple Developer Program + APNs `.p8` 密钥）。

---

## 5. 分阶段实施路线图（推荐顺序）

为确保每一步都可独立验证上线、不破坏现有 `Android ↔ Mac` 稳定运行，建议按 **4 个清晰阶段**推进：

```mermaid
flowchart LR
    P1["Phase 1<br/>Relay 多主机架构升级<br/>+ APNs 推送能力<br/>+ 现有 Mac/Android 回归"] --> P2["Phase 2<br/>Windows 桌面端落地<br/>Go 平台抽象 + ConPTY 多路复用<br/>+ CredMan + Win 悬浮窗"]
    P2 --> P3["Phase 3<br/>Android 多主机适配<br/>（实现 Android 同时控制 Mac/Win）"]
    P3 --> P4["Phase 4<br/>iOS 原生 SwiftUI 客户端<br/>（APNs 锁屏审批 + 5-Tab 完整复刻<br/>实现 iOS 同时控制 Mac/Win）"]
```

### Phase 1：中转层升级（多主机路由 + APNs 基础设施）
- **改动范围**：`relay/` + `mac-agent/` 握手字段补充（完全向后兼容旧版 App/Agent）
- **交付物**：
  - `Hub` 支持多台桌面主机并存与 `host_id` 路由；
  - SQLite 无停机增量迁移（`host_id`、`push_devices`）；
  - Relay 集成轻量纯 Go APNs HTTP/2 推送器（通过环境变量开关，未配置 `.p8` 时静默不启用，零影响现网）；
  - 完整单元与集成测试（模拟 Mac + Windows 双机并发在线 + 互不干扰审批/终端/文件）。

### Phase 2：Windows 端（复刻 Mac 全部核心能力）
- **Phase 2A（先期实测验证）**：在目标 Windows 机核实 `claude` / `codex` / `agy` 路径、Hook 触发格式、Windows Credential Manager 中 `agy` 的精确 `TargetName` 与编码格式。
- **Phase 2B（核心守护与平台抽象）**：
  - 抽离 `idle` / `awake` / `flock` / `proxy` / `ipc`（Named Pipe）/ `keychain`（Credential Manager）/ `fsengine`（纯 Go 图片与 `.docx`、回收站、多盘符）的 `_darwin.go` & `_windows.go`；
  - 实现 **ConPTY 会话池 + `ai-tmux.exe` + Windows Terminal 自动弹窗 + `agywatch` 虚拟屏守卫**；
  - 实现 **Windows 桌面悬浮审批窗 `ai-audit-prompt.exe`**（C# WPF，支持双向暂停/恢复同步）；
  - 实现 `ai-audit.exe install` 一键配置开机登录自启任务、托盘与三大 AI Hook + PowerShell 补全。

### Phase 3：Android 端多主机 UI 升级
- **改动范围**：`android/`
- **交付物**：顶部主机切换胶囊、消息/审批来源主机标识、终端/文件/用量/控制按选中 `host_id` 自动切换与跳转。完成后即率先达成 **Android → Mac + Windows 双控**！

### Phase 4：iOS 原生端（1:1 复刻 Android）
- **Phase 4A（MVP 闭环）**：Xcode 工程骨架（XcodeGen / SwiftPM 管理）、扫码配对 + Keychain、前台 WSS + 后台 APNs 锁屏快捷审批（允许 / 输入理由拒绝 / 退回电脑）、消息流、控制面板与主机切换。
- **Phase 4B（终端与 `agy` 选号）**：抽离共享 `shared/web-assets/`，`WKWebView` 集成 `xterm.js` + 悬浮手柄 + 完整全键盘 + 中文提示词条 + `NewTerminalSheet`（支持选 Mac/Win 的 `agy` 账号启动）。
- **Phase 4C（文件、Git 与用量）**：文件浏览与搜索、全格式预览与乐观锁编辑、`AVPlayer` 鉴权流播放、分片下载保存、Git 工作台、Apple `Charts` 用量看板。

---

## 6. 需要提前确认的关键决策项

在进入编码实施前，建议先确认以下 5 个边界决策：

| 序号 | 决策项 | 推荐选项 | 备选 / 说明 |
| :---: | :--- | :--- | :--- |
| **1** | **iOS 签名与后台推送方式** | **Apple Developer ($99/年) + 原生 APNs + TestFlight** | 唯一支持锁屏直接点「允许/拒绝」且免 7 天重签的方案；若暂不购买，则前期需用免费签 + Bark/ntfy 做锁屏唤醒过渡。 |
| **2** | **Windows 上 AI 的运行环境** | **原生 Windows PowerShell/CMD（ConPTY 会话池）+ 可选 WSL2 `tmux` 自动发现** | 若你的 Windows 上所有 AI 都只跑在 WSL2 里，可大幅简化终端层（直接复用 WSL2 `tmux`）；若跑原生 Windows CLI，则走内置 ConPTY 多路复用器。 |
| **3** | **多主机部署方式** | **单台阿里云 Relay 同时托管 Mac + Windows**（共用同一中转服务，通过 `host_id` 切换） | 省服务器、省维护、手机端一个 App 无缝切换全部电脑；也支持同时查看两台电脑的消息流。 |
| **4** | **实施优先级顺序** | **先 Phase 1+2+3（打通多主机与 Windows 端），再 Phase 4（iOS 端）** | Windows 端可直接在当前 Mac 交叉编译（`GOOS=windows`）并立即配合现有 Android 验证；iOS 端需等本机安装 Xcode 并确认 Apple 账号后启动。 |
| **5** | **Windows 桌面悬浮审批窗技术栈** | **C# WPF（基于 Windows 内置 .NET Framework 4.8，单文件 < 500 KB、零额外运行库）** | 无需在 Windows 装额外运行时，支持系统级置顶透明圆角窗口与极低内存占用。 |
