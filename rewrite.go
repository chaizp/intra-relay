package main

import (
	"html"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

var (
	headTag    = regexp.MustCompile(`(?i)<head\b[^>]*>`)
	bodyTag    = regexp.MustCompile(`(?i)<body\b[^>]*>`)
	scriptTag  = regexp.MustCompile(`(?i)<script\b`)
	tagAttr    = regexp.MustCompile(`(?is)(\b(?:href|src|action|formaction|poster|data|srcset|style)\s*=\s*)("[^"]*"|'[^']*'|[^\s>]+)`)
	tagName    = regexp.MustCompile(`(?i)^<\s*([a-z][a-z0-9:-]*)`)
	cssURL     = regexp.MustCompile(`(?is)url\(\s*(?:"[^"]*"|'[^']*'|[^)]*)\s*\)`)
	cssImport  = regexp.MustCompile(`(?is)(@import\s+)("[^"]*"|'[^']*')`)
	refreshURL = regexp.MustCompile(`(?i)(\burl\s*=\s*)([^;]+)`)
	// The webpack runtime assignment of the public path: `e.p="/",e.oe=...`.
	// Asset and chunk modules build URLs from that path, so a bundle built for
	// the site root produces URLs that leave the application prefix.
	webpackPath = regexp.MustCompile(`\b([A-Za-z_$][A-Za-z0-9_$]*)\.p\s*=\s*("(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*')\s*,\s*[A-Za-z_$][A-Za-z0-9_$]*\.oe\s*=`)
)

func isInternalHostname(host string) bool {
	h := strings.Trim(strings.ToLower(host), "[]")
	if ip, err := netip.ParseAddr(h); err == nil {
		ip = ip.Unmap()
		return ip.IsPrivate() || ip.IsLoopback()
	}
	return h == "localhost" || !strings.Contains(h, ".") || strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".lan") || strings.HasSuffix(h, ".corp") || strings.HasSuffix(h, ".test")
}
func isManualOrigin(origin string, app Application) bool {
	for _, m := range app.Mappings {
		if m.Kind == "origin" && m.From == origin {
			return true
		}
	}
	return false
}
func absoluteProxyURL(raw string, info routeInfo) (string, bool) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed == nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" || parsed.User != nil {
		return "", false
	}
	origin := originOf(parsed)
	// Match the actual upstream too, for path rules and origin aliases.
	if origin == info.sourceOrigin || origin == originOf(info.upstream) {
		return info.routeBase + strings.TrimPrefix(parsed.EscapedPath(), "/") + queryFragment(parsed), true
	}
	main, _ := url.Parse(info.app.Target)
	if origin == originOf(main) {
		return appRoot(info.app.ID) + strings.TrimPrefix(parsed.EscapedPath(), "/") + queryFragment(parsed), true
	}
	if isManualOrigin(origin, info.app) || (info.app.AutoDiscover && isInternalHostname(parsed.Hostname())) {
		return appOriginPath(info.app.ID, origin) + strings.TrimPrefix(parsed.EscapedPath(), "/") + queryFragment(parsed), true
	}
	return "", false
}
func queryFragment(u *url.URL) string {
	s := ""
	if u.RawQuery != "" {
		s = "?" + u.RawQuery
	}
	if u.Fragment != "" {
		s += "#" + u.EscapedFragment()
	}
	return s
}

// insideNamespace reports whether a root-absolute path already points into this
// application's namespace. A chained gateway renders its own references with the
// outer mount prefix already applied (see mountHeader), so those must never be
// prefixed a second time — that is what used to grow /p/... paths without bound.
func insideNamespace(path string, info routeInfo) bool {
	return strings.HasPrefix(path, info.routeBase) || strings.HasPrefix(path, appRoot(info.app.ID))
}

