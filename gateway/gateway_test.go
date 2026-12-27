package gateway

import (
	"bufio"
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

const (
	secret   = "0123456789abcdef0123456789abcdef" // gitleaks:allow, a made-up secret for the tests
	user     = "proxy-user"
	password = "proxy-secret"
)

// lines is a log that can be read while it is written.
type lines struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}
func (l *lines) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.text.String() }

var logged lines

func TestMain(m *testing.M) {
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	m.Run()
}

func join(a, b net.Conn) {
	go func() { _, _ = io.Copy(a, b); _ = a.Close() }()
	_, _ = io.Copy(b, a)
	_ = b.Close()
}

// httpProxy sends every CONNECT to target.
func httpProxy(t *testing.T, target string, tls bool) *httptest.Server {
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != want {
			w.WriteHeader(http.StatusProxyAuthRequired)
			return
		}
		to, err := net.Dial("tcp", target)
		if err != nil || r.Method != http.MethodConnect {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
		conn, first, _ := w.(http.Hijacker).Hijack()
		go func() { _, _ = io.Copy(to, first); _ = to.Close() }() // The server may have read the start of what follows.
		_, _ = io.Copy(conn, to)
		_ = conn.Close()
	}))
	if tls {
		server.StartTLS()
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)
	return server
}

func tcpService(t *testing.T, serve func(net.Conn)) string {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return listener.Addr().String()
}

// socksProxy only accepts names, because the browser's machine cannot look them up.
func socksProxy(t *testing.T, target string) string {
	return tcpService(t, func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		in := bufio.NewReader(conn)
		read := func(n int) string { b := make([]byte, n); _, _ = io.ReadFull(in, b); return string(b) }
		field := func() string { return read(int(read(1)[0])) }
		read(1)
		field()
		_, _ = conn.Write([]byte{5, 2})
		read(1)
		if field() != user || field() != password {
			_, _ = conn.Write([]byte{1, 1})
			return
		}
		_, _ = conn.Write([]byte{1, 0})
		if read(4) != "\x05\x01\x00\x03" || field() != "example.com" || binary.BigEndian.Uint16([]byte(read(2))) != 443 {
			_, _ = conn.Write([]byte{5, 2, 0, 1, 0, 0, 0, 0, 0, 0})
			return
		}
		to, err := net.Dial("tcp", target)
		if err != nil {
			return
		}
		_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
		join(conn, to)
	})
}

// host is a gateway with a working proxy, a stub of the TabKoala server, and a fake browser that repeats every message.
type host struct {
	t     *testing.T
	g     *Gateway
	url   string
	check *httptest.Server
	proxy string

	mu     sync.Mutex
	starts int
	open   int // Browsers that are running.
	out    func(net.Conn)
	exit   func()
	syncs  int
	ended  []report
	stop   map[string]string
	broken bool
	dialed []string
}

func (h *host) locked(do func()) { h.mu.Lock(); defer h.mu.Unlock(); do() }

func (h *host) start(_ context.Context, _ string, _ *url.URL, out func(net.Conn)) (*VM, error) {
	fromGateway, toBrowser := io.Pipe()
	fromBrowser, toGateway := io.Pipe()
	go func() { _, _ = io.Copy(toGateway, fromGateway) }()
	done := make(chan struct{})
	exit := sync.OnceFunc(func() { close(done) })
	h.locked(func() { h.starts++; h.open++; h.out = out; h.exit = exit })
	return &VM{CDP: struct {
		io.Reader
		io.WriteCloser
	}{fromBrowser, toBrowser}, Done: done, Close: func() {
		_ = toBrowser.Close()
		_ = fromBrowser.Close()
		_ = toGateway.Close()
		exit()
		h.locked(func() { h.open-- })
	}}, nil
}

