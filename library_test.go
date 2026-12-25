package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sampleTopics = `📥 每日选题采集｜2026-01-02
今日新增 3 条
一、常规选题（2 条）
1. 第一条标题
一句话：先听孩子说完。
账号：未获取｜点赞：100
链接：https://www.iesdouyin.com/share/video/7000000000000000001
⚠️存疑：没有出处。
2. 12 到 15 岁怎么管
链接：https://www.iesdouyin.com/share/video/7000000000000000002
二、专项选题（1 条）
3. 【专项】第三条
链接：https://www.iesdouyin.com/share/video/7000000000000000003
⚠️存疑：个例。
📌 说明
・本次覆盖方向若干。`

func TestParseTopics(t *testing.T) {
	m := parseTopics(sampleTopics, time.Now())
	if len(m) != 3 {
		t.Fatalf("应该认出 3 条：%+v", m)
	}
	a, c := m["dy:7000000000000000001"], m["dy:7000000000000000003"]
	if a.Batch != "每日选题采集｜2026-01-02" || a.Order != 1 || a.Topic != "第一条标题" ||
		a.Note != "一句话：先听孩子说完。\n账号：未获取｜点赞：100\n⚠️存疑：没有出处。" {
		t.Fatalf("第一条不对：%+v", a)
	}
	if c.Order != 3 || c.Topic != "【专项】第三条" || strings.Contains(c.Note, "说明") || strings.Contains(c.Note, "覆盖") {
		t.Fatalf("第三条不对：%+v", c)
	}
	if m = parseTopics("https://v.douyin.com/abc/", time.Now()); len(m) != 1 || !strings.HasSuffix(m["dy:s:abc"].Batch, "粘贴") {
		t.Fatalf("单条链接不对：%+v", m)
	}
}

func libStore(t *testing.T) *Store {
	dir := t.TempDir()
	s := NewStore(dir)
	s.loadHistory(filepath.Join(dir, "history.json"))
	for i, id := range []string{"7000000000000000001", "7000000000000000002", "7000000000000000003"} {
		f := filepath.Join(dir, id+".mp4")
		os.WriteFile(f, []byte("x"), 0o644)
		writeTranscript(txtFor(f), FeedInfo{Title: "视频" + id, Nickname: "作者"}, 30, "这是文案"+id+"。\n\n第二段。")
		s.mu.Lock()
		s.recordLocked(&Item{FeedInfo: FeedInfo{ID: "dy:" + id, Title: "视频" + id, Nickname: "作者"}, File: f, LinkKey: "dy:" + id})
		s.mu.Unlock()
		_ = i
	}
	return s
}

func TestLibrary(t *testing.T) {
	s := libStore(t)
	if total, ready := s.AddLinksTx(sampleTopics); total != 3 || ready != 3 {
		t.Fatalf("以前转过的应该直接算有文案：%d %d", total, ready)
	}
	s2 := NewStore(s.Dir) // 重启后还在
	s2.loadHistory(s.histPath)
	l := s2.Library()
	if len(l) != 3 || l[0].Topic != "第一条标题" || l[2].Order != 3 || l[0].Link != "https://www.douyin.com/video/7000000000000000001" ||
		l[0].Text != "这是文案7000000000000000001。\n\n第二段。" || !strings.Contains(l[0].Head, "作者") {
		t.Fatalf("文案库不对：%+v", l)
	}
	if e := exportText(l); strings.Count(e, "【每日选题采集") != 1 || !strings.Contains(e, "3. 【专项】第三条") {
		t.Fatal("导出不对：" + e)
	}
}

func mcpPost(t *testing.T, url, body string, hdr map[string]string) (int, map[string]any) {
	r, _ := http.NewRequest("POST", url, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	json.NewDecoder(resp.Body).Decode(&m)
	return resp.StatusCode, m
}

func mcpTool(t *testing.T, url, name string, args map[string]any) (string, bool) {
	b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	_, m := mcpPost(t, url, string(b), nil)
	r := m["result"].(map[string]any)
	return r["content"].([]any)[0].(map[string]any)["text"].(string), r["isError"].(bool)
}

func TestMCP(t *testing.T) {
	srv := httptest.NewServer(mcpHandler(libStore(t)))
	defer srv.Close()
	if c, m := mcpPost(t, srv.URL, `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"protocolVersion":"2025-03-26"}}`, nil); c != 200 || m["result"].(map[string]any)["protocolVersion"] != "2025-03-26" {
		t.Fatalf("initialize %d %v", c, m)
	}
	if c, _ := mcpPost(t, srv.URL, `{"jsonrpc":"2.0","method":"notifications/initialized"}`, nil); c != 202 {
		t.Fatal("通知应回 202，得到", c)
	}
	if c, _ := mcpPost(t, srv.URL, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, map[string]string{"Origin": "https://evil.example"}); c != 403 {
		t.Fatal("外部网页应该被拒绝，得到", c)
	}
	txt, bad := mcpTool(t, srv.URL, "get_transcripts", map[string]any{"text": sampleTopics, "wait_seconds": 0})
	if bad || strings.Count(txt, `"status":"done"`) != 3 || !strings.Contains(txt, `"pending":0`) {
		t.Fatal(txt)
	}
	txt, _ = mcpTool(t, srv.URL, "get_transcripts", map[string]any{"text": "https://www.douyin.com/video/7000000000000000009", "wait_seconds": 0})
	if !strings.Contains(txt, "not_submitted") {
		t.Fatal(txt)
	}
	if _, bad = mcpTool(t, srv.URL, "transcribe_links", map[string]any{"text": "没有链接"}); !bad {
		t.Fatal("没有链接应该报错")
	}
}

// 真实整批：DY_LIVE=1 BATCH=消息.txt ASR_DIR=组件目录 OUT=保存目录 go test -count=1 -run TestBatchLive -v
func TestBatchLive(t *testing.T) {
	f, asr, out := os.Getenv("BATCH"), os.Getenv("ASR_DIR"), os.Getenv("OUT")
	if f == "" || asr == "" || out == "" {
		t.Skip()
	}
	b, _ := os.ReadFile(f)
	dataDir = t.TempDir()
	s := NewStore(out)
	s.loadHistory(filepath.Join(out, "history.json"))
	s.tx = NewTranscriber(asr, s)
	s.tx.SetMode("accurate")
	srv := httptest.NewServer(mcpHandler(s))
	defer srv.Close()
	start := time.Now()
	txt, bad := mcpTool(t, srv.URL, "transcribe_links", map[string]any{"text": string(b)})
	t.Log(txt, bad)
	for time.Since(start) < 9*time.Minute {
		txt, _ = mcpTool(t, srv.URL, "get_transcripts", map[string]any{"text": string(b), "wait_seconds": 20})
		var r struct {
			Items   []mcpResult
			Pending int
		}
		json.Unmarshal([]byte(txt), &r)
		t.Logf("%v 还剩 %d", time.Since(start).Round(time.Second), r.Pending)
		if r.Pending == 0 {
			for i, it := range r.Items {
				t.Logf("%d [%s] %s｜%s %d字 %s", i+1, it.Status, it.Author, it.Title, len([]rune(it.Transcript)), it.Error)
				if it.Status != "done" {
					t.Errorf("第 %d 条没成功", i+1)
				}
			}
			return
		}
	}
	t.Fatal("超时")
}
