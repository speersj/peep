package main

import (
	"bufio"
	"cmp"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Battery-powered Tapo cameras have no RTSP. They stream only over the
// protocol the Tapo app uses on the local network: a digest-authenticated
// HTTP POST to port 8800 whose response never ends, made of multipart parts
// that each hold some AES-encrypted MPEG-TS. The protocol is not documented;
// this follows go2rtc (pkg/tapo) and pytapo (media_stream).
//
// The cameras sleep when nobody is watching. A TCP connection wakes them,
// and they stay awake for as long as they are streaming.
const (
	protoTapo   = "tapo"
	tapoScheme  = protoTapo + "://"
	tapoPort    = 8800
	tapoUser    = "admin" // the only user; the password is the Tapo account's
	tapoControl = 443     // the port known to wake a sleeping camera

	tapoClientBoundary = "--client-stream-boundary--"
	tapoDeviceBoundary = "--device-stream-boundary--"

	// tapoNoPassword is the fixed password video is encrypted with when
	// the camera says its user is "none" (CVE-2022-37255).
	tapoNoPassword = "TPL075526460603"

	tapoWakeTimeout = 20 * time.Second // for a sleeping camera to answer
	tapoReadTimeout = 10 * time.Second // between parts of the stream
	maxTapoPart     = 32 << 20
)

// errTapoAuth is returned when the camera turns the password down.
var errTapoAuth = errors.New("the camera refused the password: use your Tapo account's password, " +
	"and turn on Third-Party Compatibility in the Tapo app under Third-Party Services")

// tapoStreams maps the stream names used for Tapo cameras to the
// resolutions the protocol knows.
var tapoStreams = map[string]string{"hd": "HD", "sd": "VGA"}

// parseTapoStream checks a stream name for a Tapo camera, defaulting to hd.
func parseTapoStream(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" {
		return "hd", nil
	}
	if _, ok := tapoStreams[s]; !ok {
		return "", errors.New("Tapo cameras have the streams hd and sd")
	}
	return s, nil
}

// tapoSource provides a Tapo camera's video as MPEG-TS.
type tapoSource struct {
	host       string
	port       int
	pass       string
	resolution string

	// md5Only is set when the camera asked for a SHA-256 password hash but
	// took only MD5, so that reconnecting doesn't start with a failed login.
	md5Only atomic.Bool

	probed *replay // the connection probe made, for the first open to use
}

func newTapoSource(cfg config) *tapoSource {
	return &tapoSource{host: cfg.host, port: cfg.port, pass: cfg.pass, resolution: tapoStreams[cfg.stream]}
}

// tapoInputArgs are the ffmpeg input options for the stream. Unlike the
// probe, ffmpeg gets as long as it wants to find a keyframe.
var tapoInputArgs = []string{"-f", "mpegts", "-analyzeduration", "1000000"}

// probe connects to the camera, waking it if needed, and reads what the
// stream is like. The connection is kept, with the video read so far, for
// the first call to open: connecting twice would take seconds.
func (s *tapoSource) probe(ctx context.Context) (streamInfo, error) {
	stream := s.dial(ctx)
	if err := stream.connect(); err != nil {
		stream.Close()
		return streamInfo{}, err
	}
	r := &replay{src: stream, keep: true}
	var info streamInfo
	var err error
	// A second is enough if the stream starts with a keyframe. If not, go
	// over the same video again and on to the next one.
	for _, analyze := range []string{"1000000", "10000000"} {
		r.pos = 0
		info, err = runProbe(ctx, "pipe:0", []string{"-f", "mpegts", "-analyzeduration", analyze}, r)
		if err == nil || ctx.Err() != nil || stream.err != nil {
			break
		}
	}
	if err != nil {
		stream.Close()
		return info, err
	}
	r.pos, r.keep = 0, false
	s.probed = r
	return info, nil
}

// open returns the live video. It connects on the first read, so it does
// not block, and is closed when ctx is done.
func (s *tapoSource) open(ctx context.Context) io.ReadCloser {
	if r := s.probed; r != nil {
		s.probed = nil
		context.AfterFunc(ctx, func() { r.Close() })
		return r
	}
	return s.dial(ctx)
}

