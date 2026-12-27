// vmtest runs real sessions in virtual machines on the host, checks that they are isolated and have no way out but the
// proxy, and measures how many fit. server/test.sh starts it. It brings its own proxy, web site and TabKoala server.
//
// Environment: LAUNCHER is the launcher's socket, CGROUP the directory of its cgroup, MOST the largest number of
// sessions, WATCH the ports of other services that must stay fast, KEEP_FREE_MIB the memory that must stay free.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/TabKoala/tabkoala-cloud/gateway"
	"github.com/TabKoala/tabkoala-cloud/vm"
	"golang.org/x/sys/unix"
)

// These addresses are reserved for documentation. A packet to them can only come from this test.
const (
	outside = "192.0.2.10"
	control = "192.0.2.11"
)

var failed atomic.Bool

func say(format string, args ...any) { fmt.Printf(format+"\n", args...) }

func check(what string, ok bool, details ...any) {
	if ok {
		say("PASS    %s", what)
		return
	}
	failed.Store(true)
	say("FAIL    %s: %s", what, strings.TrimSpace(fmt.Sprintln(details...)))
}

func must[T any](value T, err error) T {
	if err != nil {
		say("FAIL    the test cannot go on: %v", err)
		os.Exit(1)
	}
	return value
}

// The gateway's own log, to look for addresses in it. The handler writes one record at a time.
var logged bytes.Buffer

func checkLog() {
	text := logged.String()
	ok := strings.Contains(text, "session ended") && !strings.Contains(text, "site.test") && !strings.Contains(text, "proxy.test")
	check("the gateway logs its sessions and no addresses", ok, text[max(0, len(text)-2000):])
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	switch mode := os.Args[1]; mode {
	case "browser":
		h := newHost()
		startTimes(h)
		separate(h)
		noWayOut(h)
		turnsItselfOff()
		capacity(h)
		h.g.Close()
		checkLog()
		nothingLeft()
	case "probe":
		probe()
	case "hold": // For test.sh, which kills this program or the launcher while sessions run.
		for range 3 {
			must(open(time.Hour, nil))
		}
		say("holding")
		select {}
	}
	if failed.Load() {
		os.Exit(1)
	}
}

// open starts a machine without a gateway.
func open(longest time.Duration, out func(net.Conn)) (*gateway.VM, error) {
	if out == nil {
		out = func(conn net.Conn) { _ = conn.Close() }
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute) // The launcher gives up earlier.
	defer cancel()
	return vm.Start(os.Getenv("LAUNCHER"), longest)(ctx, "", &url.URL{Scheme: "http", Host: "proxy.test:1080"}, out)
}

// host is a real gateway with everything around it.
type host struct {
	g      *gateway.Gateway
	url    string
	proxy  *httptest.Server
	secure string // The address of the page that a proxy must reach.
	next   atomic.Int64
}

const key = "0123456789abcdef0123456789abcdef" // gitleaks:allow, a made-up secret for the tests

