package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// versionSuffixRe 识别基址末尾的版本段，例如 /v1、/v2、/v4、/v1beta。
// 智谱（.../api/paas/v4）、z.ai（.../api/paas/v4）的 OpenAI 兼容端点直接挂在版本段下，
// 旧逻辑只认 /v1，会把地址拼成 /v4/v1/chat/completions，被上游 404 拒绝。
var versionSuffixRe = regexp.MustCompile(`/v[0-9]+[a-z0-9]*$`)

// endpointURL 在基址上拼端点名：基址已带版本段时直接追加，未带版本段才补 /v1。
func endpointURL(t *Target, ep string) string {
	base := strings.TrimRight(t.BaseURL, "/")
	if strings.HasSuffix(base, "/"+ep) {
		return base
	}
	// DevEco MaaS 基址已带版本段（.../maas/v2），直接接端点
	if t.Kind == "deveco" || versionSuffixRe.MatchString(strings.ToLower(base)) {
		return base + "/" + ep
	}
	return base + "/v1/" + ep
}

// chatURL 拼出上游的 chat completions 地址。
func chatURL(t *Target) string { return endpointURL(t, "chat/completions") }

// modelsURL 拼出上游的模型清单地址。
func modelsURL(t *Target) string { return endpointURL(t, "models") }

// targetClient 按上游类型选择 HTTP 客户端。
func targetClient(t *Target) *http.Client {
	if t.Kind == "deveco" {
		return DevecoHTTPClient(t.Proxy, 0)
	}
	if strings.TrimSpace(t.Proxy) == "" {
		return &http.Client{Timeout: 0}
	}
	pu, err := url.Parse(t.Proxy)
	if err != nil {
		return &http.Client{}
	}
	return &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
}

// setAuth 给上游请求加鉴权头。DevEco 由 transport 注入，这里不设。
func setAuth(h http.Header, t *Target) {
	if t.Kind == "deveco" {
		return
	}
	if t.APIKey != "" {
		h.Set("authorization", "Bearer "+t.APIKey)
	}
	for k, v := range t.Headers {
		h.Set(k, v)
	}
}

// refreshMu 串行化同一上游的模型刷新，避免并发重复请求。
var refreshMu = make(chan struct{}, 4)

