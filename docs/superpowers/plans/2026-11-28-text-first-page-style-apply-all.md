# Text First-Page Style Apply-All Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let a user promote the current text page's background and visual layout to the whole book, preserving each page's own text and intelligently repaginating when capacity-affecting settings change.

**Architecture:** Reuse the existing per-book settings save and `text-prepare` pipeline. The frontend converts the current page's effective style into book-setting keys, confirms the impact, then calls prepare with a new `applyStyleToAll` flag; the backend clears page-local style overrides during the same transaction and rejects reflow when locked uploads exist.

**Tech Stack:** React, Ant Design, browser source tests, Go `net/http`, MySQL repository transactions, Go tests.

## Global Constraints

- The action copies style only; it never copies page text or a rendered PNG.
- Background-only and color-only changes preserve current page boundaries.
- Font, size, weight, line height, paragraph spacing, padding, alignment, or maximum-height changes trigger intelligent repagination.
- Repagination preserves the complete production text in order with no truncation, duplication, or loss.
- Locked uploaded pages block repagination and remain untouched by non-reflow style application.
- The operation must not call a text model.
- Frontend copy is exactly `沿用到全部文字页`.

---

### Task 1: Define the frontend style promotion contract

**Files:**
- Modify: `frontend/src/user/pages/shuihuo/textMediaActions.js`
- Test: `frontend/src/user/pages/shuihuo/textMediaActions.test.js`

**Interfaces:**
- Consumes: `layoutFields`, a current page draft, and the document `configSnapshot.layout`.
- Produces: `bookStyleChanges(draft): object` and `bookStyleNeedsReflow(draftLayout, bookLayout): boolean`.

- [ ] **Step 1: Write failing tests**

Add tests proving that `bookStyleChanges` maps `fontId`, `fontSize`, `fontWeight`, `lineHeight`, `paragraphSpacing`, `padding`, `align`, `textColor`, `highlightColor`, `highlightRules`, `highlightLines`, and `maxHeightRatio` back to their `text*` book keys and includes `textBackground`, while excluding page text, `paginationMode`, `targetCharacters`, and `aspectRatio`. Add cases showing colors/background do not require reflow, while font size or spacing does.

- [ ] **Step 2: Run the focused test and verify red**

Run: `npm test -- --run frontend/src/user/pages/shuihuo/textMediaActions.test.js`

Expected: FAIL because the two helpers are not exported.

- [ ] **Step 3: Implement the pure helpers**

Use an explicit allow-list for promoted fields and an explicit capacity-affecting set. Do not infer from every key in `layoutFields`; pagination controls must remain excluded.

- [ ] **Step 4: Run the focused test and verify green**

Run: `npm test -- --run frontend/src/user/pages/shuihuo/textMediaActions.test.js`

Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add frontend/src/user/pages/shuihuo/textMediaActions.js frontend/src/user/pages/shuihuo/textMediaActions.test.js
git commit -m "feat(text): define whole-book style promotion"
```

### Task 2: Add backend atomic apply-all semantics

**Files:**
- Modify: `backend/internal/httpapi/batch_factory_text_pages.go`
- Modify: `backend/internal/httpapi/batch_factory_text_edit.go`
- Test: `backend/internal/httpapi/batch_factory_text_pages_test.go`

**Interfaces:**
- Consumes: `POST .../text-prepare` payload `{expectedRevision, reflow, applyStyleToAll}`.
- Produces: the existing text library response, with page-local layout/background overrides cleared for unlocked pages.

- [ ] **Step 1: Write failing HTTP tests**

Add one test that creates two pages with different local style overrides, saves a new book snapshot, posts `applyStyleToAll:true,reflow:false`, and asserts both unlocked pages now inherit the book style while retaining their original text and page boundaries. Add a second test with a locked upload and `reflow:true` that expects HTTP 409 and no document/page revision change.

- [ ] **Step 2: Run the focused Go test and verify red**

Run: `go test ./internal/httpapi -run 'TestTextPrepareApplyStyleToAll' -count=1`

Expected: FAIL because `applyStyleToAll` is ignored and local overrides remain.

- [ ] **Step 3: Extend the prepare input and draft builder**

Add `ApplyStyleToAll bool \`json:"applyStyleToAll,omitempty"\`` to `textInput`. Extend `prepareDrafts` with an `applyStyleToAll` argument. In the non-reflow retained-boundary path, set `ClearLayout` and `ClearBackground` on each unlocked draft so `ResolvePageStyle` uses the new book snapshot. Before any reflow apply-all operation, read pages and return `txt.ErrLocked` if one is locked.

- [ ] **Step 4: Preserve transactional and content guarantees**

Keep `PreparePages` as the only writer. Do not add a loop of page PATCH requests. Verify that the returned pages preserve text and offsets when `reflow:false`, and that `txt.Paginate` remains the only source of new boundaries when `reflow:true`.

- [ ] **Step 5: Run focused and package tests**

Run:

