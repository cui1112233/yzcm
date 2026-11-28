package httpapi

import (
	"testing"

	txt "qiantie/backend/internal/batchfactorytext"
)

func TestPreparationDraftClearsUnlockedPageStyleOnlyWhenApplyingWholeBookStyle(t *testing.T) {
	layout := txt.LayoutConfig{FontSize: 44}
	background := txt.Background{Kind: "color", Color: "#111318"}
	page := txt.Page{PageDraft: txt.PageDraft{
		Text: "正文不应改变。", StartOffset: 0, EndOffset: 7,
		Layout: &layout, Background: &background,
	}}

	unchanged := preparationDraft(page, false)
	if unchanged.Layout == nil || unchanged.Background == nil || unchanged.ClearLayout || unchanged.ClearBackground {
		t.Fatalf("ordinary prepare changed page overrides: %#v", unchanged)
	}

	inherited := preparationDraft(page, true)
	if inherited.Text != page.Text || inherited.StartOffset != page.StartOffset || inherited.EndOffset != page.EndOffset {
		t.Fatalf("whole-book style changed page content or boundaries: %#v", inherited)
	}
	if inherited.Layout != nil || inherited.Background != nil || !inherited.ClearLayout || !inherited.ClearBackground {
		t.Fatalf("whole-book style did not clear local overrides: %#v", inherited)
	}

	page.Locked = true
	locked := preparationDraft(page, true)
	if locked.Layout == nil || locked.Background == nil || locked.ClearLayout || locked.ClearBackground {
		t.Fatalf("whole-book style changed a locked upload: %#v", locked)
	}
}
