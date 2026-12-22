package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

//go:embed ui.html
var uiHTML []byte

func main() {
	c := LoadConfig()
	log.SetFlags(log.Ltime)
	log.Printf("ModelHub 启动：http://%s", c.Listen)
	log.Printf("配置：%s", cfgPath)

	mux := http.NewServeMux()

	// ---- 统一出口（OpenAI 兼容）----
	mux.HandleFunc("GET /v1/models", apiAuth(handleModels))
	mux.HandleFunc("POST /v1/chat/completions", apiAuth(handleChat))
	// Responses 兼容入口（Codex 桌面版 / CLI 走这里）
	mux.HandleFunc("POST /v1/responses", apiAuth(handleResponses))
	// Anthropic 兼容入口（Claude Code 可直接指向这里）
	mux.HandleFunc("POST /v1/messages", apiAuth(handleAnthropicMessages))
	mux.HandleFunc("POST /v1/messages/count_tokens", apiAuth(apiCountTokens))

	// ---- 管理 API ----
	mux.HandleFunc("GET /api/state", adminAuth(apiState))
	mux.HandleFunc("POST /api/discover", adminAuth(apiDiscover))
	mux.HandleFunc("POST /api/targets", adminAuth(apiAddTarget))
	mux.HandleFunc("PATCH /api/targets/{id}", adminAuth(apiPatchTarget))
	mux.HandleFunc("DELETE /api/targets/{id}", adminAuth(apiDeleteTarget))
	mux.HandleFunc("POST /api/targets/{id}/models", adminAuth(apiRefreshModels))
	mux.HandleFunc("POST /api/targets/{id}/test", adminAuth(apiTestTarget))
	mux.HandleFunc("GET /api/usage", adminAuth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"usage": snapshotUsage()})
	}))
	mux.HandleFunc("GET /api/snippet", adminAuth(apiSnippet))
	// 快速接入 agent 客户端（写本机 agent 配置）
	mux.HandleFunc("GET /api/agents", adminAuth(apiAgents))
	mux.HandleFunc("POST /api/agents/{key}/apply", adminAuth(apiAgentApply))
	mux.HandleFunc("POST /api/agents/{key}/rollback", adminAuth(apiAgentRollback))
	// 供应商档案：多份配置一键切换（模仿 cc-switch）
	mux.HandleFunc("GET /api/agents/{key}/profiles", adminAuth(apiAgentProfiles))
	mux.HandleFunc("POST /api/agents/{key}/profiles", adminAuth(apiAgentProfileSave))
	mux.HandleFunc("DELETE /api/agents/{key}/profiles/{id}", adminAuth(apiAgentProfileDelete))
	mux.HandleFunc("POST /api/agents/{key}/switch", adminAuth(apiAgentSwitch))
	mux.HandleFunc("POST /api/agents/{key}/capture", adminAuth(apiAgentCapture))

	// ---- UI ----
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/index.html" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("content-type", "text/html; charset=utf-8")
		_, _ = w.Write(uiHTML)
	})

	// 首次启动自动发现一次
	go func() {
		time.Sleep(800 * time.Millisecond)
		d := DiscoverLocal()
		ApplyDiscovery(d)
		cfg := currentConfig()
		for _, t := range cfg.Targets {
			if !t.Enabled {
				continue
			}
			if len(t.Models) > 0 {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			if err := RefreshModels(ctx, t); err != nil {
				log.Printf("[%s] 模型刷新失败：%v", t.ID, err)
			} else {
				log.Printf("[%s] 模型已加载", t.ID)
			}
			cancel()
		}
	}()

	srv := &http.Server{
		Addr:              c.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 15 * time.Second,
	}
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("监听失败: %v", err)
	}
}

// ---------------- 鉴权 ----------------

func apiAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cfg := currentConfig()
		key := strings.TrimSpace(r.Header.Get("x-api-key"))
		if key == "" {
			key = strings.TrimSpace(strings.TrimPrefix(r.Header.Get("authorization"), "Bearer "))
		}
		for _, k := range cfg.APIKeys {
			if key == k {
				h(w, r)
				return
			}
		}
		writeErr(w, 401, "缺少或错误的 API Key（在 hub.json 的 apiKeys 里查看）")
	}
}

