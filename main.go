package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"html"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web/*
var webFiles embed.FS

type Gateway struct {
	db                *DB
	guard             *Guard
	auth              *Auth
	loginGuard        *loginGuard
	adminToken        string
	proxyPort         int
	deployWarnings    []string
	deployWarningKeys []string
	transportOnce     sync.Once
	secureTransport   *http.Transport
	insecureTransport *http.Transport
	instanceOnce      sync.Once
	instanceID        string
}

func main() {
	var listen, adminListen, dbFile, allowed, tlsCert, tlsKey string
	flag.StringVar(&listen, "listen", ":8080", "监听的端口，例如 :8080")
	flag.StringVar(&adminListen, "admin-addr", "", "管理台独立监听地址（例如 127.0.0.1:9908，建议仅回环地址）；留空则与 -listen 相同")
	flag.StringVar(&dbFile, "data", "./gateway-data.json", "保存应用和映射配置的 JSON 文件")
	flag.StringVar(&allowed, "allow-cidrs", defaultAllow, "允许代理访问的 IP 段，逗号分隔")
	flag.StringVar(&tlsCert, "tls-cert", "", "可选 HTTPS 证书 PEM 路径")
	flag.StringVar(&tlsKey, "tls-key", "", "可选 HTTPS 私钥 PEM 路径")
	flag.Parse()
	// 读取工作目录下的 .env：shell 与 nohup 不会解析它，否则仅放在目录里的
	// 密钥永远进不了进程环境。真实环境变量优先，不会被文件覆盖。
	if loaded, err := loadDotEnv(dotenvPath); err != nil {
		log.Printf("读取 %s 失败：%v（继续使用现有环境变量）", dotenvPath, err)
	} else if len(loaded) > 0 {
		log.Printf("已从 %s 载入环境变量：%s", dotenvPath, strings.Join(loaded, ", "))
	}
	guard, err := newGuard(allowed)
	if err != nil {
		log.Fatal(err)
	}
	db, err := newDB(dbFile)
	if err != nil {
		log.Fatal(err)
	}
	token := os.Getenv("GATEWAY_ADMIN_TOKEN")
	if token == "" {
		token = generateToken()
		log.Println("没有设置 GATEWAY_ADMIN_TOKEN，自动生成本次启动的管理员密钥：", token)
		log.Println("提示：该密钥已写入本日志，请确保日志文件的访问受控；也可在启动目录的 .env 中或通过 GATEWAY_ADMIN_TOKEN 环境变量自行指定强密钥。")
	} else if len(token) < 12 {
		log.Println("警告：GATEWAY_ADMIN_TOKEN 长度不足 12 个字符，在线暴力猜测的代价很低；建议使用至少 24 个字符的强随机密钥。")
	}
	if tlsCert == "" && tlsKey == "" {
		log.Println("警告：当前为纯 HTTP 明文模式，管理员密钥与代理流量可被同一网络内的设备嗅探；建议配置 --tls-cert/--tls-key 启用 HTTPS。")
	}
	g := &Gateway{db: db, guard: guard, auth: newAuth(token), loginGuard: newLoginGuard(), adminToken: token}
	// Deployment-safety notices shown as a banner on the admin console and
	// logged once at startup: they are configuration risks, not code bugs.
	if tlsCert == "" {
		g.deployWarnings = append(g.deployWarnings, "网关当前为纯 HTTP 明文模式：管理员密钥和所有代理流量都可能被同一网络内的设备窃听，建议启用 --tls-cert/--tls-key。")
		g.deployWarningKeys = append(g.deployWarningKeys, "deploy.plainHTTP")
	}
	if len(token) < 12 {
		g.deployWarnings = append(g.deployWarnings, "管理员密钥长度不足 12 个字符，容易被暴力猜测，建议改用 GATEWAY_ADMIN_TOKEN 设置至少 24 个字符的强随机密钥。")
		g.deployWarningKeys = append(g.deployWarningKeys, "deploy.weakKey")
	}
	if adminListen == "" || adminListen == listen {
		g.deployWarnings = append(g.deployWarnings, "管理台与被代理网站同源：请勿在已登录管理台的同一标签页内打开被代理的网站，或使用 --admin-addr 把管理台放到独立地址上。")
		g.deployWarningKeys = append(g.deployWarningKeys, "deploy.sameOrigin")
	}
	serve := func(s *http.Server) error {
		if tlsCert != "" {
			return s.ListenAndServeTLS(tlsCert, tlsKey)
		}
		return s.ListenAndServe()
	}
	if (tlsCert != "") != (tlsKey != "") {
		log.Fatal("必须同时指定 --tls-cert 和 --tls-key")
	}
	if adminListen == "" || adminListen == listen {
		server := &http.Server{Addr: listen, Handler: http.HandlerFunc(g.route), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
		log.Printf("IntraRelay 已启动，监听 %s；允许目标 CIDR: %s", listen, allowed)
		log.Fatal(serve(server))
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		log.Fatal(err)
	}
	g.proxyPort, err = net.LookupPort("tcp", port)
	if err != nil || g.proxyPort == 0 {
		log.Fatal("拆分监听时 --listen 必须指定固定代理端口")
	}
	adminServer := &http.Server{Addr: adminListen, Handler: http.HandlerFunc(g.adminOnly), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
	proxyServer := &http.Server{Addr: listen, Handler: http.HandlerFunc(g.proxyOnly), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 1 << 20}
	log.Printf("IntraRelay 已启动；管理台监听 %s（含管理 API），代理监听 %s（仅 /p/ 与挽救路径）；允许目标 CIDR: %s", adminListen, listen, allowed)
	go func() { log.Fatal(serve(adminServer)) }()
	log.Fatal(serve(proxyServer))
}

func responseJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
func errorJSON(w http.ResponseWriter, code int, msg string) {
	responseJSON(w, code, map[string]string{"error": msg})
}

// errorJSONCode 在原有 error 文本外附带稳定的机器码，供管理台按当前语言
// 显示提示。旧客户端只读 error，行为不变。
func errorJSONCode(w http.ResponseWriter, code int, key, msg string) {
	responseJSON(w, code, map[string]string{"error": msg, "code": key})
}
func readJSON(r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 64*1024)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return errors.New("请求包含多余数据")
	}
	return nil
}
func (g *Gateway) route(w http.ResponseWriter, r *http.Request) {
	g.serve(w, r, true, true)
}

func (g *Gateway) adminOnly(w http.ResponseWriter, r *http.Request) {
	g.serve(w, r, true, false)
}

func (g *Gateway) proxyOnly(w http.ResponseWriter, r *http.Request) {
	g.serve(w, r, false, true)
}

func (g *Gateway) serve(w http.ResponseWriter, r *http.Request, admin, proxy bool) {
	if g.proxyLoop(r) {
		http.Error(w, "检测到代理循环", http.StatusLoopDetected)
		return
	}
	if admin && r.URL.Path != "/" && g.serveAdmin(w, r) {
		return
	}
	namespaced := strings.HasPrefix(r.URL.Path, "/p/")
	if proxy {
		if route, query, present := splitHistoryQuery(r.URL.RawQuery); present {
			if route == "" {
				http.NotFound(w, r)
				return
			}
			if !namespaced {
				g.rescue(w, r, route, query)
				return
			}
			r.URL.RawQuery = query
		}
	}
	if admin && r.URL.Path == "/" && g.serveAdmin(w, r) {
		return
	}
	if !proxy {
		http.NotFound(w, r)
	} else if namespaced {
		g.auth.ensureHint(w, r)
		g.proxyRoute(w, r)
	} else {
		g.rescue(w, r, "", r.URL.RawQuery)
	}
}

func (g *Gateway) serveAdmin(w http.ResponseWriter, r *http.Request) bool {
	switch {
	case r.URL.Path == "/" && r.Method == http.MethodGet:
		g.frontPage(w, r)
	case r.URL.Path == "/web/app.js" && r.Method == http.MethodGet:
		g.asset(w, "web/app.js", "application/javascript; charset=utf-8")
	case r.URL.Path == "/web/style.css" && r.Method == http.MethodGet:
		g.asset(w, "web/style.css", "text/css; charset=utf-8")
	case strings.HasPrefix(r.URL.Path, "/api/"):
		g.api(w, r)
	default:
		return false
	}
	return true
}

// hopHeader records which gateway instances a request has already traversed,
// oldest first and comma separated — one entry per gateway process. Chained
// gateways (internet-zone gateway → government-zone gateway → application,
// the topology of a two-zone deployment) legitimately forward to each other,
// so a hop header alone must NOT be rejected as a loop.
const hopHeader = "X-Smart-Gateway-Hop"

// maxGatewayHops bounds how many gateways one request may traverse. A chain is
// a deliberate deployment; beyond a handful of hops it is far more likely to
// be a misconfiguration, and the gateway stops instead of forwarding forever.
const maxGatewayHops = 8

func hopChain(r *http.Request) []string {
	raw := strings.TrimSpace(r.Header.Get(hopHeader))
	if raw == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	chain := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			chain = append(chain, p)
		}
	}
	return chain
}

// instance returns this process's random instance ID. Two running gateways
// never share one, which is what distinguishes "this request visited me
// before" (a real loop) from "a different gateway forwarded it to me" (a
// supported cascade).
func (g *Gateway) instance() string {
	g.instanceOnce.Do(func() {
		buf := make([]byte, 6)
		if _, err := rand.Read(buf); err != nil {
			g.instanceID = strconv.FormatInt(time.Now().UnixNano(), 36)
			return
		}
		g.instanceID = hex.EncodeToString(buf)
	})
	return g.instanceID
}

// proxyLoop reports whether an inbound request must be rejected as a proxy
// loop: the hop chain already contains this instance (the request has travelled
// back to where it started) or it has already passed through too many gateways.
func (g *Gateway) proxyLoop(r *http.Request) bool {
	chain := hopChain(r)
	if len(chain) >= maxGatewayHops {
		return true
	}
	id := g.instance()
	for _, hop := range chain {
		if hop == id {
			return true
		}
	}
	return false
}

// mountHeader tells a chained gateway the browser-visible path it is served
// under. When the outer gateway serves an application that is itself a gateway,
// the visitor's browser addresses the inner console as /p/<outer app>/..., not
// as the inner gateway's own /p/<id>/.... The inner gateway then needs that
// outer prefix when it renders URLs: otherwise both layers prefix the same
// reference and a nested page's requests grow one /p/<app>/ segment per rewrite
// until the upstream rejects the URI as too long.
const mountHeader = "X-Smart-Gateway-Mount"

// mountPath accepts a chain of /p/<id> segments plus at most one inner origin
// namespace (_o/<base64url>). A value of another shape is ignored: a forged one
// could only corrupt the sender's own rendering, but it must never break routing.
var mountPath = regexp.MustCompile(`^(/p/[A-Za-z0-9_-]+)+(/_o/[A-Za-z0-9_-]+)?$`)

// mountPrefix returns the validated outer mount prefix of this request, or "".
func mountPrefix(r *http.Request) string {
	raw := strings.TrimSpace(r.Header.Get(mountHeader))
	if raw == "" || len(raw) > 512 || !mountPath.MatchString(raw) {
		return ""
	}
	return raw
}

const historyRouteKey = "__gw_route"

var nestedHistoryReferrerPath = regexp.MustCompile(`^(/p/[A-Za-z0-9_-]+){2,}(/|$)`)

func validHistoryRoute(route string) bool {
	return len(route) <= 512 && strings.Count(route, "/p/") <= maxGatewayHops &&
		!strings.Contains(route, "/_o/") && mountPath.MatchString(route)
}

// 只剥离网关的保留参数，不改业务查询串的顺序或编码。
func splitHistoryQuery(raw string) (route, query string, present bool) {
	if raw == "" {
		return "", raw, false
	}
	var rest []string
	for _, part := range strings.Split(raw, "&") {
		key, value, _ := strings.Cut(part, "=")
		decoded, _ := url.QueryUnescape(key)
		if decoded != historyRouteKey {
			rest = append(rest, part)
			continue
		}
		if present {
			return "", raw, true
		}
		present = true
		var err error
		route, err = url.QueryUnescape(value)
		if err != nil || !validHistoryRoute(route) {
			return "", raw, true
		}
	}
	if !present {
		return "", raw, false
	}
	return route, strings.Join(rest, "&"), true
}

// 根路径只按当前 URL 或可识别的 Referer 转发；直接导航可先从当前标签页补回标识。
func (g *Gateway) rescue(w http.ResponseWriter, r *http.Request, route, query string) {
	explicit := route != ""
	if !explicit && r.URL.Path != "/" {
		route, explicit = rescueReferrerRoute(r)
	}
	if route == "" && addressBarNavigation(r) && g.auth.authorized(r) {
		historyRecoveryPage(w)
		return
	}
	if route == "" || !g.auth.authorized(r) {
		http.NotFound(w, r)
		return
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(route, "/p/"), "/")
	if _, ok := g.db.get(id); !ok {
		http.NotFound(w, r)
		return
	}
	cleaned := path.Clean("/" + r.URL.Path)
	if cleaned != "/" && strings.HasSuffix(r.URL.Path, "/") {
		cleaned += "/"
	}
	q := stripOwnNamespace(query, route)
	if explicit {
		// 让浏览器按真实代理路径发送业务 Cookie；脚本加载后再恢复 History 地址。
		target := &url.URL{Path: route + cleaned, RawQuery: q}
		http.Redirect(w, r, target.String(), http.StatusTemporaryRedirect)
		return
	}
	// 业务页面从浏览器地址栏读取返回地址，必须经由重定向更新。
	if q != query {
		target := &url.URL{Path: cleaned, RawQuery: q}
		http.Redirect(w, r, target.String(), http.StatusFound)
		return
	}
	r.URL.Path = route + cleaned
	r.URL.RawPath = ""
	r.URL.RawQuery = query
	g.proxyRoute(w, r)
}

// addressBarNavigation 判断请求是否像地址栏里直接输入的页面导航。明文 HTTP
// 不属于安全上下文，浏览器不发送 Fetch Metadata，只能退回 Accept 判断。
func addressBarNavigation(r *http.Request) bool {
	if r.Method != http.MethodGet || r.Referer() != "" || mountPrefix(r) != "" {
		return false
	}
	site, mode, dest := r.Header.Get("Sec-Fetch-Site"), r.Header.Get("Sec-Fetch-Mode"), r.Header.Get("Sec-Fetch-Dest")
	if site != "" || mode != "" || dest != "" {
		return site == "none" && mode == "navigate" && dest == "document"
	}
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func historyRecoveryPage(w http.ResponseWriter) {
	nonce := generateToken()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; script-src 'nonce-"+nonce+"'")
	w.WriteHeader(http.StatusNotFound)
	_, _ = io.WriteString(w, `<!doctype html><meta charset="utf-8"><title>404</title>404 page not found
<script nonce="`+nonce+`">
try {
  const route = sessionStorage.getItem('`+historyRouteKey+`');
  if (route) {
    const url = new URL(location.href);
    url.search = (url.search ? url.search + '&' : '?') + '`+historyRouteKey+`=' + encodeURIComponent(route);
    location.replace(url.href);
  }
} catch (_) {}
</script>`)
}

func rescueReferrerRoute(r *http.Request) (route string, explicit bool) {
	ref, err := url.Parse(r.Referer())
	if err != nil || ref.Host == "" || ref.Host != r.Host || (ref.Scheme != "http" && ref.Scheme != "https") {
		return "", false
	}
	if nested := strings.TrimSuffix(nestedHistoryReferrerPath.FindString(ref.EscapedPath()), "/"); nested != "" {
		if !validHistoryRoute(nested) {
			return "", false
		}
		// 重新导航到完整代理路径，才能带上内层会话和业务 Cookie。
		return nested, true
	}
	if rest, ok := strings.CutPrefix(ref.Path, "/p/"); ok {
		id, _, _ := strings.Cut(rest, "/")
		if id == "" {
			return "", false
		}
		return "/p/" + id, false
	}
	route, _, explicit = splitHistoryQuery(ref.RawQuery)
	return route, explicit
}

// stripOwnNamespace rewrites return-URL query values that point back into the
// same application's /p/{id}/ namespace to the application-relative path (for
// example original=/p/{id}/ becomes original=/), so the application can act on
// them with its own root-assumed router.
func stripOwnNamespace(query, prefix string) string {
	if query == "" {
		return ""
	}
	values, err := url.ParseQuery(query)
	if err != nil {
		return query
	}
	changed := false
	for _, vs := range values {
		for i, v := range vs {
			if v == prefix {
				vs[i] = "/"
				changed = true
			} else if rest, ok := strings.CutPrefix(v, prefix+"/"); ok {
				vs[i] = "/" + rest
				changed = true
			}
		}
	}
	if !changed {
		return query
	}
	return values.Encode()
}
func (g *Gateway) asset(w http.ResponseWriter, name, contentType string) {
	b, err := webFiles.ReadFile(name)
	if err != nil {
		http.Error(w, "找不到资源", 500)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}
func (g *Gateway) frontPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' data:; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("X-Frame-Options", "DENY")
	b, err := webFiles.ReadFile("web/index.html")
	if err != nil {
		http.Error(w, "找不到资源", 500)
		return
	}
	page := string(b)
	// 一次替换 <body>：先插入告警和英文词典，再开启代理端口属性。分两次替换
	// 时第一次就把 "<body>" 用掉了，第二次会静默失效。
	var insert strings.Builder
	if len(g.deployWarnings) > 0 {
		// Server-side banner (CSP forbids inline scripts); inserted right
		// after <body>. data-warnings carries a fingerprint of the warning
		// set so web/app.js can show it exactly once per browser and only
		// re-show it when the warnings themselves change (e.g. after TLS is
		// enabled the plain-HTTP warning disappears and the set changes).
		sum := sha256.Sum256([]byte(strings.Join(g.deployWarnings, "\x00")))
		sig := hex.EncodeToString(sum[:4])
		insert.WriteString(`<div class="deploy-warning" role="alert" data-warnings="` + sig + `">`)
		insert.WriteString(`<button type="button" class="warning-close" aria-label="关闭提示" data-i18n-aria="deploy.close">✕</button>`)
		for i, msg := range g.deployWarnings {
			key := ""
			if i < len(g.deployWarningKeys) {
				key = g.deployWarningKeys[i]
			}
			if key == "" {
				insert.WriteString("<p>⚠ " + html.EscapeString(msg) + "</p>")
			} else {
				insert.WriteString(`<p>⚠ <span data-i18n="` + key + `">` + html.EscapeString(msg) + `</span></p>`)
			}
		}
		insert.WriteString("</div>")
	}
	// 词典随页面一起下发：CSP 禁止内联脚本，也不新增静态路由。
	// 转义后放进惰性 <template>，由 app.js 读取；读取失败时页面保留中文。
	if dict, err := webFiles.ReadFile("web/i18n.json"); err == nil {
		insert.WriteString(`<template id="gw-i18n">` + html.EscapeString(string(dict)) + `</template>`)
	}
	bodyOpen := "<body>"
	if g.proxyPort != 0 {
		bodyOpen = `<body data-proxy-port="` + strconv.Itoa(g.proxyPort) + `">`
	}
	if bodyOpen != "<body>" || insert.Len() > 0 {
		page = strings.Replace(page, "<body>", bodyOpen+insert.String(), 1)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(page))
}
func (g *Gateway) requireAdminToken(w http.ResponseWriter, r *http.Request, login bool, failureMessage string) bool {
	values := r.Header.Values("X-Gateway-Token")
	if !login && len(values) == 0 {
		errorJSONCode(w, http.StatusUnauthorized, "login_required", failureMessage)
		return false
	}
	switch g.checkAdminToken(w, r, values) {
	case http.StatusOK:
		return true
	case http.StatusTooManyRequests:
		errorJSONCode(w, http.StatusTooManyRequests, "rate_limited", "认证尝试次数过多，请稍后再试")
	default:
		errorJSONCode(w, http.StatusUnauthorized, "invalid_token", failureMessage)
	}
	return false
}

func (g *Gateway) api(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/login" && r.Method == http.MethodPost {
		if !g.requireAdminToken(w, r, true, "管理员密钥不正确") {
			return
		}
		csrf := g.auth.login(w, r)
		responseJSON(w, 200, map[string]any{"ok": true, "csrf": csrf})
		return
	}
	csrf, hasSession := g.auth.adminSession(r)
	if r.URL.Path == "/api/logout" && r.Method == http.MethodPost {
		// 允许过期页面仅用有效 Cookie 退出，不要求 CSRF 头。
		if !hasSession && !g.requireAdminToken(w, r, false, "请先登录") {
			return
		}
		g.auth.logout(w, r)
		responseJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if hasSession && g.auth.matchSession(r, csrf) {
		g.auth.renewAdminSession(w, r, csrf)
	} else if !g.requireAdminToken(w, r, false, "请先输入管理员密钥") {
		return
	}
	if r.URL.Path == "/api/apps" {
		switch r.Method {
		case http.MethodGet:
			responseJSON(w, 200, g.db.list())
			return
		case http.MethodPost:
			var body struct {
				Name               string `json:"name"`
				Target             string `json:"target"`
				AutoDiscover       bool   `json:"autoDiscover"`
				CompatMode         bool   `json:"compatMode"`
				HistoryMode        bool   `json:"historyMode"`
				InsecureTLS        bool   `json:"insecureTLS"`
				AllowCascadeTokens bool   `json:"allowCascadeTokens"`
			}
			if err := readJSON(r, &body); err != nil {
				errorJSON(w, 400, err.Error())
				return
			}
			target, err := checkTarget(body.Target)
			if err != nil {
				errorJSON(w, 400, err.Error())
				return
			}
			if err := g.guard.checkURL(r.Context(), target); err != nil {
				errorJSON(w, 400, "不允许访问该目标: "+err.Error())
				return
			}
			app := Application{ID: newID(), Name: strings.TrimSpace(body.Name), Target: target, AutoDiscover: body.AutoDiscover, CompatMode: body.CompatMode, HistoryMode: body.HistoryMode, InsecureTLS: body.InsecureTLS, AllowCascadeTokens: body.AllowCascadeTokens, CreatedAt: time.Now(), Mappings: []Mapping{}}
			if len(app.Name) > 90 {
				errorJSON(w, 400, "名称过长")
				return
			}
			if app.Name == "" {
				app.Name = target
			}
			if err := g.db.put(app); err != nil {
				errorJSON(w, 500, err.Error())
				return
			}
			responseJSON(w, 201, app)
			return
		}
		errorJSONCode(w, 405, "unsupported_action", "不支持此操作")
		return
	}
	suffix := strings.TrimPrefix(r.URL.Path, "/api/apps/")
	pieces := strings.Split(suffix, "/")
	id := pieces[0]
	app, ok := g.db.get(id)
	if !ok {
		errorJSONCode(w, 404, "app_not_found", "应用不存在")
		return
	}
	if len(pieces) == 1 {
		switch r.Method {
		case http.MethodGet:
			responseJSON(w, 200, app)
			return
		case http.MethodDelete:
			if err := g.db.delete(id); err != nil {
				writeUpdateError(w, err)
				return
			}
			responseJSON(w, 200, map[string]bool{"ok": true})
			return
		case http.MethodPut:
			var body struct {
				Name               string `json:"name"`
				Target             string `json:"target"`
				AutoDiscover       bool   `json:"autoDiscover"`
				CompatMode         bool   `json:"compatMode"`
				HistoryMode        bool   `json:"historyMode"`
				InsecureTLS        bool   `json:"insecureTLS"`
				AllowCascadeTokens *bool  `json:"allowCascadeTokens"`
			}
			if err := readJSON(r, &body); err != nil {
				errorJSON(w, 400, err.Error())
				return
			}
			if strings.TrimSpace(body.Name) == "" || len(body.Name) > 90 {
				errorJSON(w, 400, "名称不能为空，且不得超过90个字符")
				return
			}
			var target string
			if strings.TrimSpace(body.Target) != "" {
				var err error
				target, err = checkTarget(body.Target)
				if err != nil {
					errorJSON(w, 400, err.Error())
					return
				}
				if err := g.guard.checkURL(r.Context(), target); err != nil {
					errorJSON(w, 400, "不允许访问该目标: "+err.Error())
					return
				}
			}
			updated, err := g.db.update(id, func(app *Application) error {
				if target != "" && target != app.Target {
					// 新目标需要管理员重新确认，不能沿用旧目标的凭据转发信任。
					app.Target = target
					app.AllowCascadeTokens = false
				} else if body.AllowCascadeTokens != nil {
					app.AllowCascadeTokens = *body.AllowCascadeTokens
				}
				app.Name = strings.TrimSpace(body.Name)
				app.AutoDiscover = body.AutoDiscover
				app.CompatMode = body.CompatMode
				app.HistoryMode = body.HistoryMode
				app.InsecureTLS = body.InsecureTLS
				return nil
			})
			if err != nil {
				writeUpdateError(w, err)
				return
			}
			responseJSON(w, 200, updated)
			return
		}
	}
	if len(pieces) == 2 && pieces[1] == "events" && r.Method == http.MethodGet {
		responseJSON(w, 200, g.db.events(id))
		return
	}
	if len(pieces) == 2 && pieces[1] == "maps" {
		if r.Method == http.MethodPost {
			var m Mapping
			if err := readJSON(r, &m); err != nil {
				errorJSON(w, 400, err.Error())
				return
			}
			cleaned, err := cleanMapping(m)
			if err != nil {
				errorJSON(w, 400, err.Error())
				return
			}
			if err := g.guard.checkURL(r.Context(), cleaned.To); err != nil {
				errorJSON(w, 400, "目标不在允许范围内: "+err.Error())
				return
			}
			_, err = g.db.update(id, func(app *Application) error {
				for _, existing := range app.Mappings {
					if existing.Kind == cleaned.Kind && existing.From == cleaned.From {
						return errMappingConflict
					}
				}
				app.Mappings = append(app.Mappings, cleaned)
				return nil
			})
			if err != nil {
				writeUpdateError(w, err)
				return
			}
			responseJSON(w, 201, cleaned)
			return
		}
	}
	if len(pieces) == 3 && pieces[1] == "maps" && r.Method == http.MethodDelete {
		_, err := g.db.update(id, func(app *Application) error {
			for i, m := range app.Mappings {
				if m.ID == pieces[2] {
					app.Mappings = slices.Delete(app.Mappings, i, i+1)
					return nil
				}
			}
			return errMappingNotFound
		})
		if err != nil {
			writeUpdateError(w, err)
			return
		}
		responseJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	errorJSONCode(w, 405, "unsupported_action", "不支持此操作")
}

var (
	errMappingNotFound = errors.New("规则不存在")
	errMappingConflict = errors.New("已存在相同匹配规则，请先删除旧规则")
)

func writeUpdateError(w http.ResponseWriter, err error) {
	status, key := http.StatusInternalServerError, "internal"
	switch err {
	case errAppNotFound:
		status, key = http.StatusNotFound, "app_not_found"
	case errMappingNotFound:
		status, key = http.StatusNotFound, "mapping_not_found"
	case errMappingConflict:
		status, key = http.StatusConflict, "mapping_conflict"
	}
	errorJSONCode(w, status, key, err.Error())
}

func (g *Gateway) debug(msg string, args ...any) { log.Printf("[gateway] "+msg, args...) }

func (g *Gateway) httpTransport(insecure bool) *http.Transport {
	g.transportOnce.Do(func() {
		makeTransport := func(skip bool) *http.Transport {
			return &http.Transport{
				Proxy:                 nil,
				DialContext:           g.guard.dial,
				MaxIdleConns:          256,
				MaxIdleConnsPerHost:   16,
				IdleConnTimeout:       60 * time.Second,
				TLSHandshakeTimeout:   8 * time.Second,
				ResponseHeaderTimeout: 35 * time.Second,
				ExpectContinueTimeout: time.Second,
				DisableCompression:    true,
				ForceAttemptHTTP2:     false,                                                               // WebSocket upgrades over HTTP/1.1.
				TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: skip}, // #nosec G402 - explicitly enabled by admin
			}
		}
		g.secureTransport = makeTransport(false)
		g.insecureTransport = makeTransport(true)
	})
	if insecure {
		return g.insecureTransport
	}
	return g.secureTransport
}
