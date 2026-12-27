// Package gateway runs cloud browser sessions on one host. The TabKoala server starts and stops them, users connect
// to them over CDP, and each browser reaches the internet only through the proxy its user gave.
package gateway

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"golang.org/x/time/rate"
)

// Config is what a Gateway needs to know. Only Secret, SyncURL and CheckURL are required.
type Config struct {
	Secret   string // Shared with the TabKoala server, for both directions.
	SyncURL  string // The server's /v1/cloud/sync.
	CheckURL string // An https page that a proxy must be able to reach.

	// PublicIPs are addresses that lead to this machine although it does not have them, as behind the NAT of a cloud.
	PublicIPs []netip.Addr

	// Zero means the default in New.
	MaxSessions    int
	MaxConns       int           // Connections of one session to its proxy at the same time.
	BytesPerSecond int           // Both directions of one session together.
	CheckWithin    time.Duration // For proving that the proxy works.
	StartWithin    time.Duration // For opening the browser.
	ConnectWithin  time.Duration // A session nobody connects to ends after this.
	ProxyGrace     time.Duration // How long a proxy may refuse every connection.
	PingEvery      time.Duration
	SyncEvery      time.Duration

	// For tests. The default for Dial only connects to public addresses.
	Dial     func(ctx context.Context, network, address string) (net.Conn, error)
	CheckCAs *x509.CertPool
}

// VM is a running browser and the machine around it.
type VM struct {
	CDP   io.ReadWriteCloser // The browser's --remote-debugging-pipe: JSON messages that each end with a zero byte.
	Done  <-chan struct{}    // Closed when the browser is gone.
	Close func()             // Destroys the machine and returns when nothing of it is left.
}

// MaxSeconds is the longest a session may be asked for.
const MaxSeconds = 3600

// Start opens a browser that has no network. Each connection it makes to its proxy must be given to out,
// which closes it. The browser may outlive ctx, which only covers the start.
type Start func(ctx context.Context, id string, proxy *url.URL, out func(net.Conn)) (*VM, error)

// Gateway serves the sessions of one host. Its ServeHTTP has the endpoints for the server and for users.
type Gateway struct {
	Config
	start  Start
	mux    http.ServeMux
	wake   chan struct{}
	ctx    context.Context
	cancel context.CancelFunc
	synced chan struct{}
	ending sync.WaitGroup

	// One lock: it is never held while waiting, and a host has tens of sessions.
	mu       sync.Mutex
	sessions map[string]*session
	tokens   map[[32]byte]*session
	reports  map[string]report
}

type session struct {
	id      string
	address string // Of the proxy. Set before the browser starts.
	ctx     context.Context
	cancel  context.CancelFunc
	conns   chan struct{}
	speed   *rate.Limiter
	bytes   atomic.Int64

	// Guarded by Gateway.mu.
	reason   string // Set when the session ends.
	vm       *VM
	client   *websocket.Conn
	started  time.Time
	token    [32]byte
	deadline *time.Timer
	waiting  *time.Timer // Until the user connects.
	failing  time.Time   // Since when the proxy refuses every connection.
}

type report struct {
	ID     string `json:"id"`
	Used   int    `json:"used"`
	Bytes  int64  `json:"bytes"`
	Reason string `json:"reason"`
}

// New returns a running Gateway that opens browsers with start. Close it to end its sessions.
func New(config Config, start Start) (*Gateway, error) {
	if len(config.Secret) < 32 || config.SyncURL == "" || !strings.HasPrefix(config.CheckURL, "https://") {
		return nil, errors.New("a Secret of 32 characters or more, a SyncURL and an https CheckURL are required")
	}
	config.MaxSessions = cmp.Or(config.MaxSessions, 18)
	config.MaxConns = cmp.Or(config.MaxConns, 100)
	config.BytesPerSecond = cmp.Or(config.BytesPerSecond, 5<<20)
	config.CheckWithin = cmp.Or(config.CheckWithin, 20*time.Second)
	config.StartWithin = cmp.Or(config.StartWithin, 45*time.Second)
	config.ConnectWithin = cmp.Or(config.ConnectWithin, time.Minute)
	config.ProxyGrace = cmp.Or(config.ProxyGrace, 30*time.Second)
	config.PingEvery = cmp.Or(config.PingEvery, 30*time.Second)
	config.SyncEvery = cmp.Or(config.SyncEvery, 10*time.Second)
	g := &Gateway{
		Config: config, start: start, wake: make(chan struct{}, 1), synced: make(chan struct{}),
		sessions: map[string]*session{}, tokens: map[[32]byte]*session{}, reports: map[string]report{},
	}
	if g.Dial == nil {
		g.Dial = g.dialPublic
	}
	g.ctx, g.cancel = context.WithCancel(context.Background())
	g.mux.HandleFunc("POST /sessions", g.internal(g.handleStart))
	g.mux.HandleFunc("DELETE /sessions/{id}", g.internal(g.handleStop))
	g.mux.HandleFunc("GET /connect", g.handleConnect)
	go g.syncLoop()
	return g, nil
}

