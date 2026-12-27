// standin stands in for the TabKoala browser, which is not released yet, in the machine's disk. It starts Chromium,
// which refuses a proxy address with a user name, so it removes that first. Whoever drives the browser then answers
// the proxy's request for the password through CDP.
package main

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"syscall"
)

const chromium = "/usr/lib/chromium/chromium"

func main() {
	args := append([]string{chromium}, os.Args[1:]...)
	for i, arg := range args {
		if text, found := strings.CutPrefix(arg, "--proxy-server="); found {
			if proxy, err := url.Parse(text); err == nil {
				proxy.User = nil
				args[i] = "--proxy-server=" + proxy.String()
			}
		}
	}
	fmt.Fprintln(os.Stderr, syscall.Exec(chromium, args, os.Environ()))
	os.Exit(1)
}
