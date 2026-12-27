// Package vm opens one virtual machine for each session. The launcher runs as root on the host and starts the machines,
// the agent is the first process inside each of them, and Start is what the gateway uses.
//
// A machine has no network device. It has two vsock ports: the host connects to controlPort, and the agent connects to
// proxyPort on the host once for each connection the browser makes to its proxy.
package vm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"syscall"
	"time"

	"github.com/TabKoala/tabkoala-cloud/gateway"
)

const (
	controlPort = 1024
	proxyPort   = 1025
)

// settings is the one line the agent gets before the connection carries CDP.
type settings struct {
	Proxy   string `json:"proxy"`
	Seconds int    `json:"seconds"` // The machine turns itself off after this, in case the host does not.
}

// Start returns a gateway.Start that opens machines through the launcher at the given Unix socket. The machine lives
// as long as the connection to the launcher, so it cannot outlive the gateway.
func Start(socket string, longest time.Duration) gateway.Start {
	return func(ctx context.Context, _ string, proxy *url.URL, out func(net.Conn)) (*gateway.VM, error) {
		dialed, err := new(net.Dialer).DialContext(ctx, "unix", socket)
		if err != nil {
			return nil, err
		}
		launcher := dialed.(*net.UnixConn)
		stop := context.AfterFunc(ctx, func() { _ = launcher.Close() })
		control, proxies, err := receive(launcher)
		if err == nil {
			err = json.NewEncoder(control).Encode(settings{Proxy: proxy.String(), Seconds: int(longest.Seconds())})
		}
		if !stop() && err == nil {
			err = ctx.Err()
		}
		if err != nil {
			_ = launcher.Close()
			return nil, err
		}

		go func() {
			for {
				conn, err := proxies.Accept()
				if err != nil {
					if !errors.Is(err, net.ErrClosed) {
						// Without its proxy the browser is cut off, so the machine goes.
						slog.Error("accept from the machine", "error", err)
						_ = proxies.Close()
						_ = launcher.CloseWrite()
					}
					return
				}
				go out(conn)
			}
		}()
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, launcher) // The launcher hangs up when the machine is gone.
			_ = launcher.Close()
			_ = control.Close()
			_ = proxies.Close()
			close(done)
		}()
		return &gateway.VM{CDP: control, Done: done, Close: func() {
			_ = launcher.CloseWrite()
			<-done
		}}, nil
	}
}

// receive gets the machine's control connection and the listener for its proxy connections from the launcher.
func receive(launcher *net.UnixConn) (net.Conn, net.Listener, error) {
	rights := make([]byte, syscall.CmsgSpace(2*4))
	_, n, _, _, err := launcher.ReadMsgUnix(make([]byte, 1), rights)
	if err != nil {
		return nil, nil, err
	}
	messages, err := syscall.ParseSocketControlMessage(rights[:n])
	if err != nil || len(messages) != 1 {
		return nil, nil, errors.New("the launcher did not open a machine")
	}
	fds, err := syscall.ParseUnixRights(&messages[0])
	if err != nil || len(fds) != 2 {
		return nil, nil, errors.New("the launcher sent something unexpected")
	}
	first, second := os.NewFile(uintptr(fds[0]), "control"), os.NewFile(uintptr(fds[1]), "proxies")
	defer func() { _ = first.Close() }()
	defer func() { _ = second.Close() }()
	control, err := net.FileConn(first)
	if err != nil {
		return nil, nil, err
	}
	proxies, err := net.FileListener(second)
	if err != nil {
		_ = control.Close()
		return nil, nil, err
	}
	return control, proxies, nil
}
