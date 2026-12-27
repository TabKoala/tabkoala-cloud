# Contributing

## Layout

| Path            | What                                                                                                               |
| --------------- | ------------------------------------------------------------------------------------------------------------------ |
| `main_linux.go` | The program `tabkoala-cloud`: gateway and launcher on the host, and the agent as the first process of each machine |
| `gateway`       | Sessions, and the only way out through the user's proxy                                                            |
| `vm`            | The launcher, the agent inside a machine, and the client the gateway uses                                          |
| `image`         | Builds the programs, the kernel and the disks                                                                      |
| `server`        | Scripts and systemd units for the host                                                                             |
| `test`          | Test programs. None of them is part of `tabkoala-cloud`                                                            |

## Checks

```
prek run --all-files   # format and lint, with prek 0.6.2
./check.sh             # needs Go, Node.js and Google Chrome or Chromium
```

`check.sh` runs the browser directly, without a virtual machine, so it shows how sessions behave and proves nothing about isolation. That is what `server/test.sh` is for, on a host with KVM.

To update an installed host without root, replace a file by renaming a new one over it, so nothing reads half a file:

| What                 | File                                          | Takes effect                  |
| -------------------- | --------------------------------------------- | ----------------------------- |
| Gateway              | `/data/tabkoala-cloud/gateway/tabkoala-cloud` | At once. Running sessions end |
| Disk of the machines | `/data/tabkoala-cloud/browser.squashfs`       | From the next session         |

Root is needed again when the launcher, the jailer, Firecracker or the kernel change.

## Code

- Read the code around your change first, and write like it.
- Make the smallest change that fixes the cause. No option, layer or helper that nothing needs yet.
- A short function with one caller belongs in its caller.
- Check input where it comes in: from users, files and the network. Do not check again what the code has already made sure of.
- Let an error reach whoever can act on it. Never catch one only to log it, or to go on as if nothing happened.
- A comment gives a reason, a limit, or a trap in someone else's software. If it says what the next line does, delete it. It says how things are now: what was before is in Git.
- A public function gets a sentence on what it gives the caller.
- A new dependency needs its reason in the commit message.
- A bug fix comes with a test that fails without it.

## Text

Plain words and short sentences. Say what something does, then what it does not do yet. A number comes with its date and a way to repeat it. An error message says what happened and what to do next.

## Commits

`area: what changed`, for example `gateway: refuse our own address without netlink`. The area is a directory or a part. At most 72 characters and no period, then an empty line and why, if the change does not show it. One thing per commit, and the checks pass after each one.

You may use AI tools. You answer for every line: you can explain it, and you have run it.
