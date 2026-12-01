package main

import (
	"bufio"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestGateway(t *testing.T, token string) (*Gateway, *httptest.Server) {
	t.Helper()
	guard, err := newGuard(defaultAllow)
	if err != nil {
		t.Fatal(err)
	}
	db, err := newDB(t.TempDir() + "/gateway-data.json")
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{db: db, guard: guard, auth: newAuth(token), loginGuard: newLoginGuard(), adminToken: token}
	server := httptest.NewServer(http.HandlerFunc(g.route))
	t.Cleanup(server.Close)
	return g, server
}

func doRequest(t *testing.T, client *http.Client, method, urlStr, token, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(method, urlStr, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("X-Gateway-Token", token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
func readBody(t *testing.T, r *http.Response) string {
	t.Helper()
	defer r.Body.Close()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFrontAndIndependentBackend(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/users" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"name":"鐙珛 API 姝ｅ父"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer api.Close()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "script-src 'none'")
			fmt.Fprintf(w, `<!doctype html><html><head><link href="/style.css"></head><body><img src="/logo.png"><script src="/app.js"></script></body></html>`)
		case "/style.css":
			w.Header().Set("Content-Type", "text/css")
			fmt.Fprint(w, `body{background:url('/logo.png')}`)
		case "/app.js":
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprintf(w, `fetch('%s/api/users')`, api.URL)
		case "/logo.png":
			w.Header().Set("Content-Type", "image/png")
			fmt.Fprint(w, "PNG")
		case "/jump":
			w.Header().Set("Location", api.URL+"/api/users")
			w.WriteHeader(http.StatusFound)
		case "/cookie":
			http.SetCookie(w, &http.Cookie{Name: "session", Value: "123", Path: "/"})
			w.Write([]byte("ok"))
		case "/echo-cookie":
			fmt.Fprint(w, r.Header.Get("Cookie"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer front.Close()
	g, sv := newTestGateway(t, "unit-token")
	app := Application{ID: "abc123", Name: "front", Target: front.URL, AutoDiscover: true, CompatMode: true}
	if err := g.db.put(app); err != nil {
		t.Fatal(err)
	}
	// Authorize proxy requests with a properly signed cookie.
	w := httptest.NewRecorder()
	g.auth.login(w, httptest.NewRequest("POST", sv.URL+"/api/login", nil))
	cookie := w.Result().Cookies()[0]
	client := &http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(method, path string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest(method, sv.URL+path, nil)
		r.AddCookie(cookie)
		response, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	r := request("GET", "/p/abc123/")
	html := readBody(t, r)
	if !strings.Contains(html, "/p/abc123/_bridge.js") || !strings.Contains(html, `href="/p/abc123/style.css"`) || !strings.Contains(html, `src="/p/abc123/app.js"`) {
		t.Fatalf("html rewrite failed: %s", html)
	}
	if r.Header.Get("Content-Security-Policy") != "" {
		t.Fatal("compat mode should remove conflicting CSP")
	}
	js := readBody(t, request("GET", "/p/abc123/_bridge.js?context="+url.QueryEscape(front.URL)))
	if !strings.Contains(js, `"auto":true`) || !strings.Contains(js, "function mapURL") {
		t.Fatal("missing browser shim")
	}
	css := readBody(t, request("GET", "/p/abc123/style.css"))
	if !strings.Contains(css, "/p/abc123/logo.png") {
		t.Fatalf("css rewrite failed: %s", css)
	}
	encoded := base64.RawURLEncoding.EncodeToString([]byte(api.URL))
	r = request("GET", "/p/abc123/_o/"+encoded+"/api/users")
	if r.StatusCode != 200 || !strings.Contains(readBody(t, r), "鐙珛 API 姝ｅ父") {
		t.Fatal("separate API proxy failed")
	}
	r = request("GET", "/p/abc123/jump")
	if r.StatusCode != http.StatusFound || !strings.Contains(r.Header.Get("Location"), "/p/abc123/_o/") {
		t.Fatalf("redirect rewrite failed: %v", r.Header.Get("Location"))
	}
	_ = r.Body.Close()
	r = request("GET", "/p/abc123/cookie")
	responseCookies := r.Cookies()
	_ = r.Body.Close()
	// One is the rewritten upstream cookie; the other is the __gw_hint
	// migration the gateway attaches to /p/ responses missing it.
	var rewritten *http.Cookie
	for _, c := range responseCookies {
		if strings.HasPrefix(c.Name, "g") && strings.HasSuffix(c.Name, "session") {
			rewritten = c
		} else if c.Name != "__gw_hint" {
			t.Fatalf("unexpected cookie on /p/ response: %#v", c)
		}
	}
	if rewritten == nil || len(responseCookies) != 2 {
		t.Fatalf("cookie rewrite failed: %#v", responseCookies)
	}
	r2, _ := http.NewRequest("GET", sv.URL+"/p/abc123/echo-cookie", nil)
	r2.AddCookie(cookie)
	r2.AddCookie(rewritten)
	echoed, err := client.Do(r2)
	if err != nil {
		t.Fatal(err)
	}
	if got := readBody(t, echoed); got != "session=123" {
		t.Fatalf("upstream cookie wrong: %s", got)
	}
}

func TestSecurityAndPathMapping(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/ping" {
			http.Error(w, "bad path", 404)
			return
		}
		fmt.Fprint(w, "pong")
	}))
	defer api.Close()
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "front") }))
	defer front.Close()
	g, sv := newTestGateway(t, "my-token")
	client := sv.Client()
	app := Application{ID: "test", Target: front.URL, Name: "t", AutoDiscover: false}
	if err := g.db.put(app); err != nil {
		t.Fatal(err)
	}
	if r := doRequest(t, client, "GET", sv.URL+"/p/test/", "", ""); r.StatusCode != 401 {
		t.Fatal("proxy should require session")
	} else {
		r.Body.Close()
	}
	if r := doRequest(t, client, "GET", sv.URL+"/api/apps", "", ""); r.StatusCode != 401 {
		t.Fatal("admin API should require token")
	} else {
		r.Body.Close()
	}
	// API login / session, backend manual path rules.
	r := doRequest(t, client, "POST", sv.URL+"/api/login", "my-token", "")
	cookies := r.Cookies()
	r.Body.Close()
	encoded := base64.RawURLEncoding.EncodeToString([]byte(api.URL))
	req, _ := http.NewRequest("GET", sv.URL+"/p/test/_o/"+encoded+"/api/ping", nil)
	req.AddCookie(cookies[0])
	denied, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if denied.StatusCode != 403 {
		t.Fatalf("auto-discover disabled should reject unknown origin, got %d", denied.StatusCode)
	}
	denied.Body.Close()
	body, _ := json.Marshal(Mapping{Kind: "path", From: "/api", To: api.URL})
	r = doRequest(t, client, "POST", sv.URL+"/api/apps/test/maps", "my-token", string(body))
	if r.StatusCode != 201 {
		t.Fatalf("mapping creation: %s", readBody(t, r))
	}
	r.Body.Close()
	req, _ = http.NewRequest("GET", sv.URL+"/p/test/api/ping", nil)
	req.AddCookie(cookies[0])
	proxied, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if body := readBody(t, proxied); body != "pong" {
		t.Fatalf("mapped path did not hit API: %s", body)
	}
	// 169.254/16 is explicitly denied even if the app tries to target metadata.
	if err := g.guard.checkURL(req.Context(), "http://169.254.169.254/latest/meta-data"); err == nil {
		t.Fatal("metadata address must be blocked")
	}
	if err := g.guard.checkURL(req.Context(), "http://8.8.8.8"); err == nil {
		t.Fatal("public ip should be blocked by default")
	}
}

