import {getVerifiedImpersonation} from '../../shared/api/client.js';
import {getPageIdentityGeneration} from '../../shared/api/accountImpersonationState.js';
// No token or storage address belongs in a draft identity or cache key.
export function attachmentIdentity(generation,identity){return JSON.stringify([generation,identity?.actorUsername||'',identity?.username||'',identity?.impersonationId||'']);}
export const readAttachmentIdentity=()=>attachmentIdentity(getPageIdentityGeneration(),getVerifiedImpersonation());
export function createAttachmentDraftCache(makeKey=()=>crypto.randomUUID()){
 const drafts=new Map();let identity;
 const scope=(who,project,session)=>{if(identity!==who){drafts.clear();identity=who;}return JSON.stringify([project,session]);};
 return {get(who,project,session){return drafts.get(scope(who,project,session));},select(who,project,session,file){const key=scope(who,project,session),old=drafts.get(key);if(old?.file===file)return old;if(old?.attempted)throw Error('已有准备记录，请重试原准备；如需新建，请明确选择“重新上传为新附件”');const next={key:makeKey(),file,intent:null};drafts.set(key,next);return next;},reset(who,project,session){drafts.delete(scope(who,project,session));},clear(){drafts.clear();identity=undefined;}};
}
export function validateAttachmentFile(file){if(!file||!Number.isInteger(file.size)||file.size<1||file.size>65536)throw Error('文件须为1字节至64KiB');if(!/\.(txt|md)$/i.test(file.name||''))throw Error('只支持UTF-8 TXT / MD 文件');}
export function mergeAttachmentReference(references,reference){if(reference?.kind!=='attachment_text'||typeof reference.text!=='string'||!reference.digest||!reference.id)throw Error('请先重新预览已就绪文件');const next=references.filter(r=>r.kind!==reference.kind||r.id!==reference.id);if(next.length>=8)throw Error('最多选择8条引用');return [...next,reference];}
