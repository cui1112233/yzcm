package httpapi

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"qiantie/backend/internal/batchfactorysensitive"
	txt "qiantie/backend/internal/batchfactorytext"
	"qiantie/backend/internal/batchfactoryv11"
	cp "qiantie/backend/internal/collectionpublish"
	"qiantie/backend/internal/localartifact"
)

// The publisher saves an owner-scoped receipt under the immutable collection ID.
// Read the current attempt and its last confirmed predecessor independently.
func addWorkflowPublishSummary(ctx context.Context, store batchfactoryv11.Store, owner, batchID, bookID string, metadata map[string]any, runs []batchfactoryv11.BookStageRun, summary map[string]any) error {
	manualCollectionID := firstMetadataString(metadata, "textCollectionId")
	historyID := firstMetadataString(metadata, "textLastPublishedCollectionId")
	var historyTime time.Time
	// Some upgraded books have their most recent physical success only in the
	// immutable archive. Keep that receipt separate from the current attempt.
	if archiveKey := firstMetadataString(metadata, "textLastPublishedArchiveKey"); archiveKey != "" && historyID != "" {
		draft, err := store.GetDraft(ctx, owner, archiveKey, textPublishDraftKind+"-history", batchID)
		if err != nil && !errors.Is(err, batchfactoryv11.ErrNotFound) {
			return err
		}
		if err == nil {
			var archived cp.Record
			if err := json.Unmarshal([]byte(draft.Content), &archived); err != nil {
				return err
			}
			h := archived.HistoricalPublished()
			if h != nil && h.Kind == cp.CollectionKindText && h.BookID == bookID && h.CollectionID == historyID {
				summary["textLastPublishedRecord"], historyTime = *h, h.PublishedAt
			}
		}
	}
	var uploads []batchfactoryv11.BookStageRun
	for _, r := range runs {
		if r.Stage == "text_publish" && r.CollectionID != "" {
			uploads = append(uploads, r)
		}
	}
	slices.SortFunc(uploads, func(a, b batchfactoryv11.BookStageRun) int { return cmp.Compare(b.Attempt, a.Attempt) })
	var latest batchfactoryv11.BookStageRun
	if len(uploads) > 0 {
		latest = uploads[0]
	}
	ids := []string{manualCollectionID, historyID}
	for _, r := range uploads {
		ids = append(ids, r.CollectionID)
	}
	seen := map[string]bool{}
	manualCurrent := false
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		draft, err := store.GetDraft(ctx, owner, id, textPublishDraftKind, batchID)
		if errors.Is(err, batchfactoryv11.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		var rec cp.Record
		if err = json.Unmarshal([]byte(draft.Content), &rec); err != nil {
			return err
		}
		scoped := func(record *cp.Record) bool {
			return record != nil && record.Kind == cp.CollectionKindText && record.BookID == bookID && record.CollectionID == id
		}
		if !scoped(&rec) {
			continue
		}
		if id == manualCollectionID && rec.RunID == "" && rec.Attempt == 0 {
			knownKey := rec.RequestKey != "" && slices.ContainsFunc(uploads, func(r batchfactoryv11.BookStageRun) bool { return rec.RequestKey == r.RequestID })
			manualCurrent = !knownKey && (latest.ID == "" || draft.UpdatedAt.After(latest.UpdatedAt))
		}
		if id == manualCollectionID && manualCurrent || !manualCurrent && matchingWorkflowPublishAttempt(rec, latest) {
			if rec.Status == "pending" {
				rec.Status = "upload_pending_confirm"
			}
			summary["textPublishRecord"] = rec
			if manualCurrent {
				summary["textPublishSource"] = "manual"
			}
		}
		history := rec.HistoricalPublished()
		if scoped(history) && (historyID == "" || id == historyID) {
			published := history.PublishedAt
			if published.IsZero() {
				published = draft.UpdatedAt
			}
			if summary["textLastPublishedRecord"] == nil || published.After(historyTime) {
				summary["textLastPublishedRecord"] = *history
				historyTime = published
			}
		}
	}
	return nil
}