func newHost(t *testing.T, change func(*Config), start Start) *host {
	h := &host{t: t, stop: map[string]string{}}
	h.check = httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(h.check.Close)
	h.proxy = "http://" + user + ":" + password + "@" + httpProxy(t, h.check.Listener.Addr().String(), false).Listener.Addr().String()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Running []string
			Ended   []report
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		h.mu.Lock()
		defer h.mu.Unlock()
		h.syncs++
		if r.Header.Get("Authorization") != "Bearer "+secret || h.broken {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		h.ended = append(h.ended, body.Ended...)
		_ = json.NewEncoder(w).Encode(map[string]any{"stop": h.stop})
	}))
	t.Cleanup(server.Close)

	cas := x509.NewCertPool()
	cas.AddCert(h.check.Certificate())
	config := Config{
		Secret: secret, SyncURL: server.URL, CheckURL: "https://example.com/", CheckCAs: cas,
		SyncEvery: 20 * time.Millisecond, CheckWithin: time.Second,
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			h.locked(func() { h.dialed = append(h.dialed, address) })
			return new(net.Dialer).DialContext(ctx, network, address)
		},
	}
	if change != nil {
		change(&config)
	}
	if start == nil {
		start = h.start
	}
	var err error
	if h.g, err = New(config, start); err != nil {
		t.Fatal(err)
	}
	web := httptest.NewServer(h.g)
	h.url = web.URL
	t.Cleanup(func() {
		h.g.Close()
		web.Close()
		h.locked(func() {
			if h.open != 0 {
				t.Errorf("%d browsers left", h.open)
			}
		})
	})
	return h
}

func (h *host) call(method, path, key string, body any) (int, map[string]string) {
	data, _ := json.Marshal(body)
	request, _ := http.NewRequest(method, h.url+path, bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer "+key)
	reply, err := http.DefaultClient.Do(request)
	if err != nil {
		h.t.Fatal(err)
	}
	defer func() { _ = reply.Body.Close() }()
	var answer map[string]string
	_ = json.NewDecoder(reply.Body).Decode(&answer)
	return reply.StatusCode, answer
}

func id(n int) string { return fmt.Sprintf("%032x", n) }

func (h *host) open1(n, seconds int) string {
	h.t.Helper()
	status, answer := h.call("POST", "/sessions", secret, map[string]any{"id": id(n), "seconds": seconds, "proxy": h.proxy})
	if status != http.StatusCreated {
		h.t.Fatal(status, answer)
	}
	return answer["token"]
}

func (h *host) connect(token string) (*websocket.Conn, int) {
	client, reply, err := websocket.Dial(context.Background(), h.url+"/connect?token="+token, nil)
	if err != nil {
		return nil, reply.StatusCode
	}
	client.SetReadLimit(-1)
	h.t.Cleanup(func() { _ = client.CloseNow() })
	return client, 0
}

func (h *host) wait(what string, done func() bool) {
	h.t.Helper()
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if done() {
			return
		}
	}
	h.t.Fatal("did not happen: " + what)
}

func (h *host) waitEnded(n int, reason string) report {
	h.t.Helper()
	var found report
	h.wait(reason, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		at := slices.IndexFunc(h.ended, func(r report) bool { return r.ID == id(n) })
		if at >= 0 {
			found = h.ended[at]
		}
		return at >= 0
	})
	if found.Reason != reason {
		h.t.Fatalf("ended with %s, want %s", found.Reason, reason)
	}
	return found
}

// useProxy replaces the proxy of a running session with a server that would not pass the check.
func (h *host) useProxy(n int, address string) {
	h.g.mu.Lock()
	defer h.g.mu.Unlock()
	h.g.sessions[id(n)].address = address
}

// browse opens a connection the way the browser does.
func (h *host) browse() net.Conn {
	ours, theirs := net.Pipe()
	go h.out(theirs)
	h.t.Cleanup(func() { _ = ours.Close() })
	return ours
}

