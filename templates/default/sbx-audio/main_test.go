package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/kjj6198/agent-sandbox/internal/proto"
)

func buildOggPage(flags byte, serial, seq uint32, segments [][]byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("OggS")
	buf.WriteByte(0)
	buf.WriteByte(flags)
	buf.Write(make([]byte, 8))
	var u32 [4]byte
	binary.LittleEndian.PutUint32(u32[:], serial)
	buf.Write(u32[:])
	binary.LittleEndian.PutUint32(u32[:], seq)
	buf.Write(u32[:])
	buf.Write(make([]byte, 4))
	buf.WriteByte(byte(len(segments)))
	for _, seg := range segments {
		buf.WriteByte(byte(len(seg)))
	}
	for _, seg := range segments {
		buf.Write(seg)
	}
	return buf.Bytes()
}

func lacePacket(pkt []byte) [][]byte {
	var segs [][]byte
	for off := 0; off < len(pkt); off += 255 {
		end := off + 255
		if end > len(pkt) {
			end = len(pkt)
		}
		segs = append(segs, pkt[off:end])
	}
	if len(pkt)%255 == 0 {
		segs = append(segs, nil)
	}
	return segs
}

func TestOggOpusDemuxer(t *testing.T) {
	head := append([]byte("OpusHead"), make([]byte, 11)...)
	tags := append([]byte("OpusTags"), []byte("sbx-test")...)
	small1 := []byte{0x48, 0x01, 0x02, 0x03}
	small2 := []byte{0x48, 0x04, 0x05}
	exact255 := bytes.Repeat([]byte{0xAA}, 255)
	multiSeg := bytes.Repeat([]byte{0xBB}, 600)
	spanning := bytes.Repeat([]byte{0xCC}, 400)

	var stream bytes.Buffer
	stream.Write(buildOggPage(oggFlagBOS, 1, 0, lacePacket(head)))
	stream.Write(buildOggPage(0, 1, 1, lacePacket(tags)))
	var multiPktSegs [][]byte
	multiPktSegs = append(multiPktSegs, lacePacket(small1)...)
	multiPktSegs = append(multiPktSegs, lacePacket(small2)...)
	multiPktSegs = append(multiPktSegs, lacePacket(exact255)...)
	stream.Write(buildOggPage(0, 1, 2, multiPktSegs))
	stream.Write(buildOggPage(0, 1, 3, lacePacket(multiSeg)))
	stream.Write(buildOggPage(0, 1, 4, [][]byte{spanning[:255]}))
	stream.Write(buildOggPage(oggFlagContinue, 1, 5, [][]byte{spanning[255:]}))

	var got [][]byte
	err := newOggOpusDemuxer(&stream).readPackets(func(pkt []byte) error {
		got = append(got, pkt)
		return nil
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("readPackets err = %v, want io.EOF", err)
	}

	want := [][]byte{small1, small2, exact255, multiSeg, spanning}
	if len(got) != len(want) {
		t.Fatalf("got %d packets, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("packet %d len=%d differs from want len=%d", i, len(got[i]), len(want[i]))
		}
	}
}

func TestOggOpusDemuxerSkipsOrphanContinuation(t *testing.T) {
	valid := []byte{0x48, 0x99, 0x88}
	var stream bytes.Buffer
	stream.Write(buildOggPage(oggFlagContinue, 1, 0, [][]byte{[]byte("orphan-tail"), valid}))

	var got [][]byte
	err := newOggOpusDemuxer(&stream).readPackets(func(pkt []byte) error {
		got = append(got, pkt)
		return nil
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("readPackets err = %v, want io.EOF", err)
	}
	if len(got) != 1 || !bytes.Equal(got[0], valid) {
		t.Fatalf("got %x, want [%x]", got, valid)
	}
}

func TestPipelineArgs(t *testing.T) {
	pa := parecArgs("sbx_out.monitor")
	joinedPA := strings.Join(pa, " ")
	for _, want := range []string{"--raw", "--device=sbx_out.monitor", "--format=s16le", "--rate=48000", "--channels=2", "--latency-msec=20"} {
		if !strings.Contains(joinedPA, want) {
			t.Fatalf("parecArgs missing %q: %v", want, pa)
		}
	}

	ff := ffmpegOpusArgs()
	joinedFF := strings.Join(ff, " ")
	if strings.Contains(joinedFF, "-avioflags") {
		t.Fatalf("ffmpegOpusArgs must not pass -avioflags: %v", ff)
	}
	formatIdx := strings.Index(joinedFF, "-f s16le")
	if formatIdx < 0 {
		t.Fatalf("ffmpegOpusArgs missing -f s16le: %v", ff)
	}
	beforeFormat := joinedFF[:formatIdx]
	for _, want := range []string{"-fflags nobuffer", "-flags low_delay", "-probesize 32", "-analyzeduration 0"} {
		if !strings.Contains(beforeFormat, want) {
			t.Fatalf("ffmpegOpusArgs missing %q before -f s16le: %v", want, ff)
		}
	}
}

func TestOggOpusDemuxerRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}

	numFrames := 10
	samplesPerFrame := sampleRate * frameMs / 1000
	pcm := make([]byte, numFrames*pcmFrameBytes)
	for i := 0; i < numFrames*samplesPerFrame; i++ {
		val := int16(12000 * math.Sin(2*math.Pi*440*float64(i)/float64(sampleRate)))
		off := i * 4
		binary.LittleEndian.PutUint16(pcm[off:off+2], uint16(val))
		binary.LittleEndian.PutUint16(pcm[off+2:off+4], uint16(val))
	}

	cmd := exec.Command("ffmpeg", ffmpegOpusArgs()...)
	cmd.Stdin = bytes.NewReader(pcm)
	oggBytes, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg encode: %v", err)
	}

	var packets [][]byte
	err = newOggOpusDemuxer(bytes.NewReader(oggBytes)).readPackets(func(pkt []byte) error {
		packets = append(packets, pkt)
		return nil
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("demux err = %v, want io.EOF", err)
	}
	if len(packets) < 9 || len(packets) > 12 {
		t.Fatalf("got %d opus packets for 200 ms audio, want ~10", len(packets))
	}
	for i, pkt := range packets {
		if bytes.HasPrefix(pkt, opusHead) || bytes.HasPrefix(pkt, opusTags) {
			t.Fatalf("packet %d leaked Ogg Opus header: %q", i, pkt[:8])
		}
		if len(pkt) < 3 {
			t.Fatalf("packet %d unexpectedly small: %d bytes", i, len(pkt))
		}
	}

	// Verify live-pipe streaming emits the first Opus packet well before EOF.
	liveCtx, liveCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer liveCancel()
	liveCmd := exec.CommandContext(liveCtx, "ffmpeg", ffmpegOpusArgs()...)
	inW, err := liveCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	outR, err := liveCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := liveCmd.Start(); err != nil {
		t.Fatalf("start live ffmpeg: %v", err)
	}
	defer func() {
		_ = inW.Close()
		liveCancel()
		_ = liveCmd.Wait()
	}()

	firstPkt := make(chan []byte, 1)
	go func() {
		_ = newOggOpusDemuxer(outR).readPackets(func(pkt []byte) error {
			select {
			case firstPkt <- pkt:
			default:
			}
			return io.EOF
		})
	}()

	frame := pcm[:pcmFrameBytes]
	start := time.Now()
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-liveCtx.Done():
				return
			case <-ticker.C:
				if _, err := inW.Write(frame); err != nil {
					return
				}
			}
		}
	}()

	select {
	case pkt := <-firstPkt:
		elapsed := time.Since(start)
		if elapsed > 750*time.Millisecond {
			t.Fatalf("first live Opus packet took %v, want < 750ms", elapsed)
		}
		if bytes.HasPrefix(pkt, opusHead) || bytes.HasPrefix(pkt, opusTags) || len(pkt) < 3 {
			t.Fatalf("unexpected first live Opus packet: len=%d", len(pkt))
		}
	case <-time.After(1 * time.Second):
		t.Fatal("ffmpeg buffered live pipe: no Opus packet emitted within 1s while stdin remained open")
	}
}

