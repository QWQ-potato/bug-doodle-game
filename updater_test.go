package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"sync/atomic"
	"testing"
	"time"
)

// fakeAssetServer 模拟发布页的下载地址：可以限速、断线、卡住、不支持 Range
type fakeAssetServer struct {
	data       []byte
	noRange    bool
	rate       int   // 每条连接每秒字节数，0 不限
	dropAfter  int64 // 每次请求发这么多字节后掐断连接，0 不掐
	dropFirstN int32 // 只对前 N 个请求掐断，0 表示一直掐
	stallFirst int32 // 前 N 个请求发出响应头后一直不发数据
	failStatus int   // 一直返回这个状态码（模拟坏掉的加速站）

	reqs, cur, maxCur, sent atomic.Int64
}

func (s *fakeAssetServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := int32(s.reqs.Add(1))
	c := s.cur.Add(1)
	defer s.cur.Add(-1)
	for {
		m := s.maxCur.Load()
		if c <= m || s.maxCur.CompareAndSwap(m, c) {
			break
		}
	}
	if s.failStatus != 0 {
		http.Error(w, "bad", s.failStatus)
		return
	}
	start, end := int64(0), int64(len(s.data)-1)
	status := http.StatusOK
	if rng := r.Header.Get("Range"); rng != "" && !s.noRange {
		spec := strings.TrimPrefix(rng, "bytes=")
		a, b, _ := strings.Cut(spec, "-")
		start, _ = strconv.ParseInt(a, 10, 64)
		if b != "" {
			end, _ = strconv.ParseInt(b, 10, 64)
		}
		if start >= int64(len(s.data)) {
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		end = min(end, int64(len(s.data)-1))
		status = http.StatusPartialContent
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(s.data)))
	}
	if !s.noRange {
		w.Header().Set("Accept-Ranges", "bytes")
	}
	w.Header().Set("Content-Length", strconv.FormatInt(end-start+1, 10))
	w.WriteHeader(status)
	fl := w.(http.Flusher)
	fl.Flush()
	if s.stallFirst > 0 && n <= s.stallFirst {
		<-r.Context().Done()
		return
	}
	drop := s.dropAfter > 0 && (s.dropFirstN == 0 || n <= s.dropFirstN)
	var sentHere int64
	pos := start
	step := int64(8 << 10)
	for pos <= end {
		k := min(step, end-pos+1)
		if drop && sentHere+k > s.dropAfter {
			k = s.dropAfter - sentHere
			if k > 0 {
				w.Write(s.data[pos : pos+k])
				s.sent.Add(k)
			}
			fl.Flush()
			panic(http.ErrAbortHandler) // 直接掐断连接
		}
		if _, err := w.Write(s.data[pos : pos+k]); err != nil {
			return
		}
		fl.Flush()
		s.sent.Add(k)
		sentHere += k
		pos += k
		if s.rate > 0 {
			time.Sleep(time.Duration(float64(k) / float64(s.rate) * float64(time.Second)))
		}
	}
}

func fastUpdateTimings(t *testing.T) {
	t.Helper()
	oldChunk, oldStall, oldMin, oldMax, oldEvery := updateChunkSize, updateStallTimeout, updateRetryMin, updateRetryMax, updateProgressEvery
	updateChunkSize = 128 << 10
	updateStallTimeout = 400 * time.Millisecond
	updateRetryMin = 20 * time.Millisecond
	updateRetryMax = 100 * time.Millisecond
	updateProgressEvery = time.Second
	t.Cleanup(func() {
		updateChunkSize, updateStallTimeout, updateRetryMin, updateRetryMax, updateProgressEvery = oldChunk, oldStall, oldMin, oldMax, oldEvery
	})
}

func randomBlob(t *testing.T, n int) ([]byte, string) {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return b, hex.EncodeToString(h[:])
}

func newTestDownloader(t *testing.T, srcs []string, size int64, threads int) *downloader {
	return &downloader{
		client:  newUpdateHTTPClient(UpdateConfig{}),
		sources: srcs,
		key:     "v9.9.9|test",
		size:    size,
		path:    filepath.Join(t.TempDir(), "game.exe.download"),
		threads: threads,
	}
}

