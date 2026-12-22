package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeTapo is a camera that speaks the Tapo protocol, streaming video at
// the speed it plays and then holding the connection open until the client
// leaves.
type fakeTapo struct {
	pass    string
	md5Only bool   // asks for SHA-256 but takes MD5, as some firmware does
	reply   string // the answer to the request for video; empty for success
	video   []byte
	seconds int // how long video plays

	logins, sessions atomic.Int32
}

func (f *fakeTapo) start(t *testing.T) *tapoSource {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				f.serve(conn)
			}()
		}
	}()
	return newTapoSource(config{host: "127.0.0.1", port: l.Addr().(*net.TCPAddr).Port, pass: "secret", stream: "hd"})
}

func (f *fakeTapo) serve(conn net.Conn) {
	const realm, nonce, key = "TP-Link IP-Camera", "abc123", "k3y"
	r := bufio.NewReader(conn)
	if _, err := http.ReadRequest(r); err != nil {
		return
	}
	challenge := fmt.Sprintf(`WWW-Authenticate: Digest realm="%s",algorithm="MD5",encrypt_type="3",qop="auth",nonce="%s",opaque="xyz"`, realm, nonce)
	fmt.Fprintf(conn, "HTTP/1.1 401 Unauthorized\r\n%s\r\nContent-Length: 0\r\n\r\n", challenge)
	req, err := http.ReadRequest(r)
	if err != nil {
		return
	}
	f.logins.Add(1)
	hash := tapoPasswordHash(f.pass, !f.md5Only)
	got := authParams(req.Header.Get("Authorization"))
	want := md5Hex(md5Hex("admin", realm, hash), nonce, got["nc"], got["cnonce"], "auth", md5Hex("POST", "/stream"))
	if got["response"] != want || got["opaque"] != "xyz" {
		fmt.Fprint(conn, "HTTP/1.0 401 Unauthorized\r\n\r\n")
		return
	}
	fmt.Fprintf(conn, "HTTP/1.1 200 OK\r\nContent-Type: multipart/mixed;boundary=--device-stream-boundary--\r\n"+
		"Key-Exchange: AES_128_CBC username=\"admin\" padding=\"PKCS7_16\" algorithm=\"MD5\" nonce=\"%s\"\r\n\r\n", key)

	// The request for video.
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		if strings.Contains(line, `"resolutions":["HD"]`) {
			break
		}
	}
	f.sessions.Add(1)
	reply := f.reply
	if reply == "" {
		reply = `{"type":"response","seq":1,"params":{"error_code":0,"session_id":"1"}}`
	}
	fmt.Fprintf(conn, "----device-stream-boundary--\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s\r\n", len(reply), reply)

	k, iv := md5.Sum([]byte(key+":"+hash)), md5.Sum([]byte("admin:"+key))
	block, _ := aes.NewCipher(k[:])
	start, sent := time.Now(), 0
	for part := range chunks(f.video, 188*5) {
		due := time.Duration(f.seconds) * time.Second * time.Duration(sent) / time.Duration(len(f.video))
		time.Sleep(time.Until(start.Add(due)))
		sent += len(part)
		pad := aes.BlockSize - len(part)%aes.BlockSize
		body := append(bytes.Clone(part), bytes.Repeat([]byte{byte(pad)}, pad)...)
		cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(body, body)
		fmt.Fprintf(conn, "----device-stream-boundary--\r\nContent-Type: video/mp2t\r\nContent-Length: %d\r\nX-If-Encrypt: 1\r\nX-Session-Id: 1\r\n\r\n", len(body))
		conn.Write(append(body, "\r\n"...))
	}
	io.Copy(io.Discard, r)
}

func chunks(b []byte, n int) func(func([]byte) bool) {
	return func(yield func([]byte) bool) {
		for len(b) > 0 {
			k := min(n, len(b))
			if !yield(b[:k]) {
				return
			}
			b = b[k:]
		}
	}
}

// tapoVideo makes MPEG-TS like the camera's, with an audio track.
func tapoVideo(t *testing.T, codec string, seconds int) []byte {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-v", "error", "-nostdin",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc=size=320x180:rate=15:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds),
		"-c:v", codec, "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "30", "-bf", "0",
		"-f", "mpegts", "-").Output()
	if err != nil {
		t.Skipf("ffmpeg can't make %s video: %v", codec, err)
	}
	return out
}