func TestAdminSession(t *testing.T) {
	g, sv := newTestGateway(t, "sekrit")
	client := sv.Client()
	// Login returns the csrf and sets the admin session cookie.
	r := doRequest(t, client, "POST", sv.URL+"/api/login", "sekrit", "")
	if r.StatusCode != 200 {
		t.Fatalf("login: %s", readBody(t, r))
	}
	var loginBody struct {
		OK   bool   `json:"ok"`
		CSRF string `json:"csrf"`
	}
	if err := json.NewDecoder(r.Body).Decode(&loginBody); err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if !loginBody.OK || loginBody.CSRF == "" {
		t.Fatal("login must return ok and csrf")
	}
	var adminCookie *http.Cookie
	for _, c := range r.Cookies() {
		if c.Name == "__gw_admin" {
			adminCookie = c
		}
	}
	if adminCookie == nil {
		t.Fatal("login must set __gw_admin")
	}
	sessionReq := func(cookie *http.Cookie, csrf string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", sv.URL+"/api/apps", nil)
		req.AddCookie(cookie)
		if csrf != "" {
			req.Header.Set("X-Gateway-Session", csrf)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// Cookie + csrf works without the master token, and slides the expiry.
	res := sessionReq(adminCookie, loginBody.CSRF)
	if res.StatusCode != 200 {
		t.Fatalf("session request: %s", readBody(t, res))
	}
	var renewed *http.Cookie
	for _, c := range res.Cookies() {
		if c.Name == "__gw_admin" {
			renewed = c
		}
	}
	res.Body.Close()
	if renewed == nil {
		t.Fatal("authenticated activity must re-issue the session cookie")
	}
	expOf := func(val string) int64 {
		parts := strings.Split(val, ".")
		n, _ := strconv.ParseInt(parts[2], 10, 64)
		return n
	}
	if expOf(renewed.Value) < expOf(adminCookie.Value) {
		t.Fatal("renewed session must not expire earlier")
	}
	adminCookie = renewed
	// Cookie alone, wrong csrf, and a validly signed but expired cookie all fail.
	if res := sessionReq(adminCookie, ""); res.StatusCode != 401 {
		t.Fatalf("cookie without csrf must be rejected, got %d", res.StatusCode)
	} else {
		res.Body.Close()
	}
	if res := sessionReq(adminCookie, "wrong"); res.StatusCode != 401 {
		t.Fatalf("wrong csrf must be rejected, got %d", res.StatusCode)
	} else {
		res.Body.Close()
	}
	expired := &http.Cookie{Name: "__gw_admin", Value: "admin.abc.1." + g.auth.sign("admin.abc.1")}
	if res := sessionReq(expired, "abc"); res.StatusCode != 401 {
		t.Fatalf("expired session must be rejected, got %d", res.StatusCode)
	} else {
		res.Body.Close()
	}
	// Logout revokes the presented session and clears every cookie.
	req, _ := http.NewRequest("POST", sv.URL+"/api/logout", nil)
	req.AddCookie(adminCookie)
	req.Header.Set("X-Gateway-Session", loginBody.CSRF)
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 {
		t.Fatalf("logout: %s", readBody(t, res))
	}
	cleared := map[string]bool{}
	for _, c := range res.Cookies() {
		if c.MaxAge < 0 {
			cleared[c.Name] = true
		}
	}
	res.Body.Close()
	for _, name := range []string{"__gw_admin", "__gw_access", "__gw_hint"} {
		if !cleared[name] {
			t.Fatalf("logout must clear %s", name)
		}
	}
	if res := sessionReq(adminCookie, loginBody.CSRF); res.StatusCode != 401 {
		t.Fatalf("revoked session must be rejected, got %d", res.StatusCode)
	} else {
		res.Body.Close()
	}
	// Master header still works after logout, and can also log out.
	if r := doRequest(t, client, "GET", sv.URL+"/api/apps", "sekrit", ""); r.StatusCode != 200 {
		t.Fatalf("master header must keep working: %s", readBody(t, r))
	} else {
		r.Body.Close()
	}
	if r := doRequest(t, client, "POST", sv.URL+"/api/logout", "sekrit", ""); r.StatusCode != 200 {
		t.Fatalf("logout with master header: %s", readBody(t, r))
	} else {
		r.Body.Close()
	}
	if r := doRequest(t, client, "POST", sv.URL+"/api/logout", "", ""); r.StatusCode != 401 {
		t.Fatalf("logout without any credential must be rejected, got %d", r.StatusCode)
	} else {
		r.Body.Close()
	}
}

func TestUpdateTarget(t *testing.T) {
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "old") }))
	defer old.Close()
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "new") }))
	defer fresh.Close()
	g, sv := newTestGateway(t, "tok")
	client := sv.Client()
	if err := g.db.put(Application{ID: "up", Target: old.URL, Name: "t"}); err != nil {
		t.Fatal(err)
	}
	// PUT without target keeps the existing address.
	r := doRequest(t, client, "PUT", sv.URL+"/api/apps/up", "tok", `{"name":"t2"}`)
	if r.StatusCode != 200 {
		t.Fatalf("update without target: %s", readBody(t, r))
	}
	r.Body.Close()
	if app, _ := g.db.get("up"); app.Target != old.URL {
		t.Fatalf("target must stay when omitted, got %s", app.Target)
	}
	// PUT with a valid new target switches the backend.
	r = doRequest(t, client, "PUT", sv.URL+"/api/apps/up", "tok", fmt.Sprintf(`{"name":"t2","target":%q}`, fresh.URL))
	if r.StatusCode != 200 {
		t.Fatalf("update target: %s", readBody(t, r))
	}
	r.Body.Close()
	if app, _ := g.db.get("up"); app.Target != fresh.URL {
		t.Fatalf("target not updated, got %s", app.Target)
	}
	// Invalid scheme and guard-blocked host are rejected, target unchanged.
	for _, bad := range []string{`{"name":"t3","target":"ftp://example.com"}`, `{"name":"t4","target":"http://8.8.8.8"}`} {
		r := doRequest(t, client, "PUT", sv.URL+"/api/apps/up", "tok", bad)
		if r.StatusCode != 400 {
			t.Fatalf("bad target should 400, got %d: %s", r.StatusCode, readBody(t, r))
		}
		r.Body.Close()
	}
	if app, _ := g.db.get("up"); app.Target != fresh.URL {
		t.Fatalf("rejected updates must not change target, got %s", app.Target)
	}
	// The proxy now reaches the new backend.
	r = doRequest(t, client, "POST", sv.URL+"/api/login", "tok", "")
	cookies := r.Cookies()
	r.Body.Close()
	req, _ := http.NewRequest("GET", sv.URL+"/p/up/", nil)
	req.AddCookie(cookies[0])
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if body := readBody(t, res); body != "new" {
		t.Fatalf("proxy should hit the updated target, got %q", body)
	}
}

func TestAliasAndForcedJSLiteralRewrite(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			fmt.Fprint(w, "pong")
			return
		}
		if r.URL.Path == "/app.js" {
			w.Header().Set("Content-Type", "application/javascript")
			fmt.Fprint(w, `window.location.href="http://unresolved.example.com:9000/dashboard";`)
			return
		}
		http.NotFound(w, r)
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "token")
	app := Application{ID: "xyz", Target: backend.URL, Name: "alias test", AutoDiscover: true, CompatMode: true, Mappings: []Mapping{{ID: "rule", Kind: "origin", From: "http://unresolved.example.com:9000", To: backend.URL, ForceText: true}}}
	if err := g.db.put(app); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	g.auth.login(w, httptest.NewRequest("POST", "/api/login", nil))
	cookie := w.Result().Cookies()[0]
	request := func(path string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest("GET", sv.URL+path, nil)
		r.AddCookie(cookie)
		resp, err := sv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	r := request("/p/xyz/_o/" + base64.RawURLEncoding.EncodeToString([]byte("http://unresolved.example.com:9000")) + "/api/ping")
	if res := readBody(t, r); res != "pong" {
		t.Errorf("manual hostname alias failed: %s", res)
	}
	r = request("/p/xyz/app.js")
	js := readBody(t, r)
	if strings.Contains(js, "http://unresolved.example.com:9000") || !strings.Contains(js, sv.URL+"/p/xyz/_o/") {
		t.Errorf("manual JS literal fallback failed: %s", js)
	}
}

func TestWebSocketUpgradeAndSSE(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("no hijacker")
				return
			}
			conn, buf, err := hj.Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
			_ = buf.Flush()
			_, _ = conn.Write([]byte{0x81, 0x05, 'h', 'e', 'l', 'l', 'o'})
			return
		}
		if r.URL.Path == "/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: alive\n\n")
			w.(http.Flusher).Flush()
			return
		}
		http.NotFound(w, r)
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "token")
	if err := g.db.put(Application{ID: "stream", Name: "streams", Target: backend.URL, AutoDiscover: true}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	g.auth.login(w, httptest.NewRequest("POST", "/api/login", nil))
	cookie := w.Result().Cookies()[0]
	r, _ := http.NewRequest("GET", sv.URL+"/p/stream/events", nil)
	r.AddCookie(cookie)
	resp, err := sv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Header.Get("Content-Type") != "text/event-stream" || readBody(t, resp) != "data: alive\n\n" {
		t.Fatal("SSE stream broken")
	}
	parsed, _ := url.Parse(sv.URL)
	conn, err := net.Dial("tcp", parsed.Host)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(6 * time.Second))
	fmt.Fprintf(conn, "GET /p/stream/ws HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\nCookie: %s=%s\r\n\r\n", parsed.Host, cookie.Name, cookie.Value)
	reader := bufio.NewReader(conn)
	status, err := reader.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("websocket proxy upgrade failed: %s", status)
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	frame := make([]byte, 7)
	if _, err := io.ReadFull(reader, frame); err != nil {
		t.Fatal(err)
	}
	if string(frame[2:]) != "hello" {
		t.Fatalf("websocket upstream frame not tunneled: %q", frame)
	}
}

