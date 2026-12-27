// devhost is the cloud host for tests on a developer's machine. Google Chrome stands in for the TabKoala browser and
// runs directly on this machine, so this shows how sessions behave but proves nothing about isolation or leaks.
package main

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/TabKoala/tabkoala-cloud/gateway"
)

func main() {
	// Stands for the page at CheckURL that a proxy must reach. Its certificate is for example.com.
	check := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "secure page") }))
	defer check.Close()
	cas := x509.NewCertPool()
	cas.AddCert(check.Certificate())

	g, err := gateway.New(gateway.Config{
		Secret: os.Getenv("CLOUD_SECRET"), SyncURL: os.Getenv("SYNC_URL"), CheckURL: "https://example.com/", CheckCAs: cas,
		ProxyGrace: time.Second, SyncEvery: 2 * time.Second,
		// proxy.test exists nowhere, so the browser can only reach it if it does not need DNS.
		Dial: func(ctx context.Context, network, address string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, network, strings.Replace(address, "proxy.test:", "127.0.0.1:", 1))
		},
	}, startChrome)
	if err != nil {
		log.Fatal(err)
	}
	listener, err := net.Listen("tcp", os.Getenv("LISTEN"))
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = server.Serve(listener) }()
	_ = json.NewEncoder(os.Stdout).Encode(map[string]string{"check": check.Listener.Addr().String()})

	stop, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	<-stop.Done()
	g.Close()
	_ = server.Close()
}

type pipe struct {
	io.Reader
	io.WriteCloser
}

func startChrome(_ context.Context, id string, proxy *url.URL, out func(net.Conn)) (*gateway.VM, error) {
	// Like the agent in a virtual machine, listen where the browser expects its proxy.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go out(conn)
		}
	}()

	// Chrome does not take a password for the proxy, and knows socks5h as socks5. The TabKoala browser gets the proxy as it is.
	plain := *proxy
	plain.User = nil
	plain.Scheme = strings.TrimSuffix(plain.Scheme, "h")

	dir, err := os.MkdirTemp("", "session-"+id)
	if err != nil {
		_ = listener.Close()
		return nil, err
	}
	fromUs, toBrowser, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	fromBrowser, toUs, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(os.Getenv("BROWSER"), append(gateway.BrowserArgs(&plain, listener.Addr().String()),
		"--headless=new", "--remote-debugging-pipe", "--user-data-dir="+dir, "--no-first-run", "--no-default-browser-check",
		"--password-store=basic", "--use-mock-keychain")...)
	cmd.ExtraFiles = []*os.File{fromUs, toUs} // File descriptors 3 and 4.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = cmd.Start()
	_ = fromUs.Close()
	_ = toUs.Close()
	if err != nil {
		_ = listener.Close()
		return nil, err
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	return &gateway.VM{CDP: pipe{fromBrowser, toBrowser}, Done: done, Close: func() {
		_ = listener.Close()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-done
		_ = toBrowser.Close()
		_ = fromBrowser.Close()
		_ = os.RemoveAll(dir)
	}}, nil
}
