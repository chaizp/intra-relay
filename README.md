# IntraRelay

**内网服务还在建设和联调时，只申请开通一个临时网关端口，就能让获准的人员访问多个内网网站、管理页面和 API，不必为每个服务单独申请开放端口。**

**简体中文** · [English](README.en.md)

**导航：** [适用场景](#适用场景) · [快速上手](#快速上手) · [部署与配置](#部署与配置) · [浏览器访问与排障](#浏览器访问与排障) · [直接调用接口](#直接调用接口) · [级联网关](#级联网关) · [数据文件](#数据文件) · [安全与兼容边界](#安全与兼容边界) · [构建与测试](#构建与测试)

## 适用场景

服务器都在内网。建设初期，新服务陆续上线，调试人员每多访问一个服务，就得走一遍端口开通流程。有些管理页面只在安装、配置或排障时用得到，正式上线后不需要开放，却必须在联调阶段访问。

1. **建设和联调期间：** 在一台能访问目标服务的内网服务器上部署 IntraRelay，按流程申请一个临时入口端口，只允许获准的调试和运维人员访问。新增网站时，在网关里配置代理，不必再为这些临时访问逐个开放后端端口。
2. **联调完成后：** 关闭临时网关入口，把正式运行确实需要的端口汇总后统一申请开通。只在联调时用到的管理端口继续留在内网。

例如，内网页面在 `3000`，配套 API 在 `9000`。联调人员只访问获准开放的 `8080`，IntraRelay 会把页面和 API 请求转到对应服务，不必向联调人员直接开放 `3000` 和 `9000`。

> [!IMPORTANT]
> 网关服务器必须已经能访问目标，且临时入口和代理目标都应按组织的网络安全流程获批。IntraRelay 不会开通防火墙端口，也不能替代访问审批。正式使用前，请先用实际业务页面验证。

## 快速上手

仓库不包含预编译程序。先按[构建与测试](#构建与测试)生成对应平台的二进制，再启动。以下以 Linux x86-64（amd64）为例：

```bash
chmod +x intra-relay-linux-amd64
export GATEWAY_ADMIN_TOKEN='替换为至少 24 个字符的强随机密钥'
./intra-relay-linux-amd64 --listen 127.0.0.1:8080
```

1. 在网关所在机器打开 `http://127.0.0.1:8080/`，用管理员密钥登录。
2. 点击「新建代理」，填写网关可访问的目标，如 `http://127.0.0.1:3000`。这里的回环地址指**网关所在机器**，不是访客的电脑。
3. 点击「创建并打开网站」。后续可选中应用，点击「打开网站」；应用 ID 可在详情区复制。

![网关登录界面：管理员密钥输入框和进入网关按钮](docs/screenshots/gateway-login.png)

*网关登录页实拍，已隐藏测试环境的部署告警。*

<details>
<summary>查看「新建代理」界面</summary>

![新建代理表单：填入应用名称和目标地址，可选择自动识别与兼容模式](docs/screenshots/gateway-create-app.png)

*示例目标地址仅用于展示填写方式。*

</details>

以上是本机试用方式。远程试用可经 SSH 转发；正式使用请先配置 [HTTPS 和独立管理监听](#部署与配置)。如果端口已占用，请选另一个空闲端口。

管理台支持简体中文和英文。右上角的语言按钮可随时切换，切换不会丢失当前选中项或未保存的输入；选择保存在当前浏览器，刷新和下次打开都沿用。首次访问按浏览器语言自动选择，没有匹配时使用简体中文。

### 验证独立 API 端口

在运行网关的机器上用 Python 3 启动 [示例服务](examples/mock_services.py)：

```bash
python3 examples/mock_services.py
```

脚本仅在回环地址监听：前端为 `127.0.0.1:3000`，API 为 `127.0.0.1:9000`。新建代理时只填 `http://127.0.0.1:3000`，保留界面默认勾选的「自动识别」和「兼容模式」。点击页面中的「请求独立后端 API」：响应应包含 `独立 API 调用成功！`，浏览器 Network 中的请求应发往网关，而不是直接访问 `:9000`。

## 部署与配置

### HTTPS 与独立管理监听

```bash
./intra-relay-linux-amd64 --listen :8080 \
  --admin-addr 127.0.0.1:9908 \
  --tls-cert ./gateway.crt --tls-key ./gateway.key \
  --data ./gateway-data.json
```

```mermaid
flowchart LR
    browser["浏览器"]
    subgraph instance["同一网关进程"]
        admin["管理监听：9908"]
        proxy["代理监听：8080"]
    end
    upstream["可信内网服务"]
    browser -->|"登录、管理配置"| admin
    browser -->|"访问站点及 API"| proxy
    proxy -->|"校验目标后转发"| upstream
```

| 入口 | 提供的功能 |
| --- | --- |
| `--admin-addr`（如 `127.0.0.1:9908`） | 管理台、管理 API；不代理网站 |
| `--listen`（如 `:8080`） | `/p/{id}/…` 代理和应用路径救援；不提供管理台或管理 API |
| 未指定 `--admin-addr`，或与 `--listen` 相同 | 同一监听同时提供管理台和代理，仅建议在受控环境使用 |

**浏览器使用拆分模式时，两端须使用相同协议和主机名、不同端口。** Cookie 按主机名匹配，不按端口区分；管理台的「打开网站」保留当前主机名和协议，并使用 `--listen` 中的固定端口。经 SSH 访问时可将两个端口都转发到同一个本地主机名，并保留代理端口号。若反向代理另外改写了对外端口，管理台不会自动探测这个端口。证书须覆盖浏览器实际使用的主机名；程序启用 TLS 后，两个监听使用同一套证书。

### 命令行参数

| 参数 | 默认值 | 用途 |
| --- | --- | --- |
| `--listen` | `:8080` | 代理监听；未拆分时同时提供管理台 |
| `--admin-addr` | 空 | 独立管理监听地址，建议只绑定回环地址或受控网段 |
| `--data` | `./gateway-data.json` | 应用和规则的 JSON 文件，相对路径以工作目录为准 |
| `--allow-cidrs` | 下方默认网段 | 允许连接的目标 IP 网段，逗号分隔；传入后替换默认列表 |
| `--tls-cert`、`--tls-key` | 空 | 证书与私钥的 PEM 路径；需同时指定，不指定则使用 HTTP |

默认网段：`127.0.0.0/8`、`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`、`::1/128`、`fc00::/7`。网关会校验目标解析结果和实际拨号地址。不要把允许列表放开为整个互联网。

### 管理员密钥与 `.env`

程序启动时从**工作目录**读取 `.env`，不是从二进制所在目录查找。例如，在启动目录创建：

```dotenv
GATEWAY_ADMIN_TOKEN=请替换为至少24个字符的强随机密钥
```

- 已存在的系统环境变量优先。最终值为空时，网关生成本次启动的临时密钥并写到启动日志；生产环境应显式设置稳定的强随机密钥，并限制日志访问。
- 每行写 `KEY=VALUE`，支持整行 `#` 注释和 `export ` 前缀。未加引号的值可用空格加 `#` 开始行尾注释；完整的单引号值按字面保留，双引号值支持 `\n`、`\r`、`\t` 等转义。**引号值的注释放在单独一行**，不要在闭合引号后追加注释。
- 文件缺失不报错。无法识别为 `KEY=VALUE` 或键非法的行会被跳过。读取成功的日志仅列出变量名。Linux 等平台建议 `chmod 600 .env`；Windows 请用文件 ACL 限制读取权限。

### 作为服务运行

临时后台运行可用 `nohup`（不随系统开机启动）：

```bash
nohup ./intra-relay-linux-amd64 --listen 127.0.0.1:8080 >intra-relay.log 2>&1 &
echo "$!"
```

记录进程 ID，停止前先用 `ps -p <PID>` 核对，再执行 `kill <PID>`。不建议按进程名批量停止，尤其是同机运行多层网关时。

长期运行可创建 `/etc/systemd/system/intra-relay.service`。下例由程序从 `/opt/intra-relay/.env` 读取密钥；请按实际部署设置证书路径和服务账号权限：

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

不要直接把支持 `export ` 的网关 `.env` 当成 systemd 的 `EnvironmentFile=`；两个解析器的语法不完全相同。

## 浏览器访问与排障

先在应用的「访问诊断」看失败地址，再通过浏览器 `F12` → Network 确认请求的原始 URL。每个应用仅保留最近 200 条诊断记录，重启不会保留。

![网关管理台：左侧为代理应用列表，右侧为当前应用及规则入口](docs/screenshots/gateway-dashboard.png)

*IntraRelay 管理台实拍，使用本地示例配置。*

| 症状 | 设置方式 |
| --- | --- |
| 页面调用完整地址 `http://api.internal:9000/users`，但这个服务需要经网关访问 | 添加**来源映射**。`from` 填 `http://api.internal:9000`，`to` 填网关能访问的实际地址。来源地址不带路径、末尾斜杠或查询参数。 |
| `/api/users` 应由另一服务处理 | 添加**路径映射**，`from` 填 `/api`。目标不带基路径时保留 `/api/users`；目标是 `http://10.0.0.2:9000/v1` 时转发为 `/v1/users`。按路径段匹配，多条命中时选最长前缀。 |
| 白屏、根路径资源 404 或样式丢失 | 对可信应用确认已启用兼容模式，再重新打开或强制刷新。 |
| 已配置来源映射，但打包 JS 的硬编码地址仍无法接管 | 最后再尝试该来源规则的「高级修复」。它只替换明确配置的来源字符串，可能破坏脚本或完整性校验（SRI）。 |
| SPA 页面能打开，但 History 路由匹配失败 | 启用 History 路由，确认适配脚本能执行；可信应用受 CSP 阻挡时可启用兼容模式。使用 `/#/…` 的 Hash 路由一般不需要 History 模式。 |
| 上游 HTTPS 证书报错 | 优先修复上游证书。仅在可信测试环境暂时按应用启用「跳过证书验证」；级联传递管理员密钥时尤其不应跳过。 |

调整规则后返回业务页面刷新。目标地址可在「设置」中更换，`/p/{id}/` 和已有规则保持不变；更换后请核对规则是否仍适用。

### History 刷新和根路径转发

```mermaid
sequenceDiagram
    participant B as 浏览器
    participant G as 网关代理入口
    participant U as 业务上游
    B->>G: 刷新业务路径，URL 带 __gw_route
    G-->>B: 307 跳转到所属应用的代理路径
    B->>G: 请求代理路径，浏览器带上业务 Cookie
    G->>U: 转发业务请求，不带 __gw_route
    U-->>G: 返回业务页面
    G-->>B: 返回改写后的页面，脚本恢复 History 地址
```

- History 模式保留应用所需的路径，并把 `__gw_route` 加入地址栏查询参数来标明应用。刷新时先跳转到对应 `/p/{id}/…` 代理路径，让浏览器发送该路径的业务 Cookie，再由脚本恢复应用地址。上游不会收到保留参数，但应用读取 `location.search` 时能看到它。
- 从同一标签页打开 History 应用后，可以直接在地址栏把 `/list` 改成 `/admin`，不必手动保留 `__gw_route`。需要有效会话和标签页会话存储；禁用存储时仍可保留原 `__gw_route`。网关优先使用 URL 标识或明确的 `Referer`；不会用其他标签页的记录猜测应用。新标签页没有记录且链接不带标识时，请从 `/p/{id}/` 进入。
- 合并监听时，普通 `/` 和管理接口、管理静态资源路径留给管理台。如果业务 History 路径与管理台路径冲突，请使用独立的代理端口。

## 直接调用接口

向 `/p/{应用 ID}/业务路径` 发送请求，不必先登录管理台。**拆分部署请使用 `--listen` 的代理端口。**

| 请求头 | 内容 |
| --- | --- |
| `X-Gateway-Proxy-Token` | 网关的 `GATEWAY_ADMIN_TOKEN`。网关消费本层密钥，不发给业务上游。 |
| `Authorization` | 业务自己的认证信息；不需要时省略，网关原样转发。 |

```bash
curl 'https://gateway.example:8443/p/1111111111111111/api/users?page=1' \
  --header "X-Gateway-Proxy-Token: ${GATEWAY_ADMIN_TOKEN}" \
  --header "Authorization: Bearer ${BUSINESS_TOKEN}"
```

POST 等方法按业务接口要求设置 `--request`、`Content-Type` 和请求体。没有路径映射时，网关会把业务路径接到应用配置的目标基路径上；目标本身设置查询参数时，会与请求查询参数拼接。

PowerShell 示例：

```powershell
$headers = @{
  'X-Gateway-Proxy-Token' = $env:GATEWAY_ADMIN_TOKEN
  'Authorization' = "Bearer $env:BUSINESS_TOKEN"
}
Invoke-RestMethod -Method Get -Headers $headers -MaximumRedirection 0 `
  -Uri 'https://gateway.example:8443/p/1111111111111111/api/users?page=1'
```

Postman 可将 curl 示例通过「Import → Raw text」导入，或在 **Headers** 中分别设置两个头。已有浏览器登录 Cookie 仍可访问代理；客户端如需复用业务 Cookie，应使用网关返回的 Cookie 或 Cookie jar，不要手工发送未改写的原站 Cookie。

> [!WARNING]
> `X-Gateway-Proxy-Token` 使用的就是管理员密钥，退出浏览器不会让它失效。仅交给可信客户端，优先使用 HTTPS。不要自动跟随未经检查的重定向，以免把自定义密钥头发给其他主机。

## 级联网关

```mermaid
flowchart LR
    client["浏览器或 API 客户端"] --> a["网关 A"]
    a -->|"A 上的级联应用"| b["网关 B"]
    b -->|"B 上的业务应用"| upstream["业务服务"]
```

每层独立认证，URL 依次使用各层应用 ID：

```text
/p/{A 上指向 B 的应用 ID}/p/{B 上的业务应用 ID}/业务路径
```

### 浏览器登录与直连接口

| 场景 | A 的应用指向哪里 | 认证方式 |
| --- | --- | --- |
| 经过 A 使用 B 的管理台，并从该管理台打开 B 的应用 | B 的**合并监听**；A 上建议为这个应用开启兼容模式 | 浏览器依次登录 A、B。 |
| 只经 A 调用 B 下的业务接口 | B 的代理监听；如果 B 已拆分，**不能**填 B 的管理端口 | 用编号密钥头，或已有的各层有效代理会话。 |

如果 B 拆分了管理与代理，分别访问它的管理台和代理端口，不要把只提供管理功能的 B 管理端口当作业务级联目标。

### 逐层传递 API 密钥

1. 在负责**继续传递密钥**的每层网关上，为直接指向下一层的应用勾选「目标是可信的下级网关，允许转发级联认证密钥」。最后一层无需开启。修改目标地址会清除该信任，需要重新确认。
2. 复制 Network 中的 `/p/…` 代理请求 URL，或按各层应用 ID 拼接地址。访问不同于目标网站来源的接口时，实际 URL 可能包含 `/_o/{来源的无填充 base64url 编码}/…`；来源要符合该应用的自动发现或人工映射规则，实际拨号目标要通过 CIDR 校验。
3. 基础头给最外层，`-1` 给第二层，`-2` 给第三层；依次类推，最多 8 层。编号必须连续，不能重复、留空或放在 Trailer 中，也不能声明为 `Connection` 逐跳头。

```bash
curl 'https://gateway.example:8443/p/1111111111111111/p/2222222222222222/api/users' \
  --header "X-Gateway-Proxy-Token: ${OUTER_GATEWAY_TOKEN}" \
  --header "X-Gateway-Proxy-Token-1: ${INNER_GATEWAY_TOKEN}"
```

仅当请求直接走可信应用目标的下级 `/p/{id}` 路径时，网关才会把剩余密钥编号前移；人工路径映射、来源映射和自动发现目标都不能接收编号密钥。某层使用有效代理 Cookie 时，可省略这一层的基础头，但后续编号仍按层级填写。

- 各层建议运行同版程序，确保挂载前缀、Cookie 和重定向能逐层改写。请求回到已访问过的网关，或超出跳数限制时，返回 `508`。
- 外层能接触下级密钥。只信任已确认的网关，使用 HTTPS 并校验证书；网络 ACL 仍应限制能访问下级端口的来源。
- 建议逐层排查：`400` 检查编号等请求格式，`401` 检查该层认证，`403` 检查信任开关、映射或目标允许范围，`429` 检查限速，`502` 检查上游连接或响应处理。内层按 TCP 来源 IP 限速，经级联时通常看到的是上一层网关的地址。

## 数据文件

默认使用 `./gateway-data.json`，可由 `--data` 指定。程序启动时读取，管理操作成功后通过临时文件和替换写回；保存失败时保留之前的配置。运行中不重新加载外部编辑，确需手工修改时请停止对应实例并备份。文件不保存网关管理员密钥、会话或诊断记录；目标 URL、规则和诊断路径仍可能包含业务敏感信息。

### 应用字段

| 字段 | 默认值或来源 | 说明 |
| --- | --- | --- |
| `id` | 创建时生成 | 16 位随机十六进制字符，作为 `/p/{id}/` 入口标识 |
| `name`、`target` | 管理台填写 | 名称可省略（创建时采用目标地址）；目标须为 HTTP/HTTPS，可带基路径，不含用户信息或片段 |
| `autoDiscover`、`compatMode` | API 缺省为 `false`；创建界面默认勾选 | 自动发现允许代理未配置的其他来源；兼容模式放宽部分原站安全限制，便于适配脚本执行 |
| `historyMode` | `false` | 启用 History 路由适配，依赖注入脚本能在浏览器中执行 |
| `insecureTLS` | `false` | 对该应用的上游请求跳过 TLS 证书验证 |
| `allowCascadeTokens` | `false` | 允许向可信直连下级网关转发编号密钥；更换 `target` 后自动清除 |
| `createdAt`、`mappings` | 创建时间、空数组 | 创建时间用于排序；人工映射由管理台维护，自动发现不会写入规则列表 |

### 映射字段

| 字段 | 说明 |
| --- | --- |
| `id` | 规则标识；新建时可自动生成 |
| `kind` | `origin` 按来源地址匹配，`path` 按路径段前缀匹配 |
| `from` | 来源规则填 `scheme://host[:port]`；路径规则填 `/api` 等不能为 `/` 的前缀，不含 `?` 或 `#` |
| `to` | 实际上游地址；可以带基路径。来源规则会把业务路径接到目标基路径上；路径规则有基路径时用它替换匹配前缀。 |
| `forceText` | 可选；仅来源规则用来启用 JS 字符串替换，默认关闭 |

```json
{
  "applications": [
    {
      "id": "1111111111111111",
      "name": "示例应用",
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

## 安全与兼容边界

- **管理隔离不是应用间隔离。** 拆分监听让管理台和代理页面不再同源，但同一代理入口下的各应用仍共享浏览器源。不要代理不可信网站；无法拆分时不要在现有管理台标签页中导航到被代理站点。
- **会话与限速。** 管理台会话滑动有效期为 1 小时，普通管理操作还要求 `X-Gateway-Session`；代理访问票据有效期为 12 小时。退出会吊销当前登录的管理会话和代理票据。`/api/login`、显式密钥认证的管理 API 和代理请求共用按 TCP 来源 IP 的失败计数。10 分钟内达到 8 次失败后触发锁定；锁定时密钥认证返回 `429` 和 `Retry-After`，已有有效会话不受影响。限速和吊销记录在进程内存中。
- **转发信息。** 网关以实际 TCP 对端设置 `X-Forwarded-For` 与 `X-Real-IP`，重建转发主机及协议，不继承客户端的 `Forwarded`。用于浏览器级联登录的 `X-Gateway-Token` 和 `X-Gateway-Session` 可被转发，不受编号密钥开关约束；不要把这两个头交给不可信目标。
- **网页适配。** 网关对符合条件的 HTML/CSS 做基础改写，并在 HTML 中注入脚本，尝试接管 `fetch`、XHR、WebSocket、SSE 和 `sendBeacon`。关闭兼容模式也不会关闭基础改写；开启后会移除上游 CSP 等限制，并修正常见的 webpack 公共路径。正文改写限于受支持的内容类型、无压缩或 gzip，以及压缩前后均不超过 8 MiB 的正文。
- **业务 Cookie。** 网关按应用和实际上游来源改写 Cookie 的标识和路径，移除原站 `Domain`，将 `SameSite=None` 改成 `Lax`，保留 `Secure`。这不等于浏览器同源隔离。WebSocket Upgrade 和流式响应可代理，但无法保证 Service Worker、复杂动态模块、SRI、OAuth 或多域单点登录完全透明。
- **HTTPS。** 上游证书默认校验，`insecureTLS` 仅限可信测试。浏览器通过明文入口时，业务站设置的 Secure Cookie 可能无法使用。管理台会提示明文入口、少于 12 字节的管理员密钥或合并监听等风险，提示不是强制限制。

## 构建与测试

需要 **Go 1.23 或更高版本**；源码只使用 Go 标准库，`web/` 内的管理台与适配脚本会嵌入二进制。修改源码或前端后请重新构建。Node.js 仅用于运行可选的浏览器适配测试。

```bash
go test ./...
go vet ./...
node tests/bridge_test.js
go build -o intra-relay .
```

### 交叉编译

```bash
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 \
  go build -trimpath -ldflags '-s -w' -o intra-relay-linux-amd64 .
```

在 PowerShell 中：

```powershell
$env:GOOS = 'linux'; $env:GOARCH = 'amd64'; $env:CGO_ENABLED = '0'
go build -trimpath -ldflags '-s -w' -o intra-relay-linux-amd64 .
```

按目标平台替换 `GOOS`、`GOARCH` 和产物名：Linux 可用 `amd64`、`arm64` 或 `arm`（如 `GOARM=7`）；Windows 用 `windows` 并为产物加 `.exe`；macOS 用 `darwin`（Intel 为 `amd64`，Apple Silicon 为 `arm64`）。PowerShell 中这些环境变量会保留到当前会话；再构建本机程序前请清除或重新设置。

[Linux 启动脚本](start-linux-amd64.sh) 和 [Windows 启动脚本](start-windows-amd64.bat) 都会切换到脚本所在目录并运行同目录下的对应 amd64 二进制，默认监听 `:8080`。Linux 脚本可用 `GATEWAY_LISTEN`、`GATEWAY_DATA_FILE` 调整；需要 TLS 或拆分监听时，直接执行二进制并传入参数。
