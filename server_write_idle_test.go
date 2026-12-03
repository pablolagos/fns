package fns

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

const writeIdleTest = 300 * time.Millisecond

func startWriteIdleServer(t *testing.T, h RequestHandler) (addr string, served chan error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{Handler: h, WriteIdleTimeout: writeIdleTest}
	served = make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			served <- err
			return
		}
		served <- s.ServeConn(c)
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String(), served
}

func dialWriteIdle(t *testing.T, addr string) net.Conn {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	return c
}

// More than every buffer between the handler and a client that reads nothing.
var writeIdleBody = bytes.Repeat([]byte("b"), 32<<20)

func TestWriteIdleTimeoutCutsAClientThatStopsReading(t *testing.T) {
	addr, served := startWriteIdleServer(t, func(ctx *RequestCtx) { ctx.SetBody(writeIdleBody) })
	_ = dialWriteIdle(t, addr) // and never read
	select {
	case err := <-served:
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("ServeConn returned %v, want a write timeout", err)
		}
	case <-time.After(10 * writeIdleTest):
		t.Fatal("the server is still writing to a client that reads nothing")
	}
}

func TestWriteIdleTimeoutLetsASlowReaderFinish(t *testing.T) {
	body := writeIdleBody[:8<<20]
	addr, served := startWriteIdleServer(t, func(ctx *RequestCtx) { ctx.SetBody(body) })
	c := dialWriteIdle(t, addr)
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(64 << 10)
	}
	// 256 KB every 50 ms: about 1.6 s in all, five write timeouts, while
	// each wait is a sixth of one.
	br := bufio.NewReader(&pacedReader{r: c, step: 256 << 10, every: 50 * time.Millisecond})
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil || n != int64(len(body)) {
		t.Fatalf("read %d bytes, err %v; want %d", n, err, len(body))
	}
	_ = c.Close()
	if err := <-served; err != nil {
		t.Fatalf("ServeConn: %v", err)
	}
}

func TestWriteIdleTimeoutDoesNotCutAPauseBetweenWrites(t *testing.T) {
	addr, served := startWriteIdleServer(t, func(ctx *RequestCtx) {
		ctx.SetBodyStreamWriter(func(w *bufio.Writer) {
			for i := 0; i < 3; i++ {
				if i > 0 {
					time.Sleep(2 * writeIdleTest)
				}
				_, _ = w.WriteString("event;")
				_ = w.Flush()
			}
		})
	})
	c := dialWriteIdle(t, addr)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil || string(b) != "event;event;event;" {
		t.Fatalf("got %q, err %v", b, err)
	}
	_ = c.Close()
	if err := <-served; err != nil {
		t.Fatalf("ServeConn: %v", err)
	}
}

// pacedReader reads at most step bytes every interval.
type pacedReader struct {
	r     io.Reader
	step  int
	every time.Duration
	left  int
}

func (p *pacedReader) Read(b []byte) (int, error) {
	if p.left == 0 {
		time.Sleep(p.every)
		p.left = p.step
	}
	if len(b) > p.left {
		b = b[:p.left]
	}
	n, err := p.r.Read(b)
	p.left -= n
	return n, err
}

