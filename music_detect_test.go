package main

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testSR = 48000

func runDetector(samples []float32) (musicBlocks, blocks int, everOn bool) {
	d := newMusicDetector(testSR)
	d.onBlock = func(st musicBlockStats, playing bool) {
		blocks++
		if st.Music {
			musicBlocks++
		}
	}
	d.onStateShift = func(p bool) {
		if p {
			everOn = true
		}
	}
	// 模拟录音接口一次给 10 毫秒
	for len(samples) > 0 {
		n := testSR / 100
		if n > len(samples) {
			n = len(samples)
		}
		d.Push(samples[:n])
		samples = samples[n:]
	}
	return
}

// 合成一段「音乐」：每 0.25 秒换一个和弦音，0.5 秒一下底鼓，夹着踩镲
func synthMusic(sec float64) []float32 {
	r := rand.New(rand.NewSource(1))
	notes := []float64{261.6, 329.6, 392.0, 440.0, 349.2, 293.7, 392.0, 523.3}
	n := int(sec * testSR)
	out := make([]float32, n)
	for i := 0; i < n; i++ {
		t := float64(i) / testSR
		step := int(t / 0.25)
		f := notes[step%len(notes)]
		local := math.Mod(t, 0.25)
		env := math.Exp(-3 * local)
		v := 0.18 * env * (math.Sin(2*math.Pi*f*t) + 0.5*math.Sin(4*math.Pi*f*t) + 0.25*math.Sin(6*math.Pi*f*t))
		v += 0.08 * math.Sin(2*math.Pi*f/2*t) // 低音
		kt := math.Mod(t, 0.5)
		v += 0.5 * math.Sin(2*math.Pi*55*kt) * math.Exp(-18*kt)
		ht := math.Mod(t+0.25, 0.5)
		v += 0.06 * (r.Float64() - 0.5) * math.Exp(-60*ht)
		out[i] = float32(v)
	}
	return out
}

func TestMusicDetectSynthMusic(t *testing.T) {
	m, b, on := runDetector(synthMusic(20))
	if !on || m < b/2 {
		t.Fatalf("合成音乐没认出来：%d/%d 秒像音乐, on=%v", m, b, on)
	}
}

func TestMusicDetectSteadySounds(t *testing.T) {
	n := 20 * testSR
	tone := make([]float32, n)
	noise := make([]float32, n)
	r := rand.New(rand.NewSource(2))
	for i := range tone {
		tone[i] = float32(0.3 * math.Sin(2*math.Pi*440*float64(i)/testSR))
		noise[i] = float32(0.2 * (r.Float64() - 0.5))
	}
	for name, s := range map[string][]float32{"长鸣音": tone, "白噪音": noise, "静音": make([]float32, n)} {
		if _, _, on := runDetector(s); on {
			t.Errorf("%s 被误认成音乐", name)
		}
	}
}

func TestMusicDetectSilenceGapStopsMusic(t *testing.T) {
	d := newMusicDetector(testSR)
	playing := false
	d.onStateShift = func(p bool) { playing = p }
	d.Push(synthMusic(15))
	if !playing {
		t.Fatal("音乐没开始")
	}
	for i := 0; i < 10; i++ {
		d.PushSilence(1000)
	}
	if playing {
		t.Fatal("静音 10 秒后应该认为音乐停了")
	}
}

// 用真实录音校准：MUSIC_CALIB_DIR 里放 48kHz 单声道 float32 原始文件（*.raw）
// ffmpeg -i 某首歌.mp3 -ac 1 -ar 48000 -f f32le 某首歌.raw
func TestMusicCalibFiles(t *testing.T) {
	dir := os.Getenv("MUSIC_CALIB_DIR")
	if dir == "" {
		t.Skip("设置 MUSIC_CALIB_DIR 后才跑")
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.raw"))
	for _, f := range files {
		raw, _ := os.ReadFile(f)
		s := make([]float32, len(raw)/4)
		for i := range s {
			s[i] = math.Float32frombits(binary.LittleEndian.Uint32(raw[i*4:]))
		}
		d := newMusicDetector(testSR)
		var line strings.Builder
		on := false
		d.onBlock = func(st musicBlockStats, playing bool) {
			if st.Music {
				line.WriteByte('M')
			} else {
				line.WriteByte('.')
			}
		}
		d.onStateShift = func(p bool) {
			if p {
				on = true
			}
		}
		d.Push(s)
		fmt.Printf("%-50s 识别为音乐=%v  %s\n", filepath.Base(f), on, line.String())
	}
}