func (g *Gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) { g.mux.ServeHTTP(w, r) }

// Close ends every session and reports that to the server.
func (g *Gateway) Close() {
	g.cancel()
	<-g.synced
	var all sync.WaitGroup
	for _, s := range g.running() {
		all.Go(func() { g.end(s, "host_stopped") })
	}
	all.Wait()
	g.ending.Wait() // Also those that were ending already, or their last report would be missing.
	g.sync()
}

func answer(w http.ResponseWriter, status int, body map[string]string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func refuse(w http.ResponseWriter, status int, code string) {
	answer(w, status, map[string]string{"error": code})
}

// internal lets only the TabKoala server through.
func (g *Gateway) internal(next http.HandlerFunc) http.HandlerFunc {
	want := sha256.Sum256([]byte("Bearer " + g.Secret))
	return func(w http.ResponseWriter, r *http.Request) {
		given := sha256.Sum256([]byte(r.Header.Get("Authorization")))
		if subtle.ConstantTimeCompare(given[:], want[:]) != 1 {
			refuse(w, http.StatusUnauthorized, "invalid_key")
			return
		}
		next(w, r)
	}
}

var sessionID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (g *Gateway) handleStart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ID      string
		Seconds int
		Proxy   string
	}
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&body) != nil || !sessionID.MatchString(body.ID) || body.Seconds < 1 || body.Seconds > MaxSeconds {
		refuse(w, http.StatusBadRequest, "invalid_request")
		return
	}
	proxy, err := ParseProxy(body.Proxy)
	if err != nil {
		g.report(report{ID: body.ID, Reason: "invalid_proxy"})
		refuse(w, http.StatusBadRequest, "invalid_proxy")
		return
	}

	s := &session{id: body.ID, conns: make(chan struct{}, g.MaxConns), speed: rate.NewLimiter(rate.Limit(g.BytesPerSecond), copyBurst)}
	s.ctx, s.cancel = context.WithCancel(g.ctx)
	g.mu.Lock()
	known := g.sessions[s.id] != nil
	full := len(g.sessions) >= g.MaxSessions || g.ctx.Err() != nil
	if !known && !full {
		g.sessions[s.id] = s
	}
	g.mu.Unlock()
	if known {
		s.cancel()
		refuse(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if full {
		s.cancel()
		g.report(report{ID: s.id, Reason: "cloud_busy"})
		refuse(w, http.StatusServiceUnavailable, "cloud_busy")
		return
	}

	// The reply does not say which check failed: that would show what is reachable from this host.
	if s.address, err = g.checkProxy(s.ctx, proxy); err != nil {
		g.end(s, "proxy_failed")
		refuse(w, http.StatusUnprocessableEntity, "proxy_failed")
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, g.StartWithin)
	vm, err := g.start(ctx, s.id, proxy, func(conn net.Conn) { g.relay(s, conn) })
	cancel()
	if err != nil {
		slog.Error("browser did not start", "session", s.id, "error", err)
		g.end(s, "cloud_busy")
		refuse(w, http.StatusServiceUnavailable, "cloud_busy")
		return
	}

	secret := rand.Text() + rand.Text()
	g.mu.Lock()
	stopped := s.reason != ""
	if !stopped {
		s.vm, s.started, s.token = vm, time.Now(), sha256.Sum256([]byte(secret))
		g.tokens[s.token] = s
		s.deadline = time.AfterFunc(time.Duration(body.Seconds)*time.Second, func() { g.end(s, "timeout") })
		s.waiting = time.AfterFunc(g.ConnectWithin, func() { g.end(s, "not_connected") })
	}
	g.mu.Unlock()
	if stopped {
		vm.Close()
		refuse(w, http.StatusServiceUnavailable, "cloud_busy")
		return
	}
	go func() {
		<-vm.Done
		g.end(s, "browser_exited")
	}()
	slog.Info("session started", "session", s.id)
	answer(w, http.StatusCreated, map[string]string{"token": secret})
}

func (g *Gateway) handleStop(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	s := g.sessions[r.PathValue("id")]
	g.mu.Unlock()
	if s != nil {
		g.end(s, "stopped")
	}
	w.WriteHeader(http.StatusNoContent)
}

// end stops a session once. Its slot is free again when the machine is gone.
func (g *Gateway) end(s *session, reason string) {
	g.mu.Lock()
	if s.reason != "" {
		g.mu.Unlock()
		return
	}
	s.reason = reason
	g.ending.Add(1)
	defer g.ending.Done()
	delete(g.tokens, s.token)
	vm, client := s.vm, s.client
	used := 0
	if vm != nil {
		used = int(math.Ceil(time.Since(s.started).Seconds()))
	}
	g.mu.Unlock()

	s.cancel()
	if vm != nil {
		s.deadline.Stop()
		s.waiting.Stop()
		vm.Close()
	}
	if client != nil {
		go func() { _ = client.Close(websocket.StatusNormalClosure, reason) }()
	}

	g.mu.Lock()
	delete(g.sessions, s.id)
	g.mu.Unlock()
	slog.Info("session ended", "session", s.id, "reason", reason, "seconds", used, "bytes", s.bytes.Load())
	g.report(report{ID: s.id, Used: used, Bytes: s.bytes.Load(), Reason: reason})
}

// report tells the server that a session is over. That includes a failed start, because the server's request may have
// been cut off before it got the answer, and then it would count the session with its full length.
func (g *Gateway) report(r report) {
	g.mu.Lock()
	g.reports[r.ID] = r
	g.mu.Unlock()
	select {
	case g.wake <- struct{}{}:
	default:
	}
}

// handleConnect gives the user the browser's CDP connection. The token works once, and the session ends with the connection.
func (g *Gateway) handleConnect(w http.ResponseWriter, r *http.Request) {
	// Something that only looks at the link, such as a chat preview, must not use up the token.
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		refuse(w, http.StatusUpgradeRequired, "websocket_required")
		return
	}
	token := sha256.Sum256([]byte(r.URL.Query().Get("token")))
	g.mu.Lock()
	s := g.tokens[token]
	delete(g.tokens, token)
	if s != nil {
		s.waiting.Stop()
	}
	g.mu.Unlock()
	if s == nil {
		refuse(w, http.StatusForbidden, "invalid_token")
		return
	}
	defer g.end(s, "disconnected")

	client, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = client.CloseNow() }()
	client.SetReadLimit(-1) // Messages are passed on in pieces, so their size does not matter.
	g.mu.Lock()
	s.client = client
	reason := s.reason
	g.mu.Unlock()
	if reason != "" {
		_ = client.Close(websocket.StatusNormalClosure, reason)
		return
	}

	// Not s.ctx: cancelling a read drops the connection before the user is told why the session ended.
	ctx := context.Background()
	go func() {
		_ = toClient(ctx, client, s.vm.CDP)
		g.end(s, "browser_exited")
	}()
	go func() {
		for {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(g.PingEvery):
			}
			ping, cancel := context.WithTimeout(ctx, g.PingEvery)
			err := client.Ping(ping)
			cancel()
			if err != nil {
				g.end(s, "disconnected")
				return
			}
		}
	}()
	_ = toBrowser(ctx, s.vm.CDP, client)
}

