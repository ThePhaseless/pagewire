package services

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"sync"
	"time"
)

// Lookups Advertise uses; tests replace them.
var (
	// routeIP returns the source address of the default route. Dialing UDP
	// sends no packet; it only picks the route.
	routeIP = func(ctx context.Context) (string, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, "udp", "192.0.2.1:9")
		if err != nil {
			return "", err
		}
		defer func() { _ = c.Close() }()
		a, ok := c.LocalAddr().(*net.UDPAddr)
		if !ok {
			return "", fmt.Errorf("default route: unexpected local address %v", c.LocalAddr())
		}
		return a.IP.String(), nil
	}
	interfaceAddrs = func(name string) ([]net.Addr, error) {
		ifc, err := net.InterfaceByName(name)
		if err != nil {
			return nil, err
		}
		return ifc.Addrs()
	}
)

var (
	addrMu      sync.Mutex
	lastAddr    string
	addrFailing bool
)

// Advertise is the address LAN clients reach the device on (A6):
// PAGEWIRE_ADVERTISE_ADDRESS, else the first IPv4 of PAGEWIRE_INTERFACE, else
// the default route's source address, else the last good value, else "". It
// is re-evaluated each time the agent builds a report; no timer re-reads it.
func Advertise(s Settings) string {
	if s.AdvertiseAddress != "" {
		return s.AdvertiseAddress
	}
	ip, err := autoAddr(s.Interface)
	addrMu.Lock()
	defer addrMu.Unlock()
	if err == nil && ip != "" {
		lastAddr, addrFailing = ip, false
		return ip
	}
	if !addrFailing {
		addrFailing = true
		slog.Warn("find the advertise address; set PAGEWIRE_ADVERTISE_ADDRESS", "err", err)
	}
	return lastAddr
}

func autoAddr(iface string) (string, error) {
	if iface != "" {
		addrs, err := interfaceAddrs(iface)
		if err == nil {
			for _, a := range addrs {
				if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil {
					return n.IP.String(), nil
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	return routeIP(ctx)
}
