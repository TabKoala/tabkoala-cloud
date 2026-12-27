// tabkoala-cloud is the one program of the cloud: the gateway and the launcher on the host, and the agent as the first
// process of each virtual machine.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/TabKoala/tabkoala-cloud/gateway"
	"github.com/TabKoala/tabkoala-cloud/vm"
)

func main() {
	if os.Getpid() == 1 {
		vm.Agent()
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	var err error
	command := ""
	if len(os.Args) > 1 {
		command = os.Args[1]
	}
	switch command {
	case "gateway":
		err = runGateway(ctx)
	case "launcher":
		err = (&vm.Launcher{
			Socket: os.Getenv("LAUNCHER"), Bin: os.Getenv("BIN"), Disk: os.Getenv("DISK"), Jail: os.Getenv("JAIL"),
			Machines: number("MACHINES"), MemoryMiB: number("MEMORY_MIB"), CPUs: number("CPUS"), OpenIn: time.Duration(number("OPEN_SECONDS")) * time.Second,
		}).Run(ctx)
	case "jail": // Only used by the launcher.
		err = vm.Jail(os.Args[2:])
	default:
		err = errors.New("usage: tabkoala-cloud gateway | launcher")
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func number(name string) int {
	value, err := strconv.Atoi(os.Getenv(name))
	if err != nil || value < 1 {
		fmt.Fprintln(os.Stderr, name, "must be a number above 0")
		os.Exit(2)
	}
	return value
}

func runGateway(ctx context.Context) error {
	var public []netip.Addr
	for _, text := range strings.Fields(os.Getenv("PUBLIC_IP")) {
		ip, err := netip.ParseAddr(text)
		if err != nil {
			return fmt.Errorf("PUBLIC_IP: %w", err)
		}
		public = append(public, ip)
	}
	g, err := gateway.New(gateway.Config{
		PublicIPs: public,
		Secret:    os.Getenv("CLOUD_SECRET"), SyncURL: os.Getenv("SYNC_URL"), CheckURL: os.Getenv("CHECK_URL"), MaxSessions: number("MACHINES"),
	}, vm.Start(os.Getenv("LAUNCHER"), gateway.MaxSeconds*time.Second+time.Minute))
	if err != nil {
		return err
	}
	defer g.Close()
	listener, err := net.Listen("tcp", os.Getenv("LISTEN"))
	if err != nil {
		return err
	}
	server := &http.Server{Handler: g, ReadHeaderTimeout: 10 * time.Second}
	defer func() { _ = server.Close() }()
	go func() { <-ctx.Done(); _ = listener.Close() }()
	slog.Info("gateway ready")
	return server.Serve(listener)
}