func toBrowser(ctx context.Context, browser io.Writer, client *websocket.Conn) error {
	for {
		_, message, err := client.Reader(ctx)
		if err != nil {
			return err
		}
		if _, err := io.Copy(browser, message); err != nil {
			return err
		}
		if _, err := browser.Write([]byte{0}); err != nil {
			return err
		}
	}
}

func toClient(ctx context.Context, client *websocket.Conn, browser io.Reader) error {
	in := bufio.NewReaderSize(browser, 64<<10)
	for {
		if _, err := in.Peek(1); err != nil {
			return err
		}
		message, err := client.Writer(ctx, websocket.MessageText)
		if err != nil {
			return err
		}
		for more := true; more; {
			part, err := in.ReadSlice(0)
			if more = err == bufio.ErrBufferFull; !more {
				if err != nil {
					return err
				}
				part = part[:len(part)-1]
			}
			if _, err := message.Write(part); err != nil {
				return err
			}
		}
		if err := message.Close(); err != nil {
			return err
		}
	}
}

func (g *Gateway) running() []*session {
	g.mu.Lock()
	defer g.mu.Unlock()
	list := make([]*session, 0, len(g.sessions))
	for _, s := range g.sessions {
		list = append(list, s)
	}
	return list
}

func (g *Gateway) syncLoop() {
	defer close(g.synced)
	tick := time.NewTicker(g.SyncEvery)
	defer tick.Stop()
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-tick.C:
		case <-g.wake:
		}
		g.sync()
		// Many sessions that end together share one report.
		select {
		case <-g.ctx.Done():
			return
		case <-time.After(g.SyncEvery / 10):
		}
	}
}

// sync reports what ended and stops what the server no longer allows. With nothing to say it does not call the server.
func (g *Gateway) sync() {
	body := struct {
		Running []string `json:"running"`
		Ended   []report `json:"ended"`
	}{[]string{}, []report{}}
	g.mu.Lock()
	for id := range g.sessions {
		body.Running = append(body.Running, id)
	}
	for _, r := range g.reports {
		body.Ended = append(body.Ended, r)
	}
	g.mu.Unlock()
	if len(body.Running) == 0 && len(body.Ended) == 0 {
		return
	}

	var reply struct{ Stop map[string]string }
	if err := g.post(g.SyncURL, body, &reply); err != nil {
		slog.Warn("sync failed", "error", err) // The reports stay for the next time.
		return
	}
	g.mu.Lock()
	for _, r := range body.Ended {
		delete(g.reports, r.ID)
	}
	g.mu.Unlock()
	for _, s := range g.running() {
		if reason := reply.Stop[s.id]; reason != "" {
			go g.end(s, reason)
		}
	}
}

func (g *Gateway) post(to string, body, reply any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, to, bytes.NewReader(data))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+g.Secret)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return errors.New("the server answered " + response.Status)
	}
	return json.NewDecoder(response.Body).Decode(reply)
}
