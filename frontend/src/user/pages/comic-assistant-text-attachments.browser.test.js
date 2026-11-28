import test from 'node:test';
import {createServer} from 'node:http';
import assert from 'node:assert/strict';
import {existsSync,mkdtempSync,writeFileSync,mkdirSync} from 'node:fs';
import path from 'node:path';
import {fileURLToPath,pathToFileURL} from 'node:url';
import {spawn,spawnSync} from 'node:child_process';
import {build} from 'esbuild';
const here=path.dirname(fileURLToPath(import.meta.url));
const browser=['C:/Program Files/Google/Chrome/Application/chrome.exe','C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe'].find(existsSync);
const delay=ms=>new Promise(resolve=>setTimeout(resolve,ms));
const qaPageLoadTimeoutMs=60000;
async function realChromeDOM(targetURL,dir){
 const profile=path.resolve(dir,'profile');
 assert.equal(path.dirname(profile),path.resolve(dir)); // only this run's owned profile may be removed
 const chromeProcess=spawn(browser,['--headless=new','--no-first-run','--disable-background-networking','--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1','--no-proxy-server','--remote-debugging-port=0','--user-data-dir='+profile,'about:blank'],{windowsHide:true,stdio:['ignore','ignore','pipe']});
 const lifecycle={pid:chromeProcess.pid,profile,launchedAt:Date.now(),events:[],cleanupAttempts:[]};
 const exited=new Promise(resolve=>chromeProcess.once('exit',(code,signal)=>{lifecycle.exit={wall:Date.now(),code,signal};resolve()}));
 const waitForOwnExit=async ms=>{if(lifecycle.exit)return true;let timer;try{return await Promise.race([exited.then(()=>true),new Promise(resolve=>{timer=setTimeout(()=>resolve(false),ms)})])}finally{clearTimeout(timer)}};
 let socket,send,session,dom='',nextID=0;const pending=new Map(),events=new Map(),browserEvents=[];let clearLoadPoll=()=>{},businessFailure;
 try {
  const endpoint=await new Promise((resolve,reject)=>{let output='';const timer=setTimeout(()=>reject(Error('Chrome startup timeout')),15000);chromeProcess.once('error',e=>{clearTimeout(timer);reject(e)});chromeProcess.once('exit',()=>{clearTimeout(timer);reject(Error('Own Chrome exited during startup'))});chromeProcess.stderr.on('data',chunk=>{output+=chunk.toString();const match=output.match(/DevTools listening on (ws:\/\/[^\s]+)/);if(match){clearTimeout(timer);resolve(match[1])}})});
  socket=new WebSocket(endpoint);
  await new Promise((resolve,reject)=>{const timer=setTimeout(()=>reject(Error('Own Chrome CDP connection timeout')),15000);socket.addEventListener('open',()=>{clearTimeout(timer);resolve()},{once:true});socket.addEventListener('error',()=>{clearTimeout(timer);reject(Error('Own Chrome CDP connection failed'))},{once:true})});
  socket.addEventListener('message',event=>{const data=JSON.parse(event.data);if(!data.id&&(data.method?.startsWith('Page.')||data.method==='Runtime.exceptionThrown'))browserEvents.push({method:data.method,...(data.method==='Page.frameNavigated'?{url:data.params.frame.url}:{}),...(data.method==='Page.lifecycleEvent'?{name:data.params.name}:{}),...(data.method==='Runtime.exceptionThrown'?{text:data.params.exceptionDetails.text}:{})});if(data.id){const call=pending.get(data.id);if(call){pending.delete(data.id);clearTimeout(call.timer);data.error?call.reject(Error(data.error.message)):call.resolve(data.result)}}else{const key=(data.sessionId||'')+':'+data.method;const waiting=events.get(key);if(waiting){events.delete(key);clearTimeout(waiting.timer);waiting.resolve()}}});
  send=(method,params={},sessionId,callTimeout=25000)=>new Promise((resolve,reject)=>{const id=++nextID;const timer=setTimeout(()=>{pending.delete(id);reject(Error('CDP timed out: '+method))},callTimeout);pending.set(id,{resolve,reject,timer});socket.send(JSON.stringify({id,method,params,...(sessionId?{sessionId}:{})}))});
  const target=await send('Target.createTarget',{url:'about:blank'});session=(await send('Target.attachToTarget',{targetId:target.targetId,flatten:true})).sessionId;
  await send('Page.enable',{},session);await send('Page.setLifecycleEventsEnabled',{enabled:true},session);await send('Runtime.enable',{},session);await send('Page.bringToFront',{},session);
  let startLoadPoll;const loadDeadline=Date.now()+qaPageLoadTimeoutMs;
  const loaded=new Promise((resolve,reject)=>{let done=false,pollTimer;const timer=setTimeout(()=>finish(Error('QA HTML load timeout')),qaPageLoadTimeoutMs);
   const finish=error=>{if(done)return;done=true;clearTimeout(timer);clearTimeout(pollTimer);error?reject(error):resolve()};
   clearLoadPoll=()=>{done=true;clearTimeout(timer);clearTimeout(pollTimer)};
   startLoadPoll=()=>{const poll=async()=>{if(done)return;const remaining=loadDeadline-Date.now();if(remaining<=0){finish(Error('QA HTML load timeout'));return;}try{const result=await send('Runtime.evaluate',{expression:'({href:location.href,readyState:document.readyState})',returnByValue:true},session,remaining);browserEvents.push({method:'QA.realReadinessPoll',wall:Date.now(),state:result.result.value});if(done)return;if(Date.now()>loadDeadline){finish(Error('QA HTML load timeout'));return;}if(result.result.value?.href===targetURL&&result.result.value.readyState==='complete')finish();else pollTimer=setTimeout(poll,100)}catch(error){finish(error)}};void poll()};
  });loaded.catch(()=>{});
  const navigation=send('Page.navigate',{url:targetURL},session,Math.max(1,loadDeadline-Date.now())).then(result=>{if(Date.now()>loadDeadline)throw Error('QA HTML navigation exceeded load deadline');return result});
  startLoadPoll();await Promise.all([navigation,loaded]);if(Date.now()>loadDeadline)throw Error('QA HTML load timeout');
  await send('Runtime.evaluate',{expression:`new Promise(resolve=>{let n=0;const poll=()=>{if(document.body?.dataset.result||document.body?.dataset.error||++n>800){resolve(document.body?.dataset.result||document.body?.dataset.error||'timeout');return}setTimeout(poll,25)};poll()})`,awaitPromise:true,returnByValue:true},session);
  writeFileSync(path.join(dir,'phase-dom.json'),(await send('Runtime.evaluate',{expression:'JSON.stringify(window.__qaStages||[])',returnByValue:true},session)).result.value);
  dom=(await send('Runtime.evaluate',{expression:'document.documentElement.outerHTML',returnByValue:true},session)).result.value;
  writeFileSync(path.join(dir,'dom.html'),dom);
  await send('Runtime.evaluate',{expression:`document.querySelector('pre')?.scrollIntoView({block:'center'})`},session);
  writeFileSync(path.join(dir,'screenshot.png'),Buffer.from((await send('Page.captureScreenshot',{format:'png'},session)).data,'base64'));
  return dom;
 }catch(error){
  if(send&&session){try{const state=await send('Runtime.evaluate',{expression:'JSON.stringify({url:location.href,readyState:document.readyState,visibility:document.visibilityState,stage:document.body?.dataset.stage,rootChildren:document.getElementById("root")?.childElementCount})',returnByValue:true},session);writeFileSync(path.join(dir,'failed-browser-state.json'),JSON.stringify({error:error.message,events:browserEvents,state:JSON.parse(state.result.value)},null,2))}catch{}}
  if(send&&session){try{dom=(await send('Runtime.evaluate',{expression:'document.documentElement.outerHTML',returnByValue:true},session)).result.value}catch{}}
  if(send&&session){try{writeFileSync(path.join(dir,'failed-screenshot.png'),Buffer.from((await send('Page.captureScreenshot',{format:'png'},session)).data,'base64'))}catch{}}
  writeFileSync(path.join(dir,'failed-dom.html'),dom);businessFailure=Error(dom.match(/data-error="([^"]*)"/)?.[1]||error.message);throw businessFailure;
 }finally{
  clearLoadPoll();
  // Persist the actual page outcome before teardown can replace the return value.
  if(dom)writeFileSync(path.join(dir,'final-dom-before-teardown.html'),dom);
  const observedFailure=businessFailure||(dom.match(/data-error="([^"]*)"/)?.[1]?Error(dom.match(/data-error="([^"]*)"/)[1]):null);
  writeFileSync(path.join(dir,'business-result-before-teardown.json'),JSON.stringify({pid:chromeProcess.pid,wall:Date.now(),result:dom.includes('data-result="passed"')?'passed':dom.includes('data-error=')?'failed':'not_completed',error:observedFailure?.message||null,screenshot:existsSync(path.join(dir,'screenshot.png'))?'screenshot.png':existsSync(path.join(dir,'failed-screenshot.png'))?'failed-screenshot.png':null},null,2));
  lifecycle.events.push({event:'close-request',wall:Date.now()});
  if(socket?.readyState===1&&send){try{await send('Browser.close');lifecycle.events.push({event:'close-replied',wall:Date.now()})}catch(error){lifecycle.events.push({event:'close-error',wall:Date.now(),error:error.message})}}
  socket?.close();for(const call of pending.values()){clearTimeout(call.timer);call.reject(Error('Own Chrome closed'))}pending.clear();for(const event of events.values())clearTimeout(event.timer);events.clear();
  if(!await waitForOwnExit(2000)){lifecycle.events.push({event:'kill-own-launched-pid',pid:chromeProcess.pid,wall:Date.now(),requested:chromeProcess.kill()});await waitForOwnExit(2000)}
  assert.equal(path.dirname(profile),path.resolve(dir)); // Only this exact newly created profile; never a process-name or archive-wide cleanup.
  const cleanupDeadline=Date.now()+10000;let cleanupFailure;
  while(true){const removal=spawnSync('powershell.exe',['-NoProfile','-NonInteractive','-Command','Remove-Item -LiteralPath $env:YZCM_TEST_PROFILE -Recurse -Force -ErrorAction Stop'],{windowsHide:true,encoding:'utf8',env:{...process.env,YZCM_TEST_PROFILE:profile}});if(removal.status===0&&!existsSync(profile)){lifecycle.cleanupAttempts.push({wall:Date.now(),result:'removed'});break;}lifecycle.cleanupAttempts.push({wall:Date.now(),result:'error',status:removal.status,error:(removal.stderr||removal.error?.message||'profile still exists').trim()});const remaining=cleanupDeadline-Date.now();if(remaining<=0){cleanupFailure=Error('Own Chrome profile cleanup failed: '+(removal.stderr||removal.error?.message||'profile still exists').trim());break;}await delay(Math.min(100,remaining))}
  lifecycle.cleanup={complete:!existsSync(profile),deadline:cleanupDeadline,finishedAt:Date.now()};writeFileSync(path.join(dir,'chrome-lifecycle-and-cleanup.json'),JSON.stringify(lifecycle,null,2));
  if(cleanupFailure)throw observedFailure?new AggregateError([observedFailure,cleanupFailure],'QA business failure and own profile cleanup failure'):cleanupFailure;
 }
}
async function run(scenario){
 const contents=common+scenario+`})().then(()=>document.body.dataset.result='passed').catch(e=>document.body.dataset.error=e.message+' at '+document.body.dataset.stage);`;
 const bundle=await build({stdin:{resolveDir:here,loader:'jsx',contents},bundle:true,jsx:'automatic',write:false,format:'iife',platform:'browser',minify:true,loader:{'.css':'empty'}});
 const archive=path.resolve(here,'../../../../_local-archive-20261028/luoshui-parity-20261126/shot-reference-browser');mkdirSync(archive,{recursive:true});const dir=mkdtempSync(path.join(archive,'run-'));writeFileSync(path.join(dir,'app.js'),bundle.outputFiles[0].text);const html=path.join(dir,'index.html');writeFileSync(html,'<meta charset="utf-8"><div id="root"></div><script src="app.js"></script>');
 const page='<meta charset="utf-8"><div id="root"></div><script src="app.js"></script>';
 const server=createServer((req,res)=>{if(!['/index.html','/app.js'].includes(req.url)){res.writeHead(404);res.end();return;}const script=req.url==='/app.js';res.writeHead(200,{'Content-Type':script?'text/javascript; charset=utf-8':'text/html; charset=utf-8','Cache-Control':'no-store'});res.end(script?bundle.outputFiles[0].text:page);});
 try{await new Promise((resolve,reject)=>{server.once('error',reject);server.listen(0,'127.0.0.1',resolve)});const address=server.address();const dom=await realChromeDOM(`http://127.0.0.1:${address.port}/index.html`,dir);
 writeFileSync(path.join(dir,'dom.html'),dom);assert.ok(dom.includes('data-result="passed"'),dom.match(/data-error="([^"]*)"/)?.[1]||dom.slice(-800));
 }finally{server.closeAllConnections();await new Promise(resolve=>server.close(resolve));}
}
const common=`import React from 'react';import {createRoot} from 'react-dom/client';import Picker from './ComicAssistantTextAttachmentPicker.jsx';import {useComicAssistantSessions} from './useComicAssistantSessions.js';import {setToken,setVerifiedImpersonation} from '../../shared/api/client.js';
 setToken('fixture');setVerifiedImpersonation({actorUsername:'alice',username:'alice',impersonationId:'none'});
 const tick=()=>new Promise(r=>setTimeout(r,30));const wait=async(f,stage)=>{document.body.dataset.stage=stage;for(let i=0;i<120;i++){if(f()){(window.__qaStages||=[]).push({stage,html:document.body.innerHTML});return;}await tick()}throw Error('wait '+stage+' '+document.body.textContent.slice(-500))};const check=(ok,msg)=>{if(!ok)throw Error(msg)};
 const modal=()=>[...document.querySelectorAll('.comic-assistant-text-attachment-modal')].find(e=>getComputedStyle(e.closest('.ant-modal-wrap')).display!=='none'&&getComputedStyle(e).visibility!=='hidden'&&!e.classList.contains('ant-zoom-enter-prepare')&&!e.classList.contains('ant-zoom-leave'));
 const btn=(text,inside=true)=>[...(inside?modal()||document.createElement('div'):document).querySelectorAll('button')].find(b=>b.textContent.replaceAll(' ','').includes(text.replaceAll(' ','')));const click=(text,inside=true)=>{const b=btn(text,inside);check(b&&!b.disabled,'button '+text);b.click()};
 const reply=(data,status=200)=>new Response(JSON.stringify(data),{status,headers:{'Content-Type':'application/json'}});
 let calls=[],items=[],holdUpload=false,holdPreview=false,finishUpload,finishPreview,uploadAvailable=true;
 const snapshot={kind:'attachment_text',id:'a',name:'稿.md',revision:1,digest:'a'.repeat(64),bytes:90,text:'# 首段\\n\\n<script>window.INJECTED=true</script>\\n\\n末段',attachment:{content_version:1}};
 const ready={id:'a',filename:'稿.md',status:'ready',state_revision:2,content_version:1,can_reference:true,can_retry:false,selector:{kind:'attachment_text',id:'a',expected_revision:1,expected_digest:snapshot.digest}};
 window.fetch=async(input,opts={})=>{const url=String(input);if(url.endsWith('/api/client-errors'))return reply({});calls.push({url,body:opts.body,method:opts.method});
 if(url.includes('/availability?'))return reply({configured:true,privacy_state:uploadAvailable?'private':'unknown',upload_available:uploadAvailable,prepare_allowed:true,reason_code:uploadAvailable?'':'privacy_unknown'});
 if(url.endsWith('/storage/check')){uploadAvailable=true;return reply({privacy_state:'private'})}
 if(url.endsWith('/references/resolve')){if(holdPreview)return new Promise(r=>finishPreview=()=>r(reply({references:[snapshot]})));return reply({references:[snapshot]})}
 if(opts.body instanceof FormData){check([...opts.body.keys()].every(k=>['session_id','request_key','file','expected_state_revision'].includes(k)),'extra multipart');const data={attachment:holdUpload?{...ready,status:'preparing',can_reference:false,can_retry:true,selector:undefined}:ready};items=[data.attachment];if(holdUpload)return new Promise(r=>finishUpload=()=>r(reply(data,202)));return reply(data)}
 if(url.includes('/a?'))return reply({attachment:ready,reference:snapshot});
 if(url.includes('/content?'))return new Response('original');return reply({attachments:items,has_more:false,next_offset:items.length});};
 function Harness({session='one'}){const [refs,setRefs]=React.useState([]);window.refs=refs;window.setRefs=setRefs;return <Picker projectId='p' sessionId={session} references={refs} onChange={setRefs}/>};const root=createRoot(document.getElementById('root'));const render=session=>root.render(<Harness key={session} session={session}/>);
 const open=async()=>{await wait(()=>!modal(),'previous closed');click('上传TXT / MD',false);await wait(()=>modal()&&btn('刷新列表')&&!btn('刷新列表').disabled,'opened directory')};
 const select=async()=>{const input=modal().querySelector('input[type=file]'),dt=new DataTransfer();dt.items.add(new File(['# 首段\\n\\n末段'],'稿.md',{type:'text/markdown'}));Object.defineProperty(input,'files',{value:dt.files,configurable:true});input.dispatchEvent(new Event('change',{bubbles:true}));await tick()};
 (async()=>{render('one');await wait(()=>btn('上传TXT / MD',false),'initial');`;

