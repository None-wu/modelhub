package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 本文件实现 OpenAI Responses API 兼容层（Codex 桌面版 / CLI 走这个协议）。
// 做法：把 Responses 请求翻译成内部 chat/completions 调上游，再把结果包装回
// Responses 的事件流（SSE）或一次性 JSON。只覆盖文本 + 函数调用（工具）两类输出。

// resTool 兼容三种工具写法：顶层 function、namespace 包裹的工具集合、custom（带 grammar 的自由文本工具）。
// Codex 桌面版下发的就是 namespace 集合（functions / clock / collaboration / mcp__xxx），
// 若只认顶层 function，会把它所有工具全部过滤掉，模型自然"不能调用工具"。
type resTool struct {
	Type        string          `json:"type"`
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
	Format      json.RawMessage `json:"format"`
	Tools       []resTool       `json:"tools"`
	Function    *struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

// toolRoute 记录"扁平化后的上游工具名"到 Responses (namespace, name) 的映射，
// 用于把上游返回的 tool_call 还原成桌面版认识的 function_call / custom_tool_call。
type toolRoute struct {
	Namespace string
	Name      string
	Custom    bool
}

const nsSep = "__"

// qualifyName 把 namespace + 工具名拼成上游能接受的扁平函数名（只含字母数字下划线）。
func qualifyName(ns, name string) string {
	if ns == "" {
		return name
	}
	return ns + nsSep + name
}

// customToolSchema 给 custom（自由文本 + grammar）工具套一层 JSON 参数壳。
// 上游 chat 协议只认 JSON schema，拿不到 grammar，就用 {"code": string} 承载原始源码。
func customToolSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"code": map[string]any{
				"type":        "string",
				"description": "原始源码文本：直接放要执行的完整代码，不要包成 JSON、不要加引号或代码围栏。",
			},
		},
		"required": []any{"code"},
	}
}

// clampDesc 限制单个工具描述长度，避免超长说明（custom exec 的描述上万字）撑爆上游上下文。
func clampDesc(s string) string {
	const maxRunes = 6000
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes]) + "\n...(描述已截断)"
}

type resInputItem struct {
	Type      string          `json:"type"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Name      string          `json:"name"`
	Namespace string          `json:"namespace"`
	Arguments string          `json:"arguments"`
	Input     json.RawMessage `json:"input"`
	CallID    string          `json:"call_id"`
	Output    json.RawMessage `json:"output"`
	Tools     []resTool       `json:"tools"`
}

type resRequest struct {
	Model           string          `json:"model"`
	Instructions    string          `json:"instructions"`
	Input           json.RawMessage `json:"input"`
	Stream          bool            `json:"stream"`
	MaxOutputTokens int             `json:"max_output_tokens"`
	Temperature     *float64        `json:"temperature"`
	TopP            *float64        `json:"top_p"`
	Tools           []resTool       `json:"tools"`
	ToolChoice      json.RawMessage `json:"tool_choice"`
	ParallelTool    *bool           `json:"parallel_tool_calls"`
}

// resText 从 Responses 的 content 里抽出纯文本与图片地址。
func resText(raw json.RawMessage) (string, []string) {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return "", nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, nil
	}
	var parts []struct {
		Type     string          `json:"type"`
		Text     string          `json:"text"`
		ImageURL json.RawMessage `json:"image_url"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return t, nil
	}
	var b strings.Builder
	var imgs []string
	for _, p := range parts {
		switch p.Type {
		case "input_text", "output_text", "text", "summary_text", "":
			b.WriteString(p.Text)
		case "input_image", "image_url":
			if u := jsonURL(p.ImageURL); u != "" {
				imgs = append(imgs, u)
			}
		}
	}
	return b.String(), imgs
}

// jsonURL 兼容 image_url 是字符串或 {url:...} 两种写法。
func jsonURL(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		URL string `json:"url"`
	}
	if json.Unmarshal(raw, &o) == nil {
		return o.URL
	}
	return ""
}

// addToolCall 把一条 tool_call 并到最近一条 assistant 消息上。
func addToolCall(msgs []map[string]any, tc map[string]any) []map[string]any {
	if n := len(msgs); n > 0 && msgs[n-1]["role"] == "assistant" {
		cur, _ := msgs[n-1]["tool_calls"].([]any)
		msgs[n-1]["tool_calls"] = append(cur, tc)
		return msgs
	}
	return append(msgs, map[string]any{
		"role":       "assistant",
		"content":    "",
		"tool_calls": []any{tc},
	})
}

