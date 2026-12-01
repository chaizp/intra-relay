package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	pathpkg "path"
	"strconv"
	"strings"
	"time"
)

type routeInfo struct {
	app          Application
	sourceOrigin string
	upstream     *url.URL
	routeBase    string
	cookieTag    string
	appBase      string
	originalPath string
	publicOrigin string
	directTarget bool
	nextTokens   []string
}

func originOf(u *url.URL) string             { return u.Scheme + "://" + u.Host }
func encodeOrigin(origin string) string      { return base64.RawURLEncoding.EncodeToString([]byte(origin)) }
func appRoot(id string) string               { return "/p/" + id + "/" }
func appOriginPath(id, origin string) string { return appRoot(id) + "_o/" + encodeOrigin(origin) + "/" }
func joinURLPath(base, more string) string {
	if base == "" || base == "/" {
		if more == "" {
			return "/"
		}
		return "/" + strings.TrimPrefix(more, "/")
	}
	if more == "" || more == "/" {
		return base
	}
	return strings.TrimSuffix(base, "/") + "/" + strings.TrimPrefix(more, "/")
}

// remountCookiePath puts an upstream cookie inside the application's namespace.
// A chained gateway has already rendered its cookies with the outer mount path
// (see mountHeader), so a path that already sits under this namespace must be
// kept as it is instead of being prefixed a second time.
func remountCookiePath(base, path string) string {
	if base == "" || base == "/" {
		return path
	}
	if path == base || strings.HasPrefix(path, base+"/") {
		return path
	}
	return joinURLPath(base, path)
}

// trimDuplicateBase removes one leading copy of base from path when path
// already begins with the base as full path segments (base=/qz,
// path=/qz/components/x → /components/x). Sites mounted under a sub-path
// reference their own context-absolute URLs (/qz/...); after the bridge
// prefixes them with /p/<id>/ the request path repeats the target's mount
// path, and joining it again would double it to /qz/qz/....
func trimDuplicateBase(base, path string) string {
	base = "/" + strings.Trim(base, "/")
	if base == "/" {
		return path
	}
	if path == base {
		return "/"
	}
	if strings.HasPrefix(path, base+"/") {
		return path[len(base):]
	}
	return path
}
func stripQuery(s string) string {
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		return s[:i]
	}
	return s
}

// looksLikeNavigation reports whether the request is a top-level document
// navigation (Fetch Metadata, with an Accept fallback for older browsers).

const proxyTokenHeader = "X-Gateway-Proxy-Token"

func (g *Gateway) authorizeProxy(w http.ResponseWriter, r *http.Request) bool {
	if g.auth.authorized(r) {
		return true
	}
	values := r.Header.Values(proxyTokenHeader)
	if len(values) == 0 {
		http.Error(w, "代理访问未授权：请登录或提供有效的代理密钥", http.StatusUnauthorized)
		return false
	}
	switch g.checkAdminToken(w, r, values) {
	case http.StatusOK:
		return true
	case http.StatusTooManyRequests:
		http.Error(w, "认证尝试次数过多，请稍后再试", http.StatusTooManyRequests)
	default:
		http.Error(w, "代理访问未授权：请登录或提供有效的代理密钥", http.StatusUnauthorized)
	}
	return false
}

// isProxyCredentialHeader 包含当前层密钥和所有带编号的下级密钥头。
func isProxyCredentialHeader(name string) bool {
	name = strings.ToLower(name)
	base := strings.ToLower(proxyTokenHeader)
	return name == base || strings.HasPrefix(name, base+"-")
}

