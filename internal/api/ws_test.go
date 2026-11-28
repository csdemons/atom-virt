package api

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWSFrameWrite(t *testing.T) {
	cases := []struct {
		size      int
		headerLen int
	}{
		{10, 2},     // 7-bit length
		{300, 4},    // 16-bit length
		{70000, 10}, // 64-bit length
	}
	for _, c := range cases {
		payload := bytes.Repeat([]byte{0x41}, c.size)
		var buf bytes.Buffer
		if err := writeWSFrame(&buf, 0x2, payload); err != nil {
			t.Fatalf("write %d: %v", c.size, err)
		}
		raw := buf.Bytes()
		if raw[0] != 0x82 {
			t.Fatalf("size %d: first byte = %#x, want 0x82", c.size, raw[0])
		}
		if len(raw) != c.headerLen+c.size {
			t.Fatalf("size %d: total %d bytes, want %d", c.size, len(raw), c.headerLen+c.size)
		}
		if !bytes.Equal(raw[c.headerLen:], payload) {
			t.Fatalf("size %d: payload mismatch", c.size)
		}
	}
}

func TestWSFrameRead(t *testing.T) {
	for _, size := range []int{0, 10, 300, 70000} {
		payload := bytes.Repeat([]byte{0x42}, size)
		reader := bufio.NewReader(bytes.NewReader(maskedFrame(0x2, payload)))

		opcode, got, err := readWSFrame(reader)
		if err != nil {
			t.Fatalf("size %d: %v", size, err)
		}
		if opcode != 0x2 {
			t.Fatalf("size %d: opcode = %d", size, opcode)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("size %d: payload mismatch (%d vs %d bytes)", size, len(got), len(payload))
		}
	}
}

func maskedFrame(opcode byte, payload []byte) []byte {
	head := []byte{0x80 | opcode}
	n := len(payload)
	switch {
	case n < 126:
		head = append(head, 0x80|byte(n))
	case n <= 65535:
		head = append(head, 0x80|126, byte(n>>8), byte(n))
	default:
		head = append(head, 0x80|127, 0, 0, 0, 0, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
	mask := []byte{0xA1, 0xB2, 0xC3, 0xD4}
	out := append(head, mask...)
	for i, b := range payload {
		out = append(out, b^mask[i%4])
	}
	return out
}

func TestWebSocketProxy(t *testing.T) {
	// An echo server stands in for the VNC stream.
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer upstream.Close()

	go func() {
		conn, err := upstream.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		buf := make([]byte, 64)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				conn.Write(buf[:n])
			}
			if err != nil {
				return
			}
		}
	}()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up, err := net.Dial("tcp", upstream.Addr().String())
		if err != nil {
			http.Error(w, "no upstream", http.StatusBadGateway)
			return
		}
		defer up.Close()

		conn, rw, err := upgradeWebSocket(w, r)
		if err != nil {
			return
		}
		defer conn.Close()
		proxyWS(conn, rw, up)
	}))
	defer srv.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))

	handshake := "GET / HTTP/1.1\r\nHost: test\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n"
	if _, err := io.WriteString(conn, handshake); err != nil {
		t.Fatalf("handshake write: %v", err)
	}

	reader := bufio.NewReader(conn)
	status, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("handshake read: %v", err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("expected 101, got %q", status)
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("header read: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}

	// Send one masked binary frame and expect the same bytes back.
	if _, err := conn.Write(maskedFrame(0x2, []byte("vnc-bytes"))); err != nil {
		t.Fatalf("frame write: %v", err)
	}
	opcode, payload, err := readWSFrame(reader)
	if err != nil {
		t.Fatalf("frame read: %v", err)
	}
	if opcode != 0x2 || string(payload) != "vnc-bytes" {
		t.Fatalf("got opcode %d payload %q", opcode, payload)
	}
}

func TestUpgradeRejectsPlainRequest(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	if _, _, err := upgradeWebSocket(rec, req); err == nil {
		t.Fatal("a plain request must not be upgraded")
	}
}
