package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
)

var errNoMatchingInheritedFrontListener = errors.New("no matching inherited front listener")

// openFrontPublicListener is the listener for address: the socket systemd
// passed this process, or a new one. The supervisor's --addr comes from here
// (PATCHES section 151.3).
func openFrontPublicListener(address string) (net.Listener, bool, error) {
	listeners, err := inheritedSystemdListeners()
	if err != nil {
		return nil, false, err
	}
	return selectOrOpenFrontPublicListener(address, listeners, openFreshPublicListener)
}

func selectOrOpenFrontPublicListener(
	address string,
	listeners []net.Listener,
	opener func(string) (net.Listener, error),
) (net.Listener, bool, error) {
	if len(listeners) == 0 {
		listener, err := opener(address)
		return listener, false, err
	}
	if len(listeners) == 1 {
		listener := listeners[0]
		if _, err := frontListenerDescriptorStoreSlot(listener.Addr()); err == nil {
			if !listenerAddressMatches(listener.Addr(), address) {
				slog.Info("using sole retained front listener as the durable active address",
					"retained_address", listener.Addr(), "configured_address", address)
			}
			return listener, true, nil
		}
	}
	listener, err := selectFrontPublicListener(address, listeners)
	if err == nil {
		return listener, true, nil
	}
	if !errors.Is(err, errNoMatchingInheritedFrontListener) {
		return nil, false, err
	}
	slog.Warn("discarding inherited front listeners that do not match configured address", "address", address)
	listener, err = opener(address)
	return listener, false, err
}

func selectFrontPublicListener(address string, listeners []net.Listener) (net.Listener, error) {
	var selected net.Listener
	var discardErrs []error
	for _, listener := range listeners {
		if listenerAddressMatches(listener.Addr(), address) && selected == nil {
			selected = listener
			continue
		}
		if err := removeStoredFrontListener(listener.Addr()); err != nil {
			discardErrs = append(discardErrs, fmt.Errorf("discard inherited listener %s: %w", listener.Addr(), err))
		}
		_ = listener.Close()
	}
	if len(discardErrs) > 0 {
		if selected != nil {
			_ = selected.Close()
		}
		return nil, errors.Join(discardErrs...)
	}
	if selected == nil {
		return nil, fmt.Errorf("%w for %q", errNoMatchingInheritedFrontListener, address)
	}
	return selected, nil
}

func frontListenerDescriptorStoreSlot(address net.Addr) (string, error) {
	return numericTCPAddressKey(address.String())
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