// A response cut by WriteIdleTimeout leaves part of itself on the wire, so
// the connection must not carry a pipelined second response: on plain TCP the
// socket survives the timeout, and the second response would be read as the
// rest of the first one's body.
func TestWriteIdleTimeoutClosesTheConnectionItCut(t *testing.T) {
	var secondHandled atomic.Int32
	addr, served := startWriteIdleServer(t, func(ctx *RequestCtx) {
		if string(ctx.Path()) == "/second" {
			secondHandled.Add(1)
			ctx.SetBodyString("SECOND-RESPONSE")
			return
		}
		ctx.DisableBuffering()
		ctx.Response.Header.SetContentLength(len(writeIdleBody))
		_, _ = ctx.Write(writeIdleBody)
	})
	c := dialWriteIdle(t, addr) // GET /
	if _, err := io.WriteString(c, "GET /second HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * writeIdleTest) // read nothing: the first response is cut
	select {
	case <-served:
	case <-time.After(10 * writeIdleTest):
		t.Fatal("the server is still serving the connection it cut")
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, _ := io.ReadAll(c)
	if bytes.Contains(got, []byte("SECOND-RESPONSE")) {
		t.Fatalf("the second response was written after the cut one (%d bytes read)", len(got))
	}
	if secondHandled.Load() != 0 {
		t.Fatal("a request pipelined behind the cut response was still handled")
	}
}

// The response writer is kept for every request on a connection, so whether
// a request's own WriteTimeout applies must follow each request, in both
// directions, not the first request on the connection.
func TestWriteIdleTimeoutFollowsEachRequestOnAConnection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		hardFirst bool
	}{{"idle request, then one with its own WriteTimeout", false}, {"one with its own WriteTimeout, then an idle request", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			s := &Server{
				Handler:          func(ctx *RequestCtx) { ctx.SetBody(writeIdleBody) },
				WriteIdleTimeout: writeIdleTest,
				HeaderReceived: func(h *RequestHeader) RequestConfig {
					if string(h.RequestURI()) == "/hard" {
						return RequestConfig{WriteTimeout: time.Hour}
					}
					return RequestConfig{}
				},
			}
			served := make(chan error, 1)
			go func() {
				c, err := ln.Accept()
				if err != nil {
					served <- err
					return
				}
				served <- s.ServeConn(c)
			}()
			c, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			br := bufio.NewReader(c)
			get := func(path string, stall time.Duration) error {
				if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					return err
				}
				time.Sleep(stall)
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					return err
				}
				n, err := io.Copy(io.Discard, resp.Body)
				if err == nil && n != int64(len(writeIdleBody)) {
					err = io.ErrUnexpectedEOF
				}
				return err
			}
			// A stall of twice the idle timeout: fatal for an idle-bounded
			// request, harmless under a one-hour WriteTimeout.
			if tc.hardFirst {
				if err := get("/hard", 2*writeIdleTest); err != nil {
					t.Fatalf("the request with its own WriteTimeout was cut: %v", err)
				}
				_ = get("/idle", 2*writeIdleTest)
				select {
				case <-served:
				case <-time.After(10 * writeIdleTest):
					t.Fatal("the idle-bounded request after it was not cut")
				}
			} else {
				if err := get("/idle", 0); err != nil {
					t.Fatal(err)
				}
				if err := get("/hard", 2*writeIdleTest); err != nil {
					t.Fatalf("the request with its own WriteTimeout was cut: %v", err)
				}
			}
		})
	}
}

// A Range request for a file arrives exact through the idle writer.
func TestWriteIdleTimeoutSendsAFileRange(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "body")
	if err != nil {
		t.Fatal(err)
	}
	body := make([]byte, 3<<20)
	for i := range body {
		body[i] = byte(i % 251)
	}
	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}
	name := f.Name()
	_ = f.Close()
	addr, served := startWriteIdleServer(t, func(ctx *RequestCtx) { ctx.SendFile(name) })
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\nRange: bytes=100000-2200000\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, body[100000:2200001]) {
		t.Fatalf("status %d, %d bytes, err %v", resp.StatusCode, len(got), err)
	}
	<-served
}

// A request's own WriteTimeout (RequestConfig) is a hard bound the idle
// timeout must not replace with one that moves.
func TestWriteIdleTimeoutLeavesARequestWriteTimeoutAlone(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	s := &Server{
		Handler:          func(ctx *RequestCtx) { ctx.SetBody(writeIdleBody[:8<<20]) },
		WriteIdleTimeout: time.Hour,
		HeaderReceived:   func(*RequestHeader) RequestConfig { return RequestConfig{WriteTimeout: writeIdleTest} },
	}
	served := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			served <- err
			return
		}
		served <- s.ServeConn(c)
	}()
	c := dialWriteIdle(t, ln.Addr().String())
	// A slow reader that keeps reading: under the idle timeout alone it would
	// finish, under the request's hard 300 ms bound it must not.
	go func() {
		_, _ = io.Copy(io.Discard, &pacedReader{r: c, step: 256 << 10, every: 100 * time.Millisecond})
	}()
	select {
	case err := <-served:
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("ServeConn returned %v, want the request's write timeout", err)
		}
	case <-time.After(20 * writeIdleTest):
		t.Fatal("the request's WriteTimeout was replaced by the idle timeout")
	}
}

// A file sent with SendFile arrives whole through the idle writer.
func TestWriteIdleTimeoutSendsAFile(t *testing.T) {
	f, err := os.CreateTemp(t.TempDir(), "body")
	if err != nil {
		t.Fatal(err)
	}
	body := writeIdleBody[:3<<20+123]
	if _, err := f.Write(body); err != nil {
		t.Fatal(err)
	}
	name := f.Name()
	_ = f.Close()
	addr, served := startWriteIdleServer(t, func(ctx *RequestCtx) { ctx.SendFile(name) })
	c := dialWriteIdle(t, addr)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil || n != int64(len(body)) {
		t.Fatalf("read %d, err %v; want %d", n, err, len(body))
	}
	_ = c.Close()
	<-served
}
