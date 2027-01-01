// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				io.Copy(c, c)
			}()
		}
	}()
	return ln.Addr().String()
}

func wsURL(srv *httptest.Server, path string) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http") + path
}

func TestBridgeCarriesBytes(t *testing.T) {
	srv := httptest.NewServer(newHandler(map[string]string{"staging": echoServer(t)}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	c, _, err := websocket.Dial(ctx, wsURL(srv, "/ssh/staging"), nil)
	if err != nil {
		t.Fatal(err)
	}
	c.SetReadLimit(-1)
	conn := websocket.NetConn(ctx, c, websocket.MessageBinary)
	defer conn.Close()

	// Larger than one WebSocket message of any client in use.
	want := make([]byte, 4<<20)
	rand.Read(want)
	go func() {
		for off := 0; off < len(want); off += 256 << 10 {
			if _, err := conn.Write(want[off : off+256<<10]); err != nil {
				return
			}
		}
	}()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(conn, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("echo through the bridge: %v", err)
	}
}

func TestBridgeRefusals(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	down := ln.Addr().String()
	ln.Close()
	srv := httptest.NewServer(newHandler(map[string]string{"staging": echoServer(t), "prod": down}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	for path, want := range map[string]int{"/ssh/other": http.StatusNotFound, "/ssh/prod": http.StatusBadGateway} {
		_, resp, err := websocket.Dial(ctx, wsURL(srv, path), nil)
		if err == nil || resp == nil || resp.StatusCode != want {
			t.Errorf("%s: got %v, %v, want %d", path, resp, err, want)
		}
	}

	for range maxConnsPerIP {
		c, _, err := websocket.Dial(ctx, wsURL(srv, "/ssh/staging"), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
	}
	_, resp, err := websocket.Dial(ctx, wsURL(srv, "/ssh/staging"), nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over the per-address cap: got %v, %v, want 429", resp, err)
	}
}

// TestWebsocatClient uses the client that ssh_config_websocket names.
func TestWebsocatClient(t *testing.T) {
	wsBin, err := exec.LookPath("websocat")
	if err != nil {
		t.Skip("websocat not installed")
	}
	srv := httptest.NewServer(newHandler(map[string]string{"staging": echoServer(t)}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	want := make([]byte, 4<<20)
	rand.Read(want)
	cmd := exec.CommandContext(ctx, wsBin, "--binary", "-", wsURL(srv, "/ssh/staging"))
	// websocat hangs up at the end of its input, so it stays open until the echo is read.
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait()
	defer in.Close()
	go in.Write(want)
	got := make([]byte, len(want))
	if _, err := io.ReadFull(out, got); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("echo through websocat and the bridge: %v", err)
	}
}
