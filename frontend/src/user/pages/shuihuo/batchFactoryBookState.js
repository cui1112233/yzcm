import { batchFactorySourceText } from './batchFactoryContentRange.js';
import automationStagesContract from './automationStages.json' with { type: 'json' };

function taskState(task) { return String(task?.status || '').trim().toLowerCase(); }

// 阶段文案单一来源：automationStages.json（Go 侧由 TestAutomationStagesContract
// 守护一致）。契约缺失或缺条目时回退到本地文案，保证构建与旧数据不受影响。
const automationStageLabels = (() => {
  const map = {};
  for (const stage of automationStagesContract?.stages || []) {
    if (stage?.id && stage?.mode && stage?.label) map[`${stage.mode}:${stage.id}`] = stage.label;
  }
  return map;
})();

function stageLabel(mode, id, fallback) {
  return automationStageLabels[`${mode}:${id}`] || fallback;
}

const terminalAutomationBookStates = new Set(['failed', 'blocked', 'stopped', 'completed', 'skipped']);

// 超过该时长的失败记录只作为历史记录展示，不再冒充当前自动化状态。
export const AUTOMATION_BOOK_ERROR_MAX_AGE_MS = 7 * 24 * 60 * 60 * 1000;

// 卡片只能消费“属于当前批次 + 属于本书”的自动化记录。
// 跨批次的历史 job 即便 bookId 撞上，也不允许渲染到当前书卡。
export function automationBookForCard(status, batchId, bookId, now = Date.now()) {
  const statusBatch = String(status?.batchId || '').trim();
  const currentBatch = String(batchId || '').trim();
  if (statusBatch && currentBatch && statusBatch !== currentBatch) return null;
  const wanted = String(bookId || '').trim();
  if (!wanted) return null;
  const book = (Array.isArray(status?.books) ? status.books : [])
    .find(item => String(item?.bookId || '').trim() === wanted);
  if (!book) return null;
  const state = String(book.status || '').trim().toLowerCase();
  const stamp = Date.parse(String(book.updatedAt || book.finishedAt || book.startedAt || ''));
  // 被查重跳过的书提示长期有效，不按超时降级为历史记录。
  const stale = terminalAutomationBookStates.has(state) && !['completed', 'skipped'].includes(state)
    && Number.isFinite(stamp) && (now - stamp) > AUTOMATION_BOOK_ERROR_MAX_AGE_MS;
  return stale ? { ...book, stale: true } : { ...book, stale: false };
}

export function automationBookNeedsRetry(status, bookId) {
  const wanted = String(bookId || '').trim();
  if (!wanted) return null;
  const book = (Array.isArray(status?.books) ? status.books : []).find(item => String(item?.bookId || '').trim() === wanted);
  const state = String(book?.status || '').trim().toLowerCase();
  // 被查重跳过的书只能通过「重新生成/继续生成」显式重跑，不算失败待重试。
  return book && terminalAutomationBookStates.has(state) && !['completed', 'skipped'].includes(state)
    ? { stage: String(book.stage || '').trim() }
    : null;
}

export function automationBookIsActive(status, bookId) {
  const state = String(status?.state || '').trim().toLowerCase();
  if (!['running', 'scheduled', 'paused', 'needs_attention'].includes(state)) return false;
  const wanted = String(bookId || '').trim();
  if (!wanted) return false;
  const book = (Array.isArray(status?.books) ? status.books : []).find(item => String(item?.bookId || '').trim() === wanted);
  if (!book) return true;
  return !terminalAutomationBookStates.has(String(book.status || '').trim().toLowerCase());
}

// 行内错误提示只代表“当前这一轮”的失败。满足任一条件即视为历史失败：
// 1) 该书自动化已经 completed；2) 同一阶段后续已有 succeeded 记录，
// 且时间晚于这次失败。历史失败只做折叠展示，不再提供“重试”入口。
export function bookFailureIsHistorical({ automationBook = null, lastFailed = null, runs = [] } = {}) {
  const state = String(automationBook?.status || '').trim().toLowerCase();
  if (state === 'completed') return true;
  if (state === 'failed' || state === 'blocked') return false;
  const stage = String(lastFailed?.stage || '').trim();
  if (!stage) return false;
  const failedAt = Date.parse(String(lastFailed?.updatedAt || lastFailed?.createdAt || lastFailed?.finishedAt || ''));
  return (Array.isArray(runs) ? runs : []).some(run => {
    if (String(run?.stage || '').trim() !== stage) return false;
    if (String(run?.status || '').trim().toLowerCase() !== 'succeeded') return false;
    const stamp = Date.parse(String(run?.updatedAt || run?.createdAt || run?.finishedAt || ''));
    return !Number.isFinite(failedAt) || !Number.isFinite(stamp) || stamp > failedAt;
  });
}

