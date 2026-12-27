# TabKoala Cloud

TabKoala Cloud runs browsers on your own Linux server, one virtual machine per session. You connect over CDP, and each browser reaches the internet only through the proxy you give it.

## Status

Early, and not ready for production:

- The TabKoala browser is not released. Debian's Chromium stands in for it.
- There is no public address and no TLS. You reach the gateway over SSH or through a proxy of your own.
- Accounts, API keys and limits live in a separate server that is not part of this repository.
- The virtual machines boot Firecracker's test kernel.

On 2026-12-27, on an older 8 thread Xeon with 62 GB of memory, a browser was usable about 1.9 seconds after the request, and 18 sessions ran at once with about 690 MB each on a light page. 18 is the limit of the default settings, not the most that host can hold. Real sites take much more, so plan 2 GB for each session. `server/test.sh` repeats the measurement.

## Install

You need an x86_64 Ubuntu server with KVM, systemd and cgroup v2, and 5 GB free on `/data` and 2 GB on `/opt`. Build as a normal user. The build installs nothing.

```
git clone https://github.com/TabKoala/tabkoala-cloud
tabkoala-cloud/image/build.sh /data/tabkoala-build
```

Then install and start it, now and at every boot:

```
cd /data/tabkoala-build/release
sudo ./install.sh
sudo ./test.sh
```

`test.sh` checks isolation and leaks and measures capacity. It takes about 10 minutes and ends every running session. `uninstall.sh` removes everything `install.sh` adds, which is listed at the top of `install.sh`.

## Try it

On the installed host, from the account that installed it, with Node.js 20 or later. In an empty directory, run `npm install playwright-core` and save this as `try.mjs`:

```js
import { chromium } from "playwright-core";

const browser = await chromium.connectOverCDP(`ws://127.0.0.1:8790/connect?token=${process.env.TOKEN}`);
const page = await (await browser.newContext()).newPage();

// Chromium, which stands in for the TabKoala browser, asks for the proxy's password over CDP.
const proxy = new URL(process.env.PROXY);
const answer = {
  response: "ProvideCredentials",
  username: decodeURIComponent(proxy.username),
  password: decodeURIComponent(proxy.password),
};
const cdp = await page.context().newCDPSession(page);
cdp.on("Fetch.requestPaused", ({ requestId }) => cdp.send("Fetch.continueRequest", { requestId }).catch(() => {}));
cdp.on("Fetch.authRequired", ({ requestId }) => cdp.send("Fetch.continueWithAuth", { requestId, authChallengeResponse: answer }));
await cdp.send("Fetch.enable", { handleAuthRequests: true });

await page.goto("https://example.com");
console.log(await page.title());
await browser.close(); // The session ends with the connection.
```

Then, with your own proxy:

```sh
export PROXY='http://user:password@proxy.example.com:8080'
secret=$(sed -n 's/^CLOUD_SECRET=//p' /etc/tabkoala/gateway.env)
reply=$(printf '{"id":"%s","seconds":300,"proxy":"%s"}' "$(openssl rand -hex 16)" "$PROXY" |
  curl -sS --data @- -H @<(printf 'Authorization: Bearer %s' "$secret") http://127.0.0.1:8790/sessions)
export TOKEN=$(printf '%s' "$reply" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
[ -n "$TOKEN" ] || echo "$reply"
node try.mjs
```

It prints `Example Domain`. The gateway reports each session to your server. Without one, sessions work, and the gateway logs `sync failed` again and again after the first session.

## More

- [API and settings](docs/api.md): requests, replies, what your server answers, and how to change the limits
- [How sessions are isolated](docs/security.md)
- [Contributing](CONTRIBUTING.md): layout, checks and updating a host without root

## License

[AGPL-3.0](LICENSE). If you run a changed version as a service, its users are entitled to your changes.
