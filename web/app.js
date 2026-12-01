'use strict';
(() => {
  let adminToken = ''; // deliberately not stored in any web storage
  let apps = [];
  let selected = '';
  let lastEvents = [];
  let currentTab = 'maps';
  const $ = id => document.getElementById(id);
  const els = q => Array.from(document.querySelectorAll(q));
  function appURL(id) {
    const path = `/p/${id}/`;
    const port = document.body.dataset.proxyPort;
    if (!port) return path;
    const url = new URL(path, location.origin);
    url.port = port;
    return url.href;
  }
  // 管理台会话：HttpOnly cookie 由服务端签发，这里只保存配套的 csrf 值。
  // sessionStorage 按「标签页」隔离，刷新（F5）后仍在，关闭标签页即消失；
  // 被代理网站页面拿不到它，也无法读取 HttpOnly cookie。
  const CSRF_KEY = 'gw_csrf';
  const WARN_KEY = 'gw_deploy_warnings_seen';
  let toastTimeout;

  // 部署安全提示只展示一次：服务端在横幅上写入本次告警集合的指纹
  // （data-warnings），首次打开时记入 localStorage，之后加载直接移除。
  // 告警集合变化（例如启用 HTTPS 后少了明文告警）指纹随之改变，会重新提示一次。
  (function showDeployWarningsOnce() {
    const banner = document.querySelector('.deploy-warning');
    if (!banner) return;
    const sig = banner.dataset.warnings || '';
    let seen = '';
    try { seen = localStorage.getItem(WARN_KEY) || ''; } catch (e) { /* 隐私模式：无法持久化 */ }
    if (sig && seen === sig) { banner.remove(); return; }
    const close = banner.querySelector('.warning-close');
    if (close) close.addEventListener('click', () => banner.remove());
    try { if (sig) localStorage.setItem(WARN_KEY, sig); } catch (e) { /* 隐私模式：无法持久化 */ }
  })();

  function sessionDropped() {
    sessionStorage.removeItem(CSRF_KEY);
    adminToken = '';
    $('dashboard').hidden = true;
    $('logout').hidden = true;
    $('login').hidden = false;
  }
  function sessionActive() {
    $('login').hidden = true;
    $('dashboard').hidden = false;
    $('logout').hidden = false;
  }

  function toast(text) {
    $('toast').textContent = text;
    $('toast').hidden = false;
    clearTimeout(toastTimeout);
    toastTimeout = setTimeout(() => { $('toast').hidden = true; }, 4500);
  }
  async function api(method, path, body) {
    const headers = {'X-Gateway-Token': adminToken};
    const csrf = sessionStorage.getItem(CSRF_KEY);
    if (csrf) headers['X-Gateway-Session'] = csrf;
    if (body !== undefined) headers['Content-Type'] = 'application/json';
    let res;
    try { res = await fetch(path,{method, headers, body: body===undefined ? undefined : JSON.stringify(body)}); }
    catch(e) { throw new Error('无法连接网关：'+e.message); }
    const data = await res.json();
    if (!res.ok) {
      if (res.status === 401 && path !== '/api/login') sessionDropped();
      throw new Error(data.error || '请求失败：'+res.status);
    }
    return data;
  }
  function showCreate(show) { $('create-modal').hidden = !show; if(show) $('new-target').focus(); }
  // 模式说明问号：气泡提示渲染在 body 上（position:fixed），避免被弹窗/面板的 overflow 裁剪
  const tipBubble = document.createElement('div');
  tipBubble.className = 'gw-tip';
  tipBubble.hidden = true;
  tipBubble.setAttribute('role', 'tooltip');
  const tipArrow = document.createElement('i');
  tipArrow.className = 'gw-tip-arrow';
  const tipText = document.createElement('span');
  tipBubble.appendChild(tipArrow);
  tipBubble.appendChild(tipText);
  document.body.appendChild(tipBubble);
  let tipOwner = null;
  function hideTip() {
    if (tipBubble.hidden) return;
    tipBubble.hidden = true;
    tipBubble.classList.remove('below');
    tipOwner = null;
  }
  function showTip(tip) {
    if (!tip || !tip.dataset.tip) return;
    tipOwner = tip;
    tipText.textContent = tip.dataset.tip;
    tipBubble.hidden = false;
    tipBubble.classList.remove('below');
    const gap = 10, pad = 8;
    const r = tip.getBoundingClientRect();
    const bw = tipBubble.offsetWidth, bh = tipBubble.offsetHeight;
    let left = Math.round(r.left + r.width / 2 - bw / 2);
    left = Math.max(pad, Math.min(left, window.innerWidth - bw - pad));
    let top = Math.round(r.top - bh - gap);
    if (top < pad) { top = Math.round(r.bottom + gap); tipBubble.classList.add('below'); }
    tipBubble.style.left = left + 'px';
    tipBubble.style.top = top + 'px';
    const arrowX = Math.max(12, Math.min(bw - 12, Math.round(r.left + r.width / 2 - left)));
    tipArrow.style.left = arrowX + 'px';
  }
  const tipOf = e => (e.target instanceof Element) ? e.target.closest('.tip') : null;
  document.addEventListener('mouseover', e => { const t = tipOf(e); if (t) showTip(t); });
  document.addEventListener('mouseout', e => { const t = tipOf(e); if (t && t === tipOwner) hideTip(); });
  document.addEventListener('focusin', e => { const t = tipOf(e); if (t) showTip(t); });
  document.addEventListener('focusout', e => { const t = tipOf(e); if (t && t === tipOwner) hideTip(); });
  document.addEventListener('click', e => { if (tipOf(e)) { e.preventDefault(); e.stopPropagation(); } });
  window.addEventListener('scroll', hideTip, true);
  window.addEventListener('resize', hideTip);
  async function loadApps(selectID) {
    apps = await api('GET','/api/apps');
    $('app-count').textContent = String(apps.length);
    if (selectID) selected = selectID;
    if (!apps.some(x => x.id === selected)) selected = apps.length ? apps[0].id : '';
    renderApps(); renderDetails();
  }
  function renderApps() {
    const list=$('apps-list');list.replaceChildren();
    if (!apps.length) { const p=document.createElement('p');p.className='empty';p.textContent='还没有代理。点击右上角「新建代理」开始。';list.append(p);return; }
    apps.forEach(app => {
      const button=document.createElement('button');button.className='app-item'+(app.id===selected?' selected':'');
      const avatar=document.createElement('div');avatar.className='app-avatar';avatar.textContent='↗';
      const label=document.createElement('div');label.className='app-label';
      const title=document.createElement('strong');title.textContent=app.name;
      const sub=document.createElement('small');sub.textContent=app.target;
      const arrow=document.createElement('span');arrow.className='app-arrow';arrow.textContent='›';
      label.append(title,sub);button.append(avatar,label,arrow);
      button.addEventListener('click',()=>{selected=app.id;renderApps();renderDetails();});list.append(button);
    });
  }
  function selectedApp() { return apps.find(x => x.id===selected); }
  function renderDetails() {
    const app=selectedApp();$('details').hidden=!app;$('empty-details').hidden=!!app;
    $('selected-id').value=app ? app.id : '';
    if (!app) { $('log-count').textContent='0';return; }
    $('selected-name').textContent=app.name;$('selected-target').textContent=app.target;
    $('app-name-edit').value=app.name;$('app-target-edit').value=app.target;$('auto-edit').checked=app.autoDiscover;
    $('compat-edit').checked=app.compatMode;$('hist-edit').checked=app.historyMode;$('tls-edit').checked=app.insecureTLS;
    $('cascade-edit').checked=!!app.allowCascadeTokens;
    renderMaps(app);switchTab(currentTab);
    loadEvents().catch(e=>toast(e.message));
  }
  function renderMaps(app) {
    $('map-count').textContent=app.mappings.length;
    const list=$('map-list');list.replaceChildren();
    if (!app.mappings.length) {
      const p=document.createElement('p');p.className='muted';p.textContent='暂时没有人工规则。自动识别能正常工作的情况下无需添加。';list.append(p);return;
    }
    for(const m of app.mappings) {
      const row=document.createElement('div');row.className='map-row';
      const t=document.createElement('div');t.className='map-text';
      const b=document.createElement('b');b.textContent=(m.kind==='path'?'路径转发':'独立地址转发')+(m.forceText?' · JS 强制替换':'');
      const a=document.createElement('code');a.textContent=m.from+'  →  '+m.to;
      t.append(b,a);
      const del=document.createElement('button');del.textContent='删除';del.addEventListener('click',async()=>{
        if(!confirm('确认删除该规则吗？')) return;
        try{await api('DELETE',`/api/apps/${app.id}/maps/${m.id}`);await loadApps(app.id);toast('映射规则已删除');}catch(e){toast(e.message)}
      });row.append(t,del);list.append(row);
    }
  }
  async function loadEvents() {
    if (!selected) return;
    const appId=selected;
    const events=await api('GET',`/api/apps/${appId}/events`);
    if (appId!==selected) return;
    lastEvents=events;
    $('log-count').textContent=String(events.length);
    const list=$('event-list');list.replaceChildren();
    if (!events.length) {
      const p=document.createElement('p');p.className='empty';p.textContent='暂无访问记录。打开代理网站后，这里会显示请求状态。';list.append(p);return;
    }
    for(const event of events) {
      const row=document.createElement('div');row.className='event-row';
      const meta=document.createElement('div');meta.className='event-meta';
      const badge=document.createElement('span');badge.className='pill'+((event.status>=400||event.type.includes('失败')||event.type.includes('拒绝'))?' bad':'');badge.textContent=event.type;
      const time=document.createElement('span');time.textContent=new Date(event.at).toLocaleString();
      const code=document.createElement('span');code.textContent=event.status?String(event.status):'';
      meta.append(badge,time,code);
      const from=document.createElement('div');from.className='event-url';from.textContent=event.from||'(无地址)';
      const detail=document.createElement('div');detail.className='event-small';detail.textContent=(event.to?'→ '+event.to+' ':'')+(event.message||'');
      row.append(meta,from,detail);
      if ((event.type==='浏览器:未自动代理'||event.type.includes('失败')) && /^https?:\/\//.test(event.from||'')) {
        const button=document.createElement('button');button.textContent='用这个地址添加映射';button.addEventListener('click',()=>{
          try { const u=new URL(event.from);$('map-kind').value='origin';updateMapKind();$('map-from').value=u.origin;$('map-to').value=u.origin;switchTab('maps');$('map-to').focus();}
          catch(e){toast('地址格式不正确，请手工填写')}
        });row.append(button);
      }
      list.append(row);
    }
  }
  function switchTab(tab) {
    currentTab=tab;
    els('[data-tab]').forEach(b=>b.classList.toggle('active',b.dataset.tab===tab));
    ['maps','logs','settings'].forEach(name=>{$('tab-'+name).hidden=name!==tab;});
  }
  function updateMapKind() {
    const path=$('map-kind').value==='path';
    $('map-from-label').textContent=path?'网页调用的接口路径':'浏览器 Network 里看到的原始来源地址';
    $('map-force-wrap').hidden=path; if(path)$('map-force').checked=false;
    $('map-from').placeholder=path?'/api':'http://192.168.1.20:9000';
    $('map-to').placeholder=path?'http://192.168.1.20:9000':'http://192.168.1.20:9000';
    $('map-help').textContent=path?'例如网页请求 /api/users，却需要转到后端 IP:9000。目标只填 http://IP:9000 会保留完整的 /api/users 路径；填 http://IP:9000/v1 则会替换 /api 前缀。':'例如 Network 中请求 http://192.168.1.20:9000 失败，通常两个输入框填同一个地址即可。';
  }
  $('login-form').addEventListener('submit',async event=>{
    event.preventDefault();
    const token=$('token').value.trim();$('login-error').textContent='';
    try {
      const resp=await fetch('/api/login',{method:'POST',headers:{'X-Gateway-Token':token}});
      if(!resp.ok) throw new Error('管理员密钥无效，请重新输入');
      const data=await resp.json();
      sessionStorage.setItem(CSRF_KEY,data.csrf||'');
      adminToken=token;$('token').value='';
      sessionActive();
      await loadApps();
    }catch(e){const err=$('login-error');err.textContent=e.message;err.classList.remove('shake');void err.offsetWidth;err.classList.add('shake');adminToken='';$('login').hidden=false;$('dashboard').hidden=true;$('logout').hidden=true;const tok=$('token');tok.focus();tok.select();}
  });
  $('logout').addEventListener('click',async()=>{
    try { await api('POST','/api/logout'); } catch(e) { /* 本地照样退出 */ }
    sessionDropped();
    toast('已退出登录');
    $('token').focus();
  });
  $('show-create').addEventListener('click',()=>showCreate(true));
  $('close-create').addEventListener('click',()=>showCreate(false));
  $('close-backdrop').addEventListener('click',()=>showCreate(false));
  $('create-form').addEventListener('submit',async event=>{
    event.preventDefault();
    const name=$('new-name').value.trim();const target=$('new-target').value.trim();
    const submit=event.submitter; if(submit) submit.disabled=true;
    // Reserve a tab during the user gesture; opening after async work may be blocked.
    // A opened tab copies this page's sessionStorage (including the session
    // csrf), so remove it for the instant of opening — the target site's page
    // must never inherit it.
    const savedCsrf = sessionStorage.getItem(CSRF_KEY);
    sessionStorage.removeItem(CSRF_KEY);
    const newTab = window.open('about:blank','_blank');
    sessionStorage.setItem(CSRF_KEY, savedCsrf);
    if (newTab) newTab.opener = null;
    try {
      const app=await api('POST','/api/apps',{
        name,target,autoDiscover:$('new-auto').checked,compatMode:$('new-compat').checked,historyMode:$('new-hist').checked,insecureTLS:$('new-tls').checked,allowCascadeTokens:$('new-cascade').checked
      });
      showCreate(false);await loadApps(app.id);$('create-form').reset();$('new-auto').checked=true;$('new-compat').checked=true;
      if (newTab) {newTab.location.replace(appURL(app.id)); toast('代理创建成功，已打开网站标签页');}
      else toast('代理创建成功，请点击右侧「打开网站」访问');
    }catch(e){if(newTab)newTab.close();toast(e.message)}finally{if(submit)submit.disabled=false;}
  });
  $('copy-app-id').addEventListener('click',async()=>{
    const field=$('selected-id');
    const id=field.value;
    if (!id) return;
    if (navigator.clipboard?.writeText) {
      try {
        await navigator.clipboard.writeText(id);
        toast('应用 ID 已复制');
        return;
      } catch(e) { /* 剪贴板权限受限，尝试通过选中文本复制 */ }
    }
    if ($('dashboard').hidden || field.value!==id) return;
    field.focus();field.select();
    try {
      if (document.execCommand('copy')) {
        $('copy-app-id').focus();
        toast('应用 ID 已复制');
        return;
      }
    } catch(e) { /* 浏览器不支持旧版复制接口，保留选中状态 */ }
    toast('已选中应用 ID，请按 Ctrl+C 或 ⌘C 手动复制');
  });
  $('open-selected').addEventListener('click',()=>{
    if(!selected)return;
    // Same protection as the create-form: strip this page's csrf from
    // sessionStorage before handing the URL to the browser, so a future
    // tab (even one that ends up sharing storage) can never inherit it.
    // noopener already prevents storage copying today; this keeps the
    // guarantee even if the open options change later.
    const savedCsrf = sessionStorage.getItem(CSRF_KEY);
    sessionStorage.removeItem(CSRF_KEY);
    window.open(appURL(selected),'_blank','noopener,noreferrer');
    sessionStorage.setItem(CSRF_KEY, savedCsrf);
  });
  els('[data-tab]').forEach(btn=>btn.addEventListener('click',()=>{switchTab(btn.dataset.tab);if(btn.dataset.tab==='logs') loadEvents().catch(e=>toast(e.message));}));
  $('map-kind').addEventListener('change',updateMapKind);
  $('map-form').addEventListener('submit',async event=>{
    event.preventDefault();if(!selected)return;
    try {
      const kind=$('map-kind').value;const from=$('map-from').value.trim();const to=$('map-to').value.trim();
      await api('POST',`/api/apps/${selected}/maps`,{kind,from,to,forceText:kind==='origin' && $('map-force').checked});
      await loadApps(selected);$('map-form').reset();updateMapKind();toast('规则已保存，返回原网站刷新后即可生效');
    }catch(e){toast(e.message)}
  });
  $('refresh-logs').addEventListener('click',()=>loadEvents().catch(e=>toast(e.message)));
  $('settings-form').addEventListener('submit',async event=>{
    event.preventDefault();if(!selected)return;
    const previousTarget=(selectedApp()||{}).target||'';
    const newTarget=$('app-target-edit').value.trim();
    const trusted=$('cascade-edit').checked;
    try {
      await api('PUT',`/api/apps/${selected}`,{
        name:$('app-name-edit').value.trim(),target:newTarget,autoDiscover:$('auto-edit').checked,
        compatMode:$('compat-edit').checked,historyMode:$('hist-edit').checked,insecureTLS:$('tls-edit').checked,allowCascadeTokens:trusted
      });await loadApps(selected);toast(newTarget!==previousTarget?(trusted?'网站地址已更新；级联认证信任已关闭，请确认新目标后重新启用':'网站地址已更新，重新打开网站即可访问新地址'):'应用设置已保存，刷新网站后生效');
    }catch(e){toast(e.message)}
  });
  $('delete-app').addEventListener('click',async()=>{
    if(!selected||!confirm('确定删除该代理和所有规则？此操作不可撤销。'))return;
    try {await api('DELETE',`/api/apps/${selected}`);selected='';await loadApps();toast('代理已删除');}catch(e){toast(e.message)}
  });
  setInterval(()=>{if(adminToken&&selected&&currentTab==='logs')loadEvents().catch(()=>{});},8000);
  // F5 / 重新打开同一标签页时自动恢复登录：sessionStorage 里的 csrf 配合
  // HttpOnly 会话 cookie 向服务端验证；任何一步失败都留在登录页。
  (async () => {
    if (!sessionStorage.getItem(CSRF_KEY)) return;
    try {
      await api('GET','/api/apps');
      sessionActive();
      await loadApps();
    } catch (e) { /* 401 已由 api() 清理会话并显示登录页 */ }
  })();
})();
