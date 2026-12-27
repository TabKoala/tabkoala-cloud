// Runs real sessions: the host, a small stand-in for the server, Google Chrome and Playwright.
// Usage: node e2e.mjs DEVHOST_BINARY EMPTY_DIRECTORY. BROWSER is the browser to use.
import assert from "node:assert/strict";
import { spawn, spawnSync } from "node:child_process";
import { randomBytes } from "node:crypto";
import { once } from "node:events";
import { createWriteStream, readFileSync } from "node:fs";
import { createServer } from "node:http";
import { connect, createServer as createTcpServer } from "node:net";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { setTimeout as sleep } from "node:timers/promises";
import { chromium } from "playwright-core";
import { startServer } from "./server.mjs";

const [devhost, dir] = process.argv.slice(2);
const SESSION_SECONDS = 40; // Long enough for the other scenarios on a busy machine.
const secret = randomBytes(32).toString("hex");
const login = { username: "proxy-user", password: `password-${randomBytes(8).toString("hex")}` };
const secrets = [secret, login.password];
const keys = Object.fromEntries(
  ["browse", "timeout", "proxy", "refuse", "switch"].map((name) => [name, `tk_${randomBytes(24).toString("hex")}`]),
);
secrets.push(...Object.values(keys));

const freePort = async () => {
  const probe = createTcpServer().listen(0, "127.0.0.1");
  await once(probe, "listening");
  const { port } = probe.address();
  probe.close();
  return port;
};
const hostPort = await freePort();
let server;

const children = [];
function run(name, file, args, options) {
  // In its own process group, so its browsers end with it.
  const child = spawn(file, args, { ...options, detached: true, stdio: ["ignore", "pipe", "pipe"] });
  const log = createWriteStream(join(dir, `${name}.log`));
  child.stdout.pipe(log, { end: false });
  child.stderr.pipe(log, { end: false });
  children.push(child);
  return child;
}
async function stop(child, signal) {
  if (child.exitCode !== null || child.signalCode !== null) return;
  const exit = once(child, "exit");
  process.kill(-child.pid, signal);
  await exit;
}

async function setUp() {
  server = await startServer({ hostUrl: `http://127.0.0.1:${hostPort}`, secret, keys, seconds: SESSION_SECONDS });
  const host = run("host", devhost, [], {
    env: {
      ...process.env,
      TMPDIR: dir,
      LISTEN: `127.0.0.1:${hostPort}`,
      CLOUD_SECRET: secret,
      SYNC_URL: `${server.url}/v1/cloud/sync`,
    },
  });
  const [line] = await once(createInterface({ input: host.stdout }), "line");
  return { host, check: JSON.parse(line).check.split(":") };
}

// An HTTP proxy that knows two sites and nothing else, so no request leaves this machine.
async function startProxy(check, credentials) {
  const want = credentials && `Basic ${Buffer.from(`${credentials.username}:${credentials.password}`).toString("base64")}`;
  const allowed = (request) => !want || request.headers["proxy-authorization"] === want;
  const sockets = new Set();
  const seen = [];
  const server = createServer((request, reply) => {
    if (!allowed(request)) return reply.writeHead(407, { "proxy-authenticate": 'Basic realm="proxy"' }).end();
    seen.push(request.url);
    if (new URL(request.url).host !== "site.test") return reply.writeHead(502).end();
    reply.writeHead(200, { "content-type": "text/html" }).end("<title>Through the proxy</title>");
  });
  server.on("connect", (request, socket) => {
    socket.on("error", () => {});
    if (!allowed(request))
      return socket.end(
        'HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm="proxy"\r\nContent-Length: 0\r\n\r\n',
      );
    seen.push(request.url);
    if (request.url !== "example.com:443") return socket.end("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n");
    const site = connect(Number(check[1]), check[0], () => socket.write("HTTP/1.1 200 OK\r\n\r\n"));
    site.on("error", () => socket.destroy());
    site.pipe(socket).pipe(site);
  });
  server.on("connection", (socket) => sockets.add(socket).size && socket.on("close", () => sockets.delete(socket)));
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  const { port } = server.address();
  const user = credentials ? `${credentials.username}:${credentials.password}@` : "";
  // This name does not exist, so it only works when the browser does not look it up itself.
  return {
    url: `http://${user}proxy.test:${port}`,
    seen,
    kill: () => {
      server.close();
      for (const socket of sockets) socket.destroy();
    },
  };
}

async function call(name, method, path, body) {
  const reply = await fetch(server.url + path, {
    method,
    headers: { authorization: `Bearer ${keys[name]}` },
    body: body && JSON.stringify(body),
  });
  const text = await reply.text();
  return { status: reply.status, ...(text && JSON.parse(text)) };
}
async function start(name, proxy) {
  const session = await call(name, "POST", "/v1/sessions", { proxy });
  assert.equal(session.status, 201, JSON.stringify(session));
  secrets.push(new URL(session.connectUrl).searchParams.get("token"));
  return session;
}
async function open(session) {
  const browser = await chromium.connectOverCDP(session.connectUrl);
  return { browser, gone: once(browser, "disconnected") };
}
async function ended(name, id, reason) {
  for (const end = Date.now() + 15_000; ; await sleep(200)) {
    const session = await call(name, "GET", `/v1/sessions/${id}`);
    if (session.status === "ended") return assert.equal(session.reason, reason);
    assert.ok(Date.now() < end, `the session did not end: ${reason}`);
  }
}