func (s *tapoSource) dial(ctx context.Context) *tapoStream {
	ctx, cancel := context.WithCancel(ctx)
	return &tapoStream{source: s, ctx: ctx, cancel: cancel}
}

// replay reads src, keeping what it read while keep is set so that it can
// be read again by setting pos back to 0.
type replay struct {
	src  io.ReadCloser
	seen []byte
	pos  int
	keep bool
}

func (r *replay) Read(p []byte) (int, error) {
	if r.pos < len(r.seen) {
		n := copy(p, r.seen[r.pos:])
		r.pos += n
		return n, nil
	}
	if !r.keep {
		r.seen, r.pos = nil, 0
		return r.src.Read(p)
	}
	n, err := r.src.Read(p)
	r.seen = append(r.seen, p[:n]...)
	r.pos += n
	return n, err
}

func (r *replay) Close() error { return r.src.Close() }

// feedError returns why a stream opened by a tapoSource failed, or nil if
// it did not. It must not be called while the stream is being read.
func feedError(r io.Reader) error {
	if rep, ok := r.(*replay); ok {
		r = rep.src
	}
	if t, ok := r.(*tapoStream); ok && !errors.Is(t.err, io.EOF) {
		return t.err
	}
	return nil
}

// tapoStream is one connection to the camera, read as MPEG-TS. Close may be
// called while a Read is in progress, to interrupt it.
type tapoStream struct {
	source *tapoSource
	ctx    context.Context
	cancel context.CancelFunc

	conn    net.Conn
	r       *bufio.Reader
	decrypt func([]byte) ([]byte, error)
	unread  []byte
	err     error // why reading or connecting failed
}

func (t *tapoStream) Close() error {
	t.cancel() // closes conn
	return nil
}

func (t *tapoStream) Read(p []byte) (int, error) {
	if t.err == nil && t.conn == nil {
		t.connect()
	}
	for len(t.unread) == 0 && t.err == nil {
		t.unread, t.err = t.nextVideo()
	}
	if len(t.unread) == 0 {
		return 0, t.err
	}
	n := copy(p, t.unread)
	t.unread = t.unread[n:]
	return n, nil
}

// connect wakes the camera, logs in and asks for the live stream.
func (t *tapoStream) connect() error {
	err := t.login(t.source.md5Only.Load())
	if errors.Is(err, errTapoRetryMD5) {
		if err = t.login(true); err == nil {
			t.source.md5Only.Store(true)
		}
	}
	if err == nil {
		err = t.requestVideo()
	}
	if err != nil {
		t.err = err
	}
	return err
}

// errTapoRetryMD5 is returned by login when a SHA-256 hash was refused.
// Some cameras ask for one but take only MD5.
var errTapoRetryMD5 = errors.New("SHA-256 password hash refused")

