// A small stand-in for the server that handles accounts and limits. It has only what a host needs and what the
// tests call: start, show and stop a session, the host's sync, and a main switch.
import { randomBytes } from "node:crypto";
import { once } from "node:events";
import { createServer } from "node:http";

export async function startServer({ hostUrl, secret, keys, seconds }) {
  const sessions = new Map(); // id -> { user, reason }. A reason means that the session has ended.
  const users = new Map(Object.entries(keys).map(([user, key]) => [`Bearer ${key}`, user]));
  let enabled = true;

  const host = (method, path, body) =>
    fetch(hostUrl + path, { method, headers: { authorization: `Bearer ${secret}` }, body: body && JSON.stringify(body) });

  async function start(user, { proxy }) {
    if (!proxy) return [400, { error: "proxy_required" }];
    if (!enabled) return [503, { error: "cloud_disabled" }];
    const running = [...sessions.values()].some((session) => session.user === user && !session.reason);
    if (running) return [429, { error: "concurrency_limit" }];
    const id = randomBytes(16).toString("hex");
    const session = { user };
    sessions.set(id, session);
    const reply = await host("POST", "/sessions", { id, seconds, proxy });
    const { token, error } = await reply.json();
    if (reply.status !== 201) {
      session.reason = error;
      return [reply.status, { error }];
    }
    return [201, { id, seconds, connectUrl: `${hostUrl.replace(/^http/, "ws")}/connect?token=${token}` }];
  }

  // The host reports ended sessions, and learns which running ones to stop.
  function sync({ running, ended }) {
    for (const { id, reason } of ended) {
      const session = sessions.get(id);
      if (session) session.reason ??= reason;
    }
    const stop = {};
    for (const id of running) {
      if (!enabled) stop[id] = "cloud_disabled";
      else if (sessions.get(id)?.reason) stop[id] = "stopped";
    }
    return [200, { stop }];
  }

  async function route(method, path, authorization, body) {
    if (method === "POST" && path === "/v1/cloud/sync") {
      return authorization === `Bearer ${secret}` ? sync(body) : [401, { error: "invalid_key" }];
    }
    const user = users.get(authorization);
    if (!user) return [401, { error: "invalid_key" }];
    if (method === "POST" && path === "/v1/sessions") return start(user, body);
    return one(method, path.slice("/v1/sessions/".length), user);
  }

  // Shows or stops a session of this user.
  async function one(method, id, user) {
    const session = sessions.get(id);
    if (session?.user !== user) return [404, { error: "not_found" }];
    if (method === "DELETE") {
      session.reason ??= "stopped";
      await host("DELETE", `/sessions/${id}`);
      return [204];
    }
    return [200, session.reason ? { id, status: "ended", reason: session.reason } : { id, status: "running" }];
  }

  const server = createServer(async (request, reply) => {
    try {
      let text = "";
      for await (const chunk of request) text += chunk;
      const [status, body] = await route(request.method, request.url, request.headers.authorization, text && JSON.parse(text));
      reply.writeHead(status, { "content-type": "application/json" }).end(body && JSON.stringify(body));
    } catch (error) {
      console.error(error);
      reply.writeHead(500).end();
    }
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  return {
    url: `http://127.0.0.1:${server.address().port}`,
    turnOff: () => {
      enabled = false;
    },
    close: () => {
      server.close();
      server.closeAllConnections();
    },
  };
}
