//go:build !(windows && amd64)

package main

import (
	"errors"
	"time"
)

// captureLoopback 只有 Windows（64 位）能直接录电脑正在播放的声音；
// Mac 系统不自带这个功能，需要额外装虚拟声卡，这里就不做了
func captureLoopback(maxDur time.Duration, onReady func(sampleRate int, desc string), onSamples func([]float32), onSilence func(ms int)) error {
	return errors.New("这个系统不支持直接录电脑正在播放的声音")
}

const musicCaptureSupported = false
