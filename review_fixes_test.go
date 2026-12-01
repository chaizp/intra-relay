package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSplitListeners(t *testing.T) {
	g, _ := newTestGateway(t, "split-test-key")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/seed" {
			http.SetCookie(w, &http.Cookie{Name: "business", Value: "one", Path: "/"})
		}
		fmt.Fprint(w, "upstream:", r.URL.RequestURI(), ":", r.Header.Get("Cookie"))
	}))
	defer backend.Close()
	if err := g.db.put(Application{ID: "one", Target: backend.URL}); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(http.HandlerFunc(g.proxyOnly))
	defer proxy.Close()
	_, err := fmt.Sscanf(strings.TrimPrefix(proxy.URL, "http://127.0.0.1:"), "%d", &g.proxyPort)
	if err != nil {
		t.Fatal(err)
	}
	admin := httptest.NewServer(http.HandlerFunc(g.adminOnly))
	defer admin.Close()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	check := func(base, path string, want int) string {
		t.Helper()
		res := doRequest(t, client, http.MethodGet, base+path, "", "")
		body := readBody(t, res)
		if res.StatusCode != want {
			t.Fatalf("GET %s: got %d, want %d: %s", path, res.StatusCode, want, body)
		}
		return body
	}
	login := doRequest(t, client, http.MethodPost, admin.URL+"/api/login", "split-test-key", "")
	if body := readBody(t, login); login.StatusCode != http.StatusOK {
		t.Fatalf("login: %s", body)
	}
	if page := check(admin.URL, "/", 200); !strings.Contains(page, fmt.Sprintf(`data-proxy-port="%d"`, g.proxyPort)) {
		t.Fatal("admin page did not publish the proxy port")
	}
	check(admin.URL, "/p/one/", 404)
	check(admin.URL, "/resource?__gw_route=%2Fp%2Fone", 404)
	check(proxy.URL, "/api/apps", 404)
	if got := check(proxy.URL, "/api/apps?__gw_route=%2Fp%2Fone", 200); got != "upstream:/api/apps:" {
		t.Fatalf("history path should reach only the upstream, got %q", got)
	}
	if got := check(proxy.URL, "/p/one/", 200); got != "upstream:/:" {
		t.Fatalf("proxy should use the same host's session without forwarding it, got %q", got)
	}
	check(proxy.URL, "/p/one/seed", 200)
	if got := check(proxy.URL, "/refresh?__gw_route=%2Fp%2Fone", 200); got != "upstream:/refresh:business=one" {
		t.Fatalf("History refresh should retain the upstream's business cookie, got %q", got)
	}
}

func TestAdminTokenUsesSharedGuard(t *testing.T) {
	g, srv := newTestGateway(t, "admin-test-key")
	g.loginGuard.delayBase, g.loginGuard.delayMax = 0, 0
	g.loginGuard.maxFails, g.loginGuard.lockBase = 2, time.Minute
	client := srv.Client()
	login := doRequest(t, client, http.MethodPost, srv.URL+"/api/login", "admin-test-key", "")
	cookies := login.Cookies()
	var body struct{ CSRF string }
	if err := json.Unmarshal([]byte(readBody(t, login)), &body); err != nil || body.CSRF == "" {
		t.Fatalf("invalid login: %v", err)
	}
	check := func(method, path, token string, code int) {
		t.Helper()
		res := doRequest(t, client, method, srv.URL+path, token, "")
		readBody(t, res)
		if res.StatusCode != code || (code == 429 && res.Header.Get("Retry-After") == "") {
			t.Fatalf("%s %s = %d, want %d", method, path, res.StatusCode, code)
		}
	}
	for range 3 {
		check(http.MethodGet, "/api/apps", "", 401)
	}
	check(http.MethodGet, "/api/apps", "wrong-key", 401)
	check(http.MethodPost, "/api/logout", "wrong-key", 401)
	check(http.MethodPost, "/api/login", "admin-test-key", 429)
	check(http.MethodGet, "/api/apps", "admin-test-key", 429)
	proxyReq := httptest.NewRequest(http.MethodGet, "http://gateway/p/test/", nil)
	proxyReq.RemoteAddr = "127.0.0.1:12345"
	proxyReq.Header.Set(proxyTokenHeader, "admin-test-key")
	proxyRes := httptest.NewRecorder()
	g.proxyOnly(proxyRes, proxyReq)
	if proxyRes.Code != 429 || proxyRes.Header().Get("Retry-After") == "" {
		t.Fatalf("proxy did not share the lock: %d", proxyRes.Code)
	}
	req := httptest.NewRequest(http.MethodGet, "http://gateway/api/apps", nil)
	for _, c := range cookies {
		req.AddCookie(c)
	}
	req.Header.Set("X-Gateway-Session", body.CSRF)
	req.RemoteAddr = proxyReq.RemoteAddr
	res := httptest.NewRecorder()
	g.adminOnly(res, req)
	if res.Code != 200 {
		t.Fatalf("valid admin session was locked: %d %s", res.Code, res.Body.String())
	}
}

