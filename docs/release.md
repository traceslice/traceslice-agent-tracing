# 发布与分发指南（维护者文档）

本文档面向 `traceslice-agent-tracing` 项目维护者，说明跨平台构建、GitHub Releases 自动发布、官网 302 重定向配置以及安装脚本验收流程。

- GitHub 仓库：`https://github.com/traceslice/traceslice-agent-tracing`
- 默认分支：`main`

## 1. 整体发布架构

```mermaid
flowchart LR
    Dev["维护者推送 Tag (vX.Y.Z)"] --> GHA["GitHub Actions (release.yml)"]
    GHA --> Test["go vet & go test ./..."]
    Test --> GR["GoReleaser v2 (CGO_ENABLED=0)"]
    GR --> Assets["5 平台压缩包 + checksums.txt"]
    Assets --> GHRel["GitHub Releases"]

    User["终端用户"] --> Site["www.traceslice.com/install.sh 或 install.ps1"]
    Site -- "HTTP 302" --> Raw["GitHub Raw (main/scripts/)"]
    Raw --> Script["本地执行安装脚本"]
    Script -- "HTTPS 下载 + SHA256 校验" --> GHRel
    Script --> Bin["安装单二进制 CLI"]
```

首批发布目标（5 个平台）：

- `darwin/arm64` → `traceslice-agent-tracing_<version>_darwin_arm64.tar.gz`
- `darwin/amd64` → `traceslice-agent-tracing_<version>_darwin_amd64.tar.gz`
- `linux/arm64` → `traceslice-agent-tracing_<version>_linux_arm64.tar.gz`
- `linux/amd64` → `traceslice-agent-tracing_<version>_linux_amd64.tar.gz`
- `windows/amd64` → `traceslice-agent-tracing_<version>_windows_amd64.zip`
- 校验文件：`checksums.txt`（SHA256）

## 2. 安装 GoReleaser

本地验证打包需要 GoReleaser v2：

- **macOS（Homebrew）：**
  ```sh
  brew install goreleaser/tap/goreleaser
  ```
- **Go install（任意平台）：**
  ```sh
  go install github.com/goreleaser/goreleaser/v2@latest
  ```

安装后检查版本：

```sh
goreleaser --version
```

## 3. 本地 Snapshot 构建与产物检查

无需推送 Tag 或配置 GitHub Token，即可在本地完整模拟构建：

```sh
# 1. 校验 .goreleaser.yaml 语法与配置
goreleaser check

# 2. 执行跨平台 snapshot 构建（产物输出至 dist/，已被 .gitignore 忽略）
goreleaser release --snapshot --clean
```

检查构建产物：

```sh
# 查看所有安装包与 checksums.txt
ls -lh dist/

# 检查 checksums.txt 内容
cat dist/checksums.txt

# 验证压缩包内文件结构
tar -tzf dist/traceslice-agent-tracing_*_darwin_arm64.tar.gz
unzip -l dist/traceslice-agent-tracing_*_windows_amd64.zip

# 运行本机平台产物并检查 --version 输出
./dist/traceslice-agent-tracing_darwin_arm64_v8.0/traceslice-agent-tracing --version
```

## 4. 发布新版本

正式发布流程：

```sh
# 确保在干净的 main 分支且已同步远端
git checkout main
git pull origin main

# 运行本地测试
go vet ./...
go test ./...

# 创建并推送符合 vX.Y.Z 格式的 Tag
git tag v0.1.0
git push origin v0.1.0
```

推送 Tag 后，`.github/workflows/release.yml` 会自动触发：

1. 拉取完整 Git 历史（`fetch-depth: 0`）。
2. 按 `go.mod` 安装对应 Go 版本。
3. 执行 `go vet ./...` 和 `go test ./...`。
4. 执行 GoReleaser v2，交叉编译 5 个平台并注入 `Version`、`Commit`、`Date`。
5. 自动生成 Release Notes、创建 GitHub Release 并上传 5 个压缩包和 `checksums.txt`。

## 5. GitHub Actions 权限说明

- `.github/workflows/release.yml` 仅使用 GitHub 内置的 `secrets.GITHUB_TOKEN`，并在 workflow 顶部声明最小必要权限：
  ```yaml
  permissions:
    contents: write
  ```
- 无需额外配置 Personal Access Token（PAT）。
- 请在仓库 **Settings → Actions → General → Workflow permissions** 中确认允许 Actions 使用 `GITHUB_TOKEN` 创建 Release（使用 workflow 级 `permissions: contents: write` 即可）。
- `.github/workflows/ci.yml` 仅声明 `permissions: contents: read`，在 `ubuntu-latest`、`macos-latest`、`windows-latest` 上运行全量测试、GoReleaser snapshot 验证及安装脚本检查。

## 6. 官网 302 重定向配置

官网由独立仓库维护，需配置以下两条 HTTP 302 重定向规则：