export function batchFactoryAutomationRetryAction(status) {
  const queued = (Array.isArray(status?.books) ? status.books : []).filter(book => book?.retryRequested === true && taskState(book) !== 'completed').length;
  const rows = Array.isArray(status?.books) ? status.books : [];
  const failed = rows.length
    ? rows.filter(book => ['failed', 'blocked', 'stopped'].includes(taskState(book)) && book.stage !== 'published').length
    : Number(status?.counts?.failed || 0) + Number(status?.counts?.blocked || 0);
  const terminal = ['failed', 'completed', 'stopped'].includes(String(status?.state || '').trim().toLowerCase());
  if (queued && terminal) {
    return { label: `重新启动重试（${queued}）`, disabled: false };
  }
  return {
    label: queued ? `重试队列中（${queued}）` : `重试失败小说（${failed}）`,
    disabled: queued > 0 || failed < 1
  };
}

// Provider responses are retained by the server for diagnosis, but raw HTTP
// responses are not useful instructions for a production user.
export function batchFactoryVisibleError(error) {
  const full = String(error || '').trim();
  if (!full) return '';
  // 后端把上游原文放在第二行（“上游原文：...”），主文案只显示中文结论，
  // 原文留给 BatchFactoryErrorNotice 的「展开原始信息」。
  const marker = full.indexOf('\n上游原文：');
  const raw = marker >= 0 ? full.slice(0, marker).trim() : full;
  if (!raw) return '';
  if (/\b402\b|insufficient[_\s-]?funds|payment required/i.test(raw)) {
    return '当前视频模型的账户额度或权限不足，请更换视频模型，或检查该模型账户的额度与权限。';
  }
  if (/\b40[13]\b|invalid[_\s-]?api[_\s-]?key|unauthori[sz]ed|密钥无效|无权限/i.test(raw)) {
    if (/文本模型|text[_\s-]?model/i.test(raw)) {
      return '文本模型的 API Key 无效或无权限，请检查当前选中的文本模型。';
    }
    return '视频模型的 API Key 无效或无权限，请到「API 配置」检查或重建密钥。';
  }
  if (/\b429\b|too many requests|rate limit|限流/i.test(raw)) {
    return '视频模型接口限流，请稍后再试；系统会按上游 Retry-After 自动退避。';
  }
  return raw;
}

function bookTasks(book, productionStatus) {
  const jobs = (Array.isArray(productionStatus?.jobs) ? productionStatus.jobs : []).filter(job => job?.bookId === book?.id);
  const directorRevisionID = String(book?.directorRevision?.id || book?.directorRevisionId || '').trim();
  const currentRevisionJobs = directorRevisionID ? jobs.filter(job => String(job?.directorRevisionId || '').trim() === directorRevisionID) : [];
  return (currentRevisionJobs.length ? currentRevisionJobs : jobs).flatMap(job => Array.isArray(job?.tasks) ? job.tasks : []);
}
function taskUpdatedAt(task, index) {
  const timestamp = Date.parse(task?.updatedAt || task?.createdAt || '');
  return Number.isFinite(timestamp) ? timestamp : index;
}

// Production providers expose task state by VIDEO id. Convert that transport-level
// state into the book's storyboard order before it reaches any UI surface.
export function batchFactoryVideoProgress(book, productionStatus) {
  const videos = Array.isArray(book?.videos) ? book.videos : [];
  const latestByVideo = new Map();
  bookTasks(book, productionStatus).forEach((task, index) => {
    const videoID = String(task?.videoId || '').trim();
    if (!videoID) return;
    const previous = latestByVideo.get(videoID);
    if (!previous || taskUpdatedAt(task, index) >= taskUpdatedAt(previous.task, previous.index)) latestByVideo.set(videoID, { task, index });
  });

  const byVideo = new Map();
  const active = [];
  const failed = [];
  for (const [index, video] of videos.entries()) {
    const videoID = String(video?.id || '').trim();
    const task = latestByVideo.get(videoID)?.task || null;
    const status = taskState(task);
    const storyboardLabel = `分镜 ${index + 1}`;
    let message = '';
    if (status === 'running') message = `正在生成${storyboardLabel}…`;
    else if (status === 'queued') message = `${storyboardLabel} 已排队，等待生成…`;
    else if (status === 'failed') message = `${storyboardLabel} 生成失败${batchFactoryVisibleError(task?.errorMessage) ? `：${batchFactoryVisibleError(task?.errorMessage)}` : ''}`;
    else if (status === 'succeeded') message = `${storyboardLabel} 已生成`;
    const row = { videoID, index, task, status, storyboardLabel, message };
    byVideo.set(videoID, row);
    if (status === 'running' || status === 'queued') active.push(row);
    if (status === 'failed') failed.push(row);
  }
  return { byVideo, active, failed, summary: active.map(item => item.status === 'running' ? `正在生成${item.storyboardLabel}` : `${item.storyboardLabel} 已排队`).join('；') };
}

