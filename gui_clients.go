package main

// 参考 cc-switch 的 GUI 客户端接入实现：
//   - Claude Desktop：写第三方推理供应商 profile（configLibrary/<uuid>.json）并同步 _meta.json
//   - VS Code Copilot Chat：写 chatLanguageModels.json 里的 customendpoint provider
// 两者都不是"改环境变量"，而是改动客户端自己的模型供应商配置。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	// Claude Desktop 的 profile 文件名，用独立 UUID 避免和 cc-switch 的 profile 互相覆盖。
	// 注意：早期用过的 00000000-0000-4000-8000-6d6f64656c6875 会被客户端在启动时忽略
	// （写进去也一律回落到 1P 模式，日志里看不到 3P mode active），已实测弃用。
	claudeDesktopProfileID   = "00000000-0000-4000-8000-000000940000"
	claudeDesktopLegacyID    = "00000000-0000-4000-8000-6d6f64656c6875"
	claudeDesktopProfileName = "ModelHub"
	vscodeProviderName       = "ModelHub"
	vscodeOwnFlag            = "modelhub"
)

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func localAppDataDir() string {
	if v := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); v != "" {
		return v
	}
	return filepath.Join(userHome(), "AppData", "Local")
}

// claudeDesktopConfigDir 定位 Claude 桌面版的第三方供应商配置目录。
func claudeDesktopConfigDir() (string, error) {
	base := localAppDataDir()
	threep := filepath.Join(base, "Claude-3p", "configLibrary")
	if dirExists(threep) {
		return threep, nil
	}
	if dirExists(filepath.Join(base, "Claude", "configLibrary")) {
		return filepath.Join(base, "Claude", "configLibrary"), nil
	}
	// 目录还不存在时仍然给出标准位置，apply 时会自动创建
	if dirExists(filepath.Join(base, "Claude-3p")) {
		return threep, nil
	}
	return "", fmt.Errorf("未找到 Claude 桌面版第三方供应商目录：%s", threep)
}

func claudeDesktopProfilePath() string {
	dir, err := claudeDesktopConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, claudeDesktopProfileID+".json")
}

func claudeDesktopMetaPath() string {
	dir, err := claudeDesktopConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "_meta.json")
}

// vscodeChatModelsPath 返回 VS Code Copilot Chat 的本地模型配置文件。
func vscodeChatModelsPath() string {
	if v := strings.TrimSpace(os.Getenv("APPDATA")); v != "" {
		return filepath.Join(v, "Code", "User", "chatLanguageModels.json")
	}
	return filepath.Join(userHome(), "AppData", "Roaming", "Code", "User", "chatLanguageModels.json")
}

// ---------- Claude Desktop ----------

// claudeDesktopSlotNames 是 Claude Desktop 客户端认识的 4 个模型槽位名。
// 客户端只会用这些名字发起请求，实际落到哪个上游模型由网关 alias 决定。
var claudeDesktopSlotNames = []string{
	"claude-sonnet-5",
	"claude-opus-5",
	"claude-fable-5",
	"claude-haiku-5-5",
}

// claudeDesktopSlot 是一个槽位与上游模型的绑定。
type claudeDesktopSlot struct {
	Name     string // 客户端侧模型名
	Upstream string // targetID/modelID
	Label    string // 界面显示的真实上游模型名
	Context  int
}

// claudeDesktopBoundModel 从网关别名里读出四个槽位当前真正落到的上游模型，
// 供面板回显：四槽位指向同一个模型时直接显示该模型，不一致时说明各自不同，
// 从未接入过（别名缺失）时返回空串，让面板显示“未接入”。
func claudeDesktopBoundModel() string {
	c := currentConfig()
	if c == nil {
		return ""
	}
	first := ""
	for _, name := range claudeDesktopSlotNames {
		v := strings.TrimSpace(c.Aliases[name])
		if v == "" {
			return ""
		}
		if first == "" {
			first = v
			continue
		}
		if v != first {
			return "四槽位绑定不一致"
		}
	}
	return first
}