// collectInputTools 兼容桌面版把工具放进 input 的写法。
// Codex 桌面版部分版本不把工具放在顶层 tools，而是作为 type=additional_tools 的
// input item 下发（其 tools 里是 namespace 集合）。若只读顶层 tools，上游一个工具都
// 收不到，模型只能输出纯文本，表现为"只回一句话就结束、从不调用工具"。
func collectInputTools(in *resRequest) {
	raw := strings.TrimSpace(string(in.Input))
	if raw == "" || raw == "null" || !strings.Contains(raw, "additional_tools") {
		return
	}
	var items []struct {
		Type  string    `json:"type"`
		Tools []resTool `json:"tools"`
	}
	if json.Unmarshal(in.Input, &items) != nil {
		return
	}
	for _, it := range items {
		if it.Type == "additional_tools" && len(it.Tools) > 0 {
			in.Tools = append(in.Tools, it.Tools...)
		}
	}
}

// loopMinRepeat 连续多少次"同参数 + 空输出"的工具调用算作空转。
func loopMinRepeat() int {
	if v := strings.TrimSpace(os.Getenv("MODELHUB_LOOP_MIN_REPEAT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 2 {
			return n
		}
	}
	return 5
}

// loopBreakDisabled 置 MODELHUB_LOOP_BREAK=off 可关闭空转熔断。
func loopBreakDisabled() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("MODELHUB_LOOP_BREAK")), "off")
}

// dropNoiseKeys 丢掉工具参数里只影响展示、不影响行为的字段（title 等）。
// 客户端每轮给同样的空调用换一个标题，参数原文因此永不相等，必须先归一化。
func dropNoiseKeys(v any) {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			if k == "title" || k == "description" {
				delete(t, k)
				continue
			}
			dropNoiseKeys(child)
		}
	case []any:
		for _, it := range t {
			dropNoiseKeys(it)
		}
	}
}

func normalizeToolArgs(raw string) string {
	var v any
	if json.Unmarshal([]byte(raw), &v) != nil {
		return strings.Join(strings.Fields(raw), "")
	}
	dropNoiseKeys(v)
	b, err := json.Marshal(v)
	if err != nil {
		return strings.Join(strings.Fields(raw), "")
	}
	return strings.Join(strings.Fields(string(b)), "")
}

// emptyToolOutput 判断一次工具调用的输出是否"没有任何实质内容"，
// 例如 node_repl 空执行只有 "Wall time: 0.02 seconds\nOutput:"。
func emptyToolOutput(s string) bool {
	compact := strings.Join(strings.Fields(s), "")
	return len([]rune(compact)) < 40
}

// detectToolLoop 从 chat 历史尾部统计连续同签名的空调用次数。
// 返回次数与被重复的工具名。hit < loopMinRepeat() 表示正常。
func detectToolLoop(msgs []map[string]any) (int, string) {
	outs := map[string]string{}
	for _, m := range msgs {
		if m["role"] != "tool" {
			continue
		}
		id, _ := m["tool_call_id"].(string)
		s, _ := m["content"].(string)
		outs[id] = s
	}
	type call struct{ sig, out string }
	callsOf := func(m map[string]any) ([]call, bool) {
		raw, ok := m["tool_calls"].([]any)
		if !ok || len(raw) == 0 {
			return nil, false
		}
		var out []call
		for _, item := range raw {
			tc, _ := item.(map[string]any)
			if tc == nil {
				continue
			}
			id, _ := tc["id"].(string)
			fn, _ := tc["function"].(map[string]any)
			name, _ := fn["name"].(string)
			args, _ := fn["arguments"].(string)
			out = append(out, call{sig: name + "|" + normalizeToolArgs(args), out: outs[id]})
		}
		return out, true
	}
	// 只统计紧贴历史末尾的那一段连续工具循环。若中间被用户消息或纯文本回复
	// 打断，说明已经是新一轮对话，旧历史里的空调用不能再触发熔断，
	// 否则该会话会被永久禁掉工具、退化成只会说话不干活。
	var blocks [][]call
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i]["role"] == "tool" {
			continue
		}
		calls, ok := callsOf(msgs[i])
		if !ok {
			break
		}
		blocks = append(blocks, calls)
	}
	var seq []call
	for i := len(blocks) - 1; i >= 0; i-- {
		seq = append(seq, blocks[i]...)
	}
	cnt, last := 0, ""
	for i := len(seq) - 1; i >= 0; i-- {
		if !emptyToolOutput(seq[i].out) {
			break
		}
		if cnt == 0 {
			cnt, last = 1, seq[i].sig
			continue
		}
		if seq[i].sig != last {
			break
		}
		cnt++
	}
	name := last
	if idx := strings.Index(last, "|"); idx > 0 {
		name = last[:idx]
	}
	return cnt, name
}

