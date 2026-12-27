# API and settings

The gateway listens on `127.0.0.1:8790`. `test/server.mjs` has a small example of the server side.

## Endpoints

| Request                                   | Who         | Reply                                                               |
| ----------------------------------------- | ----------- | ------------------------------------------------------------------- |
| `POST /sessions` `{ id, seconds, proxy }` | Your server | 201 `{ token }`                                                     |
| `DELETE /sessions/:id`                    | Your server | 204                                                                 |
| `GET /connect?token=...`                  | Users       | A WebSocket with the browser's CDP connection. The token works once |

Your server sends `Authorization: Bearer <CLOUD_SECRET>`. `id` is 32 hexadecimal digits that your server picks, and `seconds` is from 1 to 3600. A session that does not start gets `{ "error": ... }`:

| Status | Error             | Why                                                       |
| ------ | ----------------- | --------------------------------------------------------- |
| 401    | `invalid_key`     | The secret is wrong                                       |
| 400    | `invalid_request` | A field is missing or out of range, or the `id` is in use |
| 400    | `invalid_proxy`   | The proxy address cannot be read                          |
| 422    | `proxy_failed`    | The page at `CHECK_URL` did not load through the proxy    |
| 503    | `cloud_busy`      | Every machine is taken, or a browser did not start        |

## Proxy

`http://`, `https://`, `socks5://` or `socks5h://`, then `user:password@` if the proxy needs it, then `host:port`. The port is 80, 443 or from 1024. Write characters such as `@`, `:` or `/` in a name or password as `%40`, `%3A` and `%2F`. With Chromium standing in for the TabKoala browser, a password works for `http` and `https` proxies only.

## What your server answers

The gateway posts to `SYNC_URL` with the same `Authorization` header when a session ends, and every 10 seconds while sessions run:

```json
{ "running": ["<id>"], "ended": [{ "id": "<id>", "used": 42, "bytes": 16271, "reason": "disconnected" }] }
```

Your server answers 200 with the sessions to stop, each with the reason:

```json
{ "stop": { "<id>": "account_blocked" } }
```

The gateway sends an ended session again until it gets a 200. `used` is in seconds. A reason is `disconnected`, `stopped`, `timeout`, `not_connected`, `proxy_lost`, `browser_exited`, `host_stopped`, `invalid_proxy`, `proxy_failed`, `cloud_busy` or one your server gave.

## Settings

`/etc/tabkoala/gateway.env` belongs to the account that installed, and installing again keeps it.

| Setting        | What                                                                                                                                         |
| -------------- | -------------------------------------------------------------------------------------------------------------------------------------------- |
| `CLOUD_SECRET` | Shared by your server and the host. `install.sh` makes it                                                                                    |
| `SYNC_URL`     | Your server. `http://127.0.0.1:8787/v1/cloud/sync` unless you set it                                                                         |
| `CHECK_URL`    | An HTTPS page that every proxy must reach. `https://example.com/` unless you set it. The owner of the page sees the address of the proxy     |
| `PUBLIC_IP`    | The public address of the host, if it is on none of its network interfaces, as on most clouds. Without it, a proxy can lead back to the host |

Run `systemctl restart tabkoala-gateway` as root after a change.

## Size

| Value                  | Default                  | Where                                                       |
| ---------------------- | ------------------------ | ----------------------------------------------------------- |
| `MACHINES`             | 18                       | `tabkoala-launcher@.service` and `tabkoala-gateway.service` |
| `MEMORY_MIB` each      | 2048                     | `tabkoala-launcher@.service`                                |
| `CPUS` each            | 2                        | `tabkoala-launcher@.service`                                |
| `MemoryMax` of the sum | 40 GB                    | `tabkoala.slice`                                            |
| `CPUQuota` of the sum  | 600%, which is 6 threads | `tabkoala.slice`                                            |

Keep `MemoryMax` above `MACHINES` times `MEMORY_MIB`.