func rewriteRef(raw string, info routeInfo) string {
	if raw == "" {
		return raw
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "?") {
		return raw
	}
	if strings.HasPrefix(trimmed, "//") {
		if mapped, ok := absoluteProxyURL(info.upstream.Scheme+":"+trimmed, info); ok {
			return mapped
		}
		return raw
	}
	if strings.HasPrefix(trimmed, "/") {
		if insideNamespace(trimmed, info) {
			return raw
		}
		return info.routeBase + strings.TrimPrefix(trimmed, "/")
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "http://") || strings.HasPrefix(strings.ToLower(trimmed), "https://") {
		if mapped, ok := absoluteProxyURL(trimmed, info); ok {
			return mapped
		}
	}
	return raw
}
func rewriteLocation(raw string, info routeInfo) string {
	if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		if insideNamespace(raw, info) {
			return raw
		}
		return info.routeBase + strings.TrimPrefix(raw, "/")
	}
	return rewriteRef(raw, info)
}
func rewriteRefresh(raw string, info routeInfo) string {
	return refreshURL.ReplaceAllStringFunc(raw, func(part string) string {
		pieces := refreshURL.FindStringSubmatch(part)
		if len(pieces) != 3 {
			return part
		}
		val := strings.TrimSpace(pieces[2])
		quote := ""
		if len(val) > 1 && (val[0] == '\'' || val[0] == '"') {
			quote = val[:1]
			val = strings.Trim(val, quote)
		}
		return pieces[1] + quote + rewriteRef(val, info) + quote
	})
}
func rewriteCSS(css string, info routeInfo) string {
	css = cssURL.ReplaceAllStringFunc(css, func(block string) string {
		open := strings.IndexByte(block, '(')
		close := strings.LastIndexByte(block, ')')
		if open < 0 || close <= open {
			return block
		}
		val := strings.TrimSpace(block[open+1 : close])
		quote := ""
		if len(val) >= 2 && (val[0] == '\'' || val[0] == '"') && val[len(val)-1] == val[0] {
			quote = val[:1]
			val = val[1 : len(val)-1]
		}
		mapped := rewriteRef(val, info)
		return block[:open+1] + quote + mapped + quote + ")"
	})
	css = cssImport.ReplaceAllStringFunc(css, func(block string) string {
		groups := cssImport.FindStringSubmatch(block)
		if len(groups) != 3 {
			return block
		}
		s := groups[2]
		q := s[:1]
		return groups[1] + q + rewriteRef(s[1:len(s)-1], info) + q
	})
	return css
}

// HTML is rewritten tag by tag rather than replacing arbitrary substrings in JS.
// This is a lightweight compatibility parser and not a full HTML5 parser.
func rewriteHTML(content string, info routeInfo) string {
	var result strings.Builder
	result.Grow(len(content) + 256)
	pos := 0
	for pos < len(content) {
		begin := strings.IndexByte(content[pos:], '<')
		if begin < 0 {
			result.WriteString(content[pos:])
			break
		}
		begin += pos
		result.WriteString(content[pos:begin])
		if strings.HasPrefix(content[begin:], "<!--") {
			idx := strings.Index(content[begin+4:], "-->")
			if idx < 0 {
				result.WriteString(content[begin:])
				break
			}
			end := begin + 4 + idx + 3
			result.WriteString(content[begin:end])
			pos = end
			continue
		}
		// Find tag end without confusing > inside quoted attributes.
		end := begin + 1
		quote := byte(0)
		for end < len(content) {
			c := content[end]
			if quote != 0 {
				if c == quote {
					quote = 0
				}
			} else if c == '\'' || c == '"' {
				quote = c
			} else if c == '>' {
				end++
				break
			}
			end++
		}
		if end > len(content) {
			end = len(content)
		}
		tag := content[begin:end]
		matches := tagName.FindStringSubmatch(tag)
		if len(matches) == 2 {
			name := strings.ToLower(matches[1])
			if name == "meta" && info.app.CompatMode && strings.Contains(strings.ToLower(tag), "content-security-policy") {
				pos = end
				continue
			}
			tag = rewriteTag(tag, info)
			result.WriteString(tag)
			pos = end
			if name == "script" {
				// Do not rewrite the JavaScript source itself.
				lower := strings.ToLower(content[pos:])
				index := strings.Index(lower, "</script")
				if index >= 0 {
					result.WriteString(content[pos : pos+index])
					pos += index
				}
			} else if name == "style" {
				lower := strings.ToLower(content[pos:])
				index := strings.Index(lower, "</style")
				if index >= 0 {
					result.WriteString(rewriteCSS(content[pos:pos+index], info))
					pos += index
				}
			}
			continue
		}
		result.WriteString(tag)
		pos = end
	}
	return result.String()
}
func rewriteTag(tag string, info routeInfo) string {
	return tagAttr.ReplaceAllStringFunc(tag, func(attr string) string {
		pieces := tagAttr.FindStringSubmatch(attr)
		if len(pieces) != 3 {
			return attr
		}
		left := pieces[1]
		val := pieces[2]
		quote := ""
		if len(val) >= 2 && (val[0] == '\'' || val[0] == '"') && val[len(val)-1] == val[0] {
			quote = val[:1]
			val = val[1 : len(val)-1]
		}
		raw := html.UnescapeString(val)
		var mapped string
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(left)), "srcset") {
			srcs := strings.Split(raw, ",")
			for i, s := range srcs {
				fields := strings.Fields(s)
				if len(fields) > 0 && !strings.HasPrefix(strings.ToLower(fields[0]), "data:") {
					fields[0] = rewriteRef(fields[0], info)
					srcs[i] = strings.Join(fields, " ")
				}
			}
			mapped = strings.Join(srcs, ", ")
		} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(left)), "style") {
			mapped = rewriteCSS(raw, info)
		} else {
			mapped = rewriteRef(raw, info)
		}
		// Always serialize as a quoted attribute.
		mapped = html.EscapeString(mapped)
		if quote == "'" {
			return left + "'" + strings.ReplaceAll(mapped, "&#39;", "&#39;") + "'"
		}
		return left + `"` + mapped + `"`
	})
}
func insertBridge(content, script string) string {
	if idx := headTag.FindStringIndex(content); idx != nil {
		return content[:idx[1]] + script + content[idx[1]:]
	}
	if idx := scriptTag.FindStringIndex(content); idx != nil {
		return content[:idx[0]] + script + content[idx[0]:]
	}
	if idx := bodyTag.FindStringIndex(content); idx != nil {
		return content[:idx[0]] + script + content[idx[0]:]
	}
	if i := strings.Index(content, ">"); strings.HasPrefix(strings.ToLower(strings.TrimSpace(content)), "<!doctype") && i >= 0 {
		return content[:i+1] + script + content[i+1:]
	}
	return script + content
}

