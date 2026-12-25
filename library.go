package main

// library.go 文案库 + 一键「下载并转文字」。
// 用法：把飞书群里的「每日选题素材采集」整段粘进来，挑出全部链接，下载、转文字，
// 并把每条链接前后的选题资料（标题、一句话、点赞、存疑）一起记进下载记录，在文案库里对照着看。
// 文案正文始终以视频旁边的同名 .txt 为准，这里不另存一份。

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// topicInfo 一条链接的来历：哪一批、第几条、群消息里写的选题资料。
type topicInfo struct {
	Batch string `json:"batch,omitempty"`
	Order int    `json:"order,omitempty"`
	Topic string `json:"topic,omitempty"` // 选题标题
	Note  string `json:"note,omitempty"`  // 一句话 / 数据 / 存疑
}

var (
	reTopicHead = regexp.MustCompile(`^\s*(\d{1,3})\s*[.、．]\s*(\S.*)$`)
	reSection   = regexp.MustCompile(`^\s*(?:[一二三四五六七八九十]+、|📌|🎬|📊|📥)`)
	reAnyURL    = regexp.MustCompile(`https?://\S+`)
	reLinkLine  = regexp.MustCompile(`^\s*(?:链接)?\s*[:：]?\s*$`)
)

// linkKeysOf 一段文字里所有链接的 LinkKey，按出现顺序（视频号、公众号、小红书、抖音都算）。
func linkKeysOf(text string) []string {
	var out []string
	for _, l := range parseLinks(text) {
		out = append(out, l.key())
	}
	for _, r := range parseWebRefs(text) {
		out = append(out, r.Key)
	}
	return out
}

// parseTopics 认出「1. 标题 / 一句话 / 账号点赞 / 链接 / 存疑」这种编号清单，返回 LinkKey → 选题资料。
// 不是清单的文字（普通分享口令）只记批次和顺序。
func parseTopics(text string, now time.Time) map[string]topicInfo {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	batch := ""
	for _, l := range lines { // 批次名：第一条选题、第一个链接之前的第一行字
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		if !reTopicHead.MatchString(l) && !reAnyURL.MatchString(l) {
			batch = strings.TrimSpace(strings.TrimLeft(l, "📥📌🎬📊 "))
			if r := []rune(batch); len(r) > 60 {
				batch = string(r[:60])
			}
		}
		break
	}
	if batch == "" {
		batch = now.Format("2006-01-02 15:04") + " 粘贴"
	}
	out := map[string]topicInfo{}
	order := 0
	put := func(keys []string, topic, note string) {
		for _, k := range keys {
			if _, ok := out[k]; ok {
				continue
			}
			order++
			out[k] = topicInfo{Batch: batch, Order: order, Topic: topic, Note: note}
		}
	}
	topic, body := "", []string(nil)
	inTopic := false
	flush := func() {
		block := strings.Join(body, "\n")
		keys := linkKeysOf(block)
		if !inTopic {
			put(keys, "", "")
		} else {
			var note []string
			for _, l := range body[1:] {
				l = strings.TrimSpace(reAnyURL.ReplaceAllString(l, ""))
				if l != "" && !reLinkLine.MatchString(l) {
					note = append(note, l)
				}
			}
			put(keys, topic, strings.Join(note, "\n"))
		}
		topic, body, inTopic = "", nil, false
	}
	for _, l := range lines {
		if m := reTopicHead.FindStringSubmatch(l); m != nil {
			flush()
			topic, inTopic = strings.TrimSpace(reAnyURL.ReplaceAllString(m[2], "")), true
		} else if reSection.MatchString(l) {
			flush()
		}
		body = append(body, l)
	}
	flush()
	return out
}

// AddLinksTx 一键下载并转文字：没下过的下载、下过没转的转、都做过的只更新选题资料。
// 返回 total 认出几条链接，ready 其中已经有文案的。
func (s *Store) AddLinksTx(text string) (total, ready int) {
	topics := parseTopics(text, time.Now())
	if len(topics) == 0 {
		return 0, 0
	}
	s.AddLinks(text)
	s.mu.Lock()
	var todo []string
	for id, h := range s.history {
		if ti, ok := topics[h.LinkKey]; ok {
			h.topicInfo = ti
			s.history[id] = h
		}
	}
	s.saveHistoryLocked()
	for k, it := range s.items {
		ti, ok := topics[it.LinkKey]
		if !ok {
			continue
		}
		it.topicInfo = ti
		total++
		s.syncTxLocked(it)
		if it.Tx == "done" && fileExists(it.TxFile) {
			ready++
			continue
		}
		todo = append(todo, k)
	}
	s.mu.Unlock()
	sort.Slice(todo, func(i, j int) bool { // 按清单里的顺序排队
		a, _ := s.Get(todo[i])
		b, _ := s.Get(todo[j])
		return a.Order < b.Order
	})
	s.Transcribe(todo)
	return total, ready
}

