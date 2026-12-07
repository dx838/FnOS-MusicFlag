package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// fnOS 开放 API 网关：应用服务端经 Unix Socket 调用（token 不得暴露给前端）。
const (
	trimSocket  = "/var/run/trim_open_gateway_apiscope.socket"
	trimAPIURL  = "http://localhost/api/v1/trimapp"
	trimTimeout = 5 * time.Second
	// 显示路径缓存有效期：路径重命名/授权变化不频繁，避免每次列表请求都过网关
	trimCacheTTL = 10 * time.Minute
	// 网关故障时按 Display 调用频次刷日志会淹掉其他信息，限流为每 10 分钟一条
	trimWarnInterval = 10 * time.Minute
)

// SemanticPaths 把 /vol1/... 真实路径转换为用户可见的语义化路径（fnOS
// trim.file.convertPath）。fnOS 网关不可用（非 fnOS 环境、无 scope、无
// token）时回退为原路径，保证本地调试不受影响。
type SemanticPaths struct {
	mu          sync.Mutex
	cache       map[string]trimEntry
	http        *http.Client
	tokenWarned bool
	warnUntil   time.Time
}

type trimEntry struct {
	display string
	at      time.Time
}

func NewSemanticPaths() *SemanticPaths {
	// 网关只监听 Unix Socket，必须用自定义 DialContext 走 socket 而非 TCP
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", trimSocket)
		},
	}
	return &SemanticPaths{
		cache: map[string]trimEntry{},
		http:  &http.Client{Timeout: trimTimeout, Transport: tr},
	}
}

// Display 批量查询显示路径，返回 原路径→显示路径 映射；查询失败的条目映射为原路径。
func (sp *SemanticPaths) Display(paths []string) map[string]string {
	out := make(map[string]string, len(paths))
	unique := make([]string, 0, len(paths))
	sp.mu.Lock()
	now := time.Now()
	for _, p := range paths {
		if p == "" {
			continue
		}
		if e, ok := sp.cache[p]; ok && now.Sub(e.at) < trimCacheTTL {
			out[p] = e.display
			continue
		}
		unique = append(unique, p)
	}
	sp.mu.Unlock()

	if len(unique) > 0 {
		for p, d := range sp.convert(unique) {
			out[p] = d
			sp.mu.Lock()
			sp.cache[p] = trimEntry{display: d, at: time.Now()}
			sp.mu.Unlock()
		}
	}
	// 兜底：任何未获得转换结果的路径保持原样
	for _, p := range paths {
		if _, ok := out[p]; !ok && p != "" {
			out[p] = p
		}
	}
	return out
}

// warnThrottled 限流输出网关故障日志：同类失败反复发生时每 10 分钟最多一条。
func (sp *SemanticPaths) warnThrottled(format string, args ...any) {
	sp.mu.Lock()
	defer sp.mu.Unlock()
	if sp.warnUntil.After(time.Now()) {
		return
	}
	sp.warnUntil = time.Now().Add(trimWarnInterval)
	log.Printf("trimapi: "+format, args...)
}

func (sp *SemanticPaths) convert(paths []string) map[string]string {
	token := os.Getenv("TRIM_API_TOKEN")
	appName := os.Getenv("TRIM_APPNAME")
	if token == "" || appName == "" {
		// 非 fnOS 环境属正常回退，只警告一次，避免刷屏
		sp.mu.Lock()
		warned := sp.tokenWarned
		sp.tokenWarned = true
		sp.mu.Unlock()
		if !warned {
			log.Printf("trimapi: TRIM_API_TOKEN/TRIM_APPNAME 未设置，显示路径使用原路径")
		}
		return nil
	}
	language := os.Getenv("TRIM_SYS_LANGUAGE")
	if language == "" {
		language = "zh-CN"
	}
	body, err := json.Marshal(map[string]any{
		"reqId":   fmt.Sprintf("mc-%d", time.Now().UnixNano()),
		"req":     "trim.file.convertPath",
		"appName": appName,
		"data":    map[string]any{"path": paths, "language": language},
	})
	if err != nil {
		sp.warnThrottled("构造请求失败: %v", err)
		return nil
	}
	req, err := http.NewRequest(http.MethodPost, trimAPIURL, bytes.NewReader(body))
	if err != nil {
		sp.warnThrottled("构造请求失败: %v", err)
		return nil
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := sp.http.Do(req)
	if err != nil {
		sp.warnThrottled("请求失败: %v", err)
		return nil
	}
	defer resp.Body.Close()
	var envelope struct {
		Code int             `json:"code"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
		sp.warnThrottled("响应解析失败: %v", err)
		return nil
	}
	if envelope.Code != 0 {
		sp.warnThrottled("错误码 %d", envelope.Code)
		return nil
	}
	// data 兼容两种形态：{"result":[{path,semanticPath}]} 或直接为数组
	var payload struct {
		Result []struct {
			Path         string `json:"path"`
			SemanticPath string `json:"semanticPath"`
		} `json:"result"`
	}
	var items []struct {
		Path         string `json:"path"`
		SemanticPath string `json:"semanticPath"`
	}
	if err := json.Unmarshal(envelope.Data, &payload); err == nil && payload.Result != nil {
		items = payload.Result
	} else if err := json.Unmarshal(envelope.Data, &items); err != nil {
		sp.warnThrottled("数据解析失败: %v", err)
		return nil
	}
	out := make(map[string]string, len(items))
	for _, it := range items {
		if it.Path == "" || it.SemanticPath == "" {
			continue
		}
		out[it.Path] = it.SemanticPath
	}
	return out
}

// displayFor 依次返回 paths 的显示路径（无转换结果时为原路径）。
func (sp *SemanticPaths) displayFor(paths []string) []string {
	m := sp.Display(paths)
	out := make([]string, len(paths))
	for i, p := range paths {
		if d, ok := m[p]; ok && d != "" {
			out[i] = d
		} else {
			out[i] = p
		}
	}
	return out
}

// DisplayJoin 把 ":" 分隔的目录串转为显示用目录串（保持 ":" 分隔结构）。
func (sp *SemanticPaths) DisplayJoin(raw string) string {
	if raw == "" {
		return ""
	}
	parts := strings.Split(raw, ":")
	shown := sp.displayFor(parts)
	return strings.Join(shown, ":")
}
