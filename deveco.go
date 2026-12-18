package main

// DevEco Code 本机登录态复用。
//
// 背景：DevEco Code（CLI）把登录凭据双层 AES-256-GCM 加密后落在本机，不提供 API Key。
//
//	%USERPROFILE%\.local\share\deveco\auth.json      加密的 access
//	%USERPROFILE%\.config\deveco\token.dek           被 KEK 加封的 DEK
//	%USERPROFILE%\.config\deveco\keys\kek-vN.bin     KEK
//	%USERPROFILE%\.config\deveco\token.enc           长期 JWT（约 30 天）
//
// 本文件只读这些文件，解出短期 access 与长期 JWT，用于在网关里以 OpenAI 兼容方式
// 调用华为 MaaS。不写任何凭据文件、不导出明文、不做账号池化。

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DevecoAPIBase    = "https://cn.devecostudio.huawei.com/sse/codeGenie/maas/v2"
	DevecoCatalogURL = "https://cn.devecostudio.huawei.com/codeGenie/modelConfig"
	DevecoRefreshURL = "https://cn.devecostudio.huawei.com/authrouter/auth/api/jwToken/check"

	devecoTokenMargin  = 5 * time.Minute
	devecoAccessTTL    = 28 * time.Minute
	devecoRefreshTO    = 15 * time.Second
	devecoRefreshCool  = 30 * time.Second
	devecoCLIVersion   = "1.0.0"
	DevecoPlaceholderK = "deveco-local-login"
)

type devecoBlob struct {
	Version    int    `json:"version"`
	Algorithm  string `json:"algorithm"`
	Ciphertext string `json:"ciphertext"`
	IV         string `json:"iv"`
	AuthTag    string `json:"authTag"`
	TimeStamp  int64  `json:"timeStamp"`
}

type devecoWrappedDek struct {
	Version      int    `json:"version"`
	Algorithm    string `json:"algorithm"`
	KekID        string `json:"kekId"`
	EncryptedDek string `json:"encryptedDek"`
	IV           string `json:"iv"`
	AuthTag      string `json:"authTag"`
	TimeStamp    int64  `json:"timeStamp"`
}

type devecoAuthEntry struct {
	Type       string      `json:"type"`
	Access     *devecoBlob `json:"access"`
	Refresh    *devecoBlob `json:"refresh"`
	IsRealName bool        `json:"isRealName"`
	Expires    int64       `json:"expires"`
}

type devecoAuthFile struct {
	Deveco *devecoAuthEntry `json:"deveco"`
}

type DevecoCred struct {
	Access     string
	Expires    time.Time
	IsRealName bool
	JWT        string
	UserID     string
}

func devecoDirs() (string, string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", "", fmt.Errorf("无法定位用户目录: %v", err)
	}
	return filepath.Join(home, ".local", "share", "deveco"), filepath.Join(home, ".config", "deveco"), nil
}

func devecoB64(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, nil
	}
	encs := []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	}
	var lastErr error
	for _, e := range encs {
		if b, err := e.DecodeString(s); err == nil {
			return b, nil
		} else {
			lastErr = err
		}
	}
	return nil, lastErr
}