func TestParseProxy(t *testing.T) {
	for _, good := range []string{
		"http://proxy.example.com:8080", "https://u:p@proxy.example.com:443/", "socks5://u,type_mobile:p%40@1.2.3.4:1080", "socks5h://[2606:4700::1111]:1080", "HTTP://p:80",
	} {
		if _, err := ParseProxy(good); err != nil {
			t.Error("refused", good)
		}
	}
	for _, bad := range []string{
		"", "proxy.example.com:8080", "http://proxy.example.com", "http://:8080", "ftp://p:8080", "quic://p:8080", "direct://", "file:///etc/passwd",
		"http://p:22", "http://p:25", "http://p:0", "http://p:70000", "http://p:8080/path", "http://p:8080?q", "http://p:8080#f",
		"http://a,direct:8080", "http://p*:8080", "http://a b:8080", "http://p%20q:8080", "http://[fe80::1%25en0]:8080", "http://-p:8080",
	} {
		if _, err := ParseProxy(bad); err == nil {
			t.Error("accepted", bad)
		}
	}
	if _, err := ParseProxy("http://u:hunter2@p:80 80"); err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Error("the error must not repeat the password:", err)
	}
}

func TestBrowserArgs(t *testing.T) {
	proxy, _ := ParseProxy("http://u:p@proxy.example.com:8080/")
	want := []string{"--proxy-server=http://u:p@proxy.example.com:8080", "--host-resolver-rules=MAP proxy.example.com:8080 127.0.0.1:5"}
	if got := BrowserArgs(proxy, "127.0.0.1:5"); !slices.Equal(got, want) {
		t.Error(got)
	}
}

func TestOnlyPublicAddresses(t *testing.T) {
	for _, public := range []string{"1.1.1.1", "8.8.8.8", "172.15.0.1", "100.63.0.1", "2606:4700::1111", "2001:4860:4860::8888"} {
		if !isPublic(netip.MustParseAddr(public)) {
			t.Error("refused", public)
		}
	}
	for _, private := range []string{
		"127.0.0.1", "0.0.0.0", "10.1.2.3", "172.16.0.1", "192.168.1.1", "169.254.169.254", "100.64.0.1", "100.100.100.200", "192.0.0.1", "198.18.0.1", "224.0.0.1", "240.0.0.1", "255.255.255.255",
		"::", "::1", "fe80::1", "fc00::1", "fd00:ec2::254", "ff02::1", "::ffff:127.0.0.1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "2002:a00:1::", "2001::1", "2001:db8::1",
	} {
		if isPublic(netip.MustParseAddr(private)) {
			t.Error("accepted", private)
		}
	}
	_, port, _ := net.SplitHostPort(tcpService(t, func(conn net.Conn) { t.Error("connected"); _ = conn.Close() }))
	for _, host := range []string{"127.0.0.1", "localhost", "::1", "::ffff:127.0.0.1", "169.254.169.254"} {
		if conn, err := (&Gateway{}).dialPublic(context.Background(), "tcp", net.JoinHostPort(host, port)); !errors.Is(err, errNotPublic) {
			t.Error(host, conn, err)
		}
	}
}