func makePCMFrame(amplitude int16) []byte {
	buf := make([]byte, pcmFrameBytes)
	for i := 0; i < len(buf); i += 2 {
		binary.LittleEndian.PutUint16(buf[i:i+2], uint16(amplitude))
	}
	return buf
}

func TestSilenceGate(t *testing.T) {
	gate := newSilenceGate(silenceThreshold, silenceHangoverFrames)
	silent := makePCMFrame(0)
	faint := makePCMFrame(silenceThreshold)
	loud := makePCMFrame(500)
	minInt := makePCMFrame(math.MinInt16)

	if gate.shouldEmit(silent) || gate.shouldEmit(faint) {
		t.Fatal("initial silence must be suppressed")
	}
	if !gate.shouldEmit(loud) {
		t.Fatal("loud frame must open gate")
	}
	for i := 1; i <= silenceHangoverFrames; i++ {
		if !gate.shouldEmit(silent) {
			t.Fatalf("hangover silent frame %d of %d should be emitted", i, silenceHangoverFrames)
		}
	}
	if gate.shouldEmit(silent) {
		t.Fatal("silent frame past hangover must be suppressed")
	}
	if !gate.shouldEmit(minInt) {
		t.Fatal("MinInt16 frame must open gate without overflow")
	}
}

func TestAudioServerAuthOriginAndHandshake(t *testing.T) {
	noop := func(ctx context.Context, emit func([]byte) error) error {
		<-ctx.Done()
		return ctx.Err()
	}

	t.Run("no auth allows direct clients and rejects browser origins", func(t *testing.T) {
		srv := newAudioServer("", noop, noop)
		defer srv.close()
		ts := httptest.NewServer(srv)
		defer ts.Close()

		resp, err := http.Get(ts.URL + "/healthz")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("/healthz status = %d, want 200", resp.StatusCode)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/audio"
		_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": {"https://evil.example"}},
		})
		if err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
			t.Fatalf("cross-origin dial must fail with 403, got err=%v resp=%v", err, resp)
		}

		req, _ := http.NewRequest(http.MethodGet, ts.URL+"/audio", nil)
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "websocket")
		req.Header.Set("Sec-WebSocket-Version", "13")
		req.Header.Set("Sec-WebSocket-Key", "not-16-bytes")
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad Sec-WebSocket-Key status = %d, want 400", resp.StatusCode)
		}

		for _, tc := range []struct {
			query   string
			wantEnc string
		}{
			{"", "opus"},
			{"?encoding=opus", "opus"},
			{"?encoding=pcm", "pcm-s16le"},
		} {
			c, _, err := websocket.Dial(ctx, wsURL+tc.query, nil)
			if err != nil {
				t.Fatalf("dial %s: %v", tc.query, err)
			}
			typ, data, err := c.Read(ctx)
			c.Close(websocket.StatusNormalClosure, "")
			if err != nil {
				t.Fatalf("read hello %s: %v", tc.query, err)
			}
			if typ != websocket.MessageText {
				t.Fatalf("hello frame type = %v, want text", typ)
			}
			var hello formatHello
			if err := json.Unmarshal(data, &hello); err != nil {
				t.Fatalf("unmarshal hello: %v", err)
			}
			if hello.Type != "format" || hello.Encoding != tc.wantEnc || hello.SampleRate != 48000 || hello.Channels != 2 || hello.FrameMs != 20 {
				t.Fatalf("unexpected hello: %+v", hello)
			}
		}

		resp, err = http.Get(ts.URL + "/audio?encoding=flac")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("bad encoding status = %d, want 400", resp.StatusCode)
		}

		resp, err = http.Get(ts.URL + "/other")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("other path status = %d, want 404", resp.StatusCode)
		}
	})

	t.Run("empty token file fails startup", func(t *testing.T) {
		emptyPath := filepath.Join(t.TempDir(), "empty-token")
		if err := os.WriteFile(emptyPath, []byte("   \n\t "), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := loadToken("", emptyPath); err == nil {
			t.Fatal("empty token file must return an error")
		}
	})

	t.Run("bearer token enforced and query token rejected", func(t *testing.T) {
		tokenPath := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(tokenPath, []byte("secret-audio-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		tok, err := loadToken("", tokenPath)
		if err != nil || tok != "secret-audio-token" {
			t.Fatalf("loadToken = %q, %v", tok, err)
		}

		srv := newAudioServer(tok, noop, noop)
		defer srv.close()
		ts := httptest.NewServer(srv)
		defer ts.Close()
		wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/audio"

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		_, resp, err := websocket.Dial(ctx, wsURL+"?token="+tok, nil)
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("query token must fail with 401, got err=%v resp=%v", err, resp)
		}
		if resp.Header.Get("WWW-Authenticate") != "Bearer" {
			t.Fatalf("401 missing WWW-Authenticate: Bearer, got %q", resp.Header.Get("WWW-Authenticate"))
		}

		_, resp, err = websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer wrong-token"}},
		})
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong bearer token must fail with 401, got err=%v resp=%v", err, resp)
		}

		c, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
			HTTPHeader: http.Header{"Authorization": {"Bearer " + tok}},
		})
		if err != nil {
			t.Fatalf("valid bearer token failed: %v", err)
		}
		_, _, err = c.Read(ctx)
		if err != nil {
			t.Fatalf("read hello with auth: %v", err)
		}
		c.Close(websocket.StatusNormalClosure, "")
	})
}