test('TXT/MD资料准备、纯文本预览才可应用、关闭重开稳定key与未知意图重试',{skip:!browser},()=>run(`
 await open();await select();holdUpload=true;click('准备文件');await wait(()=>finishUpload,'pending upload');const first=calls.find(c=>c.body instanceof FormData).body.get('request_key');click('关闭');await wait(()=>!modal(),'closed pending');holdUpload=false;await open();check(btn('使用此文件').disabled,'reopened applied unready');finishUpload();await tick();check(btn('使用此文件').disabled,'late upload fake ready');click('刷新列表');await tick();await wait(()=>modal().textContent.includes('准备中')&&btn('重试同一次准备')&&!btn('重试同一次准备').disabled,'unknown listed');click('重试同一次准备');await wait(()=>modal().textContent.includes('已就绪'),'explicit retry ready');check(calls.filter(c=>c.body instanceof FormData).every(c=>c.body.get('request_key')===first),'same intent new key');check(btn('使用此文件').disabled,'no preview applied');click('预览文字');await wait(()=>!btn('使用此文件').disabled,'preview');check(modal().querySelector('pre').textContent.includes('末段'),'last paragraph missing');check(modal().querySelector('pre').textContent.includes('<script>'),'HTML interpreted');check(!window.INJECTED,'script executed');click('使用此文件');await wait(()=>refs.length===1&&!modal(),'applied');check(refs[0].text.includes('首段'),'snapshot missing');
`));
test('未决预览关闭重开失效，切会话和确认身份变化丢弃旧请求/凭据',{skip:!browser},()=>run(`
 items=[ready];await open();holdPreview=true;click('预览文字');await wait(()=>finishPreview,'pending preview');click('关闭');await wait(()=>!modal(),'closed preview');holdPreview=false;await open();finishPreview();await tick();check(btn('使用此文件').disabled,'late preview restored');await select();holdUpload=true;click('准备文件');await wait(()=>finishUpload,'upload before session switch');render('two');await wait(()=>!modal(),'session switched');finishUpload();holdUpload=false;await open();check(!modal().textContent.includes('已选择文件'),'file crossed session');
 click('重新上传为新附件');await wait(()=>btn('确认创建新附件',false),'confirm after session unknown');click('确认创建新附件',false);await tick();await select();holdUpload=true;click('准备文件');await wait(()=>finishUpload,'upload before identity switch');setToken('fixture-bob');setVerifiedImpersonation({actorUsername:'bob',username:'bob',impersonationId:'other'});await wait(()=>!modal(),'identity invalidated');finishUpload();holdUpload=false;await open();check(!modal().textContent.includes('已选择文件'),'file/key crossed identity');check(btn('使用此文件').disabled,'identity late ready applied');check(modal().textContent.includes('重试凭据不在当前页面'),'unknown refresh missing diagnosis');
`));
test('隐私未确认不能上传；明确检查后可准备，换文件作废预览',{skip:!browser},()=>run(`
 uploadAvailable=false;items=[ready];await open();await select();check(btn('准备文件').disabled,'privacy unknown upload enabled');click('核验私有存储');await wait(()=>btn('准备文件')&&!btn('准备文件').disabled,'privacy checked');click('预览文字');await wait(()=>!btn('使用此文件').disabled,'ready preview');await select();check(btn('使用此文件').disabled,'file change kept preview');
`));