func TestProxyCheck(t *testing.T) {
	h := newHost(t, nil, nil)
	page := h.check.Listener.Addr().String()
	socks := socksProxy(t, page)
	secure := httpProxy(t, page, true).Listener.Addr().String()
	login := user + ":" + password + "@"
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer web.Close()
	hello := tcpService(t, func(conn net.Conn) {
		_, _ = conn.Write([]byte("220 mail.example.com ESMTP\r\n"))
		_, _ = io.Copy(io.Discard, conn)
	})
	silent := tcpService(t, func(conn net.Conn) { _, _ = io.Copy(io.Discard, conn) })
	echo := tcpService(t, func(conn net.Conn) { _, _ = io.Copy(conn, conn) })
	// Agrees to everything, but is the end of the connection itself.
	liar := tcpService(t, func(conn net.Conn) {
		_, _ = conn.Read(make([]byte, 4096))
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\n\r\n"))
		_, _ = io.Copy(io.Discard, conn)
	})
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	_ = closed.Close()

	for _, c := range []struct {
		name, proxy string
		works       bool
	}{
		{"http with password", h.proxy, true},
		{"https with password", "https://" + login + secure, true},
		{"socks5 with password", "socks5://" + login + socks, true},
		{"socks5h with password", "socks5h://" + login + socks, true},
		{"http without password", "http://" + strings.Split(h.proxy, "@")[1], false},
		{"http with wrong password", strings.Replace(h.proxy, password, "wrong", 1), false},
		{"socks5 with wrong password", "socks5://" + user + ":wrong@" + socks, false},
		{"web server", "http://" + web.Listener.Addr().String(), false},
		{"mail server", "http://" + hello, false},
		{"mail server as socks5", "socks5://" + hello, false},
		{"echo server", "http://" + echo, false},
		{"echo server as socks5", "socks5://" + echo, false},
		{"silent server", "http://" + silent, false},
		{"server that claims to be a proxy", "http://" + liar, false},
		{"closed port", "http://" + closed.Addr().String(), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			proxy, err := ParseProxy(c.proxy)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.g.checkProxy(context.Background(), proxy); (err == nil) != c.works {
				t.Error(err)
			}
		})
	}
}

func TestRefusedStarts(t *testing.T) {
	h := newHost(t, func(c *Config) { c.Dial = nil }, nil) // The real check for public addresses.
	for _, c := range []struct {
		name, key, id, proxy string
		status               int
		code                 string
	}{
		{"wrong key", "wrong", id(1), h.proxy, 401, "invalid_key"},
		{"no proxy", secret, id(2), "", 400, "invalid_proxy"},
		{"not a proxy address", secret, id(1), "direct://", 400, "invalid_proxy"},
		{"a proxy on this machine", secret, id(3), h.proxy, 422, "proxy_failed"},
		{"cloud metadata", secret, id(4), "http://169.254.169.254:80", 422, "proxy_failed"},
		{"bad id", secret, "../x", h.proxy, 400, "invalid_request"},
		{"full", secret, id(5), h.proxy, 503, "cloud_busy"},
	} {
		h.g.mu.Lock()
		h.g.MaxSessions = 20
		if c.name == "full" {
			h.g.MaxSessions = 0
		}
		h.g.mu.Unlock()
		status, answer := h.call("POST", "/sessions", c.key, map[string]any{"id": c.id, "seconds": 60, "proxy": c.proxy})
		if status != c.status || answer["error"] != c.code || len(answer) != 1 {
			t.Error(c.name, status, answer)
		}
	}
	if status, _ := h.call("DELETE", "/sessions/"+id(1), "wrong", nil); status != 401 {
		t.Error("stopping needs the key", status)
	}
	// The server's request may have been cut off, so it must also learn about failed starts this way.
	for n, reason := range map[int]string{1: "invalid_proxy", 2: "invalid_proxy", 3: "proxy_failed", 4: "proxy_failed", 5: "cloud_busy"} {
		if r := h.waitEnded(n, reason); r.Used != 0 {
			t.Error(reason, "counted", r.Used, "seconds")
		}
	}
	h.locked(func() {
		if h.starts != 0 || len(h.ended) != 5 {
			t.Error("a browser was started, or something else was reported", h.starts, h.ended)
		}
	})
}

