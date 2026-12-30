package mcpbroker

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// closeErrListener closes the wrapped listener and then reports err.
type closeErrListener struct {
	net.Listener
	err error
}

func (l closeErrListener) Close() error {
	_ = l.Listener.Close()
	return l.err
}

func newTestBroker(t *testing.T, handler http.HandlerFunc) *Broker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	b := &Broker{
		ln:           ln,
		baseCtx:      baseCtx,
		baseCancel:   baseCancel,
		keepAlive:    sseKeepAlive,
		threadTokens: map[string]string{"t1": "token"},
		srv: &http.Server{
			Handler:     handler,
			BaseContext: func(net.Listener) context.Context { return baseCtx },
		},
	}
	t.Cleanup(func() {
		baseCancel()
		_ = b.srv.Close()
		_ = ln.Close()
	})
	return b
}

// serveTestBroker runs Serve and returns once it has answered a request, so
// the http.Server is known to own the listener.
func serveTestBroker(t *testing.T, b *Broker) <-chan error {
	t.Helper()
	served := make(chan error, 1)
	go func() { served <- b.srv.Serve(b.ln) }()
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := client.Get(b.URL())
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	_ = resp.Body.Close()
	return served
}

func wantServeClosed(t *testing.T, served <-chan error) {
	t.Helper()
	select {
	case err := <-served:
		if !errors.Is(err, http.ErrServerClosed) {
			t.Fatalf("Serve = %v, want http.ErrServerClosed", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not exit")
	}
}

func wantListenerClosed(t *testing.T, ln net.Listener) {
	t.Helper()
	if tcp, ok := ln.(*net.TCPListener); ok {
		_ = tcp.SetDeadline(time.Now().Add(time.Second))
	}
	conn, err := ln.Accept()
	if err == nil {
		_ = conn.Close()
	}
	if !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Accept = %v, want net.ErrClosed", err)
	}
}

func TestBrokerShutdownBeforeServe(t *testing.T) {
	b := newTestBroker(t, func(http.ResponseWriter, *http.Request) {})
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	wantListenerClosed(t, b.ln)
	if _, err := b.IssueToken("t2"); !errors.Is(err, ErrBrokerClosed) {
		t.Fatalf("IssueToken after Close = %v, want ErrBrokerClosed", err)
	}

	served := make(chan error, 1)
	go func() { served <- b.srv.Serve(b.ln) }()
	wantServeClosed(t, served)
	if err := b.Close(); err != nil {
		t.Fatalf("Close after late Serve: %v", err)
	}
}

func TestBrokerShutdownConcurrentAndRepeated(t *testing.T) {
	b := newTestBroker(t, func(http.ResponseWriter, *http.Request) {})
	served := serveTestBroker(t, b)

	errs := make(chan error, 8)
	for range cap(errs) {
		go func() { errs <- b.Close() }()
	}
	for range cap(errs) {
		if err := <-errs; err != nil {
			t.Errorf("concurrent Close: %v", err)
		}
	}
	wantServeClosed(t, served)
	wantListenerClosed(t, b.ln)
	if err := b.Close(); err != nil {
		t.Fatalf("repeated Close: %v", err)
	}
}

func TestBrokerShutdownAlreadyClosedListener(t *testing.T) {
	b := newTestBroker(t, func(http.ResponseWriter, *http.Request) {})
	served := serveTestBroker(t, b)
	if err := b.ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-served:
	case <-time.After(10 * time.Second):
		t.Fatal("Serve did not exit")
	}
}

func TestBrokerShutdownReportsCloseError(t *testing.T) {
	for _, serving := range []bool{false, true} {
		b := newTestBroker(t, func(http.ResponseWriter, *http.Request) {})
		wantErr := errors.New("close failed")
		b.ln = closeErrListener{Listener: b.ln, err: wantErr}
		var served <-chan error
		if serving {
			served = serveTestBroker(t, b)
		}
		for range 2 {
			if err := b.Close(); !errors.Is(err, wantErr) {
				t.Fatalf("serving=%v: Close = %v, want %v", serving, err, wantErr)
			}
		}
		if serving {
			wantServeClosed(t, served)
		}
	}
}

func TestBrokerShutdownTimeoutClosesHungConnection(t *testing.T) {
	entered := make(chan struct{})
	released := make(chan struct{})
	b := newTestBroker(t, func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/hang" {
			return
		}
		close(entered)
		// Stalled body read does not unblock on baseCancel() alone; only force-closing the connection ends it.
		_, _ = io.Copy(io.Discard, r.Body)
		close(released)
	})
	served := serveTestBroker(t, b)

	conn, err := net.Dial("tcp", b.Addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	if _, err := io.WriteString(conn, "POST /hang HTTP/1.1\r\nHost: localhost\r\nContent-Length: 10\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("handler not reached")
	}

	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	if err := b.shutdownContext(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdownContext = %v, want context.DeadlineExceeded", err)
	}
	if err := b.Close(); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("repeated Close = %v, want context.DeadlineExceeded", err)
	}
	select {
	case <-released:
	case <-time.After(10 * time.Second):
		t.Fatal("hung request not force-closed")
	}
	var netErr net.Error
	if n, err := conn.Read(make([]byte, 1)); n != 0 || err == nil || (errors.As(err, &netErr) && netErr.Timeout()) {
		t.Fatalf("Read = %d, %v, want closed connection", n, err)
	}
	wantServeClosed(t, served)
	wantListenerClosed(t, b.ln)
}
