package main

import (
	"encoding/json"
	"html"
	"regexp"
	"strings"
	"testing"
	"time"
)

// 词典由 frontPage 内嵌到页面里，app.js 只认识 <template id="gw-i18n">。
func templateDict(t *testing.T, page string) map[string]string {
	t.Helper()
	const open, close = `<template id="gw-i18n">`, `</template>`
	start := strings.Index(page, open)
	if start < 0 {
		t.Fatal("管理页缺少内嵌的 i18n 词典")
	}
	start += len(open)
	end := strings.Index(page[start:], close)
	if end < 0 {
		t.Fatal("i18n 词典的 template 未闭合")
	}
	raw := html.UnescapeString(page[start : start+end])
	var dict map[string]string
	if err := json.Unmarshal([]byte(raw), &dict); err != nil {
		t.Fatalf("i18n 词典不是合法 JSON: %v", err)
	}
	return dict
}

// 告警、词典和代理端口必须一次插入 <body>：此前两次分别替换 "<body>"，
// 第一次插入告警后第二次就静默失效，拆分监听下 "打开网站" 会拿不到端口。
func TestFrontPageInjectsDictionaryAndPort(t *testing.T) {
	g, sv := newTestGateway(t, "token")
	g.deployWarnings = []string{"测试告警"}
	g.deployWarningKeys = []string{"deploy.plainHTTP"}
	g.proxyPort = 8443
	page := readBody(t, doRequest(t, sv.Client(), "GET", sv.URL+"/", "", ""))
	if !strings.Contains(page, `data-proxy-port="8443"`) {
		t.Fatal("有部署告警时仍须写入 data-proxy-port")
	}
	if !strings.Contains(page, `class="deploy-warning"`) || !strings.Contains(page, `data-i18n="deploy.plainHTTP"`) {
		t.Fatal("告警必须带翻译键，且保留横幅本身")
	}
	dict := templateDict(t, page)
	if _, ok := dict["deploy.plainHTTP"]; !ok {
		t.Fatal("词典缺少告警键")
	}
}

// 页面和脚本用到的键必须在词典里，否则英文界面会静默回退中文。
func TestI18nKeysCovered(t *testing.T) {
	page, err := webFiles.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	script, err := webFiles.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := webFiles.ReadFile("web/i18n.json")
	if err != nil {
		t.Fatal(err)
	}
	var dict map[string]string
	if err := json.Unmarshal(raw, &dict); err != nil {
		t.Fatalf("web/i18n.json 不是合法 JSON: %v", err)
	}
	for key, value := range dict {
		if strings.TrimSpace(value) == "" {
			t.Fatalf("词典键 %q 的译文为空", key)
		}
	}
	keys := map[string]bool{}
	for _, m := range regexp.MustCompile(`data-i18n(?:-[a-z]+)?="([^"]+)"`).FindAllStringSubmatch(string(page), -1) {
		keys[m[1]] = true
	}
	for _, m := range regexp.MustCompile(`msg\('([A-Za-z][\w.-]*)',`).FindAllStringSubmatch(string(script), -1) {
		keys[m[1]] = true
	}
	for _, m := range regexp.MustCompile(`'(evt\.[a-z]+)'`).FindAllStringSubmatch(string(script), -1) {
		keys[m[1]] = true
	}
	for key := range keys {
		if _, ok := dict[key]; !ok {
			t.Errorf("英文词典缺少键 %q", key)
		}
	}
}

// 管理 API 的新增 code 字段是加法：原 error 文本和状态码不变。
func TestAdminErrorCodes(t *testing.T) {
	g, srv := newTestGateway(t, "code-test-key")
	g.loginGuard.delayBase, g.loginGuard.delayMax = 0, 0
	check := func(method, path, token string, want int, wantCode string) {
		t.Helper()
		res := doRequest(t, srv.Client(), method, srv.URL+path, token, "")
		body := readBody(t, res)
		if res.StatusCode != want {
			t.Fatalf("%s %s = %d, want %d: %s", method, path, res.StatusCode, want, body)
		}
		var payload struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			t.Fatalf("%s %s 响应不是 JSON: %v", method, path, err)
		}
		if payload.Error == "" {
			t.Fatalf("%s %s 缺少原有 error 字段", method, path)
		}
		if payload.Code != wantCode {
			t.Fatalf("%s %s code = %q, want %q", method, path, payload.Code, wantCode)
		}
	}
	check("POST", "/api/login", "wrong-key", 401, "invalid_token")
	check("GET", "/api/apps", "", 401, "login_required")
	check("GET", "/api/apps/nope", "code-test-key", 404, "app_not_found")
	check("PUT", "/api/apps", "code-test-key", 405, "unsupported_action")

	// 达到阈值的那次仍返回 401，之后才进入锁定。
	g.loginGuard.maxFails, g.loginGuard.lockBase = 1, time.Minute
	check("GET", "/api/apps", "wrong-key", 401, "invalid_token")
	check("GET", "/api/apps", "wrong-key", 429, "rate_limited")
}
