package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/kjj6198/agent-sandbox/internal/proto"
)

func TestViewerServeAudioProxy(t *testing.T) {
	const testToken = "test-api-token"
	const guestAudioToken = "guest-audio-secret"
	const testID = "sb-audio1"

	var requireGuestAuth atomic.Bool
	guestDisconnected := make(chan struct{}, 8)

	guestSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/audio" {
			http.NotFound(w, r)
			return
		}
		if requireGuestAuth.Load() && r.Header.Get("Authorization") != "Bearer "+guestAudioToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		enc := r.URL.Query().Get("encoding")
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() {
			ws.CloseNow()
			guestDisconnected <- struct{}{}
		}()
		wireEnc := "opus"
		if enc == "pcm" {
			wireEnc = "pcm-s16le"
		}
		hello, _ := json.Marshal(map[string]any{
			"type":       "format",
			"encoding":   wireEnc,
			"sampleRate": 48000,
			"channels":   2,
			"frameMs":    20,
		})
		ctx := r.Context()
		if err := ws.Write(ctx, websocket.MessageText, hello); err != nil {
			return
		}
		if err := ws.Write(ctx, websocket.MessageBinary, []byte{0x48, 0xAA, 0xBB}); err != nil {
			return
		}
		_, _, _ = ws.Read(ctx)
	}))
	defer guestSrv.Close()
	guestAddr := strings.TrimPrefix(guestSrv.URL, "http://")

	stallLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer stallLn.Close()
	stallAccepted := make(chan net.Conn, 2)
	go func() {
		for {
			c, err := stallLn.Accept()
			if err != nil {
				return
			}
			stallAccepted <- c
		}
	}()

	spliceClosed := make(chan struct{}, 8)
	var tunnelMode atomic.Int32 // 0=normal, 1=down, 2=stall
	sbxd := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+testToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v1/sandboxes/" + testID:
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{"id":"` + testID + `"}`))
		case "/v1/sandboxes/" + testID + "/tcp":
			if r.URL.Query().Get("port") != "5901" || r.URL.Query().Get("passive") != "1" {
				http.Error(w, "unexpected tcp query: "+r.URL.RawQuery, http.StatusBadRequest)
				return
			}
			mode := tunnelMode.Load()
			if mode == 1 {
				http.Error(w, "nothing is listening on port 5901", http.StatusBadGateway)
				return
			}
			dialAddr := guestAddr
			if mode == 2 {
				dialAddr = stallLn.Addr().String()
			}
			target, err := net.Dial("tcp", dialAddr)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			cc, brw, err := http.NewResponseController(w).Hijack()
			if err != nil {
				target.Close()
				return
			}
			brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
			if err := brw.Flush(); err != nil {
				cc.Close()
				target.Close()
				return
			}
			proto.Splice(cc, brw.Reader, target, target)
			spliceClosed <- struct{}{}
		default:
			http.NotFound(w, r)
		}
	}))
	defer sbxd.Close()

	c := &client{base: sbxd.URL, token: testToken, hc: &http.Client{}}
	v := &viewer{c: c, id: testID}
	if err := startViewerServer(context.Background(), v, "127.0.0.1:0"); err != nil {
		t.Fatalf("startViewerServer: %v", err)
	}
	defer v.srv.Close()

	for _, tc := range []struct {
		query   string
		wantEnc string
	}{
		{"?encoding=opus", "opus"},
		{"?encoding=pcm", "pcm-s16le"},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		wsURL := "ws" + strings.TrimPrefix(v.url, "http") + "audio" + tc.query
		ws, _, err := websocket.Dial(ctx, wsURL, nil)
		if err != nil {
			cancel()
			t.Fatalf("dial viewer audio %s: %v", tc.query, err)
		}
		typ, helloBytes, err := ws.Read(ctx)
		if err != nil || typ != websocket.MessageText {
			ws.CloseNow()
			cancel()
			t.Fatalf("read hello %s: typ=%v err=%v", tc.query, typ, err)
		}
		var hello struct {
			Type       string `json:"type"`
			Encoding   string `json:"encoding"`
			SampleRate int    `json:"sampleRate"`
			Channels   int    `json:"channels"`
			FrameMs    int    `json:"frameMs"`
		}
		if err := json.Unmarshal(helloBytes, &hello); err != nil {
			ws.CloseNow()
			cancel()
			t.Fatalf("unmarshal hello: %v", err)
		}
		if hello.Type != "format" || hello.Encoding != tc.wantEnc || hello.SampleRate != 48000 || hello.Channels != 2 || hello.FrameMs != 20 {
			ws.CloseNow()
			cancel()
			t.Fatalf("unexpected hello: %+v", hello)
		}

		typ, pkt, err := ws.Read(ctx)
		if err != nil || typ != websocket.MessageBinary || !bytes.Equal(pkt, []byte{0x48, 0xAA, 0xBB}) {
			ws.CloseNow()
			cancel()
			t.Fatalf("read binary %s: typ=%v pkt=%x err=%v", tc.query, typ, pkt, err)
		}

		ws.Close(websocket.StatusNormalClosure, "")
		cancel()

		select {
		case <-guestDisconnected:
		case <-time.After(2 * time.Second):
			t.Fatalf("guest did not observe disconnect for %s", tc.query)
		}
		select {
		case <-spliceClosed:
		case <-time.After(2 * time.Second):
			t.Fatalf("proto.Splice did not tear down for %s", tc.query)
		}
	}

	requireGuestAuth.Store(true)
	t.Setenv("SBX_AUDIO_TOKEN", guestAudioToken)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(v.url, "http")+"audio?encoding=opus", nil)
	if err != nil {
		cancel()
		t.Fatalf("authenticated viewer audio dial: %v", err)
	}
	if _, _, err := ws.Read(ctx); err != nil {
		ws.CloseNow()
		cancel()
		t.Fatalf("authenticated viewer audio read hello: %v", err)
	}
	ws.Close(websocket.StatusNormalClosure, "")
	cancel()
	<-guestDisconnected
	<-spliceClosed
	requireGuestAuth.Store(false)

	resp, err := http.Get(v.url + "audio?encoding=mp3")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid encoding status = %d, want 400", resp.StatusCode)
	}

	tunnelMode.Store(1)
	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	ws, _, err = websocket.Dial(ctx, "ws"+strings.TrimPrefix(v.url, "http")+"audio?encoding=opus", nil)
	if err == nil {
		_, _, readErr := ws.Read(ctx)
		ws.CloseNow()
		if readErr == nil {
			t.Fatal("expected websocket close when guest audio port is down")
		}
	}
	cancel()

	// Closing the browser socket while the guest TCP handshake is stalled must cancel setup and release v.active.
	tunnelMode.Store(2)
	ctx, cancel = context.WithTimeout(context.Background(), 3*time.Second)
	ws, _, err = websocket.Dial(ctx, "ws"+strings.TrimPrefix(v.url, "http")+"audio?encoding=opus", nil)
	if err != nil {
		cancel()
		t.Fatalf("dial stalled audio: %v", err)
	}
	var stalledConn net.Conn
	select {
	case stalledConn = <-stallAccepted:
	case <-time.After(2 * time.Second):
		ws.CloseNow()
		cancel()
		t.Fatal("expected viewer to reach stalled upstream")
	}
	ws.CloseNow()
	cancel()

	deadline := time.Now().Add(2 * time.Second)
	for v.active.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if v.active.Load() != 0 {
		t.Fatalf("viewer active count leaked after stalled-setup abort: %d", v.active.Load())
	}
	stalledConn.Close()
	select {
	case <-spliceClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("stalled upstream splice did not close")
	}
}