// resContentText 从 message content 里取出首段非空文本，兼容 string 与分片数组两种写法。
func resContentText(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	var str string
	if json.Unmarshal(raw, &str) == nil {
		return str
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil {
		for _, p := range parts {
			if strings.TrimSpace(p.Text) != "" {
				return p.Text
			}
		}
	}
	return ""
}

// responsesSessionKey 为上游派生稳定的会话标识。Codex 的请求体里没有 session 字段，
// 只能拿"首条用户消息"当锚点：同一对话的多轮请求锚点不变，就能复用同一个上游
// Session-Id；否则每次请求都被上游当成新会话，很快撞上 "New session request rate
// exceeded" 限流，客户端表现为响应失败 / 反复断连。
func responsesSessionKey(in *resRequest) string {
	anchor := ""
	var items []resInputItem
	if json.Unmarshal(in.Input, &items) == nil {
		for _, it := range items {
			if it.Type != "" && it.Type != "message" {
				continue
			}
			if it.Role != "user" {
				continue
			}
			if t := resContentText(it.Content); strings.TrimSpace(t) != "" {
				anchor = t
				break
			}
		}
	}
	if anchor == "" {
		anchor = in.Instructions
	}
	if strings.TrimSpace(anchor) == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("modelhub-session|" + anchor))
	return hex.EncodeToString(sum[:16])
}

// responsesMessages 把 Responses 的 instructions + input 转成 chat messages。
func responsesMessages(in *resRequest) []map[string]any {
	var msgs []map[string]any
	if s := strings.TrimSpace(in.Instructions); s != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": s})
	}
	raw := strings.TrimSpace(string(in.Input))
	if raw == "" || raw == "null" {
		return msgs
	}
	var single string
	if json.Unmarshal(in.Input, &single) == nil {
		return append(msgs, map[string]any{"role": "user", "content": single})
	}
	var items []resInputItem
	if err := json.Unmarshal(in.Input, &items); err != nil {
		return append(msgs, map[string]any{"role": "user", "content": raw})
	}
	for _, it := range items {
		switch it.Type {
		case "", "message":
			role := "user"
			switch it.Role {
			case "assistant":
				role = "assistant"
			case "system", "developer":
				role = "system"
			}
			text, imgs := resText(it.Content)
			if len(imgs) == 0 {
				if strings.TrimSpace(text) == "" {
					continue
				}
				msgs = append(msgs, map[string]any{"role": role, "content": text})
				continue
			}
			parts := []any{}
			if text != "" {
				parts = append(parts, map[string]any{"type": "text", "text": text})
			}
			for _, u := range imgs {
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": u}})
			}
			msgs = append(msgs, map[string]any{"role": role, "content": parts})
		case "function_call":
			callID := it.CallID
			if callID == "" {
				callID = "call_" + randHex(8)
			}
			msgs = addToolCall(msgs, map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      qualifyName(it.Namespace, it.Name),
					"arguments": it.Arguments,
				},
			})
		case "custom_tool_call":
			// 桌面版把 custom 工具（functions.exec）的调用以原始文本 input 回传，
			// 这里塞回 {"code": ...} 壳，和出站时的参数结构保持一致。
			callID := it.CallID
			if callID == "" {
				callID = "call_" + randHex(8)
			}
			raw := strings.TrimSpace(string(it.Input))
			var text string
			if json.Unmarshal(it.Input, &text) != nil {
				text = raw
			}
			args, _ := json.Marshal(map[string]any{"code": text})
			msgs = addToolCall(msgs, map[string]any{
				"id":   callID,
				"type": "function",
				"function": map[string]any{
					"name":      qualifyName(it.Namespace, it.Name),
					"arguments": string(args),
				},
			})
		case "function_call_output", "custom_tool_call_output":
			out, _ := resText(it.Output)
			msgs = append(msgs, map[string]any{
				"role":         "tool",
				"tool_call_id": it.CallID,
				"content":      out,
			})
		default:
			// reasoning / item_reference / web_search_call 等：上游 chat 协议无法表达，忽略。
		}
	}
	return msgs
}

// responsesTools 把 Responses 的工具定义（含 namespace 集合）摊平成 chat 的 function 列表，
// 同时返回 toolRoute 反查表，供输出时还原命名空间。
func responsesTools(in *resRequest) ([]map[string]any, map[string]toolRoute) {
	out := make([]map[string]any, 0, len(in.Tools))
	routes := map[string]toolRoute{}

	add := func(ns, name, desc string, params json.RawMessage, custom bool) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		flat := qualifyName(ns, name)
		var schema any = map[string]any{"type": "object", "properties": map[string]any{}}
		if custom {
			schema = customToolSchema()
		} else if len(params) > 0 {
			var parsed any
			if json.Unmarshal(params, &parsed) == nil && parsed != nil {
				schema = parsed
			}
		}
		out = append(out, map[string]any{
			"type": "function",
			"function": map[string]any{
				"name":        flat,
				"description": clampDesc(desc),
				"parameters":  schema,
			},
		})
		routes[flat] = toolRoute{Namespace: ns, Name: name, Custom: custom}
	}

	for _, t := range in.Tools {
		switch t.Type {
		case "namespace":
			ns := strings.TrimSpace(t.Name)
			if ns == "" {
				continue
			}
			for _, st := range t.Tools {
				name, desc, params := st.Name, st.Description, st.Parameters
				if st.Function != nil {
					if name == "" {
						name = st.Function.Name
					}
					if desc == "" {
						desc = st.Function.Description
					}
					if len(params) == 0 {
						params = st.Function.Parameters
					}
				}
				switch st.Type {
				case "", "function":
					add(ns, name, desc, params, false)
				case "custom":
					add(ns, name, desc, nil, true)
				}
			}
		case "", "function":
			name, desc, params := t.Name, t.Description, t.Parameters
			if t.Function != nil {
				if name == "" {
					name = t.Function.Name
				}
				if desc == "" {
					desc = t.Function.Description
				}
				if len(params) == 0 {
					params = t.Function.Parameters
				}
			}
			add("", name, desc, params, false)
		case "custom":
			add("", t.Name, t.Description, nil, true)
		default:
			continue // web_search / local_shell 这类托管工具不转发
		}
	}
	return out, routes
}