func TestWebpackPublicPathRewrite(t *testing.T) {
	info := routeInfo{app: Application{ID: "abc"}, routeBase: appRoot("abc")}
	cases := []struct{ name, in, want string }{
		{"root", `t.p="/",t.oe=function(t){throw t},t(t.s=304)`, `t.p="/p/abc/",t.oe=function(t){throw t},t(t.s=304)`},
		{"subpath", `t.p="/sub/",t.oe=x`, `t.p="/p/abc/sub/",t.oe=x`},
		{"single quotes", `t.p='/',t.oe=x`, `t.p='/p/abc/',t.oe=x`},
		{"already routed", `t.p="/p/abc/",t.oe=x`, `t.p="/p/abc/",t.oe=x`},
		{"absolute origin", `t.p="http://cdn.example.com/x/",t.oe=x`, `t.p="http://cdn.example.com/x/",t.oe=x`},
		{"protocol relative", `t.p="//cdn.example.com/x/",t.oe=x`, `t.p="//cdn.example.com/x/",t.oe=x`},
		{"relative public path", `t.p="",t.oe=x`, `t.p="",t.oe=x`},
		// No `.oe` tail: an ordinary property, not the webpack runtime.
		{"not webpack runtime", `o.p="/",o.other=1`, `o.p="/",o.other=1`},
	}
	for _, c := range cases {
		if got := rewriteJSPublicPath(c.in, info); got != c.want {
			t.Errorf("%s: rewriteJSPublicPath(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}

func TestCompatJSAssetBaseThroughGateway(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		switch r.URL.Path {
		case "/index.js":
			w.Header().Set("ETag", `"bundle-v1"`)
			fmt.Fprint(w, `!function(e){e.p="/",e.oe=function(t){throw t},e(e.s=1)}([]);e.exports=r.p+"static/bg.jpg"`)
		case "/plain.js":
			// No webpack runtime: must pass through untouched and stay cacheable.
			w.Header().Set("ETag", `"plain-v1"`)
			w.Header().Set("Cache-Control", "max-age=60")
			fmt.Fprint(w, `console.log("plain")`)
		case "/strict.js":
			fmt.Fprint(w, `e.p="/",e.oe=x`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "token")
	if err := g.db.put(Application{ID: "wp", Name: "webpack", Target: backend.URL, AutoDiscover: true, CompatMode: true}); err != nil {
		t.Fatal(err)
	}
	// Same backend, but without compatibility mode: no JS adaption at all.
	if err := g.db.put(Application{ID: "strict", Name: "strict", Target: backend.URL, AutoDiscover: true}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	g.auth.login(w, httptest.NewRequest("POST", "/api/login", nil))
	cookie := w.Result().Cookies()[0]
	request := func(path string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest("GET", sv.URL+path, nil)
		r.AddCookie(cookie)
		resp, err := sv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	r := request("/p/wp/index.js")
	js := readBody(t, r)
	if !strings.Contains(js, `e.p="/p/wp/"`) || strings.Contains(js, `e.p="/"`) {
		t.Fatalf("webpack public path not rewritten: %s", js)
	}
	if r.Header.Get("Cache-Control") != "no-store" || r.Header.Get("ETag") != "" {
		t.Fatalf("rewritten bundle must not be cached: %#v", r.Header)
	}
	r = request("/p/wp/plain.js")
	if body := readBody(t, r); body != `console.log("plain")` {
		t.Fatalf("unmatched bundle must pass through byte-for-byte: %s", body)
	}
	if got := r.Header.Get("Cache-Control"); got != "max-age=60" {
		t.Fatalf("unmatched bundle should keep upstream caching, got %q", got)
	}
	if got := r.Header.Get("ETag"); got != `"plain-v1"` {
		t.Fatalf("unmatched bundle should keep upstream ETag, got %q", got)
	}
	r = request("/p/strict/strict.js")
	if body := readBody(t, r); body != `e.p="/",e.oe=x` {
		t.Fatalf("apps without compatibility mode must not have JS rewritten: %s", body)
	}
}

func TestEscapeRescue(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		switch {
		case r.URL.Path == "/account/login" && r.Method == http.MethodGet:
			fmt.Fprint(w, `<html><head><script>s.p="/",s.oe=function(e){throw e};</script><script src="/static/app.js"></script></head><body>login</body></html>`)
		case r.URL.Path == "/deep/linked/":
			fmt.Fprint(w, "deep doc")
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "token")
	if err := g.db.put(Application{ID: "spa", Name: "spa", Target: backend.URL, AutoDiscover: true, CompatMode: true}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	_ = g.auth.login(w, httptest.NewRequest("POST", "/api/login", nil))
	cookies := w.Result().Cookies()
	var access, hint *http.Cookie
	for _, c := range cookies {
		switch c.Name {
		case "__gw_access":
			access = c
		case "__gw_hint":
			hint = c
		}
	}
	if access == nil || hint == nil {
		t.Fatalf("login should set __gw_access and __gw_hint, got %#v", cookies)
	}
	host := strings.TrimPrefix(sv.URL, "http://")
	// A session created before __gw_hint existed (only the /p/-scoped
	// __gw_access) migrates on its first /p/ request: the response carries
	// the root-scoped hint with the same ticket value.
	oldReq, _ := http.NewRequest("GET", sv.URL+"/p/spa/", nil)
	oldReq.AddCookie(&http.Cookie{Name: "__gw_access", Value: access.Value})
	oldResp, err := sv.Client().Do(oldReq)
	if err != nil {
		t.Fatal(err)
	}
	oldResp.Body.Close()
	var migrated *http.Cookie
	for _, c := range oldResp.Cookies() {
		if c.Name == "__gw_hint" {
			migrated = c
		}
	}
	if migrated == nil || migrated.Value != access.Value {
		t.Fatalf("old sessions must receive a migrated __gw_hint on /p/ responses, got %v", migrated)
	}
	// ...and the migrated session reaches the rescue at a root-level path.
	// Return-URL values still pointing into the /p/ namespace are sanitized
	// with a redirect, because the SPA reads them from the browser address
	// bar, not from the proxied request. (NoRedirect follows nothing.)
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	migReq, _ := http.NewRequest("GET", sv.URL+"/account/login?original=%2Fp%2Fspa%2F", nil)
	migReq.Header.Set("Referer", "http://"+host+"/p/spa/")
	migReq.AddCookie(migrated)
	migResp, err := noRedirect.Do(migReq)
	if err != nil {
		t.Fatal(err)
	}
	migResp.Body.Close()
	if migResp.StatusCode != http.StatusFound {
		t.Fatalf("own-namespace return URL should be sanitized via redirect, got %d", migResp.StatusCode)
	}
	if loc := migResp.Header.Get("Location"); loc != "/account/login?original=%2F" {
		t.Fatalf("sanitized location = %q", loc)
	}
	request := func(path, referer string, withHint bool, extra ...*http.Cookie) *http.Response {
		t.Helper()
		r, _ := http.NewRequest("GET", sv.URL+path, nil)
		// A browser at a root-level path only sends the Path=/ cookie; the
		// /p/-scoped __gw_access never travels there.
		if withHint {
			for _, c := range cookies {
				r.AddCookie(c)
			}
		}
		for _, c := range extra {
			r.AddCookie(c)
		}
		if referer != "" {
			r.Header.Set("Referer", referer)
		}
		resp, err := noRedirect.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	appCookie := &http.Cookie{Name: "__gw_app", Value: "spa"}
	// Escape from inside the app: after sanitizing the return value, the
	// login document is served at the path the SPA router expects.
	r := request("/account/login?original=%2F", "http://"+host+"/p/spa/", true)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("escape should be rescued into the app, got %d", r.StatusCode)
	}
	if body := readBody(t, r); !strings.Contains(body, `/p/spa/static/app.js`) {
		t.Fatalf("rescued document should keep the app prefix on assets: %s", body)
	} else if strings.Contains(body, `s.p="/"`) {
		t.Fatalf("inline webpack public path must be rewritten in HTML: %s", body)
	} else if !strings.Contains(body, `s.p="/p/spa/"`) {
		t.Fatalf("inline webpack public path should point at the app prefix: %s", body)
	}
	// Deep return paths sanitize to their application-relative form.
	r = request("/account/login?original=%2Fp%2Fspa%2Frepository%2Fall", "http://"+host+"/p/spa/", true)
	r.Body.Close()
	if r.StatusCode != http.StatusFound || r.Header.Get("Location") != "/account/login?original=%2Frepository%2Fall" {
		t.Fatalf("deep return path should sanitize, got %d %q", r.StatusCode, r.Header.Get("Location"))
	}
	// Deep link with trailing slash keeps the slash.
	r = request("/deep/linked/", "http://"+host+"/p/spa/account/login", true)
	body := readBody(t, r)
	if r.StatusCode != http.StatusOK || !strings.Contains(body, "deep doc") {
		t.Fatalf("trailing slash escape should be rescued, got %d %q", r.StatusCode, body)
	}
	// 没有应用标识时不能根据旧 Cookie 猜测应用。
	r = request("/deep/linked/", "", true, appCookie)
	if body := readBody(t, r); r.StatusCode != http.StatusNotFound {
		t.Fatalf("legacy cookie must not select an app, got %d %q", r.StatusCode, body)
	}
	r = request("/deep/linked/?__gw_route=%2Fp%2Fspa", "", true)
	if body := readBody(t, r); r.StatusCode != http.StatusTemporaryRedirect || r.Header.Get("Location") != "/p/spa/deep/linked/" {
		t.Fatalf("explicit route should redirect a referer-less refresh, got %d %q", r.StatusCode, body)
	}
	// The gateway front page keeps its home at "/": never rescued.
	r = request("/", "", true, appCookie)
	if body := readBody(t, r); strings.Contains(body, "deep doc") {
		t.Fatalf("the front page must not be displaced by the rescue: %q", body[:50])
	}
	// 代理导航不应再覆盖浏览器共享的应用标识 Cookie。
	r = request("/p/spa/", "", true)
	r.Body.Close()
	for _, c := range r.Cookies() {
		if c.Name == "__gw_app" {
			t.Fatal("proxy navigation must not set the legacy app cookie")
		}
	}
	// Without the root-scoped session hint the rescue stays a plain 404.
	if r := request("/account/login", "http://"+host+"/p/spa/", false, appCookie); r.StatusCode != http.StatusNotFound {
		t.Fatalf("escape without __gw_hint must stay 404, got %d", r.StatusCode)
	}
	// Foreign referer, unknown app, or no referer: no rescue.
	for _, c := range []struct{ path, referer string }{
		{"/account/login", "http://evil.example/p/spa/"},
		{"/account/login", "http://" + host + "/p/unknown/"},
	} {
		if r := request(c.path, c.referer, true); r.StatusCode != http.StatusNotFound {
			t.Fatalf("escape with referer %q must stay 404, got %d", c.referer, r.StatusCode)
		}
	}
	// Path traversal cannot escape the application namespace.
	if r := request("/../p/spa/x", "http://"+host+"/p/spa/", true); r.StatusCode == http.StatusOK && strings.Contains(readBody(t, r), "login") {
		t.Fatal("traversal must not reach another app namespace")
	}
}

func TestSubpathTargetBase(t *testing.T) {
	var mu sync.Mutex
	lastPath := ""
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastPath = r.URL.Path
		mu.Unlock()
		switch r.URL.Path {
		case "/qz/":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, "<!doctype html><title>qz</title>")
		case "/qz/components/prod/css/tech.css":
			w.Header().Set("Content-Type", "text/css")
			fmt.Fprint(w, "body{}")
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "token")
	if err := g.db.put(Application{ID: "qzapp", Name: "qz", Target: backend.URL + "/qz/", AutoDiscover: true, CompatMode: true}); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	g.auth.login(w, httptest.NewRequest("POST", "/api/login", nil))
	cookie := w.Result().Cookies()[0]
	request := func(path string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest("GET", sv.URL+path, nil)
		r.AddCookie(cookie)
		resp, err := sv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// Context-absolute reference (/qz/... behind the app root) must not double the base.
	r := request("/p/qzapp/qz/components/prod/css/tech.css?v=1.0.6")
	if r.StatusCode != http.StatusOK {
		t.Fatalf("duplicated base path must be collapsed, got %d", r.StatusCode)
	}
	readBody(t, r)
	mu.Lock()
	if lastPath != "/qz/components/prod/css/tech.css" {
		t.Fatalf("upstream path = %q, want /qz/components/prod/css/tech.css", lastPath)
	}
	mu.Unlock()
	// Plain base-join requests keep working.
	for _, p := range []string{"/p/qzapp/", "/p/qzapp/components/prod/css/tech.css", "/p/qzapp/qz/", "/p/qzapp/qz"} {
		if r := request(p); r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", p, r.StatusCode)
		} else {
			readBody(t, r)
		}
	}
	mu.Lock()
	if lastPath != "/qz/" {
		t.Fatalf("upstream path after base requests = %q, want /qz/", lastPath)
	}
	mu.Unlock()
	// Paths that merely share the prefix are preserved segment-wise.
	if r := request("/p/qzapp/qzfoo/x"); r.StatusCode != http.StatusNotFound {
		t.Fatalf("unrelated path must pass through untouched, got %d", r.StatusCode)
	} else {
		readBody(t, r)
	}
	mu.Lock()
	if lastPath != "/qz/qzfoo/x" {
		t.Fatalf("unrelated path reached upstream as %q, want /qz/qzfoo/x", lastPath)
	}
	mu.Unlock()
}

// TestLoginRateLimit verifies the brute-force guard on /api/login: repeated
// failures trigger an exponential delay and finally a hard lockout (429),
// and a successful login clears the state again.
func TestLoginRateLimit(t *testing.T) {
	g, sv := newTestGateway(t, "sekrit-token")
	// Shrink the backoff so the test stays fast; the thresholds stay the same.
	g.loginGuard.delayBase = time.Millisecond
	g.loginGuard.lockBase = 5 * time.Millisecond
	g.loginGuard.delayMax = 2 * time.Millisecond
	g.loginGuard.lockMax = 20 * time.Millisecond
	for i := 1; i <= 8; i++ {
		r := doRequest(t, sv.Client(), "POST", sv.URL+"/api/login", "wrong-guess", "")
		readBody(t, r)
		if r.StatusCode != http.StatusUnauthorized {
			t.Fatalf("wrong login #%d = %d, want 401", i, r.StatusCode)
		}
	}
	r := doRequest(t, sv.Client(), "POST", sv.URL+"/api/login", "wrong-guess", "")
	readBody(t, r)
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("9th failed login = %d, want 429 lockout", r.StatusCode)
	}
	if r.Header.Get("Retry-After") == "" {
		t.Fatal("429 response must carry Retry-After")
	}
	// Even the correct token is refused while locked out.
	r = doRequest(t, sv.Client(), "POST", sv.URL+"/api/login", "sekrit-token", "")
	readBody(t, r)
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("correct login during lockout = %d, want 429", r.StatusCode)
	}
	// A different source address is not affected (httptest forces a unique
	// port per connection; simulate via a second gateway instead of sleeps).
	_, sv2 := newTestGateway(t, "sekrit-token")
	r = doRequest(t, sv2.Client(), "POST", sv2.URL+"/api/login", "sekrit-token", "")
	readBody(t, r)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("fresh gateway login = %d, want 200", r.StatusCode)
	}
	_ = g
}

// TestLogoutRevokesProxyTickets proves a copied __gw_access cookie dies at
// logout even though the browser cannot present it at /api/logout (its path
// is scoped to /p/): the logout links the admin session to the ticket minted
// with it and blacklists that nonce.
func TestLogoutRevokesProxyTickets(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "app-doc")
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "token")
	if err := g.db.put(Application{ID: "spa", Name: "spa", Target: backend.URL, AutoDiscover: true, CompatMode: true}); err != nil {
		t.Fatal(err)
	}
	// Login exactly as /api/login does, capturing all issued material.
	rec := httptest.NewRecorder()
	csrf := g.auth.login(rec, httptest.NewRequest("POST", "/api/login", nil))
	var access *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "__gw_access" {
			access = c
		}
	}
	if access == nil {
		t.Fatal("login did not issue __gw_access")
	}
	// The ticket works.
	r, _ := http.NewRequest("GET", sv.URL+"/p/spa/", nil)
	r.AddCookie(&http.Cookie{Name: "__gw_access", Value: access.Value})
	resp, err := sv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /p/spa/ with fresh ticket = %d, want 200", resp.StatusCode)
	}
	readBody(t, resp)
	// Logout as the browser would: the admin cookie travels (Path=/api) but
	// __gw_access never does (Path=/p/). No hint cookie either, exercising
	// the ticketFor linkage.
	logoutReq, _ := http.NewRequest("POST", sv.URL+"/api/logout", nil)
	logoutReq.AddCookie(&http.Cookie{Name: "__gw_admin", Value: g.auth.adminCookieValue(csrf, time.Now().Add(time.Minute))})
	logoutResp, err := sv.Client().Do(logoutReq)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, logoutResp)
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("logout = %d, want 200", logoutResp.StatusCode)
	}
	// The stolen/presented ticket is now dead.
	r, _ = http.NewRequest("GET", sv.URL+"/p/spa/", nil)
	r.AddCookie(&http.Cookie{Name: "__gw_access", Value: access.Value})
	resp, err = sv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /p/spa/ after logout = %d, want 401 (ticket must be revoked)", resp.StatusCode)
	}
	readBody(t, resp)
}

