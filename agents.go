package main

// agents.go —— 一键把本机 agent 客户端接到 ModelHub 网关。
//
// 只做三件受控的事：
//   1. 探测白名单内客户端配置文件是否存在、是否已指向本网关；
//   2. apply 时先备份原文（<file>.modelhub-bak），再增量写入 provider/env 段；
//   3. rollback 用备份还原，没备份（说明文件是本次新建的）才删除。
// 不接受任何路径入参，全部路径由用户主目录推导，避免被改到别处。

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const agentBackupSuffix = ".modelhub-bak"

// gatewayAddr 返回客户端可直接访问的网关地址（把 0.0.0.0 收敛到 127.0.0.1）。
func gatewayAddr() string {
	cfg := currentConfig()
	addr := strings.TrimSpace(cfg.Listen)
	if addr == "" {
		addr = "127.0.0.1:9400"
	}
	if host, port, err := net.SplitHostPort(addr); err == nil {
		if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
			host = "127.0.0.1"
		}
		return host + ":" + port
	}
	return addr
}

func gatewayKey() string {
	cfg := currentConfig()
	if len(cfg.APIKeys) > 0 {
		return cfg.APIKeys[0]
	}
	return ""
}

// gatewayFirstModel 给客户端一个默认可用的模型名（target/model 形式最稳）。
func gatewayFirstModel() string {
	cfg := currentConfig()
	for _, t := range cfg.Targets {
		if !t.Enabled || len(t.Models) == 0 {
			continue
		}
		return t.ID + "/" + t.Models[0].ID
	}
	if f := flattenModels(); len(f) > 0 {
		return f[0].Public
	}
	return ""
}

func userHome() string {
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return ""
	}
	return h
}

// opencodePath 在 .json 与 .jsonc 之间挑一个：优先已存在的那个。
func opencodePath(home string) string {
	dir := filepath.Join(home, ".config", "opencode")
	plain := filepath.Join(dir, "opencode.json")
	jc := filepath.Join(dir, "opencode.jsonc")
	if fileExists(plain) {
		return plain
	}
	if fileExists(jc) {
		return jc
	}
	return plain
}

func fileExists(p string) bool {
	if p == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir()
}

// agentTarget 描述一个可一键接入的客户端。
type agentTarget struct {
	Key     string `json:"key"`
	Name    string `json:"name"`
	Path    string `json:"path"`
	AuxPath string `json:"auxPath,omitempty"` // 需要同步写出的辅助配置文件
	Writes  string `json:"writes"`            // 写入内容说明
	Note    string `json:"note,omitempty"`
	// Manual 表示该客户端无法由本程序安全写入（配置在账号侧/云端下发），
	// 只在面板上给出可复制的接入参数，由用户在客户端界面里添加。
	Manual bool `json:"manual,omitempty"`
}

// workbuddyModelsDir 探测 WorkBuddy 的模型清单目录。
// WorkBuddy 是 Electron 客户端，便携安装时数据放在安装盘的 data\.workbuddy 下；
// 常规安装才会落到 %APPDATA%\WorkBuddy 或 %LOCALAPPDATA%\workbuddy。
func workbuddyModelsPath(home string) string {
	cands := []string{
		`E:\WorkBuddy\data\.workbuddy\models.json`,
		filepath.Join(home, "AppData", "Roaming", "WorkBuddy", "models.json"),
		filepath.Join(home, "AppData", "Local", "workbuddy", "models.json"),
		filepath.Join(home, ".workbuddy", "models.json"),
	}
	for _, p := range cands {
		if fileExists(p) {
			return p
		}
	}
	for _, p := range cands {
		if st, err := os.Stat(filepath.Dir(p)); err == nil && st.IsDir() {
			return p
		}
	}
	return cands[0]
}

