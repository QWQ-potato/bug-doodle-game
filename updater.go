package main

// 自动更新：启动时去 GitHub Releases 看有没有新版本，有就下载新程序替换自己并重启。
// 发新版用 ./release.sh v1.2.3 "更新说明"，或 GitHub Actions 的「自动发布」。
//
// 下载策略（国内连 GitHub 很慢也能下完）：
//   - 不设总时长上限，再慢也一直下；只有连续一段时间一个字节都没收到才断开重连，不会放弃
//   - 断点续传：已下好的部分记在 .download.json 里，断网、关掉程序再打开都接着下
//   - 并发分段：服务器支持 Range 时分成 1MB 一块，几条连接同时下；不支持就退回单线程
//   - 下完先核对大小和 sha256，对得上才替换程序
//   - 启动时最多等 20 秒：这期间下完就直接换新版重启；没下完就先开游戏，后台接着下，
//     下好了放在旁边，下次打开程序自动换上（不会在直播中途重启）

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Version 由编译参数 -ldflags "-X main.Version=v1.2.3" 写入；本地直接 go build 出来是 dev，不检查更新
var Version = "dev"

const (
	updateRepo           = "QWQ-potato/bug-doodle-game"
	updateUA             = "bug-doodle-game-updater"
	defaultUpdateThreads = 4
	maxUpdateThreads     = 16
)

// 这些是变量而不是常量，测试里会改小
var (
	updateChunkSize     int64 = 1 << 20          // 并发分段时每块大小
	updateStallTimeout        = 60 * time.Second // 连续这么久没收到数据才断开重连（不是放弃）
	updateConnTimeout         = 15 * time.Second // 建连接、TLS 握手的超时
	updateHeaderTimeout       = 30 * time.Second // 发出请求后等服务器回应的超时
	updateStartupWait         = 20 * time.Second // 启动时等下载多久，超过就先开游戏后台继续下
	updateRetryMin            = 2 * time.Second
	updateRetryMax            = 60 * time.Second
	updateCheckRetryMin       = 30 * time.Second
	updateCheckRetryMax       = 30 * time.Minute
	updateProgressEvery       = 10 * time.Second
	updateMinExeSize    int64 = 1 << 20
)

// UpdateConfig 对应 config.json 里的 "update"，都可以不写
type UpdateConfig struct {
	// Mirrors 下载加速地址，会和 GitHub 原地址轮流用。写前缀就行，程序会把 GitHub 原地址拼在后面，
	// 比如 "https://某个加速站/" → "https://某个加速站/https://github.com/..."；
	// 也可以写带 {url} 的模板，{url} 会换成 GitHub 原地址。默认空，只连 GitHub。
	Mirrors []string `json:"mirrors"`
	// Proxy 代理地址，比如 "http://127.0.0.1:7890"（Clash 默认端口）。不填就用系统环境变量里的代理。
	Proxy string `json:"proxy"`
	// Threads 同时下载的连接数，默认 4，最多 16
	Threads int `json:"threads"`
	// NoDirect 为 true 时不直连 GitHub，只走 Mirrors（Mirrors 为空时忽略）
	NoDirect bool `json:"no_direct"`
}

// updateAssetName 每个平台在发布页上对应的文件名
func updateAssetName() string {
	if os.Getenv("BUG_DOODLE_UPDATE_API") != "" && os.Getenv("BUG_DOODLE_UPDATE_ASSET") != "" { // 仅本地测试更新流程用
		return os.Getenv("BUG_DOODLE_UPDATE_ASSET")
	}
	switch runtime.GOOS {
	case "windows":
		return "bug-doodle-game.exe"
	case "darwin":
		return "bug-doodle-server-mac"
	}
	return ""
}

type ghRelease struct {
	TagName string `json:"tag_name"`
	Body    string `json:"body"`
	Assets  []struct {
		Name string `json:"name"`
		URL  string `json:"browser_download_url"`
		Size int64  `json:"size"`
	} `json:"assets"`
}

// parseVersion "v1.2.3" -> [1 2 3]
func parseVersion(v string) []int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	var out []int
	for _, p := range strings.Split(v, ".") {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}

// isNewerVersion latest 比 current 新就返回 true
func isNewerVersion(latest, current string) bool {
	a, b := parseVersion(latest), parseVersion(current)
	if a == nil || b == nil {
		return false
	}
	for i := 0; i < len(a) || i < len(b); i++ {
		x, y := 0, 0
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			return x > y
		}
	}
	return false
}