function hasManualAdjustment(book) {
  if (Object.keys(book?.settingsState?.patch || {}).length) return true;
  if ((book?.assetRecords || []).some(asset => asset?.source === 'manual')) return true;
  return (book?.videos || []).some(video => Object.keys(video?.settingsState?.patch || {}).length > 0);
}

function latestStageRun(summary, stage) {
  return (summary?.runs || []).filter(run => run?.stage === stage).at(-1) || null;
}

function statusFromRun(run, fallback = 'pending') {
  const status = taskState(run);
  if (status === 'succeeded') return 'completed';
  if (['queued', 'running'].includes(status)) return 'running';
  if (status === 'failed') return 'failed';
  return fallback;
}

function websiteSubmitLabel(book) {
  const value = String(book?.sourceMetadata?.websiteSubmitStatus || book?.sourceMetadata?.publishStatus || '').trim().toLowerCase();
  if (['succeeded', 'success', 'completed', 'uploaded'].includes(value)) return '已回读';
  if (value === 'upload_pending_confirm') return '已上传待确认';
  if (['running', 'uploading', 'queued', 'submitted'].includes(value)) return '待回读';
  if (['failed', 'error'].includes(value)) return '失败';
  return '—';
}

function uploadStatus(book) {
  const value = String(book?.sourceMetadata?.publishStatus || book?.sourceMetadata?.websiteSubmitStatus || '').trim().toLowerCase();
  if (['running', 'uploading', 'queued', 'submitted', 'upload_pending_confirm'].includes(value)) return 'running';
  if (['succeeded', 'success', 'completed', 'uploaded'].includes(value)) return 'completed';
  if (['failed', 'error'].includes(value)) return 'failed';
  return 'pending';
}

const textStageCopy = {
  text_process: { pending: '等待处理', failed: '文本处理失败', completed: '文本处理完成' },
  text_paginate: { pending: '等待分页', failed: '分页失败', completed: '分页完成' },
  text_render: { pending: '等待渲染', failed: '渲染失败', completed: '渲染完成' },
  text_validate: { pending: '等待校验', failed: '校验失败', completed: '校验完成' },
  text_collection: { pending: '等待整理合集', running: '正在整理合集', failed: '合集整理失败' },
  text_publish: { pending: '等待上传', failed: '上传失败', completed: '已上传' }
};

function textAttemptRequestKey(run) {
  const key = run.publishRequestKey || run.requestKey || run.requestId;
  return key && key !== run.collectionId ? key : '';
}

export function textReceiptMatchesRun(record, run, runs = []) {
  if (!run) return true;
  if (record.collectionId && run.collectionId && record.collectionId !== run.collectionId) return false;
  const recordKey = record.requestKey || record.requestId;
  if (record.attempt && run.attempt && Number(record.attempt) !== Number(run.attempt)) return false;
  if (recordKey && textAttemptRequestKey(run) && recordKey !== textAttemptRequestKey(run)) return false;
  if (record.runId) return record.runId === run.id;
  const previous = runs.filter(other => other !== run && other.stage === 'text_publish');
  // 旧版把合集编号也写入 requestId；同一合集可上传多次，只有唯一的请求或尝试编号能确认本轮。
  const identities = [
    [record.attempt, run.attempt, other => other.attempt],
    [record.requestKey || record.requestId, textAttemptRequestKey(run), textAttemptRequestKey]
  ].filter(([recordValue, runValue]) => recordValue && runValue);
  if (identities.length) {
    return identities.every(([recordValue, runValue]) => String(recordValue) === String(runValue))
      && identities.some(([recordValue, , getValue]) => !previous.some(other => String(getValue(other)) === String(recordValue)));
  }
  if (previous.length || textAttemptRequestKey(run) || run.id || run.attempt) return false;
  // 只有唯一一条无编号的旧上传记录可以按回执时间判断。
  const started = Date.parse(run.createdAt || run.startedAt || run.updatedAt);
  const received = Date.parse(record.publishedAt || record.createdAt);
  if (Number.isFinite(started) && Number.isFinite(received)) return received > started;
  return taskState(run) === 'succeeded' && !Number.isFinite(started);
}