func checkFile(t *testing.T, path, want string, size int) {
	t.Helper()
	got, n, err := fileSHA256(path)
	if err != nil {
		t.Fatal(err)
	}
	if n != int64(size) || got != want {
		t.Fatalf("文件不对：%d 字节 sha=%s，期望 %d 字节 sha=%s", n, got, size, want)
	}
}

// 支持 Range、限速、频繁断线：并发分段下完，内容一致
func TestDownloadConcurrentWithDrops(t *testing.T) {
	fastUpdateTimings(t)
	data, sum := randomBlob(t, 2<<20+12345)
	srv := &fakeAssetServer{data: data, rate: 1 << 20, dropAfter: 50 << 10}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	d := newTestDownloader(t, []string{ts.URL + "/game.exe"}, int64(len(data)), 4)
	start := time.Now()
	if err := d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkFile(t, d.path, sum, len(data))
	t.Logf("用时 %v，请求 %d 次，断线重连 %d 次，最多同时 %d 条连接，服务器共发 %s（文件 %s）",
		time.Since(start).Round(time.Millisecond), srv.reqs.Load(), d.reconnects.Load(), srv.maxCur.Load(), fmtBytes(srv.sent.Load()), fmtBytes(int64(len(data))))
	if srv.maxCur.Load() < 2 {
		t.Fatalf("没有并发下载（最多同时 %d 条连接）", srv.maxCur.Load())
	}
	if srv.sent.Load() > int64(len(data))+int64(len(data))/10 {
		t.Fatalf("断线后重复下载太多：发了 %d 字节", srv.sent.Load())
	}
}

// 服务器不支持 Range：退回单线程，前几次断线从头来，最后下完
func TestDownloadNoRangeFallback(t *testing.T) {
	fastUpdateTimings(t)
	data, sum := randomBlob(t, 1<<20+777)
	srv := &fakeAssetServer{data: data, noRange: true, dropAfter: 300 << 10, dropFirstN: 3}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	d := newTestDownloader(t, []string{ts.URL + "/game.exe"}, int64(len(data)), 4)
	if err := d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkFile(t, d.path, sum, len(data))
	if srv.maxCur.Load() != 1 {
		t.Fatalf("不支持 Range 时应该单线程，实际最多 %d 条", srv.maxCur.Load())
	}
	t.Logf("请求 %d 次后下完", srv.reqs.Load())
}

// 连续一段时间收不到数据：断开重连，不放弃
func TestDownloadStallReconnect(t *testing.T) {
	fastUpdateTimings(t)
	data, sum := randomBlob(t, 600<<10)
	srv := &fakeAssetServer{data: data, stallFirst: 3}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	d := newTestDownloader(t, []string{ts.URL + "/game.exe"}, int64(len(data)), 2)
	if err := d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkFile(t, d.path, sum, len(data))
}

// 下到一半关掉程序，再开：接着下，不重头来
func TestDownloadResumeAfterRestart(t *testing.T) {
	fastUpdateTimings(t)
	data, sum := randomBlob(t, 2<<20)
	srv := &fakeAssetServer{data: data, rate: 200 << 10}
	ts := httptest.NewServer(srv)
	defer ts.Close()

	d1 := newTestDownloader(t, []string{ts.URL + "/game.exe"}, int64(len(data)), 4)
	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	if err := d1.run(ctx); err == nil {
		t.Fatal("应该还没下完")
	}
	cancel()
	half := d1.doneBytes()
	if half <= 0 || half >= int64(len(data)) {
		t.Fatalf("第一次下了 %d 字节，不像下到一半", half)
	}
	sentBefore := srv.sent.Load()

	d2 := newTestDownloader(t, []string{ts.URL + "/game.exe"}, int64(len(data)), 4)
	d2.path = d1.path
	if err := d2.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkFile(t, d2.path, sum, len(data))
	second := srv.sent.Load() - sentBefore
	t.Logf("第一次下了 %s，重开后只补了 %s", fmtBytes(half), fmtBytes(second))
	if second > int64(len(data))-half+(64<<10) {
		t.Fatalf("没有续传：重开后又下了 %d 字节", second)
	}
}

