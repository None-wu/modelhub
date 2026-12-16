package main

// 本机 agent 凭据发现：只读扫描，不复制、不外传。

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// opencodeProviders 把 opencode 的 provider id 映射到实际接口地址。
// 只登记确定 OpenAI 兼容（/v1/chat/completions）的来源；其余需人工添加上游。
var opencodeProviders = map[string]struct {
	Name    string
	BaseURL string
	Kind    string
}{
	"zai":            {"Z.AI（智谱国际）", "https://api.z.ai/api/paas/v4", "openai"},
	"alibaba-cn":     {"阿里云百炼（中国）", "https://dashscope.aliyuncs.com/compatible-mode/v1", "openai"},
	"alibaba":        {"阿里云百炼（国际）", "https://dashscope-intl.aliyuncs.com/compatible-mode/v1", "openai"},
	"opencode":       {"OpenCode Zen", "https://opencode.ai/inference/openai/v1", "openai"},
	"openai":         {"OpenAI", "https://api.openai.com/v1", "openai"},
	"deepseek":       {"DeepSeek", "https://api.deepseek.com", "openai"},
	"openrouter":     {"OpenRouter", "https://openrouter.ai/api/v1", "openai"},
	"moonshotai":     {"Moonshot Kimi（国际）", "https://api.moonshot.ai/v1", "openai"},
	"moonshotai-cn":  {"Moonshot Kimi（中国）", "https://api.moonshot.cn/v1", "openai"},
	"groq":           {"Groq", "https://api.groq.com/openai/v1", "openai"},
	"xai":            {"xAI", "https://api.x.ai/v1", "openai"},
	"mistral":        {"Mistral", "https://api.mistral.ai/v1", "openai"},
	"siliconflow":    {"SiliconFlow", "https://api.siliconflow.cn/v1", "openai"},
	"siliconflow-cn": {"SiliconFlow（中国）", "https://api.siliconflow.cn/v1", "openai"},
	"modelscope":     {"ModelScope 魔搭", "https://api-inference.modelscope.cn/v1", "openai"},
	"together":       {"Together AI", "https://api.together.xyz/v1", "openai"},
	"fireworks":      {"Fireworks", "https://api.fireworks.ai/inference/v1", "openai"},
	"cerebras":       {"Cerebras", "https://api.cerebras.ai/v1", "openai"},
	"perplexity":     {"Perplexity", "https://api.perplexity.ai", "openai"},
	"anthropic":      {"Anthropic", "https://api.anthropic.com", "anthropic"},
}

type Discovery struct {
	Found   []*Target `json:"found"`
	Skipped []string  `json:"skipped"`
}