func TestCutOffStart(t *testing.T) {
	starting := make(chan struct{})
	h := newHost(t, func(c *Config) { c.StartWithin = 100 * time.Millisecond }, func(ctx context.Context, _ string, _ *url.URL, _ func(net.Conn)) (*VM, error) {
		close(starting)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-starting
		cancel()
	}()
	body, _ := json.Marshal(map[string]any{"id": id(1), "seconds": 60, "proxy": h.proxy})
	request, _ := http.NewRequestWithContext(ctx, "POST", h.url+"/sessions", bytes.NewReader(body))
	request.Header.Set("Authorization", "Bearer "+secret)
	if _, err := http.DefaultClient.Do(request); !errors.Is(err, context.Canceled) {
		t.Fatal("the request was not cut off", err)
	}
	if r := h.waitEnded(1, "cloud_busy"); r.Used != 0 {
		t.Error("counted", r.Used, "seconds")
	}
}

func TestSameIDTwice(t *testing.T) {
	h := newHost(t, nil, nil)
	h.open1(1, 60)
	if status, _ := h.call("POST", "/sessions", secret, map[string]any{"id": id(1), "seconds": 60, "proxy": h.proxy}); status != 400 {
		t.Error(status)
	}
	h.call("DELETE", "/sessions/"+id(1), secret, nil)
	h.waitEnded(1, "stopped") // Not a report about the second request.
}

func TestConnect(t *testing.T) {
	h := newHost(t, nil, nil)
	begin := time.Now()
	token := h.open1(1, 60)
	if status, _ := h.call("GET", "/connect?token="+token, "", nil); status != http.StatusUpgradeRequired {
		t.Error("a plain request must not use the token", status)
	}
	client, _ := h.connect(token)
	if client == nil {
		t.Fatal("not connected")
	}
	ctx := context.Background()
	for _, message := range []string{"{}", strings.Repeat("ä", 2<<20), `{"id":2}`} {
		go func() { _ = client.Write(ctx, websocket.MessageText, []byte(message)) }() // The answer starts before all of it is sent.
		if _, got, err := client.Read(ctx); err != nil || string(got) != message {
			t.Fatal("message changed", len(got), err)
		}
	}
	for name, used := range map[string]string{"used": token, "wrong": "x", "empty": ""} {
		if _, status := h.connect(used); status != http.StatusForbidden {
			t.Error(name, "token gave", status)
		}
	}
	_ = client.CloseNow()
	if r := h.waitEnded(1, "disconnected"); r.Used < 1 || r.Used > int(time.Since(begin).Seconds())+1 {
		t.Error("used", r.Used)
	}
}

func TestEndings(t *testing.T) {
	for reason, c := range map[string]struct {
		seconds int
		change  func(*Config)
		act     func(*host)
	}{
		"timeout":         {seconds: 1},
		"stopped":         {act: func(h *host) { h.call("DELETE", "/sessions/"+id(1), secret, nil) }},
		"browser_exited":  {act: func(h *host) { h.exit() }},
		"account_blocked": {act: func(h *host) { h.locked(func() { h.stop[id(1)] = "account_blocked" }) }},
		"host_stopped":    {act: func(h *host) { h.g.Close() }},
	} {
		t.Run(reason, func(t *testing.T) {
			t.Parallel()
			h := newHost(t, c.change, nil)
			client, _ := h.connect(h.open1(1, max(c.seconds, 60*(1-c.seconds))))
			if c.act != nil {
				c.act(h)
			}
			_, _, err := client.Read(context.Background())
			var closed websocket.CloseError
			if !errors.As(err, &closed) || closed.Reason != reason {
				t.Error("the user was told", err)
			}
			h.waitEnded(1, reason)
		})
	}
	t.Run("not_connected", func(t *testing.T) {
		t.Parallel()
		h := newHost(t, func(c *Config) { c.ConnectWithin = 50 * time.Millisecond }, nil)
		token := h.open1(1, 60)
		h.waitEnded(1, "not_connected")
		if _, status := h.connect(token); status != http.StatusForbidden {
			t.Error("late connection gave", status)
		}
	})
	t.Run("unresponsive client", func(t *testing.T) {
		t.Parallel()
		h := newHost(t, func(c *Config) { c.PingEvery = 50 * time.Millisecond }, nil)
		h.connect(h.open1(1, 60)) // Never reads, so it never answers a ping.
		h.waitEnded(1, "disconnected")
	})
}

func TestCapacity(t *testing.T) {
	h := newHost(t, func(c *Config) { c.MaxSessions = 1 }, nil)
	h.open1(1, 60)
	second := map[string]any{"id": id(2), "seconds": 60, "proxy": h.proxy}
	if status, answer := h.call("POST", "/sessions", secret, second); status != 503 || answer["error"] != "cloud_busy" {
		t.Error(status, answer)
	}
	h.call("DELETE", "/sessions/"+id(1), secret, nil)
	h.open1(2, 60)
}

func TestStopWhileStarting(t *testing.T) {
	starting := make(chan struct{})
	h := newHost(t, nil, func(ctx context.Context, _ string, _ *url.URL, _ func(net.Conn)) (*VM, error) {
		close(starting)
		<-ctx.Done()
		return nil, ctx.Err()
	})
	go func() {
		<-starting
		h.call("DELETE", "/sessions/"+id(1), secret, nil)
	}()
	if status, _ := h.call("POST", "/sessions", secret, map[string]any{"id": id(1), "seconds": 60, "proxy": h.proxy}); status != 503 {
		t.Error(status)
	}
	if r := h.waitEnded(1, "stopped"); r.Used != 0 {
		t.Error("counted", r.Used, "seconds")
	}
}

func TestConnectionLimit(t *testing.T) {
	h := newHost(t, func(c *Config) { c.MaxConns = 3 }, nil)
	h.open1(1, 60)
	h.useProxy(1, tcpService(t, func(conn net.Conn) { _, _ = io.Copy(conn, conn) }))
	answers := func(conn net.Conn) bool {
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = fmt.Fprint(conn, "x")
		_, err := conn.Read(make([]byte, 1))
		return err == nil
	}
	var conns []net.Conn
	for range 3 {
		conns = append(conns, h.browse())
	}
	for _, conn := range conns {
		if !answers(conn) {
			t.Error("a connection within the limit does not work")
		}
	}
	if answers(h.browse()) {
		t.Error("a connection over the limit works")
	}
	_ = conns[0].Close()
	h.wait("a free place", func() bool { return answers(h.browse()) })
}

func TestSpeedLimit(t *testing.T) {
	h := newHost(t, func(c *Config) { c.BytesPerSecond = 1 << 20 }, nil)
	h.open1(1, 60)
	h.useProxy(1, tcpService(t, func(conn net.Conn) { _, _ = io.Copy(io.Discard, conn) }))
	const size = 1<<20 + copyBurst // The burst passes at once, so this takes a second.
	begin := time.Now()
	var both sync.WaitGroup
	for range 2 { // The limit is for the session, not for each connection.
		conn := h.browse()
		both.Go(func() { _, _ = conn.Write(make([]byte, size/2)) })
	}
	both.Wait()
	if took := time.Since(begin); took < 800*time.Millisecond || took > 3*time.Second {
		t.Error("took", took)
	}
	h.call("DELETE", "/sessions/"+id(1), secret, nil)
	if r := h.waitEnded(1, "stopped"); r.Bytes != size {
		t.Error("counted", r.Bytes, "of", size)
	}
}

func TestProxyNameIsLookedUpOnce(t *testing.T) {
	var lookups atomic.Int32
	h := newHost(t, func(c *Config) {
		dial := c.Dial
		c.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
			if name, port, _ := net.SplitHostPort(address); name == "proxy.test" {
				lookups.Add(1)
				address = "127.0.0.1:" + port
			}
			return dial(ctx, network, address)
		}
	}, nil)
	h.proxy = strings.Replace(h.proxy, "127.0.0.1", "proxy.test", 1)
	h.open1(1, 60)
	conn := h.browse()
	_, _ = fmt.Fprint(conn, "CONNECT example.com:443 HTTP/1.1\r\nHost: example.com\r\n\r\n")
	if line, _ := bufio.NewReader(conn).ReadString('\n'); !strings.Contains(line, "407") {
		t.Error("the proxy did not answer:", line)
	}
	if n := lookups.Load(); n != 1 {
		t.Error("looked up", n, "times")
	}
}