// A checkpoint records what automation saw on a previous pass. The current
// receipt can have changed since then, particularly after a manual republish.
func (c *BatchAutomationCoordinator) checkCurrentTextReceipt(ctx context.Context, s txt.Scope, id string, reusing bool) error {
	draft, err := c.store.GetDraft(ctx, s.Owner, id, textPublishDraftKind, s.BatchID)
	if errors.Is(err, batchfactoryv11.ErrNotFound) {
		if !reusing {
			return nil
		}
		return errors.New("找不到当前文本合集的上传回执，请先核对平台记录")
	}
	if err != nil {
		return err
	}
	var record cp.Record
	if err := json.Unmarshal([]byte(draft.Content), &record); err != nil {
		return err
	}
	if record.Kind != cp.CollectionKindText || record.BookID != s.BookID || record.CollectionID != id {
		return batchfactoryv11.ErrConflict
	}
	if record.Confirmed() {
		return nil
	}
	if !reusing {
		if record.RunID != "" || record.Attempt != 0 {
			return nil
		}
		repo, ok := c.store.(batchfactoryv11.BookStageRunRepository)
		if !ok {
			return batchfactoryv11.ErrUnavailable
		}
		runs, err := repo.ListBookStageRuns(ctx, s.Owner, s.BatchID, s.BookID)
		if err != nil {
			return err
		}
		var latest batchfactoryv11.BookStageRun
		wasPublished := false
		for _, r := range runs {
			if r.Stage != "text_publish" || len(r.InputRevision) <= 64 || r.InputRevision[64:] != id {
				continue
			}
			wasPublished = wasPublished || r.Status == batchfactoryv11.ProductionSucceeded
			if r.Attempt > latest.Attempt {
				latest = r
			}
		}
		if !wasPublished || latest.Status == batchfactoryv11.ProductionRunning && latest.UpdatedAt.After(draft.UpdatedAt) {
			return nil
		}
	}
	if record.Status == "pending" && c.textPublishStatus != nil {
		current, found, err := c.textPublishStatus(ctx, textPublishRequest(s, id))
		if err != nil {
			return err
		}
		if !found || current.BookID != s.BookID || current.CollectionID != id || current.Kind != cp.CollectionKindText {
			return batchfactoryv11.ErrConflict
		}
		record = current
		if record.Confirmed() {
			return nil
		}
	}
	switch record.Status {
	case "pending", "uploading", "upload_pending_confirm":
		return txt.ErrPublishPending
	default:
		return errors.New("当前文本合集尚未成功上传，请核对最新上传记录")
	}
}

func matchingWorkflowPublishAttempt(rec cp.Record, run batchfactoryv11.BookStageRun) bool {
	if rec.CollectionID != run.CollectionID || run.ID == "" {
		return false
	}
	hasRun := rec.RunID != ""
	hasAttempt := rec.Attempt > 0 && run.Attempt > 0
	hasKey := rec.RequestKey != "" && run.RequestID != ""
	if hasRun && rec.RunID != run.ID || hasAttempt && rec.Attempt != run.Attempt || hasKey && rec.RequestKey != run.RequestID {
		return false
	}
	return hasRun || hasAttempt || hasKey
}

// Only routing choices consumed by the image publisher identify this upload attempt.
func workflowPublishSettingsKey(settings batchfactoryv11.SettingsPatch) (string, error) {
	var config n8ComicPublishSettings
	var err error
	if len(settings["comicPublishSettings"]) > 0 {
		config, err = parseN8ComicPublishSettings(settings)
		if err != nil {
			return "", err
		}
	}
	selected, err := json.Marshal([]any{
		config.ProducerAdminName, config.OrganizationID, config.AudioCategoryID, config.AudioCategoryName,
		config.AudioCategorySelectionMode, config.AudioID, config.SpecifiedAudioID,
		config.WorkIDs, config.WorkIDsText, config.WorkMatchMode,
	})
	if err != nil {
		return "", err
	}
	return sensitiveDigest(string(selected)), nil
}