// TestForwardedHeadersSanitized asserts the upstream sees gateway-observed
// forwarding values only: client-forged X-Forwarded-For/Forwarded entries are
// replaced (not appended to), gateway-internal X-Gateway-* headers never leak
// to the target — except the caller's own credentials for a CHAINED gateway,
// which must pass through.
func TestForwardedHeadersSanitized(t *testing.T) {
	mu := &sync.Mutex{}
	seen := map[string]string{}
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		for _, name := range []string{"X-Forwarded-For", "X-Real-IP", "X-Forwarded-Host", "X-Forwarded-Proto", "Forwarded", "X-Gateway-Token", "X-Gateway-Session", "X-Gateway-App"} {
			seen[name] = r.Header.Get(name)
		}
		mu.Unlock()
		fmt.Fprint(w, "ok")
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "token")
	if err := g.db.put(Application{ID: "spa", Name: "spa", Target: backend.URL, AutoDiscover: true, CompatMode: true}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	_ = g.auth.login(rec, httptest.NewRequest("POST", "/api/login", nil))
	for _, c := range rec.Result().Cookies() {
		if c.Name == "__gw_access" || c.Name == "__gw_hint" {
			g.db.record("spa", Event{Type: "占位", Status: 200})
		}
	}
	r, _ := http.NewRequest("GET", sv.URL+"/p/spa/doc", nil)
	for _, c := range rec.Result().Cookies() {
		r.AddCookie(c)
	}
	r.Header.Set("X-Forwarded-For", "1.2.3.4, 5.6.7.8")
	r.Header.Set("Forwarded", "for=1.2.3.4;host=evil.example")
	r.Header.Set("X-Gateway-Token", "stolen-token")
	r.Header.Set("X-Gateway-Session", "stolen-csrf")
	r.Header.Set("X-Gateway-App", "spoofed")
	resp, err := sv.Client().Do(r)
	if err != nil {
		t.Fatal(err)
	}
	readBody(t, resp)
	mu.Lock()
	defer mu.Unlock()
	gwHost := strings.TrimPrefix(sv.URL, "http://")
	if seen["X-Forwarded-For"] != "127.0.0.1" {
		t.Fatalf("X-Forwarded-For = %q, want exactly the observed client IP 127.0.0.1 (forged chain overwritten)", seen["X-Forwarded-For"])
	}
	if seen["X-Real-IP"] != "127.0.0.1" {
		t.Fatalf("X-Real-IP = %q, want 127.0.0.1", seen["X-Real-IP"])
	}
	if seen["Forwarded"] != "" {
		t.Fatalf("client Forwarded header leaked upstream: %q", seen["Forwarded"])
	}
	if seen["X-Forwarded-Host"] != gwHost {
		t.Fatalf("X-Forwarded-Host = %q, want %q", seen["X-Forwarded-Host"], gwHost)
	}
	if seen["X-Forwarded-Proto"] != "http" {
		t.Fatalf("X-Forwarded-Proto = %q, want http", seen["X-Forwarded-Proto"])
	}
	// The caller's credentials for a CHAINED gateway must survive: a proxied
	// gateway console sends them, and the inner gateway needs them to
	// authenticate the very request it receives. Everything else under
	// X-Gateway-* stays gateway-internal and is stripped.
	for _, name := range []string{"X-Gateway-Token", "X-Gateway-Session"} {
		if seen[name] == "" {
			t.Fatalf("%s must reach a chained gateway, got an empty header", name)
		}
	}
	if seen["X-Gateway-App"] != "" {
		t.Fatalf("X-Gateway-App leaked upstream: %q", seen["X-Gateway-App"])
	}
}