// nextProxyTokens 按下游层级顺序读取凭据，不使用它们验证当前层。
func nextProxyTokens(r *http.Request) ([]string, error) {
	for name := range r.Trailer {
		if isProxyCredentialHeader(name) {
			return nil, errors.New("代理密钥不能放在 HTTP Trailer 中")
		}
	}
	for _, value := range r.Header.Values("Trailer") {
		for _, name := range strings.Split(value, ",") {
			if isProxyCredentialHeader(strings.TrimSpace(name)) {
				return nil, errors.New("代理密钥不能放在 HTTP Trailer 中")
			}
		}
	}

	var tokens [maxGatewayHops]string
	var present [maxGatewayHops]bool
	last := 0
	prefix := strings.ToLower(proxyTokenHeader) + "-"
	for name, values := range r.Header {
		if !strings.HasPrefix(strings.ToLower(name), prefix) {
			continue
		}
		suffix := name[len(prefix):]
		index, err := strconv.Atoi(suffix)
		if err != nil || index < 1 || index >= maxGatewayHops || strconv.Itoa(index) != suffix {
			return nil, errors.New("下级网关密钥头编号无效")
		}
		if present[index] || len(values) != 1 || strings.TrimSpace(values[0]) == "" {
			return nil, errors.New("下级网关密钥头为空或重复")
		}
		present[index] = true
		tokens[index] = values[0]
		if index > last {
			last = index
		}
	}
	for i := 1; i <= last; i++ {
		if !present[i] {
			return nil, errors.New("下级网关密钥头编号必须连续")
		}
	}
	for _, value := range r.Header.Values("Connection") {
		for _, name := range strings.Split(value, ",") {
			name = strings.TrimSpace(name)
			for i := 1; i <= last; i++ {
				if strings.EqualFold(name, proxyTokenHeader+"-"+strconv.Itoa(i)) {
					return nil, errors.New("下级网关密钥头不能声明为逐跳头")
				}
			}
		}
	}
	return append([]string(nil), tokens[1:last+1]...), nil
}

func isNestedGatewayPath(path string) bool {
	if !strings.HasPrefix(path, "/p/") {
		return false
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(path, "/p/"), "/")
	return id != ""
}

func (g *Gateway) proxyRoute(w http.ResponseWriter, r *http.Request) {
	if !g.authorizeProxy(w, r) {
		return
	}
	nextTokens, err := nextProxyTokens(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/p/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}
	id := parts[0]
	app, ok := g.db.get(id)
	if !ok {
		http.NotFound(w, r)
		return
	}
	// A chained gateway forwards the mount path the browser uses to reach it,
	// so every URL this application renders carries the whole visible path
	// instead of only this gateway's own /p/{id}/ namespace.
	mount := mountPrefix(r)
	if len(parts) == 1 {
		if len(nextTokens) > 0 {
			http.Error(w, "下级网关凭据只能发送到可信网关的代理路径", http.StatusForbidden)
			return
		}
		url := mount + appRoot(id)
		if r.URL.RawQuery != "" {
			url += "?" + r.URL.RawQuery
		}
		http.Redirect(w, r, url, http.StatusTemporaryRedirect)
		return
	}
	tail := parts[1]
	// Normalize the tail before any matching or upstream resolution: collapse
	// dot segments so ".." can never reach the upstream path (it would bypass
	// path-prefix rules there). An empty tail (e.g. "/p/{id}/" or the escape
	// rescue rewriting to the app root) keeps serving the root document, as
	// it always did; only a non-empty tail is cleaned.
	if tail != "" {
		hadSlash := strings.HasSuffix(tail, "/")
		tail = pathpkg.Clean("/" + tail)
		if tail == "/" {
			tail = ""
		} else {
			tail = strings.TrimPrefix(tail, "/")
		}
		if hadSlash && tail != "" {
			tail += "/"
		}
		if strings.Contains(tail, "\x00") {
			http.NotFound(w, r)
			return
		}
	}
	if len(nextTokens) > 0 && (!app.AllowCascadeTokens || !isNestedGatewayPath("/"+tail)) {
		http.Error(w, "下级网关凭据只能发送到可信网关的代理路径", http.StatusForbidden)
		return
	}
	if tail == "_bridge.js" && r.Method == http.MethodGet {
		g.bridgeScript(w, r, app, mount)
		return
	}
	if tail == "_bridge/report" && r.Method == http.MethodPost {
		g.bridgeReport(w, r, app)
		return
	}
	info, err := g.resolveProxy(app, tail, r.URL.RawQuery, mount)
	if err != nil {
		g.db.record(id, Event{Type: "拒绝", From: stripQuery(tail), Message: err.Error(), Status: 403})
		http.Error(w, err.Error(), 403)
		return
	}
	if len(nextTokens) > 0 && !info.directTarget {
		http.Error(w, "下级网关凭据不能通过映射或自动发现转发", http.StatusForbidden)
		return
	}
	info.nextTokens = nextTokens
	// Enforce allowed ranges, even when a user created the app long ago.
	if err := g.guard.checkURL(r.Context(), info.upstream.String()); err != nil {
		g.db.record(id, Event{Type: "拒绝", From: tail, Message: err.Error(), Status: 403})
		http.Error(w, "不允许访问目标: "+err.Error(), 403)
		return
	}
	if r.TLS != nil {
		info.publicOrigin = "https://" + r.Host
	} else {
		info.publicOrigin = "http://" + r.Host
	}
	g.forward(w, r, info)
}

