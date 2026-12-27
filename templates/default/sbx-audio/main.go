package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"
)

type encoding string

const (
	encodingOpus encoding = "opus"
	encodingPCM  encoding = "pcm"

	clientQueueDepth = 25
	captureRetryWait = 250 * time.Millisecond
	stderrTailLimit  = 512
)

type formatHello struct {
	Type       string `json:"type"`
	Encoding   string `json:"encoding"`
	SampleRate int    `json:"sampleRate"`
	Channels   int    `json:"channels"`
	FrameMs    int    `json:"frameMs"`
}

func (e encoding) helloBytes() []byte {
	wire := "opus"
	if e == encodingPCM {
		wire = "pcm-s16le"
	}
	b, _ := json.Marshal(formatHello{
		Type:       "format",
		Encoding:   wire,
		SampleRate: sampleRate,
		Channels:   channels,
		FrameMs:    frameMs,
	})
	return b
}

type captureSource func(ctx context.Context, emit func([]byte) error) error

type audioClient struct {
	ws   *wsConn
	send chan []byte
	done chan struct{}
	once sync.Once
}

func newAudioClient(ws *wsConn) *audioClient {
	return &audioClient{
		ws:   ws,
		send: make(chan []byte, clientQueueDepth),
		done: make(chan struct{}),
	}
}

func (c *audioClient) close() {
	c.once.Do(func() {
		close(c.done)
		c.ws.close()
	})
}

func (c *audioClient) writeLoop() {
	defer c.close()
	for {
		select {
		case <-c.done:
			return
		case pkt := <-c.send:
			if err := c.ws.writeBinary(pkt); err != nil {
				return
			}
		}
	}
}