// claudeDesktopBaseProfile 用当前生效的档案当模板，保证 cowork 白名单、
// 部署模式开关这类非推理字段和客户端自带的可用档案保持一致。
// 历史版本从零拼档案，缺这几个键时 Claude Desktop 会启动即退出。
func claudeDesktopBaseProfile() map[string]json.RawMessage {
	base := map[string]json.RawMessage{}
	applied := ""
	doc := map[string]any{}
	if raw := readOrEmpty(claudeDesktopMetaPath()); strings.TrimSpace(raw) != "" {
		if json.Unmarshal([]byte(raw), &doc) == nil {
			applied, _ = doc["appliedId"].(string)
		}
	}
	dir, err := claudeDesktopConfigDir()
	if err == nil {
		cand := []string{}
		if applied != "" && applied != claudeDesktopProfileID {
			cand = append(cand, filepath.Join(dir, applied+".json"))
		}
		if rest, e := filepath.Glob(filepath.Join(dir, "*.json")); e == nil {
			cand = append(cand, rest...)
		}
		for _, p := range cand {
			if filepath.Base(p) == claudeDesktopProfileID+".json" {
				continue
			}
			raw := readOrEmpty(p)
			if strings.TrimSpace(raw) == "" {
				continue
			}
			loaded := map[string]json.RawMessage{}
			if json.Unmarshal([]byte(raw), &loaded) != nil {
				continue
			}
			for k, v := range loaded {
				base[k] = v
			}
			break
		}
	}
	if _, ok := base["coworkEgressAllowedHosts"]; !ok {
		base["coworkEgressAllowedHosts"] = json.RawMessage(`["*"]`)
	}
	if _, ok := base["disableDeploymentModeChooser"]; !ok {
		base["disableDeploymentModeChooser"] = json.RawMessage(`true`)
	}
	return base
}

// pickClaudeDesktopSlots 从网关现有模型里挑 4 个填满槽位：
// 优先 Anthropic 兼容上游，其次华为 MaaS，最后其它；同一上游模型不重复占位。
// pinned 非空时（面板里显式选了模型），四个槽位全部指向该模型。
func pickClaudeDesktopSlots(pinned string) []claudeDesktopSlot {
	flat := flattenModels()
	if len(flat) == 0 {
		return nil
	}
	if p := strings.TrimSpace(pinned); p != "" {
		up := p
		if !strings.Contains(p, "/") {
			// 裸模型名按上游 ID 补全成 target/model，别名反查才稳
			for _, m := range flat {
				if m.Model.ID == p {
					up = m.TargetID + "/" + m.Model.ID
					break
				}
			}
		}
		labels := p
		if i := strings.LastIndex(up, "/"); i >= 0 && i+1 < len(up) {
			labels = up[i+1:]
		}
		out := make([]claudeDesktopSlot, 0, len(claudeDesktopSlotNames))
		for _, n := range claudeDesktopSlotNames {
			out = append(out, claudeDesktopSlot{Name: n, Upstream: up, Label: labels})
		}
		return out
	}
	kinds := map[string]string{}
	for _, t := range currentConfig().Targets {
		kinds[t.ID] = t.Kind
	}
	rank := func(kind string) int {
		switch kind {
		case "anthropic":
			return 0
		case "deveco":
			return 1
		}
		return 2
	}
	order := make([]int, len(flat))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		ra, rb := rank(kinds[flat[order[a]].TargetID]), rank(kinds[flat[order[b]].TargetID])
		if ra != rb {
			return ra < rb
		}
		return order[a] < order[b]
	})
	picked := []claudeDesktopSlot{}
	seen := map[string]bool{}
	for _, i := range order {
		m := flat[i]
		up := m.TargetID + "/" + m.Model.ID
		// 同一个模型经常在多个渠道下重复出现，按模型名去重，四个槽位才能显示四个不同模型
		if seen[m.Model.ID] {
			continue
		}
		seen[m.Model.ID] = true
		picked = append(picked, claudeDesktopSlot{
			Name:     claudeDesktopSlotNames[len(picked)],
			Upstream: up,
			Label:    m.Model.ID,
			Context:  m.Model.ContextWindow,
		})
		if len(picked) == len(claudeDesktopSlotNames) {
			break
		}
	}
	// 上游不足 4 个时，剩余槽位沿用第一个，保证四个槽位都有可用模型
	for len(picked) < len(claudeDesktopSlotNames) && len(picked) > 0 {
		s := picked[0]
		s.Name = claudeDesktopSlotNames[len(picked)]
		picked = append(picked, s)
	}
	return picked
}