function textReceiptForBook(record, book) {
  return record && (!record.kind || record.kind === 'text') && (!record.bookId || record.bookId === book?.id);
}

export function textPublishStatus(record) {
  if (!record) return '';
  if (['published', 'failed', 'upload_incomplete'].includes(record.status)) return record.status;
  return record.phase === 'uploading' ? 'uploading' : record.status || '';
}

export function textPublishImageProgress(record) {
  if (textPublishStatus(record) !== 'uploading') return '';
  const ids = Array.isArray(record.imageIds) ? record.imageIds : [];
  const total = Number(record.pageCount) || ids.length;
  return total ? `已上传图片 ${ids.filter(id => Number(id) > 0).length} / ${total}` : '';
}

function confirmedTextReceipt(record, book) {
  return Boolean(textReceiptForBook(record, book) && record.status === 'published' && Number(record.carouselId) > 0
    && Array.isArray(record.imageIds) && record.imageIds.length && record.imageIds.every(id => Number(id) > 0)
    && (!record.pageCount || record.imageIds.length === Number(record.pageCount)));
}

function textBookTimeline(book, summary) {
  const record = summary?.textPublishRecord;
  const matchesBook = textReceiptForBook(record, book);
  const confirmed = confirmedTextReceipt(record, book);
  const published = confirmed || confirmedTextReceipt(summary?.textLastPublishedRecord, book);
  const publishStatus = textPublishStatus(record);
  const awaitingReceipt = matchesBook && ['pending', 'accepted', 'submitted', 'upload_pending_confirm'].includes(record.status);
  return Object.entries(textStageCopy).map(([key, copy]) => {
    const manualUpload = key === 'text_publish' && matchesBook && summary.textPublishSource === 'manual';
    const run = manualUpload ? null : latestStageRun(summary, key);
    let status = statusFromRun(run);
    let receiptMessage = '';
    if (key === 'text_publish') {
      const current = matchesBook && textReceiptMatchesRun(record, run, summary.runs);
      if (current) receiptMessage = [record.message || record.errorMessage, textPublishImageProgress(record)].filter(Boolean).join(' · ');
      if (current && confirmed) status = 'completed';
      else if (current && ['failed','upload_incomplete'].includes(publishStatus)) status = 'failed';
      else if (current && publishStatus === 'uploading') status = 'running';
      else if (status === 'completed' || (status === 'pending' && current && awaitingReceipt)) status = 'running';
    }
    const label = copy[status] || stageLabel('runtime', key);
    const detail = receiptMessage || (status === 'failed' ? (run?.errorMessage || label) : label);
    return key === 'text_publish' ? { key, label, status, detail, published } : { key, label, status, detail };
  });
}

function textBookState(book, summary, runMode, textAutoUpload, automationBook, manual) {
  const timeline = textBookTimeline(book, summary);
  const upload = timeline.find(step => step.key === 'text_publish');
  const base = { manual, published: upload.published, terminal: false, uploadStatus: upload.status };
  if (upload.status === 'completed') {
    return { ...base, ...upload, tone: 'green', published: true, terminal: true };
  }
  if (upload.status === 'running' && (summary?.textPublishSource === 'manual' || automationBook?.stage === 'text_publish')) {
    return { ...base, ...upload, tone:'blue' };
  }
  const failed = summary?.textPublishSource === 'manual' && upload.status === 'failed' ? upload : timeline.find(step => step.status === 'failed');
  if (failed) return { ...base, ...failed, tone: 'red', failedStep: failed };
  // 同批次查重跳过：前面的同内容书已完成（可重新生成）或仍在执行（可继续生成）。
  if (taskState(automationBook) === 'skipped') {
    const detail = String(automationBook?.message || '').trim() || '同一本书已在前面执行，这本已跳过';
    return {
      ...base,
      status: 'skipped',
      label: '已跳过',
      detail,
      tone: 'default',
      key: 'skipped',
      duplicateState: String(automationBook?.duplicateState || '').trim().toLowerCase() || 'completed',
      duplicateOf: String(automationBook?.duplicateOf || '').trim()
    };
  }
  if (taskState(automationBook) === 'failed' && !automationBook.stale) {
    const stage = automationBook.stage;
    const label = textStageCopy[stage]?.failed || `${stageLabel('runtime', stage, '自动化')}失败`;
    const detail = automationBook.error || automationBook.message || label;
    return { ...base, status: 'failed', label, detail, tone: 'red', failedStage: { stage, message: label, errorMessage: detail } };
  }
  const active = timeline.find(step => step.status === 'running');
  if (active) return { ...base, ...active, tone: 'blue' };
  const last = timeline.filter(step => step.status === 'completed').at(-1);
  if (!last) return { ...base, status: 'pending', label: '等待处理', detail: '等待文本处理', tone: 'default' };
  const collectionOnly = ['video_no_submit', 'storyboard_only'].includes(summary?.runMode ?? runMode);
  const terminal = last.key === 'text_collection' && collectionOnly;
  return { ...base, ...last, terminal, status: terminal ? 'completed' : 'pending', tone: terminal ? 'green' : 'cyan' };
}