// TestTailDotSegmentsCleaned proves ".." segments in the proxy tail are
// collapsed gateway-side before the request reaches the upstream path rules.
func TestTailDotSegmentsCleaned(t *testing.T) {
	mu := &sync.Mutex{}
	var lastPath string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		lastPath = r.URL.Path
		mu.Unlock()
		switch r.URL.Path {
		case "/etc":
			fmt.Fprint(w, "secret-doc")
		case "/deep/":
			fmt.Fprint(w, "deep-doc")
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "token")
	if err := g.db.put(Application{ID: "spa", Name: "spa", Target: backend.URL, AutoDiscover: false, CompatMode: true}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	_ = g.auth.login(rec, httptest.NewRequest("POST", "/api/login", nil))
	cookies := rec.Result().Cookies()
	get := func(rawPath string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest("GET", sv.URL+rawPath, nil)
		for _, c := range cookies {
			r.AddCookie(c)
		}
		resp, err := sv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// %2F-encoded dot segments: /p/spa/a/../../etc collapses to /etc.
	r := get("/p/spa/a/..%2F..%2Fetc")
	if body := readBody(t, r); r.StatusCode != http.StatusOK || !strings.Contains(body, "secret-doc") {
		t.Fatalf("dot-segment tail should collapse to /etc upstream, got %d %q", r.StatusCode, body)
	}
	mu.Lock()
	if lastPath != "/etc" {
		t.Fatalf("upstream saw %q, want /etc", lastPath)
	}
	mu.Unlock()
	// Plain ".." traversal is likewise collapsed.
	r = get("/p/spa/x/y/../../etc")
	if body := readBody(t, r); r.StatusCode != http.StatusOK || !strings.Contains(body, "secret-doc") {
		t.Fatalf("plain traversal should collapse to /etc, got %d %q", r.StatusCode, body)
	}
	// Trailing slashes survive cleaning (upstream may care about them).
	r = get("/p/spa/deep/")
	if body := readBody(t, r); r.StatusCode != http.StatusOK || !strings.Contains(body, "deep-doc") {
		t.Fatalf("trailing slash must be preserved, got %d %q", r.StatusCode, body)
	}
	mu.Lock()
	if lastPath != "/deep/" {
		t.Fatalf("upstream saw %q, want /deep/ (trailing slash kept)", lastPath)
	}
	mu.Unlock()
}

// TestProxyOnlyExcludesAdmin proves the split-deployment handler serves only
// the proxy surface: the admin console, its assets and /api/* are absent.
func TestProxyOnlyExcludesAdmin(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "app-doc")
	}))
	defer backend.Close()
	g, _ := newTestGateway(t, "token")
	if err := g.db.put(Application{ID: "spa", Name: "spa", Target: backend.URL, AutoDiscover: true, CompatMode: true}); err != nil {
		t.Fatal(err)
	}
	proxySrv := httptest.NewServer(http.HandlerFunc(g.proxyOnly))
	defer proxySrv.Close()
	rec := httptest.NewRecorder()
	_ = g.auth.login(rec, httptest.NewRequest("POST", "/api/login", nil))
	cookies := rec.Result().Cookies()
	get := func(path string, withAuth bool) *http.Response {
		t.Helper()
		r, _ := http.NewRequest("GET", proxySrv.URL+path, nil)
		if withAuth {
			for _, c := range cookies {
				r.AddCookie(c)
			}
		}
		resp, err := proxySrv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	for _, p := range []string{"/", "/api/apps", "/api/login", "/web/app.js"} {
		if r := get(p, true); r.StatusCode != http.StatusNotFound {
			t.Fatalf("proxy listener %s = %d, want 404 (admin surface excluded)", p, r.StatusCode)
		} else {
			readBody(t, r)
		}
	}
	if r := get("/p/spa/", false); r.StatusCode != http.StatusUnauthorized {
		t.Fatalf("proxy /p/spa/ without ticket = %d, want 401", r.StatusCode)
	} else {
		readBody(t, r)
	}
	if r := get("/p/spa/", true); r.StatusCode != http.StatusOK {
		t.Fatalf("proxy /p/spa/ with ticket = %d, want 200", r.StatusCode)
	} else {
		readBody(t, r)
	}
}