func (g *Gateway) resolveProxy(app Application, tail, query, mount string) (routeInfo, error) {
	front, err := url.Parse(app.Target)
	if err != nil {
		return routeInfo{}, err
	}
	out := routeInfo{app: app, sourceOrigin: originOf(front), routeBase: mount + appRoot(app.ID), appBase: mount + appRoot(app.ID)}
	if strings.HasPrefix(tail, "_o/") {
		originRest := strings.TrimPrefix(tail, "_o/")
		pair := strings.SplitN(originRest, "/", 2)
		if len(pair[0]) == 0 || len(pair[0]) > 1024 {
			return out, errors.New("无效的来源地址 ID")
		}
		original, err := base64.RawURLEncoding.DecodeString(pair[0])
		if err != nil {
			return out, errors.New("来源地址 ID 无法解码")
		}
		origin, err := checkOrigin(string(original))
		if err != nil {
			return out, err
		}
		out.sourceOrigin = origin
		out.routeBase = mount + appOriginPath(app.ID, origin)
		path := "/"
		if len(pair) == 2 {
			path = "/" + pair[1]
		}
		out.originalPath = path
		targetOrigin := origin
		found := false
		for _, m := range app.Mappings {
			if m.Kind == "origin" && m.From == origin {
				targetOrigin = m.To
				found = true
				break
			}
		}
		if !app.AutoDiscover && !found && origin != originOf(front) {
			return out, errors.New("未启用自动发现，且此地址没有人工映射")
		}
		target, err := url.Parse(targetOrigin)
		if err != nil {
			return out, err
		}
		target.Path = joinURLPath(target.Path, trimDuplicateBase(target.Path, path))
		out.upstream = target
	} else {
		path := "/" + tail
		out.originalPath = path
		target := front
		var matched *Mapping
		for i := range app.Mappings {
			m := &app.Mappings[i]
			if m.Kind == "path" && (path == m.From || strings.HasPrefix(path, m.From+"/")) {
				if matched == nil || len(m.From) > len(matched.From) {
					matched = m
				}
			}
		}
		if matched != nil {
			target, err = url.Parse(matched.To)
			if err != nil {
				return out, err
			}
			// A target with no path keeps the full original /api/... path.
			// An explicit target path replaces the matched prefix.
			if target.Path == "" || target.Path == "/" {
				target.Path = path
			} else {
				target.Path = joinURLPath(target.Path, strings.TrimPrefix(path, matched.From))
			}
		} else {
			// A non-root initial target is treated as an application base path.
			path = trimDuplicateBase(target.Path, path)
			target.Path = joinURLPath(target.Path, path)
			out.directTarget = true
		}
		out.upstream = target
	}
	if query != "" {
		if out.upstream.RawQuery != "" {
			out.upstream.RawQuery += "&"
		}
		out.upstream.RawQuery += query
	}
	// Cookie names get namespaced per physical backend and application.
	h := sha256.Sum256([]byte(app.ID + "|" + originOf(out.upstream)))
	out.cookieTag = "g" + hex.EncodeToString(h[:5]) + "_"
	return out, nil
}

