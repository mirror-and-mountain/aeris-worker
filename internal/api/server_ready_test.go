package api

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestServeReportsReadyOnlyAfterBinding(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan net.Addr, 1)
	done := make(chan error, 1)
	go func() {
		done <- Serve(ctx, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}), nil, func(address net.Addr) { ready <- address })
	}()
	select {
	case address := <-ready:
		client := &http.Client{Timeout: 2 * time.Second}
		response, err := client.Get("http://" + address.String())
		if err != nil {
			t.Fatalf("ready listener did not respond: %v", err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusOK {
			t.Fatalf("unexpected status: %d", response.StatusCode)
		}
	case err := <-done:
		t.Fatalf("server exited before readiness: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("server did not report readiness")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestServeDoesNotReportReadyWhenPortIsOccupied(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	called := false
	err = Serve(context.Background(), listener.Addr().String(), http.NotFoundHandler(), nil, func(net.Addr) { called = true })
	if err == nil || !strings.Contains(err.Error(), "listen on") || called {
		t.Fatalf("expected a bind error without readiness; err=%v ready=%v", err, called)
	}
}
