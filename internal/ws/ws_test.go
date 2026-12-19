package ws

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWebSocketTextBinaryAndSubprotocol(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := Upgrade(w, r, "binary")
		if err != nil {
			t.Errorf("Upgrade: %v", err)
			return
		}
		defer conn.Close()
		if conn.Subprotocol() != "binary" {
			t.Errorf("server subprotocol = %q, want binary", conn.Subprotocol())
		}
		ctx := context.Background()
		for i := 0; i < 2; i++ {
			op, msg, err := conn.ReadMessage(ctx)
			if err != nil {
				t.Errorf("server ReadMessage: %v", err)
				return
			}
			switch op {
			case OpcodeText:
				_ = conn.WriteText(append([]byte("echo:"), msg...))
			case OpcodeBinary:
				_ = conn.WriteBinary(append([]byte{0xff}, msg...))
			}
		}
	}))
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := Dial(ctx, wsURL, nil, map[string]string{"Sec-WebSocket-Protocol": "binary"})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()

	if client.Subprotocol() != "binary" {
		t.Fatalf("client subprotocol = %q, want binary", client.Subprotocol())
	}
	if err := client.WritePing([]byte("hi")); err != nil {
		t.Fatalf("WritePing: %v", err)
	}
	if err := client.WriteText([]byte("hello")); err != nil {
		t.Fatalf("WriteText: %v", err)
	}
	op, msg, err := client.ReadMessage(ctx)
	if err != nil || op != OpcodeText || string(msg) != "echo:hello" {
		t.Fatalf("text echo = (%d, %q, %v)", op, msg, err)
	}

	large := bytes.Repeat([]byte{0x42}, 70000)
	if err := client.WriteBinary(large); err != nil {
		t.Fatalf("WriteBinary: %v", err)
	}
	op, msg, err = client.ReadMessage(ctx)
	if err != nil || op != OpcodeBinary || len(msg) != len(large)+1 || msg[0] != 0xff {
		t.Fatalf("binary echo unexpected: op=%d len=%d err=%v", op, len(msg), err)
	}
}
