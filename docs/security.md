# How sessions are isolated

Please report a security problem privately: open the Security tab of this repository and choose "Report a vulnerability".

The browser runs without its own sandbox and the user controls it over CDP. A user can therefore read and run everything inside their machine, and the host trusts nothing in it.

## The machine

- Each session is a Firecracker virtual machine, started through its jailer with its own user id and its own root directory in memory.
- The disk is read-only and shared. Everything written during a session stays in the machine's memory and goes away with it.
- Two machines never run on the two threads of one processor core at the same time (core scheduling).
- The host's virtualization features are hidden, so no machine can start machines of its own.
- One CPU and memory limit covers all machines and the gateway together, so they cannot take the whole host. Swap and core dumps are off.

## The network

- The machine has no network device. Its only way out is a vsock port that the host connects to the user's proxy.
- The browser finds the proxy by name without DNS, so an `https` proxy still has its certificate checked.
- Before a session starts, the host loads an HTTPS page through the proxy and checks the certificate. It then keeps using the IP address that passed.
- The host connects only to public addresses, never to its own, and only to ports 80, 443 and from 1024. On most clouds the public address of a host is not on any of its network interfaces, so the gateway cannot find it. Put it in `PUBLIC_IP`, or a proxy address can lead back to the host.

## The processes on the host

| Process  | Runs as                 | Can do                                               |
| -------- | ----------------------- | ---------------------------------------------------- |
| launcher | root, without a network | Start one more machine, or end it. It takes no input |
| gateway  | its own user            | Sessions, tokens, the proxy connection               |

The account that installed can replace the gateway and the disks without root. These two give no root: they give what the gateway's user has, which is the shared secret, the running sessions and their proxies. The scripts are different. `install.sh`, `test.sh` and `uninstall.sh` run as root from a directory that this account can write, so whoever controls the account gets root the next time somebody runs one of them with `sudo`.

## Not covered

- Processor side channels on old hardware.
- The kernel in the machines is Firecracker's test kernel and is not kept up to date.
