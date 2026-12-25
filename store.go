package main

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

type FeedInfo struct {
	ID         string   `json:"id"`
	Title      string   `json:"title"`
	Nickname   string   `json:"nickname"`
	URL        string   `json:"url"`
	DecodeKey  string   `json:"decodeKey"`
	Cover      string   `json:"cover"`
	Duration   int      `json:"duration"`
	Size       int64    `json:"size"`
	CreateTime int64    `json:"createtime"`
	Width      int      `json:"width"`
	Height     int      `json:"height"`
	Specs      []Spec   `json:"specs,omitempty"`
	alt        []string // 备用下载地址（小红书）
}

// Spec 视频号给每条视频转好的几个清晰度档位（xWT111 等）。
// levelOrder 越小（大于 0）档位越高；同档位比码率。
type Spec struct {
	FileFormat string `json:"fileFormat"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
	LevelOrder int    `json:"levelOrder"`
	Bitrate    int    `json:"bitrate"`
}

func bestSpec(specs []Spec) *Spec {
	var best *Spec
	for i := range specs {
		sp := &specs[i]
		if sp.FileFormat == "" {
			continue
		}
		if best == nil {
			best = sp
			continue
		}
		a, b := sp.LevelOrder, best.LevelOrder
		switch {
		case a > 0 && (b <= 0 || a < b):
			best = sp
		case a == b || (a <= 0 && b <= 0):
			if sp.Width*sp.Height > best.Width*best.Height ||
				(sp.Width*sp.Height == best.Width*best.Height && sp.Bitrate > best.Bitrate) {
				best = sp
			}
		}
	}
	return best
}

// candidateURLs 按清晰度从高到低给出要试的下载地址：
// 最高档位（完整地址 + X-snsvideoflag）→ 只留 encfilekey/token → 原地址。
// 以前只用第二种，实测拿到的是 1024×576、350kbps 的低清版。
func candidateURLs(f FeedInfo) []string {
	var out []string
	if sp := bestSpec(f.Specs); sp != nil && f.URL != "" {
		u := f.URL
		if strings.Contains(u, "X-snsvideoflag=") {
			if pu, err := url.Parse(u); err == nil {
				q := pu.Query()
				q.Del("X-snsvideoflag")
				pu.RawQuery = q.Encode()
				u = pu.String()
			}
		}
		sep := "&"
		if !strings.Contains(u, "?") {
			sep = "?"
		}
		out = append(out, u+sep+"X-snsvideoflag="+url.QueryEscape(sp.FileFormat))
	}
	return append(out, originalURL(f.URL), f.URL)
}

// Item 列表里的一条。状态：
// resolving 解析链接中 / waiting 等微信打开 / seen 未下载 / queued 排队 / downloading 下载中 / done 完成 / error 失败
type Item struct {
	FeedInfo
	Key       string    `json:"key"`
	Source    string    `json:"source"`           // sniff 嗅探 / link 链接 / lite 播放器 / article 公众号图片 / xhs 小红书
	Images    int       `json:"images,omitempty"` // 图片张数（公众号文章、小红书图文）
	Desc      string    `json:"desc,omitempty"`   // 正文（小红书笔记）
	Link      string    `json:"link"`
	LinkKey   string    `json:"linkKey"`
	Status    string    `json:"status"`
	Progress  int64     `json:"progress"`
	Total     int64     `json:"total"`
	File      string    `json:"file"`
	CoverFile string    `json:"coverFile"`
	Err       string    `json:"err"`
	Seen      time.Time `json:"seen"`             // 第一次出现在列表的时间（之后不变，排序稳定）
	Opened    time.Time `json:"opened"`           // 你在微信里打开它 / 粘贴链接的时间；打开过的排在最上面
	Tx        string    `json:"tx,omitempty"`     // 转文字：queued 排队 / running 转写中 / done 完成 / error 失败（transcribe.go）
	TxFile    string    `json:"txFile,omitempty"` // 文案 .txt
	TxErr     string    `json:"txErr,omitempty"`
	TxPct     int       `json:"txPct,omitempty"` // 转文字进度 0~100
	topicInfo           // 哪一批、选题资料（library.go）
	fileKey   string
	wantTx    bool     // 下载完就转文字（勾选“转文字”时还没下载的）
	wantDl    bool     // 链接还在解析时就点了下载：解析好直接下
	txChecked bool     // 已检查过视频旁边有没有现成的 .txt
	ks        []byte   // 自带播放器模式：没有钥匙时用的钥匙流（lite.go）
	images    []string // 公众号文章的原图地址（article.go）
	gallery   bool     // 公众号小绿书（图片消息）
}

type linkTask struct {
	itemKey  string
	exportID string
	feedURL  string
	state    string // pending / opening / done
	openedAt time.Time
	tries    int
}

type Store struct {
	mu             sync.Mutex
	items          map[string]*Item
	tasks          []*linkTask
	AutoDownload   bool
	DownloadCover  bool
	AutoTranscribe bool // 下载完自动转文字（默认关）
	LinkAuto       bool // 粘贴链接解析好后直接下载（默认关：先显示出来让用户选）
	tx             *Transcriber
	Dir            string
	gotCurrent     bool      // 收到过“正在看的视频”信号；没有的话才用视频请求来兜底
	pageSeen       time.Time // 页面最近一次来取任务（新脚本才会）
	inPlace        bool      // 链接下载改为在当前网页里跳转（部分 Windows 微信会把新窗口改走自带播放器，见 CLAUDE.md 灰度坑）
	lastReport     time.Time // 页面最近一次上报视频（旧脚本也会）
	queue          chan *Item
	currentKey     string // 最近打开的那条（界面上标“正在看”）
	history        map[string]histEntry
	histPath       string
	lite           map[string]*liteMedia // 自带播放器模式看到的视频（lite.go）
	liteKick       chan struct{}
	liteSeen       time.Time
	webMedia       map[string]time.Time // 网页模式下每条视频第一次“往后读”的时间（OnWebMedia）
	hookCurrent    time.Time            // 页面钩子最近一次报“正在看”
	webMarked      time.Time            // 播放器兜底最近一次改“正在看”
	webUnknown     map[string]bool      // 正在播但列表里没有的视频（只记一次日志）
	needResend     bool                 // 让页面把它记住的视频重新报一遍（下载器重启期间报的丢了）
}

func NewStore(dir string) *Store {
	s := &Store{items: map[string]*Item{}, AutoDownload: false, Dir: dir, queue: make(chan *Item, 2000), history: map[string]histEntry{}}
	for i := 0; i < 3; i++ {
		go s.worker()
	}
	return s
}

func encFileKey(u string) string {
	pu, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return pu.Query().Get("encfilekey")
}

func (s *Store) MarkPageSeen() {
	s.mu.Lock()
	s.pageSeen = time.Now()
	s.mu.Unlock()
}

// PageState 视频号页面连接状态：online 正常 / stale 页面开着但脚本是旧的，要重开视频号窗口 / offline 没打开。
func (s *Store) PageState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Since(s.pageSeen) < 10*time.Second {
		return "online"
	}
	if !s.liteSeen.IsZero() && time.Since(s.liteSeen) < 3*time.Minute {
		return "lite" // 微信自带播放器，在用内存找钥匙的办法
	}
	if !s.lastReport.IsZero() && time.Since(s.lastReport) < 10*time.Minute {
		return "stale"
	}
	return "offline"
}

// AddReport 处理页面上报。href 是上报页面的地址，用来对上“链接下载”的任务。
func (s *Store) AddReport(kind string, feeds []FeedInfo, href string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastReport = time.Now()
	current := kind == "current"
	if current {
		s.gotCurrent = true
		s.hookCurrent = time.Now()
	}
	if t := s.matchTaskLocked(kind, feeds, href); t != nil {
		return
	}
	s.addFeedsLocked(feeds, current, false, "sniff")
}

func (s *Store) addFeedsLocked(feeds []FeedInfo, current, force bool, source string) []*Item {
	var out []*Item
	for _, f := range feeds {
		if f.ID == "" || f.URL == "" {
			continue
		}
		it, ok := s.items[f.ID]
		if !ok {
			it = &Item{FeedInfo: f, Key: f.ID, Source: source, Status: "seen", Seen: time.Now(), fileKey: encFileKey(f.URL)}
			if file := s.downloadedLocked(f.ID); file != "" { // 以前下载过
				it.Status, it.File = "done", file
			}
			s.items[f.ID] = it
		} else if it.Status == "seen" || it.Status == "error" || it.Status == "done" {
			// 地址里的 token 会过期，用最新的；标题封面等保留已有的
			keep := it.FeedInfo
			it.FeedInfo = f
			if it.Title == "" {
				it.Title = keep.Title
			}
			if it.Cover == "" {
				it.Cover = keep.Cover
			}
			it.fileKey = encFileKey(f.URL)
		}
		if current {
			it.Opened = time.Now()
			s.currentKey = it.Key
		}
		// 自动触发（包括链接下载）不会重复下载已下载的；要重下得手动点“重新下载”
		if (force || (current && s.AutoDownload)) && it.Status != "done" {
			s.enqueueLocked(it, false)
		}
		out = append(out, it)
	}
	return out
}

// matchTaskLocked 页面打开的是“链接下载”任务里的视频时，把视频信息对上任务并开始下载。
func (s *Store) matchTaskLocked(kind string, feeds []FeedInfo, href string) *linkTask {
	var opening *linkTask
	for _, t := range s.tasks {
		if t.state == "opening" {
			opening = t
			break
		}
	}
	if opening == nil || len(feeds) == 0 {
		return nil
	}
	u, err := url.Parse(href)
	if err != nil || !strings.HasSuffix(u.Path, "/web/pages/feed") {
		return nil
	}
	eid := u.Query().Get("eid")
	if eid != "" && eid != opening.exportID {
		return nil
	}
	var target *FeedInfo
	if kind == "current" {
		target = &feeds[0]
	} else if len(feeds) == 1 {
		target = &feeds[0]
	}
	if target == nil || target.URL == "" {
		return nil
	}
	opening.state = "done"
	ph := s.items[opening.itemKey]
	delete(s.items, opening.itemKey)
	f := *target
	if ph != nil {
		if f.Title == "" {
			f.Title = ph.Title
		}
		if f.Nickname == "" {
			f.Nickname = ph.Nickname
		}
		if f.Cover == "" {
			f.Cover = ph.Cover
		}
	}
	want := s.LinkAuto || (ph != nil && (ph.wantTx || ph.wantDl))
	items := s.addFeedsLocked([]FeedInfo{f}, false, want, "link")
	if len(items) > 0 && ph != nil {
		items[0].Seen = ph.Seen
		items[0].Opened = ph.Opened // 链接下载保持粘贴时的顺序
		items[0].Link = ph.Link
		items[0].LinkKey = ph.LinkKey
		items[0].Source = "link"
		items[0].wantTx = items[0].wantTx || ph.wantTx
	}
	if len(items) > 0 {
		if items[0].Status == "done" {
			logf("这个视频之前下载过，不再重复下载：%s", label(items[0]))
		} else if want {
			logf("链接已解析，开始下载：%s", label(items[0]))
		} else {
			logf("链接已解析：%s（点「下载」或「转文字」开始）", label(items[0]))
		}
	}
	// 页面里同时带出来的其它视频（推荐列表）照常进列表
	if len(feeds) > 1 {
		s.addFeedsLocked(feeds[1:], false, false, "sniff")
	}
	return opening
}

// AddLinks 解析一段文字里的视频号链接，加入列表并排队等微信打开。
func (s *Store) AddLinks(text string) int {
	links := parseLinks(text)
	s.mu.Lock()
	var fresh []linkRef
	base := time.Now()
	for i, l := range links {
		opened := base.Add(time.Duration(len(links) - i)) // 一次贴多条时，第一条排最上面（相差几纳秒）
		k := "link:" + l.key()
		if it, ok := s.items[k]; ok && it.Status != "error" {
			continue
		}
		dup := false
		for _, it := range s.items {
			if it.LinkKey == l.key() && it.Key != k {
				dup = true // 列表里已经有这个链接的视频了
				it.Opened = opened
			}
		}
		if dup {
			continue
		}
		if id, h := s.downloadedLinkLocked(l.key()); id != "" { // 以前下载过：直接显示已下载
			s.items[id] = &Item{Key: id, FeedInfo: FeedInfo{ID: id, Title: h.Title, Nickname: h.Nickname, Cover: h.Cover},
				Source: "link", Link: l.Raw, LinkKey: l.key(), Status: "done", File: h.File, Seen: base, Opened: opened}
			logf("这个链接之前下载过，不再重复下载：%s", h.Title)
			continue
		}
		s.items[k] = &Item{Key: k, FeedInfo: FeedInfo{ID: k, Title: l.Raw}, Source: "link", Link: l.Raw, LinkKey: l.key(), Status: "resolving", Seen: base, Opened: opened}
		fresh = append(fresh, l)
	}
	arts := s.addWebLocked(text, base)
	s.mu.Unlock()
	go func() {
		for _, l := range fresh {
			info, err := resolveLink(l)
			k := "link:" + l.key()
			s.mu.Lock()
			it := s.items[k]
			if it == nil {
				s.mu.Unlock()
				continue
			}
			if err != nil {
				it.Status, it.Err = "error", err.Error()
				logf("链接解析失败 %s：%v", l.Raw, err)
				s.mu.Unlock()
				continue
			}
			it.Title, it.Nickname, it.Cover, it.CreateTime = info.Title, info.Nickname, info.Cover, info.CreateTime
			it.Status = "waiting"
			s.tasks = append(s.tasks, &linkTask{itemKey: k, exportID: info.ExportID, feedURL: info.FeedURL, state: "pending"})
			s.mu.Unlock()
		}
	}()
	return len(fresh) + arts
}

// webRef 不用微信、直接从网页解析的链接：公众号文章、小红书笔记。
type webRef struct {
	URL, Key, Source string
}

func parseWebRefs(text string) []webRef {
	var out []webRef
	for _, a := range parseArticles(text) {
		out = append(out, webRef{a.URL, a.Key, "article"})
	}
	for _, x := range parseXHS(text) {
		out = append(out, webRef{x.URL, x.Key, "xhs"})
	}
	out = append(out, parseDouyin(text)...)
	return out
}

// fetchWeb 按来源解析一条链接，结果填进条目。
func fetchWeb(it *Item) error {
	switch it.Source {
	case "xhs", "douyin":
		fetch, prefix := fetchXHS, "xhs:"
		if it.Source == "douyin" {
			fetch, prefix = fetchDouyin, "dy:"
		}
		p, err := fetch(it.Link)
		if err != nil {
			return err
		}
		it.applyWebPost(p, prefix)
	default:
		info, err := fetchArticle(it.Link)
		if err != nil {
			return err
		}
		it.applyArticle(info)
	}
	return nil
}

func webKind(it *Item) string {
	name := map[string]string{"xhs": "小红书", "douyin": "抖音"}[it.Source]
	switch {
	case name != "" && it.URL != "":
		return name + "视频"
	case name != "":
		return name + "图文"
	}
	return "公众号文章"
}

// isPics 图片类条目（公众号文章、小红书图文）：存成图片文件夹，不能预览、不能转文字。
func (it *Item) isPics() bool {
	return it.Source == "article" || ((it.Source == "xhs" || it.Source == "douyin") && it.URL == "" && it.Images > 0)
}

// addWebLocked 公众号文章、小红书链接：解析出内容后直接下载（不用微信）。
func (s *Store) addWebLocked(text string, base time.Time) int {
	var fresh []*Item
	for i, a := range parseWebRefs(text) {
		opened := base.Add(-time.Duration(i + 1))
		if it, ok := s.items[a.Key]; ok {
			it.Opened = opened
			if it.Status != "error" {
				continue
			}
		}
		dup := false
		for _, it := range s.items {
			if it.LinkKey == a.Key && it.Key != a.Key { // 短链接已经解析成笔记了
				it.Opened, dup = opened, true
			}
		}
		if dup {
			continue
		}
		h, ok := s.history[a.Key]
		if !ok || !fileExists(h.File) {
			if id, hh := s.downloadedLinkLocked(a.Key); id != "" {
				h, ok = hh, true
			}
		}
		if ok && fileExists(h.File) {
			s.items[a.Key] = &Item{Key: a.Key, FeedInfo: FeedInfo{ID: a.Key, Title: h.Title, Nickname: h.Nickname, Cover: h.Cover},
				Source: a.Source, Link: a.URL, LinkKey: a.Key, Status: "done", File: h.File, Seen: base, Opened: opened}
			if !strings.EqualFold(filepath.Ext(h.File), ".mp4") {
				s.items[a.Key].Images = 1 // 图片文件夹
			}
			logf("这个链接之前下载过，不再重复下载：%s", h.Title)
			continue
		}
		it := &Item{Key: a.Key, FeedInfo: FeedInfo{ID: a.Key, Title: a.URL}, Source: a.Source, Link: a.URL, LinkKey: a.Key, Status: "resolving", Seen: base, Opened: opened}
		s.items[a.Key] = it
		fresh = append(fresh, it)
	}
	go func() {
		for _, it := range fresh {
			tmp := &Item{Source: it.Source, Link: it.Link}
			err := fetchWeb(tmp)
			s.mu.Lock()
			if s.items[it.Key] != it {
				s.mu.Unlock()
				continue
			}
			if err != nil {
				it.Status, it.Err = "error", err.Error()
				logf("解析失败 %s：%v", it.Link, err)
				s.mu.Unlock()
				continue
			}
			id := it.ID
			it.FeedInfo, it.images, it.Images, it.Desc = tmp.FeedInfo, tmp.images, tmp.Images, tmp.Desc
			if it.ID == "" {
				it.ID = id
			}
			if file := s.downloadedLocked(it.ID); file != "" { // 笔记以前下载过（换了个分享链接）
				it.Status, it.File = "done", file
				logf("这条之前下载过，不再重复下载：%s", label(it))
				if h, ok := s.history[it.ID]; ok && it.Batch != "" {
					h.topicInfo = it.topicInfo
					s.history[it.ID] = h
					s.saveHistoryLocked()
				}
				s.syncTxLocked(it)
				if it.wantTx && it.Tx != "done" {
					s.queueTxLocked(it, false)
				}
				it.wantTx, it.wantDl = false, false
				s.mu.Unlock()
				continue
			}
			if it.Source == "article" {
				kind := "文章"
				if tmp.gallery {
					kind = "图片消息"
				}
				logf("公众号%s：%s，共 %d 张图", kind, label(it), it.Images)
			} else if it.isPics() {
				logf("%s：%s，共 %d 张图", webKind(it), label(it), it.Images)
			} else {
				logf("%s：%s", webKind(it), label(it))
			}
			it.Status = "seen"
			if s.LinkAuto || it.wantDl || it.wantTx {
				s.enqueueLocked(it, false)
			}
			s.mu.Unlock()
		}
	}()
	return len(fresh)
}

// NextTask 页面来取下一个要打开的视频。同一时间只开一个，等它下载上了再开下一个。
// OpenInPlace 链接下载是否改为在当前网页里跳转。
func (s *Store) OpenInPlace() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inPlace
}

func (s *Store) NextTask() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pageSeen = time.Now()
	for _, t := range s.tasks {
		if t.state != "opening" {
			continue
		}
		wait := 25 * time.Second
		if !s.inPlace {
			wait = 10 * time.Second // 新窗口方式正常 2 秒内就有结果
		}
		if time.Since(t.openedAt) < wait {
			return ""
		}
		if !s.inPlace {
			// 新窗口打不开视频网页，多半是被微信改走了自带播放器：以后都在当前网页里跳转，这次不算失败
			s.inPlace = true
			t.tries--
			t.state = "pending"
			logf("微信没用网页打开视频，改为在视频号页面里直接跳转")
		} else if t.tries < 2 {
			t.state = "pending"
		} else {
			t.state = "done"
			if it := s.items[t.itemKey]; it != nil {
				it.Status, it.Err = "error", "微信没有打开这条视频（视频号窗口要一直开着），点“下载”重试"
			}
		}
	}
	for _, t := range s.tasks {
		if t.state == "pending" {
			t.state, t.openedAt = "opening", time.Now()
			t.tries++
			if it := s.items[t.itemKey]; it != nil {
				it.Status = "waiting"
			}
			return t.feedURL
		}
	}
	return ""
}

// OnPlaying 页面里的播放器开始播放（inject.js 监听 play），带着播放地址。地址里的 encfilekey 对上列表里的就是正在看，
// 比 OnWebMedia（看代理流量猜）准而且快。返回是否对上。
func (s *Store) OnPlaying(id, src string) bool {
	ek := encFileKey(src)
	if ek == "" && id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	it := s.items[id]
	if it == nil && ek != "" {
		for _, x := range s.items {
			if x.fileKey == ek && x.Source != "lite" {
				it = x
				break
			}
		}
	}
	if it != nil {
		now := time.Now()
		it.Opened, s.currentKey, s.hookCurrent, s.gotCurrent = now, it.Key, now, true
		tracef("播放器开始播放：%s 正在看", label(it))
		if s.AutoDownload && it.Status != "done" {
			s.enqueueLocked(it, false)
		}
		return true
	}
	if ek == "" {
		return false // 只有编号、列表里还没有：等紧跟着的完整上报
	}
	s.needResend = true
	tracef("播放器开始播放的视频不在列表里（%s）：让页面补报", shortEK(ek))
	return false
}

// OnMediaRequest 播放器去拉视频文件时调用。只有页面钩子没生效时才用它触发自动下载。
func (s *Store) OnMediaRequest(fileKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gotCurrent || !s.AutoDownload {
		return
	}
	for _, it := range s.items {
		if it.fileKey != "" && it.fileKey == fileKey {
			s.enqueueLocked(it, false)
			return
		}
	}
}

// OnWebMedia 网页模式下播放器拉视频文件时调用（代理看到响应），页面钩子漏报时的兜底。
// 2026-11-27 Mac 日志：每划到一条，播放器同一秒就会预加载下一条，而且预加载也会读到几 MB（不只是开头），
// 所以“往后读”不能直接算正在看（v1.10.1 这样做，结果第一行老是下一条）。现在：
//
//	① 页面钩子 15 秒内报过“正在看”就完全听钩子的（钩子是页面自己的状态，最准）；
//	② 兜底时，预加载是一阵就完，真在播的会持续读：同一条视频离它第一次往后读 ≥3 秒还在读，才算正在看；
//	③ 刚改过正在看的 4 秒内不再改（划走后上一条收尾的请求不抢第一行）。
func (s *Store) OnWebMedia(ek string, start int64) {
	if ek == "" || start < 256<<10 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.webMedia == nil || len(s.webMedia) > 2000 {
		s.webMedia = map[string]time.Time{}
	}
	now := time.Now()
	first, seen := s.webMedia[ek]
	if !seen {
		s.webMedia[ek] = now
		return
	}
	if now.Sub(s.hookCurrent) < 15*time.Second || now.Sub(first) < 3*time.Second || now.Sub(s.webMarked) < 4*time.Second {
		return
	}
	for _, it := range s.items {
		if it.fileKey == "" || it.fileKey != ek || it.Source == "lite" {
			continue
		}
		if s.currentKey != it.Key {
			it.Opened, s.currentKey, s.webMarked = now, it.Key, now
			tracef("页面没报，播放器一直在读 %s：标为正在看（%s）", shortEK(ek), label(it))
			if s.AutoDownload && it.Status != "done" {
				s.enqueueLocked(it, false)
			}
		}
		return
	}
	if s.webUnknown == nil || len(s.webUnknown) > 500 {
		s.webUnknown = map[string]bool{}
	}
	if !s.webUnknown[ek] {
		s.webUnknown[ek] = true
		s.needResend = true
		tracef("正在播的视频不在列表里（%s）：让页面把记住的视频重新报一遍", shortEK(ek))
	}
}

// TakeResend 页面轮询时问一下：要不要把它记住的视频重新报一遍。
// 下载器刚启动还没收到过上报（重启期间页面报的都丢了），或者正在播的视频不在列表里时为 true。
func (s *Store) TakeResend() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.needResend || s.lastReport.IsZero()
	s.needResend = false
	return r
}

// Enqueue 手动下载（可多条）。失败的链接任务会重新去微信里打开。
func (s *Store) Enqueue(keys []string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, k := range keys {
		it, ok := s.items[k]
		if !ok {
			continue
		}
		if it.Status == "resolving" || it.Status == "waiting" { // 还在解析：解析好就下
			it.wantDl = true
			n++
			continue
		}
		if strings.HasPrefix(k, "link:") { // 还没拿到视频地址的链接
			for _, t := range s.tasks {
				if t.itemKey == k && t.state == "done" {
					t.state, t.tries = "pending", 0
					it.Status, it.Err = "waiting", ""
					n++
				}
			}
			continue
		}
		if s.enqueueLocked(it, true) {
			n++
		}
	}
	return n
}

func (s *Store) enqueueLocked(it *Item, force bool) bool {
	ok := it.Status == "seen" || it.Status == "error" || (force && it.Status == "done")
	if !ok {
		return false
	}
	it.Status = "queued"
	it.Err = ""
	select {
	case s.queue <- it:
		logf("排队下载：%s", label(it))
		return true
	default:
		it.Status = "error"
		it.Err = "队列已满"
		return false
	}
}

// Busy 正在下载/排队/等微信打开的数量。
func (s *Store) Busy() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, it := range s.items {
		switch it.Status {
		case "queued", "downloading", "waiting", "resolving":
			n++
		}
	}
	return n
}

// Clear 清空列表（正在下载的保留），未开始的链接任务也取消。
func (s *Store) Clear() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for k, it := range s.items {
		if it.Status == "downloading" || it.Status == "queued" {
			continue
		}
		delete(s.items, k)
		n++
	}
	for _, t := range s.tasks {
		if _, ok := s.items[t.itemKey]; !ok {
			t.state = "done"
		}
	}
	return n
}

func (s *Store) Remove(keys []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		if it, ok := s.items[k]; ok && it.Status != "downloading" && it.Status != "queued" {
			delete(s.items, k)
			for _, t := range s.tasks {
				if t.itemKey == k {
					t.state = "done"
				}
			}
		}
	}
}

func (s *Store) Get(key string) (Item, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok := s.items[key]
	if !ok {
		return Item{}, false
	}
	return *it, true
}

// Snapshot 列表排序：打开过的（按打开时间，新的在上）> 只是预加载的（按出现时间，新的在上）。
func (s *Store) Snapshot() ([]Item, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Item, 0, len(s.items))
	for _, it := range s.items {
		s.syncTxLocked(it)
		out = append(out, *it)
	}
	sortItems(out)
	return out, s.gotCurrent
}

func sortItems(out []Item) {
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Opened.IsZero() != b.Opened.IsZero() {
			return !a.Opened.IsZero()
		}
		if !a.Opened.Equal(b.Opened) {
			return a.Opened.After(b.Opened)
		}
		if !a.Seen.Equal(b.Seen) {
			return a.Seen.After(b.Seen)
		}
		return a.Key < b.Key
	})
}

func (s *Store) CurrentKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.currentKey
}

func (s *Store) worker() {
	for it := range s.queue {
		s.mu.Lock()
		if it.Status != "queued" { // 排队期间被删掉或已处理
			s.mu.Unlock()
			continue
		}
		it.Status = "downloading"
		if it.Tx != "queued" && it.Tx != "running" {
			it.Tx, it.TxFile, it.TxErr, it.txChecked = "", "", "", false // 重新下载是新文件，文案也要重转
		}
		f := it.FeedInfo
		s.mu.Unlock()
		var path string
		var err error
		if it.isPics() {
			path, err = s.downloadArticle(it)
		} else {
			path, err = s.download(it, f)
		}
		s.mu.Lock()
		if err != nil {
			it.Status = "error"
			it.Err = err.Error()
			logf("下载失败：%s（%v）", label(it), err)
		} else {
			it.Status = "done"
			it.File = path
			s.recordLocked(it)
			logf("下载完成：%s", filepath.Base(path))
			if !it.isPics() && (it.wantTx || s.AutoTranscribe) {
				s.queueTxLocked(it, it.wantTx)
			}
		}
		it.wantTx = false
		withCover := s.DownloadCover && !it.isPics()
		s.mu.Unlock()
		if err == nil && withCover {
			s.SaveCover(it.Key)
		}
	}
}

// SaveCover 保存封面图：和视频同名的 .jpg；没下视频时用标题命名。
func (s *Store) SaveCover(key string) (string, error) {
	s.mu.Lock()
	it, ok := s.items[key]
	if !ok {
		s.mu.Unlock()
		return "", fmt.Errorf("找不到这条视频")
	}
	cover, file, dir, f := it.Cover, it.File, s.Dir, it.FeedInfo
	s.mu.Unlock()
	if cover == "" {
		return "", fmt.Errorf("这条视频没有封面地址")
	}
	var target string
	if file != "" {
		target = strings.TrimSuffix(file, filepath.Ext(file)) + ".jpg"
	} else {
		target = uniquePath(filepath.Join(dir, strings.TrimSuffix(fileName(f), ".mp4")+".jpg"))
	}
	os.MkdirAll(filepath.Dir(target), 0o755)
	resp, err := getWithFallback(cover)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	tmp := target + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	_, err = io.Copy(out, resp.Body)
	out.Close()
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	os.Rename(tmp, target)
	s.mu.Lock()
	it.CoverFile = target
	s.mu.Unlock()
	logf("封面已保存：%s", filepath.Base(target))
	return target, nil
}

// originalURL 只保留 encfilekey 和 token，拿到的是原画质。
func originalURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	k, t := q.Get("encfilekey"), q.Get("token")
	if k == "" || t == "" {
		return raw
	}
	nq := url.Values{}
	nq.Set("encfilekey", k)
	nq.Set("token", t)
	u.RawQuery = nq.Encode()
	return u.String()
}

var client = &http.Client{
	Timeout:   60 * time.Minute,
	Transport: &http.Transport{Proxy: nil, ResponseHeaderTimeout: 30 * time.Second},
}

func parseSeed(k string) (uint64, error) {
	if k == "" {
		return 0, nil
	}
	v, err := strconv.ParseUint(k, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("解密钥匙格式不对：%s", k)
	}
	return v, nil
}

func (s *Store) download(it *Item, f FeedInfo) (string, error) {
	seed, err := parseSeed(f.DecodeKey)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	dir := s.Dir
	s.mu.Unlock()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	s.mu.Lock()
	ks := it.ks
	s.mu.Unlock()
	resp, err := getWithFallback(itemURLs(it.Source, f)...)
	if err != nil {
		return "", err
	}
	if sp := bestSpec(f.Specs); sp != nil {
		logf("清晰度：%s %dx%d（共 %d 档）", sp.FileFormat, sp.Width, sp.Height, len(f.Specs))
	}
	defer resp.Body.Close()

	final := uniquePath(filepath.Join(dir, fileName(f)))
	tmp := final + ".part"
	out, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	it.Total = resp.ContentLength
	it.Progress = 0
	s.mu.Unlock()

	var body io.Reader = newDecryptReader(resp.Body, seed)
	if ks != nil {
		body = &decryptReader{src: resp.Body, ks: ks}
	}
	pr := &progressReader{r: body, onRead: func(n int64) {
		s.mu.Lock()
		it.Progress += n
		s.mu.Unlock()
	}}
	_, err = io.Copy(out, pr)
	out.Close()
	if err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("下载中断：%v", err)
	}
	if !looksLikeMP4(tmp) {
		os.Remove(tmp)
		return "", fmt.Errorf("解密后不是有效视频，可能是钥匙不对或格式变了")
	}
	if err := os.Rename(tmp, final); err != nil {
		return "", err
	}
	return final, nil
}

// ServePreview 边下边解密地播放（支持拖动进度条），给软件里的预览窗口用。
func (s *Store) ServePreview(w http.ResponseWriter, r *http.Request, key string) {
	it, ok := s.Get(key)
	if !ok || it.URL == "" {
		http.Error(w, "这条视频还没有地址", 404)
		return
	}
	if it.Status == "done" && it.File != "" {
		if _, err := os.Stat(it.File); err == nil {
			http.ServeFile(w, r, it.File)
			return
		}
	}
	seed, err := parseSeed(it.DecodeKey)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	req, _ := http.NewRequestWithContext(r.Context(), "GET", itemURLs(it.Source, it.FeedInfo)[0], nil)
	if rg := r.Header.Get("Range"); rg != "" {
		req.Header.Set("Range", rg)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/132.0.0.0 Safari/537.36")
	setReferer(req)
	resp, err := client.Do(req)
	if err != nil {
		http.Error(w, err.Error(), 502)
		return
	}
	defer resp.Body.Close()
	var offset int64
	if cr := resp.Header.Get("Content-Range"); cr != "" { // bytes 100-200/300
		if sp := strings.Fields(cr); len(sp) == 2 {
			if a, _, ok := strings.Cut(sp[1], "-"); ok {
				offset, _ = strconv.ParseInt(a, 10, 64)
			}
		}
	}
	for _, h := range []string{"Content-Length", "Content-Range", "Last-Modified"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Accept-Ranges", "bytes")
	w.WriteHeader(resp.StatusCode)
	if it.ks != nil {
		if offset < int64(len(it.ks)) {
			io.Copy(w, &decryptReader{src: resp.Body, ks: it.ks, pos: int(offset)})
		} else {
			io.Copy(w, resp.Body)
		}
		return
	}
	io.Copy(w, newDecryptReaderAt(resp.Body, seed, offset))
}

// itemURLs 自带播放器模式直接用播放器拉的完整地址（清晰度就是播放器选的那档）；只留 encfilekey 的地址是低清版。
func itemURLs(source string, f FeedInfo) []string {
	if source == "lite" {
		return []string{f.URL, originalURL(f.URL)}
	}
	if source == "xhs" || source == "douyin" {
		return append([]string{f.URL}, f.alt...)
	}
	return candidateURLs(f)
}

func getWithFallback(urls ...string) (*http.Response, error) {
	var lastErr error
	tried := map[string]bool{}
	for _, u := range urls {
		if u == "" || tried[u] {
			continue
		}
		tried[u] = true
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/132.0.0.0 Safari/537.36")
		setReferer(req)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		if resp.StatusCode != 200 {
			resp.Body.Close()
			lastErr = fmt.Errorf("服务器返回 %d（链接可能过期了，重新打开这条视频再试）", resp.StatusCode)
			continue
		}
		return resp, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("没有视频地址")
	}
	return nil, lastErr
}

func looksLikeMP4(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	head := make([]byte, 12)
	if _, err := io.ReadFull(f, head); err != nil {
		return false
	}
	return string(head[4:8]) == "ftyp"
}

type progressReader struct {
	r      io.Reader
	onRead func(int64)
}

func (p *progressReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if n > 0 {
		p.onRead(int64(n))
	}
	return n, err
}

var badChars = regexp.MustCompile(`[\\/:*?"<>|\r\n\t]+|#\S+`)

func fileName(f FeedInfo) string {
	title := strings.TrimSpace(badChars.ReplaceAllString(f.Title, " "))
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		title = "无标题"
	}
	if r := []rune(title); len(r) > 50 {
		title = string(r[:50])
	}
	name := title
	if nick := strings.TrimSpace(badChars.ReplaceAllString(f.Nickname, "")); nick != "" {
		name = nick + "_" + title
	}
	if f.CreateTime > 0 {
		name += "_" + time.Unix(f.CreateTime, 0).Format("20060102")
	}
	return strings.TrimRight(name, ". ") + ".mp4"
}

func uniquePath(p string) string {
	if _, err := os.Stat(p); os.IsNotExist(err) {
		return p
	}
	ext := filepath.Ext(p)
	base := strings.TrimSuffix(p, ext)
	for i := 2; ; i++ {
		c := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if _, err := os.Stat(c); os.IsNotExist(err) {
			return c
		}
	}
}

func label(it *Item) string {
	t := []rune(strings.TrimSpace(it.Title))
	if len(t) > 24 {
		t = append(t[:24], '…')
	}
	if it.Nickname != "" {
		return it.Nickname + "：" + string(t)
	}
	return string(t)
}

// ---- 转文字（transcribe.go）----

// syncTxLocked 视频旁边已经有同名 .txt 的，直接算转过了（重启软件后也认得）。
func (s *Store) syncTxLocked(it *Item) {
	if it.txChecked || it.Status != "done" || it.isPics() || it.File == "" {
		return
	}
	it.txChecked = true
	if it.Tx == "" {
		if p := txtFor(it.File); fileExists(p) {
			it.Tx, it.TxFile = "done", p
		}
	}
}

// Transcribe 把选中的视频转文字：已下载的直接排队；还没下载的先下载，下完再转。
func (s *Store) Transcribe(keys []string) (queued, downloading int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		it, ok := s.items[k]
		if !ok || it.isPics() {
			continue
		}
		if strings.HasPrefix(k, "link:") { // 链接还没拿到视频（在等微信打开）：下完再转
			it.wantTx = true
			downloading++
			continue
		}
		switch it.Status {
		case "done":
			if !fileExists(it.File) {
				it.Tx, it.TxErr = "error", "视频文件不见了，重新下载后再转"
				continue
			}
			if s.queueTxLocked(it, true) {
				queued++
			}
		case "queued", "downloading", "waiting", "resolving":
			it.wantTx, it.wantDl = true, true
			downloading++
		case "seen", "error":
			it.wantTx = true
			if s.enqueueLocked(it, false) {
				downloading++
			}
		}
	}
	return
}

