package novelcreation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"qiantie/backend/internal/batchfactoryv11"
)

func requestTestRawFingerprint(value any) string {
	raw, _ := json.Marshal(value)
	digest := sha256.Sum256(raw)
	return hex.EncodeToString(digest[:])
}
func requestTestLegacyFingerprint(r batchfactoryv11.TextCompletionRequest) string {
	return requestTestRawFingerprint(struct {
		Messages            []batchfactoryv11.TextCompletionMessage
		SystemPrompt        string
		UserPrompt          string
		Temperature         float64
		MaxTokens           int
		DisableJSONResponse bool
	}{r.Messages, r.SystemPrompt, r.UserPrompt, r.Temperature, r.MaxTokens, r.DisableJSONResponse})
}
func requestTestInput() batchfactoryv11.TextCompletionRequest {
	return batchfactoryv11.TextCompletionRequest{Messages: []batchfactoryv11.TextCompletionMessage{{Role: "user", Content: "saved input"}}, SystemPrompt: "system", UserPrompt: "draft", Temperature: .65, MaxTokens: 400, DisableJSONResponse: true}
}
func TestRequestFingerprintStableLocalContract(t *testing.T) {
	request := requestTestInput()
	if fingerprint(request) != requestTestLegacyFingerprint(request) {
		t.Fatal("zero transport metadata changed the BASE request digest")
	}
	if fingerprint(&request) != fingerprint(request) {
		t.Fatal("pointer and value request serialization disagree")
	}
	var nilRequest *batchfactoryv11.TextCompletionRequest
	if fingerprint(nilRequest) != requestTestRawFingerprint(nilRequest) {
		t.Fatal("nil pointer serialization changed")
	}
	for _, value := range []any{nil, "plain", []string{"a", "b"}, map[string]any{"Timeout": 0, "ExtraBody": nil}, struct {
		Timeout   int
		ExtraBody map[string]any
	}{0, nil}, ModelCallMetadata{ChosenModelID: "model"}} {
		if fingerprint(value) != requestTestRawFingerprint(value) {
			t.Fatalf("unrelated fingerprint type changed: %T", value)
		}
	}
}
func requestTestChanges() map[string]func(*batchfactoryv11.TextCompletionRequest) {
	return map[string]func(*batchfactoryv11.TextCompletionRequest){
		"timeout":                func(r *batchfactoryv11.TextCompletionRequest) { r.Timeout = time.Second },
		"extra-parameter":        func(r *batchfactoryv11.TextCompletionRequest) { r.ExtraBody = map[string]any{"top_p": .9} },
		"extra-zero-valued-key":  func(r *batchfactoryv11.TextCompletionRequest) { r.ExtraBody = map[string]any{"temperature": 0} },
		"extra-empty-is-not-nil": func(r *batchfactoryv11.TextCompletionRequest) { r.ExtraBody = map[string]any{} },
		"omit-temperature":       func(r *batchfactoryv11.TextCompletionRequest) { r.OmitTemperature = true },
		"omit-max-tokens":        func(r *batchfactoryv11.TextCompletionRequest) { r.OmitMaxTokens = true },
		"temperature":            func(r *batchfactoryv11.TextCompletionRequest) { r.Temperature++ },
		"max-tokens":             func(r *batchfactoryv11.TextCompletionRequest) { r.MaxTokens++ },
		"messages": func(r *batchfactoryv11.TextCompletionRequest) {
			r.Messages = []batchfactoryv11.TextCompletionMessage{{Role: "user", Content: "changed"}}
		},
		"system":          func(r *batchfactoryv11.TextCompletionRequest) { r.SystemPrompt += " changed" },
		"user":            func(r *batchfactoryv11.TextCompletionRequest) { r.UserPrompt += " changed" },
		"response-format": func(r *batchfactoryv11.TextCompletionRequest) { r.DisableJSONResponse = false },
	}
}
func TestRequestFingerprintIncludesAllParameters(t *testing.T) {
	request := requestTestInput()
	for name, change := range requestTestChanges() {
		t.Run(name, func(t *testing.T) {
			changed := request
			change(&changed)
			if fingerprint(changed) == fingerprint(request) {
				t.Fatal("provider parameter omitted from digest")
			}
		})
	}
}
func requestTestJournal(t *testing.T, request batchfactoryv11.TextCompletionRequest, stored, state string) (serviceFixture, context.Context, Run) {
	t.Helper()
	f := newServiceFixture(t, nil)
	run := queuedWorkerRun(t, f)
	lease, _, err := f.service.claim(context.Background(), "alice", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(context.Background(), journalKey{}, &callJournal{f.store, lease})
	execution, _, err := f.store.GetExecution(ctx, "alice", run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if state != "" {
		execution.Calls["target"] = CallRecord{Fingerprint: stored, State: state, Response: "historical result", ErrorCode: ErrModelRateLimited, ErrorMessage: "saved rejection"}
	}
	if err = f.store.PutExecution(ctx, execution); err != nil {
		t.Fatal(err)
	}
	return f, ctx, run
}
func requestTestGenerations(request batchfactoryv11.TextCompletionRequest) map[string]string {
	return map[string]string{"BASE": requestTestLegacyFingerprint(request), "3436-zero-null": requestTestRawFingerprint(request)}
}
func TestRequestFingerprintBothJournalGenerations(t *testing.T) {
	request := requestTestInput()
	for generation, stored := range requestTestGenerations(request) {
		for _, state := range []string{"completed", "prepared", "may_have_sent", "rejected"} {
			t.Run(generation+"/"+state, func(t *testing.T) {
				f, ctx, run := requestTestJournal(t, request, stored, state)
				provider := &workerProvider{response: "new result"}
				resolves := 0
				invoke := func() (string, error) {
					return journalCompletePrepared(ctx, "target", nil, request, false, func() (batchfactoryv11.DirectorProvider, batchfactoryv11.TextCompletionRequest, *ModelCallMetadata, error) {
						resolves++
						return provider, request, nil, nil
					})
				}
				result, err := invoke()
				switch state {
				case "completed":
					if err != nil || result != "historical result" || resolves != 0 || provider.calls != 0 {
						t.Fatalf("completed replay result=%q resolves=%d calls=%d err=%v", result, resolves, provider.calls, err)
					}
				case "prepared":
					if err != nil || result != "new result" || resolves != 1 || provider.calls != 1 {
						t.Fatalf("prepared send result=%q resolves=%d calls=%d err=%v", result, resolves, provider.calls, err)
					}
					result, err = invoke()
					if err != nil || result != "new result" || resolves != 1 || provider.calls != 1 {
						t.Fatal("prepared replay sent twice")
					}
				case "may_have_sent":
					if !IsCode(err, ErrResultUnknown) || resolves != 0 || provider.calls != 0 {
						t.Fatalf("ambiguous result resent: %v resolves=%d calls=%d", err, resolves, provider.calls)
					}
				case "rejected":
					if !IsCode(err, ErrModelRateLimited) || resolves != 0 || provider.calls != 0 {
						t.Fatalf("rejection replay changed: %v", err)
					}
				}
				saved, _, e := f.store.GetExecution(ctx, "alice", run.ID)
				if e != nil {
					t.Fatal(e)
				}
				if saved.Calls["target"].Fingerprint != stored {
					t.Fatal("historical request digest rewritten")
				}
			})
		}
	}
}
func TestRequestFingerprintChangedParametersCannotReplayEitherGeneration(t *testing.T) {
	request := requestTestInput()
	for generation, stored := range requestTestGenerations(request) {
		for name, change := range requestTestChanges() {
			t.Run(generation+"/"+name, func(t *testing.T) {
				f, ctx, run := requestTestJournal(t, request, stored, "completed")
				changed := request
				change(&changed)
				provider := &workerProvider{}
				resolves := 0
				_, err := journalCompletePrepared(ctx, "target", nil, changed, false, func() (batchfactoryv11.DirectorProvider, batchfactoryv11.TextCompletionRequest, *ModelCallMetadata, error) {
					resolves++
					return provider, changed, nil, nil
				})
				if !IsCode(err, ErrIdempotencyConflict) || resolves != 0 || provider.calls != 0 {
					t.Fatalf("changed request reused or sent: err=%v resolves=%d calls=%d", err, resolves, provider.calls)
				}
				saved, _, e := f.store.GetExecution(ctx, "alice", run.ID)
				if e != nil {
					t.Fatal(e)
				}
				if saved.Calls["target"].Fingerprint != stored || saved.Calls["target"].Response != "historical result" {
					t.Fatal("conflict mutated historical result")
				}
			})
		}
	}
}
func TestRequestFingerprintHistoricalConfirmationUsesStoredHash(t *testing.T) {
	request := requestTestInput()
	for generation, stored := range requestTestGenerations(request) {
		for _, rehydrate := range []bool{false, true} {
			for _, changedMetadata := range []bool{false, true} {
				t.Run(generation+map[bool]string{true: "/rehydrate", false: "/bound"}[rehydrate]+map[bool]string{true: "/changed-model", false: "/same-model"}[changedMetadata], func(t *testing.T) {
					f, ctx, run := requestTestJournal(t, request, stored, "prepared")
					oldMetadata := &ModelCallMetadata{ChosenModelID: "chosen", Provider: batchfactoryv11.TextModelMetadata{ActualModel: "actual", ConfigRevision: "A"}}
					execution, _, _ := f.store.GetExecution(ctx, "alice", run.ID)
					record := execution.Calls["target"]
					record.Metadata = oldMetadata
					record.ConfirmationID = "existing-approval"
					record.Confirmed = true
					expectedBinding := confirmationBinding(run.ID, "target", stored, oldMetadata)
					if !rehydrate {
						record.ConfirmationFingerprint = expectedBinding
					}
					execution.Calls["target"] = record
					execution.Calls["prior"] = CallRecord{State: "completed", Response: "prior"}
					execution.ConfirmedCalls = map[string]string{"existing-approval": "target"}
					if err := f.store.PutExecution(ctx, execution); err != nil {
						t.Fatal(err)
					}
					currentMetadata := *oldMetadata
					if changedMetadata {
						currentMetadata.Provider.ConfigRevision = "B"
					}
					provider := &workerProvider{response: "confirmed result"}
					resolves := 0
					_, err := journalCompletePrepared(ctx, "target", nil, request, true, func() (batchfactoryv11.DirectorProvider, batchfactoryv11.TextCompletionRequest, *ModelCallMetadata, error) {
						resolves++
						return provider, request, &currentMetadata, nil
					})
					saved, _, e := f.store.GetExecution(ctx, "alice", run.ID)
					if e != nil {
						t.Fatal(e)
					}
					after := saved.Calls["target"]
					if after.Fingerprint != stored {
						t.Fatal("confirmation rewrote historical hash")
					}
					if changedMetadata {
						if !IsCode(err, ErrSecondaryConfirmation) || provider.calls != 0 || after.ConfirmationID == "existing-approval" || after.Confirmed || saved.PendingConfirmation == nil {
							t.Fatalf("changed metadata reused approval: err=%v calls=%d", err, provider.calls)
						}
					} else {
						if err != nil || provider.calls != 1 || resolves != 1 || after.ConfirmationID != "existing-approval" || after.ConfirmationFingerprint != expectedBinding {
							t.Fatalf("original approval invalidated: err=%v calls=%d hash=%s want=%s", err, provider.calls, after.ConfirmationFingerprint, expectedBinding)
						}
					}
				})
			}
		}
	}
}
func TestRequestFingerprint3436ActualBASEReplayWithoutResolver(t *testing.T) {
	raw, err := os.ReadFile("testdata/task5-base-agent-replay.json")
	if err != nil {
		t.Fatal(err)
	}
	var base struct {
		PromptSnapshot json.RawMessage                         `json:"promptSnapshot"`
		Run            Run                                     `json:"run"`
		Execution      Execution                               `json:"execution"`
		Requests       []batchfactoryv11.TextCompletionRequest `json:"requests"`
	}
	if err = json.Unmarshal(raw, &base); err != nil {
		t.Fatal(err)
	}
	keys := []string{"novel-creation.foundation-plan", "novel-creation.foundation-plan:repair", "novel-creation.chapter-plan", "novel-creation.chapter-draft", "novel-creation.chapter-audit:0", "novel-creation.chapter-revision:1", "novel-creation.chapter-audit:1", "novel-creation.truth-settlement", "novel-creation.memory-index"}
	for i, key := range keys {
		record := base.Execution.Calls[key]
		record.Fingerprint = requestTestRawFingerprint(base.Requests[i])
		base.Execution.Calls[key] = record
	}
	before, _ := json.Marshal(base.Execution.Calls)
	base.Run.PromptSnapshot = base.PromptSnapshot
	f := newServiceFixture(t, nil)
	f.store.mu.Lock()
	f.store.runs[memoryKey("alice", base.Run.ID)] = base.Run
	f.store.executions[memoryKey("alice", base.Run.ID)] = base.Execution
	f.store.mu.Unlock()
	resolves := 0
	provider := &queuedPipelineProvider{}
	f.service.pipeline = NewPipeline(func(context.Context, string, string) (batchfactoryv11.DirectorProvider, error) {
		resolves++
		return provider, nil
	})
	done, err := f.service.Run(context.Background(), "alice", base.Run.ID)
	if err != nil || done.Status != RunSucceeded || resolves != 0 || len(provider.requests) != 0 {
		t.Fatalf("3436 replay generated work: status=%s resolves=%d calls=%d err=%v", done.Status, resolves, len(provider.requests), err)
	}
	after, _, err := f.store.GetExecution(context.Background(), "alice", base.Run.ID)
	if err != nil {
		t.Fatal(err)
	}
	afterRaw, _ := json.Marshal(after.Calls)
	if !bytes.Equal(before, afterRaw) {
		t.Fatal("3436 completed records rewritten")
	}
	t.Log("3436 actual replay: provider=0 resolver=0 records unchanged=9")
}

type requestTestCaptureProvider struct {
	requests []batchfactoryv11.TextCompletionRequest
}

func (p *requestTestCaptureProvider) Complete(_ context.Context, r batchfactoryv11.TextCompletionRequest) (string, error) {
	p.requests = append(p.requests, r)
	return "result", nil
}
func TestRequestFingerprintNonzeroParametersReachProviderUnchanged(t *testing.T) {
	request := requestTestInput()
	request.Timeout = 3 * time.Second
	request.ExtraBody = map[string]any{"top_p": .9, "zero": 0}
	request.OmitTemperature = true
	request.OmitMaxTokens = true
	f, ctx, run := requestTestJournal(t, request, "", "")
	provider := &requestTestCaptureProvider{}
	resolves := 0
	invoke := func() (string, error) {
		return journalCompletePrepared(ctx, "target", nil, request, false, func() (batchfactoryv11.DirectorProvider, batchfactoryv11.TextCompletionRequest, *ModelCallMetadata, error) {
			resolves++
			return provider, request, nil, nil
		})
	}
	if _, err := invoke(); err != nil {
		t.Fatal(err)
	}
	if _, err := invoke(); err != nil {
		t.Fatal(err)
	}
	if resolves != 1 || len(provider.requests) != 1 || !reflect.DeepEqual(provider.requests[0], request) {
		t.Fatal("request serialization changed actual provider mapping or duplicated send")
	}
	saved, _, _ := f.store.GetExecution(ctx, "alice", run.ID)
	if saved.Calls["target"].Fingerprint != fingerprint(request) {
		t.Fatal("new nonzero request stored wrong digest")
	}
}

func TestRequestFingerprint3436NonzeroHistoricalRequests(t *testing.T) {
	for _, name := range []string{"timeout", "extra", "both", "empty-map"} {
		t.Run(name, func(t *testing.T) {
			request := requestTestInput()
			if name == "timeout" || name == "both" {
				request.Timeout = time.Second
			}
			if name == "extra" || name == "both" {
				request.ExtraBody = map[string]any{"top_p": .9}
			}
			if name == "empty-map" {
				request.ExtraBody = map[string]any{}
			}
			stored := requestTestRawFingerprint(request)
			f, ctx, run := requestTestJournal(t, request, stored, "completed")
			provider := &workerProvider{}
			resolves := 0
			invoke := func(q batchfactoryv11.TextCompletionRequest) (string, error) {
				return journalCompletePrepared(ctx, "target", nil, q, false, func() (batchfactoryv11.DirectorProvider, batchfactoryv11.TextCompletionRequest, *ModelCallMetadata, error) {
					resolves++
					return provider, q, nil, nil
				})
			}
			if result, err := invoke(request); err != nil || result != "historical result" {
				t.Fatalf("same nonzero historical request did not replay: %v", err)
			}
			changed := request
			changed.Timeout += time.Second
			if _, err := invoke(changed); !IsCode(err, ErrIdempotencyConflict) {
				t.Fatalf("changed timeout reused result: %v", err)
			}
			changed = request
			changed.ExtraBody = map[string]any{"top_p": .2}
			if _, err := invoke(changed); !IsCode(err, ErrIdempotencyConflict) {
				t.Fatalf("changed extra body reused result: %v", err)
			}
			if resolves != 0 || provider.calls != 0 {
				t.Fatal("replay/conflict performed model preparation or call")
			}
			saved, _, _ := f.store.GetExecution(ctx, "alice", run.ID)
			if saved.Calls["target"].Fingerprint != stored || saved.Calls["target"].Response != "historical result" {
				t.Fatal("nonzero legacy record mutated")
			}
		})
	}
}
func TestRequestFingerprintHistoricalUnapprovedConfirmationStaysPending(t *testing.T) {
	request := requestTestInput()
	for generation, stored := range requestTestGenerations(request) {
		t.Run(generation, func(t *testing.T) {
			f, ctx, run := requestTestJournal(t, request, stored, "prepared")
			metadata := &ModelCallMetadata{ChosenModelID: "chosen", Provider: batchfactoryv11.TextModelMetadata{ActualModel: "actual", ConfigRevision: "A"}}
			execution, _, _ := f.store.GetExecution(ctx, "alice", run.ID)
			record := execution.Calls["target"]
			record.Metadata = metadata
			record.ConfirmationID = "pending-approval"
			record.ConfirmationFingerprint = confirmationBinding(run.ID, "target", stored, metadata)
			record.Confirmed = false
			execution.Calls["target"] = record
			execution.Calls["prior"] = CallRecord{State: "completed"}
			if err := f.store.PutExecution(ctx, execution); err != nil {
				t.Fatal(err)
			}
			provider := &workerProvider{}
			for i := 0; i < 2; i++ {
				_, err := journalCompletePrepared(ctx, "target", nil, request, true, func() (batchfactoryv11.DirectorProvider, batchfactoryv11.TextCompletionRequest, *ModelCallMetadata, error) {
					return provider, request, metadata, nil
				})
				if !IsCode(err, ErrSecondaryConfirmation) || provider.calls != 0 {
					t.Fatalf("unapproved request dispatched: %v", err)
				}
			}
			saved, _, _ := f.store.GetExecution(ctx, "alice", run.ID)
			after := saved.Calls["target"]
			if after.Fingerprint != stored || after.ConfirmationID != "pending-approval" || after.ConfirmationFingerprint != record.ConfirmationFingerprint || after.Confirmed || saved.PendingConfirmation == nil || saved.PendingConfirmation.ID != "pending-approval" {
				t.Fatal("unchanged pending approval was replaced or implicitly approved")
			}
		})
	}
}
