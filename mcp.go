package main

// mcp.go 本机 MCP 接口（http://127.0.0.1:18889/mcp），给「豆包工作」等 AI 助手的自定义连接器用。
// Streamable HTTP 的最简形式：POST 一条 JSON-RPC，直接回 application/json，不开 SSE、不用会话。
// 只监听本机；带网页 Origin 的请求一律拒绝（防止随便一个网站偷偷调用）。
// 只有「提交链接」「查文案」两类功能，不提供删除、改设置。

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const mcpGuide = "短视频下载助手：把抖音、小红书、视频号链接里的视频下载到本机并转成文字文案。" +
	"用法：先用 transcribe_links 提交（可以把整段消息原样传进来，会自动挑出所有链接），再反复调用 get_transcripts 直到 pending 为 0。" +
	"每条抖音大约需要 20～60 秒。文案是语音识别结果，可能有个别错字，请原样使用，不要改写。"

var mcpTools = []map[string]any{
	{
		"name":        "transcribe_links",
		"description": "提交短视频链接，在后台下载并转成文字。text 可以是一条链接、多条链接，或包含链接的整段消息。立即返回，不等转完；已经转过的不会重复转。之后用 get_transcripts 取结果。",
		"inputSchema": map[string]any{"type": "object", "required": []string{"text"}, "properties": map[string]any{
			"text": map[string]any{"type": "string", "description": "链接，或包含链接的整段文字"},
		}},
	},
	{
		"name":        "get_transcripts",
		"description": "查询链接的转文字结果。text 传和提交时一样的内容。返回每条的 link、status（done 完成 / working 处理中 / error 失败 / not_submitted 没提交过）、title、author、transcript（完整文案）、error（失败原因），以及 pending（还有几条没处理完）。没处理完时最多等 wait_seconds 秒再返回。",
		"inputSchema": map[string]any{"type": "object", "required": []string{"text"}, "properties": map[string]any{
			"text":         map[string]any{"type": "string", "description": "链接，或包含链接的整段文字"},
			"wait_seconds": map[string]any{"type": "integer", "description": "最多等几秒，0～50，默认 25"},
		}},
	},
}

type mcpResult struct {
	Link       string `json:"link"`
	Status     string `json:"status"`
	Title      string `json:"title,omitempty"`
	Author     string `json:"author,omitempty"`
	Transcript string `json:"transcript,omitempty"`
	Error      string `json:"error,omitempty"`
}

// Results 按文字里的链接顺序查结果；列表里没有的（清空过、重启过）再查下载记录。
func (s *Store) Results(text string) (out []mcpResult, pending int) {
	type ref struct{ key, url string }
	var refs []ref
	for _, l := range parseLinks(text) {
		refs = append(refs, ref{l.key(), l.Raw})
	}
	for _, r := range parseWebRefs(text) {
		refs = append(refs, ref{r.Key, r.URL})
	}
	out = []mcpResult{}
	for _, r := range refs {
		res := mcpResult{Link: r.url, Status: "not_submitted"}
		txt := ""
		s.mu.Lock()
		for _, it := range s.items {
			if it.LinkKey != r.key && it.Key != r.key {
				continue
			}
			s.syncTxLocked(it)
			res.Title, res.Author, res.Status = it.Title, it.Nickname, "working"
			switch {
			case it.Tx == "done":
				txt = it.TxFile
			case it.Status == "error":
				res.Status, res.Error = "error", it.Err
			case it.Tx == "error":
				res.Status, res.Error = "error", it.TxErr
			case it.Status == "done" && it.isPics():
				res.Status, res.Error = "error", "这是图文，没有可以转文字的视频"
			case it.Tx == "" && !it.wantTx && (it.Status == "seen" || it.Status == "done"):
				res.Status = "not_submitted"
			}
			break
		}
		if res.Status == "not_submitted" {
			h, ok := s.history[r.key]
			if !ok {
				_, h = s.downloadedLinkLocked(r.key)
			}
			if p := txtFor(h.File); p != "" && fileExists(p) {
				txt, res.Title, res.Author = p, h.Title, h.Nickname
			}
		}
		s.mu.Unlock()
		if txt != "" {
			if raw, err := readTranscript(txt); err != nil {
				res.Status, res.Error = "error", err.Error()
			} else {
				res.Status = "done"
				_, res.Transcript = splitTranscript(raw)
			}
		}
		if res.Status == "working" {
			pending++
		}
		out = append(out, res)
	}
	return out, pending
}

