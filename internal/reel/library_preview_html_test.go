//go:build linux || darwin

package reel

import (
	"strings"
	"testing"
)

func TestCatalogCurrentPreviewHooksPreserveGoNavigation(t *testing.T) {
	h, state := libraryFixture(t)
	w := libraryRequest(h, "/", nil)
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	html := w.Body.String()
	for _, wanted := range []string{`action="/" method="get"`, `href="/recordings/` + state.ID + `"`, `data-preview-url="/api/recordings/` + state.ID + `/preview-current"`, `Current screen not loaded`, `src="/assets/catalog-adapter.mjs"`} {
		if !strings.Contains(html, wanted) {
			t.Fatalf("missing %s", wanted)
		}
	}
	for _, forbidden := range []string{`src="/assets/app.mjs"`, `src="/assets/player.js"`, `/segments/1/preview`, `/segments/1/cast`, `<iframe`} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("catalog eagerly owns legacy/history player: %s", forbidden)
		}
	}
}

// Only a sealed, cleanly stopped card is marked as one whose still cannot
// change, and sealing alone changes the revision, so an open catalog hears of it.
func TestCatalogMarksOnlySealedStillsFinal(t *testing.T) {
	for _, test := range []struct {
		status string
		sealed bool
		want   bool
	}{{"stopped", true, true}, {"stopped", false, false}, {"interrupted", true, false}, {"interrupted", false, false}, {"paused", false, false}, {"recording", false, false}} {
		row := libraryRecording{ID: strings.Repeat("a", 32), Metadata: "observed", Format: activityFormatIndexed, PersistedStatus: test.status, State: libraryStateOf(test.status), Sealed: test.sealed}
		var card strings.Builder
		if err := libraryTemplates.ExecuteTemplate(&card, "card", libraryView(row)); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(card.String(), " data-preview-sealed"); got != test.want {
			t.Errorf("%s, sealed %t: marked %t", test.status, test.sealed, got)
		}
	}
	revision := func(sealed bool) string {
		row := libraryRecording{ID: strings.Repeat("a", 32), PersistedStatus: "stopped", State: "stopped", Sealed: sealed}
		return libraryCatalogRevision(libraryCatalog(libraryPage{Items: []libraryRecording{row}}, libraryCatalogQuery{Sort: "newest", Group: "when", Show: "all"}))
	}
	if revision(true) == revision(false) {
		t.Fatal("sealing kept the catalog revision")
	}
}