// TestTapoStream plays a stream the way run does: probe it, decode what the
// probe already read and the rest from one connection, then reconnect.
func TestTapoStream(t *testing.T) {
	for _, tt := range []struct {
		encoder, codec string
		md5Only        bool
	}{{"libx264", "h264", false}, {"libx265", "hevc", true}} {
		t.Run(tt.codec, func(t *testing.T) {
			t.Parallel()
			cam := &fakeTapo{pass: "secret", md5Only: tt.md5Only, video: tapoVideo(t, tt.encoder, 8), seconds: 8}
			src := cam.start(t)
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()

			start := time.Now()
			info, err := src.probe(ctx)
			if err != nil {
				t.Fatal(err)
			}
			t.Logf("probe took %v", time.Since(start))
			if d := time.Since(start); d > 5*time.Second {
				t.Errorf("probe took %v", d)
			}
			if info.width != 320 || info.height != 180 || info.fps != 15 || info.codec != tt.codec {
				t.Errorf("probe: got %+v", info)
			}
			geom := planGeom(info.width, info.height, maxCaptureDim)
			input := append(append([]string{}, tapoInputArgs...), "-i", "pipe:0")
			for session := int32(1); session <= 2; session++ {
				start := time.Now()
				st, err := startCapture(ctx, input, src.open, decoders("none", geom, false)[0], geom.frameLen(), 100, nil)
				if err != nil {
					t.Fatal(err)
				}
				for st.cap.Received() < 30 && st.cap.Err() == nil && ctx.Err() == nil {
					time.Sleep(10 * time.Millisecond)
				}
				if n := st.cap.Received(); n < 30 {
					t.Fatalf("session %d: got %d frames, error %v", session, n, st.cap.Err())
				}
				t.Logf("session %d: 30 frames after %v", session, time.Since(start))
				if d := time.Since(start); d > 6*time.Second {
					t.Errorf("session %d: 30 frames took %v", session, d)
				}
				start = time.Now()
				st.stop()
				if d := time.Since(start); d > 2*time.Second {
					t.Errorf("stopping took %v", d)
				}
				if n := cam.sessions.Load(); n != session {
					t.Errorf("%d connections to the camera; want %d", n, session)
				}
			}
			wantLogins := int32(2)
			if tt.md5Only {
				wantLogins = 3 // SHA-256 is tried only the first time
			}
			if n := cam.logins.Load(); n != wantLogins {
				t.Errorf("%d logins; want %d", n, wantLogins)
			}
		})
	}
}

func TestTapoErrors(t *testing.T) {
	ctx := context.Background()
	src := (&fakeTapo{pass: "other"}).start(t)
	if _, err := src.probe(ctx); !errors.Is(err, errTapoAuth) {
		t.Errorf("wrong password: got %v", err)
	}
	src = (&fakeTapo{pass: "secret", reply: `{"type":"response","seq":1,"params":{"error_code":-52405}}`}).start(t)
	if _, err := src.probe(ctx); err == nil || !strings.Contains(err.Error(), "-52405") {
		t.Errorf("refused stream: got %v", err)
	}

	// While reconnecting, the reason must come through rather than ffmpeg's
	// complaint about empty input.
	src = (&fakeTapo{pass: "other"}).start(t)
	geom := planGeom(320, 180, maxCaptureDim)
	st, err := startCapture(ctx, append(append([]string{}, tapoInputArgs...), "-i", "pipe:0"), src.open,
		decoders("none", geom, false)[0], geom.frameLen(), 4, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer st.stop()
	select {
	case <-st.done:
	case <-time.After(10 * time.Second):
		t.Fatal("capture did not end")
	}
	if err := st.cap.Err(); !errors.Is(err, errTapoAuth) {
		t.Errorf("reconnecting: got %v", err)
	}
}

func TestTapoCanceled(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0") // accepts, but never answers
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	src := newTapoSource(config{host: "127.0.0.1", port: l.Addr().(*net.TCPAddr).Port, stream: "hd"})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	if _, err := src.probe(ctx); err == nil {
		t.Error("no error")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v to cancel", d)
	}
}
