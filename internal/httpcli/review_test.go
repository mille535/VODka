package httpcli_test

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"

	"vodka/internal/httpcli"
)

// F14: a server that never completes the TLS handshake must time out
// via TLSHandshakeTimeout (set to the connect timeout).
func TestF14TLSHandshakeTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold the connection open without ever replying.
			go func() {
				time.Sleep(10 * time.Second)
				c.Close()
			}()
		}
	}()
	c := httpcli.New(httpcli.Options{Connect: 50 * time.Millisecond, Headers: 50 * time.Millisecond, NoData: 50 * time.Millisecond})
	req, err := http.NewRequestWithContext(context.Background(), "GET", "https://"+ln.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = c.Do(context.Background(), req)
	if err == nil {
		t.Fatal("expected handshake timeout error")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("handshake took %v", time.Since(start))
	}
}