// setForwardedHeaders replaces the client-supplied forwarding headers with
// gateway-observed values: the gateway is the trust boundary, so an upstream
// that honors X-Forwarded-* must never see client-forged entries (the stdlib
// SetXForwarded would APPEND the observed IP to a client-supplied chain).
func setForwardedHeaders(pr *httputil.ProxyRequest, target *url.URL) {
	clientIP, _, err := net.SplitHostPort(pr.In.RemoteAddr)
	if err != nil {
		clientIP = pr.In.RemoteAddr
	}
	pr.Out.Header.Del("Forwarded")
	pr.Out.Header.Del("X-Forwarded-For")
	pr.Out.Header.Del("X-Real-IP")
	if clientIP != "" {
		pr.Out.Header.Set("X-Forwarded-For", clientIP)
		pr.Out.Header.Set("X-Real-IP", clientIP)
	}
	if pr.In.Host != "" {
		pr.Out.Header.Set("X-Forwarded-Host", pr.In.Host)
	}
	proto := "http"
	if pr.In.TLS != nil {
		proto = "https"
	}
	pr.Out.Header.Set("X-Forwarded-Proto", proto)
	// Never leak gateway credentials to the upstream: these headers are
	// gateway-internal, and an upstream that parses the same names would
	// otherwise receive live admin session material. The two exceptions are
	// the CALLER's credentials for a chained gateway: the visitor typed them
	// for the inner gateway, and that gateway needs them to authenticate the
	// very request it is receiving through the outer one.
	// 代理认证头只供当前网关使用，即使请求已通过 Cookie 认证也不能转发。
	pr.Out.Header.Del(proxyTokenHeader)
	for k := range pr.Out.Header {
		if !strings.HasPrefix(k, "X-Gateway-") {
			continue
		}
		switch k {
		case "X-Gateway-Session", "X-Gateway-Token":
			continue
		}
		pr.Out.Header.Del(k)
	}
}

