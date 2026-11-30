package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	txt "qiantie/backend/internal/batchfactorytext"
	"qiantie/backend/internal/batchfactoryv11"
	cp "qiantie/backend/internal/collectionpublish"
	"qiantie/backend/internal/giantmaterialresolver"
	"qiantie/backend/internal/localartifact"
	"qiantie/backend/internal/novelfetchworkshop"
	"qiantie/backend/internal/prompt"
	"qiantie/backend/internal/storage"
)

type workflowFailSecondPage struct {
	txt.Repository
}

func (r workflowFailSecondPage) SaveSystemPageArtifact(ctx context.Context, s txt.Scope, id string, rev int64, file txt.ArtifactFile) (txt.PageArtifact, error) {
	pages, err := r.ListPages(ctx, s)
	if err != nil {
		return txt.PageArtifact{}, err
	}
	for _, p := range pages {
		if p.ID == id && p.Ordinal == 2 {
			return txt.PageArtifact{}, fmt.Errorf("%w：第二页故障演练", txt.ErrInvalid)
		}
	}
	return r.Repository.SaveSystemPageArtifact(ctx, s, id, rev, file)
}

type staleTextPublishHistory struct {
	scope   txt.Scope
	pending cp.Record
}

func seedStaleTextPublishHistory(t *testing.T, ctx context.Context, store *batchfactoryv11.MySQLStore, version int, tie bool) staleTextPublishHistory {
	t.Helper()
	owner := fmt.Sprintf("history-%d-%t", version, tie)
	b, err := store.CreateBatch(ctx, owner, batchfactoryv11.CreateBatchInput{Title: "升级", Books: []batchfactoryv11.CreateBookInput{{Title: "旧书", SourceMetadata: map[string]any{"textCollectionId": "B"}}}})
	if err != nil {
		t.Fatal(err)
	}
	s := txt.Scope{Owner: owner, BatchID: b.ID, BookID: b.Books[0].ID}
	receipt := func(id string, hour int) cp.Record {
		return cp.Record{Kind: cp.CollectionKindText, BookID: s.BookID, CollectionID: id, IntentID: "intent-" + id, RequestKey: owner + "-" + id, Status: "published", ImageIDs: []int64{9}, CarouselID: 8, PublishedAt: time.Date(2026, 1, 1, hour, 0, 0, 0, time.UTC)}
	}
	raw := func(r cp.Record) {
		if _, err := store.SaveDraft(ctx, owner, batchfactoryv11.Draft{Kind: textPublishDraftKind, Scope: s.BatchID, Key: r.CollectionID, Content: string(mustJSON(r))}); err != nil {
			t.Fatal(err)
		}
	}
	oldB := receipt("B", 1)
	raw(oldB)
	a := receipt("A", 2)
	raw(a)
	if tie {
		raw(receipt("Z", 2))
	}
	pending := cp.Record{Kind: cp.CollectionKindText, BookID: s.BookID, CollectionID: "B", IntentID: "new-B", Status: "pending", RequestKey: owner + "-new-B", LastPublished: &oldB}
	if version == 1200113 {
		raw(pending)
	} else {
		if err := (collectionDraftRecords{store}).Save(ctx, textPublishRequest(s, "B"), pending); err != nil {
			t.Fatal(err)
		}
		m, err := store.GetBatchRuntimeIndex(ctx, owner, s.BatchID)
		if err != nil || m.Books[0].SourceMetadata["textLastPublishedCollectionId"] != "B" {
			t.Fatalf("expected old 1200114 pointer B: %+v %v", m, err)
		}
	}
	return staleTextPublishHistory{s, pending}
}

func (h staleTextPublishHistory) check(t *testing.T, ctx context.Context, store *batchfactoryv11.MySQLStore, status string) {
	t.Helper()
	if status == "failed" {
		h.pending.Status = status
		if err := (collectionDraftRecords{store}).Save(ctx, textPublishRequest(h.scope, "B"), h.pending); err != nil {
			t.Fatal(err)
		}
	}
	idx, err := store.GetBatchRuntimeIndex(ctx, h.scope.Owner, h.scope.BatchID)
	if err != nil {
		t.Fatal(err)
	}
	m := idx.Books[0].SourceMetadata
	out := map[string]any{}
	if err := addWorkflowPublishSummary(ctx, store, h.scope.Owner, h.scope.BatchID, h.scope.BookID, m, nil, out); err != nil {
		t.Fatal(err)
	}
	wantStatus := status
	if wantStatus == "pending" {
		wantStatus = "upload_pending_confirm"
	}
	current := workflowReceiptJSON(out["textPublishRecord"])
	if m["textCollectionId"] != "B" || m["textLastPublishedCollectionId"] != "A" || current["collectionId"] != "B" || current["status"] != wantStatus || workflowReceiptJSON(out["textLastPublishedRecord"])["collectionId"] != "A" {
		t.Fatalf("%s %s: stale history metadata=%v summary=%v", h.scope.Owner, status, m, out)
	}
}