// setClaudeDesktopAliases 登记（clear=true 时摘除）槽位名到上游模型的别名。
func setClaudeDesktopAliases(slots []claudeDesktopSlot, clear bool) {
	cfgMu.Lock()
	if cfg == nil {
		cfgMu.Unlock()
		return
	}
	if cfg.Aliases == nil {
		cfg.Aliases = map[string]string{}
	}
	for _, s := range slots {
		if clear {
			delete(cfg.Aliases, s.Name)
			continue
		}
		cfg.Aliases[s.Name] = s.Upstream
	}
	cfgMu.Unlock()
	_ = saveConfig()
}

// clearClaudeDesktopAliases 回滚时摘除自己登记的槽位别名。
func clearClaudeDesktopAliases() {
	slots := make([]claudeDesktopSlot, 0, len(claudeDesktopSlotNames))
	for _, n := range claudeDesktopSlotNames {
		slots = append(slots, claudeDesktopSlot{Name: n})
	}
	setClaudeDesktopAliases(slots, true)
}

// applyClaudeDesktop 把网关写成 Claude Desktop 的 gateway 供应商。
// 推理相关字段全部覆盖，其余键（cowork 白名单、部署模式开关、窗口状态）沿用模板。
func applyClaudeDesktop(path, addr, key, pinned string) (string, error) {
	top := claudeDesktopBaseProfile()
	if raw := readOrEmpty(path); strings.TrimSpace(raw) != "" {
		cur := map[string]json.RawMessage{}
		if err := json.Unmarshal([]byte(raw), &cur); err != nil {
			return "", fmt.Errorf("解析 %s 失败：%v", path, err)
		}
		for k, v := range cur {
			if _, ok := top[k]; !ok {
				top[k] = v
			}
		}
	}
	// 档案身份由文件名与 _meta.json 决定，内容里再带身份字段会被客户端误读
	for _, k := range []string{"id", "uuid", "name", "profileId", "profileName"} {
		delete(top, k)
	}
	slots := pickClaudeDesktopSlots(pinned)
	if len(slots) == 0 {
		return "", fmt.Errorf("网关里没有可用模型，先在控制台启用一个上游")
	}
	models := make([]map[string]any, 0, len(slots))
	for _, s := range slots {
		item := map[string]any{"name": s.Name, "labelOverride": s.Label}
		if s.Context >= 1000000 {
			item["supports1m"] = true
			item["prefer1m"] = true
		}
		models = append(models, item)
	}
	set := func(k string, v any) {
		b, _ := json.Marshal(v)
		top[k] = b
	}
	set("inferenceProvider", "gateway")
	// Claude Desktop 自己会拼 /v1/messages，所以这里不带 /v1
	set("inferenceGatewayBaseUrl", "http://"+addr)
	set("inferenceGatewayApiKey", key)
	set("inferenceGatewayAuthScheme", "bearer")
	set("modelDiscoveryEnabled", true)
	set("coworkEgressAllowedHosts", []string{"*"})
	set("disableDeploymentModeChooser", true)
	set("inferenceModels", models)
	out, err := json.MarshalIndent(top, "", "  ")
	if err != nil {
		return "", err
	}
	// 槽位名写进 alias，Anthropic 入口收到 claude-sonnet-5 这类名字时反查真实上游
	setClaudeDesktopAliases(slots, false)
	return string(out) + "\n", nil
}

// claudeDesktopMetaJSON 在 _meta.json 的 entries 里登记（或摘除）ModelHub profile。
func syncClaudeDesktopMeta(enable bool) error {
	metaPath := claudeDesktopMetaPath()
	if metaPath == "" {
		return nil
	}
	if fileExists(metaPath) {
		if _, err := backupOnce(metaPath); err != nil {
			return fmt.Errorf("备份 %s 失败：%v", metaPath, err)
		}
	}
	doc := map[string]any{}
	if raw := readOrEmpty(metaPath); strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			return fmt.Errorf("解析 %s 失败：%v", metaPath, err)
		}
	}
	entries := []map[string]any{}
	if cur, ok := doc["entries"].([]any); ok {
		for _, e := range cur {
			if m, ok := e.(map[string]any); ok {
				if id, _ := m["id"].(string); id == claudeDesktopProfileID || id == claudeDesktopLegacyID {
					continue
				}
				entries = append(entries, m)
			}
		}
	}
	if enable {
		entries = append(entries, map[string]any{"id": claudeDesktopProfileID, "name": claudeDesktopProfileName})
		doc["appliedId"] = claudeDesktopProfileID
	} else {
		applied, _ := doc["appliedId"].(string)
		if applied == claudeDesktopProfileID {
			if len(entries) > 0 {
				if id, _ := entries[0]["id"].(string); id != "" {
					doc["appliedId"] = id
				} else {
					delete(doc, "appliedId")
				}
			} else {
				delete(doc, "appliedId")
			}
		}
	}
	doc["entries"] = entries
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(metaPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(metaPath, append(out, '\n'), 0o600); err != nil {
		return err
	}
	// 旧 id 的档案已经被客户端拒收，顺手清掉，避免控制台里出现两个 ModelHub
	if dir, e := claudeDesktopConfigDir(); e == nil {
		legacy := filepath.Join(dir, claudeDesktopLegacyID+".json")
		if fileExists(legacy) {
			_ = os.Remove(legacy)
		}
	}
	return nil
}