func TestProxyLost(t *testing.T) {
	h := newHost(t, func(c *Config) { c.ProxyGrace = 100 * time.Millisecond }, nil)
	proxy := httpProxy(t, h.check.Listener.Addr().String(), false)
	h.proxy = "http://" + user + ":" + password + "@" + proxy.Listener.Addr().String()
	h.open1(1, 60)
	open := h.browse()
	_, _ = fmt.Fprint(open, "CONNECT ")
	proxy.CloseClientConnections()
	proxy.Close()
	_ = open.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := open.Read(make([]byte, 1)); err != io.EOF {
		t.Error("an open connection must end with the proxy:", err)
	}
	h.wait("proxy_lost", func() bool {
		if _, err := h.browse().Read(make([]byte, 1)); err != io.EOF {
			t.Error("a new connection must fail:", err)
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		return len(h.ended) > 0
	})
	h.waitEnded(1, "proxy_lost")
	h.locked(func() {
		for _, address := range h.dialed {
			if address != proxy.Listener.Addr().String() {
				t.Error("connected to something else than the proxy:", address)
			}
		}
	})
}

func TestSync(t *testing.T) {
	h := newHost(t, nil, nil)
	time.Sleep(200 * time.Millisecond)
	h.locked(func() {
		if h.syncs != 0 {
			t.Error("called the server without any session")
		}
		h.broken = true
	})
	h.open1(1, 60)
	h.call("DELETE", "/sessions/"+id(1), secret, nil)
	h.wait("a second try", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.syncs >= 3 })
	h.locked(func() { h.broken = false })
	h.waitEnded(1, "stopped")
	var before int
	h.locked(func() { before = h.syncs })
	time.Sleep(200 * time.Millisecond)
	h.locked(func() {
		if len(h.ended) != 1 || h.syncs > before+1 {
			t.Error("reported again", len(h.ended), h.syncs-before)
		}
	})
}

