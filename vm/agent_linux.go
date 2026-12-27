package vm

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/TabKoala/tabkoala-cloud/gateway"
	"github.com/mdlayher/vsock"
	"golang.org/x/sys/unix"
)

const (
	browser    = "/usr/bin/tabkoala-browser"
	browserUID = 1000
)

// Agent is the first process in the machine. It opens the browser and passes on its connections, and the machine is
// off when it returns.
func Agent() {
	if err := runBrowser(); err != nil {
		fmt.Fprintln(os.Stderr, "agent:", err) // Goes nowhere, unless somebody turns the console on.
	}
	_ = unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART) // Firecracker ends when the machine restarts.
}

func runBrowser() error {
	if err := prepare(); err != nil {
		return err
	}
	listener, err := vsock.Listen(controlPort, nil)
	if err != nil {
		return err
	}
	control, err := listener.Accept()
	if err != nil {
		return err
	}
	_ = listener.Close()
	in := bufio.NewReader(control)
	line, err := in.ReadBytes('\n')
	if err != nil {
		return err
	}
	var s settings
	if err := json.Unmarshal(line, &s); err != nil {
		return err
	}
	proxy, err := url.Parse(s.Proxy)
	if err != nil {
		return errors.New("bad proxy")
	}
	time.AfterFunc(time.Duration(s.Seconds)*time.Second, func() { _ = unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART) })

	proxies, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go func() {
		for {
			conn, err := proxies.Accept()
			if err != nil {
				return
			}
			go toHost(conn)
		}
	}()

	fromHost, toBrowser, err := os.Pipe()
	if err != nil {
		return err
	}
	fromBrowser, toAgent, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd := exec.Command(browser, append(gateway.BrowserArgs(proxy, proxies.Addr().String()),
		"--headless=new", "--remote-debugging-pipe", "--user-data-dir=/tmp/profile", "--no-first-run", "--no-default-browser-check",
		"--no-sandbox")...) // The machine is the sandbox.
	cmd.Dir = "/tmp"
	cmd.Env = []string{"HOME=/tmp", "PATH=/usr/bin:/bin", "LANG=en_US.UTF-8"}
	cmd.ExtraFiles = []*os.File{fromHost, toAgent} // File descriptors 3 and 4.
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: browserUID, Gid: browserUID}}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = fromHost.Close()
	_ = toAgent.Close()

	ended := make(chan error, 3)
	go func() { _, err := io.Copy(toBrowser, in); ended <- err }()
	go func() { _, err := io.Copy(control, fromBrowser); ended <- err }()
	go func() { ended <- cmd.Wait() }()
	return <-ended
}

func toHost(browser net.Conn) {
	defer func() { _ = browser.Close() }()
	host, err := vsock.Dial(vsock.Host, proxyPort, nil)
	if err != nil {
		return
	}
	defer func() { _ = host.Close() }()
	go func() {
		_, _ = io.Copy(host, browser)
		_ = host.Close()
		_ = browser.Close()
	}()
	_, _ = io.Copy(browser, host)
}

func prepare() error {
	for _, m := range []struct{ kind, path, options string }{
		{"proc", "/proc", ""},
		{"sysfs", "/sys", ""},
		{"tmpfs", "/tmp", "mode=1777"},
		{"tmpfs", "/run", "mode=0755"},
	} {
		if err := unix.Mount(m.kind, m.path, m.kind, unix.MS_NOSUID|unix.MS_NODEV, m.options); err != nil {
			return fmt.Errorf("mount %s: %w", m.path, err)
		}
	}
	if err := os.Mkdir("/dev/shm", 0o755); err != nil && !os.IsExist(err) {
		return err
	}
	if err := unix.Mount("tmpfs", "/dev/shm", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=1777"); err != nil {
		return fmt.Errorf("mount /dev/shm: %w", err)
	}
	return network()
}

// network gives the browser a network that leads nowhere, because without one it thinks it is offline. There is no
// route to the outside, so an attempt to go around the proxy fails at once.
// It is no protection. That comes from the machine having no network device.
func network() error {
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("network device: %w", err)
	}
	request, err := unix.NewIfreq("eth0")
	if err != nil {
		return err
	}
	request.SetUint16(unix.IFF_TUN | unix.IFF_NO_PI)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, request); err != nil {
		return fmt.Errorf("network device: %w", err)
	}
	go func() {
		for packet := make([]byte, 2048); ; {
			if _, err := unix.Read(fd, packet); err != nil && err != unix.EINTR {
				return
			}
		}
	}()

	control, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(control) }()
	set := func(name string, what uint, value func(*unix.Ifreq) error) error {
		request, err := unix.NewIfreq(name)
		if err != nil {
			return err
		}
		if err := value(request); err != nil {
			return err
		}
		return unix.IoctlIfreq(control, what, request)
	}
	address := func(a, b, c, d byte) func(*unix.Ifreq) error {
		return func(r *unix.Ifreq) error { return r.SetInet4Addr([]byte{a, b, c, d}) }
	}
	up := func(r *unix.Ifreq) error { r.SetUint16(unix.IFF_UP | unix.IFF_RUNNING); return nil }
	return errors.Join(
		set("lo", unix.SIOCSIFFLAGS, up),
		set("eth0", unix.SIOCSIFADDR, address(192, 168, 1, 100)),
		set("eth0", unix.SIOCSIFNETMASK, address(255, 255, 255, 0)),
		set("eth0", unix.SIOCSIFFLAGS, up),
	)
}
