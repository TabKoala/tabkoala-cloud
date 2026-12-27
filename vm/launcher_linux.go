package vm

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// firstUID is where the user ids of the machines start. No account and no id range on the host uses them.
const firstUID = 990000

// Launcher starts machines. Its callers can only ask for one more machine and for its end, nothing else.
type Launcher struct {
	Socket    string // Root and the group of this process may connect.
	Bin       string // Directory with firecracker, jailer and vmlinux.
	Disk      string // The squashfs file that every machine starts from.
	Jail      string // Empty directory for the machines' files. They are in memory.
	Machines  int
	MemoryMiB int
	CPUs      int
	OpenIn    time.Duration

	mu   sync.Mutex
	used []bool
}

// Run serves until ctx ends, and returns when every machine is gone.
func (l *Launcher) Run(ctx context.Context) error {
	// A fixed size, so nothing inside a jail can fill the disk or the memory. It disappears with the service.
	size := fmt.Sprintf("mode=0711,size=%dm", 16*(l.Machines+1))
	if err := unix.Mount("tabkoala", l.Jail, "tmpfs", unix.MS_NOSUID, size); err != nil {
		return fmt.Errorf("mount %s: %w", l.Jail, err)
	}
	defer func() { _ = unix.Unmount(l.Jail, unix.MNT_DETACH) }()

	_ = os.Remove(l.Socket)
	listener, err := net.Listen("unix", l.Socket)
	if err != nil {
		return err
	}
	if err := os.Chmod(l.Socket, 0o660); err != nil {
		return err
	}
	l.used = make([]bool, l.Machines)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	context.AfterFunc(ctx, func() { _ = listener.Close() })
	slog.Info("launcher ready", "machines", l.Machines)
	var open sync.WaitGroup
	var failed error
	for {
		conn, err := listener.Accept()
		if err != nil {
			if ctx.Err() == nil {
				failed = fmt.Errorf("accept: %w", err)
				_ = listener.Close()
				cancel() // Ends the machines, so the service starts again now and not when the last one ends.
			}
			break
		}
		open.Go(func() { l.serve(ctx, conn.(*net.UnixConn)) })
	}
	open.Wait()
	return cmp.Or(failed, ctx.Err())
}

func (l *Launcher) take() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	for slot, used := range l.used {
		if !used {
			l.used[slot] = true
			return slot
		}
	}
	return -1
}

// serve opens a machine for one connection and destroys it when that connection closes.
func (l *Launcher) serve(ctx context.Context, conn *net.UnixConn) {
	defer func() { _ = conn.Close() }()
	slot := l.take()
	if slot < 0 {
		slog.Warn("no free machine")
		return
	}
	defer func() { l.mu.Lock(); l.used[slot] = false; l.mu.Unlock() }()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		_, _ = io.Copy(io.Discard, conn) // Ends when the gateway hangs up, also while the machine is starting.
		cancel()
	}()
	begin := time.Now()
	m, err := l.open(ctx, slot)
	if err != nil {
		slog.Error("machine did not start", "machine", slot, "error", err)
		return
	}
	defer m.destroy()
	slog.Info("machine started", "machine", slot, "milliseconds", time.Since(begin).Milliseconds())
	_, _, err = conn.WriteMsgUnix([]byte{1}, unix.UnixRights(int(m.control.Fd()), int(m.proxies.Fd())), nil)
	_ = m.control.Close()
	_ = m.proxies.Close()
	if err != nil {
		return
	}
	stop := context.AfterFunc(ctx, func() { _ = m.cmd.Process.Kill() })
	defer stop()
	<-m.done
	slog.Info("machine ended", "machine", slot, "seconds", int(time.Since(begin).Seconds()))
}

type machine struct {
	root             string
	mounts           []string
	cmd              *exec.Cmd
	done             chan struct{}
	control, proxies *os.File
}

func (m *machine) destroy() {
	_ = m.control.Close() // Closing again, or closing nothing, does no harm.
	_ = m.proxies.Close()
	if m.cmd != nil && m.cmd.Process != nil {
		_ = m.cmd.Process.Kill()
		<-m.done
	}
	for _, path := range m.mounts {
		if err := unix.Unmount(path, unix.MNT_DETACH); err != nil {
			slog.Error("unmount", "path", path, "error", err)
			return // Never delete through a mount.
		}
	}
	if err := os.RemoveAll(filepath.Dir(m.root)); err != nil {
		slog.Error("clean up", "error", err)
	}
}

