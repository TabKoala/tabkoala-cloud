package vm

import "strings"

type object = map[string]any

// machineFiles returns the files for Firecracker. There is no network interface in them, and there must never be one:
// that is what keeps a browser from going around its proxy.
func machineFiles(arch string, cpus, memoryMiB int) map[string]object {
	config := object{
		"boot-source": object{
			"kernel_image_path": "vmlinux",
			// No serial console, so a machine cannot write to the host's log.
			"boot_args": "init=/init quiet loglevel=0 8250.nr_uarts=0 reboot=k panic=1 random.trust_cpu=on",
		},
		"drives": []object{{
			"drive_id": "rootfs", "path_on_host": "rootfs.squashfs", "is_root_device": true, "is_read_only": true,
		}},
		"machine-config": object{"vcpu_count": cpus, "mem_size_mib": memoryMiB},
		"vsock":          object{"guest_cid": 3, "uds_path": "v.sock"},
		"entropy":        object{},
	}
	files := map[string]object{"config.json": config}
	if arch == "amd64" {
		// Hides VMX and SVM. The host may allow nested machines, and a guest must not use them.
		config["cpu-config"] = "cpu.json"
		hide := func(leaf, register string, bit int) object {
			bitmap := "0b" + strings.Repeat("x", 31-bit) + "0" + strings.Repeat("x", bit)
			return object{"leaf": leaf, "subleaf": "0x0", "flags": 0, "modifiers": []object{{"register": register, "bitmap": bitmap}}}
		}
		files["cpu.json"] = object{"cpuid_modifiers": []object{hide("0x1", "ecx", 5), hide("0x80000001", "ecx", 2)}}
	}
	return files
}