// login opens a connection and authenticates, with an MD5 hash of the
// password if forceMD5 is set and otherwise the hash the camera asks for.
func (t *tapoStream) login(forceMD5 bool) error {
	conn, err := t.source.wake(t.ctx)
	if err != nil {
		return err
	}
	context.AfterFunc(t.ctx, func() { conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(tapoReadTimeout)); err != nil {
		return err
	}
	fail := func(err error) error {
		conn.Close()
		return err
	}

	r := bufio.NewReader(conn)
	res, err := t.post(conn, r, "")
	if err != nil {
		return fail(err)
	}
	challenge := authParams(res.Header.Get("WWW-Authenticate"))
	if res.StatusCode != http.StatusUnauthorized || challenge["nonce"] == "" {
		return fail(fmt.Errorf("unexpected answer from the camera: %s (is it a Tapo camera?)", res.Status))
	}
	if res.ContentLength > 0 {
		io.Copy(io.Discard, res.Body)
	}

	useSHA := challenge["encrypt_type"] == "3" && !forceMD5
	hash := tapoPasswordHash(t.source.pass, useSHA)
	res, err = t.post(conn, r, tapoAuthorization(challenge, hash, rand.Text()))
	if err != nil {
		return fail(err)
	}
	switch {
	case res.StatusCode == http.StatusUnauthorized && useSHA:
		return fail(errTapoRetryMD5)
	case res.StatusCode == http.StatusUnauthorized:
		return fail(errTapoAuth)
	case res.StatusCode != http.StatusOK:
		return fail(fmt.Errorf("the camera refused to stream: %s", res.Status))
	}
	if t.decrypt, err = tapoDecrypter(res.Header.Get("Key-Exchange"), hash); err != nil {
		return fail(err)
	}
	t.conn, t.r = conn, r
	return nil
}

// wake connects to the camera's stream port, trying until a sleeping camera
// has had time to start up. The control port is also tried, as that is the
// one known to wake cameras, and held open meanwhile to keep it awake.
func (s *tapoSource) wake(ctx context.Context) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, tapoWakeTimeout)
	defer cancel()
	go func() {
		var d net.Dialer
		if c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(s.host, strconv.Itoa(tapoControl))); err == nil {
			<-ctx.Done()
			c.Close()
		}
	}()
	d := net.Dialer{Timeout: 4 * time.Second}
	var lastErr error
	for {
		conn, err := d.DialContext(ctx, "tcp", net.JoinHostPort(s.host, strconv.Itoa(s.port)))
		if err == nil {
			return conn, nil
		}
		if ctx.Err() == nil || lastErr == nil {
			lastErr = err // rather than the error from running out of time
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("connecting to the camera: %w", lastErr)
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// post sends the request that starts a session and reads the response's
// header. The camera never ends the body of a successful one, so it is read
// from r directly.
func (t *tapoStream) post(conn net.Conn, r *bufio.Reader, authorization string) (*http.Response, error) {
	req, err := http.NewRequest("POST", "http://"+conn.RemoteAddr().String()+"/stream", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "multipart/mixed; boundary="+tapoClientBoundary)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if err := req.Write(conn); err != nil {
		return nil, fmt.Errorf("logging in to the camera: %w", err)
	}
	res, err := http.ReadResponse(r, req)
	if err != nil {
		return nil, fmt.Errorf("logging in to the camera: %w", err)
	}
	return res, nil
}

// requestVideo asks for the live stream. Any refusal arrives as a part of
// the response, which nextVideo reports.
func (t *tapoStream) requestVideo() error {
	body := fmt.Sprintf(`{"type":"request","seq":1,"params":{"method":"get","preview":`+
		`{"audio":["default"],"channels":[0],"resolutions":[%q]}}}`, t.source.resolution)
	_, err := fmt.Fprintf(t.conn, "--%s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n%s\r\n",
		tapoClientBoundary, len(body), body)
	if err != nil {
		return fmt.Errorf("asking the camera for video: %w", err)
	}
	return nil
}

// nextVideo returns the MPEG-TS in the next part that has any.
func (t *tapoStream) nextVideo() ([]byte, error) {
	for {
		t.conn.SetDeadline(time.Now().Add(tapoReadTimeout))
		header, body, err := t.nextPart()
		if err != nil {
			return nil, fmt.Errorf("reading from the camera: %w", err)
		}
		if header.Get("X-If-Encrypt") == "1" {
			if body, err = t.decrypt(body); err != nil {
				return nil, err
			}
		}
		switch kind, _, _ := strings.Cut(header.Get("Content-Type"), ";"); kind {
		case "video/mp2t":
			if len(body) > 0 {
				return body, nil
			}
		case "application/json":
			if err := tapoMessageError(body); err != nil {
				return nil, err
			}
		}
	}
}

// nextPart reads one part of the camera's multipart response.
func (t *tapoStream) nextPart() (textproto.MIMEHeader, []byte, error) {
	for {
		line, err := t.r.ReadSlice('\n')
		if err != nil && !errors.Is(err, bufio.ErrBufferFull) {
			return nil, nil, err
		}
		if strings.HasSuffix(strings.TrimRight(string(line), "\r\n"), tapoDeviceBoundary) {
			break
		}
	}
	header, err := textproto.NewReader(t.r).ReadMIMEHeader()
	if err != nil {
		return nil, nil, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(header.Get("Content-Length")))
	if err != nil || n < 0 || n > maxTapoPart {
		return nil, nil, fmt.Errorf("invalid part length %q", header.Get("Content-Length"))
	}
	body := make([]byte, n)
	_, err = io.ReadFull(t.r, body)
	return header, body, err
}

// tapoMessageError returns the error a JSON message from the camera
// reports, if any, or io.EOF if it says the stream is over.
func tapoMessageError(body []byte) error {
	var msg struct {
		ErrorCode int `json:"error_code"`
		Params    struct {
			ErrorCode int    `json:"error_code"`
			EventType string `json:"event_type"`
			Status    string `json:"status"`
		} `json:"params"`
	}
	if json.Unmarshal(body, &msg) != nil {
		return nil // not a message we know
	}
	if code := cmp.Or(msg.ErrorCode, msg.Params.ErrorCode); code != 0 {
		return fmt.Errorf("the camera refused to stream (error %d); it may already be streaming to too many devices", code)
	}
	if msg.Params.EventType == "stream_status" && msg.Params.Status == "finished" {
		return io.EOF
	}
	return nil
}

var authParam = regexp.MustCompile(`(\w+)=(?:"([^"]*)"|([^\s,]+))`)

// authParams parses the name="value" pairs of a WWW-Authenticate or
// Key-Exchange header.
func authParams(header string) map[string]string {
	params := map[string]string{}
	for _, m := range authParam.FindAllStringSubmatch(header, -1) {
		params[m[1]] = m[2] + m[3]
	}
	return params
}

// tapoPasswordHash is what the camera takes as the password: the upper-case
// hash of the Tapo account's.
func tapoPasswordHash(pass string, useSHA256 bool) string {
	if useSHA256 {
		return fmt.Sprintf("%X", sha256.Sum256([]byte(pass)))
	}
	return fmt.Sprintf("%X", md5.Sum([]byte(pass)))
}

func md5Hex(parts ...string) string {
	sum := md5.Sum([]byte(strings.Join(parts, ":")))
	return hex.EncodeToString(sum[:])
}

// tapoAuthorization answers a digest challenge (RFC 7616).
func tapoAuthorization(challenge map[string]string, hash, cnonce string) string {
	const nc, qop, uri = "00000001", "auth", "/stream"
	realm, nonce := challenge["realm"], challenge["nonce"]
	response := md5Hex(md5Hex(tapoUser, realm, hash), nonce, nc, cnonce, qop, md5Hex("POST", uri))
	auth := fmt.Sprintf(`Digest username="%s", realm="%s", nonce="%s", uri="%s", algorithm=MD5, qop=%s, nc=%s, cnonce="%s", response="%s"`,
		tapoUser, realm, nonce, uri, qop, nc, cnonce, response)
	if opaque := challenge["opaque"]; opaque != "" {
		auth += fmt.Sprintf(`, opaque="%s"`, opaque)
	}
	return auth
}

// tapoDecrypter returns the function that decrypts parts, given the
// response's Key-Exchange header. Every part starts from the same IV.
func tapoDecrypter(keyExchange, hash string) (func([]byte) ([]byte, error), error) {
	params := authParams(keyExchange)
	user, nonce := params["username"], params["nonce"]
	if nonce == "" {
		return nil, errors.New("the camera sent no encryption key")
	}
	if user == "none" {
		hash = tapoNoPassword
	}
	key := md5.Sum([]byte(nonce + ":" + hash))
	iv := md5.Sum([]byte(user + ":" + nonce))
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return nil, err
	}
	return func(b []byte) ([]byte, error) {
		bad := errors.New("the camera's video could not be decrypted")
		if len(b) == 0 || len(b)%aes.BlockSize != 0 {
			return nil, bad
		}
		cipher.NewCBCDecrypter(block, iv[:]).CryptBlocks(b, b)
		pad := int(b[len(b)-1])
		if pad == 0 || pad > aes.BlockSize {
			return nil, bad
		}
		return b[:len(b)-pad], nil
	}, nil
}