export function batchFactoryBookTimeline(book, { productionStatus, mergeStatus, stageSummary, stageSummaries, productionMode = 'video' } = {}) {
  // The detail modal historically passed the per-book summary under the
  // plural key. Accept both shapes so its timeline uses the same live status
  // as the list row.
  stageSummary = stageSummary || stageSummaries;
  if (productionMode === 'text') return textBookTimeline(book, stageSummary);
  // 漫画/视频口径只看批次级 productionMode（effectiveBookSettings 已定批次优先）。
  // 书级遗留信号（旧 patch、漫画资产、comicPrompt）不再把视频批次翻回漫画口径。
  const comicMode = productionMode === 'comic';
  const sourceReady = Boolean(batchFactorySourceText(book?.sourceText));
  const assets = latestStageRun(stageSummary, 'assets');
  const director = latestStageRun(stageSummary, 'director');
  const image = latestStageRun(stageSummary, 'image');
  const videoRun = latestStageRun(stageSummary, 'video');
  const assetsReady = statusFromRun(assets, (book?.assetRecords || []).length ? 'completed' : 'pending');
  const promptReady = statusFromRun(director, (book?.videos || []).some(video => String(video?.videoPrompt || video?.description || '').trim()) ? 'completed' : 'pending');
  const allVideoTasks = bookTasks(book, productionStatus);
  const videoProgress = batchFactoryVideoProgress(book, productionStatus);
  // For a storyboard with retries, the latest task is its authoritative
  // state. Historical failures remain visible in logs but cannot override a
  // later successful retry in the book-level workflow card.
  const hasStoryboards = (book?.videos || []).length > 0;
  const failedVideo = videoProgress.failed[0]?.task || (!hasStoryboards ? allVideoTasks.find(task => taskState(task) === 'failed') : null);
  const activeVideo = videoProgress.active[0]?.task || (!hasStoryboards ? allVideoTasks.find(task => ['queued', 'running'].includes(taskState(task))) : null);
  const completedVideos = (book?.videos || []).length > 0 && (book?.videos || []).every(video => videoProgress.byVideo.get(String(video?.id || ''))?.status === 'succeeded');
  const merge = (mergeStatus?.jobs || []).filter(job => job?.bookId === book?.id).at(-1);
  const upload = uploadStatus(book);
  const videoStatus = failedVideo ? 'failed' : activeVideo ? 'running' : completedVideos ? 'completed' : statusFromRun(videoRun);
  const mergeStatusValue = taskState(merge);
  const merged = mergeStatusValue === 'succeeded' && String(merge?.outputUrl || '').trim();
  const mergeFailed = mergeStatusValue === 'failed';
  const mergeRunning = ['queued', 'running'].includes(mergeStatusValue);
  const uploadDetail = upload === 'running' ? '正在上传网络' : upload === 'completed' ? '上传成功' : upload === 'failed' ? (batchFactoryVisibleError(book?.sourceMetadata?.publishError) || '上传失败') : merged ? '等待上传网络' : '完成合成后可上传';
  if (comicMode) {
    // 手动发布会把记录写进合集发布草稿，而不会回写 book.status/stage；
    // 运行时汇总里的已发布合集数量同样是权威信号，二者取其一即视为已发布。
    const comicPublished = (String(book?.status || '').toLowerCase() === 'completed'
      && String(book?.stage || '').toLowerCase() === 'published')
      || Number(stageSummary?.comicPublishedCollectionCount || 0) > 0;
    const comicAssetsReady = comicPublished || (book?.assetRecords || []).some(asset => asset?.source === 'comic' && String(asset?.prompt || asset?.visualPrompt || '').trim());
    const comicPromptsReady = comicPublished || ((book?.videos || []).length > 0 && (book?.videos || []).every(video => String(video?.comicPrompt || '').trim() && String(video?.comicImagePrompt || '').trim()));
      const comicImageRun = latestStageRun(stageSummary, 'image');
      const comicImageReady = comicPublished || stageSummary?.comicImageReady === true;
      const comicImageStatus = comicImageReady ? 'completed' : statusFromRun(comicImageRun, 'pending');
    const comicCollectionReady = stageSummary?.comicCollectionReady === true || comicPublished;
    const comicCollectionCount = Number(stageSummary?.comicCollectionCount || 0);
    const comicCollectionPageCount = Number(stageSummary?.comicCollectionPageCount || 0);
    return [
      { key: 'source', label: stageLabel('comic', 'source', '原文已就绪'), status: sourceReady ? 'completed' : 'pending', detail: sourceReady ? '原文已保存' : '等待原文' },
      { key: 'assets', label: stageLabel('comic', 'assets', '漫画资产已就绪'), status: comicAssetsReady ? 'completed' : 'pending', detail: batchFactoryVisibleError(assets?.errorMessage) || (comicAssetsReady ? '人物、场景、道具已准备' : '等待提取漫画资产') },
      { key: 'director', label: stageLabel('comic', 'director', '漫画分页与提示词已就绪'), status: comicPromptsReady ? 'completed' : 'pending', detail: batchFactoryVisibleError(director?.errorMessage) || (comicPromptsReady ? '分页与每页分镜提示词已生成' : '等待漫画分页与提示词') },
      { key: 'video', label: stageLabel('comic', 'video', '漫画图片生成'), status: comicImageStatus, detail: batchFactoryVisibleError(comicImageRun?.errorMessage) || (comicImageStatus === 'completed' ? `漫画页图片已生成${stageSummary?.comicImageTotalCount ? `（${stageSummary.comicImageReadyCount}/${stageSummary.comicImageTotalCount} 页）` : ''}` : comicImageStatus === 'running' ? '正在逐页生成漫画图片' : '等待生成漫画图片') },
      { key: 'complete', label: stageLabel('comic', 'complete', '漫画合集'), status: comicCollectionReady ? 'completed' : 'pending', detail: comicPublished ? '漫画合集已发布' : comicCollectionReady ? `已整理 ${comicCollectionCount || 1} 个合集${comicCollectionPageCount ? `（${comicCollectionPageCount} 页）` : ''}` : '等待全部漫画页主图生成后整理合集' }
    ];
  }
  return [
    { key: 'source', label: stageLabel('video', 'source', '原文已就绪'), status: sourceReady ? 'completed' : 'pending', detail: sourceReady ? '原文已保存' : '等待原文' },
    { key: 'assets', label: stageLabel('video', 'assets', '资产（人物/场景/图片）已就绪'), status: assetsReady, detail: batchFactoryVisibleError(assets?.errorMessage) || (assetsReady === 'completed' ? '资产已生成或已维护' : '等待资产处理') },
    { key: 'director', label: stageLabel('video', 'director', '文本提示词已就绪'), status: promptReady, detail: batchFactoryVisibleError(director?.errorMessage) || (promptReady === 'completed' ? '分镜与提示词已生成' : '等待生成文本提示词') },
    { key: 'video', label: stageLabel('video', 'video', '视频生成'), status: videoStatus, detail: batchFactoryVisibleError(failedVideo?.errorMessage) || videoProgress.summary || batchFactoryVisibleError(videoRun?.errorMessage) || (videoStatus === 'completed' ? 'VIDEO 已生成' : '等待生成视频') },
    { key: 'upload', label: upload === 'running' ? '正在上传网络' : upload === 'completed' ? '上传成功' : stageLabel('video', 'upload', '上传网络'), status: upload, detail: uploadDetail },
    { key: 'complete', label: stageLabel('video', 'complete', '完成'), status: upload === 'completed' ? 'completed' : (mergeFailed ? 'failed' : mergeRunning ? 'running' : 'pending'), detail: batchFactoryVisibleError(merge?.errorMessage) || (upload === 'completed' ? '本书生产与上传均已完成' : mergeRunning ? '正在合成最终视频' : merged ? '等待上传成功回执' : '等待最终视频合成') }
  ];
}

