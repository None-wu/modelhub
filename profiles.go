package main

// profiles.go —— 模仿 cc-switch 的"供应商档案 + 一键切换"机制。
//
// 和原来的 apply/rollback 相比，档案把"一份配置"变成"多份可切换的配置"：
//   1. 每个客户端下可以存多份档案（provider / baseUrl / apiKey / model 组合）；
//   2. 切换 = 只把档案里的关键字段写进客户端 live 配置，其余字段原样不动；
//   3. 回填（capture）= 从 live 配置把当前值抓成一份档案，切走再切回可精确还原；
//   4. 首次访问时自动快照原始状态为"原始配置"档案，等价于 cc-switch 的"官方登录"；
//   5. 所有写入仍先走 backupOnce（<file>.modelhub-bak），可整体还原。
//
// 路径一律由用户主目录推导，接口不接收路径入参。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// AgentProfile 是一份客户端供应商档案。
type AgentProfile struct {
	ID       string            `json:"id"`
	Agent    string            `json:"agent"`
	Name     string            `json:"name"`
	Provider string            `json:"provider,omitempty"` // codex / opencode 的 provider 段名
	BaseURL  string            `json:"baseUrl,omitempty"`
	APIKey   string            `json:"apiKey,omitempty"`
	Model    string            `json:"model,omitempty"`
	Env      map[string]string `json:"env,omitempty"` // claude 的额外 env 键
	Builtin  bool              `json:"builtin,omitempty"`
	Updated  int64             `json:"updatedAt,omitempty"`
}

type profileStore struct {
	Profiles map[string][]*AgentProfile `json:"profiles"` // agentKey -> 档案列表
	Active   map[string]string          `json:"active"`   // agentKey -> 当前档案 ID
}

var (
	profileMu   sync.Mutex
	profileData *profileStore
)

func profilePath() string {
	return filepath.Join(filepath.Dir(configPath()), "profiles.json")
}

func loadProfiles() *profileStore {
	profileMu.Lock()
	defer profileMu.Unlock()
	if profileData != nil {
		return profileData
	}
	s := &profileStore{Profiles: map[string][]*AgentProfile{}, Active: map[string]string{}}
	if raw, err := os.ReadFile(profilePath()); err == nil {
		_ = json.Unmarshal(raw, s)
	}
	if s.Profiles == nil {
		s.Profiles = map[string][]*AgentProfile{}
	}
	if s.Active == nil {
		s.Active = map[string]string{}
	}
	profileData = s
	return s
}

