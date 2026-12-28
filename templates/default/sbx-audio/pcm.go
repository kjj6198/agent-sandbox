package main

import (
	"encoding/binary"
	"io"
)

const (
	sampleRate            = 48000
	channels              = 2
	frameMs               = 20
	pcmBytesPerSample     = 2
	pcmFrameBytes         = sampleRate * frameMs / 1000 * channels * pcmBytesPerSample
	silenceThreshold      = 8  // ~-72 dBFS; suppresses digital zero and faint dither
	silenceHangoverFrames = 10 // 10 * 20 ms = 200 ms tail before gating
)

type silenceGate struct {
	threshold      int16
	hangoverFrames int
	active         bool
	silentRun      int
}

func newSilenceGate(threshold int16, hangoverFrames int) *silenceGate {
	return &silenceGate{
		threshold:      threshold,
		hangoverFrames: hangoverFrames,
	}
}

func (g *silenceGate) shouldEmit(pcm []byte) bool {
	if !isSilentS16LE(pcm, g.threshold) {
		g.active = true
		g.silentRun = 0
		return true
	}
	if !g.active {
		return false
	}
	g.silentRun++
	if g.silentRun <= g.hangoverFrames {
		return true
	}
	g.active = false
	return false
}

func isSilentS16LE(pcm []byte, threshold int16) bool {
	t := int32(threshold)
	for i := 0; i+1 < len(pcm); i += 2 {
		s := int32(int16(binary.LittleEndian.Uint16(pcm[i : i+2])))
		if s < 0 {
			s = -s
		}
		if s > t {
			return false
		}
	}
	return true
}

func readPCMFrames(r io.Reader, gate *silenceGate, emit func(frame []byte) error) error {
	buf := make([]byte, pcmFrameBytes)
	for {
		if _, err := io.ReadFull(r, buf); err != nil {
			return err
		}
		if !gate.shouldEmit(buf) {
			continue
		}
		frame := make([]byte, pcmFrameBytes)
		copy(frame, buf)
		if err := emit(frame); err != nil {
			return err
		}
	}
}
