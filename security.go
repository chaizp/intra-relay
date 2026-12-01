package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

var defaultAllow = "127.0.0.0/8,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,::1/128,fc00::/7"

type Guard struct {
	networks []netip.Prefix
}

func newGuard(s string) (*Guard, error) {
	g := &Guard{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			return nil, fmt.Errorf("CIDR %q 错误: %w", part, err)
		}
		g.networks = append(g.networks, p.Masked())
	}
	if len(g.networks) == 0 {
		return nil, errors.New("至少设置一个允许的 CIDR")
	}
	return g, nil
}

func (g *Guard) permitted(addr netip.Addr) bool {
	addr = addr.Unmap()
	if addr.IsMulticast() || addr.IsUnspecified() || addr.IsLinkLocalUnicast() {
		return false
	}
	for _, p := range g.networks {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// Validate all DNS answers before dialing, and use only those checked IPs.
// This also applies to redirects and never delegates destination resolution to a proxy.
func (g *Guard) resolve(ctx context.Context, host string) ([]net.IP, error) {
	if strings.Contains(host, "%") {
		return nil, errors.New("IPv6 zone ID 不允许")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !g.permitted(ip) {
			return nil, fmt.Errorf("目标 IP %s 不在允许范围内", host)
		}
		return []net.IP{net.IP(ip.AsSlice())}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	answers, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, fmt.Errorf("DNS 查询失败: %w", err)
	}
	if len(answers) == 0 {
		return nil, errors.New("DNS 未返回地址")
	}
	ips := make([]net.IP, 0, len(answers))
	for _, ans := range answers {
		a, ok := netip.AddrFromSlice(ans.IP)
		if !ok || !g.permitted(a) {
			return nil, fmt.Errorf("域名 %s 解析到了未授权的 IP %s", host, ans.IP)
		}
		ips = append(ips, ans.IP)
	}
	return ips, nil
}
func (g *Guard) checkURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return errors.New("不支持或不合法的目标 URL")
	}
	_, err = g.resolve(ctx, u.Hostname())
	return err
}
func (g *Guard) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return nil, errors.New("目标端口无效")
	}
	ips, err := g.resolve(ctx, host)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}
	var last error
	for _, ip := range ips {
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		last = err
	}
	return nil, fmt.Errorf("目标 %s 无法连接: %w", addr, last)
}

type Auth struct {
	secret []byte
	mu     sync.Mutex
	// revoked holds csrf values of admin sessions signed out before their
	// natural expiry; memory-only, so a restart forgets them (sessions die
	// with the process anyway).
	revoked map[string]time.Time
	// revokedTickets holds ticket nonces of proxy sessions presented at
	// logout, so a copied __gw_access/__gw_hint cookie stops working
	// immediately instead of surviving its full 12-hour lifetime.
	revokedTickets map[string]time.Time
	// ticketFor links an admin csrf to the proxy-ticket nonce minted in the
	// same login, so /api/logout can revoke the /p/-scoped __gw_access too —
	// the browser never sends that cookie to /api (its Path is /p/).
	ticketFor map[string]ticketLink
}

// ticketLink records the proxy ticket issued together with one admin session.
type ticketLink struct {
	nonce   string
	expires time.Time
}

// adminSessionTTL is the sliding lifetime of the admin console session: any
// authenticated admin API call re-issues it for another full hour.
const adminSessionTTL = time.Hour

// proxyTicketTTL is the fixed lifetime of a proxy access ticket.
const proxyTicketTTL = 12 * time.Hour

func newAuth(token string) *Auth {
	h := sha256.Sum256([]byte(token))
	return &Auth{secret: h[:], revoked: map[string]time.Time{}, revokedTickets: map[string]time.Time{}, ticketFor: map[string]ticketLink{}}
}

// loginGuard 对同一来源 IP 的登录和代理密钥认证失败共用限速：
// 每次失败增加延迟，连续多次失败后锁定。状态仅保存在内存，重启后清除。
type loginGuard struct {
	mu        sync.Mutex
	fails     map[string][]time.Time
	locked    map[string]time.Time
	window    time.Duration // failure memory window
	maxFails  int           // failures within window that trigger a lockout
	lockBase  time.Duration // first lockout duration; doubles per breach
	lockMax   time.Duration
	delayBase time.Duration // first failure delay; doubles per consecutive failure
	delayMax  time.Duration
}

func newLoginGuard() *loginGuard {
	return &loginGuard{
		fails:     map[string][]time.Time{},
		locked:    map[string]time.Time{},
		window:    10 * time.Minute,
		maxFails:  8,
		lockBase:  time.Minute,
		lockMax:   30 * time.Minute,
		delayBase: 250 * time.Millisecond,
		delayMax:  4 * time.Second,
	}
}

// loginKey identifies the client by source IP for throttling purposes.
func loginKey(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	return host
}

