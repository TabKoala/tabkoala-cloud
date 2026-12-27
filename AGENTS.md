# AGENTS.md

[CONTRIBUTING.md](CONTRIBUTING.md) has the layout, the checks, and the rules for code, text and commits. They hold for agents too.

## Commands

- `prek run --all-files`: format and lint, with prek 0.6.2. The first run downloads the tools.
- `./check.sh`: tests in about a minute. Needs Go, Node.js and Google Chrome or Chromium, which it runs headless.
- `sudo ./test.sh`: isolation, leaks and capacity, about 10 minutes, from the directory that `image/build.sh` fills. Needs root, KVM and an installed host, and it stops the running sessions.

## Traps

- A machine must never get a network device. That alone keeps a browser from going around its proxy.
- `check.sh` runs the browser without a virtual machine, so it proves nothing about isolation.
- Read `docs/security.md` before a change to the launcher, the proxy code or the machine files.
- On an installed host, replace the gateway or a disk by renaming a new file over it. A copy in place is read half done.
- A new gateway may need a new unit file, and only `install.sh` puts that in place.
