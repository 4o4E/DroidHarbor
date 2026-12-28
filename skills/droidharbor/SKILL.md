---
name: droidharbor
description: 使用 DroidHarbor 认领真机 Android 设备，通过任务级原生 ADB 网关连接、操作设备、显式续租并在完成后释放。每当任务需要使用 DroidHarbor 托管手机时启用。
---

# DroidHarbor 设备访问指南

本 Skill 用于通过内置 `droidharbor-cli` 认领并访问 DroidHarbor 托管的真机 Android 设备。

## 1. 选择内置 CLI

从当前 Skill 安装目录（解析为绝对路径）选择对应平台的 CLI：

- Windows amd64：`<skill-directory>\scripts\windows-amd64\droidharbor-cli.exe`
- Linux amd64：`<skill-directory>/scripts/linux-amd64/droidharbor-cli`（解压后首次执行 `chmod u+x`）

下文 `<cli>` 表示该绝对路径（PowerShell 调用带引号路径时前面加 `&`）。任务连接使用调用机已安装的原生 `adb`（通过 `--adb-bin` 传入绝对路径），不限定特定 `platform-tools` 版本，按实际能力协商。

## 2. 调用方配置

CLI 执行 `capabilities`、`devices`、`claim` 时直接读取当前用户目录下的 `~/.config/droidharbor/config`（Windows 为 `%USERPROFILE%\.config\droidharbor\config`），每行一条 `key=value`：

```dotenv
server=https://droidharbor.example
token=<caller-token>
```

其中 `token` 来自服务端**调用凭证**页面。若文件缺失或配置无效，请让用户自行更新该文件（不要在对话或输出中打印 token）。后续针对已有租约和连接的命令只读取 `--task-dir` 中保存的任务状态。

## 3. 查看设备与认领

为每次任务准备一个独立的空私有目录（`<task-dir>`，父目录需预先存在；Linux 权限 `0700`，Windows 私有 ACL）和唯一 `<task-id>`：

```text
<cli> version
<cli> capabilities
<cli> devices
<cli> claim --task-dir <task-dir> --task-id <task-id> [--tag <tag> ...] [--device-name <exact-name> | --device-id <complete-id>]
<cli> status --task-dir <task-dir>
```

- 建连前确认 `capabilities` 返回 API 主版本 `1` 且包含 `remoteAdb`。
- 用户指定标签时，在首次 `claim` 中带上全部 `--tag`；指定某台设备时使用 `--device-name` 或 `--device-id`（两者互斥）。重名会返回 `DEVICE_NAME_AMBIGUOUS` 和候选 ID，改用完整 `--device-id` 即可。
- 每次认领获得 900 秒租约。若 `claim` 返回退出码 `6`（结果未知），使用原 `<task-dir>` 和完全相同的参数重跑一次即可按幂等键取回原结果。

## 4. 建立任务连接并用原生 ADB 访问

在前台启动 `connect` 并在整个设备操作期间保持运行：

```text
<cli> connect --task-dir <task-dir> --adb-bin <absolute-adb-path>
```

当 `connect` 向 stdout 输出一行包含 `"status": "active"` 的 JSON 时即表示连接就绪（也可随时运行 `<cli> env --task-dir <task-dir>` 读取同一份连接信息）。

后续所有原生 ADB 操作直接拼接 JSON 返回的 `adbBinary` 与 `adbArgs`（逐项作为独立参数传入，保留 `-H`、`-P`、`-s`）：

```text
<adbBinary> <adbArgs...> get-state
<adbBinary> <adbArgs...> shell <command...>
<adbBinary> <adbArgs...> push <local-file> <remote-path>
<adbBinary> <adbArgs...> pull <remote-path> <local-file>
<adbBinary> <adbArgs...> install <local.apk>
```

截图需捕获原始二进制流（Windows 使用 `cmd.exe` 重定向，不要用旧版 PowerShell `>`）：

```text
<adbBinary> <adbArgs...> exec-out screencap -p > screenshot.png
```

- 设备网关支持标准 `shell` / `shell_v2`、`sync`（`push`/`pull`）和 `exec-out`，可直接执行文件传输、APK 安装、shell 命令和截图；不支持 `forward`/`reverse`。
- 新认领的手机可能保留之前的界面和应用状态，操作前先观察当前屏幕。
- 所有操作仅通过上述任务专用 `adbBinary` 和 `adbArgs` 发起，不触碰调用机默认 ADB Server。

## 5. `app` 辅助子命令（可选）

在活动连接上，也可通过 `<cli> app <subcommand> --task-dir <task-dir> ...` 执行基于 UI 树的界面操作（无需手拼 `adbArgs`）：

| 命令 | 用途与关键参数 |
| --- | --- |
| `app open` | 启动已安装应用并返回当前前台与首屏截图：`--package <pkg>`，可选 `--expect-node <selector>` |
| `app find` | 查找当前界面匹配控件：`--package <pkg> --target <selector>` |
| `app tap` | 点击唯一目标并等待预期条件：`--package <pkg> --target <selector>` + `--expect-node` / `--expect-activity` / `--expect-package` |
| `app input` | 向已聚焦输入框写入单行文本（支持中文等非 ASCII 字符，不自动提交）：`--package <pkg> --target <selector> --text <value>` |
| `app wait` | 仅观察等待页面或控件出现：`--package <pkg>` + 可选预期参数 |
| `app read-list` | 分屏读取可滚动列表条目：`--package <pkg> --target <list-selector> --item <row-selector> --expect-node <marker> [--max-screens 1..8]` |

- `<selector>` 为单个 JSON 对象，支持字段：`id`、`class`、`text`、`description`、`enabled`、`focused`、`clickable`、`selected`、`scrollable`（精确匹配且取 AND）。Windows PowerShell 5.1 传 JSON 参数时需转义内部双引号，如 `--target '{\"text\":\"搜索\"}'`。
- `--timeout` 默认 `12s`（非 ASCII 输入 `20s`，`read-list` `30s`，范围 `2s`–`60s`）。
- 成功输出 JSON 至 stdout，失败详情在 stderr JSON 的 `details` 中；无法可靠读取控件树时会返回当前截图路径 `screenshot.path`。

## 6. 续租、断开与释放

租约有效期 900 秒，且**不会**随连接或流量自动延长。长任务需在到期前另发续租命令：

```text
<cli> renew --task-dir <task-dir>
```

任务结束后，依次断开连接并释放租约：

```text
<cli> disconnect --task-dir <task-dir>
<cli> release --task-dir <task-dir>
```

## 7. CLI 退出码

| 退出码 | 含义 |
| --- | --- |
| `0` | 成功 |
| `1` | 输出失败 |
| `2` | 参数或本地配置错误 |
| `3` | 身份或权限失败 |
| `4` | 连接或服务端响应失败 |
| `5` | 能力或业务状态冲突（设备忙碌、无匹配设备、租约已结束等） |
| `6` | 写操作结果未知（`renew`/`release`/`disconnect` 先查 `status`/`env`；`claim` 用原参数幂等重跑） |