func (s *Store) mcpCall(name string, raw json.RawMessage, done <-chan struct{}) (any, error) {
	var a struct {
		Text string `json:"text"`
		Wait *int   `json:"wait_seconds"`
	}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, fmt.Errorf("参数格式不对：%v", err)
		}
	}
	switch name {
	case "transcribe_links":
		total, ready := s.AddLinksTx(a.Text)
		if total == 0 {
			return nil, fmt.Errorf("没有从文字里找到支持的视频链接")
		}
		logf("AI 助手提交了 %d 条链接，其中 %d 条已经有文案", total, ready)
		return map[string]any{"accepted": total, "already_done": ready, "next": "用同样的 text 调用 get_transcripts 取文案"}, nil
	case "get_transcripts":
		wait := 25
		if a.Wait != nil {
			wait = min(max(*a.Wait, 0), 50)
		}
		end := time.Now().Add(time.Duration(wait) * time.Second)
		for {
			res, pending := s.Results(a.Text)
			if len(res) == 0 {
				return nil, fmt.Errorf("没有从文字里找到支持的视频链接")
			}
			if pending == 0 || !time.Now().Before(end) {
				return map[string]any{"items": res, "pending": pending}, nil
			}
			select {
			case <-done:
				return nil, fmt.Errorf("对方断开了")
			case <-time.After(500 * time.Millisecond):
			}
		}
	}
	return nil, fmt.Errorf("没有这个功能：%s", name)
}

func isLocalHost(hostport string) bool {
	h := hostport
	if x, _, err := net.SplitHostPort(hostport); err == nil {
		h = x
	}
	return h == "127.0.0.1" || h == "localhost" || h == "::1" || h == "[::1]"
}

func mcpHandler(store *Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if o := r.Header.Get("Origin"); o != "" {
			if u, err := url.Parse(o); err != nil || !isLocalHost(u.Host) {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		if !isLocalHost(r.Host) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			http.Error(w, "content type must be application/json", http.StatusUnsupportedMediaType)
			return
		}
		reply := func(id json.RawMessage, key string, v any) {
			if len(id) == 0 {
				id = json.RawMessage("null")
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, key: v})
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		var q struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Protocol  string          `json:"protocolVersion"`
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			} `json:"params"`
		}
		if err != nil || json.Unmarshal(body, &q) != nil {
			reply(nil, "error", map[string]any{"code": -32700, "message": "parse error"})
			return
		}
		if len(q.ID) == 0 { // 通知，不用回内容
			w.WriteHeader(http.StatusAccepted)
			return
		}
		switch q.Method {
		case "initialize":
			ver := "2025-06-18"
			if q.Params.Protocol == "2025-03-26" || q.Params.Protocol == "2024-11-05" {
				ver = q.Params.Protocol
			}
			reply(q.ID, "result", map[string]any{
				"protocolVersion": ver, "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "short-video-transcriber", "title": "短视频下载助手", "version": version}, "instructions": mcpGuide,
			})
		case "ping":
			reply(q.ID, "result", map[string]any{})
		case "tools/list":
			reply(q.ID, "result", map[string]any{"tools": mcpTools})
		case "tools/call":
			v, err := store.mcpCall(q.Params.Name, q.Params.Arguments, r.Context().Done())
			text := ""
			if err != nil {
				text = err.Error()
			} else {
				b, _ := json.Marshal(v)
				text = string(b)
			}
			reply(q.ID, "result", map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}, "isError": err != nil})
		default:
			reply(q.ID, "error", map[string]any{"code": -32601, "message": "method not found"})
		}
	}
}