func saveProfiles() error {
	profileMu.Lock()
	s := profileData
	profileMu.Unlock()
	if s == nil {
		return nil
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	p := profilePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

func newProfileID() string {
	return "p-" + randHex(4)
}

// findAgentProfile 按 agent + 档案 ID 查找。
func findAgentProfile(agent, id string) *AgentProfile {
	s := loadProfiles()
	profileMu.Lock()
	defer profileMu.Unlock()
	for _, p := range s.Profiles[agent] {
		if p.ID == id {
			return p
		}
	}
	return nil
}

func upsertAgentProfile(p *AgentProfile) {
	s := loadProfiles()
	profileMu.Lock()
	defer profileMu.Unlock()
	p.Updated = time.Now().Unix()
	list := s.Profiles[p.Agent]
	for i, old := range list {
		if old.ID == p.ID {
			list[i] = p
			s.Profiles[p.Agent] = list
			return
		}
	}
	s.Profiles[p.Agent] = append(list, p)
}

func removeAgentProfile(agent, id string) bool {
	s := loadProfiles()
	profileMu.Lock()
	defer profileMu.Unlock()
	list := s.Profiles[agent]
	out := list[:0]
	found := false
	for _, p := range list {
		if p.ID == id && !p.Builtin {
			found = true
			continue
		}
		out = append(out, p)
	}
	if found {
		s.Profiles[agent] = out
		if s.Active[agent] == id {
			delete(s.Active, agent)
		}
	}
	return found
}

// modelHubProfile 用当前网关地址/密钥/首模型拼一份 ModelHub 档案。
func modelHubProfile(agent string) *AgentProfile {
	base := "http://" + gatewayAddr()
	p := &AgentProfile{
		ID:      "modelhub",
		Agent:   agent,
		Name:    "ModelHub 网关",
		BaseURL: base,
		APIKey:  gatewayKey(),
		Model:   gatewayFirstModel(),
		Builtin: true,
	}
	switch agent {
	case "claude":
		p.BaseURL = base // Claude Code 走 /v1/messages，不需要 /v1
	case "codex", "opencode", "env":
		p.BaseURL = base + "/v1"
	case "claude_desktop":
		p.BaseURL = base // Claude Desktop 自己拼 /v1/messages
	case "vscode":
		p.BaseURL = base + "/v1"
	}
	if agent == "codex" || agent == "opencode" {
		p.Provider = "modelhub"
	}
	return p
}

// ensureProfiles 首次访问时补齐"原始配置"与"ModelHub"两份内置档案。
func ensureProfiles(agent string) []*AgentProfile {
	s := loadProfiles()
	profileMu.Lock()
	list := append([]*AgentProfile{}, s.Profiles[agent]...)
	profileMu.Unlock()
	if len(list) > 0 {
		// 已有档案时仍要保证内置的 ModelHub 档案存在（例如先点了"接入"再打开档案列表）
		hasHub := false
		for _, p := range list {
			if p.ID == "modelhub" {
				hasHub = true
				break
			}
		}
		if !hasHub {
			if _, ok := findAgentTarget(agent); ok {
				upsertAgentProfile(modelHubProfile(agent))
				_ = saveProfiles()
				return loadProfiles().Profiles[agent]
			}
		}
		return list
	}
	if t, ok := findAgentTarget(agent); ok {
		// 已经从备份里拿到真正的原始配置时，优先用它，避免"已接入"状态被当成原始值
		src := t.Path
		if fileExists(t.Path + agentBackupSuffix) {
			src = t.Path + agentBackupSuffix
		}
		if orig, err := captureAgentProfile(agent, src); err == nil {
			orig.ID = "original"
			orig.Name = "原始配置"
			orig.Builtin = true
			upsertAgentProfile(orig)
		}
	}
	upsertAgentProfile(modelHubProfile(agent))
	_ = saveProfiles()
	return loadProfiles().Profiles[agent]
}

// ---------- 回填：把 live 配置里的关键字段抓成档案 ----------

func captureAgentProfile(agent, path string) (*AgentProfile, error) {
	p := &AgentProfile{Agent: agent}
	switch agent {
	case "claude":
		raw := readOrEmpty(path)
		top := map[string]json.RawMessage{}
		if strings.TrimSpace(raw) != "" {
			if err := json.Unmarshal([]byte(raw), &top); err != nil {
				return nil, fmt.Errorf("解析 %s 失败：%v", path, err)
			}
		}
		env := map[string]string{}
		if cur, ok := top["env"]; ok {
			_ = json.Unmarshal(cur, &env)
		}
		p.BaseURL = env["ANTHROPIC_BASE_URL"]
		p.APIKey = env["ANTHROPIC_AUTH_TOKEN"]
		p.Model = env["ANTHROPIC_MODEL"]
	case "codex":
		raw := readOrEmpty(path)
		provider := tomlTopValue(raw, "model_provider")
		p.Provider = provider
		p.Model = tomlTopValue(raw, "model")
		if provider != "" {
			blk := tomlProviderBlock(raw, provider)
			p.BaseURL = tomlBlockValue(blk, "base_url")
			p.APIKey = tomlBlockValue(blk, "experimental_bearer_token")
		}
	case "opencode":
		raw := stripJSONC(readOrEmpty(path))
		m := map[string]any{}
		if strings.TrimSpace(raw) != "" {
			if err := json.Unmarshal([]byte(raw), &m); err != nil {
				return nil, fmt.Errorf("解析 %s 失败：%v", path, err)
			}
		}
		if prov, ok := m["provider"].(map[string]any); ok {
			for name, v := range prov {
				pm, _ := v.(map[string]any)
				opt, _ := pm["options"].(map[string]any)
				bu, _ := opt["baseURL"].(string)
				ak, _ := opt["apiKey"].(string)
				if bu != "" {
					p.Provider = name
					p.BaseURL = bu
					p.APIKey = ak
					if dm, _ := m["model"].(string); dm != "" {
						p.Model = dm
					}
					break
				}
			}
		}
	case "env":
		raw := readOrEmpty(path)
		p.BaseURL = psEnvValue(raw, "OPENAI_BASE_URL")
		p.APIKey = psEnvValue(raw, "OPENAI_API_KEY")
		p.Model = psEnvValue(raw, "OPENAI_MODEL")
	case "claude_desktop", "vscode":
		captured, err := captureGUIClientProfile(agent, path)
		if err != nil {
			return nil, err
		}
		captured.Agent = agent
		return captured, nil
	default:
		return nil, fmt.Errorf("未知客户端 %s", agent)
	}
	return p, nil
}

// setActiveProfile 记录某个客户端当前生效的档案。
func setActiveProfile(agent, id string) {
	s := loadProfiles()
	profileMu.Lock()
	if s.Active == nil {
		s.Active = map[string]string{}
	}
	s.Active[agent] = id
	profileMu.Unlock()
	_ = saveProfiles()
}

// ---------- 切换：把档案写进 live 配置 ----------

func applyAgentProfile(agent string, p *AgentProfile) (string, *AgentProfile, error) {
	t, ok := findAgentTarget(agent)
	if !ok {
		return "", nil, fmt.Errorf("未知客户端 %s", agent)
	}
	var content string
	var err error
	switch agent {
	case "claude":
		content, err = profileClaudeContent(t.Path, p)
	case "codex":
		content, err = profileCodexContent(t.Path, p)
	case "opencode":
		content, err = profileOpencodeContent(t.Path, p)
	case "env":
		content = profileEnvContent(p)
	case "claude_desktop":
		content, err = profileClaudeDesktopContent(p)
	case "vscode":
		content, err = profileVSCodeContent(p)
	default:
		return "", nil, fmt.Errorf("未知客户端 %s", agent)
	}
	if err != nil {
		return "", nil, err
	}
	// 切回"原始配置"时内容可能本来就是空（该客户端原本没有这份配置）。
	// 这种情况直接撤掉接入时写的文件与备份，恢复成"从来没有过"的状态。
	if strings.TrimSpace(strings.TrimPrefix(content, "\ufeff")) == "" {
		if fileExists(t.Path) {
			_ = os.Remove(t.Path)
		}
		if fileExists(t.Path + agentBackupSuffix) {
			_ = os.Remove(t.Path + agentBackupSuffix)
		}
		_ = applyAgentAux(t, false)
		setActiveProfile(agent, p.ID)
		syncCodexFallbackAliases(agent, p)
		return t.Path, p, nil
	}
	backupOnce(t.Path)
	if err := os.MkdirAll(filepath.Dir(t.Path), 0o755); err != nil {
		return "", nil, err
	}
	if err := os.WriteFile(t.Path, []byte(content), 0o644); err != nil {
		return "", nil, err
	}
	_ = applyAgentAux(t, true)
	setActiveProfile(agent, p.ID)
	syncCodexFallbackAliases(agent, p)
	return t.Path, p, nil
}

// codexFallbackAliases 是 Codex 二进制里出现的自家内置模型名。
// 一键配置时统一登记成别名，桌面版把它们写回 config.toml 时仍落到当前接入的模型上；一键还原时整批摘除。
var codexFallbackAliases = []string{
	"gpt-5.1-codex-max", "gpt-5.2", "gpt-5.3-codex", "gpt-5.4", "gpt-5.5",
	"gpt-5.6-sol", "gpt-5.6-terra", "gpt-5.6-luna",
	"gpt-6-sol", "gpt-6-terra", "gpt-6-luna", "gpt-6-astra",
	"gpt-6.1-sol", "gpt-6.1-terra", "gpt-6.2-sol", "gpt-6.2-astra",
	"gpt-6.3-sol", "gpt-6.3-astra",
}

// setCodexFallbackAliases 登记（clear=true 时摘除）Codex 内置名到模型的别名，
// 同时记录/清空兜底目标，让 resolveModel 也能接住清单里没有的新内置名。
func setCodexFallbackAliases(upstream string, clear bool) {
	cfgMu.Lock()
	if cfg == nil {
		cfgMu.Unlock()
		return
	}
	if cfg.Aliases == nil {
		cfg.Aliases = map[string]string{}
	}
	for _, name := range codexFallbackAliases {
		if clear {
			delete(cfg.Aliases, name)
			continue
		}
		if upstream != "" {
			cfg.Aliases[name] = upstream
		}
	}
	if clear {
		cfg.CodexFallback = ""
	} else {
		cfg.CodexFallback = upstream
	}
	cfgMu.Unlock()
	_ = saveConfig()
}

// syncCodexFallbackAliases 让兜底别名跟随 Codex 档案：接 ModelHub 时登记，切回原始配置时摘除。
func syncCodexFallbackAliases(agent string, p *AgentProfile) {
	if agent != "codex" || p == nil {
		return
	}
	if strings.TrimSpace(p.BaseURL) == "" {
		setCodexFallbackAliases("", true)
		return
	}
	setCodexFallbackAliases(strings.TrimSpace(p.Model), false)
}

func setOrDel(m map[string]string, k, v string) {
	if strings.TrimSpace(v) == "" {
		delete(m, k)
		return
	}
	m[k] = v
}

func profileClaudeContent(path string, p *AgentProfile) (string, error) {
	raw := readOrEmpty(path)
	top := map[string]json.RawMessage{}
	if strings.TrimSpace(raw) != "" {
		if err := json.Unmarshal([]byte(raw), &top); err != nil {
			return "", fmt.Errorf("%s 解析失败，未写入：%v", path, err)
		}
	}
	env := map[string]string{}
	if cur, ok := top["env"]; ok {
		_ = json.Unmarshal(cur, &env)
	}
	setOrDel(env, "ANTHROPIC_BASE_URL", p.BaseURL)
	setOrDel(env, "ANTHROPIC_AUTH_TOKEN", p.APIKey)
	setOrDel(env, "ANTHROPIC_MODEL", p.Model)
	for k, v := range p.Env {
		setOrDel(env, k, v)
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

func profileCodexContent(path string, p *AgentProfile) (string, error) {
	raw := readOrEmpty(path)
	// 写入名固定用本网关自己的命名空间，绝不覆盖用户已有的其它 provider 段。
	name := "modelhub"
	head, tail := splitTomlHead(raw)
	if strings.TrimSpace(p.BaseURL) == "" {
		// 原始配置 = 只撤掉本网关自己写的 provider 段，并把顶层指向恢复成档案里记录的值。
		// 不碰用户原有的其它 provider 段。
		re := regexp.MustCompile(`(?ms)^\[model_providers\.modelhub\][^\[]*`)
		tail = re.ReplaceAllString(tail, "")
		head = setTomlTopValue(head, "model_provider", p.Provider)
		head = setTomlTopValue(head, "model", p.Model)
		out := strings.TrimRight(head+tail, " \t\r\n")
		if out == "" {
			return "", nil
		}
		return out + "\n", nil
	}
	block := fmt.Sprintf("[model_providers.%s]\nname = %q\nbase_url = %q\nwire_api = \"responses\"\nexperimental_bearer_token = %q\n", name, name, p.BaseURL, p.APIKey)
	re := regexp.MustCompile(`(?ms)^\[model_providers\.` + regexp.QuoteMeta(name) + `\][^\[]*`)
	if re.MatchString(tail) {
		tail = re.ReplaceAllString(tail, block)
	} else {
		tail = strings.TrimRight(tail, " \t\r\n")
		if tail != "" {
			tail += "\n\n"
		}
		tail += block
	}
	head = setTomlTopValue(head, "model_provider", name)
	if strings.TrimSpace(p.Model) != "" {
		head = setTomlTopValue(head, "model", p.Model)
	}
	return strings.TrimRight(head+tail, " \t\r\n") + "\n", nil
}

func profileOpencodeContent(path string, p *AgentProfile) (string, error) {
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
	name := "modelhub"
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
	if strings.TrimSpace(p.BaseURL) == "" {
		// 原始配置 = 只撤掉本网关自己的 provider，原文件本就不存在时不创建
		delete(prov, "modelhub")
		if len(prov) == 0 {
			delete(m, "provider")
		} else {
			m["provider"] = prov
		}
		delete(m, "model")
		if strings.TrimSpace(raw) == "" {
			return "", nil
		}
		out, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			return "", err
		}
		return string(out) + "\n", nil
	}
	prov[name] = map[string]any{
		"npm":  "@ai-sdk/openai-compatible",
		"name": displayProviderName(name),
		"options": map[string]any{
			"baseURL": p.BaseURL,
			"apiKey":  p.APIKey,
		},
		"models": models,
	}
	m["provider"] = prov
	if strings.TrimSpace(p.Model) != "" {
		m["model"] = p.Model
	}
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	return string(out) + "\n", nil
}

func displayProviderName(name string) string {
	if strings.EqualFold(name, "modelhub") {
		return "ModelHub"
	}
	return name
}

func profileEnvContent(p *AgentProfile) string {
	// 三值全空的档案（客户端原本没有这份配置）返回空串，
	// 交给调用方按"撤掉/保持不动"处理，避免留下只含注释的空壳脚本。
	if p.BaseURL == "" && p.APIKey == "" && p.Model == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("\ufeff")
	b.WriteString("# ModelHub 通用接入环境（PowerShell）\n")
	b.WriteString(fmt.Sprintf("# 档案：%s\n", p.Name))
	b.WriteString("# 用法：在 PowerShell 里执行  . $HOME\\.modelhub-env.ps1\n")
	b.WriteString("# 若提示\"禁止运行脚本\"，先执行  Set-ExecutionPolicy -Scope Process Bypass\n")
	if p.BaseURL != "" {
		b.WriteString(fmt.Sprintf("$env:OPENAI_BASE_URL = %q\n", p.BaseURL))
	}
	if p.APIKey != "" {
		b.WriteString(fmt.Sprintf("$env:OPENAI_API_KEY = %q\n", p.APIKey))
	}
	if p.Model != "" {
		b.WriteString(fmt.Sprintf("$env:OPENAI_MODEL = %q\n", p.Model))
	}
	return b.String()
}

// ---------- TOML 小工具（只处理顶层键与单个 provider 段） ----------

func splitTomlHead(raw string) (string, string) {
	lines := strings.SplitAfter(raw, "\n")
	for i, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), "[") {
			return strings.Join(lines[:i], ""), strings.Join(lines[i:], "")
		}
	}
	return raw, ""
}