// cleanupOldExe 删掉上次更新留下的旧程序（刚重启时旧进程可能还没完全退出，多试几次）
func cleanupOldExe(exePath string) {
	old := exePath + ".old"
	if _, err := os.Stat(old); err != nil {
		return
	}
	go func() {
		for i := 0; i < 20; i++ {
			if err := os.Remove(old); err == nil || os.IsNotExist(err) {
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
	}()
}

// ---------------- 更新状态（调试页 /api/update 用） ----------------

type updateStatusInfo struct {
	State   string  `json:"state"` // off / checking / latest / downloading / ready / failed
	Current string  `json:"current"`
	Latest  string  `json:"latest,omitempty"`
	Done    int64   `json:"done"`
	Total   int64   `json:"total"`
	Speed   float64 `json:"speed"` // 字节/秒
	Threads int     `json:"threads"`
	Message string  `json:"message"`
}

var (
	updStatusMu sync.Mutex
	updStatus   = updateStatusInfo{State: "off"}
)

func setUpdateStatus(f func(s *updateStatusInfo)) {
	updStatusMu.Lock()
	f(&updStatus)
	updStatusMu.Unlock()
}

func getUpdateStatus() updateStatusInfo {
	updStatusMu.Lock()
	defer updStatusMu.Unlock()
	s := updStatus
	s.Current = Version
	return s
}

func updateStatusHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(getUpdateStatus())
}

// ---------------- 启动流程 ----------------

// stagedMeta 下好并校验过的新程序（exe.new）旁边的说明
type stagedMeta struct {
	Version string `json:"version"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}

// applyStagedUpdate 上次后台下好的新版，这次启动直接换上并重启（成功不会返回）
func applyStagedUpdate(exePath string) {
	newPath, metaPath := exePath+".new", exePath+".new.json"
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		os.Remove(newPath) // 没有说明文件的 .new 不可信
		return
	}
	var m stagedMeta
	if json.Unmarshal(raw, &m) != nil || Version == "dev" || !isNewerVersion(m.Version, Version) {
		os.Remove(newPath)
		os.Remove(metaPath)
		return
	}
	got, size, err := fileSHA256(newPath)
	if err != nil || size != m.Size || !strings.EqualFold(got, m.SHA256) {
		log.Printf("[更新] 上次下好的新版文件不完整，删掉重新下")
		os.Remove(newPath)
		os.Remove(metaPath)
		return
	}
	log.Printf("[更新] 换上上次已下好的新版 %s…", m.Version)
	swapAndRestart(exePath, newPath, metaPath, m.Version)
}

// startUpdater 启动时调用：后台检查并下载新版。最多等 updateStartupWait，
// 期间下完就换新版重启（不会返回）；否则返回，让游戏先跑，下载在后台继续。
func startUpdater(exePath string, cfg UpdateConfig) {
	if Version == "dev" {
		log.Printf("[更新] 本地开发版，不检查更新")
		return
	}
	asset := updateAssetName()
	if asset == "" {
		return
	}
	u := &updater{exePath: exePath, cfg: cfg, asset: asset, readyCh: make(chan string, 1), quickCh: make(chan struct{})}
	u.window.Store(true)
	go u.run()

	timer := time.NewTimer(updateStartupWait)
	defer timer.Stop()
	select {
	case ver := <-u.readyCh:
		u.applyNow(ver)
	case <-u.quickCh: // 已是最新 / 检查失败转后台重试 / 没有对应文件
		u.window.Store(false)
	case <-timer.C:
		u.window.Store(false)
		select { // 刚好在超时那一刻下完
		case ver := <-u.readyCh:
			u.applyNow(ver)
		default:
		}
		log.Printf("[更新] 新版还在下载，先启动游戏，下载在后台继续，下好后下次打开程序自动换上")
	}
}

type updater struct {
	exePath string
	cfg     UpdateConfig
	asset   string
	window  atomic.Bool // 还在启动等待期内
	readyCh chan string
	quickCh chan struct{}
	once    sync.Once
}

func (u *updater) quickDone() { u.once.Do(func() { close(u.quickCh) }) }

func (u *updater) applyNow(ver string) {
	swapAndRestart(u.exePath, u.exePath+".new", u.exePath+".new.json", ver)
}

// run 检查 → 下载 → 校验 → 放到 exe.new。任何一步失败都按退避时间重试，程序开着就不放弃。
func (u *updater) run() {
	client := newUpdateHTTPClient(u.cfg)
	log.Printf("[更新] 当前版本 %s，正在检查新版本…", Version)
	setUpdateStatus(func(s *updateStatusInfo) { s.State = "checking"; s.Message = "正在检查新版本" })

	var rel *ghRelease
	wait := updateCheckRetryMin
	for {
		var err error
		rel, err = fetchLatestRelease(client)
		if err == nil {
			break
		}
		log.Printf("[更新] 检查更新失败（不影响使用，%s 后再试）: %v", fmtDur(wait), err)
		msg := "检查更新失败，稍后重试：" + err.Error()
		setUpdateStatus(func(s *updateStatusInfo) { s.Message = msg })
		u.quickDone()
		time.Sleep(wait)
		wait = minDur(wait*2, updateCheckRetryMax)
	}
	if !isNewerVersion(rel.TagName, Version) {
		log.Printf("[更新] 已经是最新版本")
		setUpdateStatus(func(s *updateStatusInfo) {
			s.State = "latest"
			s.Latest = rel.TagName
			s.Message = "已经是最新版本"
		})
		u.quickDone()
		return
	}

	var dlURL, sumURL string
	var size int64
	for _, a := range rel.Assets {
		switch a.Name {
		case u.asset:
			dlURL, size = a.URL, a.Size
		case u.asset + ".sha256":
			sumURL = a.URL
		}
	}
	if dlURL == "" {
		log.Printf("[更新] 发现新版本 %s，但发布页里没有 %s，跳过", rel.TagName, u.asset)
		setUpdateStatus(func(s *updateStatusInfo) { s.State = "failed"; s.Message = "发布页里没有这个平台的程序" })
		u.quickDone()
		return
	}
	log.Printf("[更新] 发现新版本 %s → %s，正在下载…", Version, rel.TagName)
	if notes := strings.TrimSpace(rel.Body); notes != "" {
		log.Printf("[更新] 更新内容：\n%s", notes)
	}
	setUpdateStatus(func(s *updateStatusInfo) {
		s.State = "downloading"
		s.Latest = rel.TagName
		s.Total = size
		s.Message = "正在下载新版"
	})

	// 先拿校验值（文件很小，也是失败就一直重试）
	wantSum := ""
	if sumURL != "" {
		srcs := u.sources(sumURL)
		wait := updateRetryMin
		for i := 0; ; i++ {
			s, err := fetchSmall(client, srcs[i%len(srcs)])
			if err == nil {
				if f := strings.Fields(s); len(f) > 0 && len(f[0]) == 64 {
					wantSum = strings.ToLower(f[0])
					break
				}
				err = errors.New("校验文件内容不对")
			}
			log.Printf("[更新] 获取校验值失败（%s 后再试）: %v", fmtDur(wait), err)
			time.Sleep(wait)
			wait = minDur(wait*2, updateRetryMax)
		}
	}

	part := u.exePath + ".download"
	d := &downloader{
		client:   client,
		sources:  u.sources(dlURL),
		key:      rel.TagName + "|" + dlURL,
		size:     size,
		path:     part,
		threads:  u.cfg.Threads,
		progress: logProgress(rel.TagName),
	}
	for attempt := 1; ; attempt++ {
		if err := d.run(context.Background()); err != nil {
			log.Printf("[更新] 下载出错，%s 后重来: %v", fmtDur(updateRetryMin), err)
			time.Sleep(updateRetryMin)
			continue
		}
		got, n, err := fileSHA256(part)
		if err == nil && (size <= 0 || n == size) && n >= updateMinExeSize && (wantSum == "" || got == wantSum) {
			wantSum, size = got, n
			break
		}
		log.Printf("[更新] 下好的文件校验不通过（%d 字节），删掉重新下", n)
		d.reset()
		if attempt >= 3 { // 连着几次都不对，多半是发布页的文件有问题，等久一点再试，别一直白下
			wait := minDur(time.Duration(attempt-2)*10*time.Minute, updateCheckRetryMax)
			log.Printf("[更新] 连续 %d 次校验不通过，%s 后再试", attempt, fmtDur(wait))
			time.Sleep(wait)
		}
	}

	// 放到 exe.new，写好说明
	newPath, metaPath := u.exePath+".new", u.exePath+".new.json"
	os.Remove(newPath)
	if err := os.Rename(part, newPath); err != nil {
		log.Printf("[更新] 保存新版失败（继续用当前版本）: %v", err)
		setUpdateStatus(func(s *updateStatusInfo) { s.State = "failed"; s.Message = "保存新版失败：" + err.Error() })
		return
	}
	os.Remove(part + ".json")
	mb, _ := json.Marshal(stagedMeta{Version: rel.TagName, Size: size, SHA256: wantSum})
	if err := os.WriteFile(metaPath, mb, 0o644); err != nil {
		log.Printf("[更新] 保存新版失败（继续用当前版本）: %v", err)
		return
	}
	log.Printf("[更新] ✅ 新版 %s 下载完成，大小和校验值都对得上", rel.TagName)

	if u.window.Load() {
		u.readyCh <- rel.TagName
		return
	}
	log.Printf("[更新] 新版 %s 已经下好，下次打开程序会自动换上（不打断现在的直播）", rel.TagName)
	setUpdateStatus(func(s *updateStatusInfo) {
		s.State = "ready"
		s.Done, s.Total, s.Speed = size, size, 0
		s.Message = "新版已下好，下次打开程序自动换上"
	})
}

// sources 原地址 + 加速地址，下载时轮流用
func (u *updater) sources(orig string) []string {
	var out []string
	for _, m := range u.cfg.Mirrors {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if strings.Contains(m, "{url}") {
			out = append(out, strings.ReplaceAll(m, "{url}", orig))
		} else {
			out = append(out, strings.TrimRight(m, "/")+"/"+orig)
		}
	}
	if !u.cfg.NoDirect || len(out) == 0 {
		out = append([]string{orig}, out...)
	}
	return out
}

// swapAndRestart 旧程序改名 .old，新程序放到原位置，然后重启
func swapAndRestart(exePath, newPath, metaPath, ver string) {
	// Windows 不能覆盖正在运行的 exe，但可以给它改名：旧的改成 .old，新的放到原位置
	oldPath := exePath + ".old"
	os.Remove(oldPath)
	if err := os.Rename(exePath, oldPath); err != nil {
		log.Printf("[更新] 替换程序失败（继续用当前版本）: %v", err)
		return
	}
	if err := os.Rename(newPath, exePath); err != nil {
		os.Rename(oldPath, exePath) // 还原
		log.Printf("[更新] 替换程序失败（继续用当前版本）: %v", err)
		return
	}
	os.Remove(metaPath)
	os.Chmod(exePath, 0o755)

	log.Printf("[更新] ✅ 已更新到 %s，正在重启…", ver)
	if err := restartSelf(exePath); err != nil {
		log.Printf("[更新] 自动重启失败，请手动重新打开程序: %v", err)
		os.Exit(1)
	}
}

// ---------------- HTTP ----------------

// newUpdateHTTPClient 没有总超时（再慢也能下完），只限制建连接和等回应的时间
func newUpdateHTTPClient(cfg UpdateConfig) *http.Client {
	proxy := http.ProxyFromEnvironment
	if p := strings.TrimSpace(cfg.Proxy); p != "" {
		if !strings.Contains(p, "://") {
			p = "http://" + p
		}
		if pu, err := url.Parse(p); err == nil && pu.Host != "" {
			proxy = http.ProxyURL(pu)
			log.Printf("[更新] 下载走代理 %s", pu.Host)
		} else {
			log.Printf("[更新] 代理地址写得不对，忽略: %s", cfg.Proxy)
		}
	}
	tr := &http.Transport{
		Proxy:                 proxy,
		DialContext:           (&net.Dialer{Timeout: updateConnTimeout, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   updateConnTimeout,
		ResponseHeaderTimeout: updateHeaderTimeout,
		MaxIdleConnsPerHost:   maxUpdateThreads,
		IdleConnTimeout:       90 * time.Second,
	}
	return &http.Client{Transport: tr}
}

func fetchLatestRelease(client *http.Client) (*ghRelease, error) {
	api := "https://api.github.com/repos/" + updateRepo + "/releases/latest"
	if v := os.Getenv("BUG_DOODLE_UPDATE_API"); v != "" { // 仅本地测试更新流程用
		api = v
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", api, nil)
	req.Header.Set("User-Agent", updateUA)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub 返回 %s", resp.Status)
	}
	var rel ghRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&rel); err != nil {
		return nil, err
	}
	return &rel, nil
}

func fetchSmall(client *http.Client, u string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
	req.Header.Set("User-Agent", updateUA)
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("返回 %s", resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return string(b), err
}

// ---------------- 断点续传 + 并发分段下载 ----------------

type downloader struct {
	client   *http.Client
	sources  []string
	key      string // 版本+地址，变了就不能续传
	size     int64  // 发布页给的大小，<=0 表示不知道
	path     string // 下载中的临时文件
	threads  int
	progress func(done, total int64, speed float64, threads int, reconnects int64)

	mu         sync.Mutex
	st         dlState
	srcTurn    atomic.Uint64
	reconnects atomic.Int64 // 断线重连次数（只用于显示）
}

// dlState 存在 path+".json"，下次接着下
type dlState struct {
	Key   string    `json:"key"`
	Size  int64     `json:"size"`
	Chunk int64     `json:"chunk"`           // 0 表示单线程模式
	Parts []*dlPart `json:"parts,omitempty"` // 分段模式：每段的范围和已下字节
	Done  []int64   `json:"done,omitempty"`  // 单线程模式：只有一个数，已下字节
}

// dlPart 文件里的一段 [Start, End)，从 Start 起已经连续下好 Done 字节
type dlPart struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
	Done  int64 `json:"done"`
}

func (p *dlPart) remaining() int64 { return p.End - p.Start - p.Done }

var (
	errNoRange   = errors.New("服务器不支持分段下载")
	errRestartDL = errors.New("需要从头重下")
)

func (d *downloader) statePath() string { return d.path + ".json" }

func (d *downloader) reset() {
	os.Remove(d.path)
	os.Remove(d.statePath())
	d.mu.Lock()
	d.st = dlState{}
	d.mu.Unlock()
}

func (d *downloader) saveState() {
	d.mu.Lock()
	b, _ := json.Marshal(d.st)
	d.mu.Unlock()
	tmp := d.statePath() + ".tmp"
	if os.WriteFile(tmp, b, 0o644) == nil {
		os.Rename(tmp, d.statePath())
	}
}

func (d *downloader) doneBytes() int64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	var n int64
	for _, x := range d.st.Done {
		n += x
	}
	for _, p := range d.st.Parts {
		n += p.Done
	}
	return n
}

func (d *downloader) nextSource() string {
	return d.sources[int((d.srcTurn.Add(1)-1)%uint64(len(d.sources)))]
}

// loadState 读上次的进度；对不上（换了版本、文件被删）就从头来
func (d *downloader) loadState() {
	raw, err := os.ReadFile(d.statePath())
	if err == nil {
		var st dlState
		_, ferr := os.Stat(d.path)
		valid := json.Unmarshal(raw, &st) == nil && ferr == nil && st.Key == d.key &&
			st.Size >= 0 && (d.size <= 0 || st.Size == d.size)
		if valid && st.Chunk > 0 { // 各段要首尾相接正好盖住整个文件
			pos := int64(0)
			for _, p := range st.Parts {
				if p == nil || p.Start != pos || p.End <= p.Start || p.Done < 0 || p.Done > p.End-p.Start {
					valid = false
					break
				}
				pos = p.End
			}
			valid = valid && st.Size > 0 && pos == st.Size && len(st.Done) == 0
		} else if valid {
			valid = len(st.Done) == 1 && len(st.Parts) == 0
		}
		if valid {
			d.mu.Lock()
			d.st = st
			d.mu.Unlock()
			if done := d.doneBytes(); done > 0 {
				log.Printf("[更新] 接着上次的进度继续下载（已下 %s）", fmtBytes(done))
			}
			return
		}
	}
	d.reset()
}

// run 下到完整为止（失败只会重试，不会因为慢或断网返回）。返回 nil 时 path 就是完整文件。
func (d *downloader) run(ctx context.Context) error {
	if d.threads <= 0 {
		d.threads = defaultUpdateThreads
	}
	if d.threads > maxUpdateThreads {
		d.threads = maxUpdateThreads
	}
	d.loadState()

	// 定时存进度、打进度
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(time.Second)
		defer tick.Stop()
		type sample struct {
			t time.Time
			n int64
		}
		hist := []sample{{time.Now(), d.doneBytes()}}
		lastLog, lastSave := time.Now(), time.Now()
		for {
			select {
			case <-stop:
				d.saveState()
				return
			case <-tick.C:
				now, n := time.Now(), d.doneBytes()
				if now.Sub(lastSave) >= 2*time.Second {
					lastSave = now
					d.saveState()
				}
				hist = append(hist, sample{now, n})
				for len(hist) > 2 && now.Sub(hist[0].t) > updateProgressEvery {
					hist = hist[1:]
				}
				speed := 0.0
				if dt := now.Sub(hist[0].t).Seconds(); dt > 0 {
					speed = float64(n-hist[0].n) / dt
				}
				d.mu.Lock()
				total, threads := d.st.Size, d.threads
				if d.st.Chunk == 0 {
					threads = 1
				}
				d.mu.Unlock()
				setUpdateStatus(func(s *updateStatusInfo) { s.Done, s.Total, s.Speed, s.Threads = n, total, speed, threads })
				if d.progress != nil && now.Sub(lastLog) >= updateProgressEvery {
					lastLog = now
					d.progress(n, total, speed, threads, d.reconnects.Load())
				}
			}
		}
	}()
	defer func() { close(stop); wg.Wait() }()

	d.mu.Lock()
	fresh := len(d.st.Done) == 0 && len(d.st.Parts) == 0
	d.mu.Unlock()
	if fresh { // 新下载：先问服务器支不支持分段
		size, ranged := d.probe(ctx)
		if size <= 0 {
			size = d.size
		}
		if size < 0 {
			size = 0
		}
		d.mu.Lock()
		d.st = dlState{Key: d.key, Size: size}
		if ranged && size > 0 {
			d.st.Chunk = updateChunkSize
			for off := int64(0); off < size; off += updateChunkSize {
				d.st.Parts = append(d.st.Parts, &dlPart{Start: off, End: min(off+updateChunkSize, size)})
			}
		} else {
			d.st.Done = []int64{0}
		}
		d.mu.Unlock()
		os.Remove(d.path)
	}

	if d.st.Chunk > 0 {
		err := d.runChunks(ctx)
		if !errors.Is(err, errNoRange) {
			return err
		}
		log.Printf("[更新] 服务器不支持分段下载，改成单线程下载")
		os.Remove(d.path)
		d.mu.Lock()
		d.st = dlState{Key: d.key, Size: max(d.size, 0), Done: []int64{0}}
		d.mu.Unlock()
	}
	return d.runSingle(ctx)
}

// probe 用 Range: bytes=0-0 问一下：返回文件总大小、支不支持分段
func (d *downloader) probe(ctx context.Context) (int64, bool) {
	wait := updateRetryMin
	for i := 0; i < 2*len(d.sources)+2; i++ {
		src := d.nextSource()
		resp, cancel, err := d.get(ctx, src, "bytes=0-0")
		if err == nil {
			resp.Body.Close()
			cancel()
			if resp.StatusCode == http.StatusPartialContent {
				if total := parseContentRangeTotal(resp.Header.Get("Content-Range")); total > 0 {
					return total, true
				}
			}
			if resp.StatusCode == http.StatusOK {
				return resp.ContentLength, false
			}
			err = fmt.Errorf("%s 返回 %s", srcHost(src), resp.Status)
		}
		log.Printf("[更新] 连接下载地址失败（%s 后再试）: %v", fmtDur(wait), err)
		select {
		case <-ctx.Done():
			return d.size, false
		case <-time.After(wait):
		}
		wait = minDur(wait*2, updateRetryMax)
	}
	// 一直连不上：大小已知就按分段下（下载时还会继续重试，服务器不认分段会自动改单线程）
	return d.size, d.size > 0
}

// runChunks 几条连接轮流领没下完的段，每段下到完整为止。
// 没有新段可领时，帮还在下的最大那段分担后一半，最后一点也是多条连接一起下。
func (d *downloader) runChunks(ctx context.Context) error {
	f, err := os.OpenFile(d.path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if fi, _ := f.Stat(); fi != nil && fi.Size() != d.st.Size {
		if err := f.Truncate(d.st.Size); err != nil {
			return err
		}
	}

	d.mu.Lock()
	var pending []*dlPart
	for _, p := range d.st.Parts {
		if p.remaining() > 0 {
			pending = append(pending, p)
		}
	}
	d.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var noRange atomic.Bool
	log.Printf("[更新] 还剩 %d 段，%d 条连接同时下载", len(pending), d.threads)

	// take 领一段：先领没人下的；都领完了就把别人剩得最多的那段切一半过来
	take := func() *dlPart {
		d.mu.Lock()
		defer d.mu.Unlock()
		if len(pending) > 0 {
			p := pending[0]
			pending = pending[1:]
			return p
		}
		var big *dlPart
		for _, p := range d.st.Parts {
			if big == nil || p.remaining() > big.remaining() {
				big = p
			}
		}
		minSplit := max(updateChunkSize/8, 16<<10)
		if big == nil || big.remaining() < 2*minSplit {
			return nil
		}
		mid := big.Start + big.Done + big.remaining()/2
		np := &dlPart{Start: mid, End: big.End}
		big.End = mid
		// 保持按位置排好，存进度时各段首尾相接
		parts := make([]*dlPart, 0, len(d.st.Parts)+1)
		for _, p := range d.st.Parts {
			parts = append(parts, p)
			if p == big {
				parts = append(parts, np)
			}
		}
		d.st.Parts = parts
		return np
	}

	var wg sync.WaitGroup
	for w := 0; w < d.threads; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				p := take()
				if p == nil {
					return
				}
				if err := d.fetchPart(ctx, f, p); err != nil {
					if errors.Is(err, errNoRange) {
						noRange.Store(true)
						cancel()
					}
					return
				}
			}
		}()
	}
	wg.Wait()
	if noRange.Load() {
		return errNoRange
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	d.mu.Lock()
	left := int64(0)
	for _, p := range d.st.Parts {
		left += p.remaining()
	}
	d.mu.Unlock()
	if left > 0 {
		return fmt.Errorf("还有 %d 字节没下完", left)
	}
	return f.Sync()
}

// fetchPart 下完这一段才返回；断了就从断点接着要，退避重试，不设次数上限
func (d *downloader) fetchPart(ctx context.Context, f *os.File, p *dlPart) error {
	wait := updateRetryMin
	for {
		d.mu.Lock()
		start, end := p.Start+p.Done, p.End-1
		d.mu.Unlock()
		if start > end {
			return nil
		}
		src := d.nextSource()
		got, err := d.fetchRange(ctx, src, start, end, func(b []byte) (bool, error) {
			// 这段的结尾可能被别的连接切走了一半，只写到当前结尾
			d.mu.Lock()
			off := p.Start + p.Done
			room := p.End - off
			d.mu.Unlock()
			n := min(int64(len(b)), room)
			if n > 0 {
				if _, err := f.WriteAt(b[:n], off); err != nil {
					return false, err
				}
				d.mu.Lock()
				p.Done += n
				d.mu.Unlock()
			}
			return n == room, nil
		})
		d.mu.Lock()
		left := p.remaining()
		d.mu.Unlock()
		if left <= 0 {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, errNoRange) {
			return err
		}
		if got > 0 {
			wait = updateRetryMin // 有进展就不加长等待
		}
		if err == nil {
			err = errors.New("连接提前结束")
		}
		d.reconnects.Add(1)
		dbg("[更新] 分段 %d-%d 断了（已下的部分保留），%s 后从 %s 接着下: %v", start, end, fmtDur(wait), srcHost(d.peekSource()), err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = minDur(wait*2, updateRetryMax)
	}
}

func (d *downloader) peekSource() string {
	return d.sources[int(d.srcTurn.Load()%uint64(len(d.sources)))]
}

// fetchRange 要 [start,end]，收到的数据交给 sink；sink 返回 true 表示够了可以停
func (d *downloader) fetchRange(ctx context.Context, src string, start, end int64, sink func([]byte) (bool, error)) (int64, error) {
	resp, cancel, err := d.get(ctx, src, fmt.Sprintf("bytes=%d-%d", start, end))
	if err != nil {
		return 0, err
	}
	defer cancel()
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if s := parseContentRangeStart(resp.Header.Get("Content-Range")); s != start {
			return 0, fmt.Errorf("服务器给的分段位置不对（%d≠%d）", s, start)
		}
	case http.StatusOK:
		return 0, errNoRange
	default:
		return 0, fmt.Errorf("%s 返回 %s", srcHost(src), resp.Status)
	}
	buf := make([]byte, 32<<10)
	var got int64
	limit := end - start + 1
	for got < limit {
		n, rerr := resp.Body.Read(buf[:min(int64(len(buf)), limit-got)])
		if n > 0 {
			got += int64(n)
			stop, werr := sink(buf[:n])
			if werr != nil {
				return got, werr
			}
			if stop {
				return got, nil
			}
		}
		if rerr != nil {
			if got >= limit {
				break
			}
			if rerr == io.EOF {
				return got, io.ErrUnexpectedEOF
			}
			return got, rerr
		}
	}
	return got, nil
}

// runSingle 单线程：从已下位置接着要（服务器不认 Range 就从头来）
func (d *downloader) runSingle(ctx context.Context) error {
	wait := updateRetryMin
	for {
		d.mu.Lock()
		off, total := d.st.Done[0], d.st.Size
		d.mu.Unlock()
		if total > 0 && off >= total {
			return nil
		}
		src := d.nextSource()
		err := d.singleOnce(ctx, src, off)
		if err == nil {
			return nil
		}
		if errors.Is(err, errRestartDL) {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d.mu.Lock()
		progressed := d.st.Done[0] > off
		d.mu.Unlock()
		if progressed {
			wait = updateRetryMin
		}
		d.reconnects.Add(1)
		log.Printf("[更新] 下载中断（%s 后接着下）: %v", fmtDur(wait), err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = minDur(wait*2, updateRetryMax)
	}
}

func (d *downloader) singleOnce(ctx context.Context, src string, off int64) error {
	rng := ""
	if off > 0 {
		rng = fmt.Sprintf("bytes=%d-", off)
	}
	resp, cancel, err := d.get(ctx, src, rng)
	if err != nil {
		return err
	}
	defer cancel()
	defer resp.Body.Close()

	flags := os.O_WRONLY | os.O_CREATE
	switch {
	case resp.StatusCode == http.StatusPartialContent && off > 0 && parseContentRangeStart(resp.Header.Get("Content-Range")) == off:
	case resp.StatusCode == http.StatusOK:
		if off > 0 {
			log.Printf("[更新] 服务器不支持续传，从头重新下")
		}
		flags |= os.O_TRUNC
		off = 0
		d.mu.Lock()
		d.st.Done[0] = 0
		if resp.ContentLength > 0 {
			d.st.Size = resp.ContentLength
		}
		d.mu.Unlock()
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		d.mu.Lock()
		d.st.Done[0] = 0
		d.mu.Unlock()
		os.Remove(d.path)
		return errRestartDL
	default:
		return fmt.Errorf("%s 返回 %s", srcHost(src), resp.Status)
	}
	f, err := os.OpenFile(d.path, flags, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return err
	}
	buf := make([]byte, 32<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := f.Write(buf[:n]); werr != nil {
				return werr
			}
			d.mu.Lock()
			d.st.Done[0] += int64(n)
			d.mu.Unlock()
		}
		if rerr == io.EOF {
			d.mu.Lock()
			done, total := d.st.Done[0], d.st.Size
			if total <= 0 {
				d.st.Size = done
			}
			d.mu.Unlock()
			if total > 0 && done < total {
				return io.ErrUnexpectedEOF
			}
			return f.Sync()
		}
		if rerr != nil {
			return rerr
		}
	}
}

// get 发请求；返回的 body 带「卡住检测」：连续 updateStallTimeout 没数据就断开（调用方会重连）
func (d *downloader) get(ctx context.Context, src, rng string) (*http.Response, context.CancelFunc, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, "GET", src, nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	req.Header.Set("User-Agent", updateUA)
	req.Header.Set("Accept-Encoding", "identity")
	if rng != "" {
		req.Header.Set("Range", rng)
	}
	resp, err := d.client.Do(req)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	resp.Body = newStallReader(resp.Body, updateStallTimeout, cancel)
	return resp, cancel, nil
}

// stallReader 读不到数据超过 timeout 就取消请求
type stallReader struct {
	r     io.ReadCloser
	timer *time.Timer
	d     time.Duration
	hit   atomic.Bool
}

func newStallReader(r io.ReadCloser, d time.Duration, cancel context.CancelFunc) *stallReader {
	s := &stallReader{r: r, d: d}
	s.timer = time.AfterFunc(d, func() { s.hit.Store(true); cancel() })
	return s
}

func (s *stallReader) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	if n > 0 {
		s.timer.Reset(s.d)
	}
	if err != nil && err != io.EOF && s.hit.Load() {
		err = fmt.Errorf("%s 没收到数据，断开重连", fmtDur(s.d))
	}
	return n, err
}

func (s *stallReader) Close() error {
	s.timer.Stop()
	return s.r.Close()
}

// ---------------- 小工具 ----------------

func parseContentRangeTotal(cr string) int64 {
	// bytes 0-0/12345
	if i := strings.LastIndex(cr, "/"); i >= 0 {
		n, err := strconv.ParseInt(strings.TrimSpace(cr[i+1:]), 10, 64)
		if err == nil {
			return n
		}
	}
	return -1
}

func parseContentRangeStart(cr string) int64 {
	cr = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(cr), "bytes"))
	if i := strings.Index(cr, "-"); i > 0 {
		n, err := strconv.ParseInt(strings.TrimSpace(cr[:i]), 10, 64)
		if err == nil {
			return n
		}
	}
	return -1
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

func logProgress(ver string) func(done, total int64, speed float64, threads int, reconnects int64) {
	return func(done, total int64, speed float64, threads int, reconnects int64) {
		pct, eta, tot := "", "", "?"
		if total > 0 {
			tot = fmtBytes(total)
			pct = fmt.Sprintf("%.0f%% ", float64(done)*100/float64(total))
			if speed > 0 {
				eta = "，大约还要 " + fmtDur(time.Duration(float64(total-done)/speed*float64(time.Second)))
			}
		}
		re := ""
		if reconnects > 0 {
			re = fmt.Sprintf("，断线自动重连过 %d 次", reconnects)
		}
		log.Printf("[更新] 下载新版 %s：%s(%s/%s)，速度 %s/s，%d 条连接%s%s",
			ver, pct, fmtBytes(done), tot, fmtBytes(int64(speed)), threads, re, eta)
	}
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}

func fmtDur(d time.Duration) string {
	switch {
	case d >= time.Hour:
		return fmt.Sprintf("%d小时%d分", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%d分%d秒", int(d.Minutes()), int(d.Seconds())%60)
	case d >= time.Second:
		return fmt.Sprintf("%d秒", int(d.Seconds()))
	}
	return "不到1秒"
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func srcHost(src string) string {
	if u, err := url.Parse(src); err == nil && u.Host != "" {
		return u.Host
	}
	return filepath.Base(src)
}