// chatToolChoice 把 Responses 的 tool_choice 转成 chat 的写法。
func chatToolChoice(raw json.RawMessage) any {
	t := strings.TrimSpace(string(raw))
	if t == "" || t == "null" {
		return nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var o struct {
		Type      string `json:"type"`
		Name      string `json:"name"`
		Namespace string `json:"namespace"`
		Function  struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &o) != nil {
		return nil
	}
	name := o.Name
	if name == "" {
		name = o.Function.Name
	}
	if name == "" {
		return nil
	}
	return map[string]any{"type": "function", "function": map[string]any{"name": qualifyName(o.Namespace, name)}}
}

// ---------------- 输出组装 ----------------

type respCall struct {
	ItemID    string
	CallID    string
	Name      string
	Namespace string
	Custom    bool
	Args      strings.Builder
}

// respEmitter 负责把上游增量翻译成 Responses 事件（流式）或一次性响应对象。
type respEmitter struct {
	// mu 保护对客户端的写操作：缓冲期心跳 goroutine 与判定后的事件下发可能并发。
	mu sync.Mutex

	w       io.Writer
	fl      http.Flusher
	model   string
	id      string
	created int64

	textID      string
	textStarted bool
	text        strings.Builder

	calls     map[int]*respCall
	callOrder []int
	routes    map[string]toolRoute
	usageIn   int
	usageOut  int

	// pending 缓冲已生成但尚未写给客户端的事件，用于"先判定再决定是否重放"的场景。
	pending []respEvent
}

type respEvent struct {
	event string
	obj   map[string]any
}

func newRespEmitter(model string, w io.Writer, fl http.Flusher) *respEmitter {
	return &respEmitter{
		w: w, fl: fl, model: model,
		id:      "resp_" + randHex(12),
		created: time.Now().Unix(),
		textID:  "msg_" + randHex(12),
		calls:   map[int]*respCall{},
	}
}

func (e *respEmitter) emit(event string, obj map[string]any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.w == nil {
		e.pending = append(e.pending, respEvent{event: event, obj: obj})
		return
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", event, string(b))
	if e.fl != nil {
		e.fl.Flush()
	}
}

// attach 绑定客户端输出并补发此前缓冲的事件（流式场景在判定完成后再调用）。
func (e *respEmitter) attach(w io.Writer, fl http.Flusher) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.w, e.fl = w, fl
	pending := e.pending
	e.pending = nil
	for _, ev := range pending {
		b, err := json.Marshal(ev.obj)
		if err != nil {
			continue
		}
		_, _ = fmt.Fprintf(e.w, "event: %s\ndata: %s\n\n", ev.event, string(b))
	}
	if e.fl != nil {
		e.fl.Flush()
	}
}

// startKeepalive 在"上游生成中、事件仍在内层缓冲"的静默窗口里周期性写 SSE 注释行，
// 让连接持续有字节流动。否则整轮上游耗时（含 thinking）期间客户端收不到任何数据，
// Codex 会按空闲超时判定断线并重连。返回的 stop 必须在下发真实事件前调用。
func (e *respEmitter) startKeepalive(w io.Writer, fl http.Flusher, every time.Duration) func() {
	stopCh := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tk := time.NewTicker(every)
		defer tk.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-tk.C:
				e.mu.Lock()
				if e.w == nil {
					_, _ = fmt.Fprint(w, ": keepalive\n\n")
					if fl != nil {
						fl.Flush()
					}
				}
				e.mu.Unlock()
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(stopCh) })
		wg.Wait()
	}
}