func TestMappingUpdatesPreserveStoredRules(t *testing.T) {
	g, _ := newTestGateway(t, "store-test-key")
	const target = "http://127.0.0.1:8123"
	if err := g.db.put(Application{ID: "site", Target: target, Mappings: []Mapping{
		{ID: "a", Kind: "path", From: "/a", To: target}, {ID: "b", Kind: "path", From: "/b", To: target},
	}}); err != nil {
		t.Fatal(err)
	}
	call := func(method, path, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("X-Gateway-Token", "store-test-key")
		res := httptest.NewRecorder()
		g.adminOnly(res, req)
		return res.Code
	}
	const root = "/api/apps/site/maps"
	path := g.db.path
	g.db.path = t.TempDir() // 已存在的目录不能被配置文件替换。
	if code := call(http.MethodDelete, root+"/a", ""); code != 500 {
		t.Fatalf("delete when saving fails: got %d", code)
	}
	app, _ := g.db.get("site")
	if app.Mappings[0].ID != "a" || app.Mappings[1].ID != "b" {
		t.Fatalf("failed delete changed the in-memory rules: %v", app.Mappings)
	}
	g.db.path = path
	start, codes := make(chan struct{}), make(chan int, 8)
	for i := range 8 {
		go func() {
			<-start
			codes <- call(http.MethodPost, root, fmt.Sprintf(`{"kind":"path","from":"/c%d","to":%q}`, i, target))
		}()
	}
	close(start)
	for range 8 {
		if code := <-codes; code != 201 {
			t.Fatalf("concurrent add: %d", code)
		}
	}
	app, _ = g.db.get("site")
	if len(app.Mappings) != 10 {
		t.Fatalf("lost rules after concurrent add: %v", app.Mappings)
	}
	reloaded, err := newDB(path)
	if err != nil {
		t.Fatal(err)
	}
	onDisk, _ := reloaded.get("site")
	if !slices.Equal(app.Mappings, onDisk.Mappings) {
		t.Fatal("on-disk rules differ from in-memory rules")
	}
}

