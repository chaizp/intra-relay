#!/usr/bin/env python3
"""Local demo: frontend on 127.0.0.1:3000, separate API on 127.0.0.1:9000.
Neither service listens on the public NIC. Browser JS hardcodes 127.0.0.1:9000,
so without the gateway it would point at the browser user's own machine.
"""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread, Event
import json

PAGE = """<!doctype html><html lang="zh-CN"><head><meta charset="UTF-8">
<title>内部服务代理验证</title><style>body{font-family:system-ui;max-width:650px;margin:80px auto;padding:25px;background:#f7f9fc}
.box{background:white;border:1px solid #dde4f2;padding:25px;border-radius:15px}button{padding:12px 18px;border:0;background:#3757e8;color:white;border-radius:8px}pre{background:#f0f4ff;padding:20px;border-radius:8px}</style>
</head><body><div class="box"><h1>✅ 内部网页已打开</h1>
<p>这个网页运行在服务器 127.0.0.1:3000，按钮访问另一台后端端口 127.0.0.1:9000。</p>
<button id="go">请求独立后端 API</button><pre id="result">点击按钮，检查 API 是否由网关转发...</pre></div>
<script src="/app.js"></script></body></html>"""
JS = """document.getElementById('go').addEventListener('click', async () => {
  const view = document.getElementById('result');
  view.textContent = '正在请求 http://127.0.0.1:9000/api/users ...';
  try {
    const response = await fetch('http://127.0.0.1:9000/api/users');
    const data = await response.json();
    view.textContent = JSON.stringify(data,null,2);
  } catch (error) { view.textContent = '请求失败：' + error; }
});"""

class Front(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == '/app.js':
            body, mime = JS.encode(), 'application/javascript; charset=utf-8'
        else:
            body, mime = PAGE.encode(), 'text/html; charset=utf-8'
        self.send_response(200)
        self.send_header('Content-Type',mime)
        self.send_header('Content-Length',str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self,*args): pass

class API(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path != '/api/users':
            self.send_error(404)
            return
        body = json.dumps({'success': True, 'message': '独立 API 调用成功！','server':'127.0.0.1:9000'},ensure_ascii=False).encode()
        self.send_response(200)
        self.send_header('Content-Type','application/json; charset=utf-8')
        self.send_header('Content-Length',str(len(body)))
        self.end_headers()
        self.wfile.write(body)
    def log_message(self,*args): pass

if __name__ == '__main__':
    services=[]
    for port,handler in ((3000,Front),(9000,API)):
        server=ThreadingHTTPServer(('127.0.0.1',port),handler)
        thread=Thread(target=server.serve_forever,daemon=True)
        thread.start();services.append(server)
        print(f'测试服务已启动：127.0.0.1:{port}（仅监听本机）',flush=True)
    print('在网关中新建代理，目标地址填 http://127.0.0.1:3000',flush=True)
    try:
        Event().wait()
    except KeyboardInterrupt:
        pass
    finally:
        for server in services: server.shutdown()
