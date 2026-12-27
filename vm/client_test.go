package vm

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// fakeLauncher answers each connection with serve. The real one is tested by server/test.sh, because it needs KVM.
func fakeLauncher(t *testing.T, serve func(*net.UnixConn)) string {
	dir, err := os.MkdirTemp("/tmp", "vm") // Short, because the path of a socket has a limit.
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "s")
	listener, err := net.Listen("unix", path)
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
			go serve(conn.(*net.UnixConn))
		}
	}()
	return path
}

func TestStart(t *testing.T) {
	proxies, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxies.Close() }()
	agent := make(chan net.Conn, 1)
	hungUp := make(chan bool, 1)
	path := fakeLauncher(t, func(conn *net.UnixConn) {
		pair, _ := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
		ours := os.NewFile(uintptr(pair[0]), "")
		side, _ := net.FileConn(ours)
		_ = ours.Close()
		agent <- side
		listener, _ := proxies.(*net.TCPListener).File()
		_, _, _ = conn.WriteMsgUnix([]byte{1}, syscall.UnixRights(pair[1], int(listener.Fd())), nil)
		_ = syscall.Close(pair[1])
		_ = listener.Close()
		_, _ = io.Copy(io.Discard, conn)
		hungUp <- true
		_ = conn.Close()
	})

	proxy, _ := url.Parse("http://u:p@proxy.test:8080")
	out := make(chan net.Conn, 1)
	m, err := Start(path, time.Minute)(context.Background(), "", proxy, func(conn net.Conn) { out <- conn })
	if err != nil {
		t.Fatal(err)
	}
	inside := <-agent
	line, _ := bufio.NewReader(inside).ReadString('\n')
	if line != `{"proxy":"http://u:p@proxy.test:8080","seconds":60}`+"\n" {
		t.Error(line)
	}
	_, _ = inside.Write([]byte("x\x00"))
	if got := make([]byte, 2); must(io.ReadFull(m.CDP, got)) != 2 || string(got) != "x\x00" {
		t.Error("CDP does not arrive")
	}
	conn, err := net.Dial("tcp", proxies.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = (<-out).Close()

	select {
	case <-m.Done:
		t.Error("ended by itself")
	default:
	}
	m.Close()
	if !<-hungUp {
		t.Error("the launcher was not told")
	}
	<-m.Done
	if _, err := inside.Read(make([]byte, 1)); err != io.EOF {
		t.Error("the connection to the machine is still open:", err)
	}
}

func must(n int, _ error) int { return n }

func TestStartFails(t *testing.T) {
	proxy, _ := url.Parse("http://proxy.test:8080")
	refuses := fakeLauncher(t, func(conn *net.UnixConn) { _ = conn.Close() })
	if _, err := Start(refuses, time.Minute)(context.Background(), "", proxy, nil); err == nil {
		t.Error("started without a machine")
	}
	hungUp := make(chan bool, 1)
	hangs := fakeLauncher(t, func(conn *net.UnixConn) { _, _ = io.Copy(io.Discard, conn); hungUp <- true })
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := Start(hangs, time.Minute)(ctx, "", proxy, nil); err == nil || errors.Is(err, io.EOF) {
		t.Error("did not give up:", err)
	}
	<-hungUp // So the launcher can destroy what it had started.
}