func TestOnDemandCaptureCleanEOFAndShutdown(t *testing.T) {
	var activeWorkers atomic.Int32
	var maxConcurrent atomic.Int32
	var starts atomic.Int32
	started := make(chan struct{}, 8)
	stopped := make(chan struct{}, 8)

	opusCap := func(ctx context.Context, emit func([]byte) error) error {
		cur := activeWorkers.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		starts.Add(1)
		started <- struct{}{}
		defer func() {
			activeWorkers.Add(-1)
			stopped <- struct{}{}
		}()
		if err := emit([]byte{0x48, 0x01, 0x02}); err != nil {
			return err
		}
		<-ctx.Done()
		return ctx.Err()
	}

	srv := newAudioServer("", opusCap, opusCap)
	defer srv.close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	httpSrv := &http.Server{Handler: srv}
	go httpSrv.Serve(ln)
	defer httpSrv.Close()

	if starts.Load() != 0 {
		t.Fatalf("capture started before any client connected: %d", starts.Load())
	}

	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyLn.Close()
	spliceDone := make(chan struct{}, 1)
	go func() {
		a, err := proxyLn.Accept()
		if err != nil {
			return
		}
		b, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			a.Close()
			return
		}
		proto.Splice(a, a, b, b)
		spliceDone <- struct{}{}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	c1, _, err := websocket.Dial(ctx, "ws://"+proxyLn.Addr().String()+"/audio?encoding=opus", nil)
	if err != nil {
		t.Fatalf("dial c1 through splice: %v", err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("capture did not start on first client")
	}

	if _, _, err := c1.Read(ctx); err != nil {
		t.Fatalf("c1 read hello: %v", err)
	}
	typ, pkt, err := c1.Read(ctx)
	if err != nil || typ != websocket.MessageBinary || !bytes.Equal(pkt, []byte{0x48, 0x01, 0x02}) {
		t.Fatalf("c1 read binary = (%v, %x, %v)", typ, pkt, err)
	}

	c2, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/audio?encoding=opus", nil)
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	if _, _, err := c2.Read(ctx); err != nil {
		t.Fatalf("c2 read hello: %v", err)
	}
	if starts.Load() != 1 {
		t.Fatalf("capture started %d times with 2 concurrent clients, want 1", starts.Load())
	}

	c1.CloseNow()
	select {
	case <-spliceDone:
	case <-time.After(2 * time.Second):
		t.Fatal("proto.Splice leaked half-open connection when client disconnected during silence")
	}

	select {
	case <-stopped:
		t.Fatal("capture stopped while c2 was still connected")
	case <-time.After(100 * time.Millisecond):
	}

	c2.Close(websocket.StatusNormalClosure, "")
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("capture did not stop after last client disconnected")
	}

	// Rapid reconnect must serialize capture workers without overlap.
	c3, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/audio?encoding=opus", nil)
	if err != nil {
		t.Fatalf("dial c3: %v", err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("capture did not restart for c3")
	}
	if maxConcurrent.Load() != 1 {
		t.Fatalf("max concurrent capture workers = %d, want 1", maxConcurrent.Load())
	}
	c3.CloseNow()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("capture did not stop after c3 closed")
	}

	// Late registration after shutdown must be rejected without starting a worker.
	srv.close()
	c4, _, err := websocket.Dial(ctx, "ws://"+ln.Addr().String()+"/audio?encoding=opus", nil)
	if err == nil {
		_, _, _ = c4.Read(ctx)
		_, _, readErr := c4.Read(ctx)
		c4.CloseNow()
		if readErr == nil {
			t.Fatal("expected server to close connection registered after shutdown")
		}
	}
	if starts.Load() != 2 {
		t.Fatalf("late connection after shutdown started a capture worker: starts=%d", starts.Load())
	}
}

