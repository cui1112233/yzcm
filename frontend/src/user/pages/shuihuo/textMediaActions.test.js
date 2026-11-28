import test from 'node:test';
import assert from 'node:assert/strict';
import * as api from '../../../shared/api/batchFactoryText.js';
import { setToken, setVerifiedImpersonation } from '../../../shared/api/client.js';

test('输入标红行号自动启用指定行并保留对话规则', async () => {
  const { layoutWithHighlightLines, paginationSettingsChanged, textCharacterCount } = await import('./textMediaActions.js');
  assert.deepEqual(layoutWithHighlightLines({highlightRules:'dialogue'}, '1,3'), {highlightRules:'dialogue,lines',highlightLines:'1,3'});
  assert.deepEqual(layoutWithHighlightLines({highlightRules:'dialogue,lines'}, ''), {highlightRules:'dialogue',highlightLines:''});
  assert.equal(paginationSettingsChanged({paginationMode:'auto',targetCharacters:150},{paginationMode:'target',targetCharacters:200}),true);
  assert.equal(paginationSettingsChanged({paginationMode:'auto',targetCharacters:150},{paginationMode:'auto',targetCharacters:150,fontSize:50}),false);
  assert.equal(textCharacterCount('甲😀乙\n丙'),5);
});

test('预览请求传递取消信号和服务端对比度提示', async () => {
  const storage = new Map();
  globalThis.localStorage = {
    getItem: key => storage.get(key) || null,
    setItem: (key, value) => storage.set(key, String(value)),
    removeItem: key => storage.delete(key)
  };
  setToken('text-preview-fixture');
  setVerifiedImpersonation({actorUsername:'fixture', username:'fixture', impersonationId:'none'});
  const controller = new AbortController();
  let signal;
  globalThis.fetch = async (_, options) => {
    signal = options.signal;
    return new Response(new Blob(['preview'], {type:'image/png'}), {headers:{'X-Text-Contrast':'low'}});
  };
  const {blob:image,warning} = await api.previewTextPage('b','k','p',{text:'草稿。'}, {
    signal:controller.signal, withMetadata:true
  });
  assert.equal(image.size,7);
  assert.match(warning,/对比度较低/);
  assert.ok(signal);
});

test('文字页编辑动作携带两级版本和绝对句末位置',async () => {
  const url = new URL('./textMediaActions.js',import.meta.url);
  const {existsSync}=await import('node:fs');
  assert.ok(existsSync(url), '缺少文字页编辑动作');
  const {pageChanges, initialPageDraft, splitChoices, uploadLabel} = await import(url);
  const page={id:'P',revision:2,startOffset:8,endOffset:14,text:'甲😀。乙二。'};
  const doc={revision:4,configSnapshot:{layout:{fontSize:36,padding:0}}};
  const base=initialPageDraft(doc,page);
  assert.equal(base.layout.padding,0);
  assert.deepEqual(pageChanges(base,{...base,text:'甲😀。改了。'},2,4),{expectedRevision:2,expectedDocumentRevision:4,text:'甲😀。改了。'});
  assert.deepEqual(splitChoices(page,[3,8,11,14,20]),[{offset:11,label:'甲😀。'}]);
  assert.deepEqual(splitChoices(page,null),[]);
  assert.equal(uploadLabel({id:'c',status:'uploaded'}),'再次上传');
  assert.equal(uploadLabel({id:'c',status:'ready'}),'上传网络');
});

test('沿用整书只复制排版样式并准确判断是否需要重新分页', async () => {
  const {bookStyleChanges, bookStyleNeedsReflow} = await import('./textMediaActions.js');
  const draft={
    text:'本页正文不能被复制',
    background:{kind:'asset',id:'paper-01'},
    layout:{
      paginationMode:'target', targetCharacters:150, aspectRatio:'3:4',
      fontId:'long-cang', fontSize:44, fontWeight:500, lineHeight:1.8,
      paragraphSpacing:32, padding:96, align:'left', textColor:'#FFFFFF',
      highlightColor:'#E53935', maxHeightRatio:75,
      highlightRules:'dialogue,lines', highlightLines:'1,3'
    }
  };
  assert.deepEqual(bookStyleChanges(draft), {
    textBackground:{kind:'asset',id:'paper-01'},
    textFontId:'long-cang', textFontSize:44, textFontWeight:500,
    textLineHeight:1.8, textParagraphSpacing:32, textPadding:96,
    textAlign:'left', textColor:'#FFFFFF', textHighlightColor:'#E53935',
    textMaxHeightRatio:75, textHighlightRules:'dialogue,lines', textHighlightLines:'1,3'
  });
  assert.equal(bookStyleNeedsReflow(draft.layout,{...draft.layout,fontSize:40}),true);
  assert.equal(bookStyleNeedsReflow(draft.layout,{...draft.layout,textColor:'#111111',highlightRules:'off'}),false);
});
