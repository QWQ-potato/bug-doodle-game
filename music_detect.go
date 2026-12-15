package main

// 音乐识别（纯计算部分，和平台无关，方便在任何电脑上测试）
//
// 输入：电脑正在播放的声音（单声道 float32 采样，-1~1）。
// 每 20 毫秒算一帧频谱，每秒出一个判断，主要看两件事：
//   - 节奏感 beat：最近 6 秒「音头」（声音突然变强的地方）有没有规律地重复。
//     音乐有拍子，自相关在 0.3~1 秒（60~200 拍/分钟）的位置会冒出明显的峰；说话没有固定拍子。
//   - 音色稳定度 sim：相邻两帧的频谱有多像。音乐里的音会持续一会儿，说话的口型一直在变。
// 再扣掉「停顿」：说话句子之间会掉到很安静。
// 另外一直不变的声音（长鸣音、风扇、白噪音）音头没有起伏，直接排除。
// score = beat + 2×max(0, sim-0.85) - 0.5×pause，≥ 0.27 就算这一秒像音乐。
// 最近 8 秒里有 5 秒像音乐就算「在放音乐」，降到 2 秒以下才算停了，来回抖动不会反复触发。
// 阈值是拿流行、爵士、鼓打贝斯、圆舞曲、管弦乐和几段有声书朗读、带背景音乐的朗读调出来的。

import (
	"math"
	"math/cmplx"
	"sort"
)

const (
	musicFramesPerSec  = 50  // 每帧 20 毫秒
	musicBeatFrames    = 300 // 节奏看最近 6 秒
	musicHistoryBlocks = 8
	musicOnBlocks      = 5
	musicOffBlocks     = 2
	musicActiveDB      = -55.0 // 比这个还小算静音（dBFS）
	musicMinActivity   = 0.8
	musicScoreMin      = 0.27
	musicMaxSilenceMs  = 8000
	musicMinFluxCV     = 0.25
	musicMinFluxMean   = 1.0
)

// musicBlockStats 一秒钟的统计结果
type musicBlockStats struct {
	LevelDB  float64 // 这一秒平均音量 dBFS
	Activity float64 // 这一秒有声音的帧占比
	Beat     float64
	Sim      float64
	Pause    float64
	FluxCV   float64 // 最近 2 秒音头强度的起伏（持续嗡嗡声、白噪音几乎没有起伏）
	Score    float64
	Music    bool // 这一秒像不像音乐
}

type musicDetector struct {
	sampleRate int
	hop        int
	fftN       int
	window     []float64
	binLo      int
	binHi      int

	buf      []float32
	prevMag  []float64
	prevLog  []float64
	frameE   []float64 // 最近 6 秒每帧的能量 dB
	frameFx  []float64 // 每帧的音头强度（频谱通量）
	frameSim []float64 // 每帧和上一帧的频谱相似度
	inBlock  int

	history []bool
	playing bool

	onBlock      func(st musicBlockStats, playing bool) // 每秒回调一次
	onStateShift func(playing bool)                     // 音乐开始/停止时回调
}

func newMusicDetector(sampleRate int) *musicDetector {
	if sampleRate < 8000 {
		sampleRate = 48000
	}
	hop := sampleRate / musicFramesPerSec
	n := 256
	for n < hop {
		n *= 2
	}
	if n < 1024 && sampleRate >= 32000 {
		n = 1024
	}
	w := make([]float64, n)
	for i := range w {
		w[i] = 0.5 - 0.5*math.Cos(2*math.Pi*float64(i)/float64(n-1))
	}
	binHz := float64(sampleRate) / float64(n)
	lo := int(math.Ceil(100 / binHz))
	hi := int(math.Floor(5000 / binHz))
	if hi > n/2 {
		hi = n / 2
	}
	return &musicDetector{
		sampleRate: sampleRate, hop: hop, fftN: n, window: w,
		binLo: lo, binHi: hi,
	}
}

// Push 送入一段单声道采样
func (d *musicDetector) Push(samples []float32) {
	d.buf = append(d.buf, samples...)
	for len(d.buf) >= d.fftN {
		d.processFrame(d.buf[:d.fftN])
		d.buf = d.buf[d.hop:]
	}
	// 防止底层数组无限变长
	if cap(d.buf) > 8*d.fftN {
		d.buf = append([]float32(nil), d.buf...)
	}
}

// PushSilence 一段时间系统没在放任何声音（这时录音接口不给数据）
func (d *musicDetector) PushSilence(ms int) {
	if ms <= 0 {
		return
	}
	if ms > musicMaxSilenceMs {
		ms = musicMaxSilenceMs
	}
	d.Push(make([]float32, d.sampleRate*ms/1000))
}

func (d *musicDetector) processFrame(f []float32) {
	n := d.fftN
	x := make([]complex128, n)
	var e float64
	for i := 0; i < n; i++ {
		v := float64(f[i])
		e += v * v
		x[i] = complex(v*d.window[i], 0)
	}
	e /= float64(n)
	fft(x)

	nb := d.binHi - d.binLo + 1
	mag := make([]float64, nb)
	lg := make([]float64, nb)
	var norm float64
	for k := 0; k < nb; k++ {
		m := cmplx.Abs(x[d.binLo+k])
		mag[k] = m
		lg[k] = math.Log1p(m * 10)
		norm += m * m
	}
	norm = math.Sqrt(norm)

	flux, sim := 0.0, 1.0
	if d.prevMag != nil {
		var dot, pn float64
		for k := 0; k < nb; k++ {
			if dv := lg[k] - d.prevLog[k]; dv > 0 {
				flux += dv
			}
			dot += mag[k] * d.prevMag[k]
			pn += d.prevMag[k] * d.prevMag[k]
		}
		den := norm*math.Sqrt(pn) + 1e-9
		sim = dot / den
	}
	d.prevMag, d.prevLog = mag, lg

	d.frameE = pushCapped(d.frameE, powToDB(e+1e-12), musicBeatFrames)
	d.frameFx = pushCapped(d.frameFx, flux, musicBeatFrames)
	d.frameSim = pushCapped(d.frameSim, sim, musicBeatFrames)

	d.inBlock++
	if d.inBlock >= musicFramesPerSec {
		d.inBlock = 0
		d.addBlock(d.analyzeBlock())
	}
}

