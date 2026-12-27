package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"syscall"
	"time"
)

const (
	dialTimeout = 10 * time.Second
	copyBuffer  = 32 << 10
	copyBurst   = 256 << 10
)

var (
	errInvalidProxy = errors.New("invalid proxy")
	errNotPublic    = errors.New("not a public address")
	hostname        = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)
)

// ParseProxy accepts http, https, socks5 and socks5h proxies with an explicit port.
// The host ends up in a browser argument, so nothing but a plain name or IP address may pass.
func ParseProxy(text string) (*url.URL, error) {
	proxy, err := url.Parse(text)
	if err != nil {
		return nil, errInvalidProxy // The original error would repeat the password.
	}
	switch proxy.Scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, errInvalidProxy
	}
	ip, err := netip.ParseAddr(proxy.Hostname())
	if (err != nil && !hostname.MatchString(proxy.Hostname())) || ip.Zone() != "" {
		return nil, errInvalidProxy
	}
	// Mail, SSH and other services below 1024 are never proxies.
	port, err := strconv.ParseUint(proxy.Port(), 10, 16)
	if err != nil || (port < 1024 && port != 80 && port != 443) {
		return nil, errInvalidProxy
	}
	if (proxy.Path != "" && proxy.Path != "/") || proxy.RawQuery != "" || proxy.Fragment != "" {
		return nil, errInvalidProxy
	}
	proxy.Path = ""
	return proxy, nil
}

// BrowserArgs lets a browser without DNS reach the proxy. It still knows the proxy by its real name,
// so the certificate of an https proxy is checked as usual. local is where the browser's machine listens
// for connections to the proxy.
func BrowserArgs(proxy *url.URL, local string) []string {
	return []string{
		"--proxy-server=" + proxy.String(),
		"--host-resolver-rules=MAP " + proxy.Host + " " + local,
	}
}

// Ranges that Go counts as global unicast although they are reserved, or lead to other networks.
var reserved = func() (list []netip.Prefix) {
	for _, text := range []string{
		"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4",
		"2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20",
	} {
		list = append(list, netip.MustParsePrefix(text))
	}
	return list
}()

var globalIPv6 = netip.MustParsePrefix("2000::/3")

func isPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !globalIPv6.Contains(ip)) {
		return false
	}
	for _, prefix := range reserved {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

// isOwn reports whether ip is one of this machine's addresses, or one that others reach it by. They lead to
// services that are not meant for the outside.
func isOwn(ip netip.Addr, others []netip.Addr) bool {
	addresses, err := net.InterfaceAddrs() // Needs a netlink socket.
	if err != nil {
		return true // Without the list, no address is known to be safe.
	}
	for _, address := range addresses {
		if prefix, err := netip.ParsePrefix(address.String()); err == nil {
			others = append(others, prefix.Addr())
		}
	}
	return slices.ContainsFunc(others, func(own netip.Addr) bool { return own.Unmap() == ip.Unmap() })
}

// dialPublic checks the address at the moment of connecting, so a name cannot resolve to something else after the check.
func (g *Gateway) dialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := net.Dialer{
		Timeout: dialTimeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			if to, err := netip.ParseAddrPort(address); err != nil || !isPublic(to.Addr()) || isOwn(to.Addr(), g.PublicIPs) {
				return errNotPublic
			}
			return nil
		},
	}
	return dialer.DialContext(ctx, network, address)
}

// checkProxy loads the page at CheckURL through the proxy. Its certificate proves that the connection really went
// to that page, so a server that is not a proxy fails whatever it answers. It returns the IP address and port that
// passed. The session keeps using these, because the user could point the name at someone else's server afterwards.
func (g *Gateway) checkProxy(ctx context.Context, proxy *url.URL) (string, error) {
	reached := make(chan string, 1) // There is one connection, because there is one request.
	transport := &http.Transport{Proxy: http.ProxyURL(proxy), TLSClientConfig: &tls.Config{RootCAs: g.CheckCAs}, DisableKeepAlives: true}
	transport.DialContext = func(ctx context.Context, network, to string) (net.Conn, error) {
		conn, err := g.Dial(ctx, network, to)
		if err == nil {
			reached <- conn.RemoteAddr().String()
		}
		return conn, err
	}
	client := http.Client{
		Transport:     transport,
		Timeout:       g.CheckWithin,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodHead, g.CheckURL, nil)
	if err != nil {
		return "", err
	}
	reply, err := client.Do(request)
	if err != nil {
		return "", err
	}
	_ = reply.Body.Close()
	return <-reached, nil
}

// relay connects one browser connection to the proxy of its session. There is no other way out.
func (g *Gateway) relay(s *session, browser net.Conn) {
	defer func() { _ = browser.Close() }()
	select {
	case s.conns <- struct{}{}:
		defer func() { <-s.conns }()
	default:
		return
	}
	proxy, err := g.Dial(s.ctx, "tcp", s.address)
	g.proxyAnswered(s, err == nil)
	if err != nil {
		return
	}
	defer func() { _ = proxy.Close() }()
	stop := context.AfterFunc(s.ctx, func() {
		_ = browser.Close()
		_ = proxy.Close()
	})
	defer stop()

	go func() {
		s.copy(proxy, browser)
		_ = proxy.Close()
		_ = browser.Close()
	}()
	s.copy(browser, proxy)
}

func (s *session) copy(to io.Writer, from io.Reader) {
	buffer := make([]byte, copyBuffer)
	for {
		n, err := from.Read(buffer)
		if n > 0 {
			s.bytes.Add(int64(n))
			if s.speed.WaitN(s.ctx, n) != nil {
				return
			}
			if _, err := to.Write(buffer[:n]); err != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// proxyAnswered ends the session when the proxy has refused every connection for ProxyGrace.
func (g *Gateway) proxyAnswered(s *session, ok bool) {
	g.mu.Lock()
	if ok {
		s.failing = time.Time{}
	} else if s.failing.IsZero() {
		s.failing = time.Now()
	}
	lost := !ok && time.Since(s.failing) >= g.ProxyGrace
	g.mu.Unlock()
	if lost {
		g.end(s, "proxy_lost")
	}
}
