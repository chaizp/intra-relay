package main

// 本文件验证「代理密钥级联」（每层只认证 X-Gateway-Proxy-Token 基础头，
// 数字后缀 -1..-7 表示后续层）的端到端行为、配置生命周期与安全边界。
//
// 测试使用 httptest 在本机搭建网关链，不访问真实服务；转发是否发生通过
// 目标后端的命中计数与请求快照判断，不做基于 sleep 的等待。

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// cascadeMaxSubsequent 是契约允许的最大后续层数：-1 到 -7。
const cascadeMaxSubsequent = 7

func proxyTokenName(layer int) string {
	if layer == 0 {
		return proxyTokenHeader
	}
	return fmt.Sprintf("%s-%d", proxyTokenHeader, layer)
}

// cascadeObservation 是最终业务后端看到的请求快照。
type cascadeObservation struct {
	method        string
	path          string
	rawQuery      string
	body          string
	contentType   string
	cookie        string
	authorization string
	gatewayToken  string
	proxyHeader   string
	header        http.Header
	trailer       http.Header
}

// cascadeProbe 是一个记录全部命中请求的最终业务后端。
type cascadeProbe struct {
	srv      *httptest.Server
	observed chan cascadeObservation
	hits     int32
}

func newCascadeProbe(t *testing.T) *cascadeProbe {
	t.Helper()
	p := &cascadeProbe{observed: make(chan cascadeObservation, 32)}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "cannot read body", http.StatusInternalServerError)
			return
		}
		obs := cascadeObservation{
			method:        r.Method,
			path:          r.URL.Path,
			rawQuery:      r.URL.RawQuery,
			body:          string(data),
			contentType:   r.Header.Get("Content-Type"),
			cookie:        r.Header.Get("Cookie"),
			authorization: r.Header.Get("Authorization"),
			gatewayToken:  r.Header.Get("X-Gateway-Token"),
			proxyHeader:   r.Header.Get(proxyTokenHeader),
			header:        r.Header.Clone(),
			trailer:       r.Trailer.Clone(),
		}
		atomic.AddInt32(&p.hits, 1)
		p.observed <- obs
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *cascadeProbe) hitCount() int { return int(atomic.LoadInt32(&p.hits)) }

// take 取出最近一次命中；转发是同步完成的，因此响应返回后记录必然已入队。
func (p *cascadeProbe) take(t *testing.T) cascadeObservation {
	t.Helper()
	select {
	case obs := <-p.observed:
		return obs
	default:
		t.Fatalf("目标未收到应有的请求（命中数=%d）", p.hitCount())
		return cascadeObservation{}
	}
}

func assertNoProxyTokenHeader(t *testing.T, h http.Header, where string) {
	t.Helper()
	prefix := strings.ToLower(proxyTokenHeader)
	for name := range h {
		if strings.HasPrefix(strings.ToLower(name), prefix) {
			t.Fatalf("%s 泄漏了代理凭据头 %q", where, name)
		}
	}
}

// assertProbeClean 断言最终业务端看不到任何代理密钥头，也没有业务 Cookie。
func assertProbeClean(t *testing.T, obs cascadeObservation) {
	t.Helper()
	if obs.proxyHeader != "" {
		t.Fatalf("业务端收到了代理凭据值 %q", obs.proxyHeader)
	}
	assertNoProxyTokenHeader(t, obs.header, "上游请求头")
	assertNoProxyTokenHeader(t, obs.trailer, "上游请求尾")
	if obs.cookie != "" {
		t.Fatalf("无可信 Cookie 的级联请求不应把 Cookie 转发给业务端，得到 %q", obs.cookie)
	}
}