func newHost() *host {
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "secure page") }))
	h := &host{secure: secure.Listener.Addr().String()}
	h.proxy = newProxy(h.secure)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"stop":{}}`) }))
	cas := x509.NewCertPool()
	cas.AddCert(secure.Certificate())
	h.g = must(gateway.New(gateway.Config{
		Secret: key, SyncURL: server.URL, CheckURL: "https://example.com/", CheckCAs: cas, MaxSessions: 100, StartWithin: 10 * time.Minute,
		// The machine has no DNS, so it must work with a name that exists nowhere.
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, strings.Replace(address, "proxy.test:", "127.0.0.1:", 1))
		},
	}, vm.Start(os.Getenv("LAUNCHER"), time.Hour)))
	h.url = httptest.NewServer(h.g).URL // Listens on 127.0.0.1.
	return h
}

const heavyPage = `<!doctype html><title>heavy</title><body><script>
const keep = [];
for (let i = 0; i < 60; i++) keep.push(new Uint8Array(1 << 20).fill(i + 1));
for (let i = 0; i < 3000; i++) { const row = document.createElement("div"); row.textContent = "Row " + i + " " + Math.random(); document.body.append(row); }
for (let i = 0; i < 20; i++) {
  const canvas = document.createElement("canvas"); canvas.width = 400; canvas.height = 300; document.body.append(canvas);
  const c = canvas.getContext("2d"); for (let j = 0; j < 100; j++) { c.fillStyle = "hsl(" + j * 3 + " 80% 50%)"; c.fillRect(Math.random() * 400, Math.random() * 300, 50, 50); }
}
setInterval(() => { for (const end = performance.now() + 20; performance.now() < end;); document.body.firstChild.textContent = Math.random(); }, 200);
</script>`

// newProxy is an HTTP proxy that knows site.test and the secure page, and passes nothing on.
func newProxy(secure string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			w.Header().Set("Content-Type", "text/html")
			switch {
			case r.URL.Host != "site.test":
				w.WriteHeader(http.StatusBadGateway)
			case r.URL.Path == "/heavy":
				_, _ = io.WriteString(w, heavyPage)
			default:
				_, _ = io.WriteString(w, "<!doctype html><title>Through the proxy</title><body>ok")
			}
			return
		}
		if r.Host != "example.com:443" {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		to, err := net.Dial("tcp", secure)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
		conn, first, _ := w.(http.Hijacker).Hijack()
		go func() { _, _ = io.Copy(to, first); _ = to.Close() }() // The server may have read the start of what follows.
		_, _ = io.Copy(conn, to)
		_ = conn.Close()
	}))
}

type session struct {
	*browser
	id     string
	opened time.Duration // Until the user got the link.
	first  time.Duration // Until the browser answered.
}

func (h *host) request(method, path string, body any) (int, map[string]string, error) {
	data, _ := json.Marshal(body)
	request, _ := http.NewRequest(method, h.url+path, bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	var answer map[string]string
	_ = json.NewDecoder(response.Body).Decode(&answer)
	return response.StatusCode, answer, nil
}

func (h *host) start(proxy *httptest.Server) (*session, error) {
	id := fmt.Sprintf("%032x", h.next.Add(1))
	begin := time.Now()
	status, answer, err := h.request("POST", "/sessions", object{"id": id, "seconds": 900, "proxy": "http://proxy.test:" + strings.Split(proxy.Listener.Addr().String(), ":")[1]})
	if err != nil {
		return nil, err
	}
	if status != http.StatusCreated {
		return nil, fmt.Errorf("start: %d %s", status, answer["error"])
	}
	s := &session{id: id, opened: time.Since(begin)}
	if s.browser, err = connect(h.url + "/connect?token=" + answer["token"]); err != nil {
		return nil, err
	}
	err = s.call("", "Browser.getVersion", nil, nil)
	s.first = time.Since(begin)
	return s, err
}

func (h *host) stop(s *session) {
	_, _, _ = h.request("DELETE", "/sessions/"+s.id, nil)
	<-s.gone
}

func seconds(d time.Duration) string { return fmt.Sprintf("%.2f s", d.Seconds()) }

func middle(values []time.Duration) time.Duration {
	sorted := slices.Sorted(slices.Values(values))
	return sorted[len(sorted)/2]
}

func startTimes(h *host) {
	var opened, first, loaded []time.Duration
	works := true
	for range 5 {
		begin := time.Now()
		s := must(h.start(h.proxy))
		p := must(s.page(""))
		err := p.open("http://site.test/")
		title, _ := p.run("document.title")
		works = works && err == nil && title == "Through the proxy"
		online, _ := p.run("navigator.onLine")
		works = works && online == "true"
		opened, first, loaded = append(opened, s.opened), append(first, s.first), append(loaded, time.Since(begin))
		h.stop(s)
	}
	check("the browser is online, and pages load through the proxy, whose name only the host knows", works)
	say("NUMBER  start, middle of 5: link after %s, browser answers after %s, first page after %s", seconds(middle(opened)), seconds(middle(first)), seconds(middle(loaded)))
}

func separate(h *host) {
	const state = `JSON.stringify([document.cookie, localStorage.length])`
	one, two := must(h.start(h.proxy)), must(h.start(h.proxy))
	p := must(one.page(""))
	_ = p.open("http://site.test/")
	_, _ = p.run(`document.cookie = "secret=one"; localStorage.setItem("secret", "one")`)
	mine, _ := p.run(state)
	check("a session keeps its own cookies", mine == `["secret=one",1]`, mine)

	seen := func(s *session, what string) {
		p := must(s.page(""))
		_ = p.open("http://site.test/")
		other, err := p.run(state)
		check("cookies and storage of one session are not in "+what, other == `["",0]`, other, err)
	}
	seen(two, "a session at the same time")
	machines := processes()
	var users, networks []string
	for _, pid := range machines {
		users = append(users, field(pid, "Uid:"))
		networks = append(networks, interfaces(pid)...)
	}
	check("each machine has its own user id, and none is root", len(machines) == 2 && users[0] != users[1] && !slices.Contains(users, "0"), users)
	check("the processes of the machines have no network", len(networks) == 0, networks)
	cores(machines)
	h.stop(one)
	three := must(h.start(h.proxy)) // Takes the place of the first.
	seen(three, "a later session")
	h.stop(two)
	h.stop(three)
}

// processes returns the ids of the running Firecracker processes.
func processes() (list []string) {
	data, _ := os.ReadFile(filepath.Join(os.Getenv("CGROUP"), "cgroup.procs"))
	for _, pid := range strings.Fields(string(data)) {
		if name, _ := os.ReadFile("/proc/" + pid + "/comm"); strings.TrimSpace(string(name)) == "firecracker" {
			list = append(list, pid)
		}
	}
	return list
}

func field(pid, name string) string {
	data, _ := os.ReadFile("/proc/" + pid + "/status")
	for line := range strings.Lines(string(data)) {
		if value, ok := strings.CutPrefix(line, name); ok {
			return strings.Fields(value)[0]
		}
	}
	return "unknown"
}

func interfaces(pid string) (list []string) {
	data, err := os.ReadFile("/proc/" + pid + "/net/dev")
	if err != nil {
		return []string{err.Error()}
	}
	for line := range strings.Lines(string(data)) {
		if name, _, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(name) != "lo" {
			list = append(list, strings.TrimSpace(name))
		}
	}
	return list
}

func cores(machines []string) {
	cookies := map[uint64]bool{}
	for _, pid := range machines {
		id, _ := strconv.Atoi(pid)
		var cookie uint64
		err := unix.Prctl(unix.PR_SCHED_CORE, unix.PR_SCHED_CORE_GET, uintptr(id), 0, uintptr(unsafe.Pointer(&cookie)))
		if err == unix.ENODEV {
			say("SKIP    two machines never share a core: this processor runs one thread on each core")
			return
		}
		if err != nil {
			check("two machines never share a core", false, err)
			return
		}
		cookies[cookie] = true
	}
	check("two machines never share a core", len(cookies) == len(machines) && !cookies[0], cookies)
}

// noWayOut tries everything a page or a CDP user can do to go around the proxy, while tcpdump watches the host's network.
func noWayOut(h *host) {
	name := "leak-" + strings.ToLower(rand.Text()[:10])
	packets := watch(name)

	proxy := newProxy(h.secure) // Its own, because it will be cut.
	s := must(h.start(proxy))
	p := must(s.page(""))
	must(0, p.open("http://site.test/"))
	found, err := p.run(fmt.Sprintf(`(async () => {
		const link = document.createElement("link"); link.rel = "dns-prefetch"; link.href = "//%[1]s.example"; document.head.append(link);
		try { const t = new WebTransport("https://%[2]s:443/"); await Promise.race([t.ready.catch(() => {}), new Promise((r) => setTimeout(r, 1000))]); } catch {}
		const peer = new RTCPeerConnection({ iceServers: [
			{ urls: ["stun:%[2]s:3478", "stun:%[1]s.example:3478"] },
			{ urls: ["turn:%[2]s:3478?transport=udp", "turn:%[2]s:3478?transport=tcp"], username: "a", credential: "b" }] });
		const found = [];
		peer.onicecandidate = (e) => e.candidate && found.push(e.candidate.candidate);
		peer.createDataChannel("x");
		await peer.setLocalDescription();
		await new Promise((r) => setTimeout(r, 4000));
		return found.length + " " + found.join(" | ");
	})()`, name, outside))
	say("NOTE    WebRTC candidates: %s %v", found, err)

	direct := must(s.page("direct://"))
	for _, address := range []string{"http://" + outside + "/", "https://" + outside + "/", "http://" + name + ".example/"} {
		err := direct.open(address)
		check("a direct connection fails: "+strings.Replace(address, name, "name", 1), err != nil, "it loaded")
	}
	other := must(s.page("http://" + outside + ":8080"))
	check("another proxy fails", other.open("http://site.test/") != nil, "it loaded")

	proxy.CloseClientConnections()
	proxy.Close()
	for _, address := range []string{"http://site.test/again", "http://" + outside + "/", "http://" + name + ".example/"} {
		err := p.open(address)
		check("without the proxy nothing loads: "+strings.Replace(address, name, "name", 1), err != nil, "it loaded")
	}
	h.stop(s)

	seen := packets()
	check("tcpdump sees a packet of this program", slices.ContainsFunc(seen, func(line string) bool { return strings.Contains(line, control) }), len(seen), "packets")
	seen = slices.DeleteFunc(seen, func(line string) bool { return strings.Contains(line, control) })
	check("tcpdump sees no packet of the browser", len(seen) == 0, seen)
}

// watch collects packets to the test addresses and DNS packets with the name, on every interface. Other traffic of the
// host is not kept or shown.
func watch(name string) func() []string {
	cmd := exec.Command("tcpdump", "-n", "-l", "-p", "-i", "any", "net 192.0.2.0/24 or port 53")
	out := must(cmd.StdoutPipe())
	notes := must(cmd.StderrPipe())
	must(0, cmd.Start())
	ready := make(chan bool, 1)
	go func() {
		for lines := bufio.NewScanner(notes); lines.Scan(); {
			if strings.Contains(lines.Text(), "listening on") {
				ready <- true
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		check("tcpdump starts", false)
	}
	var seen []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for lines := bufio.NewScanner(out); lines.Scan(); {
			if line := lines.Text(); strings.Contains(line, "192.0.2.") || strings.Contains(line, name) {
				seen = append(seen, line)
			}
		}
	}()
	ping := must(net.Dial("udp", control+":9"))
	_, _ = ping.Write([]byte("control"))
	_ = ping.Close()
	return func() []string {
		time.Sleep(time.Second)
		_ = cmd.Process.Signal(unix.SIGTERM)
		<-done
		_ = cmd.Wait()
		return seen
	}
}

func turnsItselfOff() {
	begin := time.Now()
	m := must(open(3*time.Second, nil))
	select {
	case <-m.Done:
		check("a machine turns itself off when the host forgets it", time.Since(begin) < 10*time.Second, time.Since(begin))
	case <-time.After(15 * time.Second):
		check("a machine turns itself off when the host forgets it", false, "still on")
		m.Close()
	}
}

// capacity adds sessions until a limit is reached, and measures after each one.
func capacity(h *host) {
	most, _ := strconv.Atoi(os.Getenv("MOST"))
	keep, _ := strconv.Atoi(os.Getenv("KEEP_FREE_MIB"))
	quiet := neighbours()
	for port, n := range quiet {
		say("NUMBER  port %s before: status %d after %s", port, n.status, n.took)
	}
	say("NUMBER  %-8s %12s %12s %10s %12s %12s %14s", "sessions", "start", "heavy page", "CPUs used", "MiB each", "MiB free", "neighbours")
	var all []*session
	var pages []*page
	reason := "the largest number for this test"
	for len(all) < most {
		if free := freeMiB(); free < int64(keep)+2500 {
			reason = fmt.Sprintf("only %d MiB of memory free", free)
			break
		}
		s, err := h.start(h.proxy)
		if err != nil {
			reason = err.Error()
			break
		}
		all = append(all, s)
		p := must(s.page(""))
		begin := time.Now()
		if err := p.open("http://site.test/heavy"); err != nil {
			reason = err.Error()
			break
		}
		loaded := time.Since(begin)
		pages = append(pages, p)

		time.Sleep(time.Second)
		before, since := cpuTime(), time.Now()
		time.Sleep(3 * time.Second)
		cpus := float64(cpuTime()-before) / float64(time.Since(since).Microseconds())
		slow, text := slower(quiet, neighbours())
		say("NUMBER  %-8d %12s %12s %10.1f %12d %12d %14s", len(all), seconds(s.first), seconds(loaded), cpus, anonymousMiB()/int64(len(all)), freeMiB(), text)
		if slow {
			reason = "other services became slow, or answer differently"
			failed.Store(true)
			break
		}
		if s.first+loaded > 15*time.Second {
			reason = "starting takes too long"
			break
		}
	}
	var wait sync.WaitGroup
	var alive atomic.Int64
	for _, p := range pages {
		wait.Go(func() {
			if title, err := p.run("document.title"); err == nil && title == "heavy" {
				alive.Add(1)
			}
		})
	}
	wait.Wait()
	say("NUMBER  stopped at %d sessions: %s", len(all), reason)
	check("every session still works at the end", len(all) > 0 && int(alive.Load()) == len(all), alive.Load(), "of", len(all))
	for _, s := range all {
		wait.Go(func() { h.stop(s) })
	}
	wait.Wait()
}

type neighbour struct {
	status int // 0 means no answer.
	took   time.Duration
}

// neighbours asks each of the other services for its first page 5 times.
func neighbours() map[string]neighbour {
	all := map[string]neighbour{}
	client := http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for _, port := range strings.Fields(os.Getenv("WATCH")) {
		scheme := "http"
		if port == "443" {
			scheme = "https"
		}
		var status int
		var took []time.Duration
		for range 5 {
			begin := time.Now()
			response, err := client.Get(scheme + "://127.0.0.1:" + port + "/")
			if err != nil {
				status = 0
				break
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
			_ = response.Body.Close()
			status, took = response.StatusCode, append(took, time.Since(begin))
		}
		all[port] = neighbour{status: status}
		if status != 0 {
			all[port] = neighbour{status, middle(took)}
		}
	}
	return all
}

// slower says whether a service answers differently than before, or takes at least 100 ms longer.
func slower(before, now map[string]neighbour) (bool, string) {
	var worst time.Duration
	for port, n := range now {
		if n.status != before[port].status {
			return true, fmt.Sprintf("port %s status %d", port, n.status)
		}
		if n.took > before[port].took+100*time.Millisecond {
			return true, "port " + port + " " + seconds(n.took)
		}
		worst = max(worst, n.took)
	}
	return false, "ok, " + worst.Round(100*time.Microsecond).String()
}

func number(file, name string) int64 {
	data, _ := os.ReadFile(file)
	for line := range strings.Lines(string(data)) {
		if fields := strings.Fields(line); len(fields) > 1 && fields[0] == name {
			value, _ := strconv.ParseInt(fields[1], 10, 64)
			return value
		}
	}
	return -1
}

func freeMiB() int64 { return number("/proc/meminfo", "MemAvailable:") / 1024 }
func anonymousMiB() int64 {
	return number(filepath.Join(os.Getenv("CGROUP"), "memory.stat"), "anon") >> 20
}
func cpuTime() int64 { return number(filepath.Join(os.Getenv("CGROUP"), "cpu.stat"), "usage_usec") }

func nothingLeft() {
	check("no machine is left", len(processes()) == 0, processes())
}

func probe() {
	outgoing := atomic.Int64{}
	two := make([]string, 2)
	var wait sync.WaitGroup
	for i := range two { // Two at the same time, so that they could find each other.
		m := must(open(time.Minute, func(conn net.Conn) { outgoing.Add(1); _ = conn.Close() }))
		wait.Go(func() {
			data, _ := io.ReadAll(m.CDP)
			two[i] = string(data)
			m.Close()
		})
	}
	wait.Wait()
	kernels := map[string]bool{}
	for _, text := range two {
		var f struct {
			Interfaces, Devices, Ports []string
			Kernel, DiskWrite, Outside string
			Nested                     bool
		}
		if err := json.Unmarshal([]byte(text), &f); err != nil {
			check("the probe reports", false, err, text)
			continue
		}
		kernels[f.Kernel] = true
		check("root in a machine finds no network device", len(f.Interfaces) == 0, f.Interfaces)
		check("root in a machine cannot connect to the outside", strings.Contains(f.Outside, "unreachable"), f.Outside)
		check("root in a machine finds only its own disk", slices.Equal(f.Devices, []string{"vda"}), f.Devices)
		check("root in a machine cannot write to that disk", f.DiskWrite != "written", f.DiskWrite)
		check("root in a machine reaches nothing but the proxy", slices.Equal(f.Ports, []string{"2:1025"}), f.Ports)
		check("root in a machine cannot start its own machines", !f.Nested || runtime.GOARCH != "amd64", "VMX or /dev/kvm is there")
	}
	check("each machine runs a kernel of its own", len(kernels) == 2 && !kernels[""], kernels)
	check("the proxy was reached once from each machine", outgoing.Load() == 2, outgoing.Load())
	nothingLeft()
}
