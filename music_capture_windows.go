//go:build windows && amd64

package main

// Windows 上「听」电脑正在播放的声音（WASAPI 环回录音，系统自带，不用装任何东西）。
// 录的是默认播放设备的声音（主播放的歌、视频、游戏声），不会录麦克风。
// 这段代码只在「音乐识别子进程」里跑：就算哪台电脑的声卡驱动出了怪问题，
// 最多是子进程退出，主程序和游戏完全不受影响。

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

const musicCaptureSupported = true

type winGUID struct {
	Data1 uint32
	Data2 uint16
	Data3 uint16
	Data4 [8]byte
}

var (
	clsidMMDeviceEnumerator = winGUID{0xBCDE0395, 0xE52F, 0x467C, [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator  = winGUID{0xA95664D2, 0x9614, 0x4F35, [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidIAudioClient         = winGUID{0x1CB9AD4C, 0xDBFA, 0x4C32, [8]byte{0xB1, 0x78, 0xC2, 0xF5, 0x68, 0xA7, 0x03, 0xB2}}
	iidIAudioCaptureClient  = winGUID{0xC8ADBD64, 0xE71E, 0x48A0, [8]byte{0xA4, 0xDE, 0x18, 0x5C, 0x39, 0x5C, 0xD3, 0x17}}
	ksSubtypeIEEEFloat      = winGUID{0x00000003, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}
	ksSubtypePCM            = winGUID{0x00000001, 0x0000, 0x0010, [8]byte{0x80, 0x00, 0x00, 0xAA, 0x00, 0x38, 0x9B, 0x71}}

	modOle32             = syscall.NewLazyDLL("ole32.dll")
	procCoInitializeEx   = modOle32.NewProc("CoInitializeEx")
	procCoUninitialize   = modOle32.NewProc("CoUninitialize")
	procCoCreateInstance = modOle32.NewProc("CoCreateInstance")
	procCoTaskMemFree    = modOle32.NewProc("CoTaskMemFree")
)

const (
	clsctxAll                = 0x17
	eRender                  = 0
	eConsole                 = 0
	audclntShareModeShared   = 0
	audclntStreamFlagsLoop   = 0x00020000
	audclntBufferFlagsSilent = 0x2
	waveFormatPCM            = 1
	waveFormatIEEEFloat      = 3
	waveFormatExtensible     = 0xFFFE
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	CbSize         uint16
}

// comMethod 取 COM 对象虚表里第 idx 个函数
func comMethod(obj unsafe.Pointer, idx int) uintptr {
	vtbl := *(*unsafe.Pointer)(obj)
	return *(*uintptr)(unsafe.Add(vtbl, uintptr(idx)*unsafe.Sizeof(uintptr(0))))
}

func comRelease(obj unsafe.Pointer) {
	if obj != nil {
		syscall.SyscallN(comMethod(obj, 2), uintptr(obj))
	}
}

func hrFailed(hr uintptr) bool { return int32(uint32(hr)) < 0 }

func hrErr(step string, hr uintptr) error {
	return fmt.Errorf("%s 失败 (0x%08X)", step, uint32(hr))
}

type loopbackFormat struct {
	sampleRate int
	channels   int
	blockAlign int
	bits       int
	float      bool
}

func (f loopbackFormat) String() string {
	kind := "整数"
	if f.float {
		kind = "浮点"
	}
	return fmt.Sprintf("%dHz %d声道 %d位%s", f.sampleRate, f.channels, f.bits, kind)
}

func parseWaveFormat(p *waveFormatEx) (loopbackFormat, error) {
	f := loopbackFormat{
		sampleRate: int(p.SamplesPerSec),
		channels:   int(p.Channels),
		blockAlign: int(p.BlockAlign),
		bits:       int(p.BitsPerSample),
	}
	switch p.FormatTag {
	case waveFormatIEEEFloat:
		f.float = true
	case waveFormatPCM:
	case waveFormatExtensible:
		if p.CbSize < 22 {
			return f, errors.New("声音格式信息不完整")
		}
		sub := *(*winGUID)(unsafe.Add(unsafe.Pointer(p), 24))
		switch sub {
		case ksSubtypeIEEEFloat:
			f.float = true
		case ksSubtypePCM:
		default:
			return f, errors.New("不认识的声音格式")
		}
	default:
		return f, fmt.Errorf("不认识的声音格式 %d", p.FormatTag)
	}
	if f.channels <= 0 || f.sampleRate <= 0 || f.blockAlign <= 0 {
		return f, errors.New("声音格式数据不对")
	}
	if f.float && f.bits != 32 {
		return f, fmt.Errorf("不支持 %d 位浮点", f.bits)
	}
	if !f.float && f.bits != 16 && f.bits != 24 && f.bits != 32 {
		return f, fmt.Errorf("不支持 %d 位整数", f.bits)
	}
	if f.blockAlign < f.channels*f.bits/8 {
		return f, errors.New("声音格式数据不对")
	}
	return f, nil
}

// toMono 把一包多声道数据混成单声道 float32
func (f loopbackFormat) toMono(data []byte, frames int, out []float32) []float32 {
	out = out[:0]
	bps := f.bits / 8
	for i := 0; i < frames; i++ {
		base := i * f.blockAlign
		var sum float64
		for c := 0; c < f.channels; c++ {
			o := base + c*bps
			var v float64
			switch {
			case f.float:
				v = float64(math.Float32frombits(uint32(data[o]) | uint32(data[o+1])<<8 | uint32(data[o+2])<<16 | uint32(data[o+3])<<24))
			case f.bits == 16:
				v = float64(int16(uint16(data[o])|uint16(data[o+1])<<8)) / 32768
			case f.bits == 24:
				x := int32(uint32(data[o])<<8|uint32(data[o+1])<<16|uint32(data[o+2])<<24) >> 8
				v = float64(x) / 8388608
			default:
				v = float64(int32(uint32(data[o])|uint32(data[o+1])<<8|uint32(data[o+2])<<16|uint32(data[o+3])<<24)) / 2147483648
			}
			if math.IsNaN(v) || math.IsInf(v, 0) {
				v = 0
			}
			sum += v
		}
		out = append(out, float32(sum/float64(f.channels)))
	}
	return out
}

// captureLoopback 录默认播放设备的声音，最多录 maxDur 就返回（之后重新打开，
// 这样主播中途换了耳机/音箱也能跟上）。onReady 在格式确定后调用一次。
func captureLoopback(maxDur time.Duration, onReady func(sampleRate int, desc string), onSamples func([]float32), onSilence func(ms int)) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if err := procCoInitializeEx.Find(); err != nil {
		return fmt.Errorf("系统缺少 ole32：%v", err)
	}
	hr, _, _ := procCoInitializeEx.Call(0, 0) // COINIT_MULTITHREADED
	if hrFailed(hr) {
		return hrErr("初始化 COM", hr)
	}
	defer procCoUninitialize.Call()

	var enum unsafe.Pointer
	hr, _, _ = syscall.SyscallN(procCoCreateInstance.Addr(),
		uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, clsctxAll,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&enum)))
	if hrFailed(hr) || enum == nil {
		return hrErr("打开音频设备列表", hr)
	}
	defer comRelease(enum)

	var dev unsafe.Pointer
	hr, _, _ = syscall.SyscallN(comMethod(enum, 4), uintptr(enum), eRender, eConsole, uintptr(unsafe.Pointer(&dev)))
	if hrFailed(hr) || dev == nil {
		return hrErr("找默认播放设备", hr)
	}
	defer comRelease(dev)

	var client unsafe.Pointer
	hr, _, _ = syscall.SyscallN(comMethod(dev, 3), uintptr(dev), uintptr(unsafe.Pointer(&iidIAudioClient)), clsctxAll, 0, uintptr(unsafe.Pointer(&client)))
	if hrFailed(hr) || client == nil {
		return hrErr("打开播放设备", hr)
	}
	defer comRelease(client)

	var pwfx *waveFormatEx
	hr, _, _ = syscall.SyscallN(comMethod(client, 8), uintptr(client), uintptr(unsafe.Pointer(&pwfx)))
	if hrFailed(hr) || pwfx == nil {
		return hrErr("读声音格式", hr)
	}
	defer procCoTaskMemFree.Call(uintptr(unsafe.Pointer(pwfx)))
	format, err := parseWaveFormat(pwfx)
	if err != nil {
		return err
	}

	const bufferDuration = 10_000_000 // 1 秒（单位 100 纳秒）
	hr, _, _ = syscall.SyscallN(comMethod(client, 3), uintptr(client), audclntShareModeShared, audclntStreamFlagsLoop,
		bufferDuration, 0, uintptr(unsafe.Pointer(pwfx)), 0)
	if hrFailed(hr) {
		return hrErr("开启环回录音", hr)
	}

	var capture unsafe.Pointer
	hr, _, _ = syscall.SyscallN(comMethod(client, 14), uintptr(client), uintptr(unsafe.Pointer(&iidIAudioCaptureClient)), uintptr(unsafe.Pointer(&capture)))
	if hrFailed(hr) || capture == nil {
		return hrErr("拿录音接口", hr)
	}
	defer comRelease(capture)

	hr, _, _ = syscall.SyscallN(comMethod(client, 10), uintptr(client))
	if hrFailed(hr) {
		return hrErr("开始录音", hr)
	}
	defer syscall.SyscallN(comMethod(client, 11), uintptr(client))

	if onReady != nil {
		onReady(format.sampleRate, format.String())
	}

	start := time.Now()
	lastData := time.Now()
	mono := make([]float32, 0, 4800)
	for time.Since(start) < maxDur {
		time.Sleep(10 * time.Millisecond)
		got := false
		for {
			var packet uint32
			hr, _, _ = syscall.SyscallN(comMethod(capture, 5), uintptr(capture), uintptr(unsafe.Pointer(&packet)))
			if hrFailed(hr) {
				return hrErr("读录音数据", hr) // 设备被拔掉/换掉，外面会重新打开
			}
			if packet == 0 {
				break
			}
			var data *byte
			var frames, flags uint32
			hr, _, _ = syscall.SyscallN(comMethod(capture, 3), uintptr(capture),
				uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)), uintptr(unsafe.Pointer(&flags)), 0, 0)
			if hrFailed(hr) {
				return hrErr("取录音数据", hr)
			}
			if frames > 0 {
				if flags&audclntBufferFlagsSilent != 0 || data == nil {
					onSamples(make([]float32, frames))
				} else {
					buf := unsafe.Slice(data, int(frames)*format.blockAlign)
					mono = format.toMono(buf, int(frames), mono)
					onSamples(mono)
				}
				got = true
			}
			syscall.SyscallN(comMethod(capture, 4), uintptr(capture), uintptr(frames))
		}
		// 系统没在放声音时，环回录音不给任何数据：按静音补上
		if got {
			lastData = time.Now()
		} else if gap := time.Since(lastData); gap >= 250*time.Millisecond {
			onSilence(int(gap / time.Millisecond))
			lastData = time.Now()
		}
	}
	return nil
}