export function shouldAutoClassifyBook(book) {
  if (!String(book?.sourceText || '').trim()) return false;
  const metadata = book?.sourceMetadata || {};
  const status = String(metadata.classifyStatus || '').trim().toLowerCase();
  if (['classified', 'manual'].includes(status)) return false;
  const gender = String(metadata.gender || metadata.gender_name || '').trim();
  const style = String(metadata.style || metadata.styleName || metadata.style_name || '').trim();
  return !gender || gender === '待确认' || !style || ['待判定', '未判定'].includes(style);
}

function classificationReady(metadata = {}) {
  const gender = String(metadata.gender || metadata.gender_name || '').trim();
  const style = String(metadata.style || metadata.styleName || metadata.style_name || '').trim();
  return Boolean(gender && gender !== '待确认' && style && !['待判定', '未判定'].includes(style));
}

export function batchFactoryBookState(book, { productionStatus, mergeStatus, stageSummary, productionMode = 'video', automationBook, runMode, textAutoUpload } = {}) {
  const sourceText = batchFactorySourceText(book?.sourceText);
  const queueStatus = String(book?.sourceMetadata?.queueStatus || '').trim();
  const manual = hasManualAdjustment(book);
  if (productionMode === 'text') return textBookState(book, stageSummary, runMode, textAutoUpload, automationBook, manual);
  const classifyStatus = String(book?.sourceMetadata?.classifyStatus || '').trim().toLowerCase();
  const classifyError = String(book?.sourceMetadata?.classifyError || '').trim();
  // Once the backend has explicitly recorded the classification stage, show it
  // before production stages. Legacy books without this field keep their old
  // display and can be classified from the detail modal.
  if (sourceText && ['failed', 'pending_confirmation'].includes(classifyStatus) && !classificationReady(book?.sourceMetadata)) {
    return { label: '待分类', detail: `男女频/风格分类：${classifyError || '正在自动重试'}`, tone: 'blue', manual };
  }
  if (sourceText && ['processing', 'queued'].includes(classifyStatus)) {
    return { label: '执行中…', detail: '男女频/风格分类：正在识别', tone: 'blue', manual };
  }
  // 与 batchFactoryBookTimeline 一致：只认批次级 productionMode。
  const comicMode = productionMode === 'comic';
  const timeline = batchFactoryBookTimeline(book, { productionStatus, mergeStatus, stageSummary, productionMode: comicMode ? 'comic' : productionMode });
  const completeStep = timeline.find(item => item.key === 'complete');
  // 漫画模式下“完成”只代表合集已整理；只有发布记录落地（或状态回写）才算发布完成。
  const published = comicMode
    ? Number(stageSummary?.comicPublishedCollectionCount || 0) > 0
      || (String(book?.status || '').toLowerCase() === 'completed' && String(book?.stage || '').toLowerCase() === 'published')
    : completeStep?.status === 'completed';
  // 已经回读确认上传成功，就以“完成”收口；中间某次重试遗留的分镜失败
  // 不能把一件已经干完的活重新标红。
  if (completeStep?.status === 'completed') return { label: '完成', detail: completeStep.detail || '本书生产与上传均已完成', tone: 'green', manual, published };
  const failedStep = timeline.find(item => item.status === 'failed');
  if (failedStep) return { label: '异常', detail: `${failedStep.label}：${failedStep.detail}`, tone: 'red', manual, failedStep };
  const activeStep = timeline.find(item => item.status === 'running');
  if (activeStep) return { label: '执行中…', detail: `${activeStep.label}：${activeStep.detail}`, tone: 'blue', manual };
  // 自动化任务可能在时间线之外的阶段失败（例如 audio_planning 的配音时长测量）。
  // 这种情况过去会一路落到“待开始/原文已就绪”，用户只能看到“等待”却查不到原因。
  if (!failedStep && taskState(automationBook) === 'failed') {
    const stage = String(automationBook?.stage || '').trim();
    const stageText = stageLabel('video', stage, stage === 'audio_planning' ? '配音与逐行时长' : '自动化');
    const message = String(automationBook?.message || '').trim();
    const error = String(automationBook?.error || '').trim();
    const detail = message || `${stageText}失败`;
    return { label: '异常', detail: error && error !== detail ? `${detail}（${batchFactoryVisibleError(error)}）` : detail, tone: 'red', manual, failedStage: { stage, message: detail, errorMessage: error } };
  }
  if (comicMode) {
    if (timeline.find(item => item.key === 'video')?.status === 'completed') return { label: '待整理', detail: '漫画页已生成，等待整理漫画合集', tone: 'cyan', manual };
    if (timeline.find(item => item.key === 'director')?.status === 'completed') return { label: '待生成', detail: '漫画分页与提示词已就绪，等待生成漫画图片', tone: 'cyan', manual };
  }
  const tasks = bookTasks(book, productionStatus);
  const videoProgress = batchFactoryVideoProgress(book, productionStatus);
  const failed = videoProgress.failed[0]?.task;
  if (failed) return { label: '异常', detail: videoProgress.failed[0].message, tone: 'red', manual };
  if (videoProgress.active.length) return { label: '处理中', detail: videoProgress.summary, tone: 'blue', manual };
  const cancelled = tasks.find(task => taskState(task) === 'cancelled');
  if (cancelled) return { label: '已取消', detail: `${cancelled.videoId || 'VIDEO'} 已取消`, tone: 'default', manual };

  const merges = (Array.isArray(mergeStatus?.jobs) ? mergeStatus.jobs : [])
    .filter(job => job?.bookId === book?.id);
  const failedMerge = merges.find(job => taskState(job) === 'failed');
  if (failedMerge) return { label: '异常', detail: `合并失败${batchFactoryVisibleError(failedMerge.errorMessage) ? `：${batchFactoryVisibleError(failedMerge.errorMessage)}` : ''}`, tone: 'red', manual };
  if (merges.some(job => ['queued', 'running'].includes(taskState(job)))) return { label: '处理中', detail: '合并中', tone: 'blue', manual };
  if (merges.some(job => taskState(job) === 'succeeded' && String(job?.outputUrl || '').trim())) return { label: '待上传', detail: '视频已合并，等待视频管理系统提交', tone: 'cyan', manual };
  if (timeline.find(item => item.key === 'video')?.status === 'completed') return { label: '待合成', detail: '所有分镜视频已生成，等待合成', tone: 'cyan', manual };

  if (queueStatus === 'scheduled_waiting') return { label: '待开始', detail: '定时待执行，等待设定时间释放', tone: 'default', manual };
  if (sourceText) return { label: '待开始', detail: '原文已就绪', tone: 'default', manual };
  return { label: '待开始', detail: '等待按书城与 bookId 获取原文', tone: 'default', manual };
}

