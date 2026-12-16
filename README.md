# ModelHub

本机 agent 软件模型统一管理网关。把 DevEco Code 等已登录软件里可用的模型，转成一个本机 OpenAI 兼容接口，
供 Codex CLI、Claude Code、任何支持自定义 base_url 的程序共用；同时提供面板做上游开关、模型刷新、连通测试和用量统计。

## 它和 CLIProxyAPI 的分工

| 能力 | CLIProxyAPI | ModelHub |
| --- | --- | --- |
| 多上游统一出口 | 有 | 有 |
| 自动采集本机已登录软件的凭据 | 无 | 有（DevEco / Codex / Claude Code / Gemini / opencode 探测） |
| 直接使用别的 agent 的内置模型 | 无 | 有（DevEco MaaS 适配、opencode 凭据按 provider 拆分接入） |
| 面板统一开关 / 刷新 / 测试 / 用量 | 仅自身代理配置 | 上游维度 |
| Anthropic 协议入口 | 有 | 有（非流式） |

结论：CLIProxyAPI 保留也行，但本机这套场景里 ModelHub 已覆盖它，且多了凭据采集与软件侧接入。

## 从源码构建与运行

前置：Go 1.21+（纯标准库实现，无第三方依赖，可离线构建）。

```bash
# 本地已有 Go 时
go build -o modelhub.exe .

# 让 go 使用本机工具链、不联网拉取新版本
set GOTOOLCHAIN=local && go build -o modelhub.exe .
```

产物 `modelhub.exe` 与源码同级，`ui.html` 已通过 `//go:embed` 编进二进制，单文件即可运行。

首次运行会在 exe 同级目录生成 `hub.json`（含新生成的 API Key）。想改配置位置可设环境变量：

| 环境变量 | 作用 |
| --- | --- |
| `MODELHUB_CONFIG` | 指定配置文件完整路径，默认 `<exe 目录>/hub.json` |

仓库里给的是脱敏模板，手动初始化：

```bash
copy hub.example.json hub.json
```

> `hub.json` / `profiles.json` 属于运行态配置，已在 `.gitignore` 中排除，不要提交。

## 目录结构

| 文件 | 职责 |
| --- | --- |
| `main.go` | 入口、路由注册、本机管理接口、API Key 鉴权 |
| `config.go` | `hub.json` 读写、模型别名解析、Codex 兜底映射 |
| `gateway.go` | `/v1/chat/completions` 转发、SSE 聚合、上游错误透出 |
| `responses.go` | `/v1/responses`（Codex）与 `/v1/messages`（Anthropic）协议翻译 |
| `deveco.go` | DevEco 本机登录态读取与 token 续期 |
| `discover.go` | 上游模型清单发现与标准化 |
| `agents.go` | CLI 客户端一键接入（Claude Code / Codex / opencode / env） |
| `gui_clients.go` | GUI 客户端接入（Claude Desktop / VS Code） |
| `profiles.go` | 配置档案（profile）切换与回滚 |
| `usage.go` | 请求用量统计 |
| `ui.html` | 管理面板（embedded） |
| `start-modelhub.bat` | Windows 一键启动（最小化后台运行） |
| `启动ModelHub.vbs` | Windows 无窗口启动 + 自动打开面板 |
| `hub.example.json` | 配置模板（不含真实凭据） |

## 启动

双击 `start-modelhub.bat`，或直接运行 `modelhub.exe`。

- 面板：http://127.0.0.1:9400/
- OpenAI 基址：http://127.0.0.1:9400/v1
- Anthropic 基址：http://127.0.0.1:9400

首次运行生成 `hub.json`，里面的 `apiKeys` 是对外调用 `/v1` 用的 API Key。

**面板无需登录**：管理面板与本机管理接口已取消密钥校验（不再需要 adminKey），打开 http://127.0.0.1:9400/ 直接可用。
`hub.json` 里的 `adminKey` 字段仅为兼容旧配置保留，不再参与鉴权。
对外开放的 `/v1`、`/v1/responses`、`/v1/messages` 仍要求 API Key（`Authorization: Bearer <API Key>` 或 `x-api-key`）。

## 面板

参考 GitHub 上的 Tabler（https://github.com/tabler/tabler）等后台仪表盘 UI Kit 的设计语言重做：

- 深 / 浅色双主题（右上角切换，localStorage 记忆）
- 顶部四个指标卡：上游数、可用模型数、请求总数、成功率
- 上游卡片：状态点、类型徽标、凭据来源、模型 chips 点击复制、启用开关、刷新 / 测试 / 移除
- 用量表：粘性表头、数字右对齐、失败与成功分色
- 接入片段：Codex CLI / Claude Code / opencode / OpenAI 兼容四个标签页，一键复制

## 快速接入

面板顶部「快速接入」按钮用于把外部模型平台一次性接进来，不用手填表单：