func freezeAutomationTextSettings(entry map[string]any, batch batchfactoryv11.SettingsPatch, book batchfactoryv11.Book) error {
	if batchfactoryv11.EffectiveProductionMode(batch, book.SettingsState.Patch) != "text" {
		return nil
	}
	settings := effectiveTextSettings(batch, book.SettingsState.Patch)
	settings["productionMode"] = json.RawMessage(`"text"`)
	seed, err := automationNewSeed()
	if err != nil {
		return err
	}
	settings["renderUniquenessSeed"] = json.RawMessage(`"` + seed + `"`)
	raw, err := json.Marshal(settings)
	if err != nil {
		return err
	}
	entry["frozenTextSettings"] = string(raw)
	return nil
}

// automationNewSeed 生成每次冻结文本设置时的唯一渲染种子。同一本书的多个
// 版本、多个用户的同书任务都持有不同种子，渲染出的成品字节互不相同，
// N8 端不会再把不同任务的同书图片判成同一张已占用图。
func automationNewSeed() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成渲染种子失败：%w", err)
	}
	return hex.EncodeToString(buf), nil
}

// rotateAutomationTextSeed 给已冻结的文本设置换一颗新种子。用于「重新生成/
// 继续生成」跳过书与撞车自愈：新种子让渲染指纹变化，旧成品会被整本重渲染。
// 没有冻结设置时按首次冻结逻辑补一份（自带新种子）。
func rotateAutomationTextSeed(entry map[string]any, batch batchfactoryv11.SettingsPatch, book batchfactoryv11.Book) error {
	if raw, _ := entry["frozenTextSettings"].(string); raw == "" {
		return freezeAutomationTextSettings(entry, batch, book)
	}
	return automationRotateFrozenSeedJSON(entry)
}

// automationRotateFrozenSeedJSON 只轮换已存在的冻结设置里的种子，不依赖批次与
// 书记录，状态修复路径（撞车自愈）可以直接调用。
func automationRotateFrozenSeedJSON(entry map[string]any) error {
	var frozen batchfactoryv11.SettingsPatch
	data, _ := entry["frozenTextSettings"].(string)
	if err := json.Unmarshal([]byte(data), &frozen); err != nil || frozen == nil {
		return fmt.Errorf("任务保存的文本设置无效")
	}
	seed, err := automationNewSeed()
	if err != nil {
		return err
	}
	frozen["renderUniquenessSeed"] = json.RawMessage(`"` + seed + `"`)
	updated, err := json.Marshal(frozen)
	if err != nil {
		return err
	}
	entry["frozenTextSettings"] = string(updated)
	return nil
}

func automationTextSettings(entry map[string]any, batch batchfactoryv11.Batch, book batchfactoryv11.Book) (batchfactoryv11.SettingsPatch, bool, error) {
	if raw, exists := entry["frozenTextSettings"]; exists {
		var frozen batchfactoryv11.SettingsPatch
		data, ok := raw.(string)
		if !ok || json.Unmarshal([]byte(data), &frozen) != nil || frozen == nil {
			return nil, true, fmt.Errorf("任务保存的文本设置无效")
		}
		return frozen, true, nil
	}
	if batchfactoryv11.EffectiveProductionMode(batch.SettingsState.Patch, book.SettingsState.Patch) != "text" {
		return nil, false, nil
	}
	return effectiveTextSettings(batch.SettingsState.Patch, book.SettingsState.Patch), true, nil
}

func validateAutomationTextSettings(x textRequest) error {
	snap, err := bookTextSnapshot(x)
	if err != nil {
		return err
	}
	_, cover, err := txt.ResolvePageStyle(snap.PageStyle, txt.PageDraft{}, snap.Cover)
	if err != nil {
		return err
	}
	for _, style := range []txt.PageStyle{snap.PageStyle, cover} {
		if err := txt.ValidateWorkflowStyle(style); err != nil {
			return err
		}
	}
	return nil
}