// libItem 文案库里的一条。
type libItem struct {
	ID       string    `json:"id"`
	Title    string    `json:"title"`
	Nickname string    `json:"nickname"`
	Link     string    `json:"link,omitempty"`
	File     string    `json:"file"`
	Time     time.Time `json:"time"`
	Text     string    `json:"text"` // 文案正文（不含开头的标题、作者）
	Head     string    `json:"head"` // 作者、发布、时长
	topicInfo
}

// Library 所有转过文字的视频：以下载记录为准，读视频旁边的 .txt。新的批次在前，批内按清单顺序。
func (s *Store) Library() []libItem {
	s.mu.Lock()
	hist := make(map[string]histEntry, len(s.history))
	for id, h := range s.history {
		hist[id] = h
	}
	s.mu.Unlock()
	out := []libItem{}
	latest := map[string]time.Time{}
	for id, h := range hist {
		p := txtFor(h.File)
		if p == "" || !fileExists(p) {
			continue
		}
		raw, err := readTranscript(p)
		if err != nil {
			continue
		}
		head, body := splitTranscript(raw)
		if h.Batch == "" {
			h.Batch = h.Time.Format("2006-01-02") + " 下载"
		}
		if h.Time.After(latest[h.Batch]) {
			latest[h.Batch] = h.Time
		}
		out = append(out, libItem{ID: id, Title: h.Title, Nickname: h.Nickname, Link: webLink(id, h.LinkKey), File: p, Time: h.Time, Text: body, Head: head, topicInfo: h.topicInfo})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Batch != b.Batch {
			if !latest[a.Batch].Equal(latest[b.Batch]) {
				return latest[a.Batch].After(latest[b.Batch])
			}
			return a.Batch > b.Batch
		}
		if a.Order != b.Order {
			return a.Order < b.Order
		}
		return a.Time.After(b.Time)
	})
	return out
}

// splitTranscript 拆开 .txt：前面是「标题 / 作者　发布　时长」，空一行后是正文。
func splitTranscript(raw string) (head, body string) {
	i := strings.Index(raw, "\n\n")
	if i < 0 {
		return "", strings.TrimSpace(raw)
	}
	h := strings.Split(strings.TrimSpace(raw[:i]), "\n")
	return h[len(h)-1], strings.TrimSpace(raw[i+2:])
}

// webLink 能直接在浏览器打开的原视频地址（目前只有抖音能由编号拼出来）。
func webLink(id, linkKey string) string {
	for _, k := range []string{id, linkKey} {
		if strings.HasPrefix(k, "dy:") && !strings.HasPrefix(k, "dy:s:") {
			return "https://www.douyin.com/video/" + strings.TrimPrefix(k, "dy:")
		}
	}
	return ""
}

// exportText 把选中的文案合成一个文件，方便发给别人。
func exportText(items []libItem) string {
	var b strings.Builder
	batch := ""
	for i, it := range items {
		if it.Batch != batch {
			batch = it.Batch
			b.WriteString("【" + batch + "】\n\n")
		}
		t := it.Topic
		if t == "" {
			t = it.Title
		}
		b.WriteString(strconv.Itoa(i+1) + ". " + t + "\n")
		for _, l := range []string{it.Head, it.Link, it.Note} {
			if l != "" {
				b.WriteString(l + "\n")
			}
		}
		b.WriteString("\n文案：\n" + it.Text + "\n\n————————————\n\n")
	}
	return b.String()
}

// RetryTx 重试失败的：没拿到视频地址的重新解析，下载失败的重新下载，转文字失败的重新转。
func (s *Store) RetryTx(keys []string) int {
	n := 0
	for _, k := range keys {
		it, ok := s.Get(k)
		if !ok {
			continue
		}
		if it.Status == "error" && it.URL == "" && it.Link != "" && !strings.HasPrefix(k, "link:") {
			s.mu.Lock()
			s.addWebLocked(it.Link, time.Now())
			if x := s.items[k]; x != nil {
				x.topicInfo = it.topicInfo
			}
			s.mu.Unlock()
		}
		s.Transcribe([]string{k})
		n++
	}
	return n
}
