import test from 'node:test';
import assert from 'node:assert/strict';
import {listTextAttachments,prepareTextAttachment,retryTextAttachment,readTextAttachment,downloadTextAttachment,checkAttachmentStorage,attachmentAvailability} from './comicScreenplayAssistantTextAttachments.js';
test('附件每次显式session，multipart不携带身份或存储地址，重试保留key和版本',async()=>{
 const calls=[],request=async(...args)=>{calls.push(args);return {}};const file=new File(['# 标题\n\n末段'],'稿.md');
 await attachmentAvailability('p','s',request);await checkAttachmentStorage('p','s',request);await listTextAttachments('p','s',100,request);
 await prepareTextAttachment('p','s','stable-key-123456',file,request);await retryTextAttachment('p','s',{id:'a',state_revision:4},'stable-key-123456',file,request);
 await readTextAttachment('p','s','a',request);await downloadTextAttachment('p','s','a',request);
 assert.ok(calls.every(([url,opts])=>url.includes('session_id=s')||opts.body instanceof FormData&&opts.body.get('session_id')==='s'||opts.body&&JSON.parse(opts.body).session_id==='s'));
 assert.ok(calls[2][0].includes('offset=100'));assert.ok(calls[2][0].includes('limit=100'));
 assert.deepEqual([...calls[3][1].body.keys()],['session_id','request_key','file']);assert.equal(calls[4][1].body.get('request_key'),'stable-key-123456');assert.equal(calls[4][1].body.get('expected_state_revision'),'4');
 assert.equal(calls[6][1].responseType,'blob');assert.equal(calls[3][1].timeoutMs,35000);assert.equal(calls[3][1].headers,undefined);
 assert.throws(()=>prepareTextAttachment('../p','s','stable-key-123456',file,request));assert.throws(()=>prepareTextAttachment('p','s','short',file,request));
});
