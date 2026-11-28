import {apiRequest} from './client.js';
function id(value){if(typeof value!=='string'||!/^[A-Za-z0-9][A-Za-z0-9_-]{0,95}$/.test(value))throw Error('作品或会话无效');return value;}
const base=project=>`/api/comic-screenplays/projects/${id(project)}/assistant/attachments`;
const query=session=>`session_id=${id(session)}`;
export function attachmentAvailability(project,session,request=apiRequest){return request(`${base(project)}/availability?${query(session)}`);}
export function checkAttachmentStorage(project,session,request=apiRequest){return request(`${base(project)}/storage/check`,{method:'POST',body:JSON.stringify({session_id:id(session)}),timeoutMs:35000});}
export function listTextAttachments(project,session,offset=0,request=apiRequest){if(!Number.isSafeInteger(offset)||offset<0)throw Error('分页无效');return request(`${base(project)}?${query(session)}&offset=${offset}&limit=100`);}
function form(session,key,file){if(typeof key!=='string'||!/^[A-Za-z0-9_-]{16,128}$/.test(key))throw Error('重试凭据已失效，请勿重复上传');const body=new FormData();body.set('session_id',id(session));body.set('request_key',key);if(file)body.set('file',file);return body;}
export function prepareTextAttachment(project,session,key,file,request=apiRequest){return request(base(project),{method:'POST',body:form(session,key,file),timeoutMs:35000});}
export function retryTextAttachment(project,session,entry,key,file,request=apiRequest){const body=form(session,key,file);if(!Number.isSafeInteger(entry.state_revision)||entry.state_revision<1)throw Error('附件版本无效');body.set('expected_state_revision',String(entry.state_revision));return request(`${base(project)}/${id(entry.id)}/retry`,{method:'POST',body,timeoutMs:35000});}
export function readTextAttachment(project,session,attachment,request=apiRequest){return request(`${base(project)}/${id(attachment)}?${query(session)}`);}
export function downloadTextAttachment(project,session,attachment,request=apiRequest){return request(`${base(project)}/${id(attachment)}/content?${query(session)}`,{responseType:'blob',timeoutMs:35000});}
