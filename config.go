package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// ModelInfo 是一条可被统一网关识别的模型。
type ModelInfo struct {
	ID            string `json:"id"`
	ContextWindow int    `json:"contextWindow,omitempty"`
	MaxOutput     int    `json:"maxOutput,omitempty"`
	Thinking      string `json:"thinking,omitempty"`
	ToolCall      string `json:"toolCall,omitempty"`
}

// Target 是一个上游来源（一个 agent 软件的一套登录态/密钥）。
type Target struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Kind        string            `json:"kind"` // openai | deveco | anthropic
	BaseURL     string            `json:"baseUrl"`
	APIKey      string            `json:"apiKey,omitempty"`
	Proxy       string            `json:"proxy,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Enabled     bool              `json:"enabled"`
	Discovered  bool              `json:"discovered"`
	CredSource  string            `json:"credSource,omitempty"` // 凭据来源说明，UI 展示用
	Models      []ModelInfo       `json:"models,omitempty"`
	ModelsAt    int64             `json:"modelsAt,omitempty"`
	LastError   string            `json:"lastError,omitempty"`
	LastErrorAt int64             `json:"lastErrorAt,omitempty"`
	LastOKAt    int64             `json:"lastOkAt,omitempty"`
}

// Config 是网关全部可持久化状态。
type Config struct {
	Listen        string          `json:"listen"`
	APIKeys       []string        `json:"apiKeys"`
	AdminKey      string          `json:"adminKey"`
	LogRequests   bool            `json:"logRequests"`
	DefaultTarget string          `json:"defaultTarget,omitempty"`
	Targets       []*Target       `json:"targets"`
	Aliases       map[string]string `json:"aliases,omitempty"` // 对外模型名 -> target/model
	// CodexFallback：Codex 桌面版会把内置模型名写回 config.toml，这里记录兜底目标（target/model），
	// 让网关碰到未列出的内置名时仍能落到当前接入模型上。一键配置写入，一键还原清空。
	CodexFallback string `json:"codexFallback,omitempty"`
}

var (
	cfgMu   sync.RWMutex
	cfg     *Config
	cfgPath string
)

func configPath() string {
	if p := strings.TrimSpace(os.Getenv("MODELHUB_CONFIG")); p != "" {
		return p
	}
	exe, err := os.Executable()
	if err == nil {
		return filepath.Join(filepath.Dir(exe), "hub.json")
	}
	wd, _ := os.Getwd()
	return filepath.Join(wd, "hub.json")
}

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// LoadConfig 读取配置；首次运行时生成默认配置（带随机客户端密钥）。
func LoadConfig() *Config {
	cfgPath = configPath()
	c := &Config{}
	raw, err := os.ReadFile(cfgPath)
	if err == nil {
		if e := json.Unmarshal(raw, c); e != nil {
			c = &Config{}
		}
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:9400"
	}
	if len(c.APIKeys) == 0 {
		c.APIKeys = []string{"hub-" + randHex(8)}
	}
	if c.AdminKey == "" {
		c.AdminKey = "adm-" + randHex(8)
	}
	if c.Targets == nil {
		c.Targets = []*Target{}
	}
	if c.Aliases == nil {
		c.Aliases = map[string]string{}
	}
	cfgMu.Lock()
	cfg = c
	cfgMu.Unlock()
	_ = saveConfig()
	return c
}

func currentConfig() *Config {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return cfg
}

func saveConfig() error {
	cfgMu.RLock()
	c := cfg
	cfgMu.RUnlock()
	if c == nil {
		return nil
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	tmp := cfgPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, cfgPath)
}

func findTarget(c *Config, id string) *Target {
	for _, t := range c.Targets {
		if t.ID == id {
			return t
		}
	}
	return nil
}

func findTargetMu(id string) *Target {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	return findTarget(cfg, id)
}

// upsertTarget 按 ID 覆盖或新增。
func upsertTarget(t *Target) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	for i, old := range cfg.Targets {
		if old.ID == t.ID {
			// 保留运行期统计字段
			t.LastOKAt = old.LastOKAt
			cfg.Targets[i] = t
			return
		}
	}
	cfg.Targets = append(cfg.Targets, t)
}

func markTargetError(id, msg string) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if t := findTarget(cfg, id); t != nil {
		t.LastError = msg
		t.LastErrorAt = time.Now().Unix()
	}
}

func markTargetOK(id string) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if t := findTarget(cfg, id); t != nil {
		t.LastError = ""
		t.LastErrorAt = 0
		t.LastOKAt = time.Now().Unix()
	}
}

func setTargetModels(id string, models []ModelInfo) {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	if t := findTarget(cfg, id); t != nil {
		t.Models = models
		t.ModelsAt = time.Now().Unix()
	}
}

// flattenModels 返回 "targetID/modelID" 与裸 modelID 两种可用名。
func flattenModels() []struct {
	Public   string
	TargetID string
	Model    ModelInfo
} {
	cfgMu.RLock()
	defer cfgMu.RUnlock()
	var out []struct {
		Public   string
		TargetID string
		Model    ModelInfo
	}
	for _, t := range cfg.Targets {
		if !t.Enabled {
			continue
		}
		for _, m := range t.Models {
			out = append(out, struct {
				Public   string
				TargetID string
				Model    ModelInfo
			}{Public: t.ID + "/" + m.ID, TargetID: t.ID, Model: m})
		}
	}
	return out
}

// resolveModel 把客户端请求的模型名映射到某个 target + 上游模型名。
func resolveModel(name string) (targetID, upstreamModel string, ok bool) {
	c := currentConfig()
	name = strings.TrimSpace(name)
	if name == "" {
		if c.DefaultTarget != "" {
			if t := findTarget(c, c.DefaultTarget); t != nil && len(t.Models) > 0 {
				return t.ID, t.Models[0].ID, true
			}
		}
		return "", "", false
	}
	// 显式 alias 优先
	if v, exists := c.Aliases[name]; exists && strings.Contains(v, "/") {
		parts := strings.SplitN(v, "/", 2)
		return parts[0], parts[1], true
	}
	// target/model
	if strings.Contains(name, "/") {
		parts := strings.SplitN(name, "/", 2)
		if t := findTarget(c, parts[0]); t != nil && t.Enabled {
			return parts[0], parts[1], true
		}
	}
	// 裸名：先精确匹配
	for _, t := range c.Targets {
		if !t.Enabled {
			continue
		}
		for _, m := range t.Models {
			if m.ID == name {
				return t.ID, m.ID, true
			}
		}
	}
	// 裸名：忽略大小写 + 忽略供应商前缀
	lower := strings.ToLower(name)
	for _, t := range c.Targets {
		if !t.Enabled {
			continue
		}
		for _, m := range t.Models {
			mid := strings.ToLower(m.ID)
			if mid == lower || strings.HasSuffix(mid, "/"+lower) {
				return t.ID, m.ID, true
			}
		}
	}
	// 唯一 target 时兜底：直接把名字丢给它
	if len(c.Targets) == 1 && c.Targets[0].Enabled {
		return c.Targets[0].ID, name, true
	}
	// Codex 内置模型名兜底：桌面版会把 model 写回 gpt-5.6-sol 这类自家名字，
	// 一键配置时登记过兜底目标，这里接住，避免 404。
	if tid, mid, ok := codexFallbackTarget(c, name); ok {
		return tid, mid, true
	}
	return "", "", false
}

// codexBuiltinModelPattern 识别 Codex 自家内置模型名（gpt-5.6-sol / gpt-6-luna / o5 / chatgpt-… ）。
var codexBuiltinModelPattern = regexp.MustCompile(`^(gpt-|chatgpt-|codex-|o[0-9])`)

// codexFallbackTarget 把 Codex 内置模型名兜底到当前接入的模型。
// 只有在一键配置登记过 CodexFallback 时才生效；一键还原会清空，行为回到原样。
func codexFallbackTarget(c *Config, name string) (targetID, upstreamModel string, ok bool) {
	fb := strings.TrimSpace(c.CodexFallback)
	if fb == "" || !strings.Contains(fb, "/") {
		return "", "", false
	}
	if !codexBuiltinModelPattern.MatchString(strings.ToLower(name)) {
		return "", "", false
	}
	parts := strings.SplitN(fb, "/", 2)
	return parts[0], parts[1], true
}