test('会话Hook切换身份清除文字和文件草稿，旧聊天回包不能写入新身份',{skip:!browser},()=>run(`
 let finishChat;window.fetch=async(input,opts={})=>{const url=String(input);if(opts.method==='POST')return new Promise(r=>finishChat=()=>r(reply({state:{revision:2,messages:[{role:'assistant',content:'OLD_ACCOUNT_REPLY'}]}})));if(url.endsWith('/sessions'))return reply({sessions:[{id:'default',active:true}]});return reply({state:{revision:1,messages:[],proposals:[]}})};
 function Sessions(){const v=useComicAssistantSessions('p');window.v=v;return <div>{v.current.state?.messages?.map(m=>m.content).join('')}</div>};root.render(<Sessions/>);await wait(()=>window.v&&!v.current.loading,'hook ready');v.setText('private draft');v.setReferences([snapshot]);await tick();v.write('chat',{message:'private draft'});await wait(()=>finishChat,'old chat pending');setToken('bob');setVerifiedImpersonation({actorUsername:'bob',username:'bob',impersonationId:'none'});await wait(()=>!v.current.text&&!v.current.references?.length&&!v.current.busy,'new identity clear');finishChat();await tick();check(!document.body.textContent.includes('OLD_ACCOUNT_REPLY'),'old chat entered new identity');
`));

