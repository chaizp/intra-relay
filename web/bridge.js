'use strict';
// This script is injected before the original application's scripts.
// It only rewrites well-understood browser network APIs; it cannot intercept
// every browser-generated request or JavaScript's nonconfigurable Location API.
const C = GATEWAY_CONFIG;
const nativeFetch = window.fetch.bind(window);
const seen = new Set();

// 0. History-router normalization. Runs before the application's scripts:
// rewrite the entry URL /p/{id}/rest to the application-relative /rest so the
// SPA router boots on a path it can match, and anchor relative resource URLs
// to the application namespace with <base>.
try {
  if (C.hist && C.base === C.root) {
    const normalized = navURL(location.href);
    if (normalized !== location.href && normalized !== location.pathname + location.search + location.hash) history.replaceState(history.state, '', normalized);
    try {
      const route = new URL(normalized, location.href).searchParams.get('__gw_route');
      if (window.top === window && route === C.root.slice(0, -1)) sessionStorage.setItem('__gw_route', route);
    } catch (_) { /* 存储不可用不影响页面启动 */ }
    if (!document.querySelector('base')) {
      const b = document.createElement('base');
      b.href = C.root;
      (document.head || document.documentElement).insertBefore(b, document.currentScript || null);
    }
  }
} catch (_) { /* never break the target */ }

