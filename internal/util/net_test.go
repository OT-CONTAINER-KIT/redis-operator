package util

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

type stubUDPConn struct {
	localAddr net.Addr
}

func (c *stubUDPConn) Read([]byte) (int, error)         { return 0, nil }
func (c *stubUDPConn) Write(b []byte) (int, error)      { return len(b), nil }
func (c *stubUDPConn) Close() error                     { return nil }
func (c *stubUDPConn) LocalAddr() net.Addr              { return c.localAddr }
func (c *stubUDPConn) RemoteAddr() net.Addr             { return nil }
func (c *stubUDPConn) SetDeadline(time.Time) error      { return nil }
func (c *stubUDPConn) SetReadDeadline(time.Time) error  { return nil }
func (c *stubUDPConn) SetWriteDeadline(time.Time) error { return nil }

func Test_GetLocalIP_ReturnsValidIP(t *testing.T) {
	ip, err := GetLocalIP()
	if err != nil {
		t.Skipf("GetLocalIP requires network connectivity in this environment: %v", err)
	}

	if ip == "" {
		t.Fatal("GetLocalIP returned empty string")
	}

	parsed := net.ParseIP(ip)
	if parsed == nil {
		t.Fatalf("GetLocalIP returned invalid IP: %q", ip)
	}
}

func Test_getLocalIP_IPv4Success(t *testing.T) {
	var attempts []string
	ip, err := getLocalIP(context.Background(), func(_ context.Context, _, addr string) (net.Conn, error) {
		attempts = append(attempts, addr)
		return &stubUDPConn{localAddr: &net.UDPAddr{IP: net.ParseIP("10.244.0.9"), Port: 12345}}, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ip != "10.244.0.9" {
		t.Fatalf("got IP %q, want %q", ip, "10.244.0.9")
	}
	if !slices.Equal(attempts, []string{"8.8.8.8:80"}) {
		t.Fatalf("got attempts %v, want [8.8.8.8:80]", attempts)
	}
}

func Test_getLocalIP_IPv6Fallback(t *testing.T) {
	var attempts []string
	ip, err := getLocalIP(context.Background(), func(_ context.Context, _, addr string) (net.Conn, error) {
		attempts = append(attempts, addr)
		if addr == "8.8.8.8:80" {
			return nil, &net.OpError{Op: "dial", Net: "udp", Err: errors.New("network is unreachable")}
		}
		return &stubUDPConn{localAddr: &net.UDPAddr{IP: net.ParseIP("fd00:177:177::5d23"), Port: 12345}}, nil
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ip != "fd00:177:177::5d23" {
		t.Fatalf("got IP %q, want %q", ip, "fd00:177:177::5d23")
	}
	if !slices.Equal(attempts, []string{"8.8.8.8:80", "[2001:4860:4860::8888]:80"}) {
		t.Fatalf("got attempts %v, want [8.8.8.8:80 [2001:4860:4860::8888]:80]", attempts)
	}
}

func Test_getLocalIP_BothDialErrorsRetained(t *testing.T) {
	v4Err := &net.OpError{Op: "dial", Net: "udp4", Err: errors.New("v4 unreachable")}
	v6Err := &net.OpError{Op: "dial", Net: "udp6", Err: errors.New("v6 unsupported")}

	_, err := getLocalIP(context.Background(), func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr == "8.8.8.8:80" {
			return nil, v4Err
		}
		return nil, v6Err
	})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !errors.Is(err, v4Err) || !errors.Is(err, v6Err) {
		t.Fatalf("expected joined error to wrap both dial errors, got: %v", err)
	}
	if !strings.Contains(err.Error(), "8.8.8.8:80") || !strings.Contains(err.Error(), "[2001:4860:4860::8888]:80") {
		t.Fatalf("expected error message to include both targets, got: %v", err)
	}
}