func tomlTopValue(raw, key string) string {
	head, _ := splitTomlHead(raw)
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `\s*=\s*"([^"]*)"`)
	if m := re.FindStringSubmatch(head); m != nil {
		return m[1]
	}
	return ""
}

func setTomlTopValue(head, key, val string) string {
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `\s*=.*$`)
	if strings.TrimSpace(val) == "" {
		out := re.ReplaceAllString(head, "")
		return strings.TrimLeft(out, "\n")
	}
	line := fmt.Sprintf("%s = %q", key, val)
	if re.MatchString(head) {
		return re.ReplaceAllString(head, line)
	}
	return line + "\n" + head
}

func tomlProviderBlock(raw, name string) string {
	re := regexp.MustCompile(`(?ms)^\[model_providers\.` + regexp.QuoteMeta(name) + `\][^\[]*`)
	return re.FindString(raw)
}

func tomlBlockValue(block, key string) string {
	re := regexp.MustCompile(`(?m)^\s*` + regexp.QuoteMeta(key) + `\s*=\s*"([^"]*)"`)
	if m := re.FindStringSubmatch(block); m != nil {
		return m[1]
	}
	return ""
}

func psEnvValue(raw, name string) string {
	re := regexp.MustCompile(`(?m)^\s*\$env:` + regexp.QuoteMeta(name) + `\s*=\s*"([^"]*)"`)
	if m := re.FindStringSubmatch(raw); m != nil {
		return m[1]
	}
	return ""
}