func TestHistoryRouteChoosesExplicitApp(t *testing.T) {
	g, srv := newTestGateway(t, "history-test-key")
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, r.URL.RequestURI())
	}))
	defer backend.Close()
	for _, id := range []string{"one", "two"} {
		if err := g.db.put(Application{ID: id, Target: backend.URL + "/" + id + "/", HistoryMode: true}); err != nil {
			t.Fatal(err)
		}
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	login := doRequest(t, client, http.MethodPost, srv.URL+"/api/login", "history-test-key", "")
	cookies := login.Cookies()
	readBody(t, login)
	request := func(path, ref string, auth bool, status int, want string) {
		t.Helper()
		r, err := http.NewRequest(http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Referer", ref)
		if auth {
			for _, c := range cookies {
				r.AddCookie(c)
			}
			r.AddCookie(&http.Cookie{Name: "__gw_app", Value: "two"})
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		got := readBody(t, res)
		if status == http.StatusTemporaryRedirect {
			got = res.Header.Get("Location")
		}
		if res.StatusCode != status || want != "" && got != want {
			t.Fatalf("GET %s = %d %q; want %d %q", path, res.StatusCode, got, status, want)
		}
	}
	one := "__gw_route=" + url.QueryEscape("/p/one")
	two := "__gw_route=" + url.QueryEscape("/p/two")
	request("/shared?"+two, "", true, 307, "/p/two/shared")
	request("/shared?b=a%20b&"+one+"&a=%7E", "", true, 307, "/p/one/shared?b=a%20b&a=%7E")
	request("/p/one/shared?b=a%20b&"+one+"&a=%7E", "", true, 200, "/one/shared?b=a%20b&a=%7E")
	request("/?"+one, "", true, 307, "/p/one/")
	request("/shared", srv.URL+"/previous?"+one, true, 307, "/p/one/shared")
	request("/shared?original=%2Fp%2Fone%2F&"+one, "", true, 307, "/p/one/shared?original=%2F")
	request("/shared?"+one, "", false, 404, "")
	request("/shared?"+one+"&"+two, "", true, 404, "")
	request("/shared?__gw_route=%2Fp%2Funknown", "", true, 404, "")
	request("/shared", "", true, 404, "")
}

func TestHistoryAddressBarRecovery(t *testing.T) {
	g, _ := newTestGateway(t, "history-recovery-key")
	if err := g.db.put(Application{ID: "site", Target: "http://127.0.0.1:1", HistoryMode: true}); err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRecorder()
	g.auth.login(login, httptest.NewRequest(http.MethodPost, "/api/login", nil))
	for _, tc := range []struct {
		name, method, path, site, mode, dest, accept, referer, mount string
		handler                                                      http.HandlerFunc
		auth, recover                                                bool
		status                                                       int
	}{
		{"地址栏", "GET", "/admin?q=a%20b", "none", "navigate", "document", "", "", "", g.route, true, true, 404},
		{"明文 HTTP 地址栏", "GET", "/admin?q=a%20b", "", "", "", "text/html,application/xhtml+xml,*/*;q=0.8", "", "", g.route, true, true, 404},
		{"无会话", "GET", "/admin", "none", "navigate", "document", "", "", "", g.route, false, false, 404},
		{"无会话的明文地址栏", "GET", "/admin", "", "", "", "text/html", "", "", g.route, false, false, 404},
		{"普通请求", "GET", "/admin", "", "", "", "", "", "", g.route, true, false, 404},
		{"非文档 Accept", "GET", "/admin", "", "", "", "*/*", "", "", g.route, true, false, 404},
		{"iframe", "GET", "/admin", "none", "navigate", "iframe", "", "", "", g.route, true, false, 404},
		{"外站链接", "GET", "/admin", "cross-site", "navigate", "document", "", "", "", g.route, true, false, 404},
		{"POST", "POST", "/admin", "none", "navigate", "document", "", "", "", g.route, true, false, 404},
		{"管理首页", "GET", "/", "none", "navigate", "document", "", "", "", g.route, true, false, 200},
		{"独立管理端", "GET", "/admin", "none", "navigate", "document", "", "", "", g.adminOnly, true, false, 404},
		{"独立代理端的业务路径", "GET", "/api/apps", "none", "navigate", "document", "", "", "", g.proxyOnly, true, true, 404},
		{"级联内层", "GET", "/admin", "none", "navigate", "document", "", "", "/p/outer", g.proxyOnly, true, false, 404},
		{"现有标识", "GET", "/admin?__gw_route=%2Fp%2Fsite", "none", "navigate", "document", "", "", "", g.route, true, false, 307},
		{"无效标识", "GET", "/admin?__gw_route=bad", "none", "navigate", "document", "", "", "", g.route, true, false, 404},
		{"Referer", "GET", "/admin", "none", "navigate", "document", "", "http://gateway/list?__gw_route=%2Fp%2Fsite", "", g.route, true, false, 307},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, "http://gateway"+tc.path, nil)
			r.Header.Set("Sec-Fetch-Site", tc.site)
			r.Header.Set("Sec-Fetch-Mode", tc.mode)
			r.Header.Set("Sec-Fetch-Dest", tc.dest)
			r.Header.Set("Accept", tc.accept)
			r.Header.Set("Referer", tc.referer)
			r.Header.Set(mountHeader, tc.mount)
			if tc.auth {
				for _, c := range login.Result().Cookies() {
					if c.Name == "__gw_hint" {
						r.AddCookie(c)
					}
				}
			}
			w := httptest.NewRecorder()
			tc.handler(w, r)
			body := w.Body.String()
			if w.Code != tc.status || strings.Contains(body, "sessionStorage.getItem('__gw_route')") != tc.recover {
				t.Fatalf("status/recovery = %d/%t; want %d/%t", w.Code, strings.Contains(body, "sessionStorage.getItem('__gw_route')"), tc.status, tc.recover)
			}
			if tc.recover {
				nonce, _, _ := strings.Cut(strings.TrimPrefix(w.Header().Get("Content-Security-Policy"), "default-src 'none'; base-uri 'none'; frame-ancestors 'none'; script-src 'nonce-"), "'")
				if nonce == "" || !strings.Contains(body, `<script nonce="`+nonce+`">`) ||
					w.Header().Get("Content-Type") != "text/html; charset=utf-8" || w.Header().Get("Cache-Control") != "no-store" ||
					w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" {
					t.Fatal("恢复页必须不可缓存，只执行预期脚本，不设置 Cookie 或直接重定向")
				}
			}
		})
	}
}