// TestFrontPageDeployBanner proves the deployment-safety banner is injected
// server-side (CSP forbids inline scripts), carries a warning-set fingerprint so
// web/app.js can show it only once, and is HTML-escaped.
func TestFrontPageDeployBanner(t *testing.T) {
	g, sv := newTestGateway(t, "token")
	g.deployWarnings = []string{"纯 HTTP 模式 <script>alert(1)</script> 测试"}
	r := doRequest(t, sv.Client(), "GET", sv.URL+"/", "", "")
	body := readBody(t, r)
	if !strings.Contains(body, `<div class="deploy-warning" role="alert" data-warnings="`) {
		t.Fatal("front page must contain the deploy-warning banner with a fingerprint when warnings exist")
	}
	if !strings.Contains(body, `class="warning-close"`) {
		t.Fatal("banner must expose a close button so it can be dismissed")
	}
	if !regexp.MustCompile(`data-warnings="[0-9a-f]{8}"`).MatchString(body) {
		t.Fatal("warning fingerprint must be 8 lowercase hex characters")
	}
	if !strings.Contains(body, "&lt;script&gt;") || strings.Contains(body, "<script>alert") {
		t.Fatal("banner content must be HTML-escaped")
	}
	// Content-dependent fingerprint: different warning sets must differ, so a
	// changed deployment state (e.g. TLS enabled) re-shows the banner once.
	sigOf := func(warnings []string) string {
		gx, svx := newTestGateway(t, "token")
		gx.deployWarnings = warnings
		resp := doRequest(t, svx.Client(), "GET", svx.URL+"/", "", "")
		m := regexp.MustCompile(`data-warnings="([0-9a-f]{8})"`).FindStringSubmatch(readBody(t, resp))
		if m == nil {
			t.Fatal("missing fingerprint")
		}
		return m[1]
	}
	if sigOf([]string{"a"}) == sigOf([]string{"b"}) {
		t.Fatal("fingerprint must depend on the warning set")
	}
	g2, sv2 := newTestGateway(t, "token")
	r = doRequest(t, sv2.Client(), "GET", sv2.URL+"/", "", "")
	body = readBody(t, r)
	if strings.Contains(body, "deploy-warning") {
		t.Fatal("front page must not contain a banner when there are no warnings")
	}
	_ = g2
}

// TestGatewayCascade proves two gateways can be chained — the two-zone
// topology of a real deployment (internet-zone gateway → government-zone
// gateway → application). The visitor reaches the outer gateway, logs in to
// the INNER gateway through it (its console and API are proxied like any other
// application), and reaches an application that only the inner gateway can
// see. A request that loops back to a gateway it already visited, and an
// over-deep hop chain, are still refused.
func TestNestedRescueReferrerRoute(t *testing.T) {
	for _, tc := range []struct {
		path, route string
		redirect    bool
	}{
		{"/p/zone/p/gov/p/app/list", "/p/zone/p/gov/p/app", true},
		{"/p/zone/p/gov/_o/source/list", "/p/zone/p/gov", true},
		{"/p/zone/ui/p/gov/list", "/p/zone", false},
		{"/p/zone/p%2Fgov/list", "/p/zone", false},
		{strings.Repeat("/p/app", maxGatewayHops+1) + "/list", "", false},
	} {
		r := httptest.NewRequest(http.MethodGet, "http://gateway/admin", nil)
		r.Header.Set("Referer", "http://gateway"+tc.path)
		if route, redirect := rescueReferrerRoute(r); route != tc.route || redirect != tc.redirect {
			t.Errorf("Referer %s：得到 %q/%t，期望 %q/%t", tc.path, route, redirect, tc.route, tc.redirect)
		}
	}
}

