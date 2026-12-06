package util

import (
	"context"
	"errors"
	"fmt"
	"net"
	"time"
)

// GetLocalIP returns the IP address of the local network interface that would
// be used to reach an external host. It tries IPv4 first (8.8.8.8) and falls
// back to IPv6 (2001:4860:4860::8888, Google's public DNS64 server) so that
// it works correctly on IPv4-only, IPv6-only and dual-stack clusters.
// This replaces the previous implementation which hard-coded an IPv4 target,
// silently returning an error on pure-IPv6 clusters (#1898).
func GetLocalIP() (string, error) {
	dialer := net.Dialer{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	return getLocalIP(ctx, dialer.DialContext)
}

func getLocalIP(ctx context.Context, dial func(ctx context.Context, network, address string) (net.Conn, error)) (string, error) {
	var errs []error
	for _, target := range []string{"8.8.8.8:80", "[2001:4860:4860::8888]:80"} {
		conn, err := dial(ctx, "udp", target)
		if err != nil {
			errs = append(errs, fmt.Errorf("dial %s: %w", target, err))
			continue
		}
		localAddr, ok := conn.LocalAddr().(*net.UDPAddr)
		_ = conn.Close()
		if !ok {
			errs = append(errs, fmt.Errorf("unexpected local address type %T for %s", conn.LocalAddr(), target))
			continue
		}
		return localAddr.IP.String(), nil
	}
	return "", fmt.Errorf("failed to determine local IP: %w", errors.Join(errs...))
}