func TestLogHasNoSecrets(t *testing.T) {
	h := newHost(t, nil, nil)
	token := h.open1(7, 60)
	h.call("POST", "/sessions", secret, map[string]any{"id": id(8), "seconds": 60, "proxy": "http://" + user + ":" + password + "@127.0.0.1:1024"})
	h.call("DELETE", "/sessions/"+id(7), secret, nil)
	h.waitEnded(7, "stopped")
	text := logged.String()
	if !strings.Contains(text, id(7)) {
		t.Error("nothing was logged")
	}
	for _, private := range []string{user, password, token, secret, strings.Split(h.proxy, "@")[1], "example.com"} {
		if strings.Contains(text, private) {
			t.Error("the log contains", private)
		}
	}
}

func TestTooLong(t *testing.T) {
	h := newHost(t, nil, nil)
	if status, _ := h.call("POST", "/sessions", secret, map[string]any{"id": id(1), "seconds": MaxSeconds + 1, "proxy": h.proxy}); status != 400 {
		t.Error(status)
	}
}

func TestCloseWaitsForEndingSessions(t *testing.T) {
	ending, release := make(chan struct{}), make(chan struct{})
	h := newHost(t, nil, func(context.Context, string, *url.URL, func(net.Conn)) (*VM, error) {
		_, browser := io.Pipe()
		silent, _ := io.Pipe()
		return &VM{CDP: struct {
			io.Reader
			io.WriteCloser
		}{silent, browser}, Done: make(chan struct{}), Close: func() {
			close(ending)
			<-release
		}}, nil
	})
	h.open1(1, 60)
	go h.g.end(h.g.running()[0], "stopped")
	<-ending
	time.AfterFunc(100*time.Millisecond, func() { close(release) })
	h.g.Close()
	h.locked(func() {
		if len(h.ended) != 1 {
			t.Error("reports after Close:", h.ended)
		}
	})
}