test('重选相同原件保留未知key不重传，明确新附件确认后才允许新key',{skip:!browser},()=>run(`
 await open();await select();holdUpload=true;click('准备文件');await wait(()=>finishUpload,'first unknown');click('关闭');await wait(()=>!modal(),'close unknown');holdUpload=false;await open();finishUpload();await tick();const first=calls.find(c=>c.body instanceof FormData).body.get('request_key'),before=calls.filter(c=>c.body instanceof FormData).length;await select();check(modal().textContent.includes('已有准备记录'),'same file silently replaced');check(calls.filter(c=>c.body instanceof FormData).length===before,'reselect sent another upload');click('重试同一次准备');await wait(()=>modal().textContent.includes('已就绪'),'same key retry');check(calls.filter(c=>c.body instanceof FormData).at(-1).body.get('request_key')===first,'retry key replaced');click('重新上传为新附件');await wait(()=>btn('确认创建新附件',false),'new attachment confirmation');click('确认创建新附件',false);await wait(()=>!modal().textContent.includes('已选择文件'),'explicit reset');await select();click('准备文件');await wait(()=>calls.filter(c=>c.body instanceof FormData).length===before+2,'new explicit prepare');check(calls.filter(c=>c.body instanceof FormData).at(-1).body.get('request_key')!==first,'new attachment reused old key');
`));

