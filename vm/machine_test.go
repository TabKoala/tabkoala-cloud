package vm

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestMachineHasNoNetworkAndNoWritableDisk(t *testing.T) {
	for _, arch := range []string{"amd64", "arm64"} {
		files := machineFiles(arch, 2, 2048)
		config := files["config.json"]
		allowed := map[string]bool{"boot-source": true, "drives": true, "machine-config": true, "vsock": true, "entropy": true, "cpu-config": true}
		for name := range config {
			if !allowed[name] {
				t.Error(arch, "has", name)
			}
		}
		for _, drive := range config["drives"].([]object) {
			if drive["is_read_only"] != true {
				t.Error(arch, "can write to its disk")
			}
		}
		if (arch == "amd64") != (files["cpu.json"] != nil) {
			t.Error(arch, "CPU settings", files["cpu.json"])
		}
	}
	text, _ := json.Marshal(machineFiles("amd64", 2, 2048)["cpu.json"])
	for _, bitmap := range []string{"0b" + strings.Repeat("x", 26) + "0xxxxx", "0b" + strings.Repeat("x", 29) + "0xx"} {
		if !strings.Contains(string(text), `"`+bitmap+`"`) {
			t.Error("missing", bitmap, "in", string(text))
		}
	}
}
