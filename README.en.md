# IntraRelay

**Give your team one approved temporary gateway port for testing and troubleshooting internal websites, admin pages, and APIs, without requesting a separate port for every service.**

**English** · [简体中文](README.md)

**Navigation:** [When to use it](#when-to-use-it) · [Quick start](#quick-start) · [Deployment and configuration](#deployment-and-configuration) · [Browser access and troubleshooting](#browser-access-and-troubleshooting) · [Calling the API directly](#calling-the-api-directly) · [Chained gateways](#chained-gateways) · [Data file](#data-file) · [Security and compatibility limits](#security-and-compatibility-limits) · [Build and test](#build-and-test)

## When to use it

Your servers are on a private network. During setup, new services come online one at a time, and each service the team needs to reach can mean another port approval request. Some admin pages are needed only for installation, configuration, or troubleshooting, but the team still needs access before launch.

1. **During setup and testing:** Run IntraRelay on an internal server that can reach the target services. Get one temporary gateway port approved and restrict access to authorized testing and operations staff. Add new sites as proxy targets without opening each backend port for temporary access.
2. **After testing:** Close the temporary gateway entry point. Submit a single request for the ports needed in production and keep setup-only admin ports on the private network.

For example, an internal site listens on `3000` and its API on `9000`. Testers use only the approved gateway port, `8080`. IntraRelay forwards page and API requests to the corresponding service, without giving testers direct access to `3000` or `9000`.

> [!IMPORTANT]
> The gateway server must already be able to reach the targets. Get approval for both the temporary gateway and the services it will expose under your organization's network security policy. IntraRelay does not open firewall ports or replace access approvals. Test with a real application before relying on it.

## Quick start

The repository does not include prebuilt binaries. Build one for your platform first (see [Build and test](#build-and-test)), then start it. This example uses Linux x86-64 (amd64):

```bash
chmod +x intra-relay-linux-amd64
export GATEWAY_ADMIN_TOKEN='replace-with-a-strong-random-key-of-at-least-24-characters'
./intra-relay-linux-amd64 --listen 127.0.0.1:8080
```

1. On the gateway machine, open `http://127.0.0.1:8080/` and sign in with the admin key.
2. Click **New proxy** and enter a target the gateway can reach, such as `http://127.0.0.1:3000`. Loopback here means **the gateway machine**, not the visitor's computer.
3. Click **Create and open site**. Later, select an app and click **Open site**; the app ID can be copied from the detail panel.

![Gateway sign-in page: admin key field and enter button](docs/screenshots/gateway-login.png)

*The real sign-in page, with the test deployment warning hidden.*

<details>
<summary>Show the "New proxy" form</summary>

![New proxy form: app name and target address, with auto-discovery and compatibility mode](docs/screenshots/gateway-create-app.png)

*Sample target addresses only show how to fill the form.*

</details>

That is the local trial. For remote access, forward the port over SSH; for production, configure [HTTPS and a separate admin listener](#deployment-and-configuration) first. If the port is taken, pick another free one.

The admin console supports Simplified Chinese and English. Use the language button in the top-right corner at any time. Switching keeps the current selection and unsaved input, and the choice is saved in this browser for later visits. A first visit follows the browser language and falls back to Simplified Chinese.

### Verify the standalone API port

Start the [example services](examples/mock_services.py) with Python 3 on the gateway machine:

```bash
python3 examples/mock_services.py
```

The script listens on loopback only: the page on `127.0.0.1:3000`, the API on `127.0.0.1:9000`. Create a proxy with only `http://127.0.0.1:3000` and keep the default **Auto-discovery** and **Compatibility mode**. Click **Call standalone backend API** on the page: the response should contain `独立 API 调用成功！`, and the request in the browser Network panel should go to the gateway rather than `:9000` directly.

## Deployment and configuration

### HTTPS and a separate admin listener

```bash
./intra-relay-linux-amd64 --listen :8080 \
  --admin-addr 127.0.0.1:9908 \
  --tls-cert ./gateway.crt --tls-key ./gateway.key \
  --data ./gateway-data.json
```

```mermaid
flowchart LR
    browser["Browser"]
    subgraph instance["One gateway process"]
        admin["Admin listener: 9908"]
        proxy["Proxy listener: 8080"]
    end
    upstream["Trusted internal service"]
    browser -->|"Sign in, manage config"| admin
    browser -->|"Browse sites and APIs"| proxy
    proxy -->|"Forward after target checks"| upstream
```

| Entry point | What it serves |
| --- | --- |
| `--admin-addr` (e.g. `127.0.0.1:9908`) | Admin console and admin API; does not proxy sites |
| `--listen` (e.g. `:8080`) | `/p/{id}/…` proxying and application-path rescue; no admin console or admin API |
| `--admin-addr` omitted, or equal to `--listen` | One listener serves both; use only in a controlled environment |

**In split mode, the browser must use the same scheme and host name with different ports.** Cookies match by host name, not port. **Open site** keeps the current host and scheme and uses the fixed port from `--listen`. Over SSH, forward both ports to the same local host name and keep the proxy port number. If a reverse proxy rewrites the public port, the console does not detect it. The certificate must cover the host name the browser uses; with TLS enabled, both listeners share one certificate.

### Command-line flags

| Flag | Default | Purpose |
| --- | --- | --- |
| `--listen` | `:8080` | Proxy listener; also serves the admin console when not split |
| `--admin-addr` | empty | Separate admin listener; bind to loopback or a controlled network |
| `--data` | `./gateway-data.json` | JSON file for apps and rules; relative paths resolve from the working directory |
| `--allow-cidrs` | default ranges below | Target IP ranges the gateway may dial, comma separated; replaces the default list |
| `--tls-cert`, `--tls-key` | empty | PEM paths for the certificate and key; set both or use HTTP |

Default ranges: `127.0.0.0/8`, `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `::1/128`, `fc00::/7`. The gateway checks the resolved addresses and the address it actually dials. Do not open the list to the whole internet.

### Admin key and `.env`

The program reads `.env` from the **working directory**, not from the binary's directory. For example, create it where you start the program:

```dotenv
GATEWAY_ADMIN_TOKEN=replace-with-a-strong-random-key-of-at-least-24-characters
```

- Existing environment variables win. If the final value is empty, the gateway generates a temporary key for this run and prints it to the startup log; production should set a stable strong random key and restrict access to the log.
- One `KEY=VALUE` per line. Whole-line `#` comments and an `export ` prefix are supported. An unquoted value may end with a comment that starts with whitespace plus `#`; a fully single-quoted value is kept literally; double-quoted values support `\n`, `\r`, `\t` and similar escapes. **Put comments on their own line after a quoted value**, not after the closing quote.
- A missing file is not an error. Lines that are not `KEY=VALUE` or that have an invalid key are skipped. The success log lists variable names only. On Linux, use `chmod 600 .env`; on Windows, restrict read access with file ACLs.

### Run as a service

For a temporary background run, use `nohup` (it does not start at boot):

```bash
nohup ./intra-relay-linux-amd64 --listen 127.0.0.1:8080 >intra-relay.log 2>&1 &
echo "$!"
```

Record the process ID, check it with `ps -p <PID>`, then `kill <PID>`. Avoid stopping by process name, especially when several gateways run on one machine.

For long-running use, create `/etc/systemd/system/intra-relay.service`. This example reads the key from `/opt/intra-relay/.env`; adjust certificate paths and service account permissions for your deployment:

```ini
[Unit]
Description=IntraRelay
After=network.target

[Service]
WorkingDirectory=/opt/intra-relay
ExecStart=/opt/intra-relay/intra-relay-linux-amd64 --listen :8080 --admin-addr 127.0.0.1:9908 --tls-cert /opt/intra-relay/gateway.crt --tls-key /opt/intra-relay/gateway.key
Restart=on-failure

[Install]
WantedBy=multi-user.target
```

```bash
systemctl daemon-reload
systemctl enable --now intra-relay
systemctl status intra-relay
journalctl -u intra-relay -f
```

Do not point systemd's `EnvironmentFile=` at a gateway `.env` that uses `export `; the two parsers do not share the same syntax.

## Browser access and troubleshooting

Start with the app's **Diagnostics** tab to see the failing address, then confirm the original URL in the browser `F12` → Network panel. Each app keeps the latest 200 diagnostic records; they are lost on restart.

![Admin console: proxy app list on the left, selected app and rule entry on the right](docs/screenshots/gateway-dashboard.png)

*The real IntraRelay console, using a local sample configuration.*

| Symptom | How to fix it |
| --- | --- |
| A page calls a full address such as `http://api.internal:9000/users`, but that service must go through the gateway | Add an **origin mapping**. Put `http://api.internal:9000` in `from` and the address the gateway can reach in `to`. The origin has no path, trailing slash or query string. |
| `/api/users` should be handled by another service | Add a **path mapping** with `from` set to `/api`. A target without a base path keeps `/api/users`; a target of `http://10.0.0.2:9000/v1` forwards it as `/v1/users`. Matching is by path segment, and the longest prefix wins. |
| Blank page, 404 on root-relative assets, or missing styles | For a trusted app, make sure compatibility mode is on, then reopen or force-reload. |
| An origin mapping is configured but hard-coded URLs in bundled JS still escape | Try the origin rule's **Advanced fix** as a last resort. It only replaces explicitly configured origin strings and may break scripts or integrity checks (SRI). |
| An SPA opens but history routing fails | Enable History routing and make sure the adaptation script runs; enable compatibility mode if CSP blocks it on a trusted app. Hash routes (`/#/…`) usually do not need History mode. |
| An upstream HTTPS certificate error | Fix the upstream certificate first. Only in a trusted test environment should you temporarily enable **skip certificate verification** per app; avoid it while cascade admin keys are forwarded. |

Reload the business page after changing rules. The target can be changed under **Settings**; `/p/{id}/` and existing rules stay the same, but re-check that the rules still apply.

### History refresh and root-path forwarding

```mermaid
sequenceDiagram
    participant B as Browser
    participant G as Gateway proxy entry
    participant U as Business upstream
    B->>G: Refresh a business path, URL carries __gw_route
    G-->>B: 307 to the proxy path of the owning app
    B->>G: Request the proxy path, browser sends business cookies
    G->>U: Forward the business request without __gw_route
    U-->>G: Return the business page
    G-->>B: Return the rewritten page, script restores the history URL
```

- History mode keeps the path the app needs and adds `__gw_route` to the query string to identify the app. A refresh first jumps to the matching `/p/{id}/…` proxy path so the browser sends that path's business cookies, and a script then restores the app URL. The upstream never receives the reserved parameter, but app code reading `location.search` can see it.
- After opening a History-mode app, you can type `/admin` in place of `/list` in the same tab without copying `__gw_route`. This requires a valid session and tab session storage; if storage is disabled, keep the existing `__gw_route`. The gateway prefers the URL marker or a `Referer` that clearly identifies the app; it never guesses from another tab. In a fresh tab with no app context and no URL marker, start at `/p/{id}/`.
- With a combined listener, ordinary `/` plus the admin API and admin asset paths belong to the console. If business history paths collide with console paths, use a separate proxy port.

## Calling the API directly

Send requests to `/p/{app ID}/business-path` without signing in to the console first. **In a split deployment, use the proxy port from `--listen`.**

| Header | Content |
| --- | --- |
| `X-Gateway-Proxy-Token` | The gateway's `GATEWAY_ADMIN_TOKEN`. The gateway consumes this layer's key and never sends it upstream. |
| `Authorization` | The business's own credentials; omit it when not needed. The gateway forwards it unchanged. |

```bash
curl 'https://gateway.example:8443/p/1111111111111111/api/users?page=1' \
  --header "X-Gateway-Proxy-Token: ${GATEWAY_ADMIN_TOKEN}" \
  --header "Authorization: Bearer ${BUSINESS_TOKEN}"
```

For POST and other methods, set `--request`, `Content-Type` and the body as the business API requires. Without a path mapping, the gateway appends the business path to the app's configured target base path; query parameters already on the target are merged with the request's.

PowerShell example:

```powershell
$headers = @{
  'X-Gateway-Proxy-Token' = $env:GATEWAY_ADMIN_TOKEN
  'Authorization' = "Bearer $env:BUSINESS_TOKEN"
}
Invoke-RestMethod -Method Get -Headers $headers -MaximumRedirection 0 `
  -Uri 'https://gateway.example:8443/p/1111111111111111/api/users?page=1'
```

In Postman, import the curl example with **Import → Raw text**, or set both headers under **Headers**. An existing browser login cookie still works for proxied access; clients that need to reuse business cookies should use cookies returned by the gateway or a cookie jar, not the original site's unrewritten cookies.

> [!WARNING]
> `X-Gateway-Proxy-Token` is the admin key, and signing out of the browser does not revoke it. Give it only to trusted clients, prefer HTTPS, and do not follow unchecked redirects automatically, or the custom key header can leak to another host.

## Chained gateways

```mermaid
flowchart LR
    client["Browser or API client"] --> a["Gateway A"]
    a -->|"Cascade app on A"| b["Gateway B"]
    b -->|"Business app on B"| upstream["Business service"]
```

Each layer authenticates separately, and the URL uses the app ID of each layer in order:

```text
/p/{app ID on A that points at B}/p/{business app ID on B}/business-path
```

### Browser login and direct API access

| Scenario | What A's app points at | Authentication |
| --- | --- | --- |
| Use B's console through A and open B's apps from it | B's **combined listener**; enable compatibility mode for this app on A | Sign in to A, then B, in the browser. |
| Call business APIs under B through A only | B's proxy listener; if B is split, do **not** use B's admin port | Numbered key headers, or existing valid proxy sessions at each layer. |

If B splits admin and proxy, visit B's console and proxy ports separately. Do not use an admin-only B port as a business cascade target.

### Passing API keys layer by layer

1. On every gateway that should **keep forwarding keys**, tick **Target is a trusted downstream gateway; allow forwarding cascade auth keys** for the app that points directly at the next layer. The last layer does not need it. Changing the target address clears this trust, so confirm it again.
2. Copy the `/p/…` proxy URL from the Network panel, or assemble it from the app IDs of each layer. When calling an API from a different origin than the target site, the actual URL may contain `/_o/{unpadded base64url of the origin}/…`; the origin must match that app's auto-discovery or manual mapping rules, and the actual dial target must pass the CIDR checks.
3. The base header goes to the outermost layer, `-1` to the second, `-2` to the third, and so on, up to 8 layers. Numbers must be consecutive: no duplicates, no gaps, not in a trailer, and not declared as `Connection` hop-by-hop headers.

```bash
curl 'https://gateway.example:8443/p/1111111111111111/p/2222222222222222/api/users' \
  --header "X-Gateway-Proxy-Token: ${OUTER_GATEWAY_TOKEN}" \
  --header "X-Gateway-Proxy-Token-1: ${INNER_GATEWAY_TOKEN}"
```

The gateway shifts the remaining key numbers forward only when the request goes directly to a trusted app target's downstream `/p/{id}` path; manual path mappings, origin mappings and auto-discovered targets never receive numbered keys. A layer with a valid proxy cookie may omit its base header, but later numbers still follow the layer order.

- Run the same version at every layer so mount prefixes, cookies and redirects are rewritten consistently. A request that returns to a gateway it already visited, or exceeds the hop limit, gets `508`.
- Outer layers can see downstream keys. Trust only gateways you have verified, use HTTPS with certificate verification, and still restrict network access to downstream ports with ACLs.
- Debug layer by layer: `400` means a malformed request such as bad numbering, `401` this layer's authentication, `403` the trust switch, a mapping or the allowed target range, `429` rate limiting, and `502` an upstream connection or response problem. Inner layers rate-limit by TCP source IP, which through a cascade is usually the previous gateway.

## Data file

The default is `./gateway-data.json`, configurable with `--data`. It is read at startup and written back through a temp file and replace after each successful management change; a failed save keeps the previous configuration. External edits are not reloaded while running; stop the instance and take a backup if you must edit by hand. The file does not store the admin key, sessions or diagnostic records, but target URLs, rules and diagnostic paths can still contain business-sensitive information.

### App fields

| Field | Default or source | Meaning |
| --- | --- | --- |
| `id` | Generated on creation | 16 random hex characters, the `/p/{id}/` entry marker |
| `name`, `target` | Set in the console | The name may be empty (the target is used on creation); the target must be HTTP/HTTPS, may include a base path, and must not include user info or a fragment |
| `autoDiscover`, `compatMode` | API default `false`; ticked by default in the create form | Auto-discovery allows proxying other origins not configured manually; compatibility mode relaxes some upstream security limits so the adaptation script can run |
| `historyMode` | `false` | Enables History routing adaptation, which needs the injected script to run in the browser |
| `insecureTLS` | `false` | Skips TLS certificate verification for this app's upstream requests |
| `allowCascadeTokens` | `false` | Allows forwarding numbered keys to a trusted directly-connected downstream gateway; cleared when `target` changes |
| `createdAt`, `mappings` | Creation time, empty array | Creation time is used for sorting; manual mappings are managed in the console, and auto-discovery never writes rules |

### Mapping fields

| Field | Meaning |
| --- | --- |
| `id` | Rule marker; generated when a new one omits it |
| `kind` | `origin` matches by origin address, `path` matches by path-segment prefix |
| `from` | An origin rule uses `scheme://host[:port]`; a path rule uses a prefix such as `/api`, never `/`, without `?` or `#` |
| `to` | The actual upstream address; may include a base path. An origin rule joins the business path onto the target base path; a path rule with a base path replaces the matched prefix. |
| `forceText` | Optional; only for origin rules, enables JS string replacement, off by default |

```json
{
  "applications": [
    {
      "id": "1111111111111111",
      "name": "Sample app",
      "target": "http://127.0.0.1:3000",
      "autoDiscover": true,
      "compatMode": true,
      "createdAt": "2026-01-01T00:00:00Z",
      "mappings": [
        {
          "id": "2222222222222222",
          "kind": "path",
          "from": "/api",
          "to": "http://127.0.0.1:9000"
        }
      ]
    }
  ]
}
```

## Security and compatibility limits

- **Admin isolation is not isolation between apps.** A split listener keeps the console and proxied pages on different origins, but apps behind the same proxy entry still share a browser origin. Do not proxy untrusted sites; when you cannot split, do not navigate to a proxied site in the tab where the console is signed in.
- **Sessions and rate limiting.** The console session slides for 1 hour, and ordinary management calls also require `X-Gateway-Session`; proxy access tickets last 12 hours. Signing out revokes the current admin session and proxy tickets. `/api/login`, explicit key authentication on the admin API and proxy requests share a failure counter per TCP source IP. Eight failures within 10 minutes trigger a lockout; while locked, key authentication returns `429` with `Retry-After`, and existing valid sessions keep working. Lockout and revocation state live in process memory.
- **Forwarding information.** The gateway sets `X-Forwarded-For` and `X-Real-IP` from the real TCP peer, rebuilds the forwarded host and scheme, and ignores the client's `Forwarded`. `X-Gateway-Token` and `X-Gateway-Session`, used for browser cascade login, can be forwarded and are exempt from the numbered-key switch; never send these two headers to an untrusted target.
- **Page adaptation.** The gateway rewrites eligible HTML/CSS and injects a script that tries to take over `fetch`, XHR, WebSocket, SSE and `sendBeacon`. Turning off compatibility mode does not turn off the base rewriting; turning it on removes upstream CSP and similar limits and fixes common webpack public paths. Body rewriting is limited to supported content types, uncompressed or gzip bodies, and bodies of at most 8 MiB before and after decompression.
- **Business cookies.** The gateway rewrites cookie names and paths per app and actual upstream origin, removes the original `Domain`, changes `SameSite=None` to `Lax`, and keeps `Secure`. This is not browser origin isolation. WebSocket upgrades and streaming responses can be proxied, but Service Workers, complex dynamic modules, SRI, OAuth and multi-domain single sign-on cannot be guaranteed transparent.
- **HTTPS.** Upstream certificates are verified by default, and `insecureTLS` is for trusted tests only. Over a plaintext entry, Secure cookies set by the business site may not work. The console warns about plaintext entry, an admin key shorter than 12 bytes, and a combined listener; these are warnings, not restrictions.

## Build and test

You need **Go 1.23 or later**; the source uses only the Go standard library, and the console and adaptation script under `web/` are embedded into the binary. Rebuild after changing Go or front-end files. Node.js is only needed for the optional browser adaptation tests.

```bash
go test ./...
go vet ./...
node tests/bridge_test.js
go build -o intra-relay .
```

### Cross-compiling

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
  go build -trimpath -ldflags '-s -w' -o intra-relay-linux-amd64 .
```

In PowerShell:

```powershell
$env:GOOS = 'linux'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
go build -trimpath -ldflags '-s -w' -o intra-relay-linux-amd64 .
```

Replace `GOOS`, `GOARCH` and the output name for your platform: Linux accepts `amd64`, `arm64` or `arm` (for example with `GOARM=7`); Windows uses `windows` and a `.exe` suffix; macOS uses `darwin` (`amd64` for Intel, `arm64` for Apple Silicon). In PowerShell these environment variables persist for the session; clear or reset them before building for the local machine.

The [Linux start script](start-linux-amd64.sh) and [Windows start script](start-windows-amd64.bat) change into the script's directory and run the matching amd64 binary next to them, listening on `:8080` by default. The Linux script accepts `GATEWAY_LISTEN` and `GATEWAY_DATA_FILE`; for TLS or a split listener, run the binary directly with flags.
