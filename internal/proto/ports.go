package proto

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// The server's own ports, and those homebase gives to apps on 127.0.0.1.
const (
	AppPortStart = 20000
	AppPortEnd   = 29999
)

// CleanPorts checks the public `ports` of an app and writes them all as
// "8443/tcp" or "3478/udp", dropping repeated ones.
func CleanPorts(ports []string) ([]string, error) {
	var out []string
	for _, p := range ports {
		num, kind, ok := strings.Cut(strings.ToLower(strings.TrimSpace(p)), "/")
		if !ok {
			kind = "tcp"
		}
		n, err := portNumber(num)
		if err != nil || kind != "tcp" && kind != "udp" {
			return nil, Errf(CodeConfig, `use ports like "8443/tcp" or "3478/udp"`, "invalid port %q", p)
		}
		if kind == "tcp" {
			switch {
			case n == 22 || n == 80 || n == 443:
				return nil, Errf(CodeConfig, "pick another port; websites need none, the proxy serves them", "port %d/tcp belongs to the server's SSH and proxy", n)
			case n >= AppPortStart && n <= AppPortEnd:
				return nil, Errf(CodeConfig, "pick another port", "ports %d-%d/tcp are kept for homebase itself", AppPortStart, AppPortEnd)
			}
		}
		if c := fmt.Sprintf("%d/%s", n, kind); !slices.Contains(out, c) {
			out = append(out, c)
		}
	}
	return out, nil
}

// PortHealth tells whether `health` asks for a connection to a port of the
// container ("tcp:8443", "tls:8443") and not for HTTP on a path (kind "").
func PortHealth(health string) (kind string, port int, err error) {
	kind, num, ok := strings.Cut(health, ":")
	if !ok || kind != "tcp" && kind != "tls" {
		return "", 0, nil
	}
	if port, err = portNumber(num); err != nil {
		return "", 0, Errf(CodeConfig, `use a path like "/healthz", or "tcp:8443" or "tls:8443"`, "invalid health check %q", health)
	}
	return kind, port, nil
}

func portNumber(s string) (int, error) {
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != s {
		return 0, fmt.Errorf("invalid port %q", s)
	}
	return n, nil
}