func (l *Launcher) open(ctx context.Context, slot int) (_ *machine, err error) {
	id, uid := fmt.Sprintf("vm-%d", slot), firstUID+slot
	m := &machine{root: filepath.Join(l.Jail, "firecracker", id, "root"), done: make(chan struct{})}
	defer func() {
		if err != nil {
			m.destroy()
		}
	}()
	if err := os.MkdirAll(m.root, 0o755); err != nil {
		return nil, err
	}
	for name, file := range map[string]string{"vmlinux": filepath.Join(l.Bin, "vmlinux"), "rootfs.squashfs": l.Disk} {
		if err := m.share(file, filepath.Join(m.root, name)); err != nil {
			return nil, err
		}
	}
	for name, content := range machineFiles(runtime.GOARCH, l.CPUs, l.MemoryMiB) {
		data, err := json.Marshal(content)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(m.root, name), data, 0o444); err != nil {
			return nil, err
		}
	}

	// Firecracker connects to this for every connection from the machine to proxyPort.
	path := filepath.Join(m.root, fmt.Sprintf("v.sock_%d", proxyPort))
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	defer func() { _ = listener.Close() }()
	listener.SetUnlinkOnClose(false) // The gateway keeps using it.
	if err := os.Chown(path, uid, uid); err != nil {
		return nil, err
	}
	if m.proxies, err = listener.File(); err != nil {
		return nil, err
	}

	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var output tail
	m.cmd = exec.Command(self, "jail", filepath.Join(l.Bin, "jailer"),
		"--id", id, "--exec-file", filepath.Join(l.Bin, "firecracker"), "--uid", strconv.Itoa(uid), "--gid", strconv.Itoa(uid),
		"--chroot-base-dir", l.Jail, "--", "--config-file", "config.json", "--no-api")
	m.cmd.Stdout, m.cmd.Stderr = &output, &output
	if err := m.cmd.Start(); err != nil {
		return nil, err
	}
	go func() {
		_ = m.cmd.Wait()
		close(m.done)
	}()

	ctx, cancel := context.WithTimeout(ctx, l.OpenIn)
	defer cancel()
	for {
		if m.control, err = connect(filepath.Join(m.root, "v.sock")); err == nil {
			return m, nil
		}
		select {
		case <-m.done:
			return nil, fmt.Errorf("firecracker ended: %s", output.String())
		case <-ctx.Done():
			return nil, fmt.Errorf("the agent did not answer (%w): %s", err, output.String())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// share makes a file of the image appear in the jail, read-only and without a copy.
func (m *machine) share(from, to string) error {
	// The disks lie where an account without root can replace them. A link there must not lead this root process
	// to another file, so the file is opened once, checked, and mounted through that.
	source, err := os.OpenFile(from, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	info, err := source.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("share %s: not a regular file", from)
	}
	file, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL, 0o444)
	if err != nil {
		return err
	}
	_ = file.Close()
	if err := unix.Mount(fmt.Sprintf("/proc/self/fd/%d", source.Fd()), to, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("share %s: %w", from, err)
	}
	m.mounts = append(m.mounts, to)
	return unix.Mount("", to, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|unix.MS_NOSUID|unix.MS_NODEV, "")
}

// connect reaches the agent through Firecracker's vsock socket.
func connect(path string) (*os.File, error) {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if _, err := fmt.Fprintf(conn, "CONNECT %d\n", controlPort); err != nil {
		return nil, err
	}
	var line []byte
	for one := make([]byte, 1); !bytes.HasSuffix(line, []byte("\n")) && len(line) < 64; line = append(line, one[0]) {
		if _, err := io.ReadFull(conn, one); err != nil {
			return nil, err
		}
	}
	if !bytes.HasPrefix(line, []byte("OK ")) {
		return nil, errors.New("unexpected answer from firecracker")
	}
	return conn.File()
}

// tail keeps the end of Firecracker's own output, for the case that it does not start.
type tail struct {
	mu   sync.Mutex
	text []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.text = append(t.text, p...)
	t.text = t.text[max(0, len(t.text)-2000):]
	return len(p), nil
}

func (t *tail) String() string { t.mu.Lock(); defer t.mu.Unlock(); return string(t.text) }

// Jail runs the jailer so that the machine never shares a physical core with another machine at the same time.
// Otherwise one could read traces of the other from the parts of the processor that two threads share.
func Jail(args []string) error {
	runtime.LockOSThread()
	const group = 1 // PIDTYPE_TGID
	err := unix.Prctl(unix.PR_SCHED_CORE, unix.PR_SCHED_CORE_CREATE, 0, group, 0)
	if err != nil && err != unix.ENODEV { // ENODEV: this processor has no such threads.
		return fmt.Errorf("core scheduling: %w", err)
	}
	return unix.Exec(args[0], args, nil)
}
