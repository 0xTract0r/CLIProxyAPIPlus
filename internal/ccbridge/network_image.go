package ccbridge

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
)

// Chrome tooling sometimes serializes CDP network logs as input_text.
// A request URL is metadata, not a screenshot submitted for inspection.
// Only project exact event fields; keep all other bytes for the media guard.
func cleanNetworkImageURLs(text string) string {
	if !strings.Contains(text, "Network.") || !strings.Contains(text, "data:image") || !json.Valid([]byte(text)) {
		return text
	}
	root := gjson.Parse(text)
	var result strings.Builder
	offset := 0
	visit := func(event gjson.Result) {
		if !event.IsObject() {
			return
		}
		var nested string
		switch event.Get("method").String() {
		case "Network.requestWillBeSent":
			nested = "params.request.url"
		case "Network.responseReceived":
			nested = "params.response.url"
		default:
			return
		}
		field := event.Get("url")
		if !field.Exists() {
			field = event.Get(nested)
		}
		if field.Type != gjson.String || !strings.HasPrefix(field.Str, "data:image/") {
			return
		}
		start, end := field.Index, field.Index+len(field.Raw)
		if start < offset || end > len(text) || text[start:end] != field.Raw {
			return
		}
		if _, err := parsePicture(map[string]any{"image_url": field.Str}); err != nil {
			return
		}
		result.WriteString(text[offset:start])
		result.WriteString(`"[embedded network image omitted]"`)
		offset = end
	}
	if root.IsArray() {
		root.ForEach(func(_, event gjson.Result) bool { visit(event); return true })
	} else {
		visit(root)
	}
	if offset == 0 {
		return text
	}
	result.WriteString(text[offset:])
	return result.String()
}

var imageScheme = regexp.MustCompile(`(?i)data:image/[a-z0-9.+_-]+[;,]`)

// Scan JSON keys and values (including duplicate keys) after projection.
// Chrome may also emit percent-encoded SVG data, without a base64 marker.
func nestedImageURL(text string, depth int) bool {
	if imageScheme.MatchString(strings.ReplaceAll(text, `\/`, "/")) {
		return true
	}
	if !strings.Contains(text, `\`) {
		return false
	}
	if depth > 3 {
		return true
	}

	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return true
		}
		v, ok := tok.(string)
		if ok && imageScheme.MatchString(strings.ReplaceAll(v, `\/`, "/")) {
			return true
		}
		if ok && strings.Contains(v, `\u`) && json.Valid([]byte(v)) {
			if nestedImageURL(v, depth+1) {
				return true
			}
		}
	}
	return false
}