func TestStreamHubSerializesAcrossCanceledReconnect(t *testing.T) {
	var active atomic.Int32
	var maxActive atomic.Int32
	firstStarted := make(chan struct{}, 1)
	releaseFirst := make(chan struct{})
	secondStarted := make(chan struct{}, 1)

	var call atomic.Int32
	hub := newStreamHub(func(ctx context.Context, emit func([]byte) error) error {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer active.Add(-1)
		n := call.Add(1)
		if n == 1 {
			firstStarted <- struct{}{}
			<-ctx.Done()
			<-releaseFirst
			return ctx.Err()
		}
		secondStarted <- struct{}{}
		<-ctx.Done()
		return ctx.Err()
	})
	defer hub.stopAll()

	c1 := &audioClient{send: make(chan []byte, 1), done: make(chan struct{})}
	c2 := &audioClient{send: make(chan []byte, 1), done: make(chan struct{})}
	c3 := &audioClient{send: make(chan []byte, 1), done: make(chan struct{})}

	hub.add(c1)
	<-firstStarted
	hub.remove(c1)

	// c2 cancels while worker 1 is still finishing teardown; c3 must still wait for worker 1.
	hub.add(c2)
	hub.remove(c2)
	hub.add(c3)

	select {
	case <-secondStarted:
		t.Fatal("worker 3 started while worker 1 was still tearing down")
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseFirst)
	select {
	case <-secondStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("worker 3 did not start after worker 1 finished")
	}
	hub.remove(c3)
	if maxActive.Load() != 1 {
		t.Fatalf("max concurrent capture workers = %d, want 1", maxActive.Load())
	}
}