func verifyTextPublishUpgrade(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	migrations := storage.V12Migrations()
	if err := storage.RunMigrations(ctx, db, append(storage.V11Migrations(), migrations[:13]...)); err != nil {
		t.Fatal(err)
	}
	store := batchfactoryv11.NewMySQLStore(db)
	checks := []staleTextPublishHistory{seedStaleTextPublishHistory(t, ctx, store, 1200113, false)}
	const owner = "upgrade<&>"
	batch, err := store.CreateBatch(ctx, owner, batchfactoryv11.CreateBatchInput{Title: "旧数据", Books: []batchfactoryv11.CreateBookInput{{Title: "旧书", SourceMetadata: map[string]any{"textCollectionId": "B"}}}})
	if err != nil {
		t.Fatal(err)
	}
	book := batch.Books[0].ID
	record := func(collection, key, status string, hour int) cp.Record {
		return cp.Record{Kind: cp.CollectionKindText, BookID: book, CollectionID: collection, IntentID: "intent-" + key, RequestKey: key, Status: status, CarouselID: 7, ImageIDs: []int64{8}, PublishedAt: time.Date(2026, 1, 1, hour, 0, 0, 0, time.UTC)}
	}
	save := func(rec cp.Record, history bool) {
		kind, key := textPublishDraftKind, rec.CollectionID
		if history {
			kind += "-history"
			key = archivedPublishKey(rec.CollectionID, rec.RequestKey)
		}
		if _, err := store.SaveDraft(ctx, owner, batchfactoryv11.Draft{Scope: batch.ID, Key: key, Kind: kind, Content: string(mustJSON(rec))}); err != nil {
			t.Fatal(err)
		}
	}
	save(record("older", "shared-legacy", "published", 1), false)
	save(record("older", "other-archive", "published", 2), true)
	save(record("A", "legacy-A", "published", 3), false)
	// The original confirmation may be archived after a later attempt.
	save(record("A", "latest-archived-A", "published", 4), true)
	pending := record("B", "shared-legacy", "pending", 4)
	save(pending, false)
	save(record("failed", "legacy-failed", "failed", 5), false)
	save(record("already-bound", "prior-binding", "failed", 6), false)
	if _, err := store.CreateBookStageRun(ctx, batchfactoryv11.BookStageRun{Owner: owner, BatchID: batch.ID, BookID: book, Stage: "text_publish", Status: batchfactoryv11.ProductionRunning, Attempt: 1, RequestID: "interrupted-stage", InputRevision: strings.Repeat("a", 64) + "scheduled-c"}); err != nil {
		t.Fatal(err)
	}
	if err := storage.RunMigrations(ctx, db, migrations[:14]); err != nil {
		t.Fatal(err)
	}
	checks = append(checks, seedStaleTextPublishHistory(t, ctx, store, 1200114, false))
	scope := func(id string) string { b, _ := json.Marshal([]string{owner, batch.ID, book, id}); return string(b) }
	if err := store.BindTextPublishKeys(ctx, map[string]string{"prior-binding": scope("different")}); err != nil {
		t.Fatal(err)
	}
	if err := storage.RunMigrations(ctx, db, migrations[:15]); err != nil {
		t.Fatal(err)
	}
	checks = append(checks, seedStaleTextPublishHistory(t, ctx, store, 1200115, false))
	correct := seedStaleTextPublishHistory(t, ctx, store, 1200115, true)
	if _, err := db.ExecContext(ctx, `UPDATE batch_factory_v12_book_records SET source_metadata_json=JSON_SET(source_metadata_json,'$.textLastPublishedCollectionId','A') WHERE book_id=?`, correct.scope.BookID); err != nil {
		t.Fatal(err)
	}
	checks = append(checks, correct)
	for range 2 {
		if err := storage.RunMigrations(ctx, db, migrations); err != nil {
			t.Fatal(err)
		}
		for _, h := range checks {
			h.check(t, ctx, store, "pending")
		}
	}
	// Exercise the data correction itself twice as well as the normal ledger replay.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if ok, err := migrations[15].Adopt(ctx, tx); err != nil || !ok {
		t.Fatalf("repeat history correction: %v %v", ok, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, h := range checks {
		h.check(t, ctx, store, "pending")
		h.check(t, ctx, store, "failed")
	}
	for _, key := range []string{"shared-legacy", "prior-binding"} {
		for _, id := range []string{"older", "B", "already-bound", "different"} {
			if err := store.BindTextPublishKeys(ctx, map[string]string{key: scope(id)}); !errors.Is(err, batchfactoryv11.ErrConflict) {
				t.Fatalf("ambiguous binding %s %s: %v", key, id, err)
			}
		}
	}
	if err := store.BindTextPublishKeys(ctx, map[string]string{"interrupted-stage": scope("unrelated")}); !errors.Is(err, batchfactoryv11.ErrConflict) {
		t.Fatalf("unclaimed legacy stage confirmation: %v", err)
	}
	for key, id := range map[string]string{"legacy-A": "A", "other-archive": "older", "fresh-choice": "B", "interrupted-stage": "scheduled-c"} {
		if err := store.BindTextPublishKeys(ctx, map[string]string{key: scope(id)}); err != nil {
			t.Fatal(err)
		}
		if err := store.BindTextPublishKeys(ctx, map[string]string{key: scope("other")}); !errors.Is(err, batchfactoryv11.ErrConflict) {
			t.Fatalf("key %s stolen: %v", key, err)
		}
	}
	for _, status := range []string{"pending", "failed"} {
		if status == "failed" {
			pending.Status = status
			if err := (collectionDraftRecords{store}).Save(ctx, textPublishRequest(txt.Scope{Owner: owner, BatchID: batch.ID, BookID: book}, "B"), pending); err != nil {
				t.Fatal(err)
			}
		}
		idx, err := store.GetBatchRuntimeIndex(ctx, owner, batch.ID)
		if err != nil {
			t.Fatal(err)
		}
		m := idx.Books[0].SourceMetadata
		out := map[string]any{}
		if err := addWorkflowPublishSummary(ctx, store, owner, batch.ID, book, m, nil, out); err != nil {
			t.Fatal(err)
		}
		wantStatus := status
		if status == "pending" {
			wantStatus = "upload_pending_confirm"
		}
		if m["textCollectionId"] != "B" || m["textLastPublishedCollectionId"] != "A" || workflowReceiptJSON(out["textPublishRecord"])["status"] != wantStatus || workflowReceiptJSON(out["textLastPublishedRecord"])["collectionId"] != "A" || workflowReceiptJSON(out["textLastPublishedRecord"])["requestKey"] != "latest-archived-A" {
			t.Fatalf("upgrade status=%s metadata=%v summary=%v", status, m, out)
		}
	}
}

// This full-schema fixture must use its own disposable database; the lighter
// TEXT_REPO_TEST_DSN fixtures intentionally create only a minimal books table.
func TestAutomationTextWorkflowMySQLRestart(t *testing.T) {
	dsn := os.Getenv("TEXT_WORKFLOW_TEST_DSN")
	if dsn == "" {
		t.Skip("set TEXT_WORKFLOW_TEST_DSN to a disposable full-schema database")
	}
	db, err := sql.Open("mysql", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	verifyTextPublishUpgrade(t, ctx, db)
	store := batchfactoryv11.NewMySQLStore(db)
	if err := store.BindTextPublishKeys(ctx, map[string]string{"already-claimed": "scope-a"}); err != nil {
		t.Fatal(err)
	}
	if err := store.BindTextPublishKeys(ctx, map[string]string{"a-new-key": "scope-a", "already-claimed": "scope-b"}); !errors.Is(err, batchfactoryv11.ErrConflict) {
		t.Fatalf("global binding conflict: %v", err)
	}
	if err := store.BindTextPublishKeys(ctx, map[string]string{"a-new-key": "scope-b", "already-claimed": "scope-a"}); err != nil {
		t.Fatalf("partial binding commit: %v", err)
	}
	settings := batchfactoryv11.SettingsPatch{"productionMode": mustJSON("text"), "sensitiveMode": mustJSON("off"), "textPageTarget": mustJSON(6)}
	original := "第一段文字。\n第二段文字。\n第三段文字。"
	b, err := store.CreateBatch(ctx, "workflow-test", batchfactoryv11.CreateBatchInput{Title: "文本自动任务", InitialBatchSettings: settings, Books: []batchfactoryv11.CreateBookInput{{Title: "测试书", SourceText: original, TxtText: original, SourceMetadata: map[string]any{"rawSourceStatus": "verified"}}}})
	if err != nil {
		t.Fatal(err)
	}
	scope := txt.Scope{Owner: "workflow-test", BatchID: b.ID, BookID: b.Books[0].ID}
	req := txt.EnsureRequest{Scope: scope, FrozenSettings: settings, Target: "collection"}
	files := localartifact.NewStore(t.TempDir(), 32<<20)
	repo := txt.NewMySQLRepository(db)
	coordinator := func(r txt.Repository) *BatchAutomationCoordinator {
		c := NewBatchAutomationCoordinator(store, nil, &batchfactoryv11.BookStageService{Store: store}, nil, nil, nil, nil, nil, time.Now)
		c.configureTextWorkflow(r, files)
		return c
	}
	result, err := coordinator(workflowFailSecondPage{repo}).textEnsure(ctx, req)
	if err == nil || result.Stage != "text_render" || !strings.Contains(err.Error(), "第 2 页") {
		t.Fatalf("first run=%+v err=%v", result, err)
	}
	doc, err := repo.GetDocument(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	pages, err := repo.ListPages(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(pages) != 3 || doc.CoverArtifactID == "" || pages[0].ActiveArtifactID == "" || pages[1].ActiveArtifactID != "" || pages[2].ActiveArtifactID == "" {
		t.Fatalf("partial render doc=%+v pages=%+v", doc, pages)
	}
	arts, err := repo.ListArtifacts(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]txt.ArtifactFile{}
	for _, art := range arts {
		byID[art.ID] = art.ArtifactFile
	}
	locked, err := repo.LockPageArtifact(ctx, scope, pages[0].ID, pages[0].Revision, byID[pages[0].ActiveArtifactID])
	if err != nil {
		t.Fatal(err)
	}
	doc, err = repo.GetDocument(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	cover, err := repo.SaveCover(ctx, scope, doc.Revision, byID[doc.CoverArtifactID], true)
	if err != nil {
		t.Fatal(err)
	}
	var collection string
	for range 2 {
		result, err = coordinator(repo).textEnsure(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		if collection != "" && collection != result.Collection.ID {
			t.Fatalf("duplicate collection %s %s", collection, result.Collection.ID)
		}
		collection = result.Collection.ID
		items := result.Collection.Items
		if len(items) != 3 || items[0].ArtifactID != locked.ID || items[1].ArtifactID == "" || items[2].ArtifactID != pages[2].ActiveArtifactID || result.Collection.CoverArtifactID != cover.ID {
			t.Fatalf("unexpected collection %+v", result.Collection)
		}
	}
	runs, err := store.ListBookStageRuns(ctx, scope.Owner, scope.BatchID, scope.BookID)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[batchfactoryv11.BookStage]int{}
	for _, r := range runs {
		counts[r.Stage]++
	}
	if counts["text_process"] != 1 || counts["text_paginate"] != 1 || counts["text_render"] != 2 || counts["text_validate"] != 1 || counts["text_collection"] != 1 {
		t.Fatalf("persisted attempts %+v", counts)
	}
	t.Logf("book=%s pages=%d collection=%s stageAttempts=%v", scope.BookID, len(result.Collection.Items), collection, counts)
	ready := result.Collection
	// Delete one file and flip one byte in a second file without changing its size.
	if err := files.Remove(ready.Items[1].StorageRef); err != nil {
		t.Fatal(err)
	}
	corrupt := func(ref string) {
		t.Helper()
		f, err := files.OpenContext(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		path := f.Name()
		f.Close()
		data, err := os.ReadFile(path)
		if err != nil || len(data) == 0 {
			t.Fatalf("open image: %v", err)
		}
		data[0] ^= 1
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	corrupt(ready.Items[2].StorageRef)
	pinned := req
	pinned.Target, pinned.CollectionID = "published", ready.ID
	if _, err := coordinator(repo).textEnsure(ctx, pinned); !errors.Is(err, txt.ErrNotReady) {
		t.Fatalf("broken pinned upload: %v", err)
	}
	ensure := func() txt.Collection {
		t.Helper()
		out, err := coordinator(repo).textEnsure(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		return out.Collection
	}
	fixed := ensure()
	if fixed.ID == ready.ID || fixed.Items[0] != ready.Items[0] || fixed.CoverArtifactID != cover.ID || fixed.Items[1].ArtifactID == ready.Items[1].ArtifactID || fixed.Items[2].ArtifactID == ready.Items[2].ArtifactID {
		t.Fatalf("damaged pages were not individually repaired: old=%+v new=%+v", ready, fixed)
	}
	if again := ensure(); again.ID != fixed.ID {
		t.Fatalf("restart duplicated repaired collection: %s %s", fixed.ID, again.ID)
	}
	doc, err = repo.GetDocument(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	if err = repo.RestoreCover(ctx, scope, doc.Revision); err != nil {
		t.Fatal(err)
	}
	systemCover := ensure()
	arts, err = repo.ListArtifacts(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	for _, art := range arts {
		if art.ID == systemCover.CoverArtifactID {
			corrupt(art.StorageRef)
		}
	}
	fixedCover := ensure()
	if fixedCover.ID == systemCover.ID || fixedCover.CoverArtifactID == systemCover.CoverArtifactID || !reflect.DeepEqual(fixedCover.Items, fixed.Items) {
		t.Fatalf("cover-only recovery: %+v", fixedCover)
	}
	uploads := 0
	records := collectionDraftRecords{store}
	confirm := func(ctx context.Context, r txt.EnsureRequest, col txt.Collection) (bool, error) {
		uploads++
		rec := cp.Record{Kind: cp.CollectionKindText, BookID: r.BookID, CollectionID: col.ID, RunID: r.PublishRunID, Attempt: r.PublishAttempt, RequestKey: r.PublishRequestKey, IntentID: r.PublishRequestKey, Status: "published", CarouselID: int64(uploads), ImageIDs: []int64{9}}
		return true, records.Save(ctx, textPublishRequest(scope, col.ID), rec)
	}
	publish := func(otherProfileName, category string) {
		t.Helper()
		settings["publishSettings"] = mustJSON(map[string]any{"websiteProfileId": "selected", "bookCategory": category, "websiteProfiles": []any{map[string]any{"id": "selected"}, map[string]any{"id": "other", "name": otherProfileName}}})
		settings["comicPublishSettings"] = mustJSON(map[string]any{"organizationId": "organization-1"})
		publishReq := req
		publishReq.Target = "published"
		c := coordinator(repo)
		c.textPublish = confirm
		out, err := c.textEnsure(ctx, publishReq)
		if err != nil || !out.Published || out.Collection.ID != fixedCover.ID {
			t.Fatalf("publish: %+v %v", out, err)
		}
	}
	publish("原名", "历史")
	publish("目录同步后的新名称", "历史")
	if uploads != 1 {
		t.Fatalf("unselected profile triggered %d uploads", uploads)
	}
	publish("目录同步后的新名称", "科幻")
	if uploads != 2 {
		t.Fatalf("selected category did not trigger another attempt: %d", uploads)
	}
	confirmedRepublish := func(intent string, force bool) {
		t.Helper()
		c := coordinator(repo)
		c.textPublish = func(_ context.Context, r txt.EnsureRequest, col txt.Collection) (bool, error) {
			if col.ID != fixedCover.ID || r.ForcePublish != force || r.PublishRequestKey == "" {
				t.Fatalf("wrong scoped upload: %+v %s", r, col.ID)
			}
			return confirm(ctx, r, col)
		}
		r := req
		r.Target, r.CollectionID, r.PublishIntentKey, r.ForcePublish = "published", fixedCover.ID, intent, force
		if out, err := c.textEnsure(ctx, r); err != nil || !out.Published {
			t.Fatalf("pinned publish: %+v %v", out, err)
		}
	}
	confirmedRepublish("", false)
	confirmedRepublish("first-confirmation", true)
	confirmedRepublish("first-confirmation", true) // Restart after the stage succeeded, before the job cleared its flag.
	confirmedRepublish("second-confirmation", true)
	if uploads != 4 {
		t.Fatalf("two confirmations should create two additional uploads, got %d total", uploads)
	}
	// A later manual attempt is authoritative even when automation has a successful checkpoint.
	manual := cp.Record{Kind: cp.CollectionKindText, BookID: scope.BookID, CollectionID: fixedCover.ID, IntentID: "manual-same", RequestKey: "manual-same", Status: "pending"}
	prev, _, err := records.Load(ctx, textPublishRequest(scope, fixedCover.ID))
	if err != nil {
		t.Fatal(err)
	}
	manual.LastPublished = &prev
	r := req
	r.Target, r.CollectionID = "published", fixedCover.ID
	for _, state := range []string{"pending", "uploading", "failed"} {
		manual.Status = state
		if err := records.Save(ctx, textPublishRequest(scope, fixedCover.ID), manual); err != nil {
			t.Fatal(err)
		}
		c := coordinator(repo)
		c.textPublish = confirm
		result, err := c.textEnsure(ctx, r)
		if result.Published || err == nil || (state != "failed" && !errors.Is(err, txt.ErrPublishPending)) || uploads != 4 {
			t.Fatalf("manual %s masked: %+v %v calls=%d", state, result, err, uploads)
		}
	}
	// Upgrade an existing book whose sole pointer predates the history field.
	if _, err := db.ExecContext(ctx, `UPDATE batch_factory_v12_book_records SET source_metadata_json=JSON_REMOVE(source_metadata_json,'$.textLastPublishedCollectionId') WHERE book_id=?`, scope.BookID); err != nil {
		t.Fatal(err)
	}
	manual.CollectionID, manual.IntentID, manual.LastPublished = fixed.ID, "manual-other", nil
	for _, state := range []string{"pending", "failed", "published"} {
		manual.Status = state
		if state == "published" {
			manual.CarouselID = 77
			manual.ImageIDs = []int64{88}
		}
		if err := records.Save(ctx, textPublishRequest(scope, fixed.ID), manual); err != nil {
			t.Fatal(err)
		}
		index, err := store.GetBatchRuntimeIndex(ctx, scope.Owner, scope.BatchID)
		if err != nil {
			t.Fatal(err)
		}
		meta := index.Books[0].SourceMetadata
		last := fixedCover.ID
		if state == "published" {
			last = fixed.ID
		}
		if meta["textCollectionId"] != fixed.ID || meta["textLastPublishedCollectionId"] != last {
			t.Fatalf("%s: pointers %+v", state, meta)
		}
		out := map[string]any{}
		if err := addWorkflowPublishSummary(ctx, store, scope.Owner, scope.BatchID, scope.BookID, meta, nil, out); err != nil {
			t.Fatal(err)
		}
		if workflowReceiptJSON(out["textPublishRecord"])["collectionId"] != fixed.ID || workflowReceiptJSON(out["textLastPublishedRecord"])["collectionId"] != last {
			t.Fatalf("%s: summary %+v", state, out)
		}
	}
	// A rejected current write must also roll back its archived receipt and book pointers.
	archive := batchfactoryv11.Draft{Kind: textPublishDraftKind + "-history", Scope: scope.BatchID, Key: "rollback-history", Content: "{}"}
	bad := batchfactoryv11.Draft{Kind: textPublishDraftKind, Scope: scope.BatchID, Key: strings.Repeat("k", 1024), Content: "{}"}
	probe := manual
	probe.CollectionID = bad.Key
	if err := store.SaveTextPublishReceipt(ctx, scope.Owner, probe, bad, &archive); err == nil {
		t.Fatal("oversized draft succeeded")
	}
	if _, err := store.GetDraft(ctx, scope.Owner, archive.Key, archive.Kind, archive.Scope); !errors.Is(err, batchfactoryv11.ErrNotFound) {
		t.Fatalf("archive leaked: %v", err)
	}
	index, err := store.GetBatchRuntimeIndex(ctx, scope.Owner, scope.BatchID)
	if err != nil || index.Books[0].SourceMetadata["textLastPublishedCollectionId"] != fixed.ID || index.Books[0].SourceMetadata["textCollectionId"] != fixed.ID {
		t.Fatalf("failed write changed pointers: %+v %v", index.Books, err)
	}
	if err := files.Remove(locked.StorageRef); err != nil {
		t.Fatal(err)
	}
	out, err := coordinator(repo).textEnsure(ctx, req)
	if !errors.Is(err, txt.ErrNotReady) || !strings.Contains(err.Error(), "锁定") || out.Collection.ID != "" {
		t.Fatalf("locked missing upload: %+v %v", out, err)
	}
	pages, err = repo.ListPages(ctx, scope)
	if err != nil || !pages[0].Locked || pages[0].ActiveArtifactID != locked.ID {
		t.Fatalf("changed locked page: %+v %v", pages, err)
	}
	t.Logf("repaired pages collection=%s repaired cover collection=%s selected mapping uploads=%d", fixed.ID, fixedCover.ID, uploads)
}

func workflowReceiptJSON(v any) map[string]any {
	data, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return out
}
func TestAutomationTextPublishPendingResumesSameAttemptAndSeparatesHistory(t *testing.T) {
	ctx := context.Background()
	s := batchfactoryv11.NewMemoryStore()
	b := preflightComicBatch(t, s, 1, 0)
	book := b.Books[0]
	settingsKey := "previous-fingerprint-format"
	run := func(result error) (started batchfactoryv11.BookStageRun) {
		service := &batchfactoryv11.BookStageService{Store: s}
		err := service.TrackTextStage(ctx, "alice", b.ID, book.ID, "text_publish", settingsKey, "collection", false, func(r batchfactoryv11.BookStageRun) error { started = r; return result })
		if !errors.Is(err, result) {
			t.Fatal(err)
		}
		return started
	}
	first := run(txt.ErrPublishPending)
	settingsKey = "fingerprint-of-selected-profile"
	recovered := run(nil)
	if first.ID != recovered.ID || first.Attempt != recovered.Attempt {
		t.Fatalf("new intent on restart %+v %+v", first, recovered)
	}
	second := run(txt.ErrPublishPending)
	if second.ID == first.ID || second.Attempt != 2 {
		t.Fatalf("new attempt missing %+v", second)
	}
	prev := map[string]any{"kind": "text", "bookId": book.ID, "collectionId": "collection", "status": "published", "carouselId": 12, "imageIds": []int{9}, "runId": first.ID, "attempt": first.Attempt}
	present := map[string]any{"kind": "text", "bookId": book.ID, "collectionId": "collection", "status": "pending", "runId": second.ID, "attempt": second.Attempt, "requestKey": second.RequestID, "lastPublished": prev}
	save := func(record map[string]any) {
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		_, err = s.SaveDraft(ctx, "alice", batchfactoryv11.Draft{Kind: "n8-text-publish", Key: "collection", Scope: b.ID, Content: string(data)})
		if err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]any {
		service := &batchfactoryv11.BookStageService{Store: s}
		summary, err := service.Summary(ctx, "alice", b.ID, book.ID)
		if err != nil {
			t.Fatal(err)
		}
		var current batchfactoryv11.BookStageRun
		for _, r := range summary.Runs {
			if r.Attempt > current.Attempt {
				current = r
			}
		}
		if current.Status != batchfactoryv11.ProductionRunning || current.RequestID == "collection" || current.CollectionID != "collection" {
			t.Fatalf("wrong projection %+v", current)
		}
		out := map[string]any{}
		if err := addWorkflowPublishSummary(ctx, s, "alice", b.ID, book.ID, nil, summary.Runs, out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	save(prev)
	snapshot := read()
	if snapshot["textPublishRecord"] != nil || workflowReceiptJSON(snapshot["textLastPublishedRecord"])["runId"] != first.ID {
		t.Fatalf("old receipt relabeled %+v", snapshot)
	}
	save(present)
	snapshot = read()
	if workflowReceiptJSON(snapshot["textPublishRecord"])["status"] != "upload_pending_confirm" || workflowReceiptJSON(snapshot["textLastPublishedRecord"])["runId"] != first.ID {
		t.Fatalf("pending receipt lost %+v", snapshot)
	}
	for _, field := range []string{"requestKey", "attempt"} {
		original := present[field]
		if field == "requestKey" {
			present[field] = first.RequestID
		} else {
			present[field] = first.Attempt
		}
		save(present)
		if got := read(); got["textPublishRecord"] != nil || workflowReceiptJSON(got["textLastPublishedRecord"])["runId"] != first.ID {
			t.Fatalf("conflicting %s matched current run: %+v", field, got)
		}
		present[field] = original
	}
}

func TestAutomationTextManualPublishSummaryUsesBookCollection(t *testing.T) {
	ctx := context.Background()
	s := batchfactoryv11.NewMemoryStore()
	b := preflightComicBatch(t, s, 1, 0)
	id := b.Books[0].ID
	for _, status := range []string{"pending", "published"} {
		data, _ := json.Marshal(map[string]any{"kind": "text", "bookId": id, "collectionId": "manual-collection", "status": status, "carouselId": 12, "imageIds": []int{55}})
		_, err := s.SaveDraft(ctx, "alice", batchfactoryv11.Draft{Kind: "n8-text-publish", Key: "manual-collection", Scope: b.ID, Content: string(data)})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]any{}
		if err := addWorkflowPublishSummary(ctx, s, "alice", b.ID, id, map[string]any{"textCollectionId": "manual-collection"}, nil, out); err != nil {
			t.Fatal(err)
		}
		rec := workflowReceiptJSON(out["textPublishRecord"])
		if rec["collectionId"] != "manual-collection" || out["runs"] != nil || rec["runId"] != nil {
			t.Fatalf("manual receipt %+v", out)
		}
		if (out["textLastPublishedRecord"] != nil) != (status == "published") {
			t.Fatal(out)
		}
	}
}

func TestAutomationTextNewerManualReceiptSupersedesFinishedRun(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch := preflightComicBatch(t, store, 1, 0)
	bookID := batch.Books[0].ID
	ended := time.Now().Add(-time.Hour)
	old := batchfactoryv11.BookStageRun{ID: "run-1", Stage: "text_publish", Attempt: 1, RequestID: "key-1", CollectionID: "auto", Status: batchfactoryv11.ProductionSucceeded, UpdatedAt: ended}
	saved := func(id string, receipt map[string]any) {
		receipt["kind"], receipt["bookId"], receipt["collectionId"] = "text", bookID, id
		raw, err := json.Marshal(receipt)
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.SaveDraft(ctx, "alice", batchfactoryv11.Draft{Key: id, Kind: "n8-text-publish", Scope: batch.ID, Content: string(raw)})
		if err != nil {
			t.Fatal(err)
		}
	}
	saved("auto", map[string]any{"runId": "run-1", "attempt": 1, "requestKey": "key-1", "carouselId": 1, "imageIds": []int{9}, "status": "published"})
	read := func(runs ...batchfactoryv11.BookStageRun) map[string]any {
		out := map[string]any{}
		if err := addWorkflowPublishSummary(ctx, store, "alice", batch.ID, bookID, map[string]any{"textCollectionId": "manual"}, runs, out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, status := range []string{"pending", "failed", "published"} {
		saved("manual", map[string]any{"intentId": "manual-intent", "requestKey": "manual-key", "carouselId": 2, "imageIds": []int{7}, "status": status})
		out := read(old)
		rec := workflowReceiptJSON(out["textPublishRecord"])
		want := status
		if status == "pending" {
			want = "upload_pending_confirm"
		}
		history := "auto"
		if status == "published" {
			history = "manual"
		}
		if out["textPublishSource"] != "manual" || rec["status"] != want || rec["collectionId"] != "manual" || rec["runId"] != nil || workflowReceiptJSON(out["textLastPublishedRecord"])["collectionId"] != history {
			t.Fatalf("%s: %+v", status, out)
		}
	}
	for _, state := range []batchfactoryv11.ProductionState{batchfactoryv11.ProductionRunning, batchfactoryv11.ProductionSucceeded, batchfactoryv11.ProductionFailed} {
		newest := old
		newest.ID = "run-2"
		newest.RequestID = "key-2"
		newest.Attempt = 2
		newest.Status = state
		newest.UpdatedAt = time.Now().Add(time.Hour)
		if out := read(old, newest); out["textPublishSource"] == "manual" || out["textPublishRecord"] != nil {
			t.Fatalf("manual receipt hid newer automatic %s: %+v", state, out)
		}
	}
	// Reusing the very same remote upload binds a new current run, but keeps the original manual receipt identity.
	manual := map[string]any{"kind": "text", "bookId": bookID, "collectionId": "auto", "intentId": "same-remote", "requestKey": "manual-request", "carouselId": 1, "imageIds": []int{9}, "status": "published", "publishedAt": ended.Add(time.Hour * 2)}
	saved("auto", map[string]any{"runId": old.ID, "attempt": old.Attempt, "requestKey": old.RequestID, "intentId": "same-remote", "carouselId": 1, "imageIds": []int{9}, "status": "published", "lastPublished": manual})
	rebound := old
	rebound.Status = batchfactoryv11.ProductionRunning
	rebound.UpdatedAt = time.Now().Add(time.Hour)
	out := read(rebound)
	current, historical := workflowReceiptJSON(out["textPublishRecord"]), workflowReceiptJSON(out["textLastPublishedRecord"])
	if current["runId"] != old.ID || historical["runId"] != nil || historical["requestKey"] != "manual-request" {
		t.Fatalf("rebound receipt replaced original manual identity: %+v", out)
	}
	// Even with a more recent write timestamp, a receipt that identifies an old
	// automatic attempt cannot become the manual result by changing the pointer.
	saved("manual", map[string]any{"runId": "old-auto-id", "attempt": 7, "status": "pending", "requestKey": "previous-key"})
	if out := read(old); out["textPublishSource"] == "manual" {
		t.Fatalf("claimed historic automatic receipt as manual: %+v", out)
	}
}

func TestAutomationTextFailureIsolatedAndFrozenSettings(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch := preflightComicBatch(t, store, 2, 0)
	batch = savePreflightBatchSettings(t, store, batch, batchfactoryv11.SettingsPatch{"productionMode": json.RawMessage(`"text"`), "textFontSize": json.RawMessage("900")})
	coord := preflightCoordinator(t, store, &batchfactoryv11.BookStageService{Store: store})
	broken := batch.Books[0].ID
	coord.textEnsure = func(_ context.Context, req txt.EnsureRequest) (txt.EnsureResult, error) {
		if string(req.FrozenSettings["textFontSize"]) != "44" || req.Target != "collection" {
			return txt.EnsureResult{}, errors.New("任务配置已变化")
		}
		if req.BookID == broken {
			return txt.EnsureResult{Stage: "text_render"}, errors.New("第 2 页渲染失败")
		}
		return txt.EnsureResult{Stage: "text_collection", Collection: txt.Collection{ID: "ready-id"}}, nil
	}
	entries := map[string]any{}
	for _, book := range batch.Books {
		entries[book.ID] = map[string]any{"bookId": book.ID, "status": "queued", "stage": "queued", "frozenTextSettings": `{"productionMode":"text","textFontSize":44}`}
	}
	job := map[string]any{"id": "text-job", "owner": "alice", "batchId": batch.ID, "state": "running", "runMode": "video_no_submit", "books": entries}
	coord.run(ctx, 0, "alice", batch.ID, "text-job", job, batch)
	bad := mapOrEmpty(entries[broken])
	good := mapOrEmpty(entries[batch.Books[1].ID])
	if bad["status"] != "failed" || bad["stage"] != "text_render" || good["status"] != "completed" || good["textCollectionId"] != "ready-id" {
		t.Fatalf("bad=%v good=%v", bad, good)
	}
	if issues := coord.automationBookPreflightIssues(ctx, "alice", batch, batch.Books[0], "video_no_submit", true); len(issues) == 0 || issues[0].Code != "text_render_settings_invalid" {
		t.Fatalf("invalid font passed preflight: %+v", issues)
	}
}

func TestAutomationTextCheckpointSurvivesNewStageService(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch := preflightComicBatch(t, store, 1, 0)
	calls := 0
	for i := 0; i < 2; i++ {
		service := &batchfactoryv11.BookStageService{Store: store}
		if err := service.TrackTextStage(ctx, "alice", batch.ID, batch.Books[0].ID, "text_render", "key", "", true, func(batchfactoryv11.BookStageRun) error { calls++; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	service := &batchfactoryv11.BookStageService{Store: store}
	failure := errors.New("回读待确认")
	err := service.TrackTextStage(ctx, "alice", batch.ID, batch.Books[0].ID, "text_publish", "mapping", "exact-collection", false, func(batchfactoryv11.BookStageRun) error { return failure })
	if !errors.Is(err, failure) {
		t.Fatal(err)
	}
	summary, err := service.Summary(ctx, "alice", batch.ID, batch.Books[0].ID)
	if err != nil || summary.LastFailed == nil || summary.LastFailed.CollectionID != "exact-collection" {
		t.Fatalf("publish retry scope: %+v %v", summary, err)
	}
	if calls != 1 {
		t.Fatalf("render ran %d times across restart", calls)
	}
}

func TestComicGenerationFailureStageSeparatesAssetImageFailures(t *testing.T) {
	stage, detail := comicGenerationFailureStage(errors.New("漫画资产图生成失败: temporary upstream failure"))
	if stage != "comic_asset_images" || detail != "漫画资产参考图生成失败" {
		t.Fatalf("asset image failure = %q / %q", stage, detail)
	}
	stage, detail = comicGenerationFailureStage(errors.New("当前漫画页生成失败"))
	if stage != "comic_images" || detail != "整本漫画出图失败" {
		t.Fatalf("page image failure = %q / %q", stage, detail)
	}
	missingAssetErr := errors.New("漫画资产图未全部写回（剩余 2 个资产）")
	stage, detail = comicGenerationFailureStage(missingAssetErr)
	if stage != "comic_asset_images" || detail != "漫画资产参考图生成失败" {
		t.Fatalf("missing asset image = %q / %q", stage, detail)
	}
	if !comicMissingAssetError(missingAssetErr) || comicMissingAssetError(errors.New("整本漫画出图失败")) {
		t.Fatal("only a real missing-asset error should trigger the backoff retry")
	}
}

func TestAcknowledgeComicRetryClearsQueuedMarker(t *testing.T) {
	entry := map[string]any{"status": "running", "retryRequested": true}

	acknowledgeComicRetry(entry)

	if _, ok := entry["retryRequested"]; ok {
		t.Fatalf("comic retry marker should be cleared after worker pickup: %#v", entry)
	}
}

func TestCompletedAutomationJobWithDueComicRetryCanBeRecovered(t *testing.T) {
	now := time.Date(2026, 11, 1, 10, 36, 0, 0, time.UTC)
	job := map[string]any{
		"state": "completed",
		"books": map[string]any{
			"book-retrying": map[string]any{
				"status":         "running",
				"retryRequested": true,
				"retryReason":    "content_policy",
				"retryAt":        "2026-11-01T10:35:22Z",
			},
			"book-ready": map[string]any{"status": "completed"},
		},
	}
	if !automationHasDueRetry(job, now) {
		t.Fatal("a completed job with a due book retry must be eligible for recovery")
	}

	entry := job["books"].(map[string]any)["book-retrying"].(map[string]any)
	entry["retryAt"] = "2026-11-01T10:40:00Z"
	if automationHasDueRetry(job, now) {
		t.Fatal("a retry that is not due must not reopen a completed job")
	}
}

func TestFailedAutomationJobWithDueComicRetryCanBeRecovered(t *testing.T) {
	now := time.Date(2026, 11, 1, 10, 36, 0, 0, time.UTC)
	job := map[string]any{
		"state": "failed",
		"books": map[string]any{
			"book-retrying": map[string]any{
				"status":         "running",
				"retryRequested": true,
				"retryReason":    "content_policy",
				"retryAt":        "2026-11-01T10:35:22Z",
			},
		},
	}
	if !automationJobRetryDispatchDue(job, now) {
		t.Fatal("a failed job with a due book retry must be resumed automatically")
	}
}

func TestComicAutomationRetriesTransientGenerationUpToThreeTimes(t *testing.T) {
	now := time.Date(2026, 10, 30, 10, 0, 0, 0, time.UTC)
	coordinator := &BatchAutomationCoordinator{now: func() time.Time { return now }}
	entry := map[string]any{"status": "running", "stage": "comic_images"}
	persisted := 0
	attempts := 0
	collection, err := coordinator.generateComicWithRetry(
		context.Background(),
		entry,
		func() { persisted++ },
		func(context.Context) (batchfactoryv11.ComicCollection, error) {
			attempts++
			if attempts < 3 {
				return batchfactoryv11.ComicCollection{}, errors.New("temporary upstream failure")
			}
			return batchfactoryv11.ComicCollection{ID: "collection-1"}, nil
		},
		func(context.Context, time.Duration) error { return nil },
	)
	if err != nil || collection.ID != "collection-1" {
		t.Fatalf("collection=%#v err=%v, want success after retry", collection, err)
	}
	if attempts != 3 || persisted != 4 {
		t.Fatalf("attempts=%d persisted=%d, want 3 attempts and 4 retry state updates", attempts, persisted)
	}
	if entry["retryCount"] != 2 {
		t.Fatalf("retryCount=%#v, want 2", entry["retryCount"])
	}
	if _, ok := entry["retryAt"]; ok {
		t.Fatalf("retryAt should be cleared after success: %#v", entry)
	}
}

func TestComicAutomationClearsRetryScheduleBeforeRetryAttempt(t *testing.T) {
	coordinator := &BatchAutomationCoordinator{now: time.Now}
	entry := map[string]any{"status": "running", "stage": "comic_images"}
	attempts := 0
	_, err := coordinator.generateComicWithRetry(
		context.Background(),
		entry,
		func() {},
		func(context.Context) (batchfactoryv11.ComicCollection, error) {
			attempts++
			if attempts == 1 {
				return batchfactoryv11.ComicCollection{}, errors.New("temporary upstream failure")
			}
			if _, exists := entry["retryAt"]; exists {
				t.Fatalf("retry attempt must not retain the old retryAt: %#v", entry)
			}
			return batchfactoryv11.ComicCollection{ID: "collection-2"}, nil
		},
		func(context.Context, time.Duration) error { return nil },
	)
	if err != nil || attempts != 2 {
		t.Fatalf("err=%v attempts=%d, want one retry and a successful second attempt", err, attempts)
	}
}

func TestComicAutomationDoesNotRetryConfigurationErrors(t *testing.T) {
	coordinator := &BatchAutomationCoordinator{now: time.Now}
	entry := map[string]any{"status": "running", "stage": "comic_images"}
	attempts := 0
	_, err := coordinator.generateComicWithRetry(
		context.Background(),
		entry,
		func() {},
		func(context.Context) (batchfactoryv11.ComicCollection, error) {
			attempts++
			return batchfactoryv11.ComicCollection{}, fmt.Errorf("%w: 图片提示词缺失", batchfactoryv11.ErrConflict)
		},
		func(context.Context, time.Duration) error {
			t.Fatal("configuration error must not wait for retry")
			return nil
		},
	)
	if err == nil || attempts != 1 {
		t.Fatalf("err=%v attempts=%d, want one non-retryable attempt", err, attempts)
	}
	if !retryableComicAutomationError(fmt.Errorf("%w: 当前漫画页已有生成任务，请等待完成后再重新生成", batchfactoryv11.ErrConflict)) {
		t.Fatal("temporary page-generation conflict should be retried")
	}
}

func TestComicAutomationDoesNotRetryPermanentProviderHTTPFailures(t *testing.T) {
	for _, status := range []int{400, 401, 402, 403, 404, 422} {
		err := fmt.Errorf("temporary upstream failure: image provider returned HTTP %d: balance pre-deduction insufficient", status)
		if retryableComicAutomationError(err) {
			t.Fatalf("HTTP %d provider rejection must stop without retry", status)
		}
	}
	for _, status := range []int{408, 429, 500, 502, 503} {
		err := fmt.Errorf("temporary upstream failure: image provider returned HTTP %d", status)
		if !retryableComicAutomationError(err) {
			t.Fatalf("HTTP %d may be transient and should remain retryable", status)
		}
	}
}

func TestComicAutomationCallsProviderOnceForHTTP403(t *testing.T) {
	coordinator := &BatchAutomationCoordinator{now: time.Now}
	entry := map[string]any{"status": "running", "stage": "comic_images"}
	attempts := 0
	_, err := coordinator.generateComicWithRetry(
		context.Background(),
		entry,
		func() {},
		func(context.Context) (batchfactoryv11.ComicCollection, error) {
			attempts++
			return batchfactoryv11.ComicCollection{}, errors.New("temporary upstream failure: image provider returned HTTP 403: balance pre-deduction insufficient")
		},
		func(context.Context, time.Duration) error {
			t.Fatal("HTTP 403 must not schedule a retry")
			return nil
		},
	)
	if err == nil || attempts != 1 {
		t.Fatalf("err=%v attempts=%d, want one provider call and a terminal error", err, attempts)
	}
	if _, ok := entry["retryAt"]; ok {
		t.Fatalf("terminal provider rejection must not retain a retry schedule: %#v", entry)
	}
}

func TestComicAutomationClearsRetryScheduleAfterFinalFailure(t *testing.T) {
	coordinator := &BatchAutomationCoordinator{now: time.Now}
	entry := map[string]any{"status": "running", "stage": "comic_images"}
	attempts := 0
	_, err := coordinator.generateComicWithRetry(
		context.Background(),
		entry,
		func() {},
		func(context.Context) (batchfactoryv11.ComicCollection, error) {
			attempts++
			return batchfactoryv11.ComicCollection{}, fmt.Errorf("%w: 当前漫画页已有生成任务，请等待完成后再重新生成", batchfactoryv11.ErrConflict)
		},
		func(context.Context, time.Duration) error { return nil },
	)
	if err == nil || attempts != comicAutomaticRetryLimit {
		t.Fatalf("err=%v attempts=%d, want terminal failure after %d attempts", err, attempts, comicAutomaticRetryLimit)
	}
	if _, ok := entry["retryAt"]; ok {
		t.Fatalf("terminal comic failure must not retain a future retry timestamp: %#v", entry)
	}
}

func TestComicAutomationStopsRetryingAfterOverallContextDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	coordinator := &BatchAutomationCoordinator{now: time.Now}
	entry := map[string]any{"status": "running", "stage": "comic_images"}
	attempts := 0
	_, err := coordinator.generateComicWithRetry(
		ctx,
		entry,
		func() {},
		func(attemptCtx context.Context) (batchfactoryv11.ComicCollection, error) {
			attempts++
			cancel()
			<-attemptCtx.Done()
			return batchfactoryv11.ComicCollection{}, attemptCtx.Err()
		},
		func(context.Context, time.Duration) error { return nil },
	)
	if err == nil || attempts != 1 {
		t.Fatalf("err=%v attempts=%d, want one attempt after overall context cancellation", err, attempts)
	}
}

func TestComicAutomationTimeoutDoesNotScheduleAnotherWholeBookRun(t *testing.T) {
	if shouldScheduleAutomationTimeoutRetry("comic_images") {
		t.Fatal("comic image timeout must not schedule another whole-book retry")
	}
	if shouldScheduleAutomationTimeoutRetry("comic_asset_images") {
		t.Fatal("comic asset image timeout must not schedule another whole-book retry")
	}
	if !shouldScheduleAutomationTimeoutRetry("video") {
		t.Fatal("video timeout should keep its existing bounded retry path")
	}
}

type comicAutomationTextProvider struct {
	responses []string
	calls     int
}

type concurrentComicTextProvider struct {
	mu     sync.Mutex
	active int
	max    int
	calls  int
}

func (p *concurrentComicTextProvider) Complete(_ context.Context, request batchfactoryv11.TextCompletionRequest) (string, error) {
	p.mu.Lock()
	p.active++
	p.calls++
	if p.active > p.max {
		p.max = p.active
	}
	p.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	p.mu.Lock()
	p.active--
	p.mu.Unlock()
	return comicAutomationResponse(request), nil
}

func (p *comicAutomationTextProvider) Complete(_ context.Context, request batchfactoryv11.TextCompletionRequest) (string, error) {
	p.calls++
	if len(p.responses) == 0 {
		return comicAutomationResponse(request), nil
	}
	response := p.responses[0]
	p.responses = p.responses[1:]
	return response, nil
}

func comicAutomationResponse(request batchfactoryv11.TextCompletionRequest) string {
	if strings.Contains(request.SystemPrompt, "漫画整书首次生成总控") {
		return `{"characters":[{"name":"林晚","prompt":"现代女性，黑色长发"},{"name":"陆沉","prompt":"现代男性，深色西装"}],"scenes":[{"name":"办公室","prompt":"现代办公室"}],"props":[],"storyboard":[{"end_boundary_id":"b1","characters":["林晚"],"props":[],"scene":"办公室","screen_prompt":"单页漫画导演说明","image_prompt":"林晚走进办公室，完整中文漫画页","roles":["林晚"],"role_stage":{"林晚":"林晚"},"scene_presets":["办公室"]}],"source_coverage":{"source_complete":true,"has_remaining_source":false}}`
	}
	if strings.Contains(request.SystemPrompt, "漫画分页编辑") {
		return `not-json-use-fallback`
	}
	// 当前漫画链路按“分页后逐页提取提示词”执行，单页合同要求模型
	// 返回单个页面对象；保留对整本 ordered_pages 合同的模拟兼容。
	if strings.Contains(request.UserPrompt, `"current_page"`) && !strings.Contains(request.UserPrompt, `"ordered_pages"`) {
		return `{"screen_prompt":"单页漫画导演说明","image_prompt":"林晚走进办公室，完整中文漫画页","roles":["林晚"],"role_stage":{"林晚":"林晚"},"scene_presets":["办公室"]}`
	}
	if strings.Contains(request.SystemPrompt, "comic assets") || strings.Contains(request.SystemPrompt, "漫画资产") {
		return `{"characters":[{"name":"林晚","prompt":"现代女性，黑色长发"},{"name":"陆沉","prompt":"现代男性，深色西装"}],"scenes":[{"name":"办公室","prompt":"现代办公室"}],"props":[]}`
	}
	var payload struct {
		Pages []struct {
			VideoID string `json:"video_id"`
		} `json:"ordered_pages"`
	}
	_ = json.Unmarshal([]byte(request.UserPrompt), &payload)
	pages := make([]map[string]any, 0, len(payload.Pages))
	for _, page := range payload.Pages {
		pages = append(pages, map[string]any{"video_id": page.VideoID, "screen_prompt": "单页漫画导演说明", "image_prompt": "林晚走进办公室，完整中文漫画页", "roles": []string{"林晚"}, "role_stage": map[string]string{"林晚": "林晚"}, "scene_presets": []string{"办公室"}})
	}
	raw, _ := json.Marshal(map[string]any{"pages": pages})
	return string(raw)
}

func TestComicAutomationStopsAfterWholeBookCollectionWithoutAudioOrVideo(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "漫画批次", Books: []batchfactoryv11.CreateBookInput{{Title: "漫画书", TxtText: "林晚走进办公室，陆沉抬头看向她。", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "林晚走进办公室，陆沉抬头看向她。"}}})
	if err != nil {
		t.Fatal(err)
	}
	comicConfig, _ := json.Marshal(map[string]any{"comic": map[string]any{
		"enabled": true, "body": "完整中文漫画页", "assets": map[string]any{"id": "batch-comic-assets", "body": "提取漫画人物、场景和道具"},
		"imageDerivation": map[string]any{"body": "整理成可直接出图的提示词"},
	}})
	mode, _ := json.Marshal("comic")
	if _, err := store.SaveSettings(ctx, "alice", batchfactoryv11.ScopeRef{Kind: batchfactoryv11.ScopeBatch, BatchID: batch.ID}, batchfactoryv11.SettingsUpdate{
		Patch: batchfactoryv11.SettingsPatch{"productionMode": mode, "aiPromptConfig": comicConfig, "textModelId": json.RawMessage(`"text-1"`), "imageModelId": json.RawMessage(`"image-1"`), "assetImagesEnabled": json.RawMessage("true")}, ExpectedRevision: batch.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	batch, _ = store.GetBatch(ctx, "alice", batch.ID)
	book := batch.Books[0]
	provider := &comicAutomationTextProvider{}
	stages := &batchfactoryv11.BookStageService{
		Store: store, Director: &batchfactoryv11.DirectorService{Store: store, Provider: provider},
	}
	coordinator := NewBatchAutomationCoordinator(store, nil, stages, nil, nil, nil, nil, nil, func() time.Time { return time.Unix(1700000000, 0) })
	generated := false
	coordinator.SetComicBookGenerator(func(_ context.Context, owner, batchID, bookID string) (batchfactoryv11.ComicCollection, error) {
		generated = owner == "alice" && batchID == batch.ID && bookID == book.ID
		latest, getErr := store.GetBatch(ctx, owner, batchID)
		if getErr != nil {
			return batchfactoryv11.ComicCollection{}, getErr
		}
		if len(latest.Books[0].Videos) != 1 || latest.Books[0].Videos[0].ComicImagePrompt == "" || latest.Books[0].Videos[0].ComicSourceSegment == nil {
			t.Fatalf("漫画分页提示词未在整本出图前保存: %+v", latest.Books[0].Videos)
		}
		return batchfactoryv11.ComicCollection{ID: "collection-1", Items: []batchfactoryv11.ComicCollectionItem{{VideoID: latest.Books[0].Videos[0].ID}}}, nil
	})
	entry := map[string]any{"bookId": book.ID, "status": "running", "stage": "assets"}
	job := map[string]any{"id": "job-comic", "owner": "alice", "batchId": batch.ID, "state": "running", "runMode": "video_no_submit", "books": map[string]any{book.ID: entry}}

	coordinator.run(ctx, 0, "alice", batch.ID, "job-comic", job, batch)

	if !generated || provider.calls != 3 {
		t.Fatalf("generated=%v AI calls=%d entry=%#v, want separate comic asset, segmentation and prompt calls", generated, provider.calls, entry)
	}
	latest, err := store.GetBatch(ctx, "alice", batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest.Books[0].AssetRecords) != 3 || len(latest.Books[0].Videos) != 1 {
		t.Fatalf("unified comic result was not split into assets and pages: %+v", latest.Books[0])
	}
	if latest.Books[0].Videos[0].ComicPrompt != "单页漫画导演说明" || latest.Books[0].Videos[0].ComicImagePrompt == "" {
		t.Fatalf("unified comic page prompts were not persisted separately: %+v", latest.Books[0].Videos[0])
	}
	if entry["status"] != "completed" || entry["stage"] != "ready_for_upload" || entry["comicCollectionId"] != "collection-1" {
		t.Fatalf("comic automation entry=%#v", entry)
	}
	if jobs, _ := store.ListProductionJobs(ctx, "alice", batch.ID); len(jobs) != 0 {
		t.Fatalf("comic automation must not create video production: %+v", jobs)
	}
	if merges, _ := store.ListMergeJobs(ctx, "alice", batch.ID); len(merges) != 0 {
		t.Fatalf("comic automation must not create video merges: %+v", merges)
	}
}

func TestComicAutomationHonorsBookConcurrency(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "漫画批次", Books: []batchfactoryv11.CreateBookInput{
		{Title: "第一本", TxtText: "林晚走进办公室。", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "林晚走进办公室。"},
		{Title: "第二本", TxtText: "林晚走进办公室。", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "林晚走进办公室。"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	comicConfig, _ := json.Marshal(map[string]any{"comic": map[string]any{"enabled": true, "body": "完整中文漫画页", "assets": map[string]any{"id": "batch-comic-assets", "body": "提取漫画人物、场景和道具"}, "imageDerivation": map[string]any{"body": "整理成可直接出图的提示词"}}})
	mode, _ := json.Marshal("comic")
	if _, err := store.SaveSettings(ctx, "alice", batchfactoryv11.ScopeRef{Kind: batchfactoryv11.ScopeBatch, BatchID: batch.ID}, batchfactoryv11.SettingsUpdate{Patch: batchfactoryv11.SettingsPatch{"productionMode": mode, "aiPromptConfig": comicConfig, "textModelId": json.RawMessage(`"text-1"`), "imageModelId": json.RawMessage(`"image-1"`), "assetImagesEnabled": json.RawMessage("true")}, ExpectedRevision: batch.Revision}); err != nil {
		t.Fatal(err)
	}
	batch, _ = store.GetBatch(ctx, "alice", batch.ID)
	provider := &concurrentComicTextProvider{}
	coordinator := NewBatchAutomationCoordinator(store, nil, &batchfactoryv11.BookStageService{
		Store: store, Director: &batchfactoryv11.DirectorService{Store: store, Provider: provider},
	}, nil, nil, nil, nil, nil, func() time.Time { return time.Unix(1700000000, 0) })
	entries := map[string]any{}
	for _, book := range batch.Books {
		entries[book.ID] = map[string]any{"bookId": book.ID, "status": "running", "stage": "assets"}
	}
	job := map[string]any{"id": "job-concurrent", "owner": "alice", "batchId": batch.ID, "state": "running", "runMode": "storyboard_only", "concurrency": 2, "books": entries}

	coordinator.run(ctx, 0, "alice", batch.ID, "job-concurrent", job, batch)

	provider.mu.Lock()
	maxActive := provider.max
	calls := provider.calls
	provider.mu.Unlock()
	if maxActive < 2 {
		t.Fatalf("maximum simultaneous AI calls=%d, want at least 2", maxActive)
	}
	if calls != 6 {
		t.Fatalf("AI calls=%d, want three independent comic preparation calls for each of 2 books", calls)
	}
	if job["state"] != "completed" {
		t.Fatalf("job state=%v, want completed", job["state"])
	}
}

func TestAutomationRunSkipsBlockedBook(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "漫画批次", Books: []batchfactoryv11.CreateBookInput{
		{Title: "健康书", TxtText: "林晚走进办公室。", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "林晚走进办公室。"},
		{Title: "缺模型书", TxtText: "林晚走进办公室。", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "林晚走进办公室。"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	comicConfig, _ := json.Marshal(map[string]any{"comic": map[string]any{"enabled": true, "body": "完整中文漫画页", "assets": map[string]any{"id": "batch-comic-assets", "body": "提取漫画人物、场景和道具"}, "imageDerivation": map[string]any{"body": "整理成可直接出图的提示词"}}})
	mode, _ := json.Marshal("comic")
	if _, err := store.SaveSettings(ctx, "alice", batchfactoryv11.ScopeRef{Kind: batchfactoryv11.ScopeBatch, BatchID: batch.ID}, batchfactoryv11.SettingsUpdate{Patch: batchfactoryv11.SettingsPatch{"productionMode": mode, "aiPromptConfig": comicConfig, "textModelId": json.RawMessage(`"text-1"`), "imageModelId": json.RawMessage(`"image-1"`)}, ExpectedRevision: batch.Revision}); err != nil {
		t.Fatal(err)
	}
	batch, _ = store.GetBatch(ctx, "alice", batch.ID)
	var healthy, blocked batchfactoryv11.Book
	for _, candidate := range batch.Books {
		if candidate.Title == "缺模型书" {
			blocked = candidate
		} else {
			healthy = candidate
		}
	}
	// 书级空值覆盖批级配置，模拟“只有这一本没配文本模型”。
	if _, err := store.SaveSettings(ctx, "alice", batchfactoryv11.ScopeRef{Kind: batchfactoryv11.ScopeBook, BatchID: batch.ID, BookID: blocked.ID}, batchfactoryv11.SettingsUpdate{Patch: batchfactoryv11.SettingsPatch{"textModelId": json.RawMessage(`""`)}, ExpectedRevision: blocked.Revision}); err != nil {
		t.Fatal(err)
	}
	batch, _ = store.GetBatch(ctx, "alice", batch.ID)
	provider := &comicAutomationTextProvider{}
	coordinator := NewBatchAutomationCoordinator(store, nil, &batchfactoryv11.BookStageService{
		Store: store, Director: &batchfactoryv11.DirectorService{Store: store, Provider: provider},
	}, nil, nil, nil, nil, nil, func() time.Time { return time.Unix(1700000000, 0) })
	coordinator.SetComicBookGenerator(func(_ context.Context, _, _, _ string) (batchfactoryv11.ComicCollection, error) {
		latest, getErr := store.GetBatch(ctx, "alice", batch.ID)
		if getErr != nil {
			return batchfactoryv11.ComicCollection{}, getErr
		}
		for _, candidate := range latest.Books {
			if candidate.ID == healthy.ID {
				return batchfactoryv11.ComicCollection{ID: "collection-1", Items: []batchfactoryv11.ComicCollectionItem{{VideoID: candidate.Videos[0].ID}}}, nil
			}
		}
		return batchfactoryv11.ComicCollection{}, batchfactoryv11.ErrNotFound
	})
	entries := map[string]any{}
	for _, book := range batch.Books {
		entries[book.ID] = map[string]any{"bookId": book.ID, "status": "running", "stage": "assets"}
	}
	job := map[string]any{"id": "job-blocked", "owner": "alice", "batchId": batch.ID, "state": "running", "runMode": "video_no_submit", "books": entries}

	coordinator.run(ctx, 0, "alice", batch.ID, "job-blocked", job, batch)

	blockedEntry := entries[blocked.ID].(map[string]any)
	if blockedEntry["status"] != "blocked" || blockedEntry["stage"] != "preflight" || !strings.Contains(fmt.Sprint(blockedEntry["message"]), "文本模型") {
		t.Fatalf("blocked entry=%#v, want blocked/preflight with reason", blockedEntry)
	}
	healthyEntry := entries[healthy.ID].(map[string]any)
	if healthyEntry["status"] != "completed" {
		t.Fatalf("healthy entry=%#v, want completed despite blocked neighbour", healthyEntry)
	}
}

// 一本书确定性失败（如余额不足）只能结束这本书，不能让同批其它书停下。
// 全部书收尾后任务标记失败并给出“请人工处理或重试”的结论。
func TestAutomationRunContinuesAfterDeterministicBookFailure(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "漫画批次", Books: []batchfactoryv11.CreateBookInput{
		{Title: "余额不足书", TxtText: "林晚走进办公室。", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "林晚走进办公室。"},
		{Title: "健康书", TxtText: "陆沉抬头看向她。", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "陆沉抬头看向她。"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	comicConfig, _ := json.Marshal(map[string]any{"comic": map[string]any{"enabled": true, "body": "完整中文漫画页", "assets": map[string]any{"id": "batch-comic-assets", "body": "提取漫画人物、场景和道具"}, "imageDerivation": map[string]any{"body": "整理成可直接出图的提示词"}}})
	mode, _ := json.Marshal("comic")
	if _, err := store.SaveSettings(ctx, "alice", batchfactoryv11.ScopeRef{Kind: batchfactoryv11.ScopeBatch, BatchID: batch.ID}, batchfactoryv11.SettingsUpdate{Patch: batchfactoryv11.SettingsPatch{"productionMode": mode, "aiPromptConfig": comicConfig, "textModelId": json.RawMessage(`"text-1"`), "imageModelId": json.RawMessage(`"image-1"`)}, ExpectedRevision: batch.Revision}); err != nil {
		t.Fatal(err)
	}
	batch, _ = store.GetBatch(ctx, "alice", batch.ID)
	var broken, healthy batchfactoryv11.Book
	for _, candidate := range batch.Books {
		if candidate.Title == "余额不足书" {
			broken = candidate
		} else {
			healthy = candidate
		}
	}
	provider := &comicAutomationTextProvider{}
	coordinator := NewBatchAutomationCoordinator(store, nil, &batchfactoryv11.BookStageService{
		Store: store, Director: &batchfactoryv11.DirectorService{Store: store, Provider: provider},
	}, nil, nil, nil, nil, nil, func() time.Time { return time.Unix(1700000000, 0) })
	coordinator.SetComicBookGenerator(func(_ context.Context, _, _, bookID string) (batchfactoryv11.ComicCollection, error) {
		if bookID == broken.ID {
			return batchfactoryv11.ComicCollection{}, errors.New("上游账号余额不足")
		}
		latest, getErr := store.GetBatch(ctx, "alice", batch.ID)
		if getErr != nil {
			return batchfactoryv11.ComicCollection{}, getErr
		}
		for _, candidate := range latest.Books {
			if candidate.ID == bookID {
				return batchfactoryv11.ComicCollection{ID: "collection-" + bookID, Items: []batchfactoryv11.ComicCollectionItem{{VideoID: candidate.Videos[0].ID}}}, nil
			}
		}
		return batchfactoryv11.ComicCollection{}, batchfactoryv11.ErrNotFound
	})
	entries := map[string]any{}
	for _, book := range batch.Books {
		entries[book.ID] = map[string]any{"bookId": book.ID, "status": "running", "stage": "assets"}
	}
	job := map[string]any{"id": "job-failure", "owner": "alice", "batchId": batch.ID, "state": "running", "runMode": "video_no_submit", "books": entries}

	coordinator.run(ctx, 0, "alice", batch.ID, "job-failure", job, batch)

	brokenEntry := entries[broken.ID].(map[string]any)
	if brokenEntry["status"] != "failed" || !automationBoolValue(brokenEntry["needsManual"]) {
		t.Fatalf("failed book entry=%#v, want failed + needsManual", brokenEntry)
	}
	healthyEntry := entries[healthy.ID].(map[string]any)
	if healthyEntry["status"] != "completed" {
		t.Fatalf("healthy entry=%#v, want completed despite a failed neighbour", healthyEntry)
	}
	if job["state"] != "failed" || !strings.Contains(fmt.Sprint(job["lastError"]), "仍有 1 本未完成") {
		t.Fatalf("job=%#v, want failed with manual-handling summary", job)
	}
}

func TestComicBootstrapReadyRequiresContentSegmentsAndCompletePrompts(t *testing.T) {
	effective := batchfactoryv11.SettingsPatch{"aiPromptConfig": json.RawMessage(`{"comic":{"enabled":true}}`)}
	book := batchfactoryv11.Book{
		AssetRecords: []batchfactoryv11.BookAsset{{ID: "asset-1", Kind: "character", Name: "林晚", Source: "comic", Prompt: "人物"}},
		Videos: []batchfactoryv11.Video{
			{ID: "page-1", ComicPrompt: "第一页", ComicImagePrompt: "第一页图片", ComicSourceSegment: &batchfactoryv11.ComicSourceSegment{SourceText: "第一段"}},
			{ID: "page-2", ComicPrompt: "第二页", ComicImagePrompt: "第二页图片", ComicSourceSegment: &batchfactoryv11.ComicSourceSegment{SourceText: "第二段"}},
		},
	}
	if !comicBootstrapReady(book, effective) {
		t.Fatal("content-driven pages with source and prompts must be reusable")
	}
	book.Videos[1].ComicSourceSegment = nil
	if comicBootstrapReady(book, effective) {
		t.Fatal("a page missing its source segment must resume from bootstrap")
	}
}

func TestComicPreparationActionRepairsOnlyMissingPagePrompts(t *testing.T) {
	effective := batchfactoryv11.SettingsPatch{"aiPromptConfig": json.RawMessage(`{"comic":{"enabled":true}}`)}
	book := batchfactoryv11.Book{
		AssetRecords: []batchfactoryv11.BookAsset{{ID: "asset-1", Kind: "character", Name: "林晚", Source: "comic", Prompt: "人物"}},
		Videos: []batchfactoryv11.Video{
			{ID: "page-1", ComicPrompt: "第一页", ComicImagePrompt: "第一页图片", ComicSourceSegment: &batchfactoryv11.ComicSourceSegment{SourceText: "第一段"}},
			{ID: "page-2", ComicSourceSegment: &batchfactoryv11.ComicSourceSegment{SourceText: "第二段"}},
		},
	}

	if got := selectComicPreparationAction(book, effective); got != comicPreparationMissingPrompts {
		t.Fatalf("comic preparation action = %q, want missing-page prompt recovery", got)
	}
	book.Videos[1].ComicSourceSegment = nil
	if got := selectComicPreparationAction(book, effective); got != comicPreparationBootstrap {
		t.Fatalf("comic preparation action without a source segment = %q, want whole-book bootstrap", got)
	}
}

// 轻量分镜版允许页面只有 screen_prompt（image prompt 由出图编译回退到
// screen_prompt）。准备阶段必须与补齐/出图同口径：全部页面有 screen_prompt
// 时视为就绪，不能再判「缺提示词」触发空转补齐——2026-11-20 批量事故的
// 根因就是准备阶段（不感知 light）与补齐阶段（感知 light）口径相反。
func TestComicPreparationActionLightPipelineTreatsScreenPromptOnlyAsReady(t *testing.T) {
	light := batchfactoryv11.SettingsPatch{"aiPromptConfig": json.RawMessage(`{"comic":{"enabled":true,"presetId":"batch-comic-page-light"}}`)}
	book := batchfactoryv11.Book{
		AssetRecords: []batchfactoryv11.BookAsset{{ID: "asset-1", Kind: "character", Name: "林晚", Source: "comic", Prompt: "人物"}},
		Videos: []batchfactoryv11.Video{
			{ID: "page-1", ComicPrompt: "第一页", ComicSourceSegment: &batchfactoryv11.ComicSourceSegment{SourceText: "第一段"}},
			{ID: "page-2", ComicPrompt: "第二页", ComicSourceSegment: &batchfactoryv11.ComicSourceSegment{SourceText: "第二段"}},
		},
	}
	if !comicBootstrapReady(book, light) {
		t.Fatal("light pipeline book with only screen_prompt must be ready")
	}
	if got := selectComicPreparationAction(book, light); got != comicPreparationReady {
		t.Fatalf("light pipeline preparation action = %q, want ready", got)
	}
	standard := batchfactoryv11.SettingsPatch{"aiPromptConfig": json.RawMessage(`{"comic":{"enabled":true}}`)}
	if comicBootstrapReady(book, standard) {
		t.Fatal("non-light pipeline still requires image_prompt")
	}
	if got := selectComicPreparationAction(book, standard); got != comicPreparationMissingPrompts {
		t.Fatalf("non-light pipeline preparation action = %q, want missing-page prompt recovery", got)
	}
	book.Videos[0].ComicPrompt = ""
	if got := selectComicPreparationAction(book, light); got != comicPreparationMissingPrompts {
		t.Fatalf("light pipeline missing screen prompt action = %q, want missing-page prompt recovery", got)
	}
}

func TestComicPreparationActionRecoversAmbiguousComicAssetIdentity(t *testing.T) {
	effective := batchfactoryv11.SettingsPatch{"aiPromptConfig": json.RawMessage(`{"comic":{"enabled":true}}`), "assetImagesEnabled": json.RawMessage("true")}
	book := batchfactoryv11.Book{
		AssetRecords: []batchfactoryv11.BookAsset{{ID: "asset-1", Kind: "character", Name: "我", Source: "comic", Prompt: "人物"}},
		Videos:       []batchfactoryv11.Video{{ID: "page-1", ComicPrompt: "第一页", ComicImagePrompt: "第一页图片", ComicSourceSegment: &batchfactoryv11.ComicSourceSegment{SourceText: "第一段"}}},
	}
	if got := selectComicPreparationAction(book, effective); got != comicPreparationBootstrap {
		t.Fatalf("ambiguous comic asset action = %q, want automatic bootstrap recovery", got)
	}
}

func TestComicPreparationActionDoesNotTreatVideoAssetsAsComicAssets(t *testing.T) {
	effective := batchfactoryv11.SettingsPatch{"aiPromptConfig": json.RawMessage(`{"comic":{"enabled":true}}`), "assetImagesEnabled": json.RawMessage("true")}
	book := batchfactoryv11.Book{
		AssetRecords: []batchfactoryv11.BookAsset{{ID: "video-asset", Source: "director", Prompt: "视频人物"}},
		Videos: []batchfactoryv11.Video{
			{ID: "page-1", ComicPrompt: "第一页", ComicImagePrompt: "第一页图片", ComicSourceSegment: &batchfactoryv11.ComicSourceSegment{SourceText: "第一段"}},
		},
	}
	if got := selectComicPreparationAction(book, effective); got != comicPreparationBootstrap {
		t.Fatalf("comic preparation action with only video assets = %q, want whole-book bootstrap", got)
	}
}

func TestRecoverInterruptedJobsMarksPersistedRunningJobsStopped(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "automation.json")
	old := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-1": {
			"id": "job-1", "owner": "alice", "batchId": "batch-1", "state": "running", "updatedAt": old,
			"counts": automationCounts(2, 2, 0, 0),
			"books": map[string]any{
				"book-1": map[string]any{"bookId": "book-1", "status": "running", "stage": "video"},
				"book-2": map[string]any{"bookId": "book-2", "status": "completed", "stage": "completed"},
			},
		},
	}}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 17, 9, 0, 0, 0, time.UTC)
	coordinator := NewBatchAutomationCoordinator(nil, nil, nil, nil, nil, nil, nil, NewFileAutomationStatusReader(path), func() time.Time { return now })

	if err := coordinator.RecoverInterruptedJobs(); err != nil {
		t.Fatal(err)
	}

	// 状态存储已拆分：通过协调器读回（内部会完成旧文件迁移）。
	got, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	job := got.Jobs["job-1"]
	if job["state"] != "stopped" || !strings.Contains(automationStringValue(job["lastError"], ""), "服务重启") {
		t.Fatalf("recovered job = %#v, want stopped with restart interruption error", job)
	}
	counts, _ := job["counts"].(map[string]any)
	if running, ok := counts["running"].(float64); !ok || running != 0 {
		t.Fatalf("recovered counts = %#v, running must be zero", counts)
	}
	books, _ := job["books"].(map[string]any)
	book, _ := books["book-1"].(map[string]any)
	if book["status"] != "stopped" || !strings.Contains(automationStringValue(book["message"], ""), "中断") {
		t.Fatalf("recovered book = %#v, want stopped with interruption message", book)
	}
}

func TestResumeInterruptedAutomationJobOnlyReopensServiceRestart(t *testing.T) {
	now := time.Date(2026, 10, 30, 10, 0, 0, 0, time.UTC)
	restartJob := map[string]any{
		"state":     "stopped",
		"lastError": "服务重启，自动化已中断，请重新立即执行。",
		"books": map[string]any{
			"book-1": map[string]any{"status": "stopped", "stage": "stopped", "message": "服务重启，自动化已中断，请重新立即执行。"},
			"book-2": map[string]any{"status": "completed", "stage": "published"},
		},
	}
	if !resumeInterruptedAutomationJob(restartJob, now) {
		t.Fatal("service-restart job should be resumed")
	}
	if restartJob["state"] != "running" || restartJob["lastError"] != "" {
		t.Fatalf("reopened job = %#v", restartJob)
	}
	books, _ := restartJob["books"].(map[string]any)
	book, _ := books["book-1"].(map[string]any)
	// 书级恢复必须等逐书预检通过后才发生，这里只允许任务级重开。
	if book["status"] != "stopped" || book["stage"] != "stopped" {
		t.Fatalf("book must stay untouched before preflight, got %#v", book)
	}

	manualStop := map[string]any{"state": "stopped", "lastError": "", "books": map[string]any{}}
	if resumeInterruptedAutomationJob(manualStop, now) {
		t.Fatal("manual stop must not be resumed automatically")
	}
}

func TestResumeInterruptedAutomationJobKeepsCompletedComicCollectionForPublish(t *testing.T) {
	now := time.Date(2026, 11, 2, 5, 10, 0, 0, time.UTC)
	job := map[string]any{
		"state": "stopped", "runMode": "full_submit", "lastError": automationServiceRestartMessage,
		"books": map[string]any{
			"book-1": map[string]any{
				"status": "stopped", "stage": "comic_publish", "comicCollectionId": "collection-existing",
			},
		},
	}

	if !resumeInterruptedAutomationJob(job, now) {
		t.Fatal("service-restart job should be resumed")
	}
	book := job["books"].(map[string]any)["book-1"].(map[string]any)
	// 阶段不能被重置：恢复入口只重开任务，书级 stage 与已完成产物保持原样。
	if book["stage"] != "comic_publish" {
		t.Fatalf("publish-ready book stage must be preserved, got %#v", book)
	}
	if book["comicCollectionId"] != "collection-existing" {
		t.Fatalf("existing collection must be retained, got %#v", book)
	}
}

func TestApplyResumePreflightKeepsCompletedComicStage(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "漫画批次", Books: []batchfactoryv11.CreateBookInput{{Title: "漫画书"}}})
	if err != nil {
		t.Fatal(err)
	}
	settings := batchfactoryv11.SettingsPatch{
		"textModelId": json.RawMessage(`"text-1"`),
	}
	if _, err := store.SaveSettings(ctx, "alice", batchfactoryv11.ScopeRef{Kind: batchfactoryv11.ScopeBatch, BatchID: batch.ID}, batchfactoryv11.SettingsUpdate{Patch: settings, ExpectedRevision: batch.Revision}); err != nil {
		t.Fatal(err)
	}
	batch, err = store.GetBatch(ctx, "alice", batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	coordinator := NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, nil, func() time.Time { return time.Unix(1700000000, 0) })
	entry := map[string]any{
		"bookId": batch.Books[0].ID, "status": "stopped", "stage": "comic_images",
		"promptReady": true, "comicImageIDs": []any{"page-1"},
	}
	job := map[string]any{"id": "job-1", "owner": "alice", "batchId": batch.ID, "runMode": "storyboard_only", "books": map[string]any{batch.Books[0].ID: entry}}

	coordinator.applyResumePreflight(ctx, "alice", batch, job, time.Unix(1700000000, 0))

	if entry["status"] != "running" || entry["stage"] != "comic_images" {
		t.Fatalf("resumed entry = %#v, want running at the preserved comic_images stage", entry)
	}
	if entry["promptReady"] != true {
		t.Fatalf("completed prompt state must be kept: %#v", entry)
	}
}

func TestResumeInterruptedJobsBlocksBooksThatFailPreflight(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "漫画批次", Books: []batchfactoryv11.CreateBookInput{{Title: "漫画书"}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "automation.json")
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-1": {
			"id": "job-1", "owner": "alice", "batchId": batch.ID, "state": "stopped", "runMode": "storyboard_only",
			"lastError": automationServiceRestartMessage,
			"books":     map[string]any{batch.Books[0].ID: map[string]any{"bookId": batch.Books[0].ID, "status": "stopped", "stage": "stopped"}},
		},
	}}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	stages := &batchfactoryv11.BookStageService{Store: store, Director: &batchfactoryv11.DirectorService{Store: store, Provider: &comicAutomationTextProvider{}}}
	coordinator := NewBatchAutomationCoordinator(store, nil, stages, nil, nil, nil, nil, NewFileAutomationStatusReader(path), func() time.Time { return time.Unix(1700000000, 0) })

	if err := coordinator.ResumeInterruptedJobs(ctx); err != nil {
		t.Fatal(err)
	}

	// 恢复后会异步 launchRun；等它收尾再断言，避免临时目录清理时的写入竞态。
	job := waitForTerminalAutomationJob(t, coordinator, "alice", batch.ID)
	entry, _ := job["books"].(map[string]any)[batch.Books[0].ID].(map[string]any)
	if entry["status"] != "blocked" {
		t.Fatalf("book missing text model must be blocked, got %#v", entry)
	}
	if reason := automationStringValue(entry["message"], ""); !strings.Contains(reason, "文本模型") {
		t.Fatalf("blocked reason = %q", reason)
	}
}

func TestAutomationResumeOnBootIsDisabledByDefault(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "批次", Books: []batchfactoryv11.CreateBookInput{{Title: "书"}}})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "automation.json")
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-1": {
			"id": "job-1", "owner": "alice", "batchId": batch.ID, "state": "stopped", "runMode": "full_submit",
			"lastError": automationServiceRestartMessage,
			"books":     map[string]any{batch.Books[0].ID: map[string]any{"bookId": batch.Books[0].ID, "status": "stopped", "stage": "stopped"}},
		},
	}}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	newCoordinator := func() *BatchAutomationCoordinator {
		return NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, NewFileAutomationStatusReader(path), func() time.Time { return time.Unix(1700000000, 0) })
	}

	t.Setenv("QIANTIE_AUTOMATION_RESUME_ON_BOOT", "")
	disabled := newCoordinator()
	resumeAutomationOnBoot(disabled)
	job := disabled.loadJobForTest(t, "alice", batch.ID)
	if job["state"] != "stopped" {
		t.Fatalf("boot resume must be off by default, got job state %#v", job["state"])
	}

	// 打开开关且缺少执行器时，resume 会走全局预检并把任务落成 failed，
	// 而不是把书重新置为 running。
	t.Setenv("QIANTIE_AUTOMATION_RESUME_ON_BOOT", "1")
	enabled := newCoordinator()
	resumeAutomationOnBoot(enabled)
	job = enabled.loadJobForTest(t, "alice", batch.ID)
	if job["state"] != "failed" || automationStringValue(job["lastError"], "") == "" {
		t.Fatalf("resume without executors must fail the job, got %#v", job)
	}
	entry, _ := job["books"].(map[string]any)[batch.Books[0].ID].(map[string]any)
	if entry["status"] != "stopped" {
		t.Fatalf("preflight-failed job must not reopen books, got %#v", entry)
	}
}

func (c *BatchAutomationCoordinator) loadJobForTest(t *testing.T, owner, batchID string) map[string]any {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	state, err := c.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	for _, job := range state.Jobs {
		if automationStringValue(job["owner"], "") == owner && automationStringValue(job["batchId"], "") == batchID {
			return job
		}
	}
	t.Fatalf("job not found for owner=%s batch=%s", owner, batchID)
	return nil
}

func waitForTerminalAutomationJob(t *testing.T, c *BatchAutomationCoordinator, owner, batchID string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		job := c.loadJobForTest(t, owner, batchID)
		switch automationStringValue(job["state"], "") {
		case "completed", "failed":
			return job
		}
		if time.Now().After(deadline) {
			t.Fatalf("job did not reach a terminal state: %#v", job)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestNormalizeAutomationScheduleModeSeparatesExecutionAndSubmission(t *testing.T) {
	if got := normalizeAutomationScheduleMode("execute"); got != "execute" {
		t.Fatalf("execute mode=%q", got)
	}
	if got := normalizeAutomationScheduleMode("submit"); got != "submit" {
		t.Fatalf("submit mode=%q", got)
	}
	if got := normalizeAutomationScheduleMode("unknown"); got != "execute" {
		t.Fatalf("unknown mode=%q, want execute", got)
	}
}

func TestAutomationJobDueUsesPersistedScheduledTime(t *testing.T) {
	now := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	job := map[string]any{"scheduledAt": now.Add(2 * time.Minute).Format(time.RFC3339)}
	if automationJobDue(job, now) {
		t.Fatal("job became due before scheduledAt")
	}
	if !automationJobDue(job, now.Add(2*time.Minute)) {
		t.Fatal("job did not become due at scheduledAt")
	}
}

func TestAutomationGlobalPreflightRequiresServerSideExecutor(t *testing.T) {
	coordinator := &BatchAutomationCoordinator{stages: &batchfactoryv11.BookStageService{}}
	batch := batchfactoryv11.Batch{SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{"productionMode": json.RawMessage(`"video"`)}}}
	err := coordinator.validateAutomationGlobalPreflight(context.Background(), "alice", batch, "video_no_submit")
	if err == nil || !strings.Contains(err.Error(), "文本模型执行器未配置") {
		t.Fatalf("preflight error=%v, want missing server executor", err)
	}
}

func TestAutomationGlobalPreflightIgnoresBookConfig(t *testing.T) {
	coordinator := &BatchAutomationCoordinator{}
	// 全局预检签名不再接收书列表：缺执行器时报全局原因，不含任何书级原因。
	err := coordinator.validateAutomationGlobalPreflight(context.Background(), "alice", batchfactoryv11.Batch{}, "storyboard_only")
	if err == nil || !strings.Contains(err.Error(), "文本模型执行器未配置") {
		t.Fatalf("err=%v, want global executor reason", err)
	}
	if strings.Contains(err.Error(), "《") || strings.Contains(err.Error(), "发布配置未绑定") {
		t.Fatalf("err=%v, must not contain per-book reasons", err)
	}
}

func TestAutomationBookPreflightReason(t *testing.T) {
	coordinator := &BatchAutomationCoordinator{}
	batch := batchfactoryv11.Batch{}
	book := batchfactoryv11.Book{ID: "book-1", Title: "书一", TxtText: "第一章 正文内容", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "第一章 正文内容"}
	if reason := coordinator.automationBookPreflightReason(context.Background(), "alice", batch, book, "execute_only"); !strings.Contains(reason, "文本模型") {
		t.Fatalf("reason=%q, want missing text model", reason)
	}
	book.SettingsState.Patch = batchfactoryv11.SettingsPatch{"textModelId": json.RawMessage(`"text-1"`)}
	if reason := coordinator.automationBookPreflightReason(context.Background(), "alice", batch, book, "storyboard_only"); reason != "" {
		t.Fatalf("storyboard_only should pass, got %q", reason)
	}
	if reason := coordinator.automationBookPreflightReason(context.Background(), "alice", batch, book, "execute_only"); !strings.Contains(reason, "视频模型") {
		t.Fatalf("reason=%q, want missing video model", reason)
	}
	book.SettingsState.Patch["videoModelId"] = json.RawMessage(`"video-1"`)
	if reason := coordinator.automationBookPreflightReason(context.Background(), "alice", batch, book, "execute_only"); reason != "" {
		t.Fatalf("execute_only should pass, got %q", reason)
	}
	if reason := coordinator.automationBookPreflightReason(context.Background(), "alice", batch, book, "full_submit"); !strings.Contains(reason, "发布配置") {
		t.Fatalf("reason=%q, want missing publish profile", reason)
	}
}

func TestAutomationBookPreflightChecksComicPublishDirectory(t *testing.T) {
	// full_submit 必须在付费出图前验证这本书实际要用的分类和音频。
	preflightCalled := false
	coordinator := &BatchAutomationCoordinator{
		comicPublishPreflight: func(_ context.Context, _, _, bookID string, _ batchfactoryv11.SettingsPatch) error {
			preflightCalled = true
			if bookID == "book-1" {
				return fmt.Errorf("漫画发布设置不完整：没有可用指定音频")
			}
			return nil
		},
	}
	batch := batchfactoryv11.Batch{SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{
		"productionMode":       json.RawMessage(`"comic"`),
		"comicPublishSettings": json.RawMessage(`{"organizationId":"1","organizationName":"博量","producerAdminName":"制作者","workIds":[9001]}`),
	}}}
	book := batchfactoryv11.Book{ID: "book-1", TxtText: "第一章 正文内容", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "第一章 正文内容", SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{
		"textModelId":     json.RawMessage(`"text-1"`),
		"imageModelId":    json.RawMessage(`"image-1"`),
		"publishSettings": json.RawMessage(`{"websiteProfileId":"p1"}`),
	}}}
	reason := coordinator.automationBookPreflightReason(context.Background(), "alice", batch, book, "full_submit")
	if !strings.Contains(reason, "没有可用指定音频") {
		t.Fatalf("reason=%q, want comic publish directory error", reason)
	}
	if !preflightCalled {
		t.Fatal("comicPublishPreflight must run before full_submit")
	}

	// 漫画批次保存的是 comicPublishSettings（组织/音频分类/制作者），
	// 没有 publishSettings。之前统一只查 publishSettings，导致漫画批次
	// 在派发前被判“发布配置未绑定网站或组织”，整批一本书都跑不起来。
	comicBatch := batchfactoryv11.Batch{SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{
		"productionMode":       json.RawMessage(`"comic"`),
		"comicPublishSettings": json.RawMessage(`{"organizationId":"1","organizationName":"博量","audioCategoryId":"12","producerAdminName":"制作者"}`),
	}}}
	comicBook := batchfactoryv11.Book{ID: "book-2", SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{
		"textModelId":  json.RawMessage(`"text-1"`),
		"imageModelId": json.RawMessage(`"image-1"`),
	}}}
	if reason := coordinator.automationBookPreflightReason(context.Background(), "alice", comicBatch, comicBook, "full_submit"); reason != "" {
		t.Fatalf("reason=%q, want empty: comic mode should bind comicPublishSettings", reason)
	}
	if reason := coordinator.automationBookPreflightReason(context.Background(), "alice", comicBatch, comicBook, "full_submit"); strings.Contains(reason, "发布配置未绑定") {
		t.Fatalf("reason=%q, must not report missing publish profile", reason)
	}

	// 视频批次仍然只认 publishSettings：带了 comicPublishSettings 也不能放行。
	videoBatch := batchfactoryv11.Batch{SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{
		"productionMode":       json.RawMessage(`"video"`),
		"comicPublishSettings": json.RawMessage(`{"organizationId":"1"}`),
	}}}
	videoBook := batchfactoryv11.Book{ID: "book-3", TxtText: "第一章 正文内容", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "第一章 正文内容", SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{
		"textModelId":  json.RawMessage(`"text-1"`),
		"videoModelId": json.RawMessage(`"video-1"`),
	}}}
	if reason := coordinator.automationBookPreflightReason(context.Background(), "alice", videoBatch, videoBook, "full_submit"); !strings.Contains(reason, "发布配置未绑定") {
		t.Fatalf("reason=%q, want missing publish profile for video mode", reason)
	}
}