// Both the manual text endpoints and the automation worker use the same prepared
// drafts, render inputs, artifact writer and cryptographic file validation.
func (c *BatchAutomationCoordinator) configureTextWorkflow(repo txt.Repository, files *localartifact.Store) {
	if repo == nil {
		return
	}
	if c.textPublishCollection == nil {
		c.textPublishCollection = repo.GetCollection
	}
	if files == nil || c.textEnsure != nil {
		return
	}
	a := textAPI{c.store, repo, files, c}
	c.textEnsure = func(ctx context.Context, req txt.EnsureRequest) (txt.EnsureResult, error) {
		parentCtx := ctx
		ctx, cancelSetup := context.WithTimeout(ctx, 10*time.Minute)
		defer cancelSetup()
		unlock := c.lockBatchRun(req.Owner, "text-workflow/"+req.BatchID+"/"+req.BookID)
		defer unlock()
		batch, err := c.store.GetBatch(ctx, req.Owner, req.BatchID)
		if err != nil {
			return txt.EnsureResult{Stage: "text_process"}, err
		}
		b, ok := findBatchBookByID(batch, req.BookID)
		if !ok {
			return txt.EnsureResult{Stage: "text_process"}, batchfactoryv11.ErrNotFound
		}
		batch.SettingsState.Patch = req.FrozenSettings
		b.SettingsState.Patch = nil
		x := textRequest{ctx, req.Scope, batch, b, req.FrozenSettings}
		sourceID, _ := json.Marshal([]any{sensitiveDigest(b.TxtText), sensitiveDigest(b.WorkingFrontContent), sensitiveCaptureLimit(b, req.FrozenSettings), batchfactorysensitive.ResolveMode(req.FrozenSettings), batchSensitiveModels(req.FrozenSettings)})
		req.SourceKey = sensitiveDigest(string(sourceID))
		if req.Target == "published" {
			req.PublishSettingsKey, err = workflowPublishSettingsKey(req.FrozenSettings)
			if err != nil {
				return txt.EnsureResult{Stage: "text_publish"}, err
			}
		}
		w := txt.Workflow{Repo: repo, StageTimeout: automationTextStageTimeout}
		var publishAttempt batchfactoryv11.BookStageRun
		if c.textPublish != nil {
			w.Publish = func(ctx context.Context, r txt.EnsureRequest, collection txt.Collection) (bool, error) {
				r.PublishRunID, r.PublishAttempt, r.PublishRequestKey = publishAttempt.ID, publishAttempt.Attempt, publishAttempt.RequestID
				return c.textPublish(ctx, r, collection)
			}
		}
		w.VerifyPublished = func(ctx context.Context, r txt.EnsureRequest, candidate txt.Collection) error {
			return c.checkCurrentTextReceipt(ctx, r.Scope, candidate.ID, true)
		}
		w.Track = func(ctx context.Context, s txt.Scope, checkpoint txt.StageCheckpoint, reuse bool, run func() error) error {
			if checkpoint.Stage == "text_publish" && !req.ForcePublish {
				if err := c.checkCurrentTextReceipt(ctx, s, checkpoint.CollectionID, false); err != nil {
					return err
				}
			}
			return c.stages.TrackTextStage(ctx, s.Owner, s.BatchID, s.BookID, checkpoint.Stage, checkpoint.Fingerprint, checkpoint.CollectionID, reuse, func(attempt batchfactoryv11.BookStageRun) error {
				if checkpoint.Stage == "text_publish" {
					publishAttempt = attempt
				}
				return run()
			}, req.PublishIntentKey)
		}
		// A legacy manual edit may exist only in the text document. Import its
		// authored draft once before approving or reusing upstream production text.
		doc, err := repo.GetDocument(ctx, req.Scope)
		if err != nil && !errors.Is(err, txt.ErrNotFound) {
			return txt.EnsureResult{Stage: "text_process"}, err
		}
		if req.CollectionID == "" && doc.ActiveVersionID != "" {
			v, err := repo.GetVersion(ctx, req.Scope, doc.ActiveVersionID)
			if err != nil {
				return txt.EnsureResult{Stage: "text_process"}, err
			}
			if _, err = a.adoptLegacyPageEdit(x, doc, v); err != nil {
				return txt.EnsureResult{Stage: "text_process"}, err
			}
		}
		w.Process = func(ctx context.Context, req txt.EnsureRequest, verify bool) (out txt.WorkflowProduction, err error) {
			x.Context = ctx
			processed, err := c.batchSensitiveStageFromBook(ctx, req.Owner, x.batch, x.book, req.ForceSensitive, verify)
			if err != nil {
				return out, err
			}
			if processed.SourceMetadata["classificationAfterSensitive"] == true {
				processed, err = c.classifyProductionBook(ctx, req.Owner, req.BatchID, processed, "text")
				if err != nil {
					return out, err
				}
			}
			x.book = processed
			x.book.SettingsState.Patch = nil
			snap, err := bookTextSnapshot(x)
			if err != nil {
				return out, err
			}
			if _, err = a.bgData(x, snap.Background); err != nil {
				return out, err
			}
			snap.SourceVersion = batchfactoryv11.ProductionVersion(processed)
			if snap.SourceVersion == "" {
				return out, txt.ErrConflict
			}
			state := mapOrEmpty(processed.SourceMetadata["batchSensitiveStage"])
			trace, err := json.Marshal(state["changes"])
			if err != nil {
				return out, err
			}
			out.VersionInput = txt.VersionInput{ProductionText: processed.SourceText, SensitiveMode: stringValue(state["mode"]), ChangeTrace: trace}
			out.Snapshot, err = json.Marshal(snap)
			return out, err
		}
		w.Prepare = func(ctx context.Context, req txt.EnsureRequest, prod txt.WorkflowProduction, d txt.Document, reflow bool) error {
			x.Context = ctx
			if d.ID != "" && d.OriginalText != x.book.TxtText {
				return txt.ErrConflict
			}
			var snap textSnapshot
			if err := json.Unmarshal(prod.Snapshot, &snap); err != nil {
				return err
			}
			var prev txt.Version
			if d.ActiveVersionID != "" {
				var err error
				prev, err = repo.GetVersion(ctx, req.Scope, d.ActiveVersionID)
				if err != nil {
					return err
				}
			}
			drafts, err := a.prepareDrafts(x, d, snap, prev, prod.ProductionText, reflow, false)
			if err != nil {
				return err
			}
			_, err = repo.PreparePages(ctx, req.Scope, prod.VersionInput, txt.PaginationUpdate{OriginalText: x.book.TxtText, ExpectedRevision: d.Revision, ConfigSnapshot: prod.Snapshot, Pages: drafts, VerifyProduction: a.productionGuard(x, "")})
			return err
		}
		w.Render = func(ctx context.Context, req txt.EnsureRequest, d txt.Document, p txt.Page) error {
			x.Context = ctx
			input, renderer, err := a.renderInput(x, d, p, p.ID == "", txt.PagePatch{})
			if err != nil {
				return err
			}
			input.AutoContrast = true
			data, mime, err := renderer.Render(ctx, input)
			if err != nil {
				return textLayoutError(err)
			}
			rev := p.Revision
			if p.ID == "" {
				rev = d.Revision
			}
			_, err = a.saveImage(x, p.ID, rev, false, "", data, mime)
			return err
		}
		w.VerifyFile = func(ctx context.Context, artifact txt.PageArtifact, label string) error {
			x.Context = ctx
			return a.verifyArtifactFile(x, artifact, label)
		}
		w.Validate = func(ctx context.Context, _ txt.EnsureRequest, d txt.Document) error {
			x.Context = ctx
			_, err := a.verifyCollectionFiles(x, textInput{VersionID: d.ActiveVersionID, ExpectedRevision: d.Revision, PaginationVersion: d.PaginationVersion})
			return err
		}
		return w.Ensure(parentCtx, req)
	}
}