// traeStoragePath 只用来判断 Trae 是否装过：它的模型清单在 state.vscdb 里由账号侧下发。
func traeStoragePath(home string) string {
	cands := []string{
		filepath.Join(home, "AppData", "Roaming", "Trae CN", "User", "globalStorage", "state.vscdb"),
		filepath.Join(home, "AppData", "Roaming", "Trae", "User", "globalStorage", "state.vscdb"),
	}
	for _, p := range cands {
		if fileExists(p) {
			return p
		}
	}
	return cands[0]
}

func agentTargets() []agentTarget {
	home := userHome()
	if home == "" {
		return nil
	}
	list := []agentTarget{
		{
			Key:    "claude",
			Name:   "Claude Code",
			Path:   filepath.Join(home, ".claude", "settings.json"),
			Writes: "settings.json 的 env：ANTHROPIC_BASE_URL / ANTHROPIC_AUTH_TOKEN / ANTHROPIC_MODEL",
			Note:   "走本网关的 Anthropic 兼容入口 /v1/messages；其余字段原样保留。",
		},
		{
			Key:    "codex",
			Name:   "Codex 桌面版 / CLI",
			Path:   filepath.Join(home, ".codex", "config.toml"),
			Writes: "顶层 model_provider / model，加上 [model_providers.modelhub] 段：base_url / wire_api=responses / experimental_bearer_token",
			Note:   "走本网关新增的 Responses 入口 /v1/responses；不覆盖你已有的其它 provider 段，切回原始配置会还原顶层 model_provider / model。",
		},
		{
			Key:    "opencode",
			Name:   "opencode",
			Path:   opencodePath(home),
			Writes: "provider.modelhub 段：@ai-sdk/openai-compatible + baseURL + apiKey + models",
			Note:   "写入按 JSON 重新序列化，原文件里的注释会丢失（已留备份可还原）。",
		},
		{
			Key:    "env",
			Name:   "通用 OpenAI 兼容 CLI",
			Path:   filepath.Join(home, ".modelhub-env.ps1"),
			Writes: "PowerShell 环境变量脚本：OPENAI_BASE_URL / OPENAI_API_KEY / OPENAI_MODEL",
			Note:   "任意 OpenAI 兼容客户端 source 该脚本即可用，不改动它们的配置。",
		},
	}
	// Claude Desktop 走自己的第三方供应商档案（configLibrary/<uuid>.json）+ _meta.json 登记。
	// 只覆盖推理字段，其余键复制当前生效档案，避免缺 coworkEgressAllowedHosts /
	// disableDeploymentModeChooser 这类开关时客户端启动即退出。
	if p := claudeDesktopProfilePath(); p != "" {
		list = append(list, agentTarget{
			Key:     "claude_desktop",
			Name:    "Claude Desktop",
			Path:    p,
			AuxPath: claudeDesktopMetaPath(),
			Writes:  "configLibrary/<uuid>.json 的 inferenceProvider / inferenceGatewayBaseUrl / inferenceGatewayApiKey / inferenceModels，并把 _meta.json 的 appliedId 指向它",
			Note:    "四个槽位固定为 claude-sonnet-5 / opus-5 / fable-5 / haiku-5-5，真实上游在网关登记为同名 alias；回滚会还原 _meta.json。",
		})
	}
	list = append(list, agentTarget{
		Key:    "vscode",
		Name:   "VS Code Copilot Chat",
		Path:   vscodeChatModelsPath(),
		Writes: "chatLanguageModels.json：vendor=customendpoint 的 provider + 模型端点 + Authorization",
		Note:   "参考 cc-switch 的做法：只替换名为 ModelHub 的那一组，其它 BYOK provider 原样保留。",
	})
	// WorkBuddy：模型清单就是一个本地 JSON 数组，可以安全增量写入。
	list = append(list, agentTarget{
		Key:    "workbuddy",
		Name:   "WorkBuddy",
		Path:   workbuddyModelsPath(home),
		Writes: "models.json 里替换/追加 name 以 ModelHub 开头的模型项：id / url / apiKey / 上下文长度",
		Note:   "只动 ModelHub 自己那一项，本地 Ollama 等其它模型条目原样保留；写入前留 .modelhub-bak 备份。",
	})
	// Trae CN：自定义模型登记在账号侧，随状态库同步下发，本地直写会被覆盖，只给参数。
	list = append(list, agentTarget{
		Key:    "trae",
		Name:   "Trae CN（自定义模型）",
		Path:   traeStoragePath(home),
		Writes: "Trae「设置 → 模型 → 自定义模型」里添加：接口地址 http://<网关>/v1/chat/completions、API Key、模型 ID",
		Note:   "Trae 的自定义模型属于账号配置并由服务端下发到 state.vscdb，直接改本地库会被同步覆盖，所以这里只提供可复制的参数。",
		Manual: true,
	})
	return list
}