func TestActiveAutomationJobFindsOnlyLiveBatchRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "automation.json")
	coordinator := &BatchAutomationCoordinator{path: path}
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"live": {"id": "live", "owner": "alice", "batchId": "batch-1", "state": "running"},
		"done": {"id": "done", "owner": "alice", "batchId": "batch-1", "state": "completed"},
	}}
	if err := coordinator.saveLocked(state); err != nil {
		t.Fatal(err)
	}
	if got := coordinator.activeAutomationJob("alice", "batch-1"); got == nil || got["id"] != "live" {
		t.Fatalf("active job=%#v, want live job", got)
	}
	if got := coordinator.activeAutomationJob("alice", "batch-2"); got != nil {
		t.Fatalf("active job for another batch=%#v, want nil", got)
	}
}

func TestStartQueuesNewBooksBehindActiveAutomationWithoutRestartingTrackedBooks(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{
		Title: "运行中追加小说",
		Books: []batchfactoryv11.CreateBookInput{
			{Title: "正在生成", SourceText: "第一本正文"},
			{Title: "随后生成", SourceText: "第二本正文"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)
	stateStore := &memoryAutomationStateStore{found: true, state: automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-active": {
			"id": "job-active", "owner": "alice", "batchId": batch.ID, "state": "running",
			"runMode": "full_submit", "autoPublish": true,
			"preset":    map[string]any{"id": "preset-comic", "name": "漫画预设", "version": 1},
			"createdAt": now.Add(-time.Minute), "updatedAt": now,
			"books": map[string]any{
				batch.Books[0].ID: map[string]any{"bookId": batch.Books[0].ID, "title": batch.Books[0].Title, "status": "running", "stage": "comic_images"},
			},
		},
	}}}
	coordinator := NewBatchAutomationCoordinator(store, nil, &batchfactoryv11.BookStageService{Store: store}, nil, nil, nil, nil, nil, func() time.Time { return now })
	coordinator.SetAutomationStateStore(stateStore)

	job, err := coordinator.Start(ctx, "alice", batch.ID, map[string]any{
		"presetId": "preset-comic", "runMode": "full_submit", "queueIfActive": true,
		"bookIds": []any{batch.Books[1].ID},
	})
	if err != nil {
		t.Fatalf("queue selected book behind active automation: %v", err)
	}
	if job["id"] != "job-active" || job["state"] != "running" {
		t.Fatalf("job=%#v, want the existing active job", job)
	}
	books, _ := job["books"].([]any)
	if len(books) != 2 {
		t.Fatalf("public books=%#v, want active and queued books", job["books"])
	}
	statuses := map[string]string{}
	for _, raw := range books {
		book, _ := raw.(map[string]any)
		statuses[automationStringValue(book["bookId"], "")] = automationStringValue(book["status"], "")
	}
	if statuses[batch.Books[0].ID] != "running" || statuses[batch.Books[1].ID] != "queued" {
		t.Fatalf("statuses=%#v, want existing running and new queued", statuses)
	}
	if stateStore.saves != 1 {
		t.Fatalf("state saves=%d, want exactly one durable queue update", stateStore.saves)
	}
}