| 官网入口 URL | 重定向目标（GitHub Raw） |
| --- | --- |
| `https://www.traceslice.com/install.sh` | `https://raw.githubusercontent.com/traceslice/traceslice-agent-tracing/main/scripts/install.sh` |
| `https://www.traceslice.com/install.ps1` | `https://raw.githubusercontent.com/traceslice/traceslice-agent-tracing/main/scripts/install.ps1` |

### Nginx 配置示例

```nginx
location = /install.sh {
    return 302 https://raw.githubusercontent.com/traceslice/traceslice-agent-tracing/main/scripts/install.sh;
}

location = /install.ps1 {
    return 302 https://raw.githubusercontent.com/traceslice/traceslice-agent-tracing/main/scripts/install.ps1;
}
```

### 绕过官网直接从 GitHub Raw 测试安装

在官网 302 规则尚未上线前，可以直接使用 GitHub Raw 地址测试：

**macOS / Linux：**

```sh
curl -fsSL https://raw.githubusercontent.com/traceslice/traceslice-agent-tracing/main/scripts/install.sh | sh
```

**Windows（PowerShell）：**

```powershell
irm https://raw.githubusercontent.com/traceslice/traceslice-agent-tracing/main/scripts/install.ps1 | iex
```

> **兼容性注意**：由于官网 302 指向 `main` 分支的 `scripts/install.sh` 和 `scripts/install.ps1`，修改安装脚本时必须保持与**当前最新已发布稳定版本**的包名格式（`traceslice-agent-tracing_<version>_<os>_<arch>.tar.gz` / `.zip`）及 `checksums.txt` 格式兼容。

## 7. 验证 GitHub Release 与安装脚本

### 验证 GitHub Release

1. 打开 `https://github.com/traceslice/traceslice-agent-tracing/releases/tag/vX.Y.Z`。
2. 确认包含全部 6 个资产文件（5 个平台安装包 + `checksums.txt`）。
3. 确认自动生成的 Release Notes 清晰准确。

### 验证安装脚本（正式发布后）

**macOS / Linux：**

```sh
# 默认安装最新版本到临时目录（不污染本机环境）
TMP_BIN="$(mktemp -d)"
curl -fsSL https://www.traceslice.com/install.sh | TRACESLICE_INSTALL_DIR="$TMP_BIN" sh
"$TMP_BIN/traceslice-agent-tracing" --version
rm -rf "$TMP_BIN"
```

**Windows（PowerShell）：**

```powershell
$env:TRACESLICE_INSTALL_DIR = Join-Path $env:TEMP "traceslice-verify"
irm https://www.traceslice.com/install.ps1 | iex
& "$env:TRACESLICE_INSTALL_DIR\traceslice-agent-tracing.exe" --version
Remove-Item $env:TRACESLICE_INSTALL_DIR -Recurse -Force
```

### 使用本地 Mock 服务器验证安装脚本（无需发布真实 Release）

`scripts/install.sh` 与 `scripts/install.ps1` 均支持通过 `TRACESLICE_DOWNLOAD_BASE_URL` 指向本地 `127.0.0.1` 测试服务器，以便在发布前验证下载、SHA256 校验、重复安装、升级和校验失败回滚逻辑。

## 8. 回退到指定版本

如果某个新版本出现问题，用户可立即通过 `TRACESLICE_VERSION` 回退到上一个稳定版本：

**macOS / Linux：**

```sh
curl -fsSL https://www.traceslice.com/install.sh | TRACESLICE_VERSION=v0.1.0 sh
```

**Windows（PowerShell）：**

```powershell
$env:TRACESLICE_VERSION = "v0.1.0"
irm https://www.traceslice.com/install.ps1 | iex
```

维护者也可以在 GitHub Releases 页面将有问题的版本标记为 Pre-release 或删除，使 `releases/latest` 重新指向之前的稳定版本。

## 9. 首次正式发布前检查清单

- [ ] `main` 分支 CI（Ubuntu / macOS / Windows 单元测试 + GoReleaser snapshot + 脚本 lint）全部通过。
- [ ] 本地执行 `goreleaser check` 和 `goreleaser release --snapshot --clean` 无报错。
- [ ] 确认 5 个平台产物文件名与 `scripts/install.sh`、`scripts/install.ps1` 中的拼装规则完全一致。
- [ ] 确认仓库 **Settings → Actions → General** 允许 `GITHUB_TOKEN` 写入 Release。
- [ ] 推送 `v0.1.0` Tag，确认 Release workflow 成功产出 6 个文件。
- [ ] 在 macOS / Linux / Windows 上通过 GitHub Raw 实测安装脚本并验证 `traceslice-agent-tracing --version` 与 `doctor`。
- [ ] 官网上线 `https://www.traceslice.com/install.sh` 与 `https://www.traceslice.com/install.ps1` 的 HTTP 302 重定向规则，再次验证一键安装命令。