// blocked reports whether the client is currently locked out, and for how long.
func (lg *loginGuard) blocked(key string) (bool, time.Duration) {
	lg.mu.Lock()
	defer lg.mu.Unlock()
	now := time.Now()
	until, ok := lg.locked[key]
	if !ok {
		return false, 0
	}
	if now.After(until) {
		delete(lg.locked, key)
		delete(lg.fails, key) // lockout expired: restart the failure count
		return false, 0
	}
	return true, until.Sub(now)
}

// failure records a failed attempt and returns the artificial delay the
// handler should sleep before answering (exponential backoff).
func (lg *loginGuard) failure(key string) time.Duration {
	lg.mu.Lock()
	defer lg.mu.Unlock()
	now := time.Now()
	kept := lg.fails[key][:0]
	for _, t := range lg.fails[key] {
		if now.Sub(t) <= lg.window {
			kept = append(kept, t)
		}
	}
	kept = append(kept, now)
	lg.fails[key] = kept
	n := len(kept)
	if n >= lg.maxFails {
		lock := lg.lockBase << uint(min(n-lg.maxFails, 10))
		if lock > lg.lockMax {
			lock = lg.lockMax
		}
		lg.locked[key] = now.Add(lock)
	}
	delay := lg.delayBase << uint(min(n-1, 10))
	if delay > lg.delayMax {
		delay = lg.delayMax
	}
	return delay
}

// success clears the failure memory after a correct login.
func (lg *loginGuard) success(key string) {
	lg.mu.Lock()
	defer lg.mu.Unlock()
	delete(lg.fails, key)
	delete(lg.locked, key)
}

// checkAdminToken 对所有显式密钥入口执行相同的失败计数。
func (g *Gateway) checkAdminToken(w http.ResponseWriter, r *http.Request, values []string) int {
	key := loginKey(r)
	if blocked, retry := g.loginGuard.blocked(key); blocked {
		w.Header().Set("Retry-After", strconv.Itoa(int(retry.Seconds())+1))
		return http.StatusTooManyRequests
	}
	if len(values) != 1 || !g.auth.matchToken(values[0], g.adminToken) {
		time.Sleep(g.loginGuard.failure(key))
		return http.StatusUnauthorized
	}
	g.loginGuard.success(key)
	return http.StatusOK
}

func generateToken() string {
	b := make([]byte, 24)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}
func (a *Auth) matchToken(token, expected string) bool {
	return token != "" && len(token) == len(expected) && subtle.ConstantTimeCompare([]byte(token), []byte(expected)) == 1
}
func (a *Auth) sign(s string) string {
	h := hmac.New(sha256.New, a.secret)
	h.Write([]byte(s))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}