func TestStartPersistsScheduledExecutionWithoutLaunchingBeforeDueTime(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	now := time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC)
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "定时批次", Books: []batchfactoryv11.CreateBookInput{{Title: "第一本", SourceText: "正文"}}})
	if err != nil {
		t.Fatal(err)
	}
	presetStore, err := NewFileAutomationPresetStore(filepath.Join(t.TempDir(), "presets.json"), func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	preset, err := presetStore.Create("alice", "漫画预设", map[string]any{"productionMode": "comic"})
	if err != nil {
		t.Fatal(err)
	}
	coordinator := NewBatchAutomationCoordinator(store, presetStore, &batchfactoryv11.BookStageService{Store: store}, nil, nil, nil, nil, nil, func() time.Time { return now })
	job, err := coordinator.Start(ctx, "alice", batch.ID, map[string]any{
		"presetId": preset.ID, "runMode": "storyboard_only", "scheduleMode": "execute",
		"scheduledAt": now.Add(time.Hour).Format(time.RFC3339),
	})
	if err != nil {
		t.Fatal(err)
	}
	if job["state"] != "scheduled" || job["scheduleMode"] != "execute" || job["scheduledAt"] == "" {
		t.Fatalf("scheduled job=%#v", job)
	}
}

func TestProductionLinesHonorsConfiguredContentRange(t *testing.T) {
	book := batchfactoryv11.Book{SourceText: "第一行\n\n第二行\r\n第三行\n第四行", SourceMetadata: map[string]any{"contentRangeLines": 3}}
	got := productionLines(book)
	if len(got) != 3 || got[0] != "第一行" || got[2] != "第三行" {
		t.Fatalf("productionLines() = %#v, want first three non-empty lines", got)
	}
}

