package main

import (
	"context"
	"log/slog"
	"net"
)

// openPrivateAddr is the listener for address: the socket systemd passed this
// process, whatever --addr says, or a new one (PATCHES section 151.3).
func openPrivateAddr(address string) (net.Listener, error) {
	listeners, err := inheritedSystemdListeners()
	if err != nil {
		return nil, err
	}
	if len(listeners) == 0 {
		return openFreshPublicListener(address)
	}
	for _, unused := range listeners[1:] {
		_ = unused.Close()
	}
	slog.Info("using inherited systemd socket", "addr", listeners[0].Addr(), "asked", address)
	return listeners[0], nil
}

func openFreshPublicListener(address string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	network := "tcp"
	if ip := net.ParseIP(host); ip != nil {
		if ip.To4() != nil {
			network = "tcp4"
		} else {
			network = "tcp6"
		}
	}
	// `0.0.0.0:31415` is an IPv4 wildcard and binds IPv4 only, which is what it
	// says. It is also what upstream's macOS and GCP deployment templates
	// write, so a host whose clients arrive over IPv6 loses them the moment
	// its supervisor is upgraded to a build that honours the family.
	// Say so at startup instead of leaving it to be discovered by the clients.
	if network == "tcp4" && ip4WildcardHost(host) {
		slog.Warn("public listener is IPv4 only; IPv6 clients cannot reach it",
			"addr", address, "network", network,
			"fix", "use :"+portOf(address)+" to serve both families")
	}
	slog.Info("opening public listener", "addr", address, "network", network)
	return (&net.ListenConfig{}).Listen(context.Background(), network, address)
}

func ip4WildcardHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && ip.IsUnspecified() && ip.To4() != nil
}

func portOf(address string) string {
	if _, port, err := net.SplitHostPort(address); err == nil {
		return port
	}
	return ""
}