// cascadeDo 发送带基础头/编号头的请求；tokens 的 key 0 表示基础头，1..7 表示 -1..-7。
func cascadeDo(t *testing.T, client *http.Client, method, urlStr string, tokens map[int]string, headers http.Header, cookies []*http.Cookie, body string) *http.Response {
	t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequest(method, urlStr, reader)
	if err != nil {
		t.Fatal(err)
	}
	for layer, value := range tokens {
		req.Header.Add(proxyTokenName(layer), value)
	}
	for name, values := range headers {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	for _, cookie := range cookies {
		req.AddCookie(cookie)
	}
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func cascadeStatus(t *testing.T, res *http.Response, want int, context string) string {
	t.Helper()
	body := readBody(t, res)
	if res.StatusCode != want {
		t.Fatalf("%s: status=%d, want %d, body=%q", context, res.StatusCode, want, body)
	}
	return body
}

// requireCascadeRefusal 断言请求被网关拒绝（4xx），且没有任何响应泄漏。
func requireCascadeRefusal(t *testing.T, res *http.Response, context string) string {
	t.Helper()
	body := readBody(t, res)
	if res.StatusCode < 400 || res.StatusCode >= 500 {
		t.Fatalf("%s: 期望 4xx 拒绝，实际 status=%d body=%q", context, res.StatusCode, body)
	}
	return body
}

// cascadeLoginCookies 直接登录某层网关，返回该层签发的会话 Cookie。
func cascadeLoginCookies(t *testing.T, client *http.Client, baseURL, token string) []*http.Cookie {
	t.Helper()
	res := doRequest(t, client, "POST", baseURL+"/api/login", token, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("登录 %s 失败: %s", baseURL, readBody(t, res))
	}
	cookies := res.Cookies()
	_ = res.Body.Close()
	if len(cookies) == 0 {
		t.Fatal("登录未返回会话 Cookie")
	}
	return cookies
}

// TestCascadeTokenChainDirect 验证每层只用基础头认证、编号头逐跳下移，
// GET/POST 查询与请求体、业务 Authorization 原样到达最终业务端。
func TestCascadeTokenChainDirect(t *testing.T) {
	t.Run("two layers GET and POST", func(t *testing.T) {
		probe := newCascadeProbe(t)
		inner, innerSrv := newTestGateway(t, "inner-token")
		if err := inner.db.put(Application{ID: "inner-app", Name: "inner", Target: probe.srv.URL}); err != nil {
			t.Fatal(err)
		}
		outer, outerSrv := newTestGateway(t, "outer-token")
		if err := outer.db.put(Application{ID: "outer-app", Name: "outer", Target: innerSrv.URL, AllowCascadeTokens: true}); err != nil {
			t.Fatal(err)
		}
		tokens := map[int]string{0: "outer-token", 1: "inner-token"}
		headers := http.Header{
			"Authorization":   {"Bearer business-secret"},
			"X-Gateway-Token": {"inner-admin-key"},
		}

		res := cascadeDo(t, outerSrv.Client(), "GET",
			outerSrv.URL+"/p/outer-app/p/inner-app/v1/items?limit=2&q=a%2Bb",
			tokens, headers, nil, "")
		if body := cascadeStatus(t, res, http.StatusOK, "两层 GET"); body != "ok" {
			t.Fatalf("响应体 = %q", body)
		}
		obs := probe.take(t)
		assertProbeClean(t, obs)
		if obs.method != "GET" || obs.path != "/v1/items" || obs.rawQuery != "limit=2&q=a%2Bb" {
			t.Fatalf("GET 到达业务端不匹配: %#v", obs)
		}
		if obs.authorization != "Bearer business-secret" || obs.gatewayToken != "inner-admin-key" {
			t.Fatalf("业务 Authorization / X-Gateway-Token 被破坏: %#v", obs)
		}

		res = cascadeDo(t, outerSrv.Client(), "POST",
			outerSrv.URL+"/p/outer-app/p/inner-app/v1/items?filter=recent",
			tokens,
			http.Header{"Authorization": {"Bearer business-secret"}, "Content-Type": {"application/json"}},
			nil, `{"page":1}`)
		if body := cascadeStatus(t, res, http.StatusOK, "两层 POST"); body != "ok" {
			t.Fatalf("响应体 = %q", body)
		}
		obs = probe.take(t)
		assertProbeClean(t, obs)
		if obs.method != "POST" || obs.path != "/v1/items" || obs.rawQuery != "filter=recent" || obs.body != `{"page":1}` {
			t.Fatalf("POST 到达业务端不匹配: %#v", obs)
		}
		if obs.contentType != "application/json" || obs.authorization != "Bearer business-secret" {
			t.Fatalf("POST 内容类型或业务认证丢失: %#v", obs)
		}
	})

	t.Run("three layers shift twice", func(t *testing.T) {
		probe := newCascadeProbe(t)
		third, thirdSrv := newTestGateway(t, "layer-3-token")
		if err := third.db.put(Application{ID: "app-3", Name: "third", Target: probe.srv.URL}); err != nil {
			t.Fatal(err)
		}
		second, secondSrv := newTestGateway(t, "layer-2-token")
		if err := second.db.put(Application{ID: "app-2", Name: "second", Target: thirdSrv.URL, AllowCascadeTokens: true}); err != nil {
			t.Fatal(err)
		}
		first, firstSrv := newTestGateway(t, "layer-1-token")
		if err := first.db.put(Application{ID: "app-1", Name: "first", Target: secondSrv.URL, AllowCascadeTokens: true}); err != nil {
			t.Fatal(err)
		}
		tokens := map[int]string{0: "layer-1-token", 1: "layer-2-token", 2: "layer-3-token"}
		res := cascadeDo(t, firstSrv.Client(), "GET",
			firstSrv.URL+"/p/app-1/p/app-2/p/app-3/echo?x=1", tokens, nil, nil, "")
		cascadeStatus(t, res, http.StatusOK, "三层 GET")
		obs := probe.take(t)
		assertProbeClean(t, obs)
		if obs.path != "/echo" || obs.rawQuery != "x=1" {
			t.Fatalf("三层后到达业务端路径错误: %#v", obs)
		}
	})

	t.Run("each layer authenticates only the promoted base header", func(t *testing.T) {
		probe := newCascadeProbe(t)
		inner, innerSrv := newTestGateway(t, "inner-token")
		if err := inner.db.put(Application{ID: "inner-app", Name: "inner", Target: probe.srv.URL}); err != nil {
			t.Fatal(err)
		}
		outer, outerSrv := newTestGateway(t, "outer-token")
		if err := outer.db.put(Application{ID: "outer-app", Name: "outer", Target: innerSrv.URL, AllowCascadeTokens: true}); err != nil {
			t.Fatal(err)
		}
		// 外层密钥正确、只提供给下一层的 -1 错误：必须由内层以 401 拒绝，
		// 不能被外层的「一次认证整条链」蒙混过去。
		res := cascadeDo(t, outerSrv.Client(), "GET", outerSrv.URL+"/p/outer-app/p/inner-app/resource",
			map[int]string{0: "outer-token", 1: "wrong-inner-token"}, nil, nil, "")
		cascadeStatus(t, res, http.StatusUnauthorized, "错误的下一层密钥")
		if probe.hitCount() != 0 {
			t.Fatalf("错误的下一层密钥被转发到业务端（命中=%d）", probe.hitCount())
		}
		// 正确密钥仍可继续使用，且失败记录不会锁死同一来源。
		res = cascadeDo(t, outerSrv.Client(), "GET", outerSrv.URL+"/p/outer-app/p/inner-app/resource",
			map[int]string{0: "outer-token", 1: "inner-token"}, nil, nil, "")
		cascadeStatus(t, res, http.StatusOK, "更正后的下一层密钥")
		_ = probe.take(t)
	})

	t.Run("seven subsequent tokens reach the eighth gateway", func(t *testing.T) {
		const layers = cascadeMaxSubsequent + 1 // 基础头 + 7 个编号头 = 8 层
		probe := newCascadeProbe(t)
		tokens := make([]string, layers)
		servers := make([]*httptest.Server, layers)
		nextURL := probe.srv.URL
		for i := layers - 1; i >= 0; i-- {
			tokens[i] = fmt.Sprintf("cascade-token-%d", i)
			g, sv := newTestGateway(t, tokens[i])
			app := Application{
				ID:                 fmt.Sprintf("layer-%d", i),
				Name:               fmt.Sprintf("layer %d", i),
				Target:             nextURL,
				AllowCascadeTokens: i < layers-1,
			}
			if err := g.db.put(app); err != nil {
				t.Fatal(err)
			}
			servers[i] = sv
			nextURL = sv.URL
		}
		outerSrv := servers[0]
		parts := make([]string, 0, layers)
		for i := 0; i < layers; i++ {
			parts = append(parts, fmt.Sprintf("p/layer-%d", i))
		}
		path := "/" + strings.Join(parts, "/") + "/resource?depth=8"
		headers := make(map[int]string, layers)
		for i := 0; i < layers; i++ {
			headers[i] = tokens[i]
		}
		res := cascadeDo(t, outerSrv.Client(), "GET", outerSrv.URL+path, headers, nil, nil, "")
		cascadeStatus(t, res, http.StatusOK, "七层后续密钥")
		obs := probe.take(t)
		assertProbeClean(t, obs)
		if obs.path != "/resource" || obs.rawQuery != "depth=8" {
			t.Fatalf("最深链到达业务端不匹配: %#v", obs)
		}

		// -8 超出契约允许的最大编号：必须在某一层被拒绝且业务端无命中。
		hitsBefore := probe.hitCount()
		tooDeep := make(map[int]string, layers+1)
		for i := 0; i < layers; i++ {
			tooDeep[i] = tokens[i]
		}
		tooDeep[cascadeMaxSubsequent+1] = "one-too-many"
		rejected := cascadeDo(t, outerSrv.Client(), "GET", outerSrv.URL+path, tooDeep, nil, nil, "")
		requireCascadeRefusal(t, rejected, "-8 超限编号")
		if probe.hitCount() != hitsBefore {
			t.Fatalf("-8 超限请求仍被转发到了业务端（命中 %d -> %d）", hitsBefore, probe.hitCount())
		}
	})
}

// TestCascadeTokenCookieAtCurrentLayer 验证原有 Cookie 认证保持有效，
// 且当前层只提供 -1 给下一层时密钥能正确上移为基础头。
func TestCascadeTokenCookieAtCurrentLayer(t *testing.T) {
	probe := newCascadeProbe(t)
	inner, innerSrv := newTestGateway(t, "inner-token")
	if err := inner.db.put(Application{ID: "inner-app", Name: "inner", Target: probe.srv.URL}); err != nil {
		t.Fatal(err)
	}
	outer, outerSrv := newTestGateway(t, "outer-token")
	if err := outer.db.put(Application{ID: "outer-app", Name: "outer", Target: innerSrv.URL, AllowCascadeTokens: true}); err != nil {
		t.Fatal(err)
	}
	if err := outer.db.put(Application{ID: "direct-app", Name: "direct", Target: probe.srv.URL}); err != nil {
		t.Fatal(err)
	}
	cookies := cascadeLoginCookies(t, outerSrv.Client(), outerSrv.URL, "outer-token")

	// 1. 原有单层 Cookie 行为不变。
	res := cascadeDo(t, outerSrv.Client(), "GET", outerSrv.URL+"/p/direct-app/resource",
		nil, nil, cookies, "")
	cascadeStatus(t, res, http.StatusOK, "Cookie 单层")
	obs := probe.take(t)
	assertProbeClean(t, obs)
	if obs.path != "/resource" {
		t.Fatalf("Cookie 单层路径错误: %#v", obs)
	}

	// 2. 当前层 Cookie 认证，只提供 -1 给下一层：外层不得要求基础头。
	res = cascadeDo(t, outerSrv.Client(), "GET", outerSrv.URL+"/p/outer-app/p/inner-app/cookie-layer",
		map[int]string{1: "inner-token"}, nil, cookies, "")
	cascadeStatus(t, res, http.StatusOK, "Cookie + 仅 -1")
	obs = probe.take(t)
	assertProbeClean(t, obs)
	if obs.path != "/cookie-layer" {
		t.Fatalf("Cookie + 仅 -1 路径错误: %#v", obs)
	}

	// 3. 没有 Cookie 时，只有编号头不能认证当前层。
	res = cascadeDo(t, outerSrv.Client(), "GET", outerSrv.URL+"/p/outer-app/p/inner-app/cookie-layer",
		map[int]string{1: "inner-token"}, nil, nil, "")
	cascadeStatus(t, res, http.StatusUnauthorized, "仅 -1 认证当前层")
	if probe.hitCount() != 2 {
		t.Fatalf("仅 -1 的未认证请求被转发（命中=%d）", probe.hitCount())
	}

	// 4. Cookie 认证同样不豁免「下级路径」规则：编号头发给普通业务路径仍拒绝。
	res = cascadeDo(t, outerSrv.Client(), "GET", outerSrv.URL+"/p/direct-app/resource",
		map[int]string{1: "inner-token"}, nil, cookies, "")
	requireCascadeRefusal(t, res, "Cookie + 编号头 + 普通业务路径")
	if probe.hitCount() != 2 {
		t.Fatalf("Cookie 请求的编号头被发往普通业务路径（命中=%d）", probe.hitCount())
	}
}

// TestCascadeTokenPolicyRefusals 验证存在后续头时，只有「开关打开 + 下级
// /p/{id} 路径 + 默认直连 Target」才允许前移；其余情况拒绝且目标零命中。
func TestCascadeTokenPolicyRefusals(t *testing.T) {
	probe := newCascadeProbe(t)
	mappedProbe := newCascadeProbe(t)
	g, sv := newTestGateway(t, "outer-token")
	apps := []Application{
		{ID: "plain", Name: "plain", Target: probe.srv.URL},
		{ID: "trusted", Name: "trusted", Target: probe.srv.URL, AllowCascadeTokens: true},
		{ID: "mapped", Name: "mapped", Target: probe.srv.URL, AllowCascadeTokens: true,
			Mappings: []Mapping{{Kind: "path", From: "/p/anything", To: mappedProbe.srv.URL}}},
		{ID: "auto", Name: "auto", Target: probe.srv.URL, AllowCascadeTokens: true, AutoDiscover: true},
	}
	for _, app := range apps {
		if err := g.db.put(app); err != nil {
			t.Fatal(err)
		}
	}
	client := sv.Client()
	tokens := map[int]string{0: "outer-token", 1: "inner-token"}

	// 正面对照：不存在剩余头时旧逻辑照常放行，证明拒绝来自级联策略本身。
	res := cascadeDo(t, client, "GET", sv.URL+"/p/trusted/resource", map[int]string{0: "outer-token"}, nil, nil, "")
	cascadeStatus(t, res, http.StatusOK, "无剩余头的普通业务")
	_ = probe.take(t)
	baseline := probe.hitCount()

	origin := base64.RawURLEncoding.EncodeToString([]byte(probe.srv.URL))
	cases := []struct {
		name string
		url  string
	}{
		{"开关关闭", sv.URL + "/p/plain/p/anything/x"},
		{"普通业务路径", sv.URL + "/p/trusted/resource"},
		{"命中路径映射", sv.URL + "/p/mapped/p/anything/x"},
		{"命中来源自动发现", sv.URL + "/p/auto/_o/" + origin + "/p/anything/x"},
		{"前缀相似但不是下级段", sv.URL + "/p/trusted/pfoo/x"},
		{"下级路径缺少 id", sv.URL + "/p/trusted/p/"},
		{"下级路径缺少 id 与斜杠", sv.URL + "/p/trusted/p"},
		{"点段折叠后变成普通业务", sv.URL + "/p/trusted/p/../secret"},
	}
	for _, tc := range cases {
		res := cascadeDo(t, client, "GET", tc.url, tokens, nil, nil, "")
		requireCascadeRefusal(t, res, tc.name)
		if probe.hitCount() != baseline {
			t.Fatalf("%s: 目标收到了被拒绝的请求（命中 %d -> %d）", tc.name, baseline, probe.hitCount())
		}
		if mappedProbe.hitCount() != 0 {
			t.Fatalf("%s: 映射目标收到了被拒绝的请求（命中=%d）", tc.name, mappedProbe.hitCount())
		}
	}
}

// TestCascadeTokenMalformedHeaders 验证重复、空、跳号、非法与越界编号
// 一律拒绝且不转发；基础头错误时不得改用 -1 等编号头认证。
func TestCascadeTokenMalformedHeaders(t *testing.T) {
	probe := newCascadeProbe(t)
	g, sv := newTestGateway(t, "gateway-secret")
	if err := g.db.put(Application{ID: "app", Name: "app", Target: probe.srv.URL, AllowCascadeTokens: true}); err != nil {
		t.Fatal(err)
	}
	// 关闭失败延迟并放宽锁定阈值，使断言聚焦于协议校验而不是限速。
	g.loginGuard.delayBase = 0
	g.loginGuard.delayMax = 0
	g.loginGuard.maxFails = 1000
	g.loginGuard.lockBase = time.Millisecond

	client := sv.Client()
	url := sv.URL + "/p/app/resource"
	cases := []struct {
		name    string
		tokens  map[int]string
		headers http.Header
	}{
		{"基础头重复", map[int]string{0: "gateway-secret"}, http.Header{proxyTokenHeader: {"gateway-secret"}}},
		{"编号头重复", map[int]string{0: "gateway-secret", 1: "inner"}, http.Header{proxyTokenName(1): {"inner"}}},
		{"基础头为空", map[int]string{0: ""}, nil},
		{"编号头为空", map[int]string{0: "gateway-secret", 1: ""}, nil},
		{"跳号缺 -1", map[int]string{0: "gateway-secret", 2: "inner"}, nil},
		{"跳号缺 -2", map[int]string{0: "gateway-secret", 1: "a", 3: "c"}, nil},
		{"-0 编号", map[int]string{0: "gateway-secret"}, http.Header{proxyTokenHeader + "-0": {"zero"}}},
		{"-8 编号", map[int]string{0: "gateway-secret", 8: "too-deep"}, nil},
		{"非数字编号", map[int]string{0: "gateway-secret"}, http.Header{proxyTokenHeader + "-abc": {"x"}}},
		{"数字后带字符", map[int]string{0: "gateway-secret"}, http.Header{proxyTokenHeader + "-1x": {"x"}}},
		{"前导零编号", map[int]string{0: "gateway-secret"}, http.Header{proxyTokenHeader + "-01": {"x"}}},
	}
	for _, tc := range cases {
		res := cascadeDo(t, client, "GET", url, tc.tokens, tc.headers, nil, "")
		body := requireCascadeRefusal(t, res, tc.name)
		if strings.Contains(body, "gateway-secret") || strings.Contains(body, "inner") {
			t.Fatalf("%s: 拒绝响应泄漏了凭据值: %q", tc.name, body)
		}
		if probe.hitCount() != 0 {
			t.Fatalf("%s: 非法凭据请求被转发到目标（命中=%d）", tc.name, probe.hitCount())
		}
	}

	// 基础头错误时，即使 -1 正确也不能从编号头寻找匹配。
	res := cascadeDo(t, client, "GET", url, map[int]string{0: "wrong-secret", 1: "gateway-secret"}, nil, nil, "")
	cascadeStatus(t, res, http.StatusUnauthorized, "错误基础头 + 正确 -1")
	if probe.hitCount() != 0 {
		t.Fatalf("错误基础头请求被转发（命中=%d）", probe.hitCount())
	}

	// 只有编号头、没有基础头也不能认证。
	res = cascadeDo(t, client, "GET", url, map[int]string{1: "gateway-secret"}, nil, nil, "")
	requireCascadeRefusal(t, res, "只有 -1 没有基础头")
	if probe.hitCount() != 0 {
		t.Fatalf("仅编号头请求被转发（命中=%d）", probe.hitCount())
	}
}

// TestCascadeTokenHopByHopAndTrailers 验证 Connection 声明的编号头与
// Trailer 中的代理凭据都不会到达最终业务端，也不能用于认证。
func TestCascadeTokenHopByHopAndTrailers(t *testing.T) {
	setFastGuard := func(g *Gateway) {
		g.loginGuard.delayBase = 0
		g.loginGuard.delayMax = 0
	}

	t.Run("Trailer 中的代理凭据不能认证或转发", func(t *testing.T) {
		probe := newCascadeProbe(t)
		g, sv := newTestGateway(t, "gateway-secret")
		setFastGuard(g)
		if err := g.db.put(Application{ID: "app", Name: "app", Target: probe.srv.URL}); err != nil {
			t.Fatal(err)
		}

		// 只有 Trailer 携带基础头：不得认证。
		req, err := http.NewRequest("POST", sv.URL+"/p/app/resource", strings.NewReader("payload"))
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = -1 // 强制 chunked，才能发送 trailer
		req.Trailer = http.Header{proxyTokenHeader: {"gateway-secret"}}
		req.Header.Set("Content-Type", "text/plain")
		res, err := sv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		requireCascadeRefusal(t, res, "Trailer 认证")
		if probe.hitCount() != 0 {
			t.Fatalf("Trailer 中的代理凭据被当作认证通过（命中=%d）", probe.hitCount())
		}

		// 基础头认证通过，同时用 Trailer 偷带编号凭据：业务端不得看到。
		req, err = http.NewRequest("POST", sv.URL+"/p/app/resource", strings.NewReader("payload"))
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = -1
		req.Header.Set(proxyTokenHeader, "gateway-secret")
		req.Header.Set("Content-Type", "text/plain")
		req.Trailer = http.Header{
			proxyTokenName(1): {"leaked-inner"},
			proxyTokenName(2): {"leaked-deeper"},
		}
		res, err = sv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if probe.hitCount() > 0 {
			body := readBody(t, res)
			if res.StatusCode != http.StatusOK {
				t.Fatalf("Trailer 请求被转发但状态异常: %d body=%q", res.StatusCode, body)
			}
			obs := probe.take(t)
			assertNoProxyTokenHeader(t, obs.header, "上游请求头")
			assertNoProxyTokenHeader(t, obs.trailer, "上游请求尾")
		} else {
			requireCascadeRefusal(t, res, "Trailer 偷带编号凭据")
		}
	})

	t.Run("Connection 声明编号头为 hop-by-hop", func(t *testing.T) {
		probe := newCascadeProbe(t)
		g, sv := newTestGateway(t, "gateway-secret")
		setFastGuard(g)
		if err := g.db.put(Application{ID: "app", Name: "app", Target: probe.srv.URL, AllowCascadeTokens: true}); err != nil {
			t.Fatal(err)
		}
		res := cascadeDo(t, sv.Client(), "GET", sv.URL+"/p/app/resource",
			map[int]string{0: "gateway-secret", 1: "inner"},
			http.Header{"Connection": {proxyTokenName(1)}}, nil, "")
		if probe.hitCount() > 0 {
			body := readBody(t, res)
			if res.StatusCode != http.StatusOK {
				t.Fatalf("Connection 请求被转发但状态异常: %d body=%q", res.StatusCode, body)
			}
			obs := probe.take(t)
			assertProbeClean(t, obs)
		} else {
			requireCascadeRefusal(t, res, "Connection 声明编号头")
		}
	})

	t.Run("跨层 Trailer 不会漏到最终业务端", func(t *testing.T) {
		probe := newCascadeProbe(t)
		inner, innerSrv := newTestGateway(t, "inner-token")
		if err := inner.db.put(Application{ID: "inner-app", Name: "inner", Target: probe.srv.URL}); err != nil {
			t.Fatal(err)
		}
		outer, outerSrv := newTestGateway(t, "outer-token")
		if err := outer.db.put(Application{ID: "outer-app", Name: "outer", Target: innerSrv.URL, AllowCascadeTokens: true}); err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest("POST", outerSrv.URL+"/p/outer-app/p/inner-app/resource", strings.NewReader("payload"))
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = -1
		req.Header.Set(proxyTokenHeader, "outer-token")
		req.Header.Set(proxyTokenName(1), "inner-token")
		req.Header.Set("Content-Type", "text/plain")
		req.Trailer = http.Header{proxyTokenName(5): {"leaked-deeper"}}
		res, err := outerSrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if probe.hitCount() > 0 {
			_ = readBody(t, res)
			obs := probe.take(t)
			assertNoProxyTokenHeader(t, obs.header, "最终业务端请求头")
			assertNoProxyTokenHeader(t, obs.trailer, "最终业务端请求尾")
		} else {
			requireCascadeRefusal(t, res, "跨层 Trailer")
		}
	})
}

// TestCascadeTokenSecurityBoundaries 验证 CIDR 拒绝与失败限速不因级联而削弱。
func TestCascadeTokenSecurityBoundaries(t *testing.T) {
	t.Run("级联路径仍受目标 CIDR 限制", func(t *testing.T) {
		g, sv := newTestGateway(t, "gateway-secret")
		if err := g.db.put(Application{ID: "meta", Name: "meta", Target: "http://169.254.169.254/", AllowCascadeTokens: true}); err != nil {
			t.Fatal(err)
		}
		res := cascadeDo(t, sv.Client(), "GET", sv.URL+"/p/meta/p/anything/x",
			map[int]string{0: "gateway-secret", 1: "inner"}, nil, nil, "")
		cascadeStatus(t, res, http.StatusForbidden, "元数据地址")
	})

	t.Run("错误基础头仍计入失败并触发锁定", func(t *testing.T) {
		probe := newCascadeProbe(t)
		g, sv := newTestGateway(t, "gateway-secret")
		g.loginGuard.delayBase = 0
		g.loginGuard.delayMax = 0
		g.loginGuard.maxFails = 2
		g.loginGuard.lockBase = time.Hour
		if err := g.db.put(Application{ID: "app", Name: "app", Target: probe.srv.URL, AllowCascadeTokens: true}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			res := cascadeDo(t, sv.Client(), "GET", sv.URL+"/p/app/p/anything/x",
				map[int]string{0: "wrong-secret", 1: "gateway-secret"}, nil, nil, "")
			cascadeStatus(t, res, http.StatusUnauthorized, fmt.Sprintf("第 %d 次错误基础头", i+1))
		}
		locked := cascadeDo(t, sv.Client(), "GET", sv.URL+"/p/app/p/anything/x",
			map[int]string{0: "gateway-secret", 1: "gateway-secret"}, nil, nil, "")
		if locked.Header.Get("Retry-After") == "" {
			t.Fatal("锁定响应缺少 Retry-After")
		}
		cascadeStatus(t, locked, http.StatusTooManyRequests, "锁定后正确密钥")
		if probe.hitCount() != 0 {
			t.Fatalf("锁定期间请求仍被转发（命中=%d）", probe.hitCount())
		}
	})
}

// TestCascadeTokenApplicationConfig 验证 allowCascadeTokens 的 CRUD、持久化、
// 旧 PUT 省略字段保持，以及修改 target 时关闭信任。
func TestCascadeTokenApplicationConfig(t *testing.T) {
	probe := newCascadeProbe(t)
	g, sv := newTestGateway(t, "admin-secret")
	client := sv.Client()
	base := sv.URL

	create := func(body string) (Application, string) {
		t.Helper()
		res := doRequest(t, client, "POST", base+"/api/apps", "admin-secret", body)
		text := readBody(t, res)
		if res.StatusCode != http.StatusCreated {
			t.Fatalf("创建应用失败: status=%d body=%q", res.StatusCode, text)
		}
		var app Application
		if err := json.Unmarshal([]byte(text), &app); err != nil {
			t.Fatalf("解析创建响应: %v (%s)", err, text)
		}
		return app, text
	}

	defaultApp, defaultBody := create(fmt.Sprintf(`{"name":"default","target":%q}`, probe.srv.URL))
	if defaultApp.AllowCascadeTokens {
		t.Fatalf("默认 allowCascadeTokens 应为 false: %s", defaultBody)
	}
	trusted, trustedBody := create(fmt.Sprintf(`{"name":"trusted","target":%q,"allowCascadeTokens":true}`, probe.srv.URL))
	if !trusted.AllowCascadeTokens {
		t.Fatalf("创建时 allowCascadeTokens 未生效: %s", trustedBody)
	}
	var raw map[string]any
	if err := json.Unmarshal([]byte(trustedBody), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["allowCascadeTokens"] != true {
		t.Fatalf("JSON 字段名必须是 allowCascadeTokens: %s", trustedBody)
	}

	// 读取单个应用与列表。
	res := doRequest(t, client, "GET", base+"/api/apps/"+trusted.ID, "admin-secret", "")
	var fetched Application
	text := readBody(t, res)
	if res.StatusCode != http.StatusOK || json.Unmarshal([]byte(text), &fetched) != nil || !fetched.AllowCascadeTokens {
		t.Fatalf("读取应用未保留 allowCascadeTokens: status=%d body=%q", res.StatusCode, text)
	}
	res = doRequest(t, client, "GET", base+"/api/apps", "admin-secret", "")
	text = readBody(t, res)
	var list []Application
	if res.StatusCode != http.StatusOK || json.Unmarshal([]byte(text), &list) != nil {
		t.Fatalf("读取应用列表失败: %s", text)
	}
	foundTrusted := false
	for _, app := range list {
		if app.ID == trusted.ID && app.AllowCascadeTokens {
			foundTrusted = true
		}
	}
	if !foundTrusted {
		t.Fatalf("应用列表未保留 allowCascadeTokens: %s", text)
	}

	// 持久化到 JSON 文件后重新加载。
	reloaded, err := newDB(g.db.path)
	if err != nil {
		t.Fatal(err)
	}
	if app, ok := reloaded.get(trusted.ID); !ok || !app.AllowCascadeTokens {
		t.Fatalf("重新加载配置后 allowCascadeTokens 丢失: %#v", app)
	}

	putApp := func(body string) Application {
		t.Helper()
		res := doRequest(t, client, "PUT", base+"/api/apps/"+trusted.ID, "admin-secret", body)
		text := readBody(t, res)
		if res.StatusCode != http.StatusOK {
			t.Fatalf("更新应用失败: status=%d body=%q", res.StatusCode, text)
		}
		var app Application
		if err := json.Unmarshal([]byte(text), &app); err != nil {
			t.Fatal(err)
		}
		return app
	}

	// 旧客户端 PUT 省略 allowCascadeTokens：保留原值，目标也不变。
	updated := putApp(`{"name":"trusted-renamed"}`)
	if !updated.AllowCascadeTokens {
		t.Fatal("PUT 省略 allowCascadeTokens 时应保持原值")
	}
	if updated.Target != trusted.Target {
		t.Fatalf("PUT 省略 target 时应保持原值，得到 %q", updated.Target)
	}

	// 显式关闭与重新打开。
	if updated = putApp(`{"name":"trusted-renamed","allowCascadeTokens":false}`); updated.AllowCascadeTokens {
		t.Fatal("PUT 显式 false 未生效")
	}
	if updated = putApp(`{"name":"trusted-renamed","allowCascadeTokens":true}`); !updated.AllowCascadeTokens {
		t.Fatal("PUT 显式 true 未生效")
	}

	// 修改 target 时省略字段：信任必须关闭，避免把旧目标的级联信任带到新目标。
	newTarget := probe.srv.URL + "/v2"
	updated = putApp(fmt.Sprintf(`{"name":"trusted-renamed","target":%q}`, newTarget))
	if updated.Target != newTarget {
		t.Fatalf("target 未更新: %q", updated.Target)
	}
	if updated.AllowCascadeTokens {
		t.Fatal("修改 target 后 allowCascadeTokens 必须关闭")
	}

	// 新 target 上单独开启，随后同一 target 重复保存应保持信任。
	if updated = putApp(`{"name":"trusted-renamed","allowCascadeTokens":true}`); !updated.AllowCascadeTokens {
		t.Fatal("新 target 上单独开启 allowCascadeTokens 未生效")
	}
	if updated = putApp(fmt.Sprintf(`{"name":"trusted-renamed","target":%q,"allowCascadeTokens":true}`, newTarget)); !updated.AllowCascadeTokens {
		t.Fatal("target 未变化时重复保存不应关闭信任")
	}

	// 核心场景：同一次 PUT 既更换 target 又显式提交 true，仍必须关闭信任。
	// 控制台会始终提交复选框当前值，因此这条路径是界面上的真实调用形态。
	finalTarget := probe.srv.URL + "/v3"
	updated = putApp(fmt.Sprintf(`{"name":"trusted-renamed","target":%q,"allowCascadeTokens":true}`, finalTarget))
	if updated.Target != finalTarget {
		t.Fatalf("更换 target 未生效: %q", updated.Target)
	}
	if updated.AllowCascadeTokens {
		t.Fatal("PUT 同时更换 target 且显式 true 时，allowCascadeTokens 必须仍关闭")
	}
	// 重新读取确认保存的是「新 target + 关闭」，而不只是响应回显。
	// 注意 allowCascadeTokens 为 false 时因 omitempty 不会出现在 JSON 中，
	// 必须从零值结构体解码，不能复用上一次的变量（否则残留 true）。
	res = doRequest(t, client, "GET", base+"/api/apps/"+trusted.ID, "admin-secret", "")
	text = readBody(t, res)
	var reread Application
	if res.StatusCode != http.StatusOK || json.Unmarshal([]byte(text), &reread) != nil {
		t.Fatalf("读取更换 target 后的应用失败: status=%d body=%q", res.StatusCode, text)
	}
	if reread.AllowCascadeTokens || reread.Target != finalTarget {
		t.Fatalf("更换 target 后配置应为「新 target + 关闭」: %#v", reread)
	}
	if strings.Contains(text, `"allowCascadeTokens":true`) {
		t.Fatalf("更换 target 后 API 仍报告信任开启: %s", text)
	}

	// 随后单独开启才生效。
	if updated = putApp(`{"name":"trusted-renamed","allowCascadeTokens":true}`); !updated.AllowCascadeTokens {
		t.Fatal("更换 target 后单独开启 allowCascadeTokens 未生效")
	}
	reloaded, err = newDB(g.db.path)
	if err != nil {
		t.Fatal(err)
	}
	if app, ok := reloaded.get(trusted.ID); !ok || !app.AllowCascadeTokens || app.Target != finalTarget {
		t.Fatalf("重新加载后 target 信任状态错误: %#v", app)
	}

	// 关闭信任（target 不变）：剩余编号头不得再前移；目标零命中。
	if updated = putApp(`{"name":"trusted-renamed","allowCascadeTokens":false}`); updated.AllowCascadeTokens {
		t.Fatal("再次关闭信任失败")
	}
	reloaded, err = newDB(g.db.path)
	if err != nil {
		t.Fatal(err)
	}
	if app, ok := reloaded.get(trusted.ID); !ok || app.AllowCascadeTokens {
		t.Fatalf("重新加载后信任关闭状态未持久化: %#v", app)
	}
	res = cascadeDo(t, client, "GET", base+"/p/"+trusted.ID+"/p/anything/x",
		map[int]string{0: "admin-secret", 1: "inner-token"}, nil, nil, "")
	requireCascadeRefusal(t, res, "关闭信任后")
	if probe.hitCount() != 0 {
		t.Fatalf("关闭信任后请求仍到达目标（命中=%d）", probe.hitCount())
	}

	// 删除应用后管理接口与代理路由都应返回 404。
	res = doRequest(t, client, "DELETE", base+"/api/apps/"+defaultApp.ID, "admin-secret", "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("删除应用失败: %s", readBody(t, res))
	}
	_ = res.Body.Close()
	res = doRequest(t, client, "GET", base+"/api/apps/"+defaultApp.ID, "admin-secret", "")
	if res.StatusCode != http.StatusNotFound {
		t.Fatalf("删除后读取 = %d, want 404", res.StatusCode)
	}
	_ = res.Body.Close()
	res = cascadeDo(t, client, "GET", base+"/p/"+defaultApp.ID+"/resource",
		map[int]string{0: "admin-secret"}, nil, nil, "")
	cascadeStatus(t, res, http.StatusNotFound, "删除后代理路由")
}

// TestCascadeTokenConsoleControls 验证控制台页面确实向管理员暴露了该开关：
// 新建与设置表单各有一个复选框，默认不勾选，并在提交时随 API 请求发送。
func TestCascadeTokenConsoleControls(t *testing.T) {
	g, sv := newTestGateway(t, "admin-secret")
	if err := g.db.put(Application{ID: "app", Name: "app", Target: "http://127.0.0.1:1/"}); err != nil {
		t.Fatal(err)
	}
	res := doRequest(t, sv.Client(), "GET", sv.URL+"/", "", "")
	page := readBody(t, res)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("控制台首页 = %d", res.StatusCode)
	}
	for _, id := range []string{"new-cascade", "cascade-edit"} {
		marker := `id="` + id + `"`
		idx := strings.Index(page, marker)
		if idx < 0 {
			t.Fatalf("控制台缺少 %s 复选框", id)
		}
		// 该 input 必须位于一个 label 内且默认未勾选：在下一个 ">" 之前的属性中
		// 不能出现 checked。
		end := strings.Index(page[idx:], ">")
		if end < 0 {
			t.Fatalf("%s 复选框标签不完整", id)
		}
		if strings.Contains(page[idx:idx+end], "checked") {
			t.Fatalf("%s 复选框不应默认勾选", id)
		}
	}
	if !strings.Contains(page, "允许转发级联认证密钥") {
		t.Fatal("控制台复选框缺少可理解的说明文字")
	}
	// 两个复选框必须分别位于新建表单与设置表单内，提交时才会带上该字段。
	inForm := func(formID, inputID string) bool {
		start := strings.Index(page, `id="`+formID+`"`)
		input := strings.Index(page, `id="`+inputID+`"`)
		if start < 0 || input < start {
			return false
		}
		end := strings.Index(page[start:], "</form>")
		return end >= 0 && input < start+end
	}
	if !inForm("create-form", "new-cascade") {
		t.Fatal("new-cascade 复选框不在新建表单内")
	}
	if !inForm("settings-form", "cascade-edit") {
		t.Fatal("cascade-edit 复选框不在设置表单内")
	}

	res = doRequest(t, sv.Client(), "GET", sv.URL+"/web/app.js", "", "")
	script := readBody(t, res)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("控制台脚本 = %d", res.StatusCode)
	}
	for _, want := range []string{
		"$('new-cascade').checked",
		"$('cascade-edit').checked",
		"allowCascadeTokens:$('new-cascade').checked",
		"allowCascadeTokens:trusted",
		"$('cascade-edit').checked=!!app.allowCascadeTokens",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("控制台脚本未按契约接入开关，缺少 %q", want)
		}
	}
}