// ---------- HTTP ----------

func apiAgentProfiles(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("key")
	if _, ok := findAgentTarget(agent); !ok {
		writeJSON(w, 400, map[string]any{"error": "未知客户端 " + agent})
		return
	}
	list := ensureProfiles(agent)
	s := loadProfiles()
	profileMu.Lock()
	active := s.Active[agent]
	profileMu.Unlock()
	if active == "" {
		active = detectActiveProfile(agent, list)
	}
	writeJSON(w, 200, map[string]any{"ok": true, "agent": agent, "active": active, "profiles": list})
}

// detectActiveProfile 读 live 配置判断当前挂在哪个档案上。
func detectActiveProfile(agent string, list []*AgentProfile) string {
	t, ok := findAgentTarget(agent)
	if !ok {
		return ""
	}
	cur, err := captureAgentProfile(agent, t.Path)
	if err != nil {
		return ""
	}
	match := ""
	for _, p := range list {
		if strings.TrimSpace(p.BaseURL) == "" {
			continue
		}
		if strings.TrimSpace(p.BaseURL) != strings.TrimSpace(cur.BaseURL) {
			continue
		}
		if p.ID == "modelhub" {
			return p.ID
		}
		if match == "" {
			match = p.ID
		}
	}
	return match
}

// snapshotOriginal 在首次接入前把客户端当前配置快照成"原始配置"档案。
// 已有备份时用备份，保证存下来的是真正接入前的样子。
func snapshotOriginal(agent, path string) {
	s := loadProfiles()
	profileMu.Lock()
	for _, p := range s.Profiles[agent] {
		if p.ID == "original" {
			profileMu.Unlock()
			return
		}
	}
	profileMu.Unlock()
	src := path
	if fileExists(path + agentBackupSuffix) {
		src = path + agentBackupSuffix
	}
	orig, err := captureAgentProfile(agent, src)
	if err != nil {
		return
	}
	orig.ID = "original"
	orig.Agent = agent
	orig.Name = "原始配置"
	orig.Builtin = true
	upsertAgentProfile(orig)
	_ = saveProfiles()
}