// DiscoverLocal 扫描本机已知 agent 的登录态/密钥，返回可注册的上游。
func DiscoverLocal() *Discovery {
	res := &Discovery{}
	home, err := os.UserHomeDir()
	if err != nil {
		res.Skipped = append(res.Skipped, "无法定位用户目录")
		return res
	}

	// 1) DevEco Code：唯一无需用户额外登录就能直接用的来源。
	if _, err := DevecoCredentials(); err == nil {
		res.Found = append(res.Found, &Target{
			ID:         "deveco",
			Name:       "DevEco Code（华为 MaaS）",
			Kind:       "deveco",
			BaseURL:    DevecoAPIBase,
			APIKey:     DevecoPlaceholderK,
			Enabled:    true,
			Discovered: true,
			CredSource: "~/.config/deveco/token.enc（双层 AES-GCM）",
		})
	} else {
		res.Skipped = append(res.Skipped, "DevEco Code：未登录或凭据不可解（"+err.Error()+"）")
	}

	// 2) Codex CLI：auth.json 里的 OpenAI API Key。
	codexAuth := filepath.Join(home, ".codex", "auth.json")
	if raw, err := os.ReadFile(codexAuth); err == nil {
		var a struct {
			AuthMode string `json:"auth_mode"`
			Key      string `json:"OPENAI_API_KEY"`
		}
		if json.Unmarshal(raw, &a) == nil && strings.TrimSpace(a.Key) != "" {
			res.Found = append(res.Found, &Target{
				ID:         "codex-openai",
				Name:       "Codex CLI（OpenAI Key）",
				Kind:       "openai",
				BaseURL:    "https://api.openai.com/v1",
				APIKey:     strings.TrimSpace(a.Key),
				Enabled:    true,
				Discovered: true,
				CredSource: "~/.codex/auth.json",
			})
		}
	} else {
		res.Skipped = append(res.Skipped, "Codex CLI：未找到 ~/.codex/auth.json")
	}

	// 3) Claude Code：OAuth 凭据存在，但 Anthropic 协议需转换，先登记不启用。
	claudeCred := filepath.Join(home, ".claude", ".credentials.json")
	if _, err := os.Stat(claudeCred); err == nil {
		res.Found = append(res.Found, &Target{
			ID:         "claude-code",
			Name:       "Claude Code（OAuth）",
			Kind:       "anthropic",
			BaseURL:    "https://api.anthropic.com",
			Enabled:    false,
			Discovered: true,
			CredSource: "~/.claude/.credentials.json（协议待转换，暂不启用）",
		})
	} else {
		res.Skipped = append(res.Skipped, "Claude Code：未登录（缺少 ~/.claude/.credentials.json）")
	}

	// 4) Gemini CLI：OAuth 凭据。
	gemCred := filepath.Join(home, ".gemini", "oauth_creds.json")
	if _, err := os.Stat(gemCred); err == nil {
		res.Skipped = append(res.Skipped, "Gemini CLI：存在 OAuth 凭据，但 Google 接口非 OpenAI 兼容，暂不支持")
	} else {
		res.Skipped = append(res.Skipped, "Gemini CLI：未登录")
	}

	// 5) opencode：~/.local/share/opencode/auth.json，按 provider 逐个登记。
	// opencode 是客户端，凭据由它的 /connect 写入该文件；这里只读复用，不复制不外传。
	opencodeAuth := filepath.Join(home, ".local", "share", "opencode", "auth.json")
	if raw, err := os.ReadFile(opencodeAuth); err == nil {
		var providers map[string]struct {
			Type string `json:"type"`
			Key  string `json:"key"`
		}
		if json.Unmarshal(raw, &providers) == nil {
			ids := make([]string, 0, len(providers))
			for id := range providers {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			for _, id := range ids {
				p := providers[id]
				info, known := opencodeProviders[id]
				if !known {
					res.Skipped = append(res.Skipped, "opencode："+id+" 无内置接口映射，可在面板手动添加上游")
					continue
				}
				if strings.TrimSpace(p.Key) == "" {
					res.Skipped = append(res.Skipped, "opencode："+id+" 无 API Key（可能是 OAuth，暂不支持）")
					continue
				}
				if p.Type != "" && p.Type != "api" {
					res.Skipped = append(res.Skipped, "opencode："+id+" 凭据类型为 "+p.Type+"，暂只支持 API Key")
					continue
				}
				res.Found = append(res.Found, &Target{
					ID:         "opencode-" + id,
					Name:       "opencode · " + info.Name,
					Kind:       info.Kind,
					BaseURL:    info.BaseURL,
					APIKey:     strings.TrimSpace(p.Key),
					Enabled:    info.Kind == "openai",
					Discovered: true,
					CredSource: "~/.local/share/opencode/auth.json",
				})
			}
		} else {
			res.Skipped = append(res.Skipped, "opencode：auth.json 解析失败")
		}
	} else {
		res.Skipped = append(res.Skipped, "opencode：未登录（缺少 ~/.local/share/opencode/auth.json）")
	}

	// 6) 明确无法接管的闭源客户端，写清原因避免反复试。
	for _, p := range []struct{ name, dir string }{
		{"GitHub Copilot", filepath.Join(home, "AppData", "Roaming", "GitHub Copilot")},
		{"Trae CN", filepath.Join(home, "AppData", "Roaming", "Trae CN")},
		{"TRAE SOLO CN", filepath.Join(home, "AppData", "Roaming", "TRAE SOLO CN")},
		{"Claude 桌面版", filepath.Join(home, "AppData", "Roaming", "Claude")},
	} {
		if _, err := os.Stat(p.dir); err == nil {
			res.Skipped = append(res.Skipped, fmt.Sprintf("%s：已安装，但闭源/不开放自定义上游，无法接管", p.name))
		}
	}
	return res
}

// ApplyDiscovery 把发现结果合并进配置（已存在的 ID 只更新凭据与来源，不动模型缓存）。
func ApplyDiscovery(d *Discovery) {
	for _, t := range d.Found {
		if old := findTargetMu(t.ID); old != nil {
			cfgMu.Lock()
			old.Kind = t.Kind
			old.BaseURL = t.BaseURL
			old.APIKey = t.APIKey
			old.CredSource = t.CredSource
			old.Discovered = true
			if old.Name == "" {
				old.Name = t.Name
			}
			cfgMu.Unlock()
			continue
		}
		upsertTarget(t)
	}
	_ = saveConfig()
}