// writeSSEFail 在流式连接已开始（响应头已发出）后报告上游失败，避免再写一次状态码。
func writeSSEFail(w io.Writer, fl http.Flusher, model, msg string) {
	id := "resp_" + randHex(12)
	created := time.Now().Unix()
	base := map[string]any{
		"id": id, "object": "response", "created_at": created, "model": model,
		"output": []any{},
	}
	send := func(event string, status string, withErr bool) {
		obj := make(map[string]any, len(base)+2)
		for k, v := range base {
			obj[k] = v
		}
		obj["status"] = status
		if withErr {
			obj["error"] = map[string]any{"code": "upstream_error", "message": msg}
		}
		b, err := json.Marshal(obj)
		if err != nil {
			return
		}
		_, _ = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, string(b))
		if fl != nil {
			fl.Flush()
		}
	}
	send("response.created", "in_progress", false)
	send("response.failed", "failed", true)
}

// responseObj 组装 Responses 的响应对象（不同 status 共用同一骨架）。
func (e *respEmitter) responseObj(status string, output []any) map[string]any {
	var usage any
	if status == "completed" {
		usage = map[string]any{
			"input_tokens":          e.usageIn,
			"input_tokens_details":  map[string]any{"cached_tokens": 0},
			"output_tokens":         e.usageOut,
			"output_tokens_details": map[string]any{"reasoning_tokens": 0},
			"total_tokens":          e.usageIn + e.usageOut,
		}
	}
	if output == nil {
		output = []any{}
	}
	return map[string]any{
		"id":                  e.id,
		"object":              "response",
		"created_at":          e.created,
		"status":              status,
		"model":               e.model,
		"output":              output,
		"parallel_tool_calls": true,
		"tool_choice":         "auto",
		"tools":               []any{},
		"instructions":        nil,
		"error":               nil,
		"incomplete_details":  nil,
		"metadata":            map[string]any{},
		"usage":               usage,
	}
}

func (e *respEmitter) textItem(status string) map[string]any {
	return map[string]any{
		"id":     e.textID,
		"type":   "message",
		"role":   "assistant",
		"status": status,
		"content": []any{map[string]any{
			"type":        "output_text",
			"text":        e.text.String(),
			"annotations": []any{},
		}},
	}
}

// callItem 组装单条工具调用项：custom 工具走 custom_tool_call（原始文本 input），
// 其余走 function_call（JSON arguments），两者都带 namespace 让桌面版能定位到工具。
func (e *respEmitter) callItem(c *respCall, status string) map[string]any {
	if c.Custom {
		item := map[string]any{
			"id":      c.ItemID,
			"type":    "custom_tool_call",
			"status":  status,
			"call_id": c.CallID,
			"name":    c.Name,
			"input":   customInput(c.Args.String()),
		}
		if c.Namespace != "" {
			item["namespace"] = c.Namespace
		}
		return item
	}
	item := map[string]any{
		"id":        c.ItemID,
		"type":      "function_call",
		"status":    status,
		"call_id":   c.CallID,
		"name":      c.Name,
		"arguments": c.Args.String(),
	}
	if c.Namespace != "" {
		item["namespace"] = c.Namespace
	}
	return item
}

// customInput 把上游产出的 {"code": "..."} 壳还原成 custom 工具要求的原始文本。
func customInput(args string) string {
	s := strings.TrimSpace(args)
	if s == "" {
		return ""
	}
	var m map[string]any
	if json.Unmarshal([]byte(s), &m) == nil {
		for _, k := range []string{"code", "input", "source", "script", "text"} {
			if v, ok := m[k].(string); ok {
				return v
			}
		}
		if len(m) == 1 {
			for _, v := range m {
				if sv, ok := v.(string); ok {
					return sv
				}
			}
		}
	}
	return s
}

// start 发出 response.created / in_progress。
func (e *respEmitter) start() {
	e.emit("response.created", map[string]any{"type": "response.created", "response": e.responseObj("in_progress", nil)})
	e.emit("response.in_progress", map[string]any{"type": "response.in_progress", "response": e.responseObj("in_progress", nil)})
}

// textDelta 增量文本：按需先补 output_item.added / content_part.added。
func (e *respEmitter) textDelta(s string) {
	if s == "" {
		return
	}
	if !e.textStarted {
		e.textStarted = true
		e.emit("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": 0,
			"item": map[string]any{
				"id": e.textID, "type": "message", "role": "assistant",
				"status": "in_progress", "content": []any{},
			},
		})
		e.emit("response.content_part.added", map[string]any{
			"type": "response.content_part.added", "item_id": e.textID,
			"output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}},
		})
	}
	e.text.WriteString(s)
	e.emit("response.output_text.delta", map[string]any{
		"type": "response.output_text.delta", "item_id": e.textID,
		"output_index": 0, "content_index": 0, "delta": s,
	})
}