function safeUrl(raw) {
  try { return new URL(String(raw), document.baseURI || location.href); } catch (_) { return null; }
}
function originKey(url) {
  const proto = url.protocol === 'ws:' ? 'http:' : (url.protocol === 'wss:' ? 'https:' : url.protocol);
  return proto + '//' + url.host;
}
function internalHost(host) {
  const h = host.toLowerCase().replace(/^\[|\]$/g, '');
  if (h === 'localhost' || h === '::1') return true;
  if (!h.includes('.')) return true;
  if (['.internal','.local','.lan','.corp','.test'].some(s => h.endsWith(s))) return true;
  if (h.startsWith('fc') || h.startsWith('fd')) return true; // IPv6 ULA approximation
  const match = /^(\d{1,3})\.(\d{1,3})\.(\d{1,3})\.(\d{1,3})$/.exec(h);
  if (!match) return false;
  const [a,b,c,d] = match.slice(1).map(Number);
  if ([a,b,c,d].some(v => v > 255)) return false;
  return a === 10 || a === 127 || (a === 172 && b >= 16 && b <= 31) || (a === 192 && b === 168);
}
function encodeOrigin(s) {
  const bytes = new TextEncoder().encode(s);
  let binary = '';
  for (const b of bytes) binary += String.fromCharCode(b);
  return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/,'');
}
function report(type, from, to, message) {
  const key = type + '|' + from + '|' + (message || '');
  if (seen.has(key) || seen.size > 120) return;
  seen.add(key);
  try {
    const strip = s => { const u=safeUrl(s); return u ? u.origin+u.pathname : String(s).slice(0,150); };
    nativeFetch(C.root + '_bridge/report', {
      method: 'POST', credentials: 'same-origin', keepalive: true,
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({type, from: strip(from), to: to ? strip(to) : '', message: (message || '').slice(0,200)})
    }).catch(() => {});
  } catch (_) { /* diagnostics must not break the target */ }
}
function mapURL(input, websocket = false) {
  if (input == null) return input;
  const raw = String(input);
  if (/^(?:#|data:|blob:|javascript:|mailto:|tel:)/i.test(raw)) return input;
  const parsed = safeUrl(raw);
  if (!parsed || !['http:', 'https:', 'ws:', 'wss:'].includes(parsed.protocol)) return input;
  const sameGateway = parsed.host === location.host && (
    parsed.protocol === location.protocol ||
    (websocket && ['ws:', 'wss:'].includes(parsed.protocol))
  );
  const original = originKey(parsed);
  let rewrittenPath = null;
  if (sameGateway) {
    // URLs already under this application must not be rewritten twice.
    if (parsed.pathname.startsWith(C.root)) return raw;
    rewrittenPath = C.base + parsed.pathname.replace(/^\//, '');
  } else if (original === C.mainOrigin) {
    rewrittenPath = C.root + parsed.pathname.replace(/^\//, '');
  } else if (C.aliases.includes(original) || (C.auto && internalHost(parsed.hostname))) {
    rewrittenPath = C.root + '_o/' + encodeOrigin(original) + '/' + parsed.pathname.replace(/^\//, '');
    report('发现来源', original, rewrittenPath, '已将独立地址改为网关访问');
  } else {
    if (/^(https?|wss?):\/\//i.test(raw)) report('未自动代理', original, '', '如请求失败，可在管理界面手动添加此来源地址');
    return input;
  }
  const proto = websocket ? (location.protocol === 'https:' ? 'wss:' : 'ws:') : location.protocol;
  return proto + '//' + location.host + rewrittenPath + parsed.search + parsed.hash;
}

// 1. fetch(): including the Request object overload.
window.fetch = function(input, options) {
  try {
    const from = input instanceof Request ? input.url : String(input);
    const mapped = mapURL(from);
    if (typeof mapped === 'string' && mapped !== from) {
      const nextInput = input instanceof Request ? new Request(mapped, input) : mapped;
      return nativeFetch(nextInput, options).catch(error => {
        report('fetch 失败', from, mapped, String(error));
        throw error;
      });
    }
  } catch (error) {
    report('fetch 拦截异常', String(input), '', String(error));
  }
  return nativeFetch(input, options);
};

// 2. XMLHttpRequest.
const originalOpen = XMLHttpRequest.prototype.open;
XMLHttpRequest.prototype.open = function(method, url, ...rest) {
  const mapped = mapURL(url);
  if (typeof mapped === 'string' && mapped !== String(url)) {
    this.addEventListener('error', () => report('XHR 失败', String(url), mapped, '网络请求失败'), {once: true});
  }
  return originalOpen.call(this, method, mapped, ...rest);
};

// 3. WebSocket and EventSource (Go's reverse proxy forwards upgrades/streams).
if ('WebSocket' in window) {
  const OriginalWebSocket = window.WebSocket;
  const ProxyWebSocket = function(url, protocols) {
    const mapped = mapURL(url, true);
    const obj = protocols === undefined ? new OriginalWebSocket(mapped) : new OriginalWebSocket(mapped, protocols);
    obj.addEventListener('error', () => report('WebSocket 失败', String(url), String(mapped), '连接失败'), {once:true});
    return obj;
  };
  ProxyWebSocket.prototype = OriginalWebSocket.prototype;
  Object.setPrototypeOf(ProxyWebSocket, OriginalWebSocket);
  window.WebSocket = ProxyWebSocket;
}
if ('EventSource' in window) {
  const OriginalEventSource = window.EventSource;
  const ProxyEventSource = function(url, options) {
    const mapped = mapURL(url);
    const obj = new OriginalEventSource(mapped, options);
    obj.addEventListener('error', () => report('SSE 状态异常', String(url), String(mapped), '请检查网关日志'));
    return obj;
  };
  ProxyEventSource.prototype = OriginalEventSource.prototype;
  Object.setPrototypeOf(ProxyEventSource, OriginalEventSource);
  window.EventSource = ProxyEventSource;
}

// 4. APIs sometimes used for fire-and-forget requests.
if (navigator.sendBeacon) {
  const nativeBeacon = navigator.sendBeacon.bind(navigator);
  navigator.sendBeacon = function(url,data) {return nativeBeacon(mapURL(url),data);};
}

// 5. Dynamic DOM URL attributes.
const attrs = ['src','href','action','formaction','poster','data'];
const originalSetAttribute = Element.prototype.setAttribute;
Element.prototype.setAttribute = function(name,value) {
  const lower = String(name).toLowerCase();
  if (attrs.includes(lower)) value = mapURL(value);
  return originalSetAttribute.call(this,name,value);
};
function fixElement(el) {
  if (!el || el.nodeType !== 1) return;
  for (const attr of attrs) {
    if (el.hasAttribute(attr)) {
      const old = el.getAttribute(attr);
      const next = mapURL(old);
      if (next !== old) originalSetAttribute.call(el,attr,next);
    }
  }
}
if ('MutationObserver' in window) {
  const observer = new MutationObserver(records => {
    for (const record of records) {
      if (record.type === 'attributes') fixElement(record.target);
      else for (const added of record.addedNodes) {
        fixElement(added);
        if (added.querySelectorAll) added.querySelectorAll('[src],[href],[action],[formaction],[poster],[data]').forEach(fixElement);
      }
    }
  });
  const beginWatch = () => {
    if (!document.documentElement) return;
    observer.observe(document.documentElement,{childList:true,subtree:true,attributes:true,attributeFilter:attrs});
  };
  if (document.documentElement) beginWatch();
  else document.addEventListener('DOMContentLoaded',beginWatch,{once:true});
}

// 5b. URL IDL property setters. Library loaders such as webpack/UmiJS do
// `script.src = "/20.async.js"` on a detached element and append it right away;
// the browser starts fetching at insertion, which is earlier than any
// MutationObserver callback, so the rewrite must happen inside the setter.
const urlProps = [
  ['HTMLScriptElement','src'],['HTMLImageElement','src'],['HTMLIFrameElement','src'],
  ['HTMLLinkElement','href'],['HTMLAnchorElement','href'],['HTMLFormElement','action'],
  ['HTMLMediaElement','src'],['HTMLSourceElement','src'],['HTMLTrackElement','src'],
  ['HTMLEmbedElement','src'],['HTMLObjectElement','data'],['HTMLInputElement','src'],
];
for (const [ctorName, prop] of urlProps) {
  try {
    const ctor = window[ctorName];
    if (!ctor || !ctor.prototype) continue;
    const desc = Object.getOwnPropertyDescriptor(ctor.prototype, prop);
    if (!desc || !desc.configurable || typeof desc.get !== 'function' || typeof desc.set !== 'function') continue;
    Object.defineProperty(ctor.prototype, prop, {
      configurable: true,
      enumerable: desc.enumerable,
      get: desc.get,
      set(value) {
        let mapped = value;
        try { mapped = mapURL(value); } catch (_) { /* never break the target */ }
        desc.set.call(this, mapped);
      },
    });
  } catch (_) { /* engine made it nonconfigurable */ }
}

// 6. SPA navigation. History-router applications (gateway "History 路由"
// mode) must see application-relative pathnames: react-router-style routers
// match window.location.pathname against routes like "/account/login" and can
// never match the gateway's /p/{id}/ prefix. Navigation targets therefore map
// OUT of the namespace; a boot-time replaceState below normalizes the entry
// URL the same way. Hash-router applications keep the old in-mapping.
function navURL(url) {
  if (url == null) return url;
  let u;
  try { u = new URL(String(url), location.href); } catch (_) { return url; }
  if (u.origin !== location.origin) return url;
  const root = C.root.slice(0, -1);
  let pathname = u.pathname;
  if (pathname === root) pathname = '/';
  else if (pathname.startsWith(C.root)) pathname = pathname.slice(root.length);
  if (pathname.startsWith('/p/')) return url;
  const query = u.search ? u.search.slice(1).split('&').filter(part => !new URLSearchParams(part).has('__gw_route')) : [];
  query.push('__gw_route=' + encodeURIComponent(root));
  return pathname + '?' + query.join('&') + u.hash;
}
for (const key of ['pushState','replaceState']) {
  const original = history[key];
  history[key] = function(state,title,url) {
    if (url == null) return original.call(this,state,title,url);
    // 外层桥接不能重写内层 History 已标明归属的地址。
    const target = safeUrl(String(url));
    if (target?.origin === location.origin && target.searchParams.get('__gw_route')?.startsWith(C.root)) {
      return original.call(this,state,title,url);
    }
    return original.call(this,state,title, C.hist ? navURL(url) : mapURL(url));
  };
}
const originalWindowOpen = window.open;
window.open = function(url,...rest) {return originalWindowOpen.call(window,mapURL(url),...rest);};

// 7. JS document.cookie uses original cookie names while the gateway stores
// per-upstream namespaced cookies. The gateway also rewrites Set-Cookie.
try {
  const desc = Object.getOwnPropertyDescriptor(Document.prototype, 'cookie');
  if (desc && desc.get && desc.set && C.cookieTag) {
    Object.defineProperty(document,'cookie',{
      configurable:true,
      get() {
        return desc.get.call(document).split(';').map(x => x.trim()).filter(x => x.startsWith(C.cookieTag)).map(x => x.slice(C.cookieTag.length)).join('; ');
      },
      set(v) {
        const pieces=String(v).split(';');
        const first=pieces.shift();
        if (!first || !first.includes('=')) return;
        const key=first.slice(0,first.indexOf('=')).trim();
        const rest=first.slice(first.indexOf('='));
        const opts=pieces.filter(x=>!/^\s*domain\s*=/i.test(x));
        const pathIdx=opts.findIndex(x=>/^\s*path\s*=/i.test(x));
        if (pathIdx>=0) {
          const p=opts[pathIdx].split('=').slice(1).join('=').trim();
          opts[pathIdx]=' Path='+C.base+p.replace(/^\//,'');
        } else opts.push(' Path='+C.base);
        desc.set.call(document,C.cookieTag+key+rest+';'+opts.join(';'));
      }
    });
  }
} catch (_) { /* browser may make document.cookie nonconfigurable */ }