func apiAgentProfileSave(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("key")
	if _, ok := findAgentTarget(agent); !ok {
		writeJSON(w, 400, map[string]any{"error": "未知客户端 " + agent})
		return
	}
	var in AgentProfile
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]any{"error": "请求体解析失败：" + err.Error()})
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		in.Name = "未命名档案"
	}
	in.Agent = agent
	in.Builtin = false
	if in.ID == "" || findAgentProfile(agent, in.ID) == nil {
		in.ID = newProfileID()
	}
	upsertAgentProfile(&in)
	if err := saveProfiles(); err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "profile": in})
}

func apiAgentSwitch(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("key")
	if _, ok := findAgentTarget(agent); !ok {
		writeJSON(w, 400, map[string]any{"error": "未知客户端 " + agent})
		return
	}
	var in struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || strings.TrimSpace(in.ID) == "" {
		writeJSON(w, 400, map[string]any{"error": "缺少档案 id"})
		return
	}
	ensureProfiles(agent)
	p := findAgentProfile(agent, in.ID)
	if p == nil {
		writeJSON(w, 404, map[string]any{"error": "档案不存在：" + in.ID})
		return
	}
	path, applied, err := applyAgentProfile(agent, p)
	if err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "path": path, "active": applied.ID, "profile": applied})
}