// applyRoute 把上游返回的扁平函数名还原成 Responses 的 (name, namespace) 与工具种类。
func (e *respEmitter) applyRoute(c *respCall, flat string) {
	if r, ok := e.routes[flat]; ok {
		c.Name, c.Namespace, c.Custom = r.Name, r.Namespace, r.Custom
		return
	}
	// 上游偶尔会把 "__" 换成别的分隔符，宽松再拆一次，避免整条调用被丢。
	for _, sep := range []string{"__", "."} {
		if i := strings.Index(flat, sep); i > 0 {
			ns, name := flat[:i], flat[i+len(sep):]
			if name != "" {
				c.Name, c.Namespace = name, ns
				return
			}
		}
	}
	c.Name = flat
}

// callDelta 累积工具调用增量（上游按 index 分片下发 name / arguments）。
func (e *respEmitter) callDelta(idx int, id, name, args string) {
	c, ok := e.calls[idx]
	if !ok {
		c = &respCall{ItemID: "fc_" + randHex(12)}
		e.calls[idx] = c
		e.callOrder = append(e.callOrder, idx)
	}
	if id != "" && c.CallID == "" {
		c.CallID = id
	}
	if name != "" && c.Name == "" {
		e.applyRoute(c, name)
	}
	if args != "" {
		c.Args.WriteString(args)
	}
}

// output 汇总已完成状态下的 output 数组（文本项在前，工具调用在后）。
func (e *respEmitter) output() []any {
	var out []any
	if e.textStarted || e.text.Len() > 0 {
		out = append(out, e.textItem("completed"))
	}
	for _, idx := range e.callOrder {
		c := e.calls[idx]
		if c == nil || c.Name == "" {
			continue
		}
		out = append(out, e.callItem(c, "completed"))
	}
	return out
}

// finishStream 收尾并按 Responses 事件序列回放。
func (e *respEmitter) finishStream() {
	if e.textStarted {
		e.emit("response.output_text.done", map[string]any{
			"type": "response.output_text.done", "item_id": e.textID,
			"output_index": 0, "content_index": 0, "text": e.text.String(),
		})
		e.emit("response.content_part.done", map[string]any{
			"type": "response.content_part.done", "item_id": e.textID,
			"output_index": 0, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": e.text.String(), "annotations": []any{}},
		})
		e.emit("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": 0, "item": e.textItem("completed"),
		})
	}
	next := 0
	if e.textStarted {
		next = 1
	}
	for _, idx := range e.callOrder {
		c := e.calls[idx]
		if c == nil || c.Name == "" {
			continue
		}
		if c.CallID == "" {
			c.CallID = "call_" + randHex(8)
		}
		item := e.callItem(c, "in_progress")
		if c.Custom {
			delete(item, "input")
			item["input"] = ""
		} else {
			delete(item, "arguments")
			item["arguments"] = ""
		}
		e.emit("response.output_item.added", map[string]any{
			"type": "response.output_item.added", "output_index": next, "item": item,
		})
		e.emit("response.output_item.done", map[string]any{
			"type": "response.output_item.done", "output_index": next, "item": e.callItem(c, "completed"),
		})
		next++
	}
	e.emit("response.completed", map[string]any{
		"type": "response.completed", "response": e.responseObj("completed", e.output()),
	})
}

func (e *respEmitter) fail(msg string) {
	if e.w == nil {
		return
	}
	// Codex 等 Responses 客户端只认 response.completed / response.failed 这类终态事件，
	// 只发 error 会让客户端把上游报错说成“流在完成前断开”，因此这里补发 response.failed。
	e.emit("response.failed", map[string]any{
		"type":     "response.failed",
		"response": e.responseObj("failed", e.output()),
		"error":    map[string]any{"code": "upstream_error", "message": msg},
	})
	e.emit("error", map[string]any{"type": "error", "code": "upstream_error", "message": msg})
}

// ---------------- 上游增量解析 ----------------