func devecoOpenGCM(key, iv, ciphertext, authTag []byte) ([]byte, error) {
	if len(key) != 16 && len(key) != 24 && len(key) != 32 {
		return nil, fmt.Errorf("密钥长度非法: %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := func() (cipher.AEAD, error) {
		if len(iv) == 12 {
			return cipher.NewGCM(block)
		}
		return cipher.NewGCMWithNonceSize(block, len(iv))
	}()
	if err != nil {
		return nil, err
	}
	sealed := make([]byte, 0, len(ciphertext)+len(authTag))
	sealed = append(sealed, ciphertext...)
	sealed = append(sealed, authTag...)
	return gcm.Open(nil, iv, sealed, nil)
}

func devecoDecryptBlob(blob *devecoBlob, key []byte) (string, error) {
	if blob == nil {
		return "", fmt.Errorf("加密字段缺失")
	}
	iv, err := devecoB64(blob.IV)
	if err != nil {
		return "", fmt.Errorf("iv 解码失败: %w", err)
	}
	ct, err := devecoB64(blob.Ciphertext)
	if err != nil {
		return "", fmt.Errorf("ciphertext 解码失败: %w", err)
	}
	tag, err := devecoB64(blob.AuthTag)
	if err != nil {
		return "", fmt.Errorf("authTag 解码失败: %w", err)
	}
	plain, err := devecoOpenGCM(key, iv, ct, tag)
	if err != nil {
		return "", fmt.Errorf("解密失败: %w", err)
	}
	return string(plain), nil
}

func devecoJWTClaims(jwt string) map[string]any {
	parts := strings.Split(jwt, ".")
	if len(parts) < 2 {
		return nil
	}
	raw, err := devecoB64(parts[1])
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

// DevecoCredentials 读取并解密本机 DevEco 登录态（只读）。
func DevecoCredentials() (*DevecoCred, error) {
	dataDir, configDir, err := devecoDirs()
	if err != nil {
		return nil, err
	}
	dekRaw, err := os.ReadFile(filepath.Join(configDir, "token.dek"))
	if err != nil {
		return nil, fmt.Errorf("找不到 token.dek（请先运行 deveco 登录）: %w", err)
	}
	var wrapped devecoWrappedDek
	if err := json.Unmarshal(dekRaw, &wrapped); err != nil {
		return nil, fmt.Errorf("token.dek 解析失败: %w", err)
	}
	if wrapped.KekID == "" || wrapped.EncryptedDek == "" {
		return nil, fmt.Errorf("token.dek 缺少 kekId/encryptedDek")
	}
	kek, err := os.ReadFile(filepath.Join(configDir, "keys", wrapped.KekID+".bin"))
	if err != nil {
		return nil, fmt.Errorf("KEK 文件缺失或已轮换（需重新登录）: %w", err)
	}
	dekIV, err := devecoB64(wrapped.IV)
	if err != nil {
		return nil, fmt.Errorf("token.dek iv 解码失败: %w", err)
	}
	dekCT, err := devecoB64(wrapped.EncryptedDek)
	if err != nil {
		return nil, fmt.Errorf("token.dek 密文解码失败: %w", err)
	}
	dekTag, err := devecoB64(wrapped.AuthTag)
	if err != nil {
		return nil, fmt.Errorf("token.dek authTag 解码失败: %w", err)
	}
	dek, err := devecoOpenGCM(kek, dekIV, dekCT, dekTag)
	if err != nil {
		return nil, fmt.Errorf("解封 DEK 失败: %w", err)
	}

	authRaw, err := os.ReadFile(filepath.Join(dataDir, "auth.json"))
	if err != nil {
		return nil, fmt.Errorf("找不到 auth.json（请先运行 deveco 登录）: %w", err)
	}
	var auth devecoAuthFile
	if err := json.Unmarshal(authRaw, &auth); err != nil {
		return nil, fmt.Errorf("auth.json 解析失败: %w", err)
	}
	if auth.Deveco == nil || auth.Deveco.Access == nil {
		return nil, fmt.Errorf("auth.json 缺少 deveco.access（请先运行 deveco 登录）")
	}
	access, err := devecoDecryptBlob(auth.Deveco.Access, dek)
	if err != nil {
		return nil, fmt.Errorf("解密 access 失败: %w", err)
	}
	creds := &DevecoCred{
		Access:     strings.TrimSpace(access),
		IsRealName: auth.Deveco.IsRealName,
	}
	if auth.Deveco.Expires > 0 {
		creds.Expires = time.UnixMilli(auth.Deveco.Expires)
	}
	if encRaw, err := os.ReadFile(filepath.Join(configDir, "token.enc")); err == nil {
		var enc devecoBlob
		if json.Unmarshal(encRaw, &enc) == nil {
			if jwt, derr := devecoDecryptBlob(&enc, dek); derr == nil {
				jwt = strings.TrimSpace(jwt)
				if strings.HasPrefix(jwt, "eyJ") {
					creds.JWT = jwt
					if p := devecoJWTClaims(jwt); p != nil {
						if uid, ok := p["userId"].(string); ok {
							creds.UserID = uid
						}
					}
				}
			}
		}
	}
	if creds.Access == "" && creds.JWT == "" {
		return nil, fmt.Errorf("DevEco 登录态为空，请重新登录")
	}
	return creds, nil
}

// ---------------- access token 缓存与刷新 ----------------

type devecoInflight struct {
	done   chan struct{}
	access string
	err    error
}

type devecoTokenStore struct {
	mu        sync.Mutex
	access    string
	expires   time.Time
	inflight  *devecoInflight
	lastErr   error
	lastErrAt time.Time
}

var devecoTokens = &devecoTokenStore{}

func devecoHTTPClient(proxy string) *http.Client {
	tr := &http.Transport{}
	if p := strings.TrimSpace(proxy); p != "" {
		if pu, err := url.Parse(p); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &http.Client{Transport: tr, Timeout: devecoRefreshTO}
}

func DevecoAccessToken(ctx context.Context, proxy string) (string, error) {
	st := devecoTokens
	client := devecoHTTPClient(proxy)
	for {
		st.mu.Lock()
		if st.access != "" && time.Now().Add(devecoTokenMargin).Before(st.expires) {
			tok := st.access
			st.mu.Unlock()
			return tok, nil
		}
		if st.inflight != nil {
			f := st.inflight
			st.mu.Unlock()
			select {
			case <-f.done:
				if f.err != nil {
					return "", f.err
				}
				continue
			case <-ctx.Done():
				return "", ctx.Err()
			}
		}
		if st.lastErr != nil && time.Since(st.lastErrAt) < devecoRefreshCool {
			err := st.lastErr
			st.mu.Unlock()
			return "", err
		}
		f := &devecoInflight{done: make(chan struct{})}
		st.inflight = f
		st.mu.Unlock()

		access, expires, err := devecoFetchToken(ctx, client)

		st.mu.Lock()
		f.access, f.err = access, err
		st.inflight = nil
		if err == nil {
			st.access, st.expires = access, expires
			st.lastErr, st.lastErrAt = nil, time.Time{}
		} else {
			st.lastErr, st.lastErrAt = err, time.Now()
		}
		st.mu.Unlock()
		close(f.done)

		if err != nil {
			return "", err
		}
	}
}

func devecoFetchToken(ctx context.Context, client *http.Client) (string, time.Time, error) {
	creds, err := DevecoCredentials()
	if err != nil {
		return "", time.Time{}, err
	}
	if creds.Access != "" && !creds.Expires.IsZero() && time.Now().Add(devecoTokenMargin).Before(creds.Expires) {
		return creds.Access, creds.Expires, nil
	}
	if creds.JWT == "" {
		if creds.Access != "" {
			return creds.Access, time.Now().Add(devecoTokenMargin), nil
		}
		return "", time.Time{}, fmt.Errorf("缺少刷新凭据（token.enc），请重新登录")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, DevecoRefreshURL, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("refresh", "true")
	req.Header.Set("jwtToken", creds.JWT)
	req.Header.Set("accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("刷新 DevEco token 失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("刷新 DevEco token 失败: HTTP %d %s", resp.StatusCode, snippet(body))
	}
	var out struct {
		Status   bool `json:"status"`
		UserInfo struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
			NickName     string `json:"nickName"`
			IsRealName   bool   `json:"isRealName"`
		} `json:"userInfo"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("刷新响应解析失败: %w (%s)", err, snippet(body))
	}
	tok := strings.TrimSpace(out.UserInfo.AccessToken)
	if tok == "" {
		return "", time.Time{}, fmt.Errorf("刷新响应缺少 accessToken: %s", snippet(body))
	}
	return tok, time.Now().Add(devecoAccessTTL), nil
}

func snippet(b []byte) string {
	s := strings.TrimSpace(string(b))
	if len(s) > 300 {
		return s[:300] + "..."
	}
	return s
}

// devecoTransport 在请求发出前注入上游要求的鉴权头。
type devecoTransport struct {
	base  http.RoundTripper
	proxy string
}

func (t *devecoTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := DevecoGateWait(req.Context()); err != nil {
		return nil, err
	}
	tok, err := DevecoAccessToken(req.Context(), t.proxy)
	if err != nil {
		return nil, fmt.Errorf("DevEco 登录态不可用: %w", err)
	}
	clone := req.Clone(req.Context())
	if clone.Header == nil {
		clone.Header = make(http.Header)
	}
	clone.Header.Set("authorization", "Bearer "+tok)
	clone.Header.Set("content-type", "application/json")
	clone.Header.Set("lang", "en")
	clone.Header.Set("Chat-Id", randHexNoDash(16))
	clone.Header.Set("Session-Id", sessionID32(clone))
	clone.Header.Del("X-ModelHub-Session")
	clone.Header.Del("x-api-key")
	return t.base.RoundTrip(clone)
}

func randHexNoDash(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

// sessionID32：决定上游 Session-Id。
// DevEco 上游存在两条互相冲突的限制：
//  1. 同一 Session-Id 复用过多会被判 403 ModelServiceError（overloaded）；
//  2. 新建会话过密会被判 403 UserSessionLimitExceeded（New session request rate exceeded）。
//
// 每次请求都随机会把一条 turn 内的多次请求（工具循环/重试）全部算作新会话，几轮就撞上
// 限制 2，表现为 Codex 桌面版 turn 中途“突然暂停”。
// 因此按时间窗轮换：同一窗口内复用同一 Session-Id（降低新会话创建率），窗口到期后换新
// （规避限制 1）。窗口长度由 MODELHUB_SESSION_TTL（秒，默认 300）控制；请求头
// X-ModelHub-Session 可显式指定锚点，便于按客户端会话区分。
func sessionID32(req *http.Request) string {
	ttl := 300
	if v := strings.TrimSpace(os.Getenv("MODELHUB_SESSION_TTL")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ttl = n
		}
	}
	anchor := strings.TrimSpace(req.Header.Get("X-ModelHub-Session"))
	if anchor == "" {
		anchor = "modelhub"
	}
	window := time.Now().Unix() / int64(ttl)
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d", anchor, window)))
	return hex.EncodeToString(sum[:16])
}

// DevecoGateWait 对发往 DevEco MaaS 的请求做全局节流。
// 实测该上游按账号做固定窗口限流：连续 5 次请求后即返回 403
// UserSessionLimitExceeded（New session request rate exceeded），约 50 秒后恢复，
// 恢复速度约每 10 秒 1 次。Codex 一条 turn 内工具循环会连续发多次请求，一旦撞上
// 限流，整条 turn 以 response.failed 结束，桌面版表现为“跑到一半突然暂停”。
// 这里改为在网关侧排队平滑发送，用变慢换不断流。间隔由 MODELHUB_DEVECO_INTERVAL
// （秒，默认 12）控制，设为 0 可关闭节流。
var devecoGate struct {
	mu   sync.Mutex
	next time.Time
}

func devecoInterval() time.Duration {
	if v := strings.TrimSpace(os.Getenv("MODELHUB_DEVECO_INTERVAL")); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil {
			if f <= 0 {
				return 0
			}
			return time.Duration(f * float64(time.Second))
		}
	}
	return 12 * time.Second
}

func DevecoGateWait(ctx context.Context) error {
	iv := devecoInterval()
	if iv <= 0 {
		return nil
	}
	devecoGate.mu.Lock()
	now := time.Now()
	if devecoGate.next.Before(now) {
		devecoGate.next = now
	}
	at := devecoGate.next
	devecoGate.next = at.Add(iv)
	devecoGate.mu.Unlock()
	d := time.Until(at)
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func DevecoHTTPClient(proxy string, timeout time.Duration) *http.Client {
	tr := &http.Transport{}
	if p := strings.TrimSpace(proxy); p != "" {
		if pu, err := url.Parse(p); err == nil {
			tr.Proxy = http.ProxyURL(pu)
		}
	}
	return &http.Client{
		Transport: &devecoTransport{base: tr, proxy: proxy},
		Timeout:   0,
	}
}

// ---------------- 模型目录 ----------------

type DevecoModelInfo struct {
	ID            string
	ThinkingMode  string
	ContextWindow int
	MaxOutput     int
	ToolCallMode  string
}

type DevecoCatalog struct {
	Version int
	Models  []DevecoModelInfo
	Exposed []DevecoModelInfo
	Blocked []string
}

func DevecoModels(ctx context.Context, proxy string) (*DevecoCatalog, error) {
	client := DevecoHTTPClient(proxy, 30*time.Second)
	tok, err := DevecoAccessToken(ctx, proxy)
	if err != nil {
		return nil, err
	}
	u := DevecoCatalogURL + "?localVersion=0&pluginVersion=" + url.QueryEscape("CLI."+devecoCLIVersion)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("authorization", "Bearer "+tok)
	req.Header.Set("accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("拉取 DevEco 模型目录失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("拉取 DevEco 模型目录失败: HTTP %d %s", resp.StatusCode, snippet(body))
	}
	return devecoParseCatalog(body)
}

func devecoParseCatalog(body []byte) (*DevecoCatalog, error) {
	var raw struct {
		Code int `json:"code"`
		Body struct {
			Version     int `json:"version"`
			InnerModels []struct {
				Protocol     string `json:"protocol"`
				GroupName    string `json:"group_name"`
				ModelConfigs []struct {
					ModelID         string          `json:"model_id"`
					ThinkingMode    string          `json:"thinking_mode"`
					InputModalities []string        `json:"input_modalities"`
					ContextWindow   int             `json:"context_window"`
					Output          json.RawMessage `json:"output"`
					ToolCallMode    string          `json:"tool_call_mode"`
				} `json:"model_configs"`
				TaskDefaultModelMap map[string]any `json:"task_default_model_map"`
			} `json:"inner_models"`
		} `json:"body"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("模型目录解析失败: %w (%s)", err, snippet(body))
	}
	out := &DevecoCatalog{Version: raw.Body.Version}
	seen := map[string]bool{}
	blocked := map[string]bool{}
	for _, g := range raw.Body.InnerModels {
		if v, ok := g.TaskDefaultModelMap["blacklist"].(string); ok {
			for _, id := range strings.Split(v, ",") {
				if id = strings.TrimSpace(id); id != "" {
					out.Blocked = append(out.Blocked, id)
					blocked[id] = true
				}
			}
		}
		for _, c := range g.ModelConfigs {
			id := strings.TrimSpace(c.ModelID)
			if id == "" || seen[id] {
				continue
			}
			seen[id] = true
			out.Models = append(out.Models, DevecoModelInfo{
				ID:            id,
				ThinkingMode:  c.ThinkingMode,
				ContextWindow: c.ContextWindow,
				MaxOutput:     parseIntish(c.Output),
				ToolCallMode:  c.ToolCallMode,
			})
		}
	}
	for _, m := range out.Models {
		if !blocked[m.ID] {
			out.Exposed = append(out.Exposed, m)
		}
	}
	return out, nil
}

func parseIntish(raw json.RawMessage) int {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0
	}
	var n int
	if json.Unmarshal(raw, &n) == nil {
		return n
	}
	var f float64
	if json.Unmarshal(raw, &f) == nil {
		return int(f)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		var v int
		if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &v); err == nil {
			return v
		}
	}
	return 0
}