func apiAgentCapture(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("key")
	t, ok := findAgentTarget(agent)
	if !ok {
		writeJSON(w, 400, map[string]any{"error": "未知客户端 " + agent})
		return
	}
	var in struct {
		Name string `json:"name"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	cur, err := captureAgentProfile(agent, t.Path)
	if err != nil {
		writeJSON(w, 400, map[string]any{"error": err.Error()})
		return
	}
	cur.ID = newProfileID()
	cur.Name = strings.TrimSpace(in.Name)
	if cur.Name == "" {
		cur.Name = "快照 " + time.Now().Format("01-02 15:04")
	}
	upsertAgentProfile(cur)
	if err := saveProfiles(); err != nil {
		writeJSON(w, 500, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "profile": cur})
}

func apiAgentProfileDelete(w http.ResponseWriter, r *http.Request) {
	agent := r.PathValue("key")
	id := r.PathValue("id")
	if id == "original" || id == "modelhub" {
		writeJSON(w, 400, map[string]any{"error": "内置档案不可删除"})
		return
	}
	if !removeAgentProfile(agent, id) {
		writeJSON(w, 404, map[string]any{"error": "档案不存在：" + id})
		return
	}
	_ = saveProfiles()
	writeJSON(w, 200, map[string]any{"ok": true, "removed": id})
}
