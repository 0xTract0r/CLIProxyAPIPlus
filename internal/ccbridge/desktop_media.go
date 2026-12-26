package ccbridge

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Only the Desktop route accepts empty format literals and path components.
// Scan a detection copy so the original spelling survives the translation.
var (
	mediaEscapes = regexp.MustCompile(`\\+(?:u00[0-9a-fA-F]{2}|/|")`)
	mediaToken   = regexp.MustCompile(`(?i:data:image/[a-z0-9.+_-]+(?:;base64,|[;,])|;base64,)|/9j/|iVBORw0KGgo|R0lGOD|UklGR`)
	pathPrefix   = regexp.MustCompile(`/[a-zA-Z0-9_./-]{1,256}$`)
	shortPath    = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_-]{0,31}(?:[.?#\s"'\\]|$)`)
)

func desktopMedia(s string) bool {
	if strings.Contains(s, `\u`) || strings.Contains(s, `\/`) || strings.Contains(s, `\"`) && (containsMedia(s) || imageScheme.MatchString(s)) {
		for depth := 0; depth < 4; depth++ {
			next := mediaEscapes.ReplaceAllStringFunc(s, func(escape string) string {
				value := strings.TrimLeft(escape, `\`)
				if len(value) == 1 {
					return value
				}
				n, _ := strconv.ParseUint(value[3:], 16, 8)
				return string(rune(n))
			})
			if next == s {
				break
			}
			s = next
			if !strings.Contains(s, `\u`) && !strings.Contains(s, `\/`) {
				break
			}
			if depth == 3 {
				return true
			}
		}
	}
	if !containsMedia(s) && !imageScheme.MatchString(s) {
		return false
	}
	for {
		loc := mediaToken.FindStringIndex(s)
		if loc == nil {
			return false
		}
		token, tail := s[loc[0]:loc[1]], s[loc[1]:]
		if token == "/9j/" && loc[0] > 0 && pathPrefix.MatchString(s[max(0, loc[0]-257):loc[0]]) && shortPath.MatchString(tail) {
			s = tail
			continue
		}
		if (len(tail) == 0 || tail[0] == '"' || tail[0] == '\'' || tail[0] == 96) && !strings.HasSuffix(token, ";") {
			s = tail
			continue
		}
		return true
	}
}

// Typed outputs require strict decoding even if their URL is missing,
// empty, remote or hidden behind a JSON escape.
func typedToolImage(s string) bool {
	if !strings.Contains(s, "image") && !strings.Contains(s, `\u`) {
		return false
	}
	s = strings.TrimSpace(s)
	if len(s) == 0 || (s[0] != '[' && s[0] != '{') || !json.Valid([]byte(s)) {
		return false
	}
	v := gjson.Parse(s)
	found := false
	check := func(block gjson.Result) bool {
		switch block.Get("type").Str {
		case "input_image", "image", "image_url":
			return true
		}
		return false
	}
	if v.IsObject() {
		return check(v)
	}
	v.ForEach(func(_, b gjson.Result) bool { found = check(b); return !found })
	return found
}

func mediaInProjection(s string, desktop bool) bool {
	if desktop {
		return desktopMedia(s)
	}
	return containsMedia(s)
}

// A shell result is an opaque JSON receipt, not an array of content blocks.
// Edit stdout/stderr only and preserve all status fields and numeric values.
func cleanDesktopText(text string) string {
	if !imageScheme.MatchString(text) && !strings.Contains(text, `\u`) && !strings.Contains(text, `\/`) {
		return text
	}
	if !json.Valid([]byte(text)) {
		return cleanWebImageURLs(cleanDesktopCut(text))
	}
	root := gjson.Parse(text)
	if !distinctMediaFields(root, 0) {
		return text
	}
	if root.IsObject() && root.Get("exit_code").Type == gjson.Number && !root.Get("type").Exists() {
		for _, field := range []string{"stdout", "stderr"} {
			v := root.Get(field)
			if v.Type != gjson.String || json.Valid([]byte(v.Str)) {
				continue
			}
			if cleaned := cleanWebImageURLs(cleanDesktopCut(v.Str)); cleaned != v.Str {
				updated, err := sjson.Set(text, field, cleaned)
				if err != nil {
					return text
				}
				text = updated
			}
		}
		return text
	}
	return cleanNetworkImageURLs(text)
}