```bash
go test ./internal/httpapi -run 'TestTextPrepareApplyStyleToAll' -count=1
go test ./internal/batchfactorytext ./internal/httpapi -count=1
```

Expected: PASS.

- [ ] **Step 6: Commit**

```bash
git add backend/internal/httpapi/batch_factory_text_pages.go backend/internal/httpapi/batch_factory_text_edit.go backend/internal/httpapi/batch_factory_text_pages_test.go
git commit -m "feat(text): apply page style across a book"
```

### Task 3: Replace the background-only action with whole-book style application

**Files:**
- Modify: `frontend/src/user/pages/shuihuo/TextPageEditor.jsx`
- Modify: `frontend/src/user/pages/shuihuo/TextMediaPanel.jsx`
- Modify: `frontend/src/user/pages/shuihuo/text-media-panel.css`
- Test: `frontend/src/user/pages/shuihuo/TextMediaPanel.source.test.js`

**Interfaces:**
- Consumes: `bookStyleChanges`, `bookStyleNeedsReflow`, existing `saveBookPatch`, `renderUpdated`, page lock state, and document snapshot.
- Produces: a visible `沿用到全部文字页` action and a confirmed atomic apply-all request.

- [ ] **Step 1: Update the browser test first**

Change the existing background-only assertion to click `沿用到全部文字页`. Assert the confirmation includes the target page count and whether intelligent repagination will occur. Assert the book settings request contains the full promoted style, the prepare request contains `applyStyleToAll:true`, each page keeps distinct text, and every returned unlocked pending page is rendered once.

- [ ] **Step 2: Run the browser source test and verify red**

Run: `npm test -- --run frontend/src/user/pages/shuihuo/TextMediaPanel.source.test.js`

Expected: FAIL because the new button and payload do not exist.

- [ ] **Step 3: Implement the editor action**

Rename the prop to `onApplyBookStyle`, show the exact button copy, and remove the old rule that disabled the action whenever layout fields changed. Keep the action unavailable only for stale/busy sessions.

- [ ] **Step 4: Implement confirmation and execution**

Build the book patch from the current draft. Determine reflow against `doc.configSnapshot.layout`. If reflow is required and any page is locked, stop with `有 N 页手动上传图已锁定，请先恢复系统生成或解除锁定，再沿用整本排版。`. Otherwise confirm `将当前页样式沿用到全部 X 页；将/不会智能重新分页。正文不会被复制或删除。`. Save settings, call prepare with `applyStyleToAll:true`, select the first returned page after reflow, and render all returned unlocked non-ready pages.

- [ ] **Step 5: Keep the layout compact and themed**

Place the apply-all action beside `保存本页` using the existing theme variables. Do not add explanatory paragraphs that crowd the editor; use the confirmation and button title for detail.

- [ ] **Step 6: Run frontend tests and build**

Run:

```bash
npm test -- --run frontend/src/user/pages/shuihuo/textMediaActions.test.js frontend/src/user/pages/shuihuo/TextMediaPanel.source.test.js
npm run build
```

Expected: PASS and Vite build succeeds.

- [ ] **Step 7: Commit**

```bash
git add frontend/src/user/pages/shuihuo/TextPageEditor.jsx frontend/src/user/pages/shuihuo/TextMediaPanel.jsx frontend/src/user/pages/shuihuo/text-media-panel.css frontend/src/user/pages/shuihuo/TextMediaPanel.source.test.js
git commit -m "feat(text): apply current style to every page"
```

### Task 4: Local 4001 end-to-end acceptance

**Files:**
- Modify only if acceptance exposes a defect in Tasks 1-3.

**Interfaces:**
- Consumes: local Go embed build and an existing text-mode batch on port 4001.
- Produces: visible proof that the first page's style is reused without copying its text.

- [ ] **Step 1: Rebuild and restart local 4001**

Run: `powershell -ExecutionPolicy Bypass -File scripts/start-local-go-review.ps1 -ListenAddr :4001 -Detached -EnableBatchProduction`

Expected: `/api/runtime-build-info` reports the new local commit for both `git_sha` and `runtime_manifest_sha`.

- [ ] **Step 2: Exercise the real UI**

Open an existing text batch, edit page 1, choose a distinctive background and font/spacing combination, click `沿用到全部文字页`, accept the confirmation, then inspect at least pages 1, 2, and the last page.

- [ ] **Step 3: Verify content and state**

Confirm every inspected page uses the promoted style, page text remains different and ordered, no locked upload was overwritten, overflow text moved forward rather than disappearing, and refreshed data retains the result.

- [ ] **Step 4: Run final regression checks**

Run:

```bash
go test ./internal/batchfactorytext ./internal/httpapi -count=1
npm test -- --run frontend/src/user/pages/shuihuo/textMediaActions.test.js frontend/src/user/pages/shuihuo/TextMediaPanel.source.test.js
```

Expected: PASS.

- [ ] **Step 5: Commit any acceptance-only fix**

If no acceptance defect required source changes, do not create an empty commit. Otherwise commit only the files changed to fix the observed defect.

