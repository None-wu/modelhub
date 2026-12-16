package main

// 用量与健康统计：内存态，进程重启即清零（不落盘，避免留存调用明细）。

import (
	"net/url"
	"sync"
	"time"
)

type UsageStat struct {
	TargetID  string `json:"targetId"`
	Model     string `json:"model"`
	Requests  int64  `json:"requests"`
	Success   int64  `json:"success"`
	Failed    int64  `json:"failed"`
	Streams   int64  `json:"streams"`
	PTokens   int64  `json:"promptTokens"`
	CTokens   int64  `json:"completionTokens"`
	LastAt    int64  `json:"lastAt"`
	LastMS    int64  `json:"lastMs"`
	TotalMS   int64  `json:"totalMs"`
	MaxMS     int64  `json:"maxMs"`
}

type usageStore struct {
	mu   sync.RWMutex
	byID map[string]*UsageStat
}

var usage = &usageStore{byID: map[string]*UsageStat{}}

func parseURL(s string) (*url.URL, error) { return url.Parse(s) }

// recordUsage 记录一次调用。失败时 promptTokens/completionTokens 传 0。
func recordUsage(targetID, model string, ok, stream bool, d time.Duration, promptTokens, completionTokens int64) {
	key := targetID + "|" + model
	ms := d.Milliseconds()
	usage.mu.Lock()
	defer usage.mu.Unlock()
	st, exists := usage.byID[key]
	if !exists {
		st = &UsageStat{TargetID: targetID, Model: model}
		usage.byID[key] = st
	}
	st.Requests++
	if ok {
		st.Success++
	} else {
		st.Failed++
	}
	if stream {
		st.Streams++
	}
	if promptTokens > 0 {
		st.PTokens += promptTokens
	}
	if completionTokens > 0 {
		st.CTokens += completionTokens
	}
	st.LastAt = time.Now().Unix()
	st.LastMS = ms
	st.TotalMS += ms
	if ms > st.MaxMS {
		st.MaxMS = ms
	}
}

func snapshotUsage() []UsageStat {
	usage.mu.RLock()
	defer usage.mu.RUnlock()
	out := make([]UsageStat, 0, len(usage.byID))
	for _, v := range usage.byID {
		out = append(out, *v)
	}
	return out
}