test('超过100条目录分页保留真ID，失效预览不能应用，范围证据保留及同源下载',{skip:!browser},()=>run(`
 let stale=true,downloaded=false;const range={kind:'storyboard',id:'board',shot_ids:['shot-real'],revision:2,digest:'r'.repeat(64),board_evidence:{id:'board',revision:2,digest:'f'.repeat(64)},shot_rows:[{id:'shot-real',seq:1,position:0}]};setRefs([range]);await tick();
 window.fetch=async(input,opts={})=>{const url=String(input);if(url.includes('/availability?'))return reply({configured:true,privacy_state:'private',upload_available:true,prepare_allowed:true});if(url.endsWith('/references/resolve')){if(stale)return reply({code:'stale',error:'文件来源已变化，请重新预览'},409);return reply({references:[{...range,board_evidence:undefined,shot_rows:undefined},{...snapshot,id:'tail'}]})};if(url.includes('/tail/content?')){downloaded=true;return new Response('original')};if(url.includes('/tail?'))return reply({attachment:{...ready,id:'tail'},reference:{...snapshot,id:'tail'}});const start=Number(new URL(url,'http://fixture').searchParams.get('offset')||0);return reply({attachments:start?[{...ready,id:'tail',filename:'最后一份.md'}]:Array.from({length:100},(_,i)=>({...ready,id:'item'+i,filename:'资料'+i+'.txt'})),has_more:!start,next_offset:start?101:100})};
 await open();check(modal().querySelectorAll('b').length===100,'first page wrong');click('下一页文件');await wait(()=>modal().textContent.includes('最后一份.md')&&!btn('刷新列表').disabled,'second page ready');const tail=()=>[...modal().querySelectorAll('b')].find(b=>b.textContent==='最后一份.md').closest('div[style*="border-bottom"]');
 tail().querySelector('button').click();await wait(()=>modal().textContent.includes('文件来源已变化'),'stale refused');check(btn('使用此文件').disabled,'stale applied');stale=false;tail().querySelector('button').click();await wait(()=>!btn('使用此文件').disabled,'fresh explicit preview');tail().querySelectorAll('button')[1].click();await tick();await wait(()=>downloaded&&!btn('刷新列表').disabled,'downloaded same origin');check(btn('使用此文件').disabled,'download retained stale preview');tail().querySelector('button').click();await wait(()=>!btn('使用此文件').disabled,'preview after download');click('使用此文件');await wait(()=>refs.length===2&&!modal(),'range and file applied');check(refs[0].board_evidence.digest==='f'.repeat(64)&&refs[0].shot_rows[0].id==='shot-real','file preview lost full board evidence');check(refs[1].id==='tail','paged file ID wrong');await open();click('下一页文件');await wait(()=>modal().textContent.includes('最后一份.md')&&!btn('刷新列表').disabled,'reopened second page');tail().querySelector('button').click();await wait(()=>!btn('使用此文件').disabled,'final screenshot preview');
`));