func (g *Gateway) forward(w http.ResponseWriter, r *http.Request, info routeInfo) {
	target := info.upstream
	transport := g.httpTransport(info.app.InsecureTLS)
	start := time.Now()
	proxy := &httputil.ReverseProxy{
		Transport:     transport,
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme = target.Scheme
			pr.Out.URL.Host = target.Host
			pr.Out.URL.Path = target.Path
			pr.Out.URL.RawPath = ""
			pr.Out.URL.RawQuery = target.RawQuery
			pr.Out.Host = target.Host
			// Record this gateway in the traversal chain: the next gateway
			// (or this one, if the request loops back) can tell a cascade from
			// a loop by looking for its own instance ID in the chain.
			chain := append(hopChain(pr.In), g.instance())
			pr.Out.Header.Set(hopHeader, strings.Join(chain, ","))
			// A chained gateway is served under this application's namespace, so
			// it must render its URLs with that outer mount path prepended:
			// otherwise both layers prefix the same reference and a nested
			// page's requests keep growing one /p/<app>/ segment per hop.
			pr.Out.Header.Set(mountHeader, strings.TrimSuffix(info.routeBase, "/"))
			pr.Out.Header.Set("Accept-Encoding", "identity")
			// Never forward gateway session cookies or another target's cookies.
			cookieList := []string{}
			for _, cookie := range pr.In.Cookies() {
				if strings.HasPrefix(cookie.Name, info.cookieTag) {
					originalName := strings.TrimPrefix(cookie.Name, info.cookieTag)
					if originalName != "" {
						cookieList = append(cookieList, originalName+"="+cookie.Value)
					}
				}
			}
			pr.Out.Header.Del("Cookie")
			if len(cookieList) > 0 {
				pr.Out.Header.Set("Cookie", strings.Join(cookieList, "; "))
			}
			// Applications with CSRF checks frequently require their original Origin/Referer.
			if pr.Out.Header.Get("Origin") != "" {
				pr.Out.Header.Set("Origin", originOf(target))
			}
			if pr.Out.Header.Get("Referer") != "" {
				pr.Out.Header.Set("Referer", originOf(target)+target.Path)
			}
			setForwardedHeaders(pr, target)
			for name := range pr.Out.Trailer {
				if isProxyCredentialHeader(name) {
					delete(pr.Out.Trailer, name)
				}
			}
			// 当前层凭据已剥离；仅在可信下级网关路由上重建后续凭据。
			for i, token := range info.nextTokens {
				name := proxyTokenHeader
				if i > 0 {
					name += "-" + strconv.Itoa(i)
				}
				pr.Out.Header.Set(name, token)
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			g.db.record(info.app.ID, Event{Type: "转发", From: info.sourceOrigin + info.originalPath, To: originOf(target) + target.Path, Status: resp.StatusCode, Message: time.Since(start).Round(time.Millisecond).String()})
			return rewriteResponse(resp, info)
		},
		ErrorHandler: func(rw http.ResponseWriter, req *http.Request, err error) {
			msg := err.Error()
			g.db.record(info.app.ID, Event{Type: "失败", From: info.sourceOrigin + info.originalPath, To: originOf(target) + target.Path, Status: 502, Message: msg})
			log.Printf("转发失败 [%s]: %v", info.app.ID, err)
			http.Error(rw, "代理目标连接失败: "+msg, http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

func (g *Gateway) bridgeScript(w http.ResponseWriter, r *http.Request, app Application, mount string) {
	contextOrigin := r.URL.Query().Get("context")
	main, err := url.Parse(app.Target)
	if err != nil {
		http.Error(w, "目标地址错误", 500)
		return
	}
	root := mount + appRoot(app.ID)
	routeBase := root
	if contextOrigin != "" && contextOrigin != originOf(main) {
		origin, err := checkOrigin(contextOrigin)
		if err != nil {
			http.Error(w, "context 错误", 400)
			return
		}
		routeBase = mount + appOriginPath(app.ID, origin)
	}
	aliases := make([]string, 0)
	for _, m := range app.Mappings {
		if m.Kind == "origin" {
			aliases = append(aliases, m.From)
		}
	}
	cfg := map[string]any{
		"appID": app.ID, "root": root, "base": routeBase,
		"mainOrigin": originOf(main), "aliases": aliases, "auto": app.AutoDiscover,
		"hist":      app.HistoryMode,
		"cookieTag": cookieTag(app.ID, physicalOriginForRoute(app, contextOrigin)),
	}
	jsonCfg, err := json.Marshal(cfg)
	if err != nil {
		http.Error(w, "JSON 错误", 500)
		return
	}
	script, err := webFiles.ReadFile("web/bridge.js")
	if err != nil {
		http.Error(w, "script 错误", 500)
		return
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = fmt.Fprintf(w, "(function(){\nconst GATEWAY_CONFIG=%s;\n", jsonCfg)
	_, _ = w.Write(script)
	_, _ = io.WriteString(w, "\n})();")
}
func physicalOriginForRoute(app Application, sourceOrigin string) string {
	front, _ := url.Parse(app.Target)
	if sourceOrigin == "" || sourceOrigin == originOf(front) {
		return originOf(front)
	}
	for _, m := range app.Mappings {
		if m.Kind == "origin" && m.From == sourceOrigin {
			to, err := url.Parse(m.To)
			if err == nil {
				return originOf(to)
			}
		}
	}
	return sourceOrigin
}
func cookieTag(appID, origin string) string {
	h := sha256.Sum256([]byte(appID + "|" + origin))
	return "g" + hex.EncodeToString(h[:5]) + "_"
}
func (g *Gateway) bridgeReport(w http.ResponseWriter, r *http.Request, app Application) {
	var body struct {
		From    string `json:"from"`
		To      string `json:"to"`
		Type    string `json:"type"`
		Message string `json:"message"`
	}
	if err := readJSON(r, &body); err != nil {
		errorJSON(w, 400, err.Error())
		return
	}
	g.db.record(app.ID, Event{Type: "浏览器:" + body.Type, From: stripQuery(body.From), To: stripQuery(body.To), Message: body.Message})
	responseJSON(w, 200, map[string]bool{"ok": true})
}

// Buffer small HTML/CSS only; all other responses including SSE and websocket
// streams pass directly through without waiting for the body to finish.
func rewriteResponse(resp *http.Response, info routeInfo) error {
	if resp.StatusCode == http.StatusSwitchingProtocols {
		return nil
	}
	if location := resp.Header.Get("Location"); location != "" {
		resp.Header.Set("Location", rewriteLocation(location, info))
	}
	if refresh := resp.Header.Get("Refresh"); refresh != "" {
		resp.Header.Set("Refresh", rewriteRefresh(refresh, info))
	}
	originalCookies := resp.Cookies()
	if len(originalCookies) > 0 {
		resp.Header.Del("Set-Cookie")
		for _, cookie := range originalCookies {
			cookie.Name = info.cookieTag + cookie.Name
			cookie.Domain = ""
			cookie.Path = remountCookiePath(strings.TrimSuffix(info.routeBase, "/"), cookie.Path)
			// Rewritten requests are same-origin to the gateway.
			if cookie.SameSite == http.SameSiteNoneMode {
				cookie.SameSite = http.SameSiteLaxMode
			}
			// HTTP gateways cannot store Secure cookies. Keeping it is safer
			// than silently removing the original upstream restriction.
			resp.Header.Add("Set-Cookie", cookie.String())
		}
	}
	if info.app.CompatMode {
		// Compatibility tradeoff: CSP can prohibit gateway script injection.
		resp.Header.Del("Content-Security-Policy")
		resp.Header.Del("Content-Security-Policy-Report-Only")
		resp.Header.Del("Cross-Origin-Embedder-Policy")
	}
	typ := strings.ToLower(strings.Split(resp.Header.Get("Content-Type"), ";")[0])
	isJS := typ == "application/javascript" || typ == "text/javascript" || typ == "application/x-javascript"
	needsJSRewrite := false
	if isJS {
		for _, m := range info.app.Mappings {
			if m.Kind == "origin" && m.ForceText {
				needsJSRewrite = true
				break
			}
		}
	}
	// Compatibility mode also repairs bundles that hard-code the site root as
	// their webpack public path; without that their asset URLs escape /p/<id>/.
	rewriteJS := isJS && (info.app.CompatMode || needsJSRewrite)
	if !(typ == "text/html" || typ == "text/css" || typ == "application/xhtml+xml" || rewriteJS) || resp.Body == nil {
		return nil
	}
	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" && encoding != "gzip" {
		return nil
	}
	const sizeLimit = 8 * 1024 * 1024
	original := resp.Body
	data, err := io.ReadAll(io.LimitReader(original, sizeLimit+1))
	if err != nil {
		return err
	}
	if len(data) > sizeLimit {
		resp.Body = &combinedReader{Reader: io.MultiReader(bytes.NewReader(data), original), Closer: original}
		return nil
	}
	_ = original.Close()
	raw := data
	if encoding == "gzip" {
		gz, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return err
		}
		decompressed, err := io.ReadAll(io.LimitReader(gz, sizeLimit+1))
		_ = gz.Close()
		if err != nil {
			return err
		}
		if len(decompressed) > sizeLimit {
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			return nil
		}
		data = decompressed
	}
	content := string(data)
	if typ == "text/html" || typ == "application/xhtml+xml" {
		content = rewriteHTML(content, info)
		// Some single-page apps build their webpack runtime INLINE in the HTML
		// (`e.p="/",e.oe=...`); repair that root public path exactly like the
		// external bundle case so lazily loaded chunks stay inside the app.
		content = rewriteJSPublicPath(content, info)
		bridgeSrc := appRoot(info.app.ID) + "_bridge.js?context=" + url.QueryEscape(info.sourceOrigin)
		inject := `<script src="` + bridgeSrc + `"></script>`
		content = insertBridge(content, inject)
	} else if typ == "text/css" {
		content = rewriteCSS(content, info)
	} else if rewriteJS {
		adapted := rewriteJSPublicPath(content, info)
		if needsJSRewrite {
			adapted = rewriteJSLiterals(adapted, info)
		}
		if adapted == content {
			// Nothing to adapt: hand the original bytes through untouched so the
			// upstream caching headers stay valid.
			resp.Body = io.NopCloser(bytes.NewReader(raw))
			return nil
		}
		content = adapted
	}
	rewritten := []byte(content)
	resp.Body = io.NopCloser(bytes.NewReader(rewritten))
	resp.ContentLength = int64(len(rewritten))
	resp.Header.Set("Content-Length", strconv.Itoa(len(rewritten)))
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("ETag")
	resp.Header.Del("Content-MD5")
	resp.Header.Del("Accept-Ranges")
	resp.Header.Set("Cache-Control", "no-store")
	return nil
}

type combinedReader struct {
	io.Reader
	io.Closer
}
