package controller

import (
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"
)

var tailnetIPv4 = netip.MustParsePrefix("100.64.0.0/10")

func privateOTLPIP(ip netip.Addr) bool {
	return ip.Is4() && (ip.IsPrivate() || tailnetIPv4.Contains(ip))
}

// privateOTLPAddress deliberately resolves only a numeric private IPv4 address
// or an operating-system interface name, never DNS or a wildcard. The container
// operator must connect that interface exclusively to its protected network.
func privateOTLPAddress(address string) (string, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return "", errors.New("OTLP private_http_listen_addr requires a private IPv4 address or interface and port")
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return "", errors.New("invalid OTLP private HTTP port")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !privateOTLPIP(ip) {
			return "", errors.New("OTLP private HTTP address must be RFC1918 or Tailnet IPv4")
		}
		return net.JoinHostPort(ip.String(), strconv.Itoa(n)), nil
	}
	device, err := net.InterfaceByName(host)
	if err != nil || device.Flags&net.FlagUp == 0 {
		return "", errors.New("OTLP private HTTP interface must exist and be up")
	}
	addrs, err := device.Addrs()
	if err != nil {
		return "", errors.New("read OTLP private HTTP interface addresses")
	}
	var chosen netip.Addr
	for _, a := range addrs {
		p, err := netip.ParsePrefix(a.String())
		if err != nil || !privateOTLPIP(p.Addr()) {
			continue
		}
		if chosen.IsValid() && chosen != p.Addr() {
			return "", errors.New("OTLP private HTTP interface has multiple private IPv4 addresses")
		}
		chosen = p.Addr()
	}
	if !chosen.IsValid() {
		return "", errors.New("OTLP private HTTP interface lacks a private IPv4 address")
	}
	return net.JoinHostPort(chosen.String(), strconv.Itoa(n)), nil
}

// otlpConnectionListener shares the same connection budget over two listeners.
// Acquire after accept, so an idle listener never reserves the last slot and
// prevents the other from accepting. At most one socket per listener waits for
// a slot (in addition to the kernel backlog), and closing wakes those waiters.
// Only connections with a slot enter TLS or HTTP processing.
type otlpConnectionListener struct {
	net.Listener
	slots chan struct{}
	done  chan struct{}
	once  sync.Once
}

func newOTLPConnectionListener(ln net.Listener, slots chan struct{}) *otlpConnectionListener {
	return &otlpConnectionListener{Listener: ln, slots: slots, done: make(chan struct{})}
}

func (l *otlpConnectionListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	select {
	case l.slots <- struct{}{}:
		select {
		case <-l.done:
			<-l.slots
			_ = conn.Close()
			return nil, net.ErrClosed
		default:
		}
		return &otlpLimitedConnection{Conn: conn, slots: l.slots}, nil
	case <-l.done:
		_ = conn.Close()
		return nil, net.ErrClosed
	}
}

func (l *otlpConnectionListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type otlpLimitedConnection struct {
	net.Conn
	slots chan struct{}
	once  sync.Once
}

func (c *otlpLimitedConnection) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { <-c.slots })
	return err
}