// ---------- VS Code ----------

// ownedByModelHub 判断 chatLanguageModels.json 里某一组是否本程序写入的。
func ownedByModelHub(group map[string]any) bool {
	if v, _ := group["vendor"].(string); v != "customendpoint" {
		return false
	}
	if flag, ok := group[vscodeOwnFlag].(bool); ok && flag {
		return true
	}
	name, _ := group["name"].(string)
	return name == vscodeProviderName
}

// applyVSCode 把网关写进 chatLanguageModels.json，只替换自己那一组。
func applyVSCode(path, addr, key string) (string, error) {
	groups := []map[string]any{}
	if raw := readOrEmpty(path); strings.TrimSpace(raw) != "" {
		var loaded []map[string]any
		if err := json.Unmarshal([]byte(raw), &loaded); err != nil {
			return "", fmt.Errorf("解析 %s 失败（应为 JSON 数组）：%v", path, err)
		}
		groups = loaded
	}
	kept := make([]map[string]any, 0, len(groups)+1)
	for _, g := range groups {
		if ownedByModelHub(g) {
			continue
		}
		kept = append(kept, g)
	}
	models := make([]map[string]any, 0, 8)
	for _, m := range flattenModels() {
		in, out := m.Model.ContextWindow, m.Model.MaxOutput
		if in <= 0 {
			in = 128000
		}
		if out <= 0 {
			out = 8192
		}
		if out >= in {
			out = 8192
		}
		models = append(models, map[string]any{
			"id":              m.Public,
			"name":            m.Public,
			"url":             "http://" + addr + "/v1/chat/completions",
			"apiType":         "chat-completions",
			"toolCalling":     true,
			"vision":          false,
			"streaming":       true,
			"requestHeaders":  map[string]string{"Authorization": "Bearer " + key},
			"maxInputTokens":  in,
			"maxOutputTokens": out,
		})
	}
	if len(models) == 0 {
		return "", fmt.Errorf("网关里没有可用模型，先在控制台启用一个上游")
	}
	kept = append(kept, map[string]any{
		"name":     vscodeProviderName,
		"vendor":   "customendpoint",
		vscodeOwnFlag: true,
		"models":   models,
	})
	out, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

// vscodeOriginalContent 生成"切回原始配置"后的内容：
// 只剩别人的 provider 时保留文件，一个都不剩就返回空串（由调用方删除文件）。
func vscodeOriginalContent(path string) (string, error) {
	raw := readOrEmpty(path)
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	var groups []map[string]any
	if err := json.Unmarshal([]byte(raw), &groups); err != nil {
		return "", fmt.Errorf("解析 %s 失败（应为 JSON 数组）：%v", path, err)
	}
	kept := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		if ownedByModelHub(g) {
			continue
		}
		kept = append(kept, g)
	}
	if len(kept) == 0 {
		return "", nil
	}
	out, err := json.MarshalIndent(kept, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

// ---------- 档案读写（供 profiles.go 调用）----------

func captureClaudeDesktopProfile(path string) (*AgentProfile, error) {
	p := &AgentProfile{}
	raw := readOrEmpty(path)
	if strings.TrimSpace(raw) == "" {
		return p, nil
	}
	doc := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("解析 %s 失败：%v", path, err)
	}
	provider, _ := doc["inferenceProvider"].(string)
	if provider == "gateway" {
		p.Provider = provider
		p.BaseURL, _ = doc["inferenceGatewayBaseUrl"].(string)
		p.APIKey, _ = doc["inferenceGatewayApiKey"].(string)
	}
	if list, ok := doc["inferenceModels"].([]any); ok && len(list) > 0 {
		if m, ok := list[0].(map[string]any); ok {
			p.Model, _ = m["name"].(string)
		}
	}
	return p, nil
}

func captureVSCodeProfile(path string) (*AgentProfile, error) {
	p := &AgentProfile{}
	raw := readOrEmpty(path)
	if strings.TrimSpace(raw) == "" {
		return p, nil
	}
	var groups []map[string]any
	if err := json.Unmarshal([]byte(raw), &groups); err != nil {
		return nil, fmt.Errorf("解析 %s 失败（应为 JSON 数组）：%v", path, err)
	}
	for _, g := range groups {
		if !ownedByModelHub(g) {
			continue
		}
		p.Provider = "customendpoint"
		if models, ok := g["models"].([]any); ok && len(models) > 0 {
			if m, ok := models[0].(map[string]any); ok {
				p.Model, _ = m["id"].(string)
				p.BaseURL, _ = m["url"].(string)
				// 档案里统一存到 /v1 为止，具体端点由 applyVSCode 自己拼
				p.BaseURL = strings.TrimSuffix(strings.TrimSuffix(p.BaseURL, "/chat/completions"), "/")
				if hdr, ok := m["requestHeaders"].(map[string]any); ok {
					if v, ok := hdr["Authorization"].(string); ok {
						p.APIKey = strings.TrimSpace(strings.TrimPrefix(v, "Bearer "))
					}
				}
			}
		}
		break
	}
	return p, nil
}

func profileClaudeDesktopContent(p *AgentProfile) (string, error) {
	path := claudeDesktopProfilePath()
	if path == "" {
		return "", fmt.Errorf("未找到 Claude 桌面版配置目录")
	}
	if p == nil || (p.ID == "original" && strings.TrimSpace(p.BaseURL) == "") {
		return "", nil
	}
	addr := gatewayAddr()
	if strings.TrimSpace(p.BaseURL) != "" {
		addr = strings.TrimPrefix(strings.TrimPrefix(p.BaseURL, "http://"), "https://")
	}
	key := p.APIKey
	if strings.TrimSpace(key) == "" {
		key = gatewayKey()
	}
	return applyClaudeDesktop(path, addr, key, p.Model)
}

func profileVSCodeContent(p *AgentProfile) (string, error) {
	path := vscodeChatModelsPath()
	if p == nil || p.ID == "original" {
		return vscodeOriginalContent(path)
	}
	addr := gatewayAddr()
	base := strings.TrimSpace(p.BaseURL)
	if base != "" {
		base = strings.TrimSuffix(base, "/v1/chat/completions")
		base = strings.TrimSuffix(base, "/v1")
		base = strings.TrimPrefix(strings.TrimPrefix(base, "http://"), "https://")
		if base != "" {
			addr = base
		}
	}
	key := p.APIKey
	if strings.TrimSpace(key) == "" {
		key = gatewayKey()
	}
	return applyVSCode(path, addr, key)
}

// captureGUIClientProfile 从 GUI 客户端的自有配置里回填档案字段。
func captureGUIClientProfile(agent, path string) (*AgentProfile, error) {
	switch agent {
	case "claude_desktop":
		return captureClaudeDesktopProfile(path)
	case "vscode":
		return captureVSCodeProfile(path)
	}
	return nil, fmt.Errorf("未知客户端 %s", agent)
}

// applyAgentAux 写入辅助配置文件（目前只有 Claude Desktop 的 _meta.json）。
func applyAgentAux(a agentTarget, enable bool) error {
	if a.Key != "claude_desktop" {
		return nil
	}
	return syncClaudeDesktopMeta(enable)
}

// rollbackAgentAux 回滚辅助配置文件：有备份用备份，没备份就摘掉自己的条目。
func rollbackAgentAux(a agentTarget) error {
	if a.Key == "codex" {
		// 一键还原时把自己登记的 Codex 内置名兜底别名一并摘除，避免残留。
		setCodexFallbackAliases("", true)
		return nil
	}
	if a.Key != "claude_desktop" {
		return nil
	}
	metaPath := claudeDesktopMetaPath()
	bak := metaPath + agentBackupSuffix
	if fileExists(bak) {
		raw, err := os.ReadFile(bak)
		if err != nil {
			return err
		}
		if err := os.WriteFile(metaPath, raw, 0o600); err != nil {
			return err
		}
		clearClaudeDesktopAliases()
		return os.Remove(bak)
	}
	if !fileExists(metaPath) {
		clearClaudeDesktopAliases()
		return nil
	}
	clearClaudeDesktopAliases()
	return syncClaudeDesktopMeta(false)
}
