// Run with: node tests/bridge_test.js
const assert = require('node:assert/strict');
const vm = require('node:vm');
const fs = require('node:fs');
const script = fs.readFileSync('web/bridge.js','utf8');

// Guard: app.js is embedded into the binary at build time. A syntax error there
// silently breaks the whole admin console (clicking 登录 falls back to a native
// GET form submit). Parse-only check: new Function compiles without running, so
// browser globals are not touched. Keep this before any browser simulation.
for (const file of ['web/app.js','web/bridge.js']) {
  try {
    new Function(fs.readFileSync(file,'utf8'));
  } catch (e) {
    console.error(`FAIL: ${file} 语法错误: ${e.message}`);
    process.exit(1);
  }
}
console.log('PASS: web/*.js 语法解析');

async function run() {
 const requests=[]; const socks=[]; const xhrCalls=[]; const navigations=[];
 class Document {
   constructor(){this.cookies=''}
   get cookie(){return this.cookies}
   set cookie(v){this.cookies=v}
   addEventListener(){}
 }
 class Element { setAttribute(name,value){this[name]=value;} hasAttribute(){return false} }
 // Fake element interfaces with real (patchable) src/href accessors, mirroring
 // the browser IDL. The webpack/UmiJS chunk loader assigns `script.src` as a
 // property on a detached element before appending it.
 class ScriptElement extends Element {}
 class ImageElement extends Element {}
 class AnchorElement extends Element {}
 for (const [ctor, prop] of [[ScriptElement,'src'],[ImageElement,'src'],[AnchorElement,'href']]) {
   Object.defineProperty(ctor.prototype, prop, {
     configurable: true, enumerable: true,
     get(){ return this['_'+prop]; },
     set(v){ this['_'+prop] = String(v); },
   });
 }
 class XHR { open(method,url){xhrCalls.push({method,url})} addEventListener(){} }
 class WS { constructor(url){socks.push(url)} addEventListener(){} }
 class ES { constructor(url){requests.push('sse:'+url)} addEventListener(){} }
 class Request {constructor(url,old){this.url=String(url);this.old=old}}
 class Doc extends Document { querySelector(){return null} createElement(tag){return {tag}} }
 const doc=new Doc();doc.baseURI='http://gateway:8080/p/abc/';doc.documentElement={};doc.head={insertBefore(){}};
 const loc={protocol:'http:',host:'gateway:8080',href:'http://gateway:8080/p/abc/'};
 const fetch=async (url,options)=>{requests.push(String(url instanceof Request?url.url:url));return {ok:true,status:200}};
 const win={fetch,WebSocket:WS,EventSource:ES,open(url){navigations.push(url);return {}},location:loc,
    HTMLScriptElement:ScriptElement,HTMLImageElement:ImageElement,HTMLAnchorElement:AnchorElement};
 const nav={sendBeacon(url){requests.push('beacon:'+url);return true}};
 const history={pushState(s,t,u){navigations.push(u)},replaceState(s,t,u){navigations.push(u)}};
 const sandbox={window:win,document:doc,location:loc,navigator:nav,history,URL,URLSearchParams,Request,
    XMLHttpRequest:XHR,Document,Element,TextEncoder,btoa:global.btoa,MutationObserver:class {observe(){}},
    GATEWAY_CONFIG:{appID:'abc',root:'/p/abc/',base:'/p/abc/',mainOrigin:'http://10.0.0.1:3000',aliases:['https://api.example.com'],auto:true,hist:false,cookieTag:'gabc_'} };
 vm.runInNewContext(`(function(){${script}\n})();`,sandbox);
 await win.fetch('http://10.0.0.2:9000/api/users');
 await win.fetch('/api/users');
 await win.fetch('https://api.example.com/v1/ping');
 await win.fetch('https://cdn.example.com/library.js');
 const xhr=new XHR();xhr.open('GET','http://192.168.1.5:9200/info');
 new win.WebSocket('ws://10.0.0.4:9090/ws');
 new win.EventSource('/events');
 nav.sendBeacon('http://10.0.0.8:5000/callback',new Blob(['a']));
 history.pushState({},'','/dashboard');
 assert(requests.some(x=>/^http:\/\/gateway:8080\/p\/abc\/_o\/.+\/api\/users$/.test(x)),'absolute internal API routed');
 assert(requests.includes('http://gateway:8080/p/abc/api/users'),'root-relative API routed');
 assert(requests.some(x=>x.startsWith('http://gateway:8080/p/abc/_o/')&&x.endsWith('/v1/ping')),'manual alias routed');
 assert(requests.includes('https://cdn.example.com/library.js'),'public CDNs not captured');
 assert(xhrCalls[0].url.startsWith('http://gateway:8080/p/abc/_o/'),'XHR routed');
 assert(socks[0].startsWith('ws://gateway:8080/p/abc/_o/')&&socks[0].endsWith('/ws'),'websocket routed');
 assert(requests.includes('sse:http://gateway:8080/p/abc/events'),'SSE routed');
 assert(requests.some(x=>x.startsWith('beacon:http://gateway:8080/p/abc/_o/')),'sendBeacon routed');
 assert(navigations.includes('http://gateway:8080/p/abc/dashboard'),'SPA history routed');
 // webpack/UmiJS chunk loading: `var i=document.createElement("script");i.src="/20.async.js";head.appendChild(i)`
 const chunk=new win.HTMLScriptElement();
 chunk.src='/20.async.js';
 assert(chunk.src==='http://gateway:8080/p/abc/20.async.js','script.src property setter routed (webpack chunk loader)');
 const attrScript=new win.HTMLScriptElement();
 attrScript.setAttribute('src','/30.async.js');
 assert(attrScript.src==='http://gateway:8080/p/abc/30.async.js','script setAttribute still routed');
 const logo=new win.HTMLImageElement();
 logo.src='/images/logo.png';
 assert(logo.src==='http://gateway:8080/p/abc/images/logo.png','img.src property setter routed');
 const link=new win.HTMLAnchorElement();
 link.href='/login';
 assert(link.href==='http://gateway:8080/p/abc/login','a.href property setter routed');
 console.log('PASS: 独立 API、相对 API、手动别名、XHR、WebSocket、SSE、Beacon、SPA 路由、脚本/图片/链接属性赋值');
}