func TestExistingAudioPlanIsReusableForTheSameProductionLines(t *testing.T) {
	book := batchfactoryv11.Book{
		SourceText:     "第一行\n第二行\n第三行",
		SourceMetadata: map[string]any{"contentRangeLines": 3},
		SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{
			"audioPlanningEnabled": json.RawMessage("true"),
			"audioLineDurations":   json.RawMessage(`[1.1,2.2,3.3]`),
			"audioDurationSeconds": json.RawMessage(`6.6`),
		}},
	}
	if !hasReusableAudioPlan(book) {
		t.Fatal("an existing valid line-duration plan should be reusable")
	}
}

func TestProductionJobForRequestDoesNotReuseAnOlderCompletedJob(t *testing.T) {
	jobs := []batchfactoryv11.ProductionJob{
		{BookID: "book-1", RequestID: "old-video", Status: batchfactoryv11.ProductionSucceeded, Tasks: []batchfactoryv11.ProductionTask{{Status: batchfactoryv11.ProductionSucceeded, MediaURL: "old.mp4"}}},
		{BookID: "book-1", RequestID: "current-video", Status: batchfactoryv11.ProductionRunning, Tasks: []batchfactoryv11.ProductionTask{{Status: batchfactoryv11.ProductionRunning}}},
	}
	job, ok := productionJobForRequest(jobs, "book-1", "current-video")
	if !ok || job.RequestID != "current-video" {
		t.Fatalf("productionJobForRequest() = %#v, %v; want current job", job, ok)
	}
}

func TestProductionJobCompleteRequiresSuccessfulMedia(t *testing.T) {
	job := batchfactoryv11.ProductionJob{Tasks: []batchfactoryv11.ProductionTask{{Status: batchfactoryv11.ProductionSucceeded}}}
	if productionJobComplete(job) {
		t.Fatal("productionJobComplete accepted a task without media URL")
	}
	job.Tasks[0].MediaURL = "/api/batch-factory/v12/media/video-1"
	if !productionJobComplete(job) {
		t.Fatal("productionJobComplete rejected a successful task with media URL")
	}
}

func TestSelectedAutomationBooks_WithBookIDs_ReturnsOnlyRequestedBooks(t *testing.T) {
	batch := batchfactoryv11.Batch{Books: []batchfactoryv11.Book{{ID: "book-a"}, {ID: "book-b"}}}

	books, err := selectedAutomationBooks(batch, []any{"book-b"})

	if err != nil {
		t.Fatalf("selectedAutomationBooks returned error: %v", err)
	}
	if len(books) != 1 || books[0].ID != "book-b" {
		t.Fatalf("selectedAutomationBooks = %#v, want only book-b", books)
	}
}

func TestSelectedAutomationBooks_WithUnknownBook_RejectsCrossBatchDispatch(t *testing.T) {
	batch := batchfactoryv11.Batch{Books: []batchfactoryv11.Book{{ID: "book-a"}}}

	_, err := selectedAutomationBooks(batch, []any{"not-in-this-batch"})

	if err == nil {
		t.Fatal("selectedAutomationBooks accepted a book outside the batch")
	}
}

func TestApplyPresetKeepsRequestedComicProductionMode(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "漫画批次", Books: []batchfactoryv11.CreateBookInput{{Title: "第一本"}}})
	if err != nil {
		t.Fatal(err)
	}
	coordinator := NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, nil, nil)
	preset := &AutomationPreset{Config: map[string]any{"productionMode": "video", "imageModelId": "image-1"}}

	updated, err := coordinator.applyPreset(ctx, "alice", batch, preset, "comic")
	if err != nil {
		t.Fatal(err)
	}
	if got := comicSettingString(updated.SettingsState.Patch, "productionMode", ""); got != "comic" {
		t.Fatalf("productionMode=%q, want comic", got)
	}
}

func TestApplyPresetHydratesComicPromptBodies(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "presets.json")
	data := `[
		{"id":"batch-comic-assets","module":"batch-factory","name":"漫画资产提示词","kind":"base","version":1,"revision":1,"status":"published","body":"漫画资产正文","protocolLock":{"format":"json","slot":"batch.comic-assets"}},
		{"id":"batch-comic-page","module":"batch-factory","name":"漫画提示词","kind":"base","version":1,"revision":1,"status":"published","body":"漫画页面正文","protocolLock":{"format":"json","slot":"batch.comic-page"}}
	]`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "漫画批次", Books: []batchfactoryv11.CreateBookInput{{Title: "第一本"}}})
	if err != nil {
		t.Fatal(err)
	}
	coordinator := NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.promptCatalog = prompt.NewCatalog(path)
	// 预设里只有提示词 ID（浏览器保存的紧凑形态），正文由系统预设库冻结补齐。
	preset := &AutomationPreset{Config: map[string]any{
		"productionMode": "comic",
		"aiPromptConfig": map[string]any{"comic": map[string]any{
			"presetId": "batch-comic-page",
			"assets":   map[string]any{"presetId": "batch-comic-assets"},
		}},
	}}

	updated, err := coordinator.applyPreset(ctx, "alice", batch, preset)
	if err != nil {
		t.Fatal(err)
	}
	var config map[string]any
	if err := json.Unmarshal(updated.SettingsState.Patch["aiPromptConfig"], &config); err != nil {
		t.Fatal(err)
	}
	comic, _ := config["comic"].(map[string]any)
	if body, _ := comic["body"].(string); body != "漫画页面正文" {
		t.Fatalf("comic page body=%q, want 漫画页面正文", body)
	}
	assets, _ := comic["assets"].(map[string]any)
	if body, _ := assets["body"].(string); body != "漫画资产正文" {
		t.Fatalf("comic assets body=%q, want 漫画资产正文", body)
	}
}

func TestPickAutomationControlJobReopensLatestTerminalJob(t *testing.T) {
	state := automationStateFile{Jobs: map[string]map[string]any{
		"completed-run": {"id": "completed-run", "owner": "bob", "batchId": "batch-1", "state": "completed", "updatedAt": "2026-10-16T10:00:00Z"},
		"failed-run":    {"id": "failed-run", "owner": "bob", "batchId": "batch-1", "state": "failed", "updatedAt": "2026-10-16T12:00:00Z"},
		"other-batch":   {"id": "other-batch", "owner": "bob", "batchId": "batch-2", "state": "failed", "updatedAt": "2026-10-16T13:00:00Z"},
		"other-owner":   {"id": "other-owner", "owner": "alice", "batchId": "batch-1", "state": "failed", "updatedAt": "2026-10-16T14:00:00Z"},
	}}

	job, reopened := pickAutomationControlJob(state, "bob", "batch-1")

	if !reopened || job == nil || job["id"] != "failed-run" {
		t.Fatalf("pickAutomationControlJob() = %#v, %v; want newest terminal job failed-run reopened", job, reopened)
	}
}

func TestPickAutomationControlJobPrefersActiveJob(t *testing.T) {
	state := automationStateFile{Jobs: map[string]map[string]any{
		"finished": {"id": "finished", "owner": "bob", "batchId": "batch-1", "state": "failed", "updatedAt": "2026-10-16T12:00:00Z"},
		"active":   {"id": "active", "owner": "bob", "batchId": "batch-1", "state": "paused", "updatedAt": "2026-10-16T11:00:00Z"},
	}}

	job, reopened := pickAutomationControlJob(state, "bob", "batch-1")

	if reopened || job == nil || job["id"] != "active" {
		t.Fatalf("pickAutomationControlJob() = %#v, %v; want active job without reopen", job, reopened)
	}
}

func TestPickAutomationControlJobReturnsNilWithoutAnyJob(t *testing.T) {
	state := automationStateFile{Jobs: map[string]map[string]any{
		"other-batch": {"id": "other-batch", "owner": "bob", "batchId": "batch-2", "state": "failed"},
	}}

	if job, reopened := pickAutomationControlJob(state, "bob", "batch-1"); job != nil || reopened {
		t.Fatalf("pickAutomationControlJob() = %#v, %v; want nil for batch without jobs", job, reopened)
	}
}

func TestResetRetryableAutomationBooksRestartsOnlyFailedEntries(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	books := map[string]any{
		"done": map[string]any{"status": "completed", "stage": "completed"},
		"bad":  map[string]any{"status": "failed", "stage": "video", "error": "video failed"},
		"hold": map[string]any{"status": "failed", "stage": "assets", "error": "assets failed"},
	}

	resetRetryableAutomationBooks(books, map[string]bool{"bad": true}, now)

	done, _ := books["done"].(map[string]any)
	if done["status"] != "completed" {
		t.Fatalf("completed entry was touched: %#v", done)
	}
	bad, _ := books["bad"].(map[string]any)
	if bad["status"] != "running" || bad["stage"] != "video" || bad["resumeStage"] != "video" || bad["error"] != "" || bad["updatedAt"] != now || bad["retryRequested"] != true {
		t.Fatalf("selected failed entry not reset: %#v", bad)
	}
	hold, _ := books["hold"].(map[string]any)
	if hold["status"] != "failed" {
		t.Fatalf("unselected failed entry should stay failed: %#v", hold)
	}
}

func TestResetRetryableAutomationBooksReauthorizesManualPageRetryBudget(t *testing.T) {
	now := time.Date(2026, 11, 11, 10, 45, 0, 0, time.UTC)
	books := map[string]any{
		"book-1": map[string]any{
			"status":      "failed",
			"stage":       "comic_images",
			"needsManual": true,
			"nodes": map[string]any{
				"comic_images": map[string]any{
					"pageLedger": map[string]any{
						"video-missing": map[string]any{
							"attempts":    8,
							"needsManual": true,
							"retryQueued": true,
							"state":       "manual",
							"cost":        0.24,
						},
					},
				},
			},
		},
	}

	resetRetryableAutomationBooks(books, map[string]bool{"book-1": true}, now)

	entry := books["book-1"].(map[string]any)
	if automationBoolValue(entry["needsManual"]) {
		t.Fatalf("manual retry must clear the book-level manual gate: %#v", entry)
	}
	ledger := entry["nodes"].(map[string]any)["comic_images"].(map[string]any)["pageLedger"].(map[string]any)
	page := ledger["video-missing"].(map[string]any)
	if attempts, ok := page["attempts"].(int); !ok || attempts != 0 || automationBoolValue(page["needsManual"]) || automationBoolValue(page["retryQueued"]) {
		t.Fatalf("manual retry must reauthorize the page retry budget: %#v", page)
	}
	if page["state"] != "retrying" {
		t.Fatalf("manual retry page state=%v, want retrying", page["state"])
	}
	if cost, _ := page["cost"].(float64); cost != 0.24 {
		t.Fatalf("historical provider cost must remain auditable: %#v", page)
	}
}

func TestResetRetryableAutomationBooksKeepsComicPublishStage(t *testing.T) {
	now := time.Date(2026, 11, 2, 5, 30, 0, 0, time.UTC)
	books := map[string]any{
		"publish": map[string]any{"status": "failed", "stage": "comic_publish", "comicCollectionId": "collection-existing", "error": "missing settings"},
	}

	resetRetryableAutomationBooks(books, nil, now)

	entry := books["publish"].(map[string]any)
	if entry["status"] != "running" || entry["stage"] != "comic_publish" || entry["comicCollectionId"] != "collection-existing" {
		t.Fatalf("publish retry must keep its collection and stage, got %#v", entry)
	}
}

func TestResetRetryableAutomationBooksWithoutFilterRestartsAllFailures(t *testing.T) {
	now := time.Date(2026, 10, 16, 12, 0, 0, 0, time.UTC)
	books := map[string]any{
		"failed":  map[string]any{"status": "failed"},
		"blocked": map[string]any{"status": "blocked"},
		"paused":  map[string]any{"status": "paused"},
		"stopped": map[string]any{"status": "stopped", "stage": "stopped", "error": "服务重启"},
		"running": map[string]any{"status": "running"},
	}

	resetRetryableAutomationBooks(books, nil, now)

	for id, want := range map[string]string{"failed": "running", "blocked": "running", "paused": "running", "stopped": "running", "running": "running"} {
		entry, _ := books[id].(map[string]any)
		if entry["status"] != want {
			t.Fatalf("%s status = %v, want %v", id, entry["status"], want)
		}
	}
	stopped, _ := books["stopped"].(map[string]any)
	if stopped["stage"] != "assets" || stopped["resumeStage"] != "assets" || stopped["error"] != "" || stopped["updatedAt"] != now {
		t.Fatalf("stopped entry was not reset for retry: %#v", stopped)
	}
}

func TestAutomationRequiresOpeningStageWhenEnabled(t *testing.T) {
	batch := batchfactoryv11.Batch{SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{"openingEnabled": json.RawMessage("true")}}}
	book := batchfactoryv11.Book{}
	if !automationOpeningEnabled(batch, book) {
		t.Fatal("opening-enabled batch must run the opening stage after director")
	}
}

func TestVideoAutomationAssetImagesSwitchDoesNotSkipPromptExtraction(t *testing.T) {
	cases := []struct {
		name          string
		setting       json.RawMessage
		precreateBook bool
		wantCalls     int
	}{
		{name: "default still extracts asset prompts", setting: nil, wantCalls: 2},
		{name: "explicit true extracts asset prompts", setting: json.RawMessage("true"), wantCalls: 2},
		{name: "explicit false still extracts asset prompts", setting: json.RawMessage("false"), wantCalls: 2},
		{name: "disabled keeps existing asset prompts", setting: json.RawMessage("false"), precreateBook: true, wantCalls: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			store := batchfactoryv11.NewMemoryStore()
			batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "视频批次", Books: []batchfactoryv11.CreateBookInput{{Title: "视频书", TxtText: "林晚推门进入客厅。", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "林晚推门进入客厅。"}}})
			if err != nil {
				t.Fatal(err)
			}
			var existingAssetID string
			if tc.precreateBook {
				asset, err := store.CreateBookAsset(ctx, "alice", batch.ID, batch.Books[0].ID, batchfactoryv11.CreateBookAssetInput{Kind: "character", Source: "manual", Name: "手工角色", Prompt: "人物"})
				if err != nil {
					t.Fatal(err)
				}
				existingAssetID = asset.ID
			}
			textModel, _ := json.Marshal("text-1")
			patch := batchfactoryv11.SettingsPatch{"textModelId": textModel}
			if tc.setting != nil {
				patch["assetImagesEnabled"] = tc.setting
			}
			if _, err := store.SaveSettings(ctx, "alice", batchfactoryv11.ScopeRef{Kind: batchfactoryv11.ScopeBatch, BatchID: batch.ID}, batchfactoryv11.SettingsUpdate{Patch: patch, ExpectedRevision: batch.Revision}); err != nil {
				t.Fatal(err)
			}
			batch, err = store.GetBatch(ctx, "alice", batch.ID)
			if err != nil {
				t.Fatal(err)
			}
			// 预置可复用的配音计划，测试只关心资产开关对阶段编排的影响。
			book := batch.Books[0]
			audioPlan := batchfactoryv11.SettingsPatch{
				"audioPlanningEnabled": json.RawMessage("true"),
				"audioLineDurations":   json.RawMessage("[9.0]"),
				"audioDurationSeconds": json.RawMessage("9.0"),
				"ttsAudioArtifactId":   json.RawMessage(`"tts-test"`),
			}
			if _, err := store.SaveSettings(ctx, "alice", batchfactoryv11.ScopeRef{Kind: batchfactoryv11.ScopeBook, BatchID: batch.ID, BookID: book.ID}, batchfactoryv11.SettingsUpdate{Patch: audioPlan, ExpectedRevision: book.Revision}); err != nil {
				t.Fatal(err)
			}
			batch, err = store.GetBatch(ctx, "alice", batch.ID)
			if err != nil {
				t.Fatal(err)
			}
			files := localartifact.NewStore(t.TempDir(), 20<<20)
			if _, err := files.SaveMedia("tts-test", "audio/mpeg", "mp3", bytes.NewReader([]byte("ID3"))); err != nil {
				t.Fatal(err)
			}
			provider := &directorHTTPProvider{output: directorHTTPJSON}
			coordinator := NewBatchAutomationCoordinator(store, nil, &batchfactoryv11.BookStageService{
				Store: store, Director: &batchfactoryv11.DirectorService{Store: store, Provider: provider},
			}, nil, nil, novelfetchworkshop.NewMemoryStore(), nil, nil, func() time.Time { return time.Unix(1700000000, 0) })
			coordinator.SetLocalFiles(files)
			book = batch.Books[0]
			entry := map[string]any{"bookId": book.ID, "status": "running", "stage": "assets"}
			job := map[string]any{"id": "job-assets-toggle", "owner": "alice", "batchId": batch.ID, "state": "running", "runMode": "storyboard_only", "books": map[string]any{book.ID: entry}}

			coordinator.run(ctx, 0, "alice", batch.ID, "job-assets-toggle", job, batch)

			if entry["status"] != "completed" || entry["stage"] != "ready_for_video" || automationStringValue(entry["error"], "") != "" {
				t.Fatalf("entry=%#v, want a completed storyboard stage without errors", entry)
			}
			if provider.calls != tc.wantCalls {
				t.Fatalf("provider calls=%d want %d", provider.calls, tc.wantCalls)
			}
			latest, err := store.GetBatch(ctx, "alice", batch.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !tc.precreateBook {
				if len(latest.Books[0].AssetRecords) == 0 {
					t.Fatal("asset prompts must still be extracted when asset images are off")
				}
			} else {
				found := false
				for _, asset := range latest.Books[0].AssetRecords {
					if asset.ID == existingAssetID {
						found = true
					}
				}
				if !found {
					t.Fatalf("existing asset %s was dropped when the switch was off: %+v", existingAssetID, latest.Books[0].AssetRecords)
				}
			}
			// 关闭资产图片时只跳过图片生成，文字提示词照常落库。
			for _, asset := range latest.Books[0].AssetRecords {
				images, err := store.ListBookAssetImages(ctx, "alice", batch.ID, book.ID, asset.ID)
				if err != nil {
					t.Fatal(err)
				}
				if len(images) != 0 {
					t.Fatalf("asset %s got images while the switch was off: %+v", asset.ID, images)
				}
			}
		})
	}
}

