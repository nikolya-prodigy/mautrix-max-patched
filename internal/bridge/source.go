package bridge

import "encoding/hex"

// Expanded by git archive, or set with -ldflags -X for a checkout build.
var sourceRevision = "$Format:%H$"

func sourceNotice(revision string) string {
	const repo = "https://github.com/nikolya-prodigy/mautrix-max-patched/tree/"
	target := "patch/manual-portals"
	if len(revision) == 40 {
		if _, err := hex.DecodeString(revision); err == nil {
			target = revision
		}
	}
	return `<br/><br/><a href="` + repo + target + `">Исходный код моста</a> · AGPL-3.0`
}