// adminAuth：本机回环免密，非本机访问管理接口必须携带 adminKey。
// 背景：listen 放开到 0.0.0.0 后，/api/* 会对虚拟机与局域网可达，而 /api/state
// 会回显各 target 的配置（含上游凭据来源），不校验等于把上游密钥交出去。
// 因此恢复为：RemoteAddr 属于回环地址时直接放行（本机面板无感），
// 其余来源需带 X-Admin-Key / Authorization: Bearer / ?adminKey=。
func adminAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if isLoopback(r) {
			h(w, r)
			return
		}
		cfg := currentConfig()
		key := strings.TrimSpace(r.Header.Get("x-admin-key"))
		if key == "" {
			key = strings.TrimSpace(strings.TrimPrefix(r.Header.Get("authorization"), "Bearer "))
		}
		if key == "" {
			key = strings.TrimSpace(r.URL.Query().Get("adminKey"))
		}
		if cfg.AdminKey != "" && key == cfg.AdminKey {
			h(w, r)
			return
		}
		writeErr(w, 401, "管理接口需要管理员密钥（hub.json 的 adminKey）")
	}
}

// isLoopback 判断请求是否来自本机回环地址。
func isLoopback(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if host == "::1" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ---------------- 管理 API ----------------

type targetView struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Kind        string            `json:"kind"`
	BaseURL     string            `json:"baseUrl"`
	APIKeyMask  string            `json:"apiKeyMask"`
	Proxy       string            `json:"proxy,omitempty"`
	Headers     map[string]string `json:"headers,omitempty"`
	Enabled     bool              `json:"enabled"`
	Discovered  bool              `json:"discovered"`
	CredSource  string            `json:"credSource,omitempty"`
	Models      []ModelInfo       `json:"models"`
	ModelsAt    int64             `json:"modelsAt"`
	LastError   string            `json:"lastError,omitempty"`
	LastErrorAt int64             `json:"lastErrorAt,omitempty"`
	LastOKAt    int64             `json:"lastOkAt,omitempty"`
}

func mask(s string) string {
	if s == "" {
		return ""
	}
	if len(s) <= 8 {
		return "****"
	}
	return s[:6] + "…" + s[len(s)-4:]
}

func apiState(w http.ResponseWriter, r *http.Request) {
	cfg := currentConfig()
	views := make([]targetView, 0, len(cfg.Targets))
	for _, t := range cfg.Targets {
		views = append(views, targetView{
			ID: t.ID, Name: t.Name, Kind: t.Kind, BaseURL: t.BaseURL,
			APIKeyMask: mask(t.APIKey), Proxy: t.Proxy, Headers: t.Headers,
			Enabled: t.Enabled, Discovered: t.Discovered, CredSource: t.CredSource,
			Models: t.Models, ModelsAt: t.ModelsAt,
			LastError: t.LastError, LastErrorAt: t.LastErrorAt, LastOKAt: t.LastOKAt,
		})
	}
	writeJSON(w, 200, map[string]any{
		"listen":   cfg.Listen,
		"targets":  views,
		"aliases":  cfg.Aliases,
		"usage":    snapshotUsage(),
		"modelNum": len(flattenModels()),
		"apiKeys":  cfg.APIKeys,
		"adminKey": cfg.AdminKey,
	})
}

func apiDiscover(w http.ResponseWriter, r *http.Request) {
	d := DiscoverLocal()
	ApplyDiscovery(d)
	writeJSON(w, 200, d)
}