export function batchFactoryBatchProgress(books, runtime = {}) {
  const result = {
    total: 0,
    uploaded: 0,
    failed: 0,
    running: 0,
    awaitingUpload: 0,
    pending: 0,
    completionPercent: 0
  };
  const values = Array.isArray(books) ? books : [];
  result.total = values.length;
  if (runtime.productionMode === 'text') result.collectionReady = 0;
  for (const book of values) {
    const textSummary = runtime.stageSummaries?.[book?.id] || runtime.stageSummary;
    const state = batchFactoryBookState(book, {
      ...runtime,
      textAutoUpload: book?.settingsState?.patch?.textAutoUpload ?? runtime.textAutoUpload,
      stageSummary: textSummary
    });
    if (runtime.productionMode === 'text') {
      if (state.uploadStatus === 'completed') result.uploaded += 1;
      else {
        // 上传失败不会抹掉已经成功生成的文字页与合集。顶部同时显示
        // “合集就绪”和“异常”，让用户能打开成品，也能继续处理上传配置。
        const collectionGenerated = statusFromRun(latestStageRun(textSummary, 'text_collection')) === 'completed';
        const collectionReady = state.terminal || (collectionGenerated && state.status === 'failed');
        if (collectionReady) result.collectionReady += 1;
        if (state.status === 'failed') result.failed += 1;
        else if (state.status === 'running') result.running += 1;
        else if (!collectionReady && state.key === 'text_collection') result.awaitingUpload += 1;
        else if (!collectionReady) result.pending += 1;
      }
    } else if (state.label === '完成') result.uploaded += 1;
    else if (state.label === '异常') result.failed += 1;
    else if (state.label === '执行中…' || state.label === '处理中') result.running += 1;
    else if (state.label === '待上传') result.awaitingUpload += 1;
    else result.pending += 1;
  }
  result.completionPercent = result.total ? Math.round(((result.uploaded + (result.collectionReady || 0)) / result.total) * 100) : 0;
  return result;
}

export function batchFactoryNovelTableRow(book, index, createdAt = '', runtime = {}) {
  const sourceText = batchFactorySourceText(book?.sourceText);
  const state = batchFactoryBookState(book, runtime);
  return {
    id: index + 1,
    title: String(book?.title || '').trim() || `小说 ${index + 1}`,
    bookId: String(book?.bookId || '').trim() || '—',
    original: sourceText ? '✓' : '—',
    ai1: '—',
    websiteSubmit: runtime.productionMode === 'text'
      ? ({ running: '待回读', completed: '已回读', failed: '失败' }[state.uploadStatus] || '—')
      : websiteSubmitLabel(book),
    status: state.label,
    state,
    chars: sourceText ? String(sourceText.length) : '—',
    createdAt: String(createdAt || '').trim() || '—'
  };
}