test('实际作品助手只读/无生成权限仍可准备资料，发送权限保持关闭',{skip:!browser},()=>run(`
 const original=window.fetch;window.fetch=async(input,opts={})=>{const url=String(input);if(url.endsWith('/assistant/sessions'))return reply({sessions:[{id:'default',mode:'readonly',active:true}]});if(url.endsWith('/assistant/chat')&&!opts.method)return reply({state:{revision:1,messages:[],proposals:[]}});return original(input,opts)};
 const {ComicAssistantPanel}=await import('./ComicScreenplayAuthoringPanels.jsx');root.render(<ComicAssistantPanel projectId='p' readOnly canGenerate={false}/>);await wait(()=>btn('发送',false)&&btn('上传TXT / MD',false)&&!btn('上传TXT / MD',false).disabled,'actual panel ready');check(btn('发送',false).disabled,'send gate bypass');await open();await select();check(!btn('准备文件').disabled,'read only blocked preparation');check(!calls.some(c=>c.url.endsWith('/chat')&&c.method==='POST'),'preparation called model');
`));

test('实际Panel换身份关闭旧账号未保存的会话标题表单',{skip:!browser},()=>run(`
 window.fetch=async(input,opts={})=>String(input).endsWith('/assistant/sessions')?reply({sessions:[{id:'default',active:true}]}):reply({state:{revision:1,messages:[],proposals:[]}});
 const {ComicAssistantPanel}=await import('./ComicScreenplayAuthoringPanels.jsx');root.render(<ComicAssistantPanel projectId='p' canGenerate={false}/>);await wait(()=>btn('新建会话',false),'panel controls');click('新建会话',false);await wait(()=>document.querySelector('input[aria-label="会话名称"]'),'new session form');const field=document.querySelector('input[aria-label="会话名称"]');Object.getOwnPropertyDescriptor(HTMLInputElement.prototype,'value').set.call(field,'OLD_PRIVATE_SESSION_TITLE');field.dispatchEvent(new Event('input',{bubbles:true}));await tick();check(field.value==='OLD_PRIVATE_SESSION_TITLE','form fixture');setToken('bob');setVerifiedImpersonation({actorUsername:'bob',username:'bob',impersonationId:'none'});await wait(()=>!document.querySelector('input[aria-label="会话名称"]'),'old form closed');click('新建会话',false);await wait(()=>document.querySelector('input[aria-label="会话名称"]'),'new identity form');check(document.querySelector('input[aria-label="会话名称"]').value==='','old title crossed identity');
`));

test('同一JS任务换身份立即点旧准备按钮不发送原账号文件，新身份仍可准备',{skip:!browser},()=>run(`
 await open();await select();const before=calls.filter(c=>c.body instanceof FormData).length;setToken('bob-immediate');setVerifiedImpersonation({actorUsername:'bob',username:'bob',impersonationId:'none'});click('准备文件');check(calls.filter(c=>c.body instanceof FormData).length===before,'old identity dispatched original file with new token');await wait(()=>!modal(),'identity rejected before dispatch');await open();await select();click('准备文件');await wait(()=>modal().textContent.includes('已就绪'),'new identity prepare allowed');check(calls.filter(c=>c.body instanceof FormData).length===before+1,'new identity unable to prepare');
`));