// 坏掉的加速站和好的原地址轮流用，照样下完
func TestDownloadMirrorRotation(t *testing.T) {
	fastUpdateTimings(t)
	data, sum := randomBlob(t, 1<<20)
	bad := httptest.NewServer(&fakeAssetServer{data: data, failStatus: http.StatusBadGateway})
	defer bad.Close()
	good := httptest.NewServer(&fakeAssetServer{data: data})
	defer good.Close()

	d := newTestDownloader(t, []string{bad.URL + "/x", good.URL + "/game.exe"}, int64(len(data)), 3)
	if err := d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkFile(t, d.path, sum, len(data))
}

// 很慢也不放弃：每秒 64KB，比旧版 5 分钟总超时换算的速度还慢的情况也能一直下
func TestDownloadVerySlowNoDeadline(t *testing.T) {
	fastUpdateTimings(t)
	updateStallTimeout = 2 * time.Second
	data, sum := randomBlob(t, 160<<10)
	srv := &fakeAssetServer{data: data, rate: 32 << 10}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	d := newTestDownloader(t, []string{ts.URL + "/game.exe"}, int64(len(data)), 1)
	if err := d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkFile(t, d.path, sum, len(data))
}

// 只剩最后一段时，空下来的连接会帮忙分担，不会变成单线程慢慢磨
func TestDownloadTailSplit(t *testing.T) {
	fastUpdateTimings(t)
	data, sum := randomBlob(t, int(updateChunkSize)*2+1000) // 3 段，4 条连接
	srv := &fakeAssetServer{data: data, rate: 100 << 10}
	ts := httptest.NewServer(srv)
	defer ts.Close()
	d := newTestDownloader(t, []string{ts.URL + "/game.exe"}, int64(len(data)), 4)
	if err := d.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkFile(t, d.path, sum, len(data))
	d.mu.Lock()
	parts := len(d.st.Parts)
	d.mu.Unlock()
	t.Logf("3 段被分成了 %d 段，最多同时 %d 条连接，服务器共发 %s（文件 %s）", parts, srv.maxCur.Load(), fmtBytes(srv.sent.Load()), fmtBytes(int64(len(data))))
	if srv.maxCur.Load() < 4 || parts <= 3 {
		t.Fatalf("最后几段没有分给空闲连接：最多 %d 条连接，%d 段", srv.maxCur.Load(), parts)
	}
}

func TestUpdateSources(t *testing.T) {
	orig := "https://github.com/QWQ-potato/bug-doodle-game/releases/download/v1/a.exe"
	u := &updater{cfg: UpdateConfig{Mirrors: []string{"https://m1.example/", " ", "https://m2.example/get?u={url}"}}}
	got := u.sources(orig)
	want := []string{orig, "https://m1.example/" + orig, "https://m2.example/get?u=" + orig}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v want %v", got, want)
	}
	u.cfg.NoDirect = true
	if got := u.sources(orig); len(got) != 2 || got[0] != want[1] {
		t.Fatalf("no_direct: %v", got)
	}
	u.cfg.Mirrors = nil
	if got := u.sources(orig); len(got) != 1 || got[0] != orig {
		t.Fatalf("没有加速地址时 no_direct 应该被忽略: %v", got)
	}
}

func TestContentRangeParse(t *testing.T) {
	if parseContentRangeTotal("bytes 0-0/18273645") != 18273645 || parseContentRangeStart("bytes 1048576-2097151/18273645") != 1048576 {
		t.Fatal("Content-Range 解析不对")
	}
}

// 下好的新版（exe.new）大小或校验值对不上时不能换上
func TestApplyStagedRejectsBadFile(t *testing.T) {
	old := Version
	Version = "v1.0.0"
	defer func() { Version = old }()
	dir := t.TempDir()
	exe := filepath.Join(dir, "game.exe")
	os.WriteFile(exe, []byte("old"), 0o755)
	os.WriteFile(exe+".new", []byte("broken"), 0o755)
	os.WriteFile(exe+".new.json", []byte(`{"version":"v1.0.1","size":6,"sha256":"00"}`), 0o644)
	applyStagedUpdate(exe) // 校验不过，应该删掉并返回
	if _, err := os.Stat(exe + ".new"); !os.IsNotExist(err) {
		t.Fatal("坏的 exe.new 应该被删掉")
	}
	if b, _ := os.ReadFile(exe); string(b) != "old" {
		t.Fatal("原程序不应该被动")
	}
}