// Webpack bundles record the build's public path in their runtime and build
// asset/chunk URLs from it. A bundle built for the site root therefore asks the
// gateway root for its assets, outside the application's path prefix, and the
// browser loads them from the wrong place. Point the runtime at the route this
// response is served from instead. Only the canonical webpack runtime signature
// (public path immediately followed by the `.oe` error hook) is touched, so
// bundles without one pass through byte-for-byte unchanged.
func rewriteJSPublicPath(script string, info routeInfo) string {
	return webpackPath.ReplaceAllStringFunc(script, func(match string) string {
		bounds := webpackPath.FindStringSubmatchIndex(match)
		if len(bounds) != 6 {
			return match
		}
		quoted := match[bounds[4]:bounds[5]]
		quote := quoted[:1]
		value := strings.TrimSpace(quoted[1 : len(quoted)-1])
		if strings.HasPrefix(value, "//") || !strings.HasPrefix(value, "/") || insideNamespace(value, info) {
			return match
		}
		mapped := info.routeBase + strings.TrimPrefix(value, "/")
		return match[:bounds[4]] + quote + mapped + quote + match[bounds[5]:]
	})
}

// Explicit opt-in fallback for frameworks that bypass the JS network shims.
// Only the administrator's exact source-origin strings are replaced; arbitrary
// JavaScript isn't regex-rewritten. This can still invalidate SRI hashes.
func rewriteJSLiterals(script string, info routeInfo) string {
	if info.publicOrigin == "" {
		return script
	}
	wsGateway := strings.Replace(info.publicOrigin, "http://", "ws://", 1)
	wsGateway = strings.Replace(wsGateway, "https://", "wss://", 1)
	for _, m := range info.app.Mappings {
		if m.Kind != "origin" || !m.ForceText {
			continue
		}
		bridgePath := appOriginPath(info.app.ID, m.From)
		destination := info.publicOrigin + strings.TrimSuffix(bridgePath, "/")
		script = strings.ReplaceAll(script, m.From, destination)
		from, _ := url.Parse(m.From)
		if from != nil {
			wsScheme := "ws"
			if from.Scheme == "https" {
				wsScheme = "wss"
			}
			wsFrom := wsScheme + "://" + from.Host
			wsTo := wsGateway + strings.TrimSuffix(bridgePath, "/")
			script = strings.ReplaceAll(script, wsFrom, wsTo)
		}
	}
	return script
}
