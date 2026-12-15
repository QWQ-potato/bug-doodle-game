package main

// 听到音乐 → 有一定概率让场上所有虫子排成一排 / 围成一圈欢呼
//
// 结构：主程序另外启动一个自己（加 -music-probe 参数）当「音乐识别子进程」，
// 子进程负责录电脑正在播放的声音并判断是不是音乐，一行一行把结果写回来。
// 这样就算某台电脑的声卡驱动有怪问题，坏的也只是子进程：主程序照常连直播间、跑游戏，
// 子进程挂了会过一会儿重试，连续失败几次就安静地放弃，不会刷屏，也不会影响直播。

import (
	"bufio"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ===================== 子进程：录音 + 判断 =====================

// runMusicProbe 子进程入口。输出协议（每行一条）：
//
//	READY <描述>        录音开起来了
//	STAT <音量> <节奏> <相似度> <停顿> <起伏> <得分> <这秒像音乐 0/1> <在放音乐 0/1>
//	MUSIC 1 / MUSIC 0  音乐开始 / 停止
//	ERR <原因>          这次录音出错（会自己重试）
func runMusicProbe() {
	out := bufio.NewWriter(os.Stdout)
	var outMu sync.Mutex
	emit := func(format string, args ...any) {
		outMu.Lock()
		defer outMu.Unlock()
		fmt.Fprintf(out, format+"\n", args...)
		if err := out.Flush(); err != nil {
			os.Exit(0) // 主程序已经关了
		}
	}
	// 主程序关掉（或崩了）时 stdin 会断开，子进程跟着退出，不会留在后台
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}()

	var det *musicDetector
	fails := 0
	for {
		err := captureLoopback(10*time.Minute,
			func(sampleRate int, desc string) {
				if det == nil || det.sampleRate != sampleRate {
					det = newMusicDetector(sampleRate)
					det.onBlock = func(st musicBlockStats, playing bool) {
						emit("STAT %.0f %.2f %.2f %.2f %.2f %.2f %d %d", st.LevelDB, st.Beat, st.Sim, st.Pause, st.FluxCV, st.Score, b2i(st.Music), b2i(playing))
					}
					det.onStateShift = func(playing bool) { emit("MUSIC %d", b2i(playing)) }
				}
				emit("READY %s", desc)
			},
			func(s []float32) { det.Push(s) },
			func(ms int) { det.PushSilence(ms) },
		)
		if err == nil {
			fails = 0 // 正常录满 10 分钟，重新打开默认设备
			continue
		}
		fails++
		emit("ERR %s", strings.ReplaceAll(err.Error(), "\n", " "))
		if fails >= 5 || !musicCaptureSupported {
			os.Exit(2)
		}
		time.Sleep(5 * time.Second)
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// ===================== 主程序：看着子进程 + 掷骰子 =====================

type musicCheerer struct {
	mu        sync.Mutex
	rules     *Rules
	hub       *WSHub
	playing   bool
	lastRoll  time.Time
	lastCheer time.Time
}

func (m *musicCheerer) cooldown() time.Duration {
	return time.Duration(m.rules.MusicCheerCooldownSec) * time.Second
}

// roll 掷一次骰子，中了就让虫子欢呼。调用前要拿着锁
func (m *musicCheerer) roll(reason string) {
	now := time.Now()
	m.lastRoll = now
	if !m.lastCheer.IsZero() && now.Sub(m.lastCheer) < m.cooldown() {
		return
	}
	if rand.Float64() >= m.rules.MusicCheerChance {
		log.Printf("[音乐] %s，这次没抽中欢呼（概率 %.0f%%）", reason, m.rules.MusicCheerChance*100)
		return
	}
	m.lastCheer = now
	mode := pickCheerFormation(m.rules.MusicCheerFormation)
	log.Printf("[音乐] %s → 小伙伴们%s欢呼！", reason, map[string]string{"line": "排成一排", "circle": "围成一圈"}[mode])
	m.hub.Broadcast(GameEvent{Type: "music_cheer", Mode: mode})
}

func pickCheerFormation(pref string) string {
	switch pref {
	case "line", "circle":
		return pref
	}
	if rand.Intn(2) == 0 {
		return "line"
	}
	return "circle"
}

func (m *musicCheerer) setPlaying(p bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if p == m.playing {
		return
	}
	m.playing = p
	if p {
		m.roll("听到音乐了")
	} else {
		log.Printf("[音乐] 音乐停了")
	}
}

// tick 一直在放音乐时，每隔冷却时间再掷一次
func (m *musicCheerer) tick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.playing && time.Since(m.lastRoll) >= m.cooldown() {
		m.roll("音乐还在放")
	}
}

// startMusicWatcher 启动音乐识别（config.json 里 "music_cheer": false 可以关掉）
func startMusicWatcher(rules *Rules, hub *WSHub, exePath string) {
	if !rules.musicCheerOn() {
		log.Printf("[音乐] 听歌欢呼已关闭（config.json 里 music_cheer 为 false）")
		return
	}
	if !musicCaptureSupported {
		log.Printf("[音乐] 自动听歌只支持 Windows，这台电脑不开启（可以用 /api/mock?action=music 测试欢呼）")
		return
	}
	m := &musicCheerer{rules: rules, hub: hub}
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[音乐] 音乐识别出错已关闭，不影响游戏：%v", r)
			}
		}()
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for range t.C {
			m.tick()
		}
	}()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[音乐] 音乐识别出错已关闭，不影响游戏：%v", r)
			}
		}()
		const maxStarts = 5
		for attempt := 1; attempt <= maxStarts; attempt++ {
			ready := runMusicProbeChild(exePath, m)
			m.setPlaying(false)
			if ready {
				attempt = 0 // 正常工作过一段时间，重新计数
			}
			if attempt >= maxStarts {
				break
			}
			time.Sleep(30 * time.Second)
		}
		log.Printf("[音乐] 这台电脑上听不到播放的声音，听歌欢呼先关掉了（游戏其他功能不受影响）")
	}()
	log.Printf("[音乐] 听歌欢呼已开启：听到音乐有 %.0f%% 概率让小伙伴排队/围圈欢呼，至少隔 %d 秒一次",
		rules.MusicCheerChance*100, rules.MusicCheerCooldownSec)
}