func findAgentTarget(key string) (agentTarget, bool) {
	for _, a := range agentTargets() {
		if a.Key == key {
			return a, true
		}
	}
	return agentTarget{}, false
}

// agentApplied 判断该配置是否已经指向本网关。
func agentApplied(a agentTarget) bool {
	if !fileExists(a.Path) {
		return false
	}
	raw, err := os.ReadFile(a.Path)
	if err != nil {
		return false
	}
	s := string(raw)
	addr := gatewayAddr()
	if !strings.Contains(s, addr) {
		return false
	}
	switch a.Key {
	case "claude":
		return strings.Contains(s, "ANTHROPIC_BASE_URL")
	case "codex":
		return strings.Contains(s, "[model_providers.modelhub]")
	case "opencode":
		return strings.Contains(s, `"modelhub"`)
	case "env":
		return strings.Contains(s, "OPENAI_BASE_URL")
	case "claude_desktop":
		return strings.Contains(s, "inferenceGatewayBaseUrl")
	case "vscode":
		return strings.Contains(s, vscodeOwnFlag)
	case "workbuddy":
		return strings.Contains(s, workbuddyModelName)
	case "trae":
		return false // 账号侧配置，本地无法判定
	}
	return true
}

// nilIfMissing 把"文件不存在"显示成空串，避免前端展示奇怪的错误。
func readOrEmpty(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

// ---------------- 各客户端写入实现 ----------------

// applyClaude 只在 env 里加/改三个键，其它顶层字段用 RawMessage 原样保留。
func applyClaude(path, addr, key, model string) (string, error) {
	top := map[string]json.RawMessage{}
	if raw := readOrEmpty(path); strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &top); err != nil {
			return "", fmt.Errorf("%s 不是合法 JSON，未写入：%v", path, err)
		}
	}
	env := map[string]string{}
	if r, ok := top["env"]; ok && len(r) > 0 {
		_ = json.Unmarshal(r, &env)
	}
	env["ANTHROPIC_BASE_URL"] = "http://" + addr
	env["ANTHROPIC_AUTH_TOKEN"] = key
	if model != "" {
		env["ANTHROPIC_MODEL"] = model
	}
	nb, err := json.Marshal(env)
	if err != nil {
		return "", err
	}
	top["env"] = nb
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

// applyCodex 用文本方式替换/追加 modelhub provider 段，不动其它 TOML 内容。
// Codex 桌面版与 CLI 共用 ~/.codex/config.toml，且只认 Responses 协议，
// 所以这里同时把顶层 model_provider / model 指过来，才算真正"一键可用"。
func applyCodex(path, addr, key, model string) (string, error) {
	raw := readOrEmpty(path)
	if strings.HasPrefix(strings.TrimSpace(raw), "{") {
		return "", fmt.Errorf("%s 看起来不是 TOML，未写入", path)
	}
	head, tail := splitTomlHead(raw)
	block := fmt.Sprintf("[model_providers.modelhub]\nname = \"ModelHub\"\nbase_url = \"http://%s/v1\"\nwire_api = \"responses\"\nexperimental_bearer_token = \"%s\"\n", addr, key)
	re := regexp.MustCompile(`(?ms)^\[model_providers\.modelhub\][^\[]*`)
	if re.MatchString(tail) {
		tail = re.ReplaceAllString(tail, block)
	} else {
		tail = strings.TrimRight(tail, " \t\r\n")
		if tail != "" {
			tail += "\n\n"
		}
		tail += block
	}
	head = setTomlTopValue(head, "model_provider", "modelhub")
	if strings.TrimSpace(model) != "" {
		head = setTomlTopValue(head, "model", model)
	}
	return strings.TrimRight(head+tail, " \t\r\n") + "\n", nil
}

