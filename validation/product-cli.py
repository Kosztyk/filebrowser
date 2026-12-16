#!/usr/bin/env python3
"""CLI acceptance against a disposable native server; no external services."""
import argparse,base64,hashlib,importlib.util,json,os,secrets,socket,subprocess,tempfile,time,urllib.request,urllib.error,zipfile
from pathlib import Path
repo=Path(__file__).resolve().parents[1];binary=Path(os.environ['FILEBROWSER_TEST_BINARY']);tool=repo/'tools/filebrowser-transfer.py'
spec=importlib.util.spec_from_file_location('fbtransfer',tool);mod=importlib.util.module_from_spec(spec);spec.loader.exec_module(mod)
with tempfile.TemporaryDirectory(prefix='fb-cli-') as tmp:
 tmp=Path(tmp);root=tmp/'data';root.mkdir();(root/'scope').mkdir();(root/'scope/folder').mkdir();(root/'scope/folder/one.txt').write_text('one')
 db=tmp/'test.db';user,password='cli-test',secrets.token_urlsafe(24)
 for args in [['config','init','--root',str(root),'--disableExec=true'],['users','add',user,password,'--perm.admin=true','--perm.execute=false']]:subprocess.run([str(binary),'--database',str(db),*args],cwd=tmp,check=True,capture_output=True)
 with socket.socket() as sock:sock.bind(('127.0.0.1',0));port=sock.getsockname()[1]
 base=f'http://127.0.0.1:{port}';jwt=None
 def api(path,method='GET',body=None,headers=None):
  req=urllib.request.Request(base+'/api/'+path,method=method,data=None if body is None else json.dumps(body).encode(),headers={'X-Auth':jwt or '','Content-Type':'application/json',**(headers or {})})
  with urllib.request.urlopen(req) as r:
   raw=r.read();return json.loads(raw) if raw else None
 with (tmp/'server.log').open('w') as log:
  server=subprocess.Popen([str(binary),'--database',str(db),'--address','127.0.0.1','--port',str(port)],cwd=tmp,stdout=log,stderr=subprocess.STDOUT)
  try:
   for _ in range(100):
    try:urllib.request.urlopen(base+'/health',timeout=1);break
    except OSError:time.sleep(.1)
   with urllib.request.urlopen(urllib.request.Request(base+'/api/login',data=json.dumps({'username':user,'password':password}).encode(),headers={'Content-Type':'application/json'})) as r:jwt=r.read().decode()
   cred=api('tokens','POST',{'name':'CLI test','path':'/scope','scopes':['read','upload','write','delete','jobs'],'requestsMinute':240});os.environ['FB_API_TOKEN']=cred['token']
   state=tmp/'state.json';args=argparse.Namespace(server=base,token_file=None,state=str(state),allow_http=False,timeout=20,chunk_size=1024*1024,overwrite=False)
   def cli(*argv,ok=True,localstate=state):
    r=subprocess.run(['python3',str(tool),'--server',base,'--state',str(localstate),'--chunk-size','1048576',*map(str,argv)],capture_output=True,text=True,timeout=90)
    if ok and r.returncode:raise AssertionError(r.stderr)
    if not ok and not r.returncode:raise AssertionError('Expected command failure')
    return r
   source=tmp/'large.bin';source.write_bytes(os.urandom(12*1024*1024));client=mod.Client(args);original=client.request;interrupted=False
   def interrupt(method,path,*a,**kw):
    global interrupted
    r=original(method,path,*a,**kw)
    if method=='PATCH' and not interrupted:
     interrupted=True;r.close();raise KeyboardInterrupt
    return r
   client.request=interrupt
   try:client.upload(source,'/scope/large.bin')
   except KeyboardInterrupt:client.save()
   saved=json.loads(state.read_text());row=next(iter(saved['items'].values()));info=api('uploads/'+row['id']);assert info['offset']==1024*1024
   cli('upload',source,'/scope/large.bin');assert (root/'scope/large.bin').read_bytes()==source.read_bytes();assert state.stat().st_mode&0o077==0
   # Resume a durable local partial with matching server validator.
   client=mod.Client(args);target=tmp/'download.bin';path='/api/raw/scope/large.bin'
   with client.request('HEAD',path) as h:validator=h.headers.get('ETag') or h.headers.get('Last-Modified')
   target.with_name(target.name+'.fb-part').write_bytes(source.read_bytes()[:1234567]);client.item('download',path,str(target)).update(validator=validator);client.save()
   cli('download','/scope/large.bin',target,'--sha256',hashlib.sha256(source.read_bytes()).hexdigest());assert target.read_bytes()==source.read_bytes()
   cli('folder','/scope/folder',tmp/'folder.zip');assert zipfile.ZipFile(tmp/'folder.zip').testzip() is None
   print('PASS CLI interrupted acknowledged PATCH, prefix recovery, native publication, private state, partial ranged download/hash and prepared folder')
   # Ready response lost before the CLI records its id; creation retry stays idempotent.
   text=tmp/'text.txt';text.write_text('one');cli('upload',text,'/scope/text.txt');saved=json.loads(state.read_text());row=next(v for v in saved['items'].values() if v.get('destination')=='/scope/text.txt');row.pop('id');row['creating']=True;state.write_text(json.dumps(saved));cli('upload',text,'/scope/text.txt');assert len([v for v in api('uploads') if v['path']=='/scope/text.txt'])==1
   text.write_text('replacement');cli('upload',text,'/scope/text.txt','--conflict','replace',localstate=tmp/'replace.json');assert (root/'scope/text.txt').read_text()=='replacement'
   cli('upload',text,'/scope/text.txt','--conflict','keep-both',localstate=tmp/'keep.json');assert (root/'scope/text (1).txt').exists()
   missing=tmp/'missing.txt';manifest=tmp/'batch.json';manifest.write_text(json.dumps([{'source':str(text),'destination':'/scope/batch-ready.txt'},{'source':str(missing),'destination':'/scope/batch-failed.txt'}]));batchstate=tmp/'batch-state.json';cli('batch',manifest,ok=False,localstate=batchstate);readyid=next(v['id'] for v in json.loads(batchstate.read_text())['items'].values() if v.get('status')=='ready');missing.write_text('recovered');cli('batch',manifest,'--retry-failed',localstate=batchstate);assert next(v['id'] for v in json.loads(batchstate.read_text())['items'].values() if v.get('destination')=='/scope/batch-ready.txt')==readyid
   print('PASS CLI lost creation response idempotency, replace/keep-both and failed-only batch retry')
   cli('download','/outside.txt',tmp/'outside',ok=False);api('tokens/'+cred['credential']['id'],'DELETE');cli('jobs',ok=False)
   print('PASS CLI folder boundary and revoked credentials')
  except Exception:
   print((tmp/'server.log').read_text()[-8000:]);raise
  finally:
   server.terminate()
   try:server.wait(10)
   except subprocess.TimeoutExpired:server.kill();server.wait()