// runMusicProbeChild 跑一次子进程直到它退出；返回子进程有没有成功开始录音过
func runMusicProbeChild(exePath string, m *musicCheerer) (ready bool) {
	cmd := exec.Command(exePath, "-music-probe")
	hideChildWindow(cmd)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return false
	}
	defer stdin.Close()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false
	}
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		log.Printf("[音乐] 启动音乐识别失败：%v", err)
		return false
	}
	lastErr := ""
	sc := bufio.NewScanner(stdout)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "READY "):
			if !ready {
				log.Printf("[音乐] 正在听电脑播放的声音（%s）", strings.TrimPrefix(line, "READY "))
			}
			ready = true
		case line == "MUSIC 1":
			m.setPlaying(true)
		case line == "MUSIC 0":
			m.setPlaying(false)
		case strings.HasPrefix(line, "ERR "):
			lastErr = strings.TrimPrefix(line, "ERR ")
			dbg("[音乐] 录音出错：%s", lastErr)
		case strings.HasPrefix(line, "STAT "):
			dbg("[音乐] 音量/节奏/相似度/停顿/起伏/得分/像音乐/在放: %s", strings.TrimPrefix(line, "STAT "))
		}
	}
	err = cmd.Wait()
	if lastErr != "" {
		log.Printf("[音乐] 音乐识别暂停：%s（稍后自动重试，不影响游戏）", lastErr)
	} else if err != nil {
		log.Printf("[音乐] 音乐识别意外退出：%v（稍后自动重试，不影响游戏）", err)
	}
	return ready
}