func decodeBody(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// isSelfLoop 判断上游 Base URL 是否指回本网关自身。这种配置会让刷新/转发请求
// 形成回环互相等待，因此在入口直接拒绝。
func isSelfLoop(baseURL string) bool {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return false
	}
	host := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	selfPort := "9400"
	if cfg := currentConfig(); cfg != nil {
		if _, p, err := net.SplitHostPort(cfg.Listen); err == nil && p != "" {
			selfPort = p
		}
	}
	if port != selfPort {
		return false
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	switch strings.ToLower(host) {
	case "localhost", "0.0.0.0":
		return true
	}
	return false
}

func apiAddTarget(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		Kind    string `json:"kind"`
		BaseURL string `json:"baseUrl"`
		APIKey  string `json:"apiKey"`
		Proxy   string `json:"proxy"`
	}
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, "参数解析失败: "+err.Error())
		return
	}
	in.ID = strings.TrimSpace(in.ID)
	if in.ID == "" {
		writeErr(w, 400, "缺少 id")
		return
	}
	if in.Kind == "" {
		in.Kind = "openai"
	}
	if findTargetMu(in.ID) != nil {
		writeErr(w, 409, "已存在同名上游: "+in.ID)
		return
	}
	if isSelfLoop(in.BaseURL) {
		writeErr(w, 400, "Base URL 指向本网关自身会造成请求回环，请填对外的模型接口地址")
		return
	}
	t := &Target{
		ID: in.ID, Name: in.Name, Kind: in.Kind, BaseURL: in.BaseURL,
		APIKey: in.APIKey, Proxy: in.Proxy, Enabled: true,
	}
	upsertTarget(t)
	_ = saveConfig()
	writeJSON(w, 200, map[string]any{"ok": true, "id": t.ID})
}

func apiPatchTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var in struct {
		Name    *string `json:"name"`
		BaseURL *string `json:"baseUrl"`
		APIKey  *string `json:"apiKey"`
		Proxy   *string `json:"proxy"`
		Enabled *bool   `json:"enabled"`
	}
	if err := decodeBody(r, &in); err != nil {
		writeErr(w, 400, "参数解析失败: "+err.Error())
		return
	}
	cfgMu.Lock()
	t := findTarget(cfg, id)
	if t == nil {
		cfgMu.Unlock()
		writeErr(w, 404, "找不到上游 "+id)
		return
	}
	if in.Name != nil {
		t.Name = *in.Name
	}
	if in.BaseURL != nil {
		t.BaseURL = *in.BaseURL
	}
	if in.APIKey != nil && *in.APIKey != "" {
		t.APIKey = *in.APIKey
	}
	if in.Proxy != nil {
		t.Proxy = *in.Proxy
	}
	if in.Enabled != nil {
		t.Enabled = *in.Enabled
	}
	cfgMu.Unlock()
	_ = saveConfig()
	writeJSON(w, 200, map[string]any{"ok": true})
}

func apiDeleteTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	cfgMu.Lock()
	c := cfg
	kept := c.Targets[:0]
	found := false
	for _, t := range c.Targets {
		if t.ID == id {
			found = true
			continue
		}
		kept = append(kept, t)
	}
	c.Targets = kept
	cfgMu.Unlock()
	_ = saveConfig()
	if !found {
		writeErr(w, 404, "找不到上游 "+id)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func apiRefreshModels(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	t := findTargetMu(id)
	if t == nil {
		writeErr(w, 404, "找不到上游 "+id)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := RefreshModels(ctx, t); err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	t = findTargetMu(id)
	writeJSON(w, 200, map[string]any{"ok": true, "count": len(t.Models), "models": t.Models})
}

// apiTestTarget 用最小请求验活：发一句 1+1 看有没有正常回包。
func apiTestTarget(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	t := findTargetMu(id)
	if t == nil {
		writeErr(w, 404, "找不到上游 "+id)
		return
	}
	if len(t.Models) == 0 {
		writeErr(w, 400, "该上游还没有模型清单，先刷新模型")
		return
	}
	model := t.Models[0].ID
	var in struct {
		Model string `json:"model"`
	}
	_ = decodeBody(r, &in)
	if in.Model != "" {
		model = in.Model
	}
	payload := map[string]any{
		"model":      model,
		"max_tokens": 16,
		"messages":   []map[string]string{{"role": "user", "content": "请只回复：OK"}},
	}
	body, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL(t), strings.NewReader(string(body)))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	req.Header.Set("content-type", "application/json")
	setAuth(req.Header, t)
	start := time.Now()
	resp, err := targetClient(t).Do(req)
	if err != nil {
		markTargetError(t.ID, fmt.Sprintf("%s: %s", model, err.Error()))
		writeErr(w, 502, "请求失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	ms := time.Since(start).Milliseconds()
	if resp.StatusCode != 200 {
		markTargetError(t.ID, fmt.Sprintf("%s: HTTP %d", model, resp.StatusCode))
		writeJSON(w, 200, map[string]any{"ok": false, "status": resp.StatusCode, "ms": ms, "model": model, "body": snippet(raw)})
		return
	}
	markTargetOK(t.ID)
	_ = saveConfig()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	text := ""
	if json.Unmarshal(raw, &out) == nil && len(out.Choices) > 0 {
		text = out.Choices[0].Message.Content
	}
	writeJSON(w, 200, map[string]any{"ok": true, "status": 200, "ms": ms, "model": model, "reply": text})
}

// apiSnippet 生成把各 agent 接到本网关所需的最小配置片段。
func apiSnippet(w http.ResponseWriter, r *http.Request) {
	cfg := currentConfig()
	addr := cfg.Listen
	if strings.HasPrefix(addr, "127.0.0.1:") || strings.HasPrefix(addr, "0.0.0.0:") {
		host := "127.0.0.1"
		if _, port, err := net.SplitHostPort(addr); err == nil {
			addr = host + ":" + port
		}
	}
	key := ""
	if len(cfg.APIKeys) > 0 {
		key = cfg.APIKeys[0]
	}
	firstModel := ""
	if f := flattenModels(); len(f) > 0 {
		firstModel = f[0].Public
	}
	codex := fmt.Sprintf(`# ~/.codex/config.toml（Codex 桌面版与 CLI 共用）
model_provider = "modelhub"
model = "%s"

[model_providers.modelhub]
name = "ModelHub"
base_url = "http://%s/v1"
wire_api = "responses"
experimental_bearer_token = "%s"
`, firstModel, addr, key)

	claude := fmt.Sprintf(`# Claude Code（Anthropic 协议入口）
set ANTHROPIC_BASE_URL=http://%s
set ANTHROPIC_AUTH_TOKEN=%s
set ANTHROPIC_MODEL=%s
`, addr, key, firstModel)

	generic := fmt.Sprintf(`OPENAI_BASE_URL=http://%s/v1
OPENAI_API_KEY=%s
OPENAI_MODEL=%s
`, addr, key, firstModel)

	// opencode：用官方支持的 "@ai-sdk/openai-compatible" 自定义 provider 指向本网关。
	ocModels := map[string]map[string]string{}
	if f := flattenModels(); len(f) > 0 {
		n := len(f)
		if n > 30 {
			n = 30
		}
		for _, m := range f[:n] {
			ocModels[m.Public] = map[string]string{"name": m.Public}
		}
	}
	ocCfg := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{
			"modelhub": map[string]any{
				"npm":  "@ai-sdk/openai-compatible",
				"name": "ModelHub",
				"options": map[string]string{
					"baseURL": "http://" + addr + "/v1",
					"apiKey":  key,
				},
				"models": ocModels,
			},
		},
	}
	ocJSON, _ := json.MarshalIndent(ocCfg, "", "  ")

	writeJSON(w, 200, map[string]any{
		"codexToml": codex, "claudeCode": claude, "genericEnv": generic,
		"opencodeJson": string(ocJSON),
		"opencodeNote": "把 provider 段合并进 ~/.config/opencode/opencode.json，重启 opencode 后用 /models 选择 modelhub/* 模型。models 只列出前 30 个，可按需增删。",
		"baseUrl":      "http://" + addr + "/v1", "apiKey": key,
	})
}

// ---------------- Anthropic 兼容入口 ----------------

// handleAnthropicMessages 把 Anthropic Messages 请求翻译成上游的 OpenAI 格式。
// 只支持文本；客户端要流式时按 Anthropic SSE 事件回放（非逐 token 增量）。
func handleAnthropicMessages(w http.ResponseWriter, r *http.Request) {
	wantStream := false
	var in struct {
		Model     string `json:"model"`
		MaxTokens int    `json:"max_tokens"`
		System    any    `json:"system"`
		Stream    bool   `json:"stream"`
		Messages  []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
	}
	if err := decodeBody(r, &in); err != nil {
		writeAnthropicErr(w, 400, "请求解析失败: "+err.Error())
		return
	}
	if in.Stream {
		// Claude Code 默认走流式：这里先聚合上游结果，再按 Anthropic SSE 事件序列吐给客户端。
		// 协议兼容优先于真流式，客户端可正常拿完整回答。
		wantStream = true
	}
	targetID, upstream, ok := resolveModel(in.Model)
	if !ok {
		writeAnthropicErr(w, 404, "没有可用上游处理模型 "+in.Model)
		return
	}
	t := findTargetMu(targetID)
	if t == nil {
		writeAnthropicErr(w, 500, "上游消失")
		return
	}
	var msgs []map[string]any
	if s := flattenText(in.System); s != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": s})
	}
	for _, m := range in.Messages {
		role := m.Role
		if role == "assistant" {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": flattenText(m.Content)})
	}
	maxTok := in.MaxTokens
	if maxTok <= 0 {
		maxTok = 1024
	}
	payload := map[string]any{"model": upstream, "max_tokens": maxTok, "messages": msgs}
	body, _ := json.Marshal(payload)

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL(t), strings.NewReader(string(body)))
	if err != nil {
		writeAnthropicErr(w, 500, err.Error())
		return
	}
	req.Header.Set("content-type", "application/json")
	setAuth(req.Header, t)
	start := time.Now()
	resp, err := targetClient(t).Do(req)
	if err != nil {
		markTargetError(t.ID, err.Error())
		recordUsage(t.ID, upstream, false, false, time.Since(start), 0, 0)
		writeAnthropicErr(w, 502, "上游请求失败: "+err.Error())
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		markTargetError(t.ID, fmt.Sprintf("HTTP %d", resp.StatusCode))
		recordUsage(t.ID, upstream, false, false, time.Since(start), 0, 0)
		writeAnthropicErr(w, resp.StatusCode, snippet(raw))
		return
	}
	// 上游可能只给 SSE（DevEco），统一聚合成一次性文本。
	agg := aggregateSSE(resp.Body)
	markTargetOK(t.ID)
	text := agg.Text
	stop := "end_turn"
	if agg.Finish == "length" {
		stop = "max_tokens"
	}
	recordUsage(t.ID, upstream, true, false, time.Since(start), int64(agg.PromptTokens), int64(agg.CompletionTokens))
	if wantStream {
		writeAnthropicStream(w, in.Model, text, stop, agg.PromptTokens, agg.CompletionTokens)
		return
	}
	writeJSON(w, 200, map[string]any{
		"id":            "msg_" + randHex(8),
		"type":          "message",
		"role":          "assistant",
		"model":         in.Model,
		"content":       []map[string]any{{"type": "text", "text": text}},
		"stop_reason":   stop,
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":  agg.PromptTokens,
			"output_tokens": agg.CompletionTokens,
		},
	})
}

func writeAnthropicErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{
		"type":  "error",
		"error": map[string]any{"type": "invalid_request_error", "message": msg},
	})
}

func flattenText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []any:
		var sb strings.Builder
		for _, it := range x {
			if m, ok := it.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					sb.WriteString(t)
				}
			}
		}
		return sb.String()
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}

func init() {
	_ = mime.AddExtensionType(".js", "text/javascript")
	// 保证工作目录下能找到 hub.json 的提示
	if _, err := os.Stat(filepath.Join(".", "hub.json")); err == nil && os.Getenv("MODELHUB_CONFIG") != "" {
		log.Printf("使用自定义配置：%s", os.Getenv("MODELHUB_CONFIG"))
	}
}
