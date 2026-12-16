#!/usr/bin/env python3
"""Disposable native application + browser acceptance for product workflows."""
import json,os,secrets,socket,subprocess,tempfile,time,urllib.request,threading
from http.server import BaseHTTPRequestHandler,ThreadingHTTPServer
from pathlib import Path
repo=Path(__file__).resolve().parents[1]
binary=Path(os.environ['FILEBROWSER_TEST_BINARY'])
class Scanner(BaseHTTPRequestHandler):
 mode='clean'
 invites=0
 def log_message(self,*a):pass
 def do_GET(self):
  if self.path.startswith('/mode?'):
   Scanner.mode=self.path.split('=',1)[1];self.send_response(200);self.end_headers();return
  self.send_response(200);self.end_headers();self.wfile.write(b'{"version":"fixture"}')
 def do_POST(self):
  if self.path=='/fixture-invite':
   # Record only a synthetic local invitation. No email service is involved.
   if self.headers.get('Authorization')!='Bearer fixture-token':
    self.send_error(401);return
   body=json.loads(self.rfile.read(int(self.headers['Content-Length'])))
   if body!={'recipient_name':'Fixture Recipient','recipient_email':'recipient@example.invalid','message':'Fixture upload','upload_speed_limit_kbps':5000}:
    self.send_error(422);return
   Scanner.invites+=1
   self.send_response(201);self.send_header('Content-Type','application/json');self.end_headers()
   self.wfile.write(json.dumps({'status':'success','data':{'invite':{'id':42,**body}}}).encode())
   return
  if self.headers.get('Transfer-Encoding')=='chunked':
   while True:
    n=int(self.rfile.readline().split(b';')[0],16)
    if not n:self.rfile.readline();break
    self.rfile.read(n);self.rfile.read(2)
  else:self.rfile.read(int(self.headers.get('Content-Length',0)))
  self.send_response(503 if Scanner.mode=='error' else 200);self.send_header('Content-Type','application/json');self.end_headers();self.wfile.write(b'fixture: Eicar-Test-Signature FOUND' if Scanner.mode=='infected' else b'CLEAN')
with tempfile.TemporaryDirectory(prefix='fb-product-ui-') as tmp:
 tmp=Path(tmp);root=tmp/'data';root.mkdir();db=tmp/'test.db'
 for name in ('uploads','inbox','token-scope','folder'):(root/name).mkdir()
 for name in ('one.txt','two.txt'):(root/'folder'/name).write_text('archive '+name)
 (root/"book.epub").write_bytes((repo/"frontend/tests/fixtures/sample.epub").read_bytes())
 (root/'recover.txt').write_text('recover me');(root/'token-scope/allowed.txt').write_text('allowed')
 local=tmp/'local';local.mkdir()
 for name in ('good.txt','retry.txt','guest.txt','rejected.txt'):(local/name).write_text('transfer '+name)
 (local/'resume.bin').write_bytes(os.urandom(24*1024*1024));(local/'wrong.bin').write_bytes(b'x'*(24*1024*1024))
 stamp=(local/'resume.bin').stat().st_mtime_ns;os.utime(local/'wrong.bin',ns=(stamp,stamp))
 username,password='product-test',secrets.token_urlsafe(24)
 for args in [['config','init','--root',str(root),'--disableExec=true'],['users','add',username,password,'--perm.admin=true','--perm.execute=false']]:subprocess.run([str(binary),'--database',str(db),*args],cwd=tmp,check=True,capture_output=True)
 scanner=ThreadingHTTPServer(('127.0.0.1',0),Scanner);threading.Thread(target=scanner.serve_forever,daemon=True).start()
 with socket.socket() as s:s.bind(('127.0.0.1',0));port=s.getsockname()[1]
 base=f'http://127.0.0.1:{port}'
 with (tmp/'server.log').open('w') as log:
  server=subprocess.Popen([str(binary),'--database',str(db),'--address','127.0.0.1','--port',str(port)],cwd=tmp,stdout=log,stderr=subprocess.STDOUT)
  try:
   for _ in range(100):
    try:urllib.request.urlopen(base+'/health',timeout=1);break
    except OSError:
     if server.poll() is not None:raise RuntimeError((tmp/'server.log').read_text())
     time.sleep(.1)
   subprocess.run(['node',str(Path(__file__).with_name('additional.mjs'))],input=json.dumps({'base':base,'username':username,'password':password,'local':str(local),'scanner':f'http://127.0.0.1:{scanner.server_port}'}),text=True,check=True,timeout=300,cwd=repo)

   assert not (root/'uploads/rejected.txt').exists(), 'A rejected upload must never be published'
  except Exception:
   print((tmp/'server.log').read_text()[-12000:]);raise
  finally:
   server.terminate()
   try:server.wait(10)
   except subprocess.TimeoutExpired:server.kill();server.wait()
   scanner.shutdown()