// RefreshModels 拉取某个上游的模型清单。
func RefreshModels(ctx context.Context, t *Target) error {
	refreshMu <- struct{}{}
	defer func() { <-refreshMu }()

	if t.Kind == "deveco" {
		cat, err := DevecoModels(ctx, t.Proxy)
		if err != nil {
			markTargetError(t.ID, err.Error())
			return err
		}
		out := make([]ModelInfo, 0, len(cat.Exposed))
		for _, m := range cat.Exposed {
			out = append(out, ModelInfo{
				ID:            m.ID,
				ContextWindow: m.ContextWindow,
				MaxOutput:     m.MaxOutput,
				Thinking:      m.ThinkingMode,
				ToolCall:      m.ToolCallMode,
			})
		}
		setTargetModels(t.ID, out)
		markTargetOK(t.ID)
		return saveConfig()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, modelsURL(t), nil)
	if err != nil {
		return err
	}
	setAuth(req.Header, t)
	resp, err := targetClient(t).Do(req)
	if err != nil {
		markTargetError(t.ID, err.Error())
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode != http.StatusOK {
		e := fmt.Errorf("HTTP %d %s", resp.StatusCode, snippet(body))
		markTargetError(t.ID, e.Error())
		return e
	}
	var out struct {
		Data []struct {
			ID            string `json:"id"`
			ContextWindow int    `json:"context_window"`
		} `json:"data"`
		Models []struct {
			ID string `json:"id"`
		} `json:"models"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		e := fmt.Errorf("模型列表解析失败: %w", err)
		markTargetError(t.ID, e.Error())
		return e
	}
	var models []ModelInfo
	for _, d := range out.Data {
		if strings.TrimSpace(d.ID) == "" {
			continue
		}
		models = append(models, ModelInfo{ID: d.ID, ContextWindow: d.ContextWindow})
	}
	for _, d := range out.Models {
		if strings.TrimSpace(d.ID) == "" {
			continue
		}
		models = append(models, ModelInfo{ID: d.ID})
	}
	if len(models) == 0 {
		e := fmt.Errorf("上游返回了 0 个模型")
		markTargetError(t.ID, e.Error())
		return e
	}
	setTargetModels(t.ID, models)
	markTargetOK(t.ID)
	return saveConfig()
}

// handleModels 返回聚合后的模型清单：既给 target/model，也给裸 model 名。
func handleModels(w http.ResponseWriter, r *http.Request) {
	type item struct {
		ID            string `json:"id"`
		Object        string `json:"object"`
		OwnedBy       string `json:"owned_by"`
		ContextWindow int    `json:"context_window,omitempty"`
		MaxOutput     int    `json:"max_output,omitempty"`
	}
	flat := flattenModels()
	data := make([]item, 0, len(flat)*2)
	for _, f := range flat {
		data = append(data, item{
			ID: f.Public, Object: "model", OwnedBy: f.TargetID,
			ContextWindow: f.Model.ContextWindow, MaxOutput: f.Model.MaxOutput,
		})
	}
	for _, f := range flat {
		data = append(data, item{
			ID: f.Model.ID, Object: "model", OwnedBy: f.TargetID,
			ContextWindow: f.Model.ContextWindow, MaxOutput: f.Model.MaxOutput,
		})
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

// handleChat 把请求转发到解析出的上游，流式原样透传。
func handleChat(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if err != nil {
		writeErr(w, 400, "读取请求体失败: "+err.Error())
		return
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		writeErr(w, 400, "请求体不是合法 JSON: "+err.Error())
		return
	}
	var reqModel string
	if m, ok := body["model"]; ok {
		_ = json.Unmarshal(m, &reqModel)
	}
	wantStream := false
	if s, ok := body["stream"]; ok {
		_ = json.Unmarshal(s, &wantStream)
	}
	targetID, upstream, ok := resolveModel(reqModel)
	if !ok {
		writeErr(w, 404, "没有可用上游能处理模型 "+reqModel+"（先在面板里启用上游并刷新模型）")
		return
	}
	t := findTargetMu(targetID)
	if t == nil {
		writeErr(w, 500, "上游 "+targetID+" 已不存在")
		return
	}

	// 只替换 model 字段，其余原样透传，避免丢字段。
	nb, _ := json.Marshal(upstream)
	body["model"] = nb
	// 同一原因：deveco 上游只处理流式，body 里的 stream 必须为 true。
	if t.Kind == "deveco" {
		body["stream"] = json.RawMessage("true")
	}
	out, err := json.Marshal(body)
	if err != nil {
		writeErr(w, 500, "重编码请求失败: "+err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL(t), strings.NewReader(string(out)))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	req.Header.Set("content-type", "application/json")
	// DevEco MaaS 只接受流式请求：非流式（stream=false）会被上游直接 400 拒绝
	// （文案是 "Please switch models"）。因此对 deveco 一律向上游要流式流，
	// 客户端要非流式时由网关聚合后再整包返回。
	upstreamStream := wantStream
	if t.Kind == "deveco" {
		upstreamStream = true
	}
	if upstreamStream {
		req.Header.Set("accept", "text/event-stream")
	} else {
		req.Header.Set("accept", "application/json")
	}
	setAuth(req.Header, t)

	start := time.Now()
	resp, err := targetClient(t).Do(req)
	if err != nil {
		markTargetError(t.ID, err.Error())
		recordUsage(t.ID, upstream, false, false, time.Since(start), 0, 0)
		writeErr(w, 502, "上游请求失败: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		markTargetError(t.ID, fmt.Sprintf("HTTP %d", resp.StatusCode))
		recordUsage(t.ID, upstream, false, false, time.Since(start), 0, 0)
		w.Header().Set("content-type", "application/json; charset=utf-8")
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
		return
	}

	ct := resp.Header.Get("content-type")
	isSSE := strings.Contains(ct, "text/event-stream")

	// 客户端要流式：原样透传上游的 SSE。先探首块，若上游直接抛错误事件，
	// 就以 502 明确告知，而不是吐一段看起来"成功"的空流。
	if wantStream && isSSE {
		buf := make([]byte, 32*1024)
		n, rerr := resp.Body.Read(buf)
		probe := make([]byte, 0, 4096)
		if n > 0 {
			probe = append(probe, buf[:n]...)
		}
		if msg := sseErrMessage(probe); msg != "" {
			markTargetError(t.ID, msg)
			recordUsage(t.ID, upstream, false, true, time.Since(start), 0, 0)
			writeErr(w, 502, "上游返回错误: "+msg)
			return
		}
		w.Header().Set("content-type", "text/event-stream; charset=utf-8")
		w.Header().Set("cache-control", "no-cache")
		w.Header().Set("x-accel-buffering", "no")
		w.WriteHeader(200)
		fl, _ := w.(http.Flusher)
		if len(probe) > 0 {
			if _, werr := w.Write(probe); werr != nil {
				recordUsage(t.ID, upstream, false, true, time.Since(start), 0, 0)
				return
			}
			if fl != nil {
				fl.Flush()
			}
		}
		for rerr == nil {
			n, rerr = resp.Body.Read(buf)
			if n > 0 {
				if len(probe) < 2048 {
					probe = append(probe, buf[:n]...)
				}
				if _, werr := w.Write(buf[:n]); werr != nil {
					break
				}
				if fl != nil {
					fl.Flush()
				}
			}
		}
		// 上游常在流里抛错误事件，别把这种算成功。
		if msg := sseErrMessage(probe); msg != "" && !strings.Contains(string(probe), "finish_reason") {
			markTargetError(t.ID, msg)
			recordUsage(t.ID, upstream, false, true, time.Since(start), 0, 0)
			return
		}
		recordUsage(t.ID, upstream, true, true, time.Since(start), 0, 0)
		return
	}

	// 客户端要非流式、但上游只给 SSE（DevEco 就是这种）：聚合成整包 JSON。
	if isSSE {
		agg := aggregateSSE(resp.Body)
		if agg.Err != "" {
			markTargetError(t.ID, agg.Err)
			recordUsage(t.ID, upstream, false, false, time.Since(start), 0, 0)
			writeErr(w, 502, "上游返回错误: "+agg.Err)
			return
		}
		if agg.Text == "" && agg.Reasoning == "" && agg.Finish == "" && len(agg.ToolCalls) == 0 {
			markTargetError(t.ID, "上游返回空内容")
			recordUsage(t.ID, upstream, false, false, time.Since(start), 0, 0)
			writeErr(w, 502, "上游返回空内容，通常是模型服务限流或过载，请稍后重试")
			return
		}
		markTargetOK(t.ID)
		recordUsage(t.ID, upstream, true, false, time.Since(start), int64(agg.PromptTokens), int64(agg.CompletionTokens))
		msg := map[string]any{"role": "assistant", "content": agg.Text}
		if agg.Reasoning != "" {
			msg["reasoning_content"] = agg.Reasoning
		}
		if len(agg.ToolCalls) > 0 {
			msg["tool_calls"] = agg.ToolCalls
		}
		finish := agg.Finish
		if finish == "" {
			if len(agg.ToolCalls) > 0 {
				finish = "tool_calls"
			} else {
				finish = "stop"
			}
		}
		writeJSON(w, 200, map[string]any{
			"id":      "chatcmpl-hub-" + randHex(10),
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   reqModel,
			"choices": []map[string]any{{
				"index":         0,
				"message":       msg,
				"finish_reason": finish,
			}},
			"usage": map[string]any{
				"prompt_tokens":     agg.PromptTokens,
				"completion_tokens": agg.CompletionTokens,
				"total_tokens":      agg.PromptTokens + agg.CompletionTokens,
			},
		})
		return
	}

	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	markTargetOK(t.ID)
	var parsed struct {
		Usage struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
		} `json:"usage"`
	}
	_ = json.Unmarshal(b, &parsed)
	recordUsage(t.ID, upstream, true, false, time.Since(start), int64(parsed.Usage.PromptTokens), int64(parsed.Usage.CompletionTokens))
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.WriteHeader(200)
	_, _ = w.Write(b)
}

// aggToolCall 上游 tool_calls 增量（按 index 分片下发）。
type aggToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// aggResult SSE 聚合结果。
type aggResult struct {
	Text         string
	Reasoning    string
	Finish       string
	Model        string
	Err          string
	ToolCalls    []map[string]any
	PromptTokens     int
	CompletionTokens int
}

// aggChunk 兼容两种上游返回：SSE 增量块（delta）与一次性 JSON（message）。
type aggChunk struct {
	Model   string `json:"model"`
	Choices []struct {
		Delta struct {
			Content          string        `json:"content"`
			ReasoningContent string        `json:"reasoning_content"`
			ToolCalls        []aggToolCall `json:"tool_calls"`
		} `json:"delta"`
		Message struct {
			Content          string        `json:"content"`
			ReasoningContent string        `json:"reasoning_content"`
			ToolCalls        []aggToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// aggregateSSE 把上游响应拼成一次性文本：SSE 逐行聚合；整段普通 JSON 也能解析。
func aggregateSSE(rd io.Reader) aggResult {
	var out aggResult
	var raw strings.Builder
	// 工具调用按 index 累积，name/arguments 都可能被切成多片。
	type callSlot struct {
		id, name string
		args     strings.Builder
	}
	slots := map[int]*callSlot{}
	var order []int
	addCalls := func(tcs []aggToolCall) {
		for _, tc := range tcs {
			idx := tc.Index
			s, ok := slots[idx]
			if !ok {
				s = &callSlot{}
				slots[idx] = s
				order = append(order, idx)
			}
			if tc.ID != "" && s.id == "" {
				s.id = tc.ID
			}
			if tc.Function.Name != "" && s.name == "" {
				s.name = tc.Function.Name
			}
			if tc.Function.Arguments != "" {
				s.args.WriteString(tc.Function.Arguments)
			}
		}
	}
	consume := func(chunk aggChunk) {
		if chunk.Model != "" {
			out.Model = chunk.Model
		}
		for _, ch := range chunk.Choices {
			out.Text += ch.Delta.Content
			out.Reasoning += ch.Delta.ReasoningContent
			if ch.Delta.Content == "" && ch.Message.Content != "" {
				out.Text += ch.Message.Content
			}
			if ch.Delta.ReasoningContent == "" && ch.Message.ReasoningContent != "" {
				out.Reasoning += ch.Message.ReasoningContent
			}
			addCalls(ch.Delta.ToolCalls)
			addCalls(ch.Message.ToolCalls)
			if ch.FinishReason != "" {
				out.Finish = ch.FinishReason
			}
		}
		if chunk.Usage.PromptTokens > 0 {
			out.PromptTokens = chunk.Usage.PromptTokens
		}
		if chunk.Usage.CompletionTokens > 0 {
			out.CompletionTokens = chunk.Usage.CompletionTokens
		}
	}
	sc := bufio.NewScanner(rd)
	sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			if line != "" && raw.Len() < 8<<20 {
				raw.WriteString(line)
			}
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		if msg := sseErrMessage([]byte(payload)); msg != "" {
			out.Err = msg
			continue
		}
		var chunk aggChunk
		if json.Unmarshal([]byte(payload), &chunk) != nil {
			continue
		}
		consume(chunk)
	}
	// 上游直接返回普通 JSON（非 SSE）时，整段解析一次。
	if out.Text == "" && out.Reasoning == "" && len(order) == 0 && raw.Len() > 0 {
		if msg := sseErrMessage([]byte(raw.String())); msg != "" {
			out.Err = msg
		} else {
			var whole aggChunk
			if json.Unmarshal([]byte(raw.String()), &whole) == nil {
				consume(whole)
			}
		}
	}
	for _, idx := range order {
		s := slots[idx]
		if s.name == "" {
			continue
		}
		id := s.id
		if id == "" {
			id = "call_" + randHex(8)
		}
		out.ToolCalls = append(out.ToolCalls, map[string]any{
			"id":   id,
			"type": "function",
			"function": map[string]any{
				"name":      s.name,
				"arguments": s.args.String(),
			},
		})
	}
	return out
}

// sseErrMessage 从上游一段原始输出里提取错误信息（SSE error 事件或普通 JSON error）。
// 只认带 error 字段的片段，正常增量块不会命中。
func sseErrMessage(b []byte) string {
	if len(b) == 0 || !strings.Contains(string(b), `"error"`) {
		return ""
	}
	for _, line := range strings.Split(string(b), "\n") {
		s := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "data:"))
		if !strings.HasPrefix(s, "{") || !strings.Contains(s, `"error"`) {
			continue
		}
		var eb struct {
			Error struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Code    any    `json:"code"`
			} `json:"error"`
		}
		if json.Unmarshal([]byte(s), &eb) != nil {
			continue
		}
		msg := eb.Error.Message
		if msg == "" {
			msg = eb.Error.Type
		}
		if msg == "" {
			continue
		}
		if eb.Error.Code != nil {
			msg = fmt.Sprintf("%s（code=%v）", msg, eb.Error.Code)
		}
		return msg
	}
	return ""
}

// writeJSON 统一 JSON 响应。
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("content-type", "application/json; charset=utf-8")
	w.WriteHeader(code)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// writeErr 统一错误响应，结构与 OpenAI 一致。
func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{
		"error": map[string]any{"message": msg, "type": "modelhub_error", "code": code},
	})
}
