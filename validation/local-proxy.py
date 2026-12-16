"""Loopback-only acceptance with a dedicated File Browser root and disposable reverse proxy."""
import hashlib, http.client, http.server, json, os, secrets, socket, subprocess, tempfile,threading,time
from pathlib import Path
if not __debug__: raise SystemExit("Run without -O to enable test assertions")
binary=Path(os.environ["FILEBROWSER_TEST_BINARY"])
def newport():
 with socket.socket() as sock:
  sock.bind(("127.0.0.1",0));return sock.getsockname()[1]
internal=newport()
class Proxy(http.server.BaseHTTPRequestHandler):
 protocol_version="HTTP/1.1"
 def do_GET(self):
  client=http.client.HTTPConnection('127.0.0.1',internal,timeout=30)
  try:
   headers={k:v for k,v in self.headers.items() if k.lower() not in ("connection","transfer-encoding","proxy-connection")}
   body=self.rfile.read(int(self.headers.get("Content-Length","0")))
   client.request(self.command,self.path,body=body,headers=headers)
   res=client.getresponse();data=res.read();self.send_response(res.status)
   for k,v in res.getheaders():
    if k.lower() not in ("connection","transfer-encoding","content-length","date","server"): self.send_header(k,v)
   self.send_header("Content-Length",res.getheader("Content-Length",str(len(data))))
   self.send_header("Connection","close");self.end_headers(); self.wfile.write(data)
  finally: client.close()
 do_PATCH=do_POST=do_HEAD=do_OPTIONS=do_GET
 def log_message(self,*a):pass
with tempfile.TemporaryDirectory() as name, http.server.ThreadingHTTPServer(("127.0.0.1",0),Proxy) as proxy:
 tmp=Path(name);root=tmp/'files';root.mkdir()
 env={"HOME":str(tmp),"TMPDIR":str(tmp),"PATH":os.defpath}
 cmd=[binary,"--database",tmp/"data.db"]
 login={"username":"reader","password":secrets.token_urlsafe(24)}
 for args in [["config","init","--root",root,"--disableExec=true"],["users","add",login["username"],login["password"],"--perm.execute=false"]]:
  subprocess.run(cmd+args,check=True,capture_output=True,env=env,cwd=tmp)
 threading.Thread(target=proxy.serve_forever,daemon=True).start()
 port=proxy.server_port
 origin='http://127.0.0.1:'+str(port)
 prefix="/browser"
 headers={"Origin":origin,"Sec-Fetch-Site":"same-origin"}
 def call(method,path,body=None,expect=200,extra=None):
  client=http.client.HTTPConnection('127.0.0.1',port,timeout=30)
  try:
   client.request(method,prefix+path,body=body,headers={**headers,**(extra or {})})
   res=client.getresponse();b=res.read()
   assert res.status==expect,(method,expect,res.status)
   return res,b
  finally: client.close()
 with (tmp/'app.log').open('w') as log:
  server=subprocess.Popen(cmd+['--address','127.0.0.1','--port',str(internal),'--baseURL',prefix,'--tokenExpirationTime','1m'],env=env,cwd=tmp,stdout=log,stderr=log)
  try:
   for _ in range(100):
    if server.poll() is not None:raise RuntimeError((tmp/'app.log').read_text()[-250:])
    with socket.socket() as sock:
     if sock.connect_ex(('127.0.0.1',internal))==0:break
    time.sleep(.1)
   call("GET","/health")
   assert b"/browser/static/" in call("GET","/login")[1]
   token=call("POST","/api/login",json.dumps(login),extra={"Content-Type":"application/json"})[1].decode()
   headers['X-Auth']=token
   tus={'Tus-Resumable':'1.0.0'}
   assert 'creation' in call('OPTIONS','/api/tus/test.bin',expect=204)[0].getheader('Tus-Extension')
   payload=bytes(range(256))*4167
   location=call('POST','/api/tus/test.bin',b'',201,{**tus,'Upload-Length':str(len(payload))})[0].getheader('Location')
   assert location.startswith('/browser/api/uploads/')
   path=location.removeprefix(prefix)
   def patch(a,b):
    r,_=call('PATCH',path,payload[a:b],204,{**tus,'Upload-Offset':str(a),'Content-Type':'application/offset+octet-stream'})
    assert int(r.getheader("Upload-Offset"))==b
   patch(0,377);patch(377,614417)
   print("PASS prefixed origin, login, OPTIONS and 2 offsets via local proxy. Starting idle period.",flush=True)
   time.sleep(125)
   call("HEAD",path,expect=401,extra=tus)
   headers["X-Auth"]=call("POST","/api/renew",b"")[1].decode()
   assert int(call("HEAD",path,extra=tus)[0].getheader("Upload-Offset"))==614417
   patch(614417,len(payload))
   for _ in range(100):
    if json.loads(call("GET",path)[1])["status"]=="ready":break
    time.sleep(.1)
   r,_=call("HEAD","/api/raw/test.bin")
   etag=r.getheader("ETag");assert etag
   assert int(r.getheader("Content-Length"))==len(payload)
   r,b=call("GET","/api/raw/test.bin",expect=206,extra={"Range":"bytes=614417-","If-Range":etag})
   assert b==payload[614417:] and r.getheader("Content-Range")==f"bytes 614417-{len(payload)-1}/{len(payload)}"
   call("GET","/api/raw/test.bin",expect=416,extra={"Range":"bytes=2000000-"})
   assert call("GET","/api/raw/test.bin",extra={"Range":"bytes=377-","If-Range":'"obsolete"'})[1]==payload
   assert hashlib.sha256((root/"test.bin").read_bytes()).digest()==hashlib.sha256(payload).digest()
   print("PASS 125s idle, expired 60s access, session renewal, HEAD/PATCH, digest, 206/416 and stale If-Range")
  finally: server.terminate();server.wait(10);proxy.shutdown()