const scenarios = {
  async browse({ proxy }) {
    const session = await start("browse", proxy.url);
    assert.ok(!session.connectUrl.includes(keys.browse));
    const { browser } = await open(session);
    const context = await browser.newContext({ ignoreHTTPSErrors: true });
    const page = await context.newPage();
    // Only for Chrome: the TabKoala browser gets the password with the proxy and answers by itself.
    const cdp = await context.newCDPSession(page);
    cdp.on("Fetch.requestPaused", ({ requestId }) => cdp.send("Fetch.continueRequest", { requestId }).catch(() => {}));
    cdp.on("Fetch.authRequired", ({ requestId, authChallenge }) => {
      assert.equal(authChallenge.source, "Proxy");
      cdp
        .send("Fetch.continueWithAuth", { requestId, authChallengeResponse: { response: "ProvideCredentials", ...login } })
        .catch(() => {});
    });
    await cdp.send("Fetch.enable", { handleAuthRequests: true });
    await page.goto("http://site.test/");
    assert.equal(await page.title(), "Through the proxy");
    await page.goto("https://example.com/");
    assert.equal(await page.textContent("body"), "secure page");
    assert.ok(proxy.seen.includes("http://site.test/") && proxy.seen.includes("example.com:443"));

    const second = await call("browse", "POST", "/v1/sessions", { proxy: proxy.url });
    assert.deepEqual(second, { status: 429, error: "concurrency_limit" });
    await assert.rejects(chromium.connectOverCDP(session.connectUrl), /403/);
    await browser.close();
    await ended("browse", session.id, "disconnected");

    const again = await start("browse", proxy.url);
    const { gone } = await open(again);
    assert.equal((await call("browse", "DELETE", `/v1/sessions/${again.id}`)).status, 204);
    await gone;
    await ended("browse", again.id, "stopped");
  },

  async timeout({ proxy }) {
    const session = await start("timeout", proxy.url);
    const begin = Date.now();
    await (await open(session)).gone;
    const seconds = (Date.now() - begin) / 1000;
    assert.ok(seconds > SESSION_SECONDS - 2 && seconds < SESSION_SECONDS + 10, `ended after ${seconds} seconds`);
    await ended("timeout", session.id, "timeout");
  },

  async proxy({ check }) {
    const own = await startProxy(check);
    const session = await start("proxy", own.url);
    const { browser, gone } = await open(session);
    const page = await browser.newPage();
    await page.goto("http://site.test/");
    own.kill();
    // Nothing else is reachable any more, and the session ends when that stays so.
    for (const end = Date.now() + 10_000; browser.isConnected() && Date.now() < end; await sleep(300)) {
      await assert.rejects(page.goto("http://site.test/?again"));
    }
    await gone;
    await ended("proxy", session.id, "proxy_lost");
  },

  async refuse({ proxy }) {
    assert.deepEqual(await call("refuse", "POST", "/v1/sessions", {}), { status: 400, error: "proxy_required" });
    assert.deepEqual(await call("refuse", "POST", "/v1/sessions", { proxy: "direct://" }), {
      status: 400,
      error: "invalid_proxy",
    });
    const wrong = proxy.url.replace(login.password, "wrong");
    assert.deepEqual(await call("refuse", "POST", "/v1/sessions", { proxy: wrong }), { status: 422, error: "proxy_failed" });
    const mail = createTcpServer((socket) => socket.on("error", () => {}).write("220 mail.example.com ESMTP\r\n")).listen(
      0,
      "127.0.0.1",
    );
    await once(mail, "listening");
    assert.deepEqual(await call("refuse", "POST", "/v1/sessions", { proxy: `http://proxy.test:${mail.address().port}` }), {
      status: 422,
      error: "proxy_failed",
    });
    mail.close();
  },
};

// Also catches a browser that lost its parent.
const browsers = () => spawnSync("pgrep", ["-f", "--", join(dir, "session-")], { encoding: "utf8" }).stdout.trim();

let failed = false;
try {
  const { host, check } = await setUp();
  const proxy = await startProxy(check, login);
  const results = await Promise.allSettled(
    Object.entries(scenarios).map(async ([name, scenario]) => {
      await scenario({ proxy, check });
      console.log(`${name} ok`);
    }),
  );
  for (const { reason } of results) if (reason) console.error(reason);
  assert.ok(results.every((r) => r.status === "fulfilled"));
  assert.equal(browsers(), "", "browsers are left");

  // The main switch reaches a running session through the host's sync.
  const session = await start("switch", proxy.url);
  const { gone } = await open(session);
  server.turnOff();
  await gone;
  await ended("switch", session.id, "cloud_disabled");
  assert.deepEqual(await call("switch", "POST", "/v1/sessions", { proxy: proxy.url }), { status: 503, error: "cloud_disabled" });
  console.log("switch ok");

  await stop(host, "SIGTERM");
  assert.equal(host.exitCode, 0);
  assert.equal(browsers(), "", "browsers are left");
  proxy.kill();
} catch (error) {
  failed = true;
  console.error(error);
} finally {
  for (const child of children) await stop(child, "SIGTERM");
  server?.close();
}

const log = readFileSync(join(dir, "host.log"), "utf8");
if (failed) console.error(`--- host.log\n${log.slice(-3000)}`);
for (const value of secrets) {
  if (log.includes(value)) {
    failed = true;
    console.error("host.log contains a secret");
  }
}
process.exit(failed ? 1 : 0);