func (a *Auth) login(w http.ResponseWriter, r *http.Request) string {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	nonce := generateToken()
	payload := ts + "." + nonce
	val := payload + "." + a.sign(payload)
	http.SetCookie(w, &http.Cookie{Name: "__gw_access", Value: val, Path: "/p/", MaxAge: 12 * 60 * 60, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
	// A root-scoped twin lets the escape rescue recognize the session on
	// application paths that leave the /p/ namespace, where the __gw_access
	// cookie (scoped to /p/) is never sent by the browser.
	http.SetCookie(w, &http.Cookie{Name: "__gw_hint", Value: val, Path: "/", MaxAge: 12 * 60 * 60, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
	// Admin console session: one hour, sliding. The cookie is HttpOnly and
	// bound to /api; the matching csrf value is returned in the body so the
	// admin page can send it as a header. Same-origin application pages can
	// read neither the cookie nor another tab's sessionStorage, so they
	// cannot call the admin API just because the browser holds a session.
	csrf := generateToken()
	http.SetCookie(w, &http.Cookie{Name: "__gw_admin", Value: a.adminCookieValue(csrf, time.Now().Add(adminSessionTTL)), Path: "/api", MaxAge: int(adminSessionTTL / time.Second), HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
	// Remember which proxy ticket belongs to this admin session: the browser
	// will not present __gw_access at /api/logout (Path=/p/), so logout needs
	// this link to revoke it.
	a.mu.Lock()
	a.ticketFor[csrf] = ticketLink{nonce: nonce, expires: time.Now().Add(proxyTicketTTL)}
	a.mu.Unlock()
	return csrf
}

func (a *Auth) adminCookieValue(csrf string, expires time.Time) string {
	payload := "admin." + csrf + "." + strconv.FormatInt(expires.Unix(), 10)
	return payload + "." + a.sign(payload)
}

// adminSession validates the __gw_admin cookie and returns its csrf value.
// The caller must compare it (constant-time) with the X-Gateway-Session
// request header; see matchSession.
func (a *Auth) adminSession(r *http.Request) (string, bool) {
	c, err := r.Cookie("__gw_admin")
	if err != nil {
		return "", false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 4 || parts[0] != "admin" {
		return "", false
	}
	csrf, expStr, sig := parts[1], parts[2], parts[3]
	exp, err := strconv.ParseInt(expStr, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return "", false
	}
	signed := a.sign("admin." + csrf + "." + expStr)
	if len(signed) != len(sig) || subtle.ConstantTimeCompare([]byte(signed), []byte(sig)) != 1 {
		return "", false
	}
	a.mu.Lock()
	_, dead := a.revoked[csrf]
	a.mu.Unlock()
	if dead {
		return "", false
	}
	return csrf, true
}

func (a *Auth) matchSession(r *http.Request, csrf string) bool {
	got := r.Header.Get("X-Gateway-Session")
	return len(got) == len(csrf) && subtle.ConstantTimeCompare([]byte(got), []byte(csrf)) == 1
}

// renewAdminSession slides the expiry forward on authenticated activity.
func (a *Auth) renewAdminSession(w http.ResponseWriter, r *http.Request, csrf string) {
	http.SetCookie(w, &http.Cookie{Name: "__gw_admin", Value: a.adminCookieValue(csrf, time.Now().Add(adminSessionTTL)), Path: "/api", MaxAge: int(adminSessionTTL / time.Second), HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
}

// parseTicket splits a signed proxy ticket value into its nonce and its
// absolute expiry (issue time + proxyTicketTTL).
func parseTicket(val string) (nonce string, expires time.Time, ok bool) {
	parts := strings.Split(val, ".")
	if len(parts) != 3 {
		return "", time.Time{}, false
	}
	tm, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return "", time.Time{}, false
	}
	return parts[1], time.Unix(tm, 0).Add(proxyTicketTTL), true
}

// logout revokes the presented admin session AND the presented proxy tickets
// (stateless cookies alone cannot be revoked, so their identifiers go on
// memory blacklists) and clears every session cookie this gateway has issued.
func (a *Auth) logout(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	a.mu.Lock()
	// Prune stale entries so the blacklists cannot grow without bound.
	for k, t := range a.revoked {
		if now.Sub(t) > adminSessionTTL {
			delete(a.revoked, k)
		}
	}
	for k, expires := range a.revokedTickets {
		if now.After(expires) {
			delete(a.revokedTickets, k)
		}
	}
	for k, link := range a.ticketFor {
		if now.After(link.expires) {
			delete(a.ticketFor, k)
		}
	}
	if c, err := r.Cookie("__gw_admin"); err == nil {
		if parts := strings.Split(c.Value, "."); len(parts) == 4 {
			csrf := parts[1]
			a.revoked[csrf] = now
			// Revoke the proxy ticket minted with this admin session even
			// though the browser did not (and could not) present it here.
			if link, ok := a.ticketFor[csrf]; ok {
				a.revokedTickets[link.nonce] = link.expires
				delete(a.ticketFor, csrf)
			}
		}
	}
	for _, name := range []string{"__gw_access", "__gw_hint"} {
		if c, err := r.Cookie(name); err == nil {
			if nonce, expires, ok := parseTicket(c.Value); ok {
				a.revokedTickets[nonce] = expires
			}
		}
	}
	a.mu.Unlock()
	for _, c := range []*http.Cookie{
		{Name: "__gw_admin", Path: "/api"},
		{Name: "__gw_access", Path: "/p/"},
		{Name: "__gw_hint", Path: "/"},
	} {
		http.SetCookie(w, &http.Cookie{Name: c.Name, Value: "", Path: c.Path, MaxAge: -1, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
	}
}

// ensureHint migrates sessions that logged in before the root-scoped
// __gw_hint existed. Their only cookie is the /p/-scoped __gw_access, which
// browsers never send on root-level paths, so their hard navigations out of
// an application could not be rescued. Attach the hint (same signed ticket
// the request just proved) to any authorized /p/ response that lacks it.
func (a *Auth) ensureHint(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("__gw_hint"); err == nil && a.validTicket(c.Value) {
		return
	}
	c, err := r.Cookie("__gw_access")
	if err != nil || !a.validTicket(c.Value) {
		return
	}
	http.SetCookie(w, &http.Cookie{Name: "__gw_hint", Value: c.Value, Path: "/", MaxAge: 12 * 60 * 60, HttpOnly: true, Secure: r.TLS != nil, SameSite: http.SameSiteLaxMode})
}
func (a *Auth) validTicket(val string) bool {
	parts := strings.Split(val, ".")
	if len(parts) != 3 {
		return false
	}
	tm, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return false
	}
	age := time.Now().Unix() - tm
	if age < 0 || age > 12*60*60 {
		return false
	}
	signed := a.sign(parts[0] + "." + parts[1])
	if len(signed) != len(parts[2]) || subtle.ConstantTimeCompare([]byte(signed), []byte(parts[2])) != 1 {
		return false
	}
	a.mu.Lock()
	_, dead := a.revokedTickets[parts[1]]
	a.mu.Unlock()
	return !dead
}

func (a *Auth) authorized(r *http.Request) bool {
	for _, name := range []string{"__gw_access", "__gw_hint"} {
		if c, err := r.Cookie(name); err == nil && a.validTicket(c.Value) {
			return true
		}
	}
	return false
}
