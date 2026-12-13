package main

import (
	"context"
	"net"
	"os"
	"reflect"
	"sync"
	"syscall"
	"testing"
	"time"
)

// The Unix socket is named after -addr's port (5433 without TCP); a
// port that is not a number cannot name one.
func TestPortOf(t *testing.T) {
	for addr, want := range map[string]int{"": 5433, "127.0.0.1:5433": 5433, ":6000": 6000, "[::1]:7": 7} {
		if got, err := portOf(addr); err != nil || got != want {
			t.Errorf("portOf(%q) = %d, %v; want %d", addr, got, err, want)
		}
	}
	for _, bad := range []string{"localhost", "127.0.0.1:pg", "127.0.0.1:99999"} {
		if _, err := portOf(bad); err == nil {
			t.Errorf("portOf(%q) accepted", bad)
		}
	}
}

type fakeServerRunner struct {
	mu          sync.Mutex
	lns         []net.Listener
	serving     chan struct{}
	queryDrain  time.Duration
	recordEvent func(string)
}

func (f *fakeServerRunner) Serve(ln net.Listener) error {
	f.mu.Lock()
	f.lns = append(f.lns, ln)
	f.mu.Unlock()
	select {
	case f.serving <- struct{}{}:
	default:
	}
	for {
		c, err := ln.Accept()
		if err != nil {
			return nil
		}
		c.Close()
	}
}

func (f *fakeServerRunner) Shutdown(ctx context.Context) error {
	// Mimic pgwire.Server.Shutdown: close listeners immediately (unblocking
	// Serve!) while still draining active queries before returning.
	f.mu.Lock()
	lns := append([]net.Listener(nil), f.lns...)
	f.mu.Unlock()
	for _, ln := range lns {
		ln.Close()
	}
	select {
	case <-time.After(f.queryDrain):
	case <-ctx.Done():
		return ctx.Err()
	}
	f.recordEvent("pg_shutdown_done")
	return nil
}

// TestServeAndShutdownOrder (NP-06): closing listeners unblocks Serve
// immediately, yet serveAndShutdown must wait for srv.Shutdown to finish
// draining active queries before shutting down metrics, closing the
// replicator, and closing the engine.
func TestServeAndShutdownOrder(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var events []string
	record := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}

	srv := &fakeServerRunner{
		serving:     make(chan struct{}, 1),
		queryDrain:  50 * time.Millisecond,
		recordEvent: record,
	}
	sig := make(chan os.Signal, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		serveAndShutdown(
			srv,
			[]net.Listener{ln},
			sig,
			5*time.Second,
			func(context.Context) error {
				record("metrics_shutdown_done")
				return nil
			},
			func() error {
				record("repl_closed")
				return nil
			},
			func() error {
				record("engine_closed")
				return nil
			},
		)
	}()

	select {
	case <-srv.serving:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not start")
	}

	sig <- syscall.SIGTERM

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("serveAndShutdown timed out")
	}

	want := []string{"pg_shutdown_done", "metrics_shutdown_done", "repl_closed", "engine_closed"}
	if !reflect.DeepEqual(events, want) {
		t.Fatalf("shutdown order = %v, want %v", events, want)
	}
}