func pushCapped(s []float64, v float64, max int) []float64 {
	s = append(s, v)
	if len(s) > max {
		copy(s, s[len(s)-max:])
		s = s[:max]
	}
	return s
}

func powToDB(p float64) float64 {
	if p <= 1e-12 {
		return -120
	}
	return 10 * math.Log10(p)
}

func (d *musicDetector) analyzeBlock() musicBlockStats {
	var st musicBlockStats
	total := len(d.frameE)
	last := musicFramesPerSec
	if last > total {
		last = total
	}
	// 这一秒的音量、有声比例、频谱相似度
	var pw float64
	active := 0
	for i := total - last; i < total; i++ {
		pw += math.Pow(10, d.frameE[i]/10)
		if d.frameE[i] > musicActiveDB {
			active++
		}
		st.Sim += d.frameSim[i]
	}
	st.LevelDB = powToDB(pw / float64(last))
	st.Activity = float64(active) / float64(last)
	st.Sim /= float64(last)

	// 停顿：最近 6 秒比中位数安静 15 dB 以上的帧
	sorted := append([]float64(nil), d.frameE...)
	sort.Float64s(sorted)
	med := sorted[len(sorted)/2]
	quiet := 0
	for _, v := range d.frameE {
		if v < med-15 {
			quiet++
		}
	}
	st.Pause = float64(quiet) / float64(total)

	// 节奏：音头强度的自相关，在 0.3~1 秒的延迟里找最高的峰
	st.Beat = beatStrength(d.frameFx)

	// 起伏：一直不变的声音（长鸣音、风扇声、白噪音）不算音乐
	var fluxMean float64
	st.FluxCV, fluxMean = fluxVariation(d.frameFx, 2*musicFramesPerSec)

	st.Score = st.Beat + 2*math.Max(0, st.Sim-0.85) - 0.5*st.Pause
	// 至少要攒够 4 秒的数据才判断，免得刚开始数据太少乱报
	st.Music = total >= 4*musicFramesPerSec && st.Activity >= musicMinActivity &&
		st.FluxCV >= musicMinFluxCV && fluxMean >= musicMinFluxMean && st.Score >= musicScoreMin
	return st
}

// fluxVariation 最近 n 帧音头强度的变异系数（标准差/平均值）和平均值
func fluxVariation(fx []float64, n int) (cv, mean float64) {
	if len(fx) < n {
		n = len(fx)
	}
	if n == 0 {
		return 0, 0
	}
	w := fx[len(fx)-n:]
	for _, v := range w {
		mean += v
	}
	mean /= float64(n)
	var q float64
	for _, v := range w {
		q += (v - mean) * (v - mean)
	}
	return math.Sqrt(q/float64(n)) / (mean + 1e-9), mean
}

func beatStrength(fx []float64) float64 {
	n := len(fx)
	if n < 60 {
		return 0
	}
	var mean float64
	for _, v := range fx {
		mean += v
	}
	mean /= float64(n)
	c := make([]float64, n)
	for i, v := range fx {
		c[i] = v - mean
	}
	ac := func(lag int) float64 {
		var s float64
		for i := 0; i+lag < n; i++ {
			s += c[i] * c[i+lag]
		}
		return s
	}
	a0 := ac(0)
	if a0 <= 1e-9 {
		return 0
	}
	best := 0.0
	for lag := 15; lag <= 50 && lag < n; lag++ {
		if v := ac(lag) / a0; v > best {
			best = v
		}
	}
	return best
}

func (d *musicDetector) addBlock(st musicBlockStats) {
	d.history = append(d.history, st.Music)
	if len(d.history) > musicHistoryBlocks {
		d.history = d.history[len(d.history)-musicHistoryBlocks:]
	}
	cnt := 0
	for _, m := range d.history {
		if m {
			cnt++
		}
	}
	prev := d.playing
	if !d.playing && cnt >= musicOnBlocks {
		d.playing = true
	} else if d.playing && cnt <= musicOffBlocks {
		d.playing = false
	}
	if d.onBlock != nil {
		d.onBlock(st, d.playing)
	}
	if prev != d.playing && d.onStateShift != nil {
		d.onStateShift(d.playing)
	}
}

// fft 原地基 2 快速傅里叶变换（长度必须是 2 的幂）
func fft(a []complex128) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		ang := -2 * math.Pi / float64(size)
		wl := complex(math.Cos(ang), math.Sin(ang))
		for i := 0; i < n; i += size {
			w := complex(1, 0)
			for k := 0; k < size/2; k++ {
				u := a[i+k]
				v := a[i+k+size/2] * w
				a[i+k] = u + v
				a[i+k+size/2] = u - v
				w *= wl
			}
		}
	}
}