async function runHistoryMode() {
 // History-router applications (hist:true): navigation targets map OUT of
 // the /p/{id}/ namespace and the entry URL is normalized at boot.
 const navigations=[]; let inserted=null;
 class Document {
   constructor(){this.cookies=''}
   get cookie(){return this.cookies}
   set cookie(v){this.cookies=v}
   addEventListener(){}
   querySelector(){return null}
   createElement(tag){return {tag}}
 }
 const doc=new Document();doc.baseURI='http://gateway:8080/p/abc/';doc.documentElement={};
 doc.head={insertBefore(x){inserted=x}};
 const loc={protocol:'http:',host:'gateway:8080',origin:'http://gateway:8080',href:'http://gateway:8080/p/abc/',pathname:'/p/abc/',search:'',hash:''};
 const win={fetch:async()=>({ok:true}),WebSocket:class{},EventSource:class{},open(){},location:loc,document:doc,
    HTMLScriptElement:class{},HTMLImageElement:class{},HTMLAnchorElement:class{},HTMLIFrameElement:class{},
    HTMLFormElement:class{},HTMLMediaElement:class{},HTMLSourceElement:class{},HTMLTrackElement:class{},
    HTMLEmbedElement:class{},HTMLObjectElement:class{},HTMLInputElement:class{}};
 const nav={sendBeacon(){}};
 const history={pushState(s,t,u){navigations.push(['push',u])},replaceState(s,t,u){navigations.push(['replace',u])}};
 const storage=new Map();
 win.top=win;
 const sandbox={window:win,document:doc,location:loc,navigator:nav,history,URL,URLSearchParams,Request,
    sessionStorage:{setItem(key,value){storage.set(key,value)}},
    XMLHttpRequest:class{open(){}addEventListener(){}},Element:class{},TextEncoder,btoa:global.btoa,
    MutationObserver:class {observe(){}},
    GATEWAY_CONFIG:{appID:'abc',root:'/p/abc/',base:'/p/abc/',mainOrigin:'http://10.0.0.1:3000',aliases:[],auto:true,hist:true,cookieTag:'gabc_'} };
 vm.runInNewContext(`(function(){${script}\n})();`,sandbox);
 const route='__gw_route=%2Fp%2Fabc';
 assert.deepStrictEqual(navigations[0],['replace','/?'+route],'boot URL keeps the application identity and app-relative path');
 assert(inserted && inserted.tag==='base','<base href> anchored to the app namespace');
 assert.strictEqual(storage.get('__gw_route'),'/p/abc','top-level History page remembers its app for direct navigation');
 history.pushState({},'','/repository/all');
 history.pushState({},'','/p/abc/repository/all');
 history.pushState({},'','/p/abc');
 history.pushState({},'','/p/otherapp/x');
 history.pushState({},'','/account/login?original=%2F&__gw_route=%2Fp%2Fold&q=a%20b#return');
 history.pushState({},'','https://other.example/account');
 history.replaceState({},'','/deep/link/');
 const pushed=navigations.filter(x=>x[0]==='push').map(x=>x[1]);
 assert.deepStrictEqual(pushed,['/repository/all?'+route,'/repository/all?'+route,'/?'+route,'/p/otherapp/x','/account/login?original=%2F&q=a%20b&'+route+'#return','https://other.example/account'],'SPA keeps the application identity without changing other app links or business query encoding');
 assert.deepStrictEqual(navigations[navigations.length-1],['replace','/deep/link/?'+route],'replaceState keeps the application identity too');

 // 在同一页面按真实顺序加载外层和内层桥接，外层不能把内层刷新地址改回自己的路径。
 history.pushState=(s,t,u)=>navigations.push(['push',u]);
 history.replaceState=(s,t,u)=>navigations.push(['replace',u]);
 loc.pathname='/p/outer/p/abc/deep';
 loc.href=loc.origin+loc.pathname;
 doc.baseURI=loc.href;
 sandbox.GATEWAY_CONFIG={...sandbox.GATEWAY_CONFIG,root:'/p/outer/',base:'/p/outer/',hist:false};
 vm.runInNewContext(`(function(){${script}\n})();`,sandbox);
 sandbox.GATEWAY_CONFIG={...sandbox.GATEWAY_CONFIG,root:'/p/outer/p/abc/',base:'/p/outer/p/abc/',hist:true};
 vm.runInNewContext(`(function(){${script}\n})();`,sandbox);
 const nestedRoute='__gw_route=%2Fp%2Fouter%2Fp%2Fabc';
 assert.deepStrictEqual(navigations.at(-1),['replace','/deep?'+nestedRoute],'outer bridge does not rewrite the inner History route');
 history.pushState({},'','/next');
 assert.deepStrictEqual(navigations.at(-1),['push','/next?'+nestedRoute],'nested History navigations keep the full namespace');
 assert.strictEqual(storage.get('__gw_route'),'/p/outer/p/abc','nested History page remembers the full namespace');

 sandbox.GATEWAY_CONFIG={...sandbox.GATEWAY_CONFIG,root:'/p/frame/',base:'/p/frame/'};
 loc.pathname='/p/frame/list';
 loc.href=loc.origin+loc.pathname;
 win.top={};
 vm.runInNewContext(`(function(){${script}\n})();`,sandbox);
 assert.strictEqual(storage.get('__gw_route'),'/p/outer/p/abc','iframe must not overwrite the top-level app');

 win.top=win;
 inserted=null;
 sandbox.sessionStorage={setItem(){throw new Error('storage disabled')}};
 vm.runInNewContext(`(function(){${script}\n})();`,sandbox);
 assert(inserted && inserted.href==='/p/frame/','History boot still anchors resources when storage is blocked');
 console.log('PASS: History 路由启动、导航、级联标识及标签页恢复');
}
async function runNested() {
  // Chained gateway: this page is served by an INNER gateway that knows it is
  // reached through /p/outer/p/inner/ (the outer gateway told it so), so every
  // generated URL already carries the outer mount path and mapping it again
  // must never add a second copy — that used to explode the URI.
  const requests=[]; const navigations=[];
  class Document {
    constructor(){this.cookies=''}
    get cookie(){return this.cookies}
    set cookie(v){this.cookies=v}
    addEventListener(){}
  }
  class Element { setAttribute(name,value){this[name]=value;} hasAttribute(){return false} }
  const ScriptElement=class extends Element {};
  for (const [ctor, prop] of [[ScriptElement,'src']]) {
    Object.defineProperty(ctor.prototype, prop, {
      configurable: true, enumerable: true,
      get(){ return this['_'+prop]; },
      set(v){ this['_'+prop] = String(v); },
    });
  }
  const doc=new Document();doc.baseURI='http://gateway:8080/p/outer/p/inner/';
  doc.documentElement={};doc.head={insertBefore(){}};doc.createElement=(tag)=>({tag});
  const loc={protocol:'http:',host:'gateway:8080',origin:'http://gateway:8080',href:'http://gateway:8080/p/outer/p/inner/index.html'};
  const fetch=async (url)=>{requests.push(String(url instanceof Request?url.url:url));return {ok:true,status:200}};
  const win={fetch,WebSocket:class{constructor(u){requests.push('ws:'+u)}},EventSource:class{constructor(u){requests.push('sse:'+u)}},
    open(url){navigations.push(url);return {}},location:loc,
    HTMLScriptElement:ScriptElement,HTMLImageElement:Element,HTMLAnchorElement:Element};
  const nav={sendBeacon(){}};
  const history={pushState(s,t,u){navigations.push(u)},replaceState(){}};
  const sandbox={window:win,document:doc,location:loc,navigator:nav,history,URL,URLSearchParams,Request,
    XMLHttpRequest:class{open(m,u){requests.push('xhr:'+u)}addEventListener(){}},Element,TextEncoder,btoa:global.btoa,
    MutationObserver:class {observe(){}},
    GATEWAY_CONFIG:{appID:'inner',root:'/p/outer/p/inner/',base:'/p/outer/p/inner/',mainOrigin:'http://10.0.0.1:3000',aliases:[],auto:true,hist:false,cookieTag:'ginner_'} };
  vm.runInNewContext(`(function(){${script}\n})();`,sandbox);
  await win.fetch('/static/app.js');
  await win.fetch('/p/outer/p/inner/static/app.js');
  await win.fetch('http://10.0.0.1:3000/api/data');
  const chunk=new ScriptElement(); chunk.src='/20.async.js';
  history.pushState({},'','/dashboard');
  assert(requests.includes('http://gateway:8080/p/outer/p/inner/static/app.js'),'nested: root-relative URL carries the outer mount path');
  assert(requests.filter(x=>x.endsWith('/p/outer/p/inner/static/app.js')).length===2,'nested: already-prefixed URL is not prefixed again');
  assert(requests.includes('http://gateway:8080/p/outer/p/inner/api/data'),'nested: main-origin URL maps under the outer mount path');
  assert(chunk.src==='http://gateway:8080/p/outer/p/inner/20.async.js','nested: webpack chunk src routed once');
  assert(navigations.includes('http://gateway:8080/p/outer/p/inner/dashboard'),'nested: SPA navigation routed once');
  assert(!requests.some(x=>/\/p\/outer\/p\/outer\//.test(x))&&!requests.some(x=>/\/p\/outer\/p\/inner\/p\//.test(x)),'nested: no doubled /p/ prefix');
  console.log('PASS: 级联网关桥接（外层挂载路径只出现一次）');
}

async function runBoth(){ await run(); await runHistoryMode(); await runNested(); }
runBoth().catch(e=>{console.error(e);process.exit(1)});
