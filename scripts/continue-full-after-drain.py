#!/usr/bin/env python3
"""Resume the reviewed round after its active batches finish; no collectors."""
import collections,json,os,signal,subprocess,sys,time,urllib.request
from pathlib import Path
sys.path.insert(0,str(Path(__file__).parent))
from agent_regression import Client
origin='http://127.0.0.1:2611';round_id='replay_f2973aad4da55cb7fe38208bc45df82f';old_pid=654133
root=Path('../.build/backend-flash-full-20261115').resolve()
manifest=json.loads((root/'replay/committed.private.json').read_text());ids=manifest['batch_ids']
if manifest['round_id']!=round_id or len(ids)!=25:raise SystemExit('manifest mismatch')
c=Client(origin);c.login(os.environ['BOOTSTRAP_ADMIN_USERNAME'],os.environ['BOOTSTRAP_ADMIN_PASSWORD'])
def get(path):
 s,d,_=c.request('/api/v1'+path)
 if s!=200:raise RuntimeError('backend read HTTP '+str(s))
 return d
def post(path,body):
 headers={'Origin':origin,'Content-Type':'application/json'}
 for cookie in c.jar:
  if cookie.name=='academic_csrf':headers['X-CSRF-Token']=cookie.value
 req=urllib.request.Request(origin+'/api/v1'+path,data=json.dumps(body).encode(),headers=headers,method='POST')
 with c.opener.open(req,timeout=20)as r:return json.load(r)
last=None;started=time.monotonic()
while True:
 batches=[get('/control/batches/'+x)['batch']for x in ids]
 counts=dict(collections.Counter(v['status']for v in batches))
 if counts!=last:print('Drain progress:',counts,flush=True);last=counts
 if counts.get('queued',0):raise RuntimeError('unexpected queued batches during drain; review before reload')
 if not counts.get('running',0):break
 if time.monotonic()-started>6*3600:raise RuntimeError('drain deadline reached; queue retained pending for review')
 time.sleep(20)
proc=Path('/proc')/str(old_pid)
if proc.exists():
 argv=[x.decode()for x in(proc/'cmdline').read_bytes().split(b'\0')if x]
 if not argv or argv[0]!='../.build/backend-flash-full-20261115/control-run' or round_id not in argv:raise RuntimeError('old runner identity mismatch')
 os.kill(old_pid,signal.SIGTERM)
 deadline=time.monotonic()+30
 while (proc/'cmdline').exists():
  try:remaining=(proc/'cmdline').read_bytes()
  except FileNotFoundError:break
  if not remaining:break
  if time.monotonic()>deadline:raise RuntimeError('idle runner did not exit; no new execution started')
  time.sleep(.5)
receipts={}
# Only retry a failed Trigger batch with no business child execution.
trigger_failed='876d8d9959fc5d001d728cc82b4a217a'
failed=get('/control/batches/'+trigger_failed)
if failed['batch']['status']=='failed' and failed['batch']['stage']=='trigger':
 if any(v.get('parent_run_id')or v.get('workflow_id')for v in failed['runs']):raise RuntimeError('Trigger retry contains business execution; review required')
 receipts['trigger_retry']=post('/control/batches/'+trigger_failed+'/retry',{})
receipts['activate_pending']=post('/control/start',{'round_id':round_id})
p=root/'resume-activation.json';p.write_text(json.dumps({'round_id':round_id,'at':time.time(),**receipts},indent=2));p.chmod(0o600)
print('Resuming repaired runner:',receipts,flush=True)
binary=root/'control-run-repaired';output=root/'execution-repaired'
if not binary.is_file()or output.exists():raise RuntimeError('reviewed binary missing or output already exists')
child=subprocess.Popen([str(binary),'--execute','--round',round_id,'--output-dir',str(output),'--trace'])
try:code=child.wait()
except BaseException:
 child.send_signal(signal.SIGTERM);child.wait();raise
print('Repaired runner finished with exit',code,flush=True)
raise SystemExit(code)