func TestComicAutomationWithAssetImagesDisabledStillRunsTheComicStages(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{Title: "漫画批次", Books: []batchfactoryv11.CreateBookInput{{Title: "漫画书", TxtText: "林晚走进办公室，陆沉抬头看向她。", SourceMetadata: map[string]any{"rawSourceStatus": "verified"}, SourceText: "林晚走进办公室，陆沉抬头看向她。"}}})
	if err != nil {
		t.Fatal(err)
	}
	comicConfig, _ := json.Marshal(map[string]any{"comic": map[string]any{
		"enabled": true, "body": "完整中文漫画页", "assets": map[string]any{"id": "batch-comic-assets", "body": "提取漫画人物、场景和道具"},
		"imageDerivation": map[string]any{"body": "整理成可直接出图的提示词"},
	}})
	mode, _ := json.Marshal("comic")
	if _, err := store.SaveSettings(ctx, "alice", batchfactoryv11.ScopeRef{Kind: batchfactoryv11.ScopeBatch, BatchID: batch.ID}, batchfactoryv11.SettingsUpdate{
		Patch: batchfactoryv11.SettingsPatch{"productionMode": mode, "aiPromptConfig": comicConfig, "textModelId": json.RawMessage(`"text-1"`), "imageModelId": json.RawMessage(`"image-1"`), "assetImagesEnabled": json.RawMessage("false")}, ExpectedRevision: batch.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	batch, _ = store.GetBatch(ctx, "alice", batch.ID)
	book := batch.Books[0]
	provider := &comicAutomationTextProvider{}
	coordinator := NewBatchAutomationCoordinator(store, nil, &batchfactoryv11.BookStageService{
		Store: store, Director: &batchfactoryv11.DirectorService{Store: store, Provider: provider},
	}, nil, nil, nil, nil, nil, func() time.Time { return time.Unix(1700000000, 0) })
	generated := false
	coordinator.SetComicBookGenerator(func(_ context.Context, owner, batchID, bookID string) (batchfactoryv11.ComicCollection, error) {
		generated = owner == "alice" && batchID == batch.ID && bookID == book.ID
		latest, getErr := store.GetBatch(ctx, owner, batchID)
		if getErr != nil {
			return batchfactoryv11.ComicCollection{}, getErr
		}
		return batchfactoryv11.ComicCollection{ID: "collection-off", Items: []batchfactoryv11.ComicCollectionItem{{VideoID: latest.Books[0].Videos[0].ID}}}, nil
	})
	entry := map[string]any{"bookId": book.ID, "status": "running", "stage": "assets"}
	job := map[string]any{"id": "job-comic-assets-off", "owner": "alice", "batchId": batch.ID, "state": "running", "runMode": "video_no_submit", "books": map[string]any{book.ID: entry}}

	coordinator.run(ctx, 0, "alice", batch.ID, "job-comic-assets-off", job, batch)

	// 关闭资产图片只是不生成参考图；人物、场景、道具提示词仍须正常提取，
	// 并继续用于后续漫画分页和每页提示词生成。
	if !generated || provider.calls != 3 {
		t.Fatalf("generated=%v AI calls=%d entry=%#v, want asset extraction plus comic preparation and generation", generated, provider.calls, entry)
	}
	if entry["status"] != "completed" || entry["stage"] != "ready_for_upload" || automationStringValue(entry["error"], "") != "" {
		t.Fatalf("entry=%#v, want a completed comic run without failures", entry)
	}
	if strings.Contains(fmt.Sprint(entry["logs"]), "无已存资产描述，已跳过合并") {
		t.Fatalf("logs=%v, asset descriptions must not be skipped when only asset images are disabled", entry["logs"])
	}
	latest, err := store.GetBatch(ctx, "alice", batch.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(latest.Books[0].AssetRecords) == 0 {
		t.Fatalf("asset prompts were not extracted: %+v", latest.Books[0])
	}
	for _, asset := range latest.Books[0].AssetRecords {
		if strings.TrimSpace(asset.Prompt) == "" {
			t.Fatalf("asset %s has no prompt: %+v", asset.ID, asset)
		}
		images, listErr := store.ListBookAssetImages(ctx, "alice", batch.ID, book.ID, asset.ID)
		if listErr != nil {
			t.Fatal(listErr)
		}
		if len(images) != 0 {
			t.Fatalf("asset %s got reference images while the switch was off: %+v", asset.ID, images)
		}
	}
}

type conflictAfterCaptureStore struct{ batchfactoryv11.Store }

func (s conflictAfterCaptureStore) CaptureBookSource(ctx context.Context, owner, batchID, bookID string, input batchfactoryv11.CaptureBookSourceInput) (batchfactoryv11.Book, error) {
	if _, err := s.Store.CaptureBookSource(ctx, owner, batchID, bookID, input); err != nil {
		return batchfactoryv11.Book{}, err
	}
	return batchfactoryv11.Book{}, batchfactoryv11.ErrConflict
}

type conflictWithoutCaptureStore struct{ batchfactoryv11.Store }

func (s conflictWithoutCaptureStore) CaptureBookSource(context.Context, string, string, string, batchfactoryv11.CaptureBookSourceInput) (batchfactoryv11.Book, error) {
	return batchfactoryv11.Book{}, batchfactoryv11.ErrConflict
}

func TestEnsureAutomationSourceReturnsLatestBookWhenConcurrentCaptureAlreadyWroteBody(t *testing.T) {
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{Title: "book", ID: "source-1", Platform: "15"}}})
	if err != nil {
		t.Fatal(err)
	}
	book := batch.Books[0]
	store := conflictAfterCaptureStore{Store: memoryStore}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":200,"data":"并发流程已写入的正文","bookinfo":{}}`))
	}))
	defer server.Close()
	coordinator := NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})

	updated, err := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, book)

	if err != nil || len(productionLines(updated)) != 1 || updated.SourceText != "并发流程已写入的正文" {
		t.Fatalf("ensureAutomationSource() = %+v, %v; want concurrently persisted source", updated, err)
	}
}

func TestEnsureAutomationSourceReturnsOriginalConflictWhenLatestBookStillHasNoBody(t *testing.T) {
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{Title: "book", ID: "source-1", Platform: "15"}}})
	if err != nil {
		t.Fatal(err)
	}
	book := batch.Books[0]
	store := conflictWithoutCaptureStore{Store: memoryStore}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":200,"data":"待保存正文","bookinfo":{}}`))
	}))
	defer server.Close()
	coordinator := NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})

	_, err = coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, book)

	if err == nil || !strings.Contains(err.Error(), "保存自动获取正文失败") || !errors.Is(err, batchfactoryv11.ErrConflict) {
		t.Fatalf("err=%v, want original capture conflict", err)
	}
}

func TestEnsureAutomationSourceRecoversFromStaleRevisionAfterFetchFailureBookkeeping(t *testing.T) {
	// 线上链路：第一轮抓取失败 -> persistBatchFetchFailure 写失败元数据(revision+1)
	// -> 回补轮次仍拿着入队时的旧快照 -> 第二轮抓取成功却用旧 revision 写入，报
	// "保存自动获取正文失败：revision conflict"。
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{Title: "book", ID: "source-1", Platform: "15"}}})
	if err != nil {
		t.Fatal(err)
	}
	staleBook := batch.Books[0]
	if _, err := memoryStore.UpdateBookMetadata(context.Background(), "alice", batch.ID, staleBook.ID, batchfactoryv11.UpdateBookMetadataInput{
		Metadata:         map[string]any{"fetchError": "upstream timeout", "queueStage": "original"},
		ExpectedRevision: staleBook.Revision,
	}); err != nil {
		t.Fatalf("simulate failure bookkeeping: %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":200,"data":"回补成功保存的正文","bookinfo":{}}`))
	}))
	defer server.Close()
	coordinator := NewBatchAutomationCoordinator(memoryStore, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})

	updated, err := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, staleBook)

	if err != nil {
		t.Fatalf("stale queued snapshot must not surface revision conflict: %v", err)
	}
	if len(productionLines(updated)) != 1 || updated.SourceText != "回补成功保存的正文" {
		t.Fatalf("updated source = %+v; want fetched text persisted", updated)
	}
}

type bumpOnceBeforeCaptureStore struct {
	batchfactoryv11.Store
	batchID string
	once    sync.Once
}

func (s *bumpOnceBeforeCaptureStore) CaptureBookSource(ctx context.Context, owner, batchID, bookID string, input batchfactoryv11.CaptureBookSourceInput) (batchfactoryv11.Book, error) {
	s.once.Do(func() {
		batch, err := s.Store.GetBatch(ctx, owner, s.batchID)
		if err != nil {
			return
		}
		for _, book := range batch.Books {
			if book.ID != bookID {
				continue
			}
			// 模拟别的写路径在读取与写入之间递增 revision。
			_, _ = s.Store.UpdateBookMetadata(ctx, owner, s.batchID, bookID, batchfactoryv11.UpdateBookMetadataInput{Metadata: map[string]any{"concurrentWriter": true}, ExpectedRevision: book.Revision})
			return
		}
	})
	return s.Store.CaptureBookSource(ctx, owner, batchID, bookID, input)
}

func TestEnsureAutomationSourceRetriesCaptureAfterConcurrentRevisionBump(t *testing.T) {
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{Title: "book", ID: "source-1", Platform: "15"}}})
	if err != nil {
		t.Fatal(err)
	}
	store := &bumpOnceBeforeCaptureStore{Store: memoryStore, batchID: batch.ID}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":200,"data":"并发后写入成功","bookinfo":{}}`))
	}))
	defer server.Close()
	coordinator := NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})

	updated, err := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, batch.Books[0])

	if err != nil {
		t.Fatalf("conflict must be retried with a fresh revision, got %v", err)
	}
	if len(productionLines(updated)) != 1 {
		t.Fatalf("source lines = %d, want 1", len(productionLines(updated)))
	}
}

func TestEnsureAutomationSourceDirectFirstFailureDoesNotRefetch(t *testing.T) {
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{
		Title: "直取失败书", ID: "source-1", Platform: "15", SourceMetadata: map[string]any{
			"originalReadStrategy": "direct_first",
			"originalReadStage":    "failed",
			"originalReadError":    "121 upstream business error 400: 参数不完整",
			"contentPending":       false,
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"code":200,"data":"不应读取","bookinfo":{}}`))
	}))
	defer server.Close()
	coordinator := NewBatchAutomationCoordinator(memoryStore, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})

	_, err = coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, batch.Books[0])

	if err == nil || !strings.Contains(err.Error(), "书城原文获取失败，等待人工处理") {
		t.Fatalf("err=%v, want direct-first source blocked", err)
	}
	if requests != 0 {
		t.Fatalf("upstream requests=%d, want 0 for blocked direct-first source", requests)
	}
}

func TestEnsureAutomationSourceLegacyEmptyBookStillFetches(t *testing.T) {
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{Title: "历史空正文", ID: "source-1", Platform: "15"}}})
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte(`{"code":200,"data":"历史正文","bookinfo":{}}`))
	}))
	defer server.Close()
	coordinator := NewBatchAutomationCoordinator(memoryStore, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})

	updated, err := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, batch.Books[0])

	if err != nil || updated.SourceText != "历史正文" {
		t.Fatalf("updated=%+v err=%v, want legacy source recovery", updated, err)
	}
	if requests != 1 {
		t.Fatalf("upstream requests=%d, want 1 for legacy source recovery", requests)
	}
}

func TestEnsureAutomationSourceClearsStaleReadFailureWhenSourceAlreadyExists(t *testing.T) {
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{
		Title: "已成功读取但残留旧错误", BookID: "good-id", Platform: "常读", SourceText: "已经保存的可用正文",
		SourceMetadata: map[string]any{
			"gender": "女频", "style": "现代通用", "originalReadStrategy": "direct_first",
			"originalReadStage": "failed", "originalReadError": "旧书号读取失败", "contentPending": true,
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	coordinator := NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, nil, nil)

	updated, fetchErr := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, batch.Books[0])

	if fetchErr != nil {
		t.Fatalf("ensureAutomationSource() error = %v", fetchErr)
	}
	if updated.SourceMetadata["originalReadStage"] != "direct" || updated.SourceMetadata["originalReadError"] != "" || updated.SourceMetadata["contentPending"] != false {
		t.Fatalf("stale read failure was not cleared: %#v", updated.SourceMetadata)
	}
}

func TestEnsureAutomationSourceNormalizesDisplayPlatformBefore121Fetch(t *testing.T) {
	tests := []struct {
		name         string
		platform     string
		wantPlatform string
	}{
		{name: "常读", platform: "常读", wantPlatform: "2"},
		{name: "七猫", platform: "七猫", wantPlatform: "3"},
		{name: "黑岩代码", platform: "HY", wantPlatform: "1"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			memoryStore := batchfactoryv11.NewMemoryStore()
			batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{
				Title: "待自动获取", BookID: "7597251937846774846", Platform: tc.platform,
			}}})
			if err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if got := r.URL.Query().Get("platform"); got != tc.wantPlatform {
					t.Errorf("platform query = %q, want numeric platform ID %q", got, tc.wantPlatform)
				}
				if got := r.URL.Query().Get("bookid"); got != "7597251937846774846" {
					t.Errorf("bookid query = %q", got)
				}
				_, _ = w.Write([]byte(`{"code":200,"data":"平台编号正确时返回的正文","bookinfo":{}}`))
			}))
			defer server.Close()
			coordinator := NewBatchAutomationCoordinator(memoryStore, nil, nil, nil, nil, nil, nil, nil, nil)
			coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})

			updated, fetchErr := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, batch.Books[0])

			if fetchErr != nil {
				t.Fatalf("ensureAutomationSource() error = %v", fetchErr)
			}
			if updated.SourceText != "平台编号正确时返回的正文" {
				t.Fatalf("source = %q", updated.SourceText)
			}
		})
	}
}

func TestEnsureAutomationSourceFallsBackToReadableGiantMaterialCandidate(t *testing.T) {
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{
		Title: "同名常读书", BookID: "bad-candidate", Platform: "常读",
		SourceMetadata: map[string]any{
			"sourceMode": "giant_material", "giantMaterialId": "material-1", "platformCode": "CD", "platformId": "2",
			"originalReadStrategy": "direct_first", "originalReadStage": "failed", "originalReadError": "旧候选不可读", "contentPending": true,
		},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("bookid") == "good-candidate" {
			_, _ = w.Write([]byte(`{"code":200,"msg":"成功","data":"自动化候选正文"}`))
			return
		}
		_, _ = w.Write([]byte(`{"code":400,"msg":"获取书籍信息失败"}`))
	}))
	defer upstream.Close()
	coordinator := NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: upstream.Client(), Endpoint: upstream.URL})
	coordinator.SetGiantMaterialResolver(fakeGiantMaterialResolver{material: giantmaterialresolver.Material{Books: []giantmaterialresolver.Book{
		{PlatformBookID: "bad-candidate", PlatformName: "常读", PlatformCode: "CD", PlatformID: "2", Title: "同名常读书"},
		{PlatformBookID: "good-candidate", PlatformName: "常读", PlatformCode: "CD", PlatformID: "2", Title: "同名常读书"},
	}}})

	updated, fetchErr := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, batch.Books[0])

	if fetchErr != nil {
		t.Fatalf("ensureAutomationSource() error = %v", fetchErr)
	}
	if updated.BookID != "good-candidate" || updated.SourceText != "自动化候选正文" {
		t.Fatalf("fallback was not persisted: %#v", updated)
	}
	if updated.SourceMetadata["originalReadStage"] != "direct" || updated.SourceMetadata["originalReadError"] != "" || updated.SourceMetadata["contentPending"] != false {
		t.Fatalf("successful automation fallback did not clear stale failure: %#v", updated.SourceMetadata)
	}
}

func TestBatchFetchDisplayErrorExplainsMissingOrMismatchedBookID(t *testing.T) {
	err := fmt.Errorf("121 upstream business error 400: 获取书籍信息失败（bookid=10816851 platform=4）")

	got := batchFetchDisplayError(err, batchfactoryv11.Book{BookID: "10816851", Platform: "4", SourceMetadata: map[string]any{"platformName": "点众付费"}})

	if got == nil || got.Error() != "书号 10816851 在点众付费无法读取：可能是书号与书名/书城不匹配、该书已下架，或该平台渠道暂时不可用。可稍后重试；若持续失败请更换书号，或打开“编辑内容”粘贴正文后重试" {
		t.Fatalf("display error = %v", got)
	}
}

func TestClearAutomationFailureAfterComicImagesComplete(t *testing.T) {
	entry := map[string]any{
		"error":          "已生成 18/28 页，10 页失败",
		"retryRequested": true,
		"retryAt":        time.Now(),
		"retryReason":    "comic_images",
	}

	clearAutomationFailure(entry)

	for _, key := range []string{"error", "retryRequested", "retryAt", "retryReason"} {
		if _, exists := entry[key]; exists {
			t.Fatalf("%s was not cleared: %#v", key, entry)
		}
	}
}

func TestAutomationStateStoreMigration(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "automation-state.json")
	legacyState := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-1": {"id": "job-1", "owner": "alice", "batchId": "b1", "state": "completed", "updatedAt": "2026-01-01T00:00:00Z", "books": map[string]any{}},
		"job-2": {"id": "job-2", "owner": "alice", "batchId": "b2", "state": "stopped", "updatedAt": "2026-01-02T00:00:00Z", "books": map[string]any{}},
	}}
	raw, err := json.Marshal(legacyState)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacy, raw, 0o600); err != nil {
		t.Fatal(err)
	}

	coordinator := NewBatchAutomationCoordinator(nil, nil, nil, nil, nil, nil, nil, NewFileAutomationStatusReader(legacy), nil)
	state, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	if len(state.Jobs) != 2 || state.Jobs["job-1"]["state"] != "completed" || state.Jobs["job-2"]["state"] != "stopped" {
		t.Fatalf("migrated state = %#v", state.Jobs)
	}
	// 旧文件已改名，新布局文件已生成且内容等价。
	if _, err := os.Stat(legacy); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("legacy file should be renamed, stat err=%v", err)
	}
	if _, err := os.Stat(legacy + ".migrated"); err != nil {
		t.Fatalf("migrated backup missing: %v", err)
	}
	for _, jobID := range []string{"job-1", "job-2"} {
		payload, err := os.ReadFile(filepath.Join(dir, "automation", "jobs", jobID+".json"))
		if err != nil {
			t.Fatalf("job file missing: %v", err)
		}
		var job map[string]any
		if err := json.Unmarshal(payload, &job); err != nil {
			t.Fatal(err)
		}
		if job["id"] != jobID {
			t.Fatalf("job file content = %#v", job)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "automation", "index.json")); err != nil {
		t.Fatalf("index missing: %v", err)
	}

	// setJob 只写对应 job 文件：改 job-2 不影响 job-1 的内容。
	if err := coordinator.setJob("alice", "b2", "job-2", map[string]any{"id": "job-2", "owner": "alice", "batchId": "b2", "state": "failed", "updatedAt": "2026-01-03T00:00:00Z", "books": map[string]any{}}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Jobs["job-2"]["state"] != "failed" || reloaded.Jobs["job-1"]["state"] != "completed" {
		t.Fatalf("after setJob state = %#v", reloaded.Jobs)
	}
}

func TestAutomationPreflightRejectsDirectFirstBlockedBook(t *testing.T) {
	coordinator := NewBatchAutomationCoordinator(nil, nil, nil, nil, nil, nil, nil, nil, nil)
	book := batchfactoryv11.Book{Title: "直取失败书", SourceMetadata: map[string]any{
		"originalReadStrategy": "direct_first",
		"originalReadStage":    "failed",
		"originalReadError":    "121 upstream business error 400: 参数不完整",
	}}

	reason := coordinator.automationBookPreflightReason(context.Background(), "alice", batchfactoryv11.Batch{}, book, "storyboard_only")

	if !strings.Contains(reason, "《直取失败书》书城原文获取失败，等待人工处理") {
		t.Fatalf("reason=%q, want blocked direct-first preflight reason", reason)
	}
}

func TestEnsureAutomationSourceUsesBookContentCaptureCharacters(t *testing.T) {
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{Title: "book", ID: "source-1", Platform: "15", SourceMetadata: map[string]any{"contentCaptureCharacters": 8000}}}})
	if err != nil {
		t.Fatal(err)
	}
	book := batch.Books[0]
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":200,"data":"` + strings.Repeat("字", 9000) + `","bookinfo":{}}`))
	}))
	defer server.Close()
	coordinator := NewBatchAutomationCoordinator(memoryStore, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})

	updated, err := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, book)
	if err != nil {
		t.Fatal(err)
	}
	if got := len([]rune(updated.SourceText)); got != 8000 {
		t.Fatalf("captured characters=%d, want 8000", got)
	}
}

func TestEnsureAutomationSourcePersistsFetchedFacetsAndClassification(t *testing.T) {
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{Title: "book", ID: "source-1", Platform: "15"}}})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":200,"data":"正文","bookinfo":{"category":"女频","genre":"现代言情","theme":[{"name":"婚恋"}],"labels":[{"name":"现代"}]}}`))
	}))
	defer server.Close()
	coordinator := NewBatchAutomationCoordinator(memoryStore, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})
	coordinator.SetSourceClassification(batchFetchClassification{
		RewriteProvider: singleFetchRewriteProvider(func(context.Context, novelfetchworkshop.RewriteRequest) (string, error) {
			return `{"style":"现代女主","confidence":0.9,"reason":"女主关系线突出"}`, nil
		}),
	})

	updated, err := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, batch.Books[0])
	if err != nil {
		t.Fatal(err)
	}
	if updated.SourceMetadata["themes"] != "婚恋" || updated.SourceMetadata["labels"] != "现代" {
		t.Fatalf("fetched facets = %#v, want themes and labels", updated.SourceMetadata)
	}
	if updated.SourceMetadata["gender"] != "女频" || strings.TrimSpace(fmt.Sprint(updated.SourceMetadata["style"])) == "" || updated.SourceMetadata["classifyStatus"] != "classified" {
		t.Fatalf("classification = %#v, want completed classification", updated.SourceMetadata)
	}
}