type streamHub struct {
	capture captureSource
	runMu   sync.Mutex

	mu      sync.Mutex
	closed  bool
	clients map[*audioClient]struct{}
	gen     uint64
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func newStreamHub(capture captureSource) *streamHub {
	return &streamHub{
		capture: capture,
		clients: make(map[*audioClient]struct{}),
	}
}

func (h *streamHub) add(c *audioClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.clients[c] = struct{}{}
	if len(h.clients) == 1 && h.cancel == nil {
		ctx, cancel := context.WithCancel(context.Background())
		h.gen++
		gen := h.gen
		h.cancel = cancel
		h.wg.Add(1)
		go h.runCapture(ctx, gen)
	}
	return true
}

func (h *streamHub) remove(c *audioClient) {
	h.mu.Lock()
	delete(h.clients, c)
	var cancel context.CancelFunc
	if len(h.clients) == 0 && h.cancel != nil {
		h.gen++
		cancel = h.cancel
		h.cancel = nil
	}
	h.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (h *streamHub) stopAll() {
	h.mu.Lock()
	h.closed = true
	h.gen++
	cancel := h.cancel
	h.cancel = nil
	clients := make([]*audioClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
		delete(h.clients, c)
	}
	h.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, c := range clients {
		c.close()
	}
	h.wg.Wait()
}

func (h *streamHub) broadcast(gen uint64, pkt []byte) {
	h.mu.Lock()
	if h.gen != gen {
		h.mu.Unlock()
		return
	}
	for c := range h.clients {
		select {
		case c.send <- pkt:
		default:
			select {
			case <-c.send:
			default:
			}
			select {
			case c.send <- pkt:
			default:
			}
		}
	}
	h.mu.Unlock()
}

func (h *streamHub) runCapture(ctx context.Context, gen uint64) {
	defer h.wg.Done()
	// Serialize capture lifetimes so an earlier pipeline always finishes teardown before a new one spawns.
	h.runMu.Lock()
	defer h.runMu.Unlock()
	if ctx.Err() != nil {
		return
	}
	for {
		err := h.capture(ctx, func(pkt []byte) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			h.broadcast(gen, pkt)
			return nil
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			log.Printf("sbx-audio: capture ended: %v", err)
		} else {
			log.Printf("sbx-audio: capture exited unexpectedly")
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(captureRetryWait):
		}
	}
}

type audioServer struct {
	tokenHash      [32]byte
	authRequired   bool
	allowedOrigins map[string]struct{}
	hubs           map[encoding]*streamHub
}

func newAudioServer(token string, opusCapture, pcmCapture captureSource) *audioServer {
	s := &audioServer{
		allowedOrigins: parseOrigins(os.Getenv("SBX_AUDIO_ALLOWED_ORIGINS")),
		hubs: map[encoding]*streamHub{
			encodingOpus: newStreamHub(opusCapture),
			encodingPCM:  newStreamHub(pcmCapture),
		},
	}
	if token != "" {
		s.authRequired = true
		s.tokenHash = sha256.Sum256([]byte("Bearer " + token))
	}
	return s
}

func parseOrigins(raw string) map[string]struct{} {
	out := make(map[string]struct{})
	for _, part := range strings.Split(raw, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out[p] = struct{}{}
		}
	}
	return out
}

func (s *audioServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/healthz" {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
		return
	}
	if r.URL.Path != "/audio" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.authRequired {
		gotHash := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(gotHash[:], s.tokenHash[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	enc := encoding(r.URL.Query().Get("encoding"))
	if enc == "" {
		enc = encodingOpus
	}
	hub, ok := s.hubs[enc]
	if !ok {
		http.Error(w, "encoding must be opus or pcm", http.StatusBadRequest)
		return
	}

	ws, err := upgradeWebSocket(w, r, s.allowedOrigins)
	if err != nil {
		return
	}
	if err := ws.writeText(enc.helloBytes()); err != nil {
		ws.close()
		return
	}

	client := newAudioClient(ws)
	if !hub.add(client) {
		ws.writeClose(1001)
		ws.close()
		return
	}
	defer func() {
		hub.remove(client)
		client.close()
	}()

	go client.writeLoop()
	ws.readUntilClose()
}

func (s *audioServer) close() {
	for _, h := range s.hubs {
		h.stopAll()
	}
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	if over := b.buf.Len() - b.max; over > 0 {
		b.buf.Next(over)
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

func parecArgs(source string) []string {
	return []string{
		"--raw",
		"--device=" + source,
		"--format=s16le",
		fmt.Sprintf("--rate=%d", sampleRate),
		fmt.Sprintf("--channels=%d", channels),
		fmt.Sprintf("--latency-msec=%d", frameMs),
	}
}

func ffmpegOpusArgs() []string {
	// Input buffering flags must precede -f s16le so ffmpeg 6.x flushes live pipes without stalling.
	// Do not pass -avioflags direct, which fails on pipe:0.
	return []string{
		"-hide_banner", "-loglevel", "error",
		"-fflags", "nobuffer",
		"-flags", "low_delay",
		"-probesize", "32",
		"-analyzeduration", "0",
		"-f", "s16le", "-ar", fmt.Sprintf("%d", sampleRate), "-ac", fmt.Sprintf("%d", channels),
		"-i", "pipe:0",
		"-c:a", "libopus", "-b:a", "96k", "-application", "lowdelay",
		"-frame_duration", fmt.Sprintf("%d", frameMs),
		"-f", "ogg", "-page_duration", fmt.Sprintf("%d", frameMs*1000),
		"-flush_packets", "1",
		"pipe:1",
	}
}

func captureOpusPipeline(source string) captureSource {
	return func(ctx context.Context, emit func([]byte) error) error {
		parec := exec.Command("parec", parecArgs(source)...)
		ffmpeg := exec.Command("ffmpeg", ffmpegOpusArgs()...)
		parec.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		ffmpeg.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		parecErr := &boundedBuffer{max: stderrTailLimit}
		ffmpegErr := &boundedBuffer{max: stderrTailLimit}
		parec.Stderr = parecErr
		ffmpeg.Stderr = ffmpegErr

		pcmR, pcmW, err := os.Pipe()
		if err != nil {
			return err
		}
		parec.Stdout = pcmW
		ffmpeg.Stdin = pcmR

		if err := parec.Start(); err != nil {
			_ = pcmR.Close()
			_ = pcmW.Close()
			return fmt.Errorf("start parec: %w", err)
		}
		_ = pcmW.Close()

		oggR, oggW, err := os.Pipe()
		if err != nil {
			_ = pcmR.Close()
			killGroup(parec)
			_ = parec.Wait()
			return err
		}
		ffmpeg.Stdout = oggW

		if err := ffmpeg.Start(); err != nil {
			_ = pcmR.Close()
			_ = oggR.Close()
			_ = oggW.Close()
			killGroup(parec)
			_ = parec.Wait()
			return fmt.Errorf("start ffmpeg: %w", err)
		}
		_ = pcmR.Close()
		_ = oggW.Close()

		stop := context.AfterFunc(ctx, func() {
			killGroup(parec)
			killGroup(ffmpeg)
		})
		readErr := newOggOpusDemuxer(oggR).readPackets(emit)
		stop()
		killGroup(parec)
		killGroup(ffmpeg)
		_ = oggR.Close()
		ffWait := ffmpeg.Wait()
		paWait := parec.Wait()

		if ctx.Err() != nil {
			return ctx.Err()
		}
		return formatPipelineError(readErr, parecErr.String(), paWait, ffmpegErr.String(), ffWait)
	}
}

func capturePCMPipeline(source string) captureSource {
	return func(ctx context.Context, emit func([]byte) error) error {
		parec := exec.Command("parec", parecArgs(source)...)
		parec.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		parecErr := &boundedBuffer{max: stderrTailLimit}
		parec.Stderr = parecErr

		pcmR, pcmW, err := os.Pipe()
		if err != nil {
			return err
		}
		parec.Stdout = pcmW
		if err := parec.Start(); err != nil {
			_ = pcmR.Close()
			_ = pcmW.Close()
			return fmt.Errorf("start parec: %w", err)
		}
		_ = pcmW.Close()

		stop := context.AfterFunc(ctx, func() {
			killGroup(parec)
		})
		gate := newSilenceGate(silenceThreshold, silenceHangoverFrames)
		readErr := readPCMFrames(pcmR, gate, emit)
		stop()
		killGroup(parec)
		_ = pcmR.Close()
		paWait := parec.Wait()

		if ctx.Err() != nil {
			return ctx.Err()
		}
		return formatPipelineError(readErr, parecErr.String(), paWait, "", nil)
	}
}

func formatPipelineError(readErr error, paStderr string, paWait error, ffStderr string, ffWait error) error {
	var parts []string
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		parts = append(parts, readErr.Error())
	}
	if paWait != nil {
		if paStderr != "" {
			parts = append(parts, fmt.Sprintf("parec: %v (%s)", paWait, paStderr))
		} else {
			parts = append(parts, fmt.Sprintf("parec: %v", paWait))
		}
	}
	if ffWait != nil {
		if ffStderr != "" {
			parts = append(parts, fmt.Sprintf("ffmpeg: %v (%s)", ffWait, ffStderr))
		} else {
			parts = append(parts, fmt.Sprintf("ffmpeg: %v", ffWait))
		}
	}
	if len(parts) == 0 {
		return errors.New("capture stream ended")
	}
	return errors.New(strings.Join(parts, "; "))
}

func killGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
}

func loadToken(envToken, tokenFile string) (string, error) {
	if envToken != "" {
		return envToken, nil
	}
	if tokenFile == "" {
		return "", nil
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return "", fmt.Errorf("read token file %s: %w", tokenFile, err)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("token file %s is empty", tokenFile)
	}
	return tok, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	listen := flag.String("listen", envOr("SBX_AUDIO_LISTEN", "127.0.0.1:5901"), "TCP listen address")
	source := flag.String("source", envOr("SBX_AUDIO_SOURCE", "sbx_out.monitor"), "PulseAudio monitor source")
	tokenFile := flag.String("token-file", os.Getenv("SBX_AUDIO_TOKEN_FILE"), "file containing bearer token")
	flag.Parse()

	token, err := loadToken(os.Getenv("SBX_AUDIO_TOKEN"), *tokenFile)
	if err != nil {
		log.Fatalf("sbx-audio: %v", err)
	}

	audio := newAudioServer(token, captureOpusPipeline(*source), capturePCMPipeline(*source))
	srv := &http.Server{
		Addr:              *listen,
		Handler:           audio,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Printf("sbx-audio: listening on %s (source=%s, auth=%v)", *listen, *source, token != "")

	select {
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("sbx-audio: %v", err)
		}
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		audio.close()
	}
}
