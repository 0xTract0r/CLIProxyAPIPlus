package ccbridge

import (
	"regexp"
	"strings"
)

// A terminal can cut through both the base64 value and the closing HTML
// tag. Treat the header as a format check only, never as proof of origin.
// A closed tag must have real attributes on each side of src.
// In particular a JSON comma cannot begin another HTML attribute.
const receiptAttr = `(?:\s+[a-zA-Z_:][a-zA-Z0-9_.:-]*(?:\s*=\s*(?:"[^"<>]*"|'[^'<>]*'|[^\s"'<> =]+))?)`

var (
	closedReceiptImage = regexp.MustCompile(`(?i)<img` + receiptAttr + `*?\s+src\s*=\s*(?:"` + clippedImageURL + `"|'` + clippedImageURL + `')` + receiptAttr + `*\s*/?>`)
	shellHeader        = regexp.MustCompile(`^Chunk ID: [0-9a-fA-F]{1,32}\nWall time: [0-9]+(?:\.[0-9]+)? seconds\nProcess exited with code [0-9]+\nOriginal token count: [1-9][0-9]*\nOutput:\n`)
	cutSrc             = regexp.MustCompile(`(?i:<img\s+src\s*=\s*")data:image/(?:jpe?g;base64,/9j/|png;base64,iVBORw0KGgo|webp;base64,UklGR)[A-Za-z0-9+/]{128,}…[1-9][0-9]* tokens truncated…[A-Za-z0-9+/]+={0,2}","`)
)

// Accept a single complete cut marker and a narrowly delimited resumption
// in a quoted data list. Remove both adjacent fragments; leave the next
// field intact. Do not search forward for '>' in unrelated trailing text.
func cleanDesktopCut(text string) string {
	if !strings.Contains(text, " tokens truncated…") {
		return text
	}
	if loc := cutSrc.FindStringIndex(text); loc != nil {
		if shellHeader.MatchString(text) && strings.Count(text, " tokens truncated…") == 1 {
			return text[:loc[0]] + "[truncated embedded image omitted]" + text[loc[1]-len(`","`):]
		}
		return text
	}
	return closedReceiptImage.ReplaceAllString(text, "[truncated embedded image omitted]")
}
