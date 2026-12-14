// Copyright openbkn.ai
//
// Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

package app

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// A stop lets the request in flight finish, refuses new connections, and
// is a clean exit, so Run's deferred flushes run.
func TestServeFinishesRequestsInFlightOnStop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	entered, release := make(chan struct{}), make(chan struct{})
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(entered)
		<-release
		_, _ = io.WriteString(w, "done")
	}), ReadHeaderTimeout: time.Second}
	stop, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- serve(stop, srv, ln) }()

	url := "http://" + ln.Addr().String()
	answered := make(chan string, 1)
	go func() {
		resp, err := http.Get(url)
		if err != nil {
			answered <- "error: " + err.Error()
			return
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		answered <- string(body)
	}()
	<-entered
	cancel()

	select {
	case err := <-served:
		t.Fatalf("serve returned %v before the request finished", err)
	case <-time.After(100 * time.Millisecond):
	}
	if conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
		_ = conn.Close()
		t.Error("a new connection was accepted after the stop")
	}
	close(release)
	if got := <-answered; got != "done" {
		t.Errorf("request in flight got %q", got)
	}
	if err := <-served; err != nil {
		t.Errorf("serve = %v, want nil after a stop", err)
	}
}

func TestServeReturnsListenerFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	if err := serve(context.Background(), &http.Server{ReadHeaderTimeout: time.Second}, ln); err == nil {
		t.Error("serve on a closed listener returned nil")
	}
}
