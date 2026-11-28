import test from 'node:test';import assert from 'node:assert/strict';
import {attachmentIdentity,createAttachmentDraftCache,validateAttachmentFile,mergeAttachmentReference} from './comic-assistant-text-attachments.js';
test('幂等草稿绑定确认身份/作品/会话，关闭重开保留，换文件显式换key，身份变化清空',()=>{
 let n=0;const cache=createAttachmentDraftCache(()=>`request-key-${++n}`),alice=attachmentIdentity(2,{actorUsername:'alice',username:'team',impersonationId:'i'}),bob=attachmentIdentity(3,{actorUsername:'bob',username:'team',impersonationId:'j'}),file={name:'稿.md',size:10};
 const a=cache.select(alice,'p','s',file);a.intent={id:'saved'};assert.equal(cache.get(alice,'p','s'),a);assert.equal(cache.select(alice,'p','s',file),a);a.attempted=true;assert.throws(()=>cache.select(alice,'p','s',{...file}),/新附件/);assert.equal(cache.get(alice,'p','s').key,a.key);cache.reset(alice,'p','s');assert.notEqual(cache.select(alice,'p','s',{...file}),a);assert.notEqual(cache.select(alice,'p','two',file).key,a.key);
 cache.get(bob,'p','s');assert.equal(cache.get(alice,'p','s'),undefined);assert.ok(!alice.includes('token'));assert.notEqual(alice,attachmentIdentity(2,{actorUsername:'alice',username:'other',impersonationId:'i'}));
});
test('只允许有界TXT/MD；仅真实ready快照合入，不静默挤掉旧引用',()=>{
 validateAttachmentFile({name:'稿.MD',size:65536});assert.throws(()=>validateAttachmentFile({name:'稿.txt',size:65537}),/64/);assert.throws(()=>validateAttachmentFile({name:'稿.html',size:2}),/TXT/);
 const r={kind:'attachment_text',id:'a',text:'首段\n\n末段',digest:'a'.repeat(64),revision:1,bytes:42};assert.deepEqual(mergeAttachmentReference([],r),[r]);assert.equal(mergeAttachmentReference([r],{...r,text:'新'}).length,1);assert.throws(()=>mergeAttachmentReference(Array.from({length:8},(_,i)=>({...r,id:String(i)})),r),/8/);assert.throws(()=>mergeAttachmentReference([],{...r,text:undefined}),/预览/);
});