1. 选来源：预设网格内置 OpenCode Zen、阿里云百炼、DeepSeek、Moonshot / Kimi、智谱 GLM、OpenRouter、硅基流动、火山方舟、MiniMax、Groq、Gemini OpenAI 兼容层、本地 Ollama，以及「自定义」
2. 填 API Key，可改上游 ID 与代理
3. 点「接入并拉取模型」：一次完成 建上游 → 拉模型清单 → 连通测试

行为约定：

- Base URL 由预设带出；选「自定义」会转到原来的自定义上游弹窗
- 同 ID 上游已存在时不覆盖原密钥，只重新拉取模型清单
- 连通测试失败不影响上游保存，可在上游卡片上重试
- **拒绝把 Base URL 指向本网关自身**（如 `http://127.0.0.1:9400/v1`）：会造成请求回环并拖死管理接口，后端直接返回 400
- OpenCode Zen 的免费模型只在官方客户端可用，第三方网关调用可能被拒（403 / 429），预设说明里已标注

## 快速接入 agent 客户端

面板顶部「接入 agent」按钮把上面那一步从"复制片段手工粘贴"变成"点一下直接写好配置文件"：

| 客户端 | 写入位置 | 写入内容 |
| --- | --- | --- |
| Claude Code | `~/.claude/settings.json` | `env` 里的 `ANTHROPIC_BASE_URL` / `ANTHROPIC_AUTH_TOKEN` / `ANTHROPIC_MODEL` |
| Codex CLI | `~/.codex/config.toml` | `[model_providers.modelhub]` 段（`wire_api = "chat"`） |
| opencode | `~/.config/opencode/opencode.json` 或 `opencode.jsonc` | `provider.modelhub` 段，含前 60 个模型 |
| 通用 OpenAI 兼容 CLI | `~/.modelhub-env.ps1` | `OPENAI_BASE_URL` / `OPENAI_API_KEY` / `OPENAI_MODEL` 环境变量脚本 |

安全约定：

- **先备份再写**：写入前把原文存成 `<文件>.modelhub-bak`；重复接入不会覆盖首次备份
- **只做增量**：Claude 只动 `env` 三个键，Codex 只替换 `model_providers.modelhub` 段并改顶层 `model_provider` / `model`，opencode 只替换 `provider.modelhub`，其它配置（含你已有的 `model_providers.custom`、`mcp`、`desktop`、`plugins` 等）原样保留
- **Codex 一键即用**：Codex 只认 Responses 协议，网关为此提供 `POST /v1/responses`（把 Responses 请求翻译成内部 chat/completions 再按 Responses 事件流回放），所以接入后不需要手工改 `model_provider` 或 `wire_api`，重启 Codex 即生效
- **可还原**：点「还原配置」用备份恢复原文；如果接入前文件不存在，则直接删除本次新建的文件
- **路径固定**：全部由用户主目录推导，接口不接收路径入参，避免被写到别处
- opencode 是 JSON 文件，重新序列化会丢失原注释（已留备份）

对应接口：`GET /api/agents`、`POST /api/agents/{key}/apply`、`POST /api/agents/{key}/rollback`（`key` 取 `claude` / `codex` / `opencode` / `env`）。

## 配置档案切换（模仿 cc-switch）

cc-switch 的做法是：把每个客户端的「供应商配置」抽象成一份可命名的档案，切换时只把档案里的少数几个字段写进客户端原生配置文件，配置本体仍由客户端自己加载，不经过中间代理。ModelHub 照这个思路补上了档案层：

- 每个客户端（`claude` / `codex` / `opencode` / `env`）可存多份档案：`id`、`name`、`baseUrl`、`apiKey`、`model`、`provider`
- 内置两份：`original`（接入前的原始配置）与 `modelhub`（指向本网关）
- 档案存在 `profiles.json`（与 `hub.json` 同目录），记录每个客户端当前生效的 `active` 档案
- 面板「接入 agent」弹窗里每张客户端卡片下方是档案 chips，点一下就切换，`+` 把当前 live 配置回填成新档案

切换语义（与 cc-switch 一致，只做字段级增量）：

| 客户端 | 切到某档案 | 切回 `original` |
| --- | --- | --- |
| Claude Code | 写 `env` 的三个 `ANTHROPIC_*` 键 | 删掉这三个键，其余字段不动 |
| Codex 桌面版 / CLI | 替换 `[model_providers.modelhub]` 段 + 顶层 `model_provider` / `model` | 只删 `modelhub` 段，顶层两个键恢复成档案记录的原值（原值空则删键），**不碰 `model_providers.custom`** |
| opencode | 替换 `provider.modelhub` | 只删 `provider.modelhub` |
| env 脚本 | 写 `~/.modelhub-env.ps1` | 直接删除该脚本及其备份（原始状态即"没有这份配置"） |

安全约定：

- 写入名固定为本网关的 `modelhub` 命名空间，用户自己的 provider 段永远不被覆盖
- 每次写 live 之前照旧 `backupOnce()`；切回 `original` 走字段级撤回，不用备份整体覆盖（备份可能是很早的快照，整体覆盖会吞掉你后来手改的配置）
- 档案里的 `apiKey` 以明文存放在 `profiles.json`，与 `hub.json` 同级，仅本机使用