// TestCascadeTokenExistingBehaviorRegression 覆盖单层密钥、旧级联、
// 控制台与原生 Go 路由的回归点。
func TestCascadeTokenExistingBehaviorRegression(t *testing.T) {
	probe := newCascadeProbe(t)

	t.Run("单层基础头保持", func(t *testing.T) {
		g, sv := newTestGateway(t, "gateway-secret")
		if err := g.db.put(Application{ID: "app", Name: "app", Target: probe.srv.URL}); err != nil {
			t.Fatal(err)
		}
		res := cascadeDo(t, sv.Client(), "POST", sv.URL+"/p/app/resource?x=1",
			map[int]string{0: "gateway-secret"},
			http.Header{"Authorization": {"Bearer biz"}, "Content-Type": {"application/json"}},
			nil, `{"a":1}`)
		cascadeStatus(t, res, http.StatusOK, "单层 POST")
		obs := probe.take(t)
		assertProbeClean(t, obs)
		if obs.method != "POST" || obs.body != `{"a":1}` || obs.authorization != "Bearer biz" {
			t.Fatalf("单层行为回归: %#v", obs)
		}
	})

	t.Run("旧级联（Cookie 会话 + X-Gateway-Token）保持", func(t *testing.T) {
		backend := newCascadeProbe(t)
		inner, innerSrv := newTestGateway(t, "inner-secret")
		if err := inner.db.put(Application{ID: "inner-app", Name: "inner", Target: backend.srv.URL}); err != nil {
			t.Fatal(err)
		}
		outer, outerSrv := newTestGateway(t, "outer-secret")
		if err := outer.db.put(Application{ID: "outer-app", Name: "outer", Target: innerSrv.URL}); err != nil {
			t.Fatal(err)
		}
		login, err := http.NewRequest("POST", outerSrv.URL+"/p/outer-app/api/login", nil)
		if err != nil {
			t.Fatal(err)
		}
		login.Header.Set(proxyTokenHeader, "outer-secret")
		login.Header.Set("X-Gateway-Token", "inner-secret")
		loginRes, err := outerSrv.Client().Do(login)
		if err != nil {
			t.Fatal(err)
		}
		innerCookies := loginRes.Cookies()
		if body := readBody(t, loginRes); loginRes.StatusCode != http.StatusOK || !strings.Contains(body, `"ok":true`) {
			t.Fatalf("旧级联登录失败: status=%d body=%q", loginRes.StatusCode, body)
		}
		req, err := http.NewRequest("GET", outerSrv.URL+"/p/outer-app/p/inner-app/resource", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set(proxyTokenHeader, "outer-secret")
		for _, cookie := range innerCookies {
			req.AddCookie(cookie)
		}
		res, err := outerSrv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		cascadeStatus(t, res, http.StatusOK, "旧级联访问业务")
		obs := backend.take(t)
		assertProbeClean(t, obs)
	})

	t.Run("控制台与路由回归", func(t *testing.T) {
		g, sv := newTestGateway(t, "admin-secret")
		if err := g.db.put(Application{ID: "app", Name: "app", Target: probe.srv.URL}); err != nil {
			t.Fatal(err)
		}
		res := doRequest(t, sv.Client(), "GET", sv.URL+"/", "", "")
		body := readBody(t, res)
		if res.StatusCode != http.StatusOK || res.Header.Get("Content-Security-Policy") == "" || !strings.Contains(body, "<!doctype html>") {
			t.Fatalf("控制台首页回归: status=%d csp=%q", res.StatusCode, res.Header.Get("Content-Security-Policy"))
		}
		res = doRequest(t, sv.Client(), "GET", sv.URL+"/web/app.js", "", "")
		_ = readBody(t, res)
		if res.StatusCode != http.StatusOK || !strings.Contains(res.Header.Get("Content-Type"), "javascript") {
			t.Fatalf("控制台静态资源回归: status=%d type=%q", res.StatusCode, res.Header.Get("Content-Type"))
		}
		res = doRequest(t, sv.Client(), "GET", sv.URL+"/api/apps", "", "")
		_ = readBody(t, res)
		if res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("管理 API 未要求认证: %d", res.StatusCode)
		}
		proxyOnly := httptest.NewServer(http.HandlerFunc(g.proxyOnly))
		defer proxyOnly.Close()
		res = doRequest(t, proxyOnly.Client(), "GET", proxyOnly.URL+"/", "", "")
		_ = readBody(t, res)
		if res.StatusCode != http.StatusNotFound {
			t.Fatalf("proxyOnly 不应暴露控制台: %d", res.StatusCode)
		}
		res = cascadeDo(t, sv.Client(), "GET", sv.URL+"/p/app/regression",
			map[int]string{0: "admin-secret"}, nil, nil, "")
		cascadeStatus(t, res, http.StatusOK, "代理路由基础头")
		obs := probe.take(t)
		if obs.path != "/regression" {
			t.Fatalf("代理路由路径错误: %#v", obs)
		}
	})
}
