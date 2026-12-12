package adb

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"
)

func readSmartRequest(c net.Conn) (string, error) {
	var h [4]byte
	if _, err := io.ReadFull(c, h[:]); err != nil {
		return "", err
	}
	n, err := strconv.ParseUint(string(h[:]), 16, 32)
	if err != nil {
		return "", err
	}
	b := make([]byte, n)
	_, err = io.ReadFull(c, b)
	return string(b), err
}

func hexBlock(s string) string {
	return fmt.Sprintf("%04x%s", len(s), s)
}

func startFakeSmartServer(t *testing.T, handler func(req string, c net.Conn)) *Client {
	t.Helper()
	return &Client{
		Addr: "pipe",
		dialFunc: func(ctx context.Context) (net.Conn, error) {
			clientConn, serverConn := net.Pipe()
			go func() {
				defer serverConn.Close()
				req, err := readSmartRequest(serverConn)
				if err != nil {
					return
				}
				handler(req, serverConn)
			}()
			return clientConn, nil
		},
	}
}

func TestConnect(t *testing.T) {
	tests := []struct {
		name    string
		reply   string
		fail    bool
		wantErr bool
	}{
		{name: "connected", reply: "connected to 192.168.1.50:5555", wantErr: false},
		{name: "already connected", reply: "already connected to 192.168.1.50:5555", wantErr: false},
		{name: "needs auth", reply: "failed to authenticate to 192.168.1.50:5555", wantErr: false},
		{name: "cannot connect", reply: "cannot connect to 192.168.1.50:5555: Connection refused", wantErr: true},
		{name: "server fail", reply: "bad address", fail: true, wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			client := startFakeSmartServer(t, func(req string, c net.Conn) {
				if req != "host:connect:192.168.1.50:5555" {
					io.WriteString(c, "FAIL"+hexBlock("unexpected request: "+req))
					return
				}
				if tc.fail {
					io.WriteString(c, "FAIL"+hexBlock(tc.reply))
					return
				}
				io.WriteString(c, "OKAY"+hexBlock(tc.reply))
			})
			msg, err := client.Connect(context.Background(), "192.168.1.50:5555")
			if (err != nil) != tc.wantErr {
				t.Fatalf("Connect() err = %v, wantErr = %v (msg=%q)", err, tc.wantErr, msg)
			}
			if !tc.fail && msg != tc.reply {
				t.Fatalf("Connect() msg = %q, want %q", msg, tc.reply)
			}
		})
	}
}

func TestConnect_ContextCancel(t *testing.T) {
	blockCh := make(chan struct{})
	t.Cleanup(func() { close(blockCh) })

	client := startFakeSmartServer(t, func(req string, c net.Conn) {
		io.WriteString(c, "OKAY")
		<-blockCh
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := client.Connect(ctx, "192.168.1.50:5555")
	if err == nil {
		t.Fatal("Connect() expected error on cancelled context, got nil")
	}
}

func TestDisconnect(t *testing.T) {
	t.Run("okay", func(t *testing.T) {
		client := startFakeSmartServer(t, func(req string, c net.Conn) {
			if req != "host:disconnect:192.168.1.50:5555" {
				io.WriteString(c, "FAIL"+hexBlock("unexpected: "+req))
				return
			}
			io.WriteString(c, "OKAY"+hexBlock("disconnected 192.168.1.50:5555"))
		})
		if err := client.Disconnect(context.Background(), "192.168.1.50:5555"); err != nil {
			t.Fatalf("Disconnect() unexpected error: %v", err)
		}
	})

	t.Run("fail", func(t *testing.T) {
		client := startFakeSmartServer(t, func(req string, c net.Conn) {
			io.WriteString(c, "FAIL"+hexBlock("no such device"))
		})
		err := client.Disconnect(context.Background(), "192.168.1.50:5555")
		if err == nil || !strings.Contains(err.Error(), "no such device") {
			t.Fatalf("Disconnect() err = %v, want 'no such device'", err)
		}
	})
}
