package bridge

import (
	"strings"
	"testing"
)

func TestSourceNotice(t *testing.T) {
	sha := strings.Repeat("a1", 20)
	for _, tc := range []struct{ revision, target string }{
		{sha, sha},
		{"", "patch/manual-portals"},
		{"$Format:%H$", "patch/manual-portals"},
		{strings.Repeat(`">`, 20), "patch/manual-portals"},
	} {
		link := "https://github.com/nikolya-prodigy/mautrix-max-patched/tree/" + tc.target
		notice := sourceNotice(tc.revision)
		if !strings.Contains(prepareFormattedHTML(notice), `href="`+link+`"`) ||
			!strings.Contains(stripHTMLTags(notice), link) {
			t.Errorf("missing source URL for %q", tc.revision)
		}
	}
}