func TestGatewayCascade(t *testing.T) {
	appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			w.Header().Set("Location", "/next")
			w.WriteHeader(http.StatusFound)
			return
		case "/cookie":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "v", Path: "/deep"})
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "cookie")
			return
		case "/bundle.js":
			w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
			_, _ = io.WriteString(w, `!function(){var e={};e.p="/",e.oe=function(t){throw t},e(e.s=1)}();`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<html><head><title>intranet</title></head><body><p>path=%s</p></body></html>", r.URL.Path)
	}))
	defer appSrv.Close()

	inner, innerSrv := newTestGateway(t, "inner-token")
	if err := inner.db.put(Application{ID: "gov", Name: "government app", Target: appSrv.URL, AutoDiscover: true, CompatMode: true}); err != nil {
		t.Fatal(err)
	}
	outer, outerSrv := newTestGateway(t, "outer-token")
	if err := outer.db.put(Application{ID: "zone", Name: "zone gateway", Target: innerSrv.URL, AutoDiscover: true, CompatMode: true}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	_ = outer.auth.login(rec, httptest.NewRequest("POST", "/api/login", nil))
	cookies := rec.Result().Cookies()

	send := func(method, path string, extra []*http.Cookie, hdr map[string]string) *http.Response {
		t.Helper()
		r, _ := http.NewRequest(method, outerSrv.URL+path, nil)
		for _, c := range cookies {
			if strings.HasPrefix(path, c.Path) {
				r.AddCookie(c)
			}
		}
		for _, c := range extra {
			r.AddCookie(c)
		}
		for k, v := range hdr {
			r.Header.Set(k, v)
		}
		resp, err := outerSrv.Client().Do(r)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// 1. The outer gateway serves the inner gateway console instead of
	//    rejecting the hop as a loop; the inner console's root-absolute assets
	//    are prefixed into the outer application namespace and the outer
	//    bridge is injected.
	res := send("GET", "/p/zone/", nil, nil)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("chained inner console = %d, want 200", res.StatusCode)
	}
	body := readBody(t, res)
	if !strings.Contains(body, "/p/zone/web/app.js") {
		if len(body) > 300 {
			body = body[:300]
		}
		t.Fatalf("inner console assets must carry the outer app namespace, got: %s", body)
	}
	if !strings.Contains(body, "/p/zone/_bridge.js") {
		t.Fatal("outer bridge must be injected into the chained page")
	}

	// 2. Logging in to the INNER gateway through the outer one: the visitor's
	//    key travels in X-Gateway-Token, which the hop must forward.
	loginRes := send("POST", "/p/zone/api/login", nil, map[string]string{"X-Gateway-Token": "inner-token"})
	var loginBody struct {
		OK   bool   `json:"ok"`
		CSRF string `json:"csrf"`
	}
	if loginRes.StatusCode != http.StatusOK {
		t.Fatalf("chained inner login = %d, want 200", loginRes.StatusCode)
	}
	if err := json.NewDecoder(loginRes.Body).Decode(&loginBody); err != nil || !loginBody.OK || loginBody.CSRF == "" {
		t.Fatalf("chained inner login body ok=%v csrf=%q err=%v", loginBody.OK, loginBody.CSRF, err)
	}
	innerCookies := loginRes.Cookies()
	_ = loginRes.Body.Close()
	if len(innerCookies) == 0 {
		t.Fatal("chained login must set the inner session cookies")
	}

	// 3. The inner console's admin API works through the chain: the tagged
	//    session cookie round-trips and X-Gateway-Session is forwarded.
	list := send("GET", "/p/zone/api/apps", innerCookies, map[string]string{"X-Gateway-Session": loginBody.CSRF})
	if list.StatusCode != http.StatusOK {
		t.Fatalf("chained inner /api/apps = %d, want 200", list.StatusCode)
	}
	if apps := readBody(t, list); !strings.Contains(apps, "gov") {
		t.Fatalf("inner app list through the chain = %s", apps)
	}

	// 4. The application behind the inner gateway is reachable through both
	//    gateways, with the inner bridge script double-prefixed.
	appRes := send("GET", "/p/zone/p/gov/", innerCookies, nil)
	if appRes.StatusCode != http.StatusOK {
		t.Fatalf("chained application = %d, want 200", appRes.StatusCode)
	}
	appBody := readBody(t, appRes)
	if !strings.Contains(appBody, "path=/") {
		t.Fatalf("chained application body = %s", appBody)
	}
	if !strings.Contains(appBody, "/p/zone/p/gov/_bridge.js") {
		t.Fatalf("inner bridge must be double-prefixed for the chained page: %s", appBody)
	}

	// 4b. The inner bridge carries the whole browser-visible root: the outer
	//     gateway told the inner one the mount path it is served under, so the
	//     inner bridge maps URLs into /p/zone/p/gov/... and the outer layer
	//     leaves already-prefixed references alone instead of adding another
	//     prefix per hop (which used to grow the URI until the upstream failed).
	head := func(s string) string {
		if len(s) > 300 {
			return s[:300]
		}
		return s
	}
	bridgeRes := send("GET", "/p/zone/p/gov/_bridge.js", innerCookies, nil)
	if bridgeRes.StatusCode != http.StatusOK {
		t.Fatalf("chained bridge script = %d, want 200", bridgeRes.StatusCode)
	}
	bridgeJS := readBody(t, bridgeRes)
	if !strings.Contains(bridgeJS, `"root":"/p/zone/p/gov/"`) {
		t.Fatalf("chained bridge root must include the outer mount path: %s", head(bridgeJS))
	}
	if !strings.Contains(bridgeJS, `"base":"/p/zone/p/gov/"`) {
		t.Fatalf("chained bridge base must include the outer mount path: %s", head(bridgeJS))
	}

	// 根路径不带内层会话；必须跳转到完整命名空间，浏览器才会发送该 Cookie。
	cookieJar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	gatewayURL, _ := url.Parse(outerSrv.URL)
	cookieJar.SetCookies(gatewayURL, cookies)
	cookieJar.SetCookies(gatewayURL, innerCookies)
	inspect := &http.Client{Jar: cookieJar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, tc := range []struct{ name, request, referer, location, upstreamPath string }{
		{"History 标识", "/deep?__gw_route=%2Fp%2Fzone%2Fp%2Fgov", "", "/p/zone/p/gov/deep", "/deep"},
		{"级联 Referer", "/admin?b=a%20b&a=%7E", "/p/zone/p/gov/list", "/p/zone/p/gov/admin?b=a%20b&a=%7E", "/admin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := http.NewRequest(http.MethodGet, outerSrv.URL+tc.request, nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.referer != "" {
				r.Header.Set("Referer", outerSrv.URL+tc.referer)
			}
			res, err := inspect.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			readBody(t, res)
			if next := res.Header.Get("Location"); res.StatusCode != 307 || next != tc.location {
				t.Fatalf("级联救援跳转：%d %q，期望 307 %q", res.StatusCode, next, tc.location)
			}
			res, err = inspect.Get(outerSrv.URL + tc.location)
			if err != nil {
				t.Fatal(err)
			}
			if body := readBody(t, res); res.StatusCode != 200 || !strings.Contains(body, "path="+tc.upstreamPath) {
				t.Fatalf("级联救援跳转后：%d %q", res.StatusCode, head(body))
			}
		})
	}

	// 4c. Redirects, cookie paths and webpack public paths cross the chain
	//     exactly once — never /p/zone/p/zone/... or another doubled segment.
	noRedirect := *outerSrv.Client()
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	redirReq, err := http.NewRequest("GET", outerSrv.URL+"/p/zone/p/gov/redirect", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cookies {
		if strings.HasPrefix("/p/zone/p/gov/redirect", c.Path) {
			redirReq.AddCookie(c)
		}
	}
	for _, c := range innerCookies {
		redirReq.AddCookie(c)
	}
	redirRes, err := noRedirect.Do(redirReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = redirRes.Body.Close()
	if loc := redirRes.Header.Get("Location"); loc != "/p/zone/p/gov/next" {
		t.Fatalf("chained redirect Location = %q, want /p/zone/p/gov/next", loc)
	}

	jar := send("GET", "/p/zone/p/gov/cookie", innerCookies, nil)
	for _, c := range jar.Cookies() {
		if strings.HasSuffix(c.Name, "sid") && c.Path != "/p/zone/p/gov/deep" {
			t.Fatalf("chained cookie path = %q, want /p/zone/p/gov/deep", c.Path)
		}
	}
	_ = jar.Body.Close()

	bundle := send("GET", "/p/zone/p/gov/bundle.js", innerCookies, nil)
	bundleJS := readBody(t, bundle)
	if n := strings.Count(bundleJS, "/p/zone/p/gov/"); n != 1 {
		t.Fatalf("webpack public path must cross the chain exactly once, got %d in %s", n, bundleJS)
	}
	if strings.Contains(bundleJS, "/p/zone/p/zone/") || strings.Contains(appBody, "/p/zone/p/zone/") || strings.Contains(appBody, "/p/zone/p/gov/p/") {
		t.Fatalf("doubled namespace crossed the chain: bundle=%s page=%s", bundleJS, head(appBody))
	}

	// 5. A gateway that proxies to itself is still a loop, not a cascade.
	if err := outer.db.put(Application{ID: "self", Name: "loop", Target: outerSrv.URL, AutoDiscover: true}); err != nil {
		t.Fatal(err)
	}
	if self := send("GET", "/p/self/", nil, nil); self.StatusCode != http.StatusLoopDetected {
		t.Fatalf("self-proxy = %d, want 508", self.StatusCode)
	} else {
		_ = self.Body.Close()
	}

	// 6. An absurdly long chain is refused instead of forwarded forever.
	deep := make([]string, maxGatewayHops)
	for i := range deep {
		deep[i] = "gw" + strconv.Itoa(i)
	}
	if tooDeep := send("GET", "/p/zone/", nil, map[string]string{hopHeader: strings.Join(deep, ",")}); tooDeep.StatusCode != http.StatusLoopDetected {
		t.Fatalf("over-deep chain = %d, want 508", tooDeep.StatusCode)
	} else {
		_ = tooDeep.Body.Close()
	}
}

func TestDirectProxyAPI(t *testing.T) {
	type requestDetails struct {
		backend, method, path, query, body, authorization, proxyToken, contentType string
	}
	requests := make(chan requestDetails, 16)
	newBackend := func(name string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				http.Error(w, "cannot read request", http.StatusInternalServerError)
				return
			}
			requests <- requestDetails{name, r.Method, r.URL.Path, r.URL.RawQuery, string(data), r.Header.Get("Authorization"), r.Header.Get(proxyTokenHeader), r.Header.Get("Content-Type")}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Upstream-Backend", name)
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"result":"ok"}`)
		}))
	}
	front := newBackend("front")
	defer front.Close()
	api := newBackend("api")
	defer api.Close()
	g, sv := newTestGateway(t, "gateway-secret")
	app := Application{ID: "914d210d143e7cb0", Name: "api", Target: front.URL}
	if err := g.db.put(app); err != nil {
		t.Fatal(err)
	}
	mapped := Application{
		ID: "mapped", Name: "mapped api", Target: front.URL + "/base/",
		Mappings: []Mapping{{Kind: "path", From: "/v1", To: api.URL + "/internal"}},
	}
	if err := g.db.put(mapped); err != nil {
		t.Fatal(err)
	}
	proxyOnly := httptest.NewServer(http.HandlerFunc(g.proxyOnly))
	defer proxyOnly.Close()

	tests := []struct {
		name, server, method, path, body, backend, upstreamPath, query string
	}{
		{"get", sv.URL, "GET", "/p/914d210d143e7cb0/v1/conversation/list?limit=2&label=a%2Bb", "", "front", "/v1/conversation/list", "limit=2&label=a%2Bb"},
		{"post", sv.URL, "POST", "/p/914d210d143e7cb0/v1/conversation/list?filter=recent", `{"page":1}`, "front", "/v1/conversation/list", "filter=recent"},
		{"put", sv.URL, "PUT", "/p/914d210d143e7cb0/v1/conversation/list", `{"value":1}`, "front", "/v1/conversation/list", ""},
		{"patch", sv.URL, "PATCH", "/p/914d210d143e7cb0/v1/conversation/list", `{"value":2}`, "front", "/v1/conversation/list", ""},
		{"delete", sv.URL, "DELETE", "/p/914d210d143e7cb0/v1/conversation/list", "", "front", "/v1/conversation/list", ""},
		{"path-mapping", sv.URL, "GET", "/p/mapped/v1/conversation/list", "", "api", "/internal/conversation/list", ""},
		{"target-base", sv.URL, "GET", "/p/mapped/items", "", "front", "/base/items", ""},
		{"duplicate-base", sv.URL, "GET", "/p/mapped/base/items", "", "front", "/base/items", ""},
		{"proxy-only", proxyOnly.URL, "POST", "/p/mapped/v1/conversation/list?x=1", `{"page":2}`, "api", "/internal/conversation/list", "x=1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, tc.server+tc.path, strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(proxyTokenHeader, "gateway-secret")
			req.Header.Set("Authorization", "Bearer business-secret")
			req.Header.Set("Content-Type", "application/json")
			res, err := sv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if body := readBody(t, res); res.StatusCode != http.StatusAccepted || body != `{"result":"ok"}` || res.Header.Get("X-Upstream-Backend") != tc.backend {
				t.Fatalf("response status=%d body=%q backend=%q", res.StatusCode, body, res.Header.Get("X-Upstream-Backend"))
			}
			got := <-requests
			if got.backend != tc.backend || got.method != tc.method || got.path != tc.upstreamPath || got.query != tc.query || got.body != tc.body {
				t.Fatalf("上游请求不匹配: %#v", got)
			}
			if got.authorization != "Bearer business-secret" || got.proxyToken != "" || got.contentType != "application/json" {
				t.Fatalf("认证或内容类型转发错误: %#v", got)
			}
		})
	}
	if err := g.db.put(Application{ID: "blocked", Target: "http://169.254.169.254/"}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/p/unknown/v1/conversation/list", http.StatusNotFound},
		{"/p/blocked/v1/conversation/list", http.StatusForbidden},
	} {
		req, _ := http.NewRequest("GET", sv.URL+tc.path, nil)
		req.Header.Set(proxyTokenHeader, "gateway-secret")
		res, err := sv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		readBody(t, res)
		if res.StatusCode != tc.want {
			t.Fatalf("GET %s = %d, want %d", tc.path, res.StatusCode, tc.want)
		}
	}
	logs, err := json.Marshal(g.db.events(app.ID))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(logs), "gateway-secret") || strings.Contains(string(logs), "business-secret") {
		t.Fatal("认证凭据不应出现在访问诊断中")
	}
}

func TestDirectProxyAuthentication(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "proxy-header="+r.Header.Get(proxyTokenHeader))
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "gateway-secret")
	if err := g.db.put(Application{ID: "app", Target: backend.URL}); err != nil {
		t.Fatal(err)
	}
	g.loginGuard.delayBase = 0
	g.loginGuard.delayMax = 0
	g.loginGuard.maxFails = 3
	g.loginGuard.lockBase = time.Minute

	send := func(values []string, cookie *http.Cookie) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", sv.URL+"/p/app/resource", nil)
		for _, value := range values {
			req.Header.Add(proxyTokenHeader, value)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		res, err := sv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	check := func(res *http.Response, want int) {
		t.Helper()
		body := readBody(t, res)
		if res.StatusCode != want {
			t.Fatalf("status = %d, want %d, body = %q", res.StatusCode, want, body)
		}
		if want == http.StatusOK && body != "proxy-header=" {
			t.Fatalf("代理密钥泄漏给上游: %q", body)
		}
	}
	for i := 0; i < 4; i++ {
		check(send(nil, nil), http.StatusUnauthorized)
	}
	businessAuth, _ := http.NewRequest("GET", sv.URL+"/p/app/resource", nil)
	businessAuth.Header.Set("Authorization", "Bearer gateway-secret")
	businessAuth.Header.Set("X-Gateway-Token", "gateway-secret")
	businessAuthRes, err := sv.Client().Do(businessAuth)
	if err != nil {
		t.Fatal(err)
	}
	check(businessAuthRes, http.StatusUnauthorized)
	g.loginGuard.mu.Lock()
	count := len(g.loginGuard.fails)
	g.loginGuard.mu.Unlock()
	if count != 0 {
		t.Fatal("未提供代理密钥不应计入认证失败")
	}
	check(send([]string{""}, nil), http.StatusUnauthorized)
	check(send([]string{"gateway-secret"}, nil), http.StatusOK)
	g.loginGuard.mu.Lock()
	count = len(g.loginGuard.fails)
	g.loginGuard.mu.Unlock()
	if count != 0 {
		t.Fatal("成功认证应清除失败记录")
	}
	check(send([]string{"gateway-secret", "other"}, nil), http.StatusUnauthorized)
	check(send([]string{"gateway-secret"}, nil), http.StatusOK)

	login := doRequest(t, sv.Client(), "POST", sv.URL+"/api/login", "gateway-secret", "")
	if login.StatusCode != http.StatusOK {
		t.Fatalf("登录失败: %s", readBody(t, login))
	}
	var access, admin *http.Cookie
	for _, c := range login.Cookies() {
		switch c.Name {
		case "__gw_access":
			access = c
		case "__gw_admin":
			admin = c
		}
	}
	_ = login.Body.Close()
	if access == nil || admin == nil {
		t.Fatal("登录未签发所需 Cookie")
	}
	for i := 0; i < 3; i++ {
		check(send([]string{"wrong-secret"}, nil), http.StatusUnauthorized)
	}
	locked := send([]string{"gateway-secret"}, nil)
	if locked.Header.Get("Retry-After") == "" {
		t.Fatal("锁定响应缺少 Retry-After")
	}
	check(locked, http.StatusTooManyRequests)
	check(send([]string{"unused-secret"}, access), http.StatusOK)
	check(doRequest(t, sv.Client(), "POST", sv.URL+"/api/login", "gateway-secret", ""), http.StatusTooManyRequests)

	g.loginGuard.mu.Lock()
	g.loginGuard.locked["127.0.0.1"] = time.Now().Add(-time.Second)
	g.loginGuard.mu.Unlock()
	check(send([]string{"gateway-secret"}, nil), http.StatusOK)
	logoutReq, _ := http.NewRequest("POST", sv.URL+"/api/logout", nil)
	logoutReq.AddCookie(admin)
	logout, err := sv.Client().Do(logoutReq)
	if err != nil {
		t.Fatal(err)
	}
	if logout.StatusCode != http.StatusOK {
		t.Fatalf("退出登录失败: %s", readBody(t, logout))
	}
	_ = logout.Body.Close()
	check(send(nil, access), http.StatusUnauthorized)
	check(send([]string{"gateway-secret"}, nil), http.StatusOK)
}

func TestDirectProxyBusinessCookies(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "business-session", Path: "/"})
			_, _ = io.WriteString(w, "ok")
		case "/read":
			_, _ = io.WriteString(w, r.Header.Get("Cookie"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()
	g, sv := newTestGateway(t, "gateway-secret")
	if err := g.db.put(Application{ID: "cookie-app", Target: backend.URL}); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("POST", sv.URL+"/p/cookie-app/login", nil)
	req.Header.Set(proxyTokenHeader, "gateway-secret")
	res, err := sv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	cookies := res.Cookies()
	readBody(t, res)
	if res.StatusCode != http.StatusOK || len(cookies) != 1 || cookies[0].Name == "sid" || !strings.HasSuffix(cookies[0].Name, "_sid") || !strings.HasPrefix(cookies[0].Path, "/p/cookie-app") {
		t.Fatalf("业务 Cookie 未按代理命名空间改写: %#v", cookies)
	}
	req, _ = http.NewRequest("GET", sv.URL+"/p/cookie-app/read", nil)
	req.Header.Set(proxyTokenHeader, "gateway-secret")
	req.AddCookie(cookies[0])
	req.AddCookie(&http.Cookie{Name: "sid", Value: "untagged"})
	req.AddCookie(&http.Cookie{Name: "__gw_access", Value: "invalid-ticket"})
	res, err = sv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if body := readBody(t, res); res.StatusCode != http.StatusOK || body != "sid=business-session" {
		t.Fatalf("业务 Cookie 往返失败: status=%d body=%q", res.StatusCode, body)
	}
}

func TestDirectProxyCascade(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "inner application")
	}))
	defer backend.Close()
	inner, innerSrv := newTestGateway(t, "inner-secret")
	if err := inner.db.put(Application{ID: "inner-app", Target: backend.URL}); err != nil {
		t.Fatal(err)
	}
	outer, outerSrv := newTestGateway(t, "outer-secret")
	if err := outer.db.put(Application{ID: "outer-app", Target: innerSrv.URL}); err != nil {
		t.Fatal(err)
	}
	login, _ := http.NewRequest("POST", outerSrv.URL+"/p/outer-app/api/login", nil)
	login.Header.Set(proxyTokenHeader, "outer-secret")
	login.Header.Set("X-Gateway-Token", "inner-secret")
	loginRes, err := outerSrv.Client().Do(login)
	if err != nil {
		t.Fatal(err)
	}
	innerCookies := loginRes.Cookies()
	if body := readBody(t, loginRes); loginRes.StatusCode != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("通过外层代理头登录内层网关失败: status=%d body=%q", loginRes.StatusCode, body)
	}
	req, _ := http.NewRequest("GET", outerSrv.URL+"/p/outer-app/p/inner-app/resource", nil)
	req.Header.Set(proxyTokenHeader, "outer-secret")
	for _, c := range innerCookies {
		req.AddCookie(c)
	}
	res, err := outerSrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if body := readBody(t, res); res.StatusCode != http.StatusOK || body != "inner application" {
		t.Fatalf("通过级联网关访问业务失败: status=%d body=%q", res.StatusCode, body)
	}
}