type chatChunkChoice struct {
	Delta struct {
		Content          string `json:"content"`
		ReasoningContent string `json:"reasoning_content"`
		ToolCalls        []struct {
			Index    int    `json:"index"`
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"delta"`
	Message struct {
		Content          string `json:"content"`
		ReasoningContent string `json:"reasoning_content"`
		ToolCalls        []struct {
			Index    int    `json:"index"`
			ID       string `json:"id"`
			Function struct {
				Name      string `json:"name"`
				Arguments string `json:"arguments"`
			} `json:"function"`
		} `json:"tool_calls"`
	} `json:"message"`
	FinishReason string `json:"finish_reason"`
}

type chatChunk struct {
	Choices []chatChunkChoice `json:"choices"`
	Usage   struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
	Error json.RawMessage `json:"error"`
}

// consume 吸收一个上游分片（SSE 增量块或一次性 message）。
func (e *respEmitter) consume(ch *chatChunk) bool {
	if len(ch.Error) > 0 && string(ch.Error) != "null" {
		return false
	}
	for _, c := range ch.Choices {
		if c.Delta.Content != "" {
			e.textDelta(c.Delta.Content)
		}
		for _, tc := range c.Delta.ToolCalls {
			e.callDelta(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments)
		}
		if c.Message.Content != "" {
			e.textDelta(c.Message.Content)
		}
		for _, tc := range c.Message.ToolCalls {
			e.callDelta(tc.Index, tc.ID, tc.Function.Name, tc.Function.Arguments)
		}
	}
	if ch.Usage.PromptTokens > 0 {
		e.usageIn = ch.Usage.PromptTokens
	}
	if ch.Usage.CompletionTokens > 0 {
		e.usageOut = ch.Usage.CompletionTokens
	}
	return true
}

// ---------------- HTTP ----------------

// handleResponses 提供 POST /v1/responses，供 Codex 桌面版 / CLI 使用。
func handleResponses(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(io.LimitReader(r.Body, 64<<20))
	if dir := os.Getenv("MODELHUB_DUMP_DIR"); dir != "" && len(body) > 0 {
		_ = os.MkdirAll(dir, 0o755)
		_ = os.WriteFile(filepath.Join(dir, "resp_"+time.Now().Format("20060102_150405.000")+".json"), body, 0o644)
	}
	var in resRequest
	if err := json.Unmarshal(body, &in); err != nil {
		writeErr(w, 400, "请求解析失败: "+err.Error())
		return
	}
	// 桌面版可能把工具藏在 input 的 additional_tools item 里，先并进顶层工具表。
	collectInputTools(&in)
	// 同一对话的多轮请求要落到同一个上游会话，否则每次都被算作新会话并被限流。
	sessionKey := responsesSessionKey(&in)
	targetID, upstream, ok := resolveModel(in.Model)
	if !ok {
		writeErr(w, 404, "没有可用上游能处理模型 "+in.Model+"（先在面板里启用上游并刷新模型）")
		return
	}
	t := findTargetMu(targetID)
	if t == nil {
		writeErr(w, 500, "上游 "+targetID+" 已不存在")
		return
	}

	msgs := responsesMessages(&in)
	// 上游模型在长工具回合里会退化成"反复发同一个空调用、换着标题说完成了"，
	// 这里在转发前识别该模式并强制本次收尾，否则循环会一直烧上游配额。
	loopRepeat, loopTool := detectToolLoop(msgs)
	loopBroken := loopRepeat >= loopMinRepeat() && !loopBreakDisabled()
	if loopBroken {
		log.Printf("[loop-guard] 连续 %d 次空调用（%s），本次请求强制文字收尾", loopRepeat, loopTool)
		msgs = append(msgs, map[string]any{
			"role": "system",
			"content": fmt.Sprintf(
				"[loop-guard] 你已经连续 %d 次发起完全相同、且没有任何输出的工具调用（%s），它不会再带来新信息。"+
					"必须立刻停止调用工具，直接用文字给出最终结论：已完成的事项、关键结果、仍未完成的部分。",
				loopRepeat, loopTool),
		})
	}

	payload := map[string]any{
		"model":    upstream,
		"messages": msgs,
		"stream":   true,
	}
	if in.MaxOutputTokens > 0 {
		payload["max_tokens"] = in.MaxOutputTokens
	}
	if in.Temperature != nil {
		payload["temperature"] = *in.Temperature
	}
	if in.TopP != nil {
		payload["top_p"] = *in.TopP
	}
	tools, routes := responsesTools(&in)
	if len(tools) > 0 {
		payload["tools"] = tools
		if tc := chatToolChoice(in.ToolChoice); tc != nil {
			payload["tool_choice"] = tc
		}
		if in.ParallelTool != nil {
			payload["parallel_tool_calls"] = *in.ParallelTool
		}
	}
	if loopBroken {
		// 本次不给工具：上游无工具可用，只能输出文字，效果等同强制收尾，
		// 又不必依赖上游是否支持 tool_choice=none。
		delete(payload, "tools")
		delete(payload, "tool_choice")
		delete(payload, "parallel_tool_calls")
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()

	// runUpstream 执行一次上游请求，事件先缓冲在内存里（不直接写给客户端），
	// 以便在"只回文本、零工具调用"时丢弃本轮结果并重放。
	runUpstream := func(forceTools bool, em *respEmitter) (*respEmitter, string, error) {
		p := payload
		if forceTools {
			clone := make(map[string]any, len(payload))
			for k, v := range payload {
				clone[k] = v
			}
			clone["tool_choice"] = "required"
			p = clone
		}
		body, err := json.Marshal(p)
		if err != nil {
			return nil, "", err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, chatURL(t), strings.NewReader(string(body)))
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("content-type", "application/json")
		req.Header.Set("accept", "text/event-stream, application/json")
		if sessionKey != "" {
			// devecoTransport 会据此复用同一个上游 Session-Id。
			req.Header.Set("X-ModelHub-Session", sessionKey)
		}
		setAuth(req.Header, t)

		resp, err := targetClient(t).Do(req)
		if err != nil {
			return nil, "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			return nil, snippet(b), fmt.Errorf("HTTP %d", resp.StatusCode)
		}

		em.routes = routes
		em.start()

		isSSE := strings.Contains(resp.Header.Get("content-type"), "text/event-stream")
		streamErr := ""
		if isSSE {
			sc := bufio.NewScanner(resp.Body)
			sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
			for sc.Scan() {
				line := strings.TrimSpace(sc.Text())
				if !strings.HasPrefix(line, "data:") {
					continue
				}
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if payload == "" || payload == "[DONE]" {
					continue
				}
				var ch chatChunk
				if json.Unmarshal([]byte(payload), &ch) != nil {
					continue
				}
				if !em.consume(&ch) {
					streamErr = snippet([]byte(payload))
					break
				}
			}
		} else {
			// 部分上游（DevEco 等）直接返回一次性 JSON 或 SSE 藏在普通 content-type 里。
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
			var ch chatChunk
			if json.Unmarshal(b, &ch) == nil && len(ch.Choices) > 0 {
				if !em.consume(&ch) {
					streamErr = snippet(b)
				}
			} else {
				agg := aggregateSSE(strings.NewReader(string(b)))
				if agg.Text != "" {
					em.textDelta(agg.Text)
				}
				for i, tc := range agg.ToolCalls {
					fn, _ := tc["function"].(map[string]any)
					id, _ := tc["id"].(string)
					name, _ := fn["name"].(string)
					args, _ := fn["arguments"].(string)
					em.callDelta(i, id, name, args)
				}
				em.usageIn = agg.PromptTokens
				em.usageOut = agg.CompletionTokens
			}
		}
		return em, streamErr, nil
	}

	start := time.Now()

	// 流式请求立刻发出响应头并开启心跳：事件要等上游整轮结束才判定是否重放，
	// 这段时间里若一个字节都不写，Codex 会按空闲超时判成断连。
	var fl http.Flusher
	streamStarted := false
	stopKeepalive := func() {}
	if in.Stream {
		h := w.Header()
		h.Set("content-type", "text/event-stream; charset=utf-8")
		h.Set("cache-control", "no-cache")
		h.Set("connection", "keep-alive")
		h.Set("x-accel-buffering", "no")
		w.WriteHeader(200)
		fl, _ = w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		streamStarted = true
		// 借首个 emitter 的互斥锁串行化心跳写；attach 前一定先停心跳。
		stopKeepalive = newRespEmitter(in.Model, nil, nil).startKeepalive(w, fl, 3*time.Second)
	}

	em, streamErr, err := runUpstream(false, newRespEmitter(in.Model, nil, nil))
	if err != nil {
		stopKeepalive()
		markTargetError(t.ID, err.Error())
		recordUsage(t.ID, upstream, false, in.Stream, time.Since(start), 0, 0)
		if streamStarted {
			writeSSEFail(w, fl, in.Model, "上游请求失败: "+err.Error())
			return
		}
		writeErr(w, 502, "上游请求失败: "+err.Error())
		return
	}

	// 兜底重放：请求带了工具，上游却只输出纯文本、零工具调用就正常结束。
	// 这种情况客户端只会看到一句话然后任务结束，用 tool_choice=required 强推一次，
	// 重放仍失败则沿用第一轮结果。
	retried := false
	if streamErr == "" && !loopBroken && len(tools) > 0 && len(em.calls) == 0 &&
		strings.TrimSpace(em.text.String()) != "" && !toolChoiceDisabled(in.ToolChoice) {
		if em2, e2, err2 := runUpstream(true, newRespEmitter(in.Model, nil, nil)); err2 == nil && e2 == "" && len(em2.calls) > 0 {
			em, streamErr, retried = em2, "", true
		}
	}

	stopKeepalive()

	if streamErr != "" {
		// 把上游返回的原始错误片段写进目标错误，便于在面板直接看到真实原因。
		markTargetError(t.ID, "上游返回错误事件: "+snippet([]byte(streamErr)))
		recordUsage(t.ID, upstream, false, in.Stream, time.Since(start), 0, 0)
		if !streamStarted {
			writeErr(w, 502, "上游返回错误事件: "+streamErr)
			return
		}
		em.attach(w, fl)
		em.fail(streamErr)
		return
	}

	markTargetOK(t.ID)
	recordUsage(t.ID, upstream, true, in.Stream, time.Since(start), int64(em.usageIn), int64(em.usageOut))
	if retried {
		log.Printf("responses: 模型 %s 仅回文本未调工具，已用 tool_choice=required 重放并取得工具调用", upstream)
	}

	if streamStarted {
		em.attach(w, fl)
		em.finishStream()
		return
	}
	writeJSON(w, 200, em.responseObj("completed", em.output()))
}

// toolChoiceDisabled 判断调用方是否明确禁止使用工具。
func toolChoiceDisabled(raw json.RawMessage) bool {
	return strings.Contains(string(raw), `"none"`)
}