func TestEnsureAutomationSourceUsesNovelFetchRulesAndKeepsRawText(t *testing.T) {
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{Title: "batch", Books: []batchfactoryv11.CreateBookInput{{
		Title: "book", ID: "source-1", Platform: "15",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	workshopStore := novelfetchworkshop.NewMemoryStore()
	if err := workshopStore.PutConfig(context.Background(), "alice", map[string]any{
		"appConfig": map[string]any{"layout": map[string]any{"apply_to_original": true, "apply_sensitive": true}},
		"knowledgeLibraries": map[string]any{"layout_rules": map[string]any{
			"sensitive_rules": []any{map[string]any{"enabled": true, "find": "坏词", "replace": "合规词", "apply_to_original": true}},
		}},
		"sensitive_ai": map[string]any{"enabled": false},
	}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"code":200,"data":"这是坏词正文","bookinfo":{"category":"女频","genre":"现代悬疑"}}`))
	}))
	defer server.Close()
	coordinator := NewBatchAutomationCoordinator(memoryStore, nil, nil, nil, nil, workshopStore, nil, nil, nil)
	coordinator.SetSourceFetcher(&novelfetchworkshop.UpstreamFetcher{Client: server.Client(), Endpoint: server.URL})
	coordinator.SetSourceClassification(batchFetchClassification{
		RewriteProvider: singleFetchRewriteProvider(func(context.Context, novelfetchworkshop.RewriteRequest) (string, error) {
			return `{"style":"现代悬疑","confidence":0.9,"reason":"正文围绕案件线索推进"}`, nil
		}),
	})

	updated, err := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, batch.Books[0])
	if err != nil {
		t.Fatal(err)
	}
	if updated.SourceText != "这是坏词正文" || updated.SourceMetadata["sensitiveStatus"] != "pending" {
		t.Fatalf("抓取阶段应保留待处理稿件: %+v", updated)
	}
	updated, err = coordinator.runBatchSensitiveStage(context.Background(), "alice", batch.ID, updated.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if updated.SourceText != "这是合规词正文" || updated.TxtText != "这是坏词正文" || mapOrEmpty(updated.SourceMetadata["batchSensitiveStage"])["status"] != "done" {
		t.Fatalf("raw source or processing metadata was lost: %+v", updated)
	}
}

func TestEnsureAutomationSourceClassifiesExistingBodyBeforeProduction(t *testing.T) {
	memoryStore := batchfactoryv11.NewMemoryStore()
	batch, err := memoryStore.CreateBatch(context.Background(), "alice", batchfactoryv11.CreateBatchInput{
		Title: "batch",
		Books: []batchfactoryv11.CreateBookInput{{
			Title:          "book",
			ID:             "source-1",
			SourceText:     "已经获取的正文",
			SourceMetadata: map[string]any{"category": "女频"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	coordinator := NewBatchAutomationCoordinator(memoryStore, nil, nil, nil, nil, nil, nil, nil, nil)
	coordinator.SetSourceClassification(batchFetchClassification{
		RewriteProvider: singleFetchRewriteProvider(func(context.Context, novelfetchworkshop.RewriteRequest) (string, error) {
			return `{"style":"现代女主","confidence":0.9,"reason":"女主关系线突出"}`, nil
		}),
	})

	updated, err := coordinator.ensureAutomationSource(context.Background(), "alice", batch.ID, batch.Books[0])
	if err != nil {
		t.Fatal(err)
	}
	if updated.SourceText != "已经获取的正文" || updated.SourceMetadata["gender"] != "女频" || updated.SourceMetadata["style"] != "现代女主" || updated.SourceMetadata["classifyStatus"] != "classified" {
		t.Fatalf("existing body classification = %#v, want classified metadata without refetch", updated.SourceMetadata)
	}
}

func TestAutomationCountsFromBooksReflectsLiveProgress(t *testing.T) {
	books := map[string]any{
		"a": map[string]any{"status": "completed"},
		"b": map[string]any{"status": "failed"},
		"c": map[string]any{"status": "running"},
		"d": map[string]any{"status": "queued"},
		"e": map[string]any{"status": "blocked"},
		"f": map[string]any{"status": "scheduled"},
	}
	counts := automationCountsFromBooks(books)
	for key, want := range map[string]int{"total": 6, "ready": 1, "failed": 1, "running": 1, "queued": 1, "blocked": 1, "pending": 1} {
		if got := automationNumberValue(counts[key], -1); got != want {
			t.Fatalf("counts[%s] = %d, want %d (counts=%#v)", key, got, want, counts)
		}
	}
}

func TestDeterministicAutomationFailureSkipsBatchRetry(t *testing.T) {
	now := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	entry := map[string]any{"status": "running", "stage": "video", "batchRetryCount": 1}
	err := errors.New("video provider returned HTTP 402（账户余额不足，请充值）")
	if !markDeterministicAutomationFailure(entry, "video", err, "视频提交失败", now) {
		t.Fatal("402 must be treated as a deterministic failure")
	}
	if automationStringValue(entry["status"], "") != "failed" {
		t.Fatalf("status = %#v, want failed", entry["status"])
	}
	if automationNumberValue(entry["batchRetryCount"], 0) != 1 {
		t.Fatalf("batchRetryCount = %#v, want unchanged 1", entry["batchRetryCount"])
	}
	if automationBoolValue(entry["batchRetryPending"]) {
		t.Fatal("deterministic failure must not set batchRetryPending")
	}
	if _, ok := entry["retryAt"]; ok {
		t.Fatal("deterministic failure must not keep retryAt")
	}
	logs, _ := entry["logs"].([]any)
	if len(logs) == 0 || !strings.Contains(automationStringValue(logs[len(logs)-1].(map[string]any)["message"], ""), "确定性失败，跳过回补") {
		t.Fatalf("logs = %#v, want 确定性失败，跳过回补", entry["logs"])
	}

	for _, transient := range []error{
		errors.New("request timed out"),
		errors.New("provider returned HTTP 429"),
		errors.New("provider returned HTTP 503"),
	} {
		if deterministicAutomationFailure(transient) {
			t.Fatalf("%v must remain retryable", transient)
		}
	}
	if deterministicAutomationFailure(batchfactoryv11.ErrConflict) {
		t.Fatal("ErrConflict must remain retryable")
	}
	missingBook := batchFetchDisplayError(errors.New("121 upstream business error 400: 获取书籍信息失败"), batchfactoryv11.Book{BookID: "10816851", Platform: "4"})
	if !deterministicAutomationFailure(missingBook) {
		t.Fatal("a missing upstream book record must not enter the batch retry queue")
	}
}

func TestAutomationBookQueueTransitionIsExplicit(t *testing.T) {
	now := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	entry := map[string]any{"status": "running", "stage": "assets", "updatedAt": now}
	if !markAutomationBookQueued(entry, now) {
		t.Fatal("running book waiting for a concurrency slot must be marked queued")
	}
	if automationStringValue(entry["status"], "") != "queued" || automationStringValue(entry["stage"], "") != "queued" {
		t.Fatalf("queued entry = %#v", entry)
	}
	if !markAutomationBookStarted(entry, now) {
		t.Fatal("queued book must move to running once the slot is acquired")
	}
	if automationStringValue(entry["status"], "") != "running" || automationStringValue(entry["stage"], "") != "assets" {
		t.Fatalf("started entry = %#v", entry)
	}

	retry := map[string]any{"status": "failed", "stage": "video", "batchRetryPending": true, "batchRetryCount": 2}
	if !markAutomationBookQueued(retry, now) {
		t.Fatal("retry book waiting for a slot must be marked queued")
	}
	if automationStringValue(retry["stage"], "") != "video" {
		t.Fatalf("retry stage = %#v, want preserved video stage", retry["stage"])
	}
	if automationNumberValue(retry["batchRetryCount"], 0) != 2 {
		t.Fatalf("retry count = %#v, want unchanged 2", retry["batchRetryCount"])
	}
	if !markAutomationBookStarted(retry, now) {
		t.Fatal("retry book must resume from its failed stage once the slot is acquired")
	}
	if automationStringValue(retry["stage"], "") != "video" || automationBoolValue(retry["batchRetryPending"]) {
		t.Fatalf("retry start entry = %#v", retry)
	}
}

func TestAutomationInitialQueueMarksEveryWaitingBookBeforeFirstSlot(t *testing.T) {
	now := time.Date(2026, 11, 29, 7, 0, 0, 0, time.UTC)
	books := map[string]any{
		"book-a": map[string]any{"status": "running", "stage": "assets"},
		"book-b": map[string]any{"status": "running", "stage": "assets"},
		"book-c": map[string]any{"status": "running", "stage": "assets"},
	}
	queue := []batchfactoryv11.Book{{ID: "book-a"}, {ID: "book-b"}, {ID: "book-c"}}
	if got := markAutomationInitialQueue(books, queue, "full_submit", now); got != 3 {
		t.Fatalf("marked=%d, want all three waiting books", got)
	}
	counts := automationCountsFromBooks(books)
	if got := automationNumberValue(counts["queued"], 0); got != 3 {
		t.Fatalf("queued=%d, want 3 before any worker slot is acquired", got)
	}
	if got := automationNumberValue(counts["running"], 0); got != 0 {
		t.Fatalf("running=%d, want 0 before any worker slot is acquired", got)
	}
}

func TestAutomationBooksMissingSourceReturnsOnlyBooksWithoutProductionLines(t *testing.T) {
	books := []batchfactoryv11.Book{
		{ID: "ready", SourceText: "第一行\n第二行"},
		{ID: "blank", SourceText: " \n\t "},
		{ID: "limited", SourceText: "\n\n", SourceMetadata: map[string]any{"contentRangeLines": 8}},
	}

	missing := automationBooksMissingSource(books)

	if len(missing) != 2 || missing[0].ID != "blank" || missing[1].ID != "limited" {
		t.Fatalf("automationBooksMissingSource() = %#v, want blank and limited", missing)
	}
}

func TestAutomationMergeAudioDurationUsesMeasuredTTSPlan(t *testing.T) {
	duration, _ := json.Marshal(25.25)
	book := batchfactoryv11.Book{SettingsState: batchfactoryv11.SettingsState{Patch: batchfactoryv11.SettingsPatch{
		"audioDurationSeconds": duration,
	}}}
	production := batchfactoryv11.ProductionJob{Tasks: []batchfactoryv11.ProductionTask{
		{ActualDurationSeconds: 9},
		{ActualDurationSeconds: 10},
		{ActualDurationSeconds: 10},
		{ActualDurationSeconds: 10},
		{ActualDurationSeconds: 10},
	}}

	got, err := automationMergeAudioDuration(book, production)

	if err != nil || got != 25.25 {
		t.Fatalf("automationMergeAudioDuration() = %v, %v; want measured TTS duration 25.25", got, err)
	}
}

func TestGenerateBookAudioPlanTargetsOnlyTheRequestedBookAndNeverCreatesAMerge(t *testing.T) {
	ctx := context.Background()
	store := batchfactoryv11.NewMemoryStore()
	batch, err := store.CreateBatch(ctx, "alice", batchfactoryv11.CreateBatchInput{
		Title: "batch",
		Books: []batchfactoryv11.CreateBookInput{
			{Title: "selected", SourceText: "第一行", TxtText: "第一行", SourceMetadata: map[string]any{"rawSourceStatus": "verified", "gender": "男频", "style": "现代", "classifyStatus": "classified"}},
			{Title: "other", SourceText: "第二行", SourceMetadata: map[string]any{"gender": "女频", "style": "现代", "classifyStatus": "classified"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	selected := batch.Books[0]
	coordinator := NewBatchAutomationCoordinator(store, nil, nil, nil, nil, nil, nil, nil, nil)

	_, err = coordinator.GenerateBookAudioPlan(ctx, "alice", batch.ID, selected.ID)

	if err == nil || !strings.Contains(err.Error(), "配音与逐行时长服务未配置") {
		t.Fatalf("GenerateBookAudioPlan() error = %v, want the audio-plan service error", err)
	}
	production, err := store.ListProductionJobs(ctx, "alice", batch.ID)
	if err != nil || len(production) != 0 {
		t.Fatalf("production jobs = %#v, %v; audio planning must not start video production", production, err)
	}
	merges, err := store.ListMergeJobs(ctx, "alice", batch.ID)
	if err != nil || len(merges) != 0 {
		t.Fatalf("merge jobs = %#v, %v; audio planning must not create a merge", merges, err)
	}
}

func TestReusableAutomationProductionRequiresCurrentDirectorAndCompletedMedia(t *testing.T) {
	now := time.Date(2026, 10, 17, 6, 30, 0, 0, time.UTC)
	book := batchfactoryv11.Book{ID: "book-1", DirectorRevision: &batchfactoryv11.DirectorRevision{ID: "director-current"}}
	jobs := []batchfactoryv11.ProductionJob{
		{ID: "old-director", BookID: "book-1", DirectorRevisionID: "director-old", Status: batchfactoryv11.ProductionSucceeded, UpdatedAt: now.Add(time.Minute), Tasks: []batchfactoryv11.ProductionTask{{Status: batchfactoryv11.ProductionSucceeded, MediaURL: "https://media.example/old.mp4"}}},
		{ID: "incomplete", BookID: "book-1", DirectorRevisionID: "director-current", UpdatedAt: now.Add(2 * time.Minute), Tasks: []batchfactoryv11.ProductionTask{{Status: batchfactoryv11.ProductionRunning}}},
		{ID: "reusable", BookID: "book-1", DirectorRevisionID: "director-current", Status: batchfactoryv11.ProductionSucceeded, UpdatedAt: now, Tasks: []batchfactoryv11.ProductionTask{{Status: batchfactoryv11.ProductionSucceeded, MediaURL: "https://media.example/current.mp4"}}},
	}

	got, ok := reusableAutomationProduction(jobs, book)

	if !ok || got.ID != "reusable" {
		t.Fatalf("reusableAutomationProduction() = %#v, %v; want reusable current-director job", got, ok)
	}
}

func TestMergeAutomationPresetConfigKeepsUnifiedConfigurationOverPresetDefaults(t *testing.T) {
	current := map[string]any{
		"videoProvider":   "yfai",
		"videoModelId":    "seedance-2",
		"publishSettings": map[string]any{"websiteProfileId": "unified-profile"},
	}
	config := map[string]any{
		"videoProvider": "autodl_h3",
		"videoModelId":  "minimax-h3",
		"textModelId":   "gemini",
		"publishSettings": map[string]any{
			"websiteProfileId": "preset-profile",
			"organization":     "preset-org",
		},
	}

	merged := mergeAutomationPresetConfig(current, config)

	if merged["videoProvider"] != "yfai" || merged["videoModelId"] != "seedance-2" {
		t.Fatalf("批次统一配置应优先于预设默认，got provider=%v model=%v", merged["videoProvider"], merged["videoModelId"])
	}
	if merged["textModelId"] != "gemini" {
		t.Fatalf("批次未设置的键应由预设填充，got textModelId=%v", merged["textModelId"])
	}
	publish, _ := merged["publishSettings"].(map[string]any)
	if publish["websiteProfileId"] != "unified-profile" {
		t.Fatalf("批次统一 publishSettings 应优先，got %v", publish["websiteProfileId"])
	}
	if publish["organization"] != "preset-org" {
		t.Fatalf("批次未设置的嵌套字段应由预设填充，got %v", publish["organization"])
	}
}

func TestMergeAutomationPresetConfigUsesPresetWhenBatchSettingsAreEmpty(t *testing.T) {
	merged := mergeAutomationPresetConfig(nil, map[string]any{"videoProvider": "autodl_h3", "videoModelId": "minimax-h3"})
	if merged["videoProvider"] != "autodl_h3" || merged["videoModelId"] != "minimax-h3" {
		t.Fatalf("批次没有统一配置时应直接使用预设，got %#v", merged)
	}
}

// 线上事故：重试重新打开了同一条终端 job，视频阶段沿用 jobID+"-video-"+bookID
// 这一重复 requestID，SubmitBookProductionWithOptions 按幂等直接返回旧的失败任务
// （连同旧 provider 与旧错误），从未真正重交。重试必须使用不同的 requestID。
func TestAutomationRetryScopesTheVideoRequestID(t *testing.T) {
	const jobID, bookID = "job_0a9b", "book_411df5a5"
	first := automationVideoRequestID(jobID, bookID, 0, 0)
	if first != jobID+"-video-"+bookID {
		t.Fatalf("首次运行 requestID=%q", first)
	}
	// In-run batch backfill round (batchRetryCount=1) must not replay round 1.
	backfill := automationVideoRequestID(jobID, bookID, 0, 1)
	if backfill != jobID+"-video-"+bookID+"-r0b1" {
		t.Fatalf("回补轮 requestID=%q", backfill)
	}
	// Manual retry after a terminal run reopens the same job id.
	retried := automationVideoRequestID(jobID, bookID, 2, 0)
	if retried != jobID+"-video-"+bookID+"-r2b0" {
		t.Fatalf("重试 requestID=%q", retried)
	}
	for _, other := range []string{backfill, retried} {
		if other == first {
			t.Fatal("重试/回补 requestID 必须与首次运行不同，否则会命中旧失败任务")
		}
	}
}

// 合成同样按 requestID 幂等；网络中断后的回补或人工重试不能再次命中
// 上一轮已经 failed 的合成记录，否则看起来在重试，实际没有重新合成。
func TestAutomationRetryScopesTheMergeRequestID(t *testing.T) {
	const jobID, bookID = "job_0a9b", "book_411df5a5"
	first := automationMergeRequestID(jobID, bookID, 0, 0)
	backfill := automationMergeRequestID(jobID, bookID, 0, 1)
	retried := automationMergeRequestID(jobID, bookID, 2, 0)
	if first == backfill || first == retried || backfill == retried {
		t.Fatalf("合成 requestID 必须随回补/重试变化: first=%q backfill=%q retried=%q", first, backfill, retried)
	}
}

// 线上事故：任务 running 时点重试，Retry 会在同一 jobID 上再起一轮 run，
// 旧 run 的 worker 随后把书写成 stopped（“测试任务已停止”）。running 必须直接 409。
func TestRetryRefusesRunningJobWithoutLaunchingAnotherRun(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "automation.json")
	coordinator := &BatchAutomationCoordinator{path: path, now: func() time.Time { return now }}
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-running": {
			"id": "job-running", "owner": "alice", "batchId": "batch-1", "state": "running",
			"books": map[string]any{
				"book-failed":  map[string]any{"status": "failed", "stage": "comic_images"},
				"book-running": map[string]any{"status": "running", "stage": "comic_images"},
			},
		},
	}}
	if err := coordinator.saveLocked(state); err != nil {
		t.Fatal(err)
	}
	result, err := coordinator.Retry(context.Background(), "alice", "batch-1", nil)
	if !errors.Is(err, batchfactoryv11.ErrConflict) || !strings.Contains(err.Error(), "任务正在执行，完成后再重试") {
		t.Fatalf("Retry err=%v result=%#v, want 409 任务正在执行", err, result)
	}
	coordinator.controlMu.Lock()
	epochs := len(coordinator.runEpochs)
	coordinator.controlMu.Unlock()
	if epochs != 0 {
		t.Fatalf("running 时重试不得启动新 run，runEpochs=%#v", coordinator.runEpochs)
	}
	reloaded, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	books := reloaded.Jobs["job-running"]["books"].(map[string]any)
	if books["book-failed"].(map[string]any)["status"] != "failed" {
		t.Fatalf("被拒绝的重试不得改动书状态: %#v", books["book-failed"])
	}
}

// 与 Retry 一致：running 时 Resume 也必须 409，不能再起第二个 run。
func TestResumeRefusesRunningJobWithoutLaunchingAnotherRun(t *testing.T) {
	now := time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "automation.json")
	coordinator := &BatchAutomationCoordinator{path: path, now: func() time.Time { return now }}
	counts := map[string]any{"total": float64(2), "running": float64(1), "failed": float64(1), "ready": float64(0)}
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-running": {
			"id": "job-running", "owner": "alice", "batchId": "batch-1", "state": "running", "counts": counts,
			"books": map[string]any{
				"book-failed":  map[string]any{"status": "failed", "stage": "comic_images"},
				"book-running": map[string]any{"status": "running", "stage": "comic_images"},
			},
		},
	}}
	if err := coordinator.saveLocked(state); err != nil {
		t.Fatal(err)
	}
	result, err := coordinator.Resume(context.Background(), "alice", "batch-1")
	if !errors.Is(err, batchfactoryv11.ErrConflict) || !strings.Contains(err.Error(), "任务正在执行，完成后再继续") {
		t.Fatalf("Resume err=%v result=%#v, want 409 任务正在执行", err, result)
	}
	coordinator.controlMu.Lock()
	epochs := len(coordinator.runEpochs)
	coordinator.controlMu.Unlock()
	if epochs != 0 {
		t.Fatalf("running 时 Resume 不得启动新 run，runEpochs=%#v", coordinator.runEpochs)
	}
	reloaded, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	job := reloaded.Jobs["job-running"]
	if automationStringValue(job["state"], "") != "running" {
		t.Fatalf("被拒绝的 Resume 不得改动 job 状态: %#v", job["state"])
	}
	before, _ := json.Marshal(counts)
	after, _ := json.Marshal(job["counts"])
	if string(before) != string(after) {
		t.Fatalf("被拒绝的 Resume 不得改动 counts: before=%s after=%s", before, after)
	}
	books := job["books"].(map[string]any)
	if books["book-failed"].(map[string]any)["status"] != "failed" || books["book-running"].(map[string]any)["status"] != "running" {
		t.Fatalf("被拒绝的 Resume 不得改动书状态: %#v", books)
	}
}

// 重试只挑未成功的书；已完成/已发布、正在执行的书不进新一轮 run。
func TestSelectRetryableAutomationBooksSkipsSucceededAndRunning(t *testing.T) {
	books := map[string]any{
		"ready":      map[string]any{"status": "completed", "stage": "completed"},
		"published":  map[string]any{"status": "completed", "stage": "published"},
		"running":    map[string]any{"status": "running", "stage": "comic_images"},
		"queued":     map[string]any{"status": "queued", "stage": "assets"},
		"failed":     map[string]any{"status": "failed", "stage": "comic_images"},
		"stopped":    map[string]any{"status": "stopped", "stage": "comic_publish"},
		"blocked":    map[string]any{"status": "blocked", "stage": "preflight"},
		"waiting":    map[string]any{"status": "scheduled", "stage": "waiting_submit"},
		"confirming": map[string]any{"status": "pending_confirmation", "stage": "sensitive_review"},
		"never-ran":  map[string]any{},
	}

	selected := selectRetryableAutomationBooks(books, nil)
	for _, id := range []string{"ready", "published", "running"} {
		if selected[id] {
			t.Fatalf("%s must not be retried: %#v", id, selected)
		}
	}
	for _, id := range []string{"failed", "stopped", "blocked", "queued", "waiting", "confirming", "never-ran"} {
		if !selected[id] {
			t.Fatalf("%s must be retried: %#v", id, selected)
		}
	}

	// 显式 bookIds 只是收窄范围，不能把已成功的书拉回来重跑。
	requested := selectRetryableAutomationBooks(books, map[string]bool{"ready": true, "failed": true, "not-tracked": true})
	if len(requested) != 1 || !requested["failed"] {
		t.Fatalf("explicit selection = %#v, want only failed", requested)
	}
}

// 书号填错导致的抓取失败是确定性的：同一书号重试没有意义，但用户改过书号后
// 必须能重新抓取，否则只能手工改数据库状态。
func TestRetryReselectsFetchFailureAfterSourceBookIDChanged(t *testing.T) {
	entry := map[string]any{
		"status": "failed", "stage": "fetch_original",
		"error": "自动获取正文失败：书号 111111 在七猫付费无法读取：请检查ID是否正确",
	}
	if automationBookRetryable(entry, "111111") {
		t.Fatal("同一书号反复失败不应重试")
	}
	if !automationBookRetryable(entry, "794582") {
		t.Fatal("书号变化后必须允许重试")
	}
	selected := selectRetryableAutomationBooks(map[string]any{"book-1": entry}, nil, map[string]string{"book-1": "794582"})
	if !selected["book-1"] {
		t.Fatalf("changed source book id must be selected: %#v", selected)
	}
	skipped := selectRetryableAutomationBooks(map[string]any{"book-1": entry}, nil, map[string]string{"book-1": "111111"})
	if skipped["book-1"] {
		t.Fatalf("unchanged source book id must not be selected: %#v", skipped)
	}
}

// 上游抓取失败后，用户在“编辑内容”里粘贴并保存了完整原文，就应直接从
// 文本生产继续，不能因为书号没变而继续挡在 fetch_original。
func TestRetryReselectsFetchFailureAfterVerifiedOriginalWasSaved(t *testing.T) {
	entry := map[string]any{
		"status": "failed", "stage": "fetch_original",
		"error": "自动获取正文失败：书号 111111 在七猫付费无法读取：请检查ID是否正确",
	}
	book := batchfactoryv11.Book{
		ID: "book-1", BookID: "111111", SourceText: "人工粘贴的完整原文。", TxtText: "人工粘贴的完整原文。",
		SourceMetadata: map[string]any{"rawSourceStatus": "verified"},
	}
	if !automationFetchFailureRecoveredBySavedOriginal(entry, book) {
		t.Fatal("已保存完整原文后必须允许继续文本生产")
	}
	book.SourceMetadata["rawSourceStatus"] = "unverified"
	if automationFetchFailureRecoveredBySavedOriginal(entry, book) {
		t.Fatal("未验证的临时正文不能绕过确定性抓取失败")
	}
}

// 全部书都已成功时重试必须明确报错，不能静默启动一个空 run。
func TestRetryWithoutUnfinishedBooksReturnsConflict(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 30, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "automation.json")
	coordinator := &BatchAutomationCoordinator{path: path, now: func() time.Time { return now }}
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-done": {
			"id": "job-done", "owner": "alice", "batchId": "batch-1", "state": "completed",
			"books": map[string]any{
				"book-1": map[string]any{"status": "completed", "stage": "published"},
				"book-2": map[string]any{"status": "completed", "stage": "completed"},
			},
		},
	}}
	if err := coordinator.saveLocked(state); err != nil {
		t.Fatal(err)
	}
	if _, err := coordinator.Retry(context.Background(), "alice", "batch-1", nil); !errors.Is(err, batchfactoryv11.ErrConflict) || !strings.Contains(err.Error(), "没有需要重试的书") {
		t.Fatalf("Retry err=%v, want 没有需要重试的书", err)
	}
	if _, err := coordinator.Retry(context.Background(), "alice", "batch-1", []string{"book-1"}); !errors.Is(err, batchfactoryv11.ErrConflict) || !strings.Contains(err.Error(), "没有需要重试的书") {
		t.Fatalf("显式指定已成功的书时 err=%v, want 没有需要重试的书", err)
	}
	coordinator.controlMu.Lock()
	epochs := len(coordinator.runEpochs)
	coordinator.controlMu.Unlock()
	if epochs != 0 {
		t.Fatalf("空集合不得启动 run，runEpochs=%#v", coordinator.runEpochs)
	}
}

// 旧 run 只能看到自己的 epoch：新一轮启动后，旧 run 既不能写 job 终态，
// 也不能把仍有书在跑的书目统计成 failed。
func TestOldRunEpochCannotOverwriteNewRunTerminalState(t *testing.T) {
	coordinator := &BatchAutomationCoordinator{runEpochs: map[string]int64{"job-1": 2}}
	if coordinator.isCurrentRun("job-1", 1) {
		t.Fatal("旧 epoch 不能被当作当前 run")
	}
	if !coordinator.runSuperseded("job-1", 1) {
		t.Fatal("旧 epoch 必须被识别为已被新一轮取代")
	}
	if !coordinator.isCurrentRun("job-1", 2) {
		t.Fatal("最新 epoch 才是当前 run")
	}
	if coordinator.runSuperseded("job-1", 2) {
		t.Fatal("当前 run 不应被标记为被取代")
	}

	runningEntry := map[string]any{"status": "running"}
	if automationEntryTerminal(runningEntry) {
		t.Fatal("running 的书不是终态，run() 不能写 job 终态")
	}
	for _, status := range []string{"completed", "failed", "blocked", "stopped", "scheduled", "pending_confirmation", "paused"} {
		if !automationEntryTerminal(map[string]any{"status": status}) {
			t.Fatalf("%s 应视为终态/等待态", status)
		}
	}
}

// ctx 被新一轮取代时，书不能写成 stopped/“测试任务已停止”，应保留原状态并标注接管。
func TestSupersededAutomationEntryKeepsStatusInsteadOfStopped(t *testing.T) {
	now := time.Date(2026, 11, 5, 8, 48, 3, 0, time.UTC)
	entry := map[string]any{"status": "running", "stage": "comic_images", "message": "正在生成第 12/35 页"}
	markAutomationEntrySuperseded(entry, now)
	if automationStringValue(entry["status"], "") != "running" {
		t.Fatalf("status=%#v, want running kept", entry["status"])
	}
	if !automationBoolValue(entry["supersededByRun"]) {
		t.Fatalf("entry=%#v, want supersededByRun marker", entry)
	}
	if automationStringValue(entry["message"], "") != "正在生成第 12/35 页" {
		t.Fatalf("message=%#v, must keep the real progress message", entry["message"])
	}
	if strings.Contains(automationStringValue(entry["message"], ""), "测试任务已停止") {
		t.Fatal("被取代的书不能显示成用户主动停止")
	}
	logs, _ := entry["logs"].([]any)
	if len(logs) == 0 || !strings.Contains(automationStringValue(logs[len(logs)-1].(map[string]any)["message"], ""), "新一轮接管") {
		t.Fatalf("logs=%#v, want 接管记录", entry["logs"])
	}
}

// 旧 epoch 的 run 结束后不能把新 run 的 job 终态覆盖成 failed/completed。
func TestRunWithStaleEpochDoesNotWriteTerminalJobState(t *testing.T) {
	now := time.Date(2026, 11, 5, 9, 45, 0, 0, time.UTC)
	coordinator := &BatchAutomationCoordinator{
		now:       func() time.Time { return now },
		runEpochs: map[string]int64{"job-stale": 2},
	}
	entry := map[string]any{"status": "completed", "stage": "published"}
	job := map[string]any{"id": "job-stale", "owner": "alice", "batchId": "batch-1", "state": "running", "books": map[string]any{"book-1": entry}}
	batch := batchfactoryv11.Batch{ID: "batch-1", Books: []batchfactoryv11.Book{{ID: "book-1"}}}

	coordinator.run(context.Background(), 1, "alice", "batch-1", "job-stale", job, batch)

	if automationStringValue(job["state"], "") != "running" {
		t.Fatalf("stale run 覆盖了 job 终态: %#v", job["state"])
	}
	if _, ok := job["completedAt"]; ok {
		t.Fatalf("stale run 不得写入 completedAt: %#v", job)
	}
}

func writeLegacyAutomationState(t *testing.T, path string, state automationStateFile) {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newDispatchTestCoordinator(path string, now time.Time) *BatchAutomationCoordinator {
	return NewBatchAutomationCoordinator(batchfactoryv11.NewMemoryStore(), nil, nil, nil, nil, nil, nil,
		NewFileAutomationStatusReader(path), func() time.Time { return now })
}

// 一本失败排了书级续跑时，只要同批还有书在跑，调度器就不能启动续跑：
// launchRun 会取消当前 run，把正在出图的书打断重来。等这一轮收尾后再派发。
func TestDispatchDueJobsWaitsForActiveBooksBeforeBookRetry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "automation.json")
	now := time.Date(2026, 11, 5, 10, 30, 0, 0, time.UTC)
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-retry": {
			"id": "job-retry", "owner": "alice", "batchId": "batch-1",
			"state": "running", "updatedAt": now,
			"counts": automationCounts(2, 1, 1, 0),
			"books": map[string]any{
				"book-1": map[string]any{"bookId": "book-1", "status": "running", "stage": "comic_images"},
				"book-2": map[string]any{
					"bookId": "book-2", "status": "failed", "stage": "comic_images",
					"retryRequested": true, "retryAt": now.Add(-time.Minute),
				},
			},
		},
	}}
	writeLegacyAutomationState(t, path, state)
	coordinator := newDispatchTestCoordinator(path, now)

	if err := coordinator.DispatchDueJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	job := got.Jobs["job-retry"]
	if automationStringValue(job["state"], "") != "running" {
		t.Fatalf("job state=%#v, want running: 还有书在跑时不得启动续跑", job["state"])
	}
	books, _ := job["books"].(map[string]any)
	book, _ := books["book-2"].(map[string]any)
	if automationStringValue(book["status"], "") != "failed" {
		t.Fatalf("book-2 status=%#v, want failed（续跑必须等本轮收尾）", book["status"])
	}
	if !automationBoolValue(book["retryRequested"]) {
		t.Fatalf("book-2 必须保留 retryRequested 供收尾后派发")
	}
}

// 空闲超过阈值且没有任何 running/queued 书的 running job 必须被回收成 failed，
// 并清掉残留在 stopped 书上的重试标记。
func TestDispatchDueJobsReclaimsZombieRunningJobWithoutActiveBooks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "automation.json")
	now := time.Date(2026, 11, 5, 10, 30, 0, 0, time.UTC)
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-zombie": {
			"id": "job-zombie", "owner": "alice", "batchId": "batch-1",
			"state": "running", "updatedAt": now.Add(-(automationZombieRunningIdleTimeout + time.Minute)),
			"counts": automationCounts(2, 1, 1, 0),
			"books": map[string]any{
				"book-1": map[string]any{"bookId": "book-1", "status": "failed", "stage": "comic_images"},
				"book-2": map[string]any{
					"bookId": "book-2", "status": "stopped", "stage": "stopped",
					"retryRequested": true, "retryAt": now.Add(-30 * time.Minute),
				},
			},
		},
	}}
	writeLegacyAutomationState(t, path, state)
	coordinator := newDispatchTestCoordinator(path, now)

	if err := coordinator.DispatchDueJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	job := got.Jobs["job-zombie"]
	if automationStringValue(job["state"], "") != "failed" {
		t.Fatalf("zombie job state=%#v, want failed", job["state"])
	}
	if automationStringValue(job["lastError"], "") != automationZombieRunningMessage {
		t.Fatalf("lastError=%#v, want %q", job["lastError"], automationZombieRunningMessage)
	}
	if _, ok := job["completedAt"]; !ok {
		t.Fatalf("zombie job 必须有 completedAt: %#v", job)
	}
	counts, _ := job["counts"].(map[string]any)
	asInt := func(value any) int {
		switch typed := value.(type) {
		case int:
			return typed
		case float64:
			return int(typed)
		}
		return -1
	}
	if running := asInt(counts["running"]); running != 0 {
		t.Fatalf("counts=%#v, running 必须归零", counts)
	}
	if failed := asInt(counts["failed"]); failed != 2 {
		t.Fatalf("counts=%#v, failed 必须是 2", counts)
	}
	books, _ := job["books"].(map[string]any)
	entry, _ := books["book-2"].(map[string]any)
	if _, ok := entry["retryRequested"]; ok {
		t.Fatalf("stopped 书的 retryRequested 必须被清除: %#v", entry)
	}
	if _, ok := entry["retryAt"]; ok {
		t.Fatalf("stopped 书的 retryAt 必须被清除: %#v", entry)
	}
	logs, _ := job["logs"].([]any)
	if len(logs) == 0 {
		t.Fatal("僵尸回收必须写一条 job 日志")
	}
	last, _ := logs[len(logs)-1].(map[string]any)
	if automationStringValue(last["message"], "") != automationZombieRunningMessage {
		t.Fatalf("job log = %#v, want reclaim message", last)
	}
}

// 长时间没有任何状态写入的 running job 必须回收，即使还有书挂着 running：
// 书级停滞由停滞看门狗负责跳过，僵尸回收不能因为一本书在跑就永远失效。
func TestDispatchDueJobsReclaimsRunningJobWithActiveBook(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "automation.json")
	now := time.Date(2026, 11, 5, 10, 30, 0, 0, time.UTC)
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-active": {
			"id": "job-active", "owner": "alice", "batchId": "batch-1",
			"state": "running", "updatedAt": now.Add(-(automationZombieRunningIdleTimeout + time.Minute)),
			"counts": automationCounts(2, 1, 0, 1),
			"books": map[string]any{
				"book-1": map[string]any{"bookId": "book-1", "status": "running", "stage": "video"},
				"book-2": map[string]any{"bookId": "book-2", "status": "completed", "stage": "published"},
			},
		},
	}}
	writeLegacyAutomationState(t, path, state)
	coordinator := newDispatchTestCoordinator(path, now)

	if err := coordinator.DispatchDueJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	job := got.Jobs["job-active"]
	if automationStringValue(job["state"], "") != "failed" {
		t.Fatalf("长时间无进展的 job 必须回收: %#v", job["state"])
	}
	books, _ := job["books"].(map[string]any)
	book, _ := books["book-1"].(map[string]any)
	if automationStringValue(book["status"], "") != "failed" {
		t.Fatalf("被回收的 running 书必须落 failed: %#v", book)
	}
	if automationStringValue(book["message"], "") != automationZombieRunningMessage {
		t.Fatalf("被回收的书必须留下可读状态: %#v", book)
	}
	if automationStringValue(book["stage"], "") != "video" {
		t.Fatalf("回收不得丢失阶段信息: %#v", book)
	}
}

// 刚更新过的 running job 即使书都终态也不能回收，避免误杀刚接管的轮次。
func TestDispatchDueJobsKeepsRecentlyUpdatedRunningJob(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "automation.json")
	now := time.Date(2026, 11, 5, 10, 30, 0, 0, time.UTC)
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-fresh": {
			"id": "job-fresh", "owner": "alice", "batchId": "batch-1",
			"state": "running", "updatedAt": now.Add(-time.Minute),
			"counts": automationCounts(1, 0, 1, 0),
			"books": map[string]any{
				"book-1": map[string]any{"bookId": "book-1", "status": "failed", "stage": "comic_images"},
			},
		},
	}}
	writeLegacyAutomationState(t, path, state)
	coordinator := newDispatchTestCoordinator(path, now)

	if err := coordinator.DispatchDueJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	if automationStringValue(got.Jobs["job-fresh"]["state"], "") != "running" {
		t.Fatalf("刚更新过的 job 不得回收: %#v", got.Jobs["job-fresh"]["state"])
	}
}

// 终态写入清掉 retryRequested/retryAt 后，DispatchDueJobs 不能再把该 job 派发回 running。
func TestTerminalJobWriteClearsResidualRetryMarks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "automation.json")
	now := time.Date(2026, 11, 5, 11, 0, 0, 0, time.UTC)
	state := automationStateFile{Version: 1, Jobs: map[string]map[string]any{
		"job-done": {
			"id": "job-done", "owner": "alice", "batchId": "batch-1",
			"state": "failed", "updatedAt": now.Add(-time.Minute),
			"retryRequested": true, "retryAt": now.Add(-time.Minute),
			"books": map[string]any{
				"book-1": map[string]any{
					"bookId": "book-1", "status": "failed", "stage": "comic_images",
					"retryRequested": true, "retryAt": now.Add(-time.Minute),
				},
			},
		},
	}}
	writeLegacyAutomationState(t, path, state)
	coordinator := newDispatchTestCoordinator(path, now)

	loaded, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	job := loaded.Jobs["job-done"]
	if !automationJobHasRetryRequest(job) {
		t.Fatal("前置条件：job 应带有残留重试标记")
	}
	if err := coordinator.setJob("alice", "batch-1", "job-done", job); err != nil {
		t.Fatal(err)
	}
	if automationJobHasRetryRequest(job) {
		t.Fatalf("终态写入必须清掉任务级重试标记: %#v", job)
	}
	books, _ := job["books"].(map[string]any)
	entry, _ := books["book-1"].(map[string]any)
	if _, ok := entry["retryRequested"]; ok {
		t.Fatalf("终态写入必须清掉书上的 retryRequested: %#v", entry)
	}
	if _, ok := entry["retryAt"]; ok {
		t.Fatalf("终态写入必须清掉书上的 retryAt: %#v", entry)
	}
	if automationStringValue(entry["status"], "") != "failed" {
		t.Fatalf("只清标记，不得改业务状态: %#v", entry["status"])
	}

	if err := coordinator.DispatchDueJobs(context.Background()); err != nil {
		t.Fatal(err)
	}
	got, err := coordinator.loadLocked()
	if err != nil {
		t.Fatal(err)
	}
	persisted := got.Jobs["job-done"]
	if automationStringValue(persisted["state"], "") != "failed" {
		t.Fatalf("终态清理后不得被重新派发: %#v", persisted["state"])
	}
	persistedBooks, _ := persisted["books"].(map[string]any)
	persistedEntry, _ := persistedBooks["book-1"].(map[string]any)
	if _, ok := persistedEntry["retryAt"]; ok {
		t.Fatalf("派发后仍残留 retryAt: %#v", persistedEntry)
	}
}

func TestRetryableComicAutomationErrorTreatsModelShapeErrorsAsRetryable(t *testing.T) {
	// 文本模型返回结构不符时外层包的是 ErrUnavailable，但它属于模型抖动，
	// 必须允许自动重试，否则整本会被判成确定性失败而停摆。
	err := fmt.Errorf("%w: 文本模型输出不符合当前格式要求，可重试：characters[0] 缺少提示词", batchfactoryv11.ErrUnavailable)
	if !retryableComicAutomationError(err) {
		t.Fatal("model shape error must be retryable")
	}
	if retryableComicAutomationError(fmt.Errorf("%w: 缺少漫画提示词配置", batchfactoryv11.ErrInvalid)) {
		t.Fatal("config error must stay permanent")
	}
}

// 书本 worker 修改自己的 entry 时不能影响共享 job 快照，否则 persist 线程
// 遍历/序列化会与 worker 写入并发触发 concurrent map read and map write。
func TestCloneAutomationEntryDeepCopiesNestedMaps(t *testing.T) {
	nodes := map[string]any{"p1": map[string]any{"state": "running"}}
	entry := map[string]any{
		"nodes": nodes,
		"logs":  []any{map[string]any{"message": "a"}},
		"tags":  map[string]string{"k": "v"},
	}
	cloned := cloneAutomationEntry(entry)
	nodes["p1"].(map[string]any)["state"] = "failed"
	entry["logs"].([]any)[0].(map[string]any)["message"] = "b"
	entry["tags"].(map[string]string)["k"] = "changed"
	if got := cloned["nodes"].(map[string]any)["p1"].(map[string]any)["state"]; got != "running" {
		t.Fatalf("nested map must be copied, got %v", got)
	}
	if got := cloned["logs"].([]any)[0].(map[string]any)["message"]; got != "a" {
		t.Fatalf("nested slice value must be copied, got %v", got)
	}
	if got := cloned["tags"].(map[string]string)["k"]; got != "v" {
		t.Fatalf("nested string map must be copied, got %v", got)
	}
}

func TestAutomationTextDuplicateKey(t *testing.T) {
	textMode := batchfactoryv11.SettingsPatch{"productionMode": mustJSON("text")}
	settings := batchfactoryv11.SettingsPatch{"productionMode": mustJSON("text"), "textFontSize": mustJSON(44)}
	comicMode := batchfactoryv11.SettingsPatch{"productionMode": mustJSON("comic")}
	sameA := batchfactoryv11.Book{ID: "a", BookID: "794582", TxtText: "相同正文", SettingsState: batchfactoryv11.SettingsState{Patch: settings}}
	sameB := batchfactoryv11.Book{ID: "b", BookID: "794582", TxtText: "相同正文", SettingsState: batchfactoryv11.SettingsState{Patch: settings}}
	batch := batchfactoryv11.Batch{SettingsState: batchfactoryv11.SettingsState{Patch: textMode}}
	if automationTextDuplicateKey(batch, sameA) == "" || automationTextDuplicateKey(batch, sameA) != automationTextDuplicateKey(batch, sameB) {
		t.Fatalf("identical text books must share a duplicate key")
	}
	differentSettings := sameB
	differentSettings.SettingsState.Patch = batchfactoryv11.SettingsPatch{"productionMode": mustJSON("text"), "textFontSize": mustJSON(64)}
	if automationTextDuplicateKey(batch, sameA) == automationTextDuplicateKey(batch, differentSettings) {
		t.Fatalf("different text settings must produce different keys")
	}
	emptyContent := batchfactoryv11.Book{ID: "c", SettingsState: batchfactoryv11.SettingsState{Patch: settings}}
	if automationTextDuplicateKey(batch, emptyContent) != "" {
		t.Fatalf("books without content and book id must not participate")
	}
	if automationTextDuplicateKey(batchfactoryv11.Batch{SettingsState: batchfactoryv11.SettingsState{Patch: comicMode}}, sameA) != "" {
		t.Fatalf("comic mode must not participate in text duplicate detection")
	}
}

func TestAutomationBookSkippedLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	entry := map[string]any{"bookId": "b2", "status": "queued", "stage": "queued"}
	markAutomationBookSkipped(entry, "b1", "in_progress", "序号1正在生成同一本书，此任务已跳过", now)
	if entry["status"] != "skipped" || entry["stage"] != "skipped" || entry["duplicateOf"] != "b1" || entry["duplicateState"] != "in_progress" {
		t.Fatalf("skip fields missing: %v", entry)
	}
	if !automationEntryTerminal(entry) {
		t.Fatalf("skipped entries must be terminal")
	}
	if automationBookRetryable(entry) {
		t.Fatalf("skipped entries must not be batch-retryable")
	}
	entry["skipBypass"] = true
	resetRetryableAutomationBooks(map[string]any{"b2": entry}, nil, now)
	if entry["status"] != "running" || entry["stage"] != "text_process" || entry["resumeStage"] != "" {
		t.Fatalf("skipped book must restart the full pipeline: %v", entry)
	}
	if _, kept := entry["skipBypass"]; !kept {
		t.Fatalf("skipBypass must survive the reset for the next run dispatch")
	}
	if _, stale := entry["duplicateState"]; stale {
		t.Fatalf("duplicate markers must be cleared on explicit regen")
	}
}

func TestNormalizeTextPublishCollisionSelfHeal(t *testing.T) {
	entry := map[string]any{
		"bookId": "b", "status": "failed", "stage": "text_publish",
		"error":                          "IMAGE_ALREADY_IN_CAROUSEL",
		"textPendingPublishCollectionId": "old-pending-collection",
		"textCollectionId":               "old-collection",
		"textPublishIntentId":            "old-intent",
		"textImageIDs":                   []any{135197.0, 135198.0},
		"textImageSignatures":            []any{"old-signature-a", "old-signature-b"},
		"textPublishRecord":              map[string]any{"status": "upload_incomplete", "collectionId": "old-collection"},
		"textPublishReceipt":             map[string]any{"confirmed": false},
		"publishState":                   "upload_incomplete",
		"publishError":                   "IMAGE_ALREADY_IN_CAROUSEL",
		"frozenTextSettings": string(mustJSON(batchfactoryv11.SettingsPatch{
			"productionMode":       mustJSON("text"),
			"renderUniquenessSeed": mustJSON("old-seed"),
		})),
	}
	state := automationStateFile{Jobs: map[string]map[string]any{"job": {"books": map[string]any{"b": entry}}}}
	if !normalizeAlreadyUploadedAutomationState(&state) {
		t.Fatalf("collision failure must trigger the self-heal")
	}
	if entry["status"] != "failed" || !automationBoolValue(entry["retryRequested"]) || !automationBoolValue(entry["textSeedHealed"]) {
		t.Fatalf("healed entry must request an automatic retry once: %v", entry)
	}
	if entry["stage"] != "text_render" {
		t.Fatalf("collision self-heal must restart the full text render, got stage %v", entry["stage"])
	}
	for _, stale := range []string{
		"textPendingPublishCollectionId",
		"textCollectionId",
		"textPublishIntentId",
		"textImageIDs",
		"textImageSignatures",
		"textPublishRecord",
		"textPublishReceipt",
		"publishState",
		"publishError",
	} {
		if value, exists := entry[stale]; exists {
			t.Fatalf("collision self-heal retained stale %s=%v", stale, value)
		}
	}
	var frozen batchfactoryv11.SettingsPatch
	if err := json.Unmarshal([]byte(entry["frozenTextSettings"].(string)), &frozen); err != nil {
		t.Fatal(err)
	}
	if string(frozen["renderUniquenessSeed"]) == `"old-seed"` {
		t.Fatalf("the render seed must be rotated during self-heal")
	}
	if normalizeAlreadyUploadedAutomationState(&state) {
		t.Fatalf("the self-heal must run only once per book")
	}
}