func (s *Store) queueTxLocked(it *Item, force bool) bool {
	if s.tx == nil || it.Tx == "queued" || it.Tx == "running" || (it.Tx == "done" && !force) {
		return false
	}
	it.Tx, it.TxErr, it.txChecked = "queued", "", true
	if !s.tx.Enqueue(it) {
		it.Tx, it.TxErr = "error", "转文字队列已满"
		return false
	}
	return true
}

// Transcript 读出一条视频的文案。
func (s *Store) Transcript(key string) (string, string, error) {
	s.mu.Lock()
	it, ok := s.items[key]
	var p string
	if ok {
		p = it.TxFile
	}
	s.mu.Unlock()
	if !ok || p == "" {
		return "", "", fmt.Errorf("这条视频还没有转文字")
	}
	txt, err := readTranscript(p)
	return txt, p, err
}

// ---- 封面图（经软件转一道，Windows 网页控件直接加载微信图片有时显示不出来）----

var (
	coverMu    sync.Mutex
	coverCache = map[string]coverImg{}
)

type coverImg struct {
	ct   string
	data []byte
}

func (s *Store) CoverImage(key string) (coverImg, error) {
	s.mu.Lock()
	it, ok := s.items[key]
	var u string
	if ok {
		u = it.Cover
	}
	s.mu.Unlock()
	if u == "" {
		return coverImg{}, fmt.Errorf("没有封面")
	}
	coverMu.Lock()
	c, hit := coverCache[u]
	coverMu.Unlock()
	if hit {
		return c, nil
	}
	resp, err := getWithFallback(u)
	if err != nil {
		return coverImg{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return coverImg{}, err
	}
	c = coverImg{ct: resp.Header.Get("Content-Type"), data: b}
	if c.ct == "" || !strings.HasPrefix(c.ct, "image/") {
		c.ct = http.DetectContentType(b)
	}
	coverMu.Lock()
	if len(coverCache) > 500 {
		coverCache = map[string]coverImg{}
	}
	coverCache[u] = c
	coverMu.Unlock()
	return c, nil
}