// stripJSONC 去掉 opencode.jsonc 里的 // 与 /* */ 注释，字符串内的内容不受影响。
func stripJSONC(s string) string {
	var b strings.Builder
	inStr, esc, lineCom, blockCom := false, false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if lineCom {
			if c == '\n' {
				lineCom = false
				b.WriteByte(c)
			}
			continue
		}
		if blockCom {
			if c == '*' && i+1 < len(s) && s[i+1] == '/' {
				blockCom = false
				i++
			}
			continue
		}
		if inStr {
			b.WriteByte(c)
			if esc {
				esc = false
			} else if c == '\\' {
				esc = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			b.WriteByte(c)
			continue
		}
		if c == '/' && i+1 < len(s) {
			if s[i+1] == '/' {
				lineCom = true
				i++
				continue
			}
			if s[i+1] == '*' {
				blockCom = true
				i++
				continue
			}
		}
		b.WriteByte(c)
	}
	return b.String()
}

// applyOpencode 合并 provider.modelhub，保留其它 provider / mcp 配置。
func applyOpencode(path, addr, key string) (string, error) {
	raw := readOrEmpty(path)
	clean := stripJSONC(raw)
	m := map[string]any{}
	if strings.TrimSpace(clean) != "" {
		if err := json.Unmarshal([]byte(clean), &m); err != nil {
			return "", fmt.Errorf("%s 解析失败，未写入：%v", path, err)
		}
	}
	if _, ok := m["$schema"]; !ok {
		m["$schema"] = "https://opencode.ai/config.json"
	}
	prov, _ := m["provider"].(map[string]any)
	if prov == nil {
		prov = map[string]any{}
	}
	models := map[string]any{}
	if f := flattenModels(); len(f) > 0 {
		n := len(f)
		if n > 60 {
			n = 60
		}
		for _, x := range f[:n] {
			models[x.Public] = map[string]any{"name": x.Public}
		}
	}
	prov["modelhub"] = map[string]any{
		"npm":  "@ai-sdk/openai-compatible",
		"name": "ModelHub",
		"options": map[string]any{
			"baseURL": "http://" + addr + "/v1",
			"apiKey":  key,
		},
		"models": models,
	}
	m["provider"] = prov
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

// workbuddyModelName 是写进 WorkBuddy models.json 的条目名前缀，用于识别与替换。
const workbuddyModelName = "ModelHub"

// applyWorkBuddy 在模型数组里替换/追加 ModelHub 条目，其它本地模型原样保留。
// WorkBuddy 的 models.json 是 [{id,name,vendor,apiKey,url,maxInputTokens,maxOutputTokens,...}]。
func applyWorkBuddy(path, addr, key, model string) (string, error) {
	items := []map[string]any{}
	if raw := strings.TrimSpace(readOrEmpty(path)); raw != "" {
		if err := json.Unmarshal([]byte(raw), &items); err != nil {
			return "", fmt.Errorf("%s 不是合法的模型数组 JSON，未写入：%v", path, err)
		}
	}
	kept := make([]map[string]any, 0, len(items)+1)
	for _, it := range items {
		name, _ := it["name"].(string)
		if strings.HasPrefix(name, workbuddyModelName) {
			continue // 旧的 ModelHub 项先摘掉，按当前选择重写
		}
		kept = append(kept, it)
	}
	kept = append(kept, map[string]any{
		"id":               model,
		"name":             workbuddyModelName + " · " + model,
		"vendor":           "Custom",
		"apiKey":           key,
		"url":              "http://" + addr + "/v1/chat/completions",
		"maxInputTokens":   128000,
		"maxOutputTokens":  32768,
		"supportsToolCall": true,
		"supportsImages":   false,
	})
	out, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

func applyEnvScript(addr, key, model string) string {
	if strings.TrimSpace(model) == "" {
		model = gatewayFirstModel()
	}
	// 开头带 UTF-8 BOM：Windows PowerShell 5.1 才会按 UTF-8 解析中文注释。
	return "\ufeff" + fmt.Sprintf(`# ModelHub 通用接入环境（PowerShell）
# 用法：在 PowerShell 里执行  . $HOME\.modelhub-env.ps1
# 若提示"禁止运行脚本"，先执行  Set-ExecutionPolicy -Scope Process Bypass
$env:OPENAI_BASE_URL = "http://%s/v1"
$env:OPENAI_API_KEY  = "%s"
$env:OPENAI_MODEL    = "%s"
# 之后启动任意 OpenAI 兼容 CLI，即可用上面的模型名
`, addr, key, model)
}

// buildAgentContent 生成目标文件的完整新内容。model 为空时用网关默认模型。
func buildAgentContent(a agentTarget, addr, key, model string) (string, error) {
	if strings.TrimSpace(model) == "" {
		model = gatewayFirstModel()
	}
	switch a.Key {
	case "claude":
		return applyClaude(a.Path, addr, key, model)
	case "codex":
		return applyCodex(a.Path, addr, key, model)
	case "opencode":
		// opencode 写入的是整个模型清单，模型在客户端里自选，这里不锁死单一模型。
		return applyOpencode(a.Path, addr, key)
	case "env":
		return applyEnvScript(addr, key, model), nil
	case "claude_desktop":
		return applyClaudeDesktop(a.Path, addr, key, model)
	case "vscode":
		return applyVSCode(a.Path, addr, key)
	case "workbuddy":
		return applyWorkBuddy(a.Path, addr, key, model)
	}
	return "", fmt.Errorf("未知客户端：%s", a.Key)
}

func backupOnce(path string) (string, error) {
	bak := path + agentBackupSuffix
	if fileExists(bak) {
		return bak, nil // 保留首次备份，重复接入不会覆盖原始版本
	}
	if !fileExists(path) {
		return "", nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(bak, raw, 0o600); err != nil {
		return "", err
	}
	return bak, nil
}

// ---------------- HTTP ----------------

// modelInGateway 判断某个公共模型名在当前网关是否可用。
func modelInGateway(name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	if name == gatewayFirstModel() {
		return true
	}
	for _, m := range flattenModels() {
		if m.Public == name {
			return true
		}
	}
	return false
}

// agentModelChoices 返回面板下拉可选的模型清单（公共名，含裸模型名与别名）。
func agentModelChoices() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, m := range flattenModels() {
		if m.Public == "" || seen[m.Public] {
			continue
		}
		seen[m.Public] = true
		out = append(out, m.Public)
		if len(out) >= 200 {
			break
		}
	}
	return out
}

// agentOpenPicker 标记该客户端是否在自身 UI 里就能选模型（写入的是整个模型清单）。
func agentOpenPicker(key string) bool {
	return key == "opencode" || key == "vscode"
}

// agentPinnedModel 读出该客户端当前实际绑定的模型，用于面板回显。
func agentPinnedModel(a agentTarget) string {
	if agentOpenPicker(a.Key) {
		return ""
	}
	raw := readOrEmpty(a.Path)
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	switch a.Key {
	case "claude":
		top := map[string]json.RawMessage{}
		if json.Unmarshal([]byte(raw), &top) != nil {
			return ""
		}
		env := map[string]string{}
		if b, ok := top["env"]; ok {
			_ = json.Unmarshal(b, &env)
		}
		return env["ANTHROPIC_MODEL"]
	case "codex":
		head, _ := splitTomlHead(raw)
		if m := regexp.MustCompile(`(?m)^model\s*=\s*"([^"]*)"`).FindStringSubmatch(head); len(m) == 2 {
			return m[1]
		}
		return ""
	case "env":
		if m := regexp.MustCompile(`OPENAI_MODEL\s*=\s*"([^"]*)"`).FindStringSubmatch(raw); len(m) == 2 {
			return m[1]
		}
		return ""
	case "claude_desktop":
		return claudeDesktopBoundModel()
	case "workbuddy":
		var items []map[string]any
		if json.Unmarshal([]byte(raw), &items) != nil {
			return ""
		}
		for _, it := range items {
			if name, _ := it["name"].(string); strings.HasPrefix(name, workbuddyModelName) {
				if id, _ := it["id"].(string); id != "" {
					return id
				}
			}
		}
		return ""
	}
	return ""
}

// apiAgents 列出白名单客户端及其接入状态。
func apiAgents(w http.ResponseWriter, r *http.Request) {
	addr := gatewayAddr()
	out := []map[string]any{}
	for _, a := range agentTargets() {
		item := map[string]any{
			"key":       a.Key,
			"name":      a.Name,
			"path":      a.Path,
			"writes":    a.Writes,
			"note":      a.Note,
			"exists":    fileExists(a.Path),
			"applied":   agentApplied(a),
			"backup":    fileExists(a.Path + agentBackupSuffix),
			"pickModel": !agentOpenPicker(a.Key) && !a.Manual,
			"pinned":    agentPinnedModel(a),
			"manual":    a.Manual,
		}
		out = append(out, item)
	}
	writeJSON(w, 200, map[string]any{
		"baseUrl": "http://" + addr + "/v1",
		"addr":    addr,
		"model":   gatewayFirstModel(),
		"apiKey":  gatewayKey(),
		"models":  agentModelChoices(),
		"agents":  out,
	})
}

// apiAgentApply 备份后写入接入配置。可选 body：{"model":"deveco/GLM-5.3"}，不传则用网关默认模型。
func apiAgentApply(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	a, ok := findAgentTarget(key)
	if !ok {
		writeErr(w, 400, "未知客户端："+key)
		return
	}
	if a.Manual {
		writeErr(w, 400, a.Name+" 的模型配置在账号侧，需要在该客户端界面里手动添加（面板已给出参数）")
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&req)
	}
	model := strings.TrimSpace(req.Model)
	if model != "" && !modelInGateway(model) {
		writeErr(w, 400, "网关里没有模型 "+model+"，先在控制台接入上游并刷新模型清单")
		return
	}
	chosen := model
	if chosen == "" {
		chosen = gatewayFirstModel()
	}
	addr := gatewayAddr()
	content, err := buildAgentContent(a, addr, gatewayKey(), chosen)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	// 先把内置档案补齐（原始配置 + ModelHub），再接写入
	ensureProfiles(a.Key)
	snapshotOriginal(a.Key, a.Path)
	bak, err := backupOnce(a.Path)
	if err != nil {
		writeErr(w, 500, "备份失败，已中止写入："+err.Error())
		return
	}
	if err := os.MkdirAll(filepath.Dir(a.Path), 0o755); err != nil {
		writeErr(w, 500, "创建目录失败："+err.Error())
		return
	}
	if err := os.WriteFile(a.Path, []byte(content), 0o600); err != nil {
		writeErr(w, 500, "写入失败："+err.Error())
		return
	}
	if err := applyAgentAux(a, true); err != nil {
		writeErr(w, 500, "主配置已写入，但同步辅助配置文件失败："+err.Error())
		return
	}
	// 一键配置：把 Codex 内置模型名的兜底别名一起登记，桌面版写回自家模型名也不会 404。
	if a.Key == "codex" {
		setCodexFallbackAliases(chosen, false)
	}
	writeJSON(w, 200, map[string]any{
		"ok":      true,
		"key":     a.Key,
		"path":    a.Path,
		"auxPath": a.AuxPath,
		"backup":  bak,
		"applied": true,
		"model":   chosen,
		"note":    a.Note,
	})
}

// apiAgentRollback 用备份还原；没有备份说明文件是本次新建的，直接删掉。
func apiAgentRollback(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	a, ok := findAgentTarget(key)
	if !ok {
		writeErr(w, 400, "未知客户端："+key)
		return
	}
	if a.Manual {
		writeErr(w, 400, a.Name+" 由客户端自身管理，本程序不写入也不还原")
		return
	}
	bak := a.Path + agentBackupSuffix
	if fileExists(bak) {
		raw, err := os.ReadFile(bak)
		if err != nil {
			writeErr(w, 500, "读取备份失败："+err.Error())
			return
		}
		if err := os.WriteFile(a.Path, raw, 0o600); err != nil {
			writeErr(w, 500, "还原失败："+err.Error())
			return
		}
		_ = rollbackAgentAux(a)
		writeJSON(w, 200, map[string]any{"ok": true, "path": a.Path, "auxPath": a.AuxPath, "restored": true})
		return
	}
	if !fileExists(a.Path) {
		writeJSON(w, 200, map[string]any{"ok": true, "path": a.Path, "restored": false, "note": "文件不存在，无需还原"})
		return
	}
	if !agentApplied(a) && !strings.Contains(readOrEmpty(a.Path), gatewayAddr()) {
		writeErr(w, 400, "没有备份且文件未指向本网关，为安全起见不删除")
		return
	}
	if err := os.Remove(a.Path); err != nil {
		writeErr(w, 500, "删除失败："+err.Error())
		return
	}
	_ = rollbackAgentAux(a)
	writeJSON(w, 200, map[string]any{"ok": true, "path": a.Path, "auxPath": a.AuxPath, "removed": true})
}

// writeAnthropicStream 把已聚合的整段回答按 Anthropic SSE 事件序列输出。
// Claude Code 默认流式请求，这里做到协议兼容（不是逐 token 增量）。
func writeAnthropicStream(w http.ResponseWriter, model, text, stop string, promptTok, completionTok int) {
	fl, _ := w.(http.Flusher)
	h := w.Header()
	h.Set("content-type", "text/event-stream; charset=utf-8")
	h.Set("cache-control", "no-cache")
	h.Set("connection", "keep-alive")
	w.WriteHeader(http.StatusOK)
	send := func(event string, payload map[string]any) {
		raw, _ := json.Marshal(payload)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, raw)
		if fl != nil {
			fl.Flush()
		}
	}
	send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": "msg_" + randHex(8), "type": "message", "role": "assistant",
			"model": model, "content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": promptTok, "output_tokens": 0},
		},
	})
	send("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""},
	})
	if text != "" {
		send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": text},
		})
	}
	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stop, "stop_sequence": nil},
		"usage": map[string]any{"output_tokens": completionTok},
	})
	send("message_stop", map[string]any{"type": "message_stop"})
}

// apiCountTokens 给 Claude Code 的 count_tokens 探针一个粗略估算，否则它启动即报错。
func apiCountTokens(w http.ResponseWriter, r *http.Request) {
	var in struct {
		System   any `json:"system"`
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, "请求解析失败: "+err.Error())
		return
	}
	chars := len(flattenText(in.System))
	for _, m := range in.Messages {
		chars += len(flattenText(m.Content))
	}
	writeJSON(w, 200, map[string]any{"input_tokens": chars/4 + 1})
}
