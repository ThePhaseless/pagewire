package services

import (
	"context"
	"errors"
	"net"
	"testing"
)

func TestAdvertise(t *testing.T) {
	oldRoute, oldAddrs := routeIP, interfaceAddrs
	t.Cleanup(func() {
		routeIP, interfaceAddrs = oldRoute, oldAddrs
		addrMu.Lock()
		lastAddr, addrFailing = "", false
		addrMu.Unlock()
	})
	route, routeErr := "192.0.2.10", error(nil)
	routeIP = func(context.Context) (string, error) { return route, routeErr }
	interfaceAddrs = func(name string) ([]net.Addr, error) {
		if name != "eth1" {
			return nil, errors.New("no such interface")
		}
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("2001:db8::5"), Mask: net.CIDRMask(64, 128)},
			&net.IPNet{IP: net.ParseIP("198.51.100.7").To4(), Mask: net.CIDRMask(24, 32)},
		}, nil
	}

	if got := Advertise(Settings{AdvertiseAddress: "203.0.113.1"}); got != "203.0.113.1" {
		t.Errorf("explicit: %q", got)
	}
	if got := Advertise(Settings{Interface: "eth1"}); got != "198.51.100.7" {
		t.Errorf("interface: %q", got)
	}
	if got := Advertise(Settings{Interface: "eth9"}); got != "192.0.2.10" {
		t.Errorf("missing interface falls back to the route: %q", got)
	}
	route = "192.0.2.11"
	if got := Advertise(Settings{}); got != "192.0.2.11" {
		t.Errorf("route re-read: %q", got)
	}
	routeErr = errors.New("network is unreachable")
	if got := Advertise(Settings{}); got != "192.0.2.11" {
		t.Errorf("failure keeps the last good value: %q", got)
	}
}