接口：

```
GET    /api/agents/{key}/profiles        档案列表 + 当前 active
POST   /api/agents/{key}/profiles        新建/更新档案  {id?, name, baseUrl, apiKey, model, provider}
DELETE /api/agents/{key}/profiles/{id}   删除档案（original / modelhub 不可删）
POST   /api/agents/{key}/switch          切换档案  {id}
POST   /api/agents/{key}/capture         把当前 live 配置回填成新档案  {name}
```

`active` 的判定优先看 `profiles.json` 记录；记录缺失时按 live 配置里的 base_url 反查，命中多个优先 `modelhub`。

## 接入其它软件

面板「接入其它 agent」区域会按当前配置生成片段：

- **Codex CLI**：写入 `~/.codex/config.toml` 的 `model_providers.modelhub`
- **Claude Code**：`ANTHROPIC_BASE_URL` 指向本机 9400。`/v1/messages` 支持 `stream: true`（按 Anthropic SSE 事件序列回放整段回答，不是逐 token 增量），并补了 `/v1/messages/count_tokens` 估算接口，避免它启动就报错
- **opencode**：把 `provider.modelhub` 段合并进 `~/.config/opencode/opencode.json`（`npm: "@ai-sdk/openai-compatible"`），重启后 `/models` 里可选 `modelhub/*`
- **任意 OpenAI 兼容程序**：`OPENAI_BASE_URL` + `OPENAI_API_KEY`

### opencode 接入说明

opencode 自身的模型来自 `~/.local/share/opencode/auth.json` 里已 `/connect` 的 provider。
ModelHub 每次「重新发现」会按 provider 逐个登记成独立上游（ID 形如 `opencode-alibaba-cn`、`opencode-zai`），
只认内置映射表里确定 OpenAI 兼容的 provider；遇到未映射的会写进 skipped 提示，可在面板手动加。
凭据为 OAuth（非 API Key）的 provider 暂不接入。

反过来，opencode 也能当 ModelHub 的客户端：用面板里 opencode 标签页生成的配置，`model` 写 `modelhub/opencode-alibaba-cn/deepseek-v4.1-flash-1214` 这种完整名即可。

模型名可以直接写裸名（如 `DeepSeek-V4.1-Flash-1017`），也可以写 `上游ID/模型名` 精确指定。

## 凭据与合规

- 只读取本机登录态文件，不写回、不上传。
- DevEco 的 access token 由其自身 CLI 刷新链路续期，ModelHub 只复用。
- 订阅类凭据跨客户端使用存在 ToS 风险，仅限本人本机自用，不要对外提供 API。

## 构建

```
set GOTOOLCHAIN=local
go build -o modelhub.exe .
```

`ui.html` 通过 `//go:embed ui.html` 打进二进制，改完面板必须重新编译，否则页面还是旧的。

## GUI 客户端接入（参考 cc-switch）

cc-switch 的"加入"并不是拉个本地代理，而是**改写各客户端自己的配置文件**。ModelHub 按同样思路补了两个 GUI 目标：

| Key | 目标 | 写入位置 | 写法 |
| --- | --- | --- | --- |
| `claude_desktop` | Claude Desktop | `%LOCALAPPDATA%\Claude-3p\configLibrary\00000000-0000-4000-8000-6d6f64656c6875.json` + `_meta.json` | `inferenceProvider=gateway`、`inferenceGatewayBaseUrl`、`inferenceGatewayApiKey`、`inferenceGatewayAuthScheme=bearer`、`inferenceModels`；同时在 `_meta.json` 登记名为 `ModelHub` 的档案并把 `appliedId` 指过去 |
| `vscode` | VS Code Copilot Chat (BYOK) | `%APPDATA%\Code\User\chatLanguageModels.json` | 新增一组 `vendor=customendpoint` 的 provider，组名与 owner 标记为 `ModelHub`，模型 url 指向 `http://<网关>/v1/chat/completions`，`Authorization: Bearer <网关 Key>` |

约定：

- 只动自己命名空间：Claude Desktop 用独立 profile id（`...6d6f64656c6875`），VS Code 只替换 `ModelHub` 那一组，其它 BYOK provider 原样保留。
- 回滚走字段级撤回：Claude Desktop 删掉自己的 profile 并把 `appliedId` 还原；VS Code 过滤掉 `ModelHub` 组，文件原本不存在时直接删除。
- 改了 Claude Desktop 的档案后需要重启 Claude Desktop 才生效；VS Code 侧重开 Chat 面板即可。
- 两者都支持配置档案（`original` / `modelhub` + 自定义），切换逻辑与 CLI 客户端一致。

## 仓库约定

- 只提交源码与文档，二进制、备份、运行态配置一律不入库（见 `.gitignore`）。
- 配置模板 `hub.example.json` 里的 Key 全部是占位符，替换后才可用。
- 提交前自检：`git status --short` 不应出现 `hub.json`、`profiles.json`、`*.exe`、`*.bak-*`。

## License

MIT，见 [LICENSE](LICENSE)。
