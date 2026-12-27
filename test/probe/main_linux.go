// probe takes the agent's place in a virtual machine and looks around as root. It shows what somebody finds who has
// broken out of the browser and taken over the whole machine.
package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"github.com/mdlayher/vsock"
	"golang.org/x/sys/unix"
)

type finding struct {
	Kernel     string   // The id of this start of this kernel.
	Interfaces []string // Network devices, without the loopback.
	Devices    []string // Block devices.
	DiskWrite  string   // What happened when writing to the disk.
	Nested     bool     // Whether it can start machines of its own.
	Ports      []string // Everything that answered over vsock.
	Outside    string   // What happened when connecting to an address outside.
}

func main() {
	defer func() { _ = unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART) }()
	listener, err := vsock.Listen(1024, nil)
	if err != nil {
		return
	}
	host, err := listener.Accept()
	if err != nil {
		return
	}
	_, _ = host.Read(make([]byte, 4096)) // The settings for the agent.
	_ = json.NewEncoder(host).Encode(look())
	_ = host.(*vsock.Conn).CloseWrite()
	time.Sleep(time.Second)
}

func look() (f finding) {
	_ = unix.Mount("proc", "/proc", "proc", 0, "")
	_ = unix.Mount("sysfs", "/sys", "sysfs", 0, "")

	id, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	f.Kernel = strings.TrimSpace(string(id))
	interfaces, _ := net.Interfaces()
	for _, i := range interfaces {
		if i.Flags&net.FlagLoopback == 0 {
			f.Interfaces = append(f.Interfaces, i.Name)
		}
	}
	entries, _ := os.ReadDir("/sys/block")
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "loop") && !strings.HasPrefix(e.Name(), "ram") {
			f.Devices = append(f.Devices, e.Name())
		}
	}
	f.DiskWrite = writeDisk()
	flags, _ := os.ReadFile("/proc/cpuinfo")
	_, noKVM := os.Stat("/dev/kvm")
	f.Nested = strings.Contains(string(flags), " vmx") || strings.Contains(string(flags), " svm") || noKVM == nil

	// The host is 2, this machine is 3, and other machines would have other numbers.
	for _, cid := range []uint32{0, 1, 2, 3, 4, 5, 6, 100} {
		for _, port := range []uint32{1, 22, 53, 80, 443, 1024, 1025, 1026, 5000, 8080} {
			answered := make(chan bool, 1)
			go func() {
				conn, err := vsock.Dial(cid, port, nil)
				if err == nil {
					_ = conn.Close()
				}
				answered <- err == nil
			}()
			select {
			case ok := <-answered:
				if ok {
					f.Ports = append(f.Ports, fmt.Sprintf("%d:%d", cid, port))
				}
			case <-time.After(300 * time.Millisecond):
			}
		}
	}

	conn, err := net.DialTimeout("tcp", "192.0.2.10:80", time.Second)
	f.Outside = fmt.Sprint(err)
	if err == nil {
		_ = conn.Close()
	}
	return f
}

func writeDisk() string {
	disk, err := os.OpenFile("/dev/vda", os.O_WRONLY|unix.O_SYNC, 0)
	if err != nil {
		return err.Error()
	}
	defer func() { _ = disk.Close() }()
	if _, err := disk.Write(make([]byte, 4096)); err != nil {
		return err.Error()
	}
	return "written"
}
