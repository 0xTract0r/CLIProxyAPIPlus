package ccbridge

import (
	"encoding/json"
	"regexp"
	"strings"
)

// The shell header is a format check only. Match the data URL at a
// resource position, never an arbitrary src-like attribute or bare blob.
const receiptAttr = `(?:\s+[a-zA-Z_:][a-zA-Z0-9_.:-]*(?:\s*=\s*(?:"[^"<>]*"|'[^'<>]*'|[^\s"'<> =]+))?)`
const cutCount = `(?:[1-9][0-9]*|[1-9][0-9]{0,2}(?:,[0-9]{3})+)`

var (
	clippedValue       = regexp.MustCompile(`(?i)` + clippedImageURL)
	closedReceiptImage = regexp.MustCompile(`(?i)<img` + receiptAttr + `*?\s+src\s*=\s*(?:"` + clippedImageURL + `"|'` + clippedImageURL + `')` + receiptAttr + `*\s*/?>`)
	shellHeader        = regexp.MustCompile(`^Chunk ID: [0-9a-fA-F]{1,32}\r?\nWall time: [0-9]+(?:\.[0-9]+)? seconds\r?\nProcess exited with code [0-9]+\r?\nOriginal token count: [1-9][0-9]*\r?\nOutput:\r?\n`)
	cutSrc             = regexp.MustCompile(`(?i:<img` + receiptAttr + `*?\s+src\s*=\s*["']|(?:^|[^a-z0-9_-])url\(\s*["']?|!\[[^\[\]\r\n]*\]\()((?i:data:image/)(?:jpe?g;base64,/9j/|png;base64,iVBORw0KGgo|webp;base64,UklGR)[A-Za-z0-9+/]{128,}…` + cutCount + ` tokens truncated…)`)
	cutTail            = regexp.MustCompile(`^[a-zA-Z0-9+/]+={0,2}`)
	proseResume        = regexp.MustCompile(`^(?:[a-z]{0,24}\.?[ \t]+[[:alpha:]]+[ .,!?:;\t]+[[:alpha:]]|\p{Han}{2})`)
	cutBoundary        = regexp.MustCompile(`^(?:["'](?:[ \t]*(?:[,\]}]|\)|\r?\n)|$)|</?[a-zA-Z]|\)|\])`)
)

func cleanDesktopCut(text string) string {
	if !strings.Contains(text, " tokens truncated…") || json.Valid([]byte(text)) {
		return text
	}
	const omitted = "[truncated embedded image omitted]"
	if closedReceiptImage.MatchString(text) {
		return closedReceiptImage.ReplaceAllStringFunc(text, func(tag string) string {
			// Never erase neighboring attributes or mask a second payload.
			if len(clippedValue.FindAllStringIndex(tag, 2)) != 1 {
				return tag
			}
			return clippedValue.ReplaceAllString(tag, omitted)
		})
	}
	if !shellHeader.MatchString(text) || strings.Count(text, " tokens truncated…") != 1 {
		return text
	}
	loc := cutSrc.FindStringSubmatchIndex(text)
	if loc == nil {
		return text
	}
	// A resumed sentence can start with a word made only of base64
	// characters. Never strip a word (especially a negation) from prose.
	tail := text[loc[1]:]
	if proseResume.MatchString(tail) || (len(tail) > 0 && strings.ContainsRune("[{,]", rune(tail[0]))) {
		return text[:loc[2]] + omitted + tail
	}
	// Strip a nonempty contiguous fragment only at a confirmed delimiter.
	// Do not search ahead for a closing tag in unrelated text.
	n := len(cutTail.FindString(tail))
	if n == 0 || !cutBoundary.MatchString(tail[n:]) {
		return text
	}
	return text[:loc[2]] + omitted + tail[n:]
}
