package ccbridge

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"encoding/xml"
	"net/url"
	"regexp"
	"strings"
)

// Only remove a complete inline resource inside a printed CSS URL or
// HTML image source. Keep quotes, surrounding markup and tool text intact.
var (
	cssImage  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_-])url\(\s*(?:"(data:image/[^"\\\r\n]+)"|'(data:image/[^'\\\r\n]+)'|(data:image/[^\s\\"'()]+))\s*\)`)
	htmlImage = regexp.MustCompile(`(?i)<img(?:\s(?:[^"'<>]|"[^"]*"|'[^']*')*?)?\ssrc\s*=\s*(?:"(data:image/[^"\\\r\n]+)"|'(data:image/[^'\\\r\n]+)')(?:[^"'<>]|"[^"]*"|'[^']*')*>`)
)

func cleanWebImageURLs(text string) string {
	if !imageScheme.MatchString(text) || json.Valid([]byte(text)) {
		// Structured outputs go through their existing field-specific handlers.
		return text
	}
	text = resourceTag.ReplaceAllStringFunc(text, omitWebResource)
	for _, pattern := range []*regexp.Regexp{cssImage, htmlImage, markdownImage, markdownReference} {
		var out strings.Builder
		rest := text
		for {
			loc := pattern.FindStringSubmatchIndex(rest)
			if loc == nil {
				break
			}
			start, end := loc[2], loc[3]
			for i := 4; start < 0 && i < len(loc); i += 2 {
				start, end = loc[i], loc[i+1]
			}
			if start < 0 || !completeWebImage(rest[start:end]) {
				// Leave ambiguous content for the residual media check.
				return text
			}
			out.WriteString(rest[:start])
			out.WriteString("[embedded image omitted]")
			out.WriteString(rest[end:loc[1]])
			rest = rest[loc[1]:]
		}
		if out.Len() > 0 {
			out.WriteString(rest)
			text = out.String()
		}
	}
	return text
}

func completeWebImage(data string) bool {
	header, payload, ok := strings.Cut(data, ",")
	if !ok || payload == "" {
		return false
	}
	switch strings.ToLower(header) {
	case "data:image/svg+xml", "data:image/svg+xml;charset=utf-8", "data:image/svg+xml;utf8":
		if len(payload) > maxPictureBytes {
			return false
		}
		decoded, err := url.PathUnescape(payload)
		return err == nil && svgEnvelope(decoded)
	case "data:image/svg+xml;base64":
		if len(payload) > base64.StdEncoding.EncodedLen(maxPictureBytes) {
			return false
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(payload)
		return err == nil && len(raw) <= maxPictureBytes && svgEnvelope(string(raw))
	case "data:image/gif;base64":
		return completeGIF(payload)
	case "data:image/vnd.microsoft.icon;base64", "data:image/x-icon;base64":
		return completeIcon(payload)
	case "data:image/png;base64", "data:image/jpeg;base64", "data:image/webp;base64":
		_, err := parsePicture(map[string]any{"image_url": strings.ToLower(header) + "," + payload})
		if err != nil {
			return false
		}
		raw, err := base64.StdEncoding.Strict().DecodeString(payload)
		if err != nil {
			return false
		}
		switch strings.ToLower(header) {
		case "data:image/png;base64":
			return completePNGChunks(raw)
		case "data:image/jpeg;base64":
			return len(raw) >= 2 && raw[len(raw)-2] == 0xff && raw[len(raw)-1] == 0xd9
		case "data:image/webp;base64":
			return len(raw) >= 12 && int(binary.LittleEndian.Uint32(raw[4:8])) == len(raw)-8
		}
		return false
	}
	return false
}

// Require a single balanced SVG document. Never render or resolve SVG.
func svgEnvelope(s string) bool {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "<?xml ") && !strings.HasPrefix(s, "<svg") {
		return false
	}
	d := xml.NewDecoder(strings.NewReader(s))
	depth := 0
	for {
		tok, err := d.Token()
		if err != nil {
			return false
		}
		switch v := tok.(type) {
		case xml.ProcInst:
			if depth != 0 || v.Target != "xml" || !strings.HasPrefix(s, "<?xml ") || d.InputOffset() != int64(strings.Index(s, "?>")+2) {
				return false
			}
		case xml.CharData:
			if depth == 0 && strings.TrimSpace(string(v)) != "" {
				return false
			}
		case xml.StartElement:
			if depth == 0 && (v.Name.Local != "svg" || v.Name.Space != "" && v.Name.Space != "http://www.w3.org/2000/svg") {
				return false
			}
			depth++
			if depth > 256 {
				return false
			}
		case xml.EndElement:
			depth--
			if depth == 0 {
				return d.InputOffset() == int64(len(s))
			}
		case xml.Directive:
			return false
		}
	}
}

// Reinterpreting JSON as content blocks would otherwise silently drop
// arbitrary fields (e.g. exit_code) when normalizeInput joins block text.
func validWebResult(parts []any) bool {
	if len(parts) == 0 {
		return false
	}
	for _, raw := range parts {
		part, _ := raw.(map[string]any)
		switch part["type"] {
		case "input_text", "output_text", "text":
			if _, ok := part["text"].(string); !ok || len(part) != 2 {
				return false
			}
		case "image", "input_image", "image_url":
			if _, ok := part["image_url"]; !ok || len(part) != 2+imageDetailCount(part) {
				return false
			}
			if nested, ok := part["image_url"].(map[string]any); ok {
				if _, hasURL := nested["url"]; !hasURL || len(nested) != 1+imageDetailCount(nested) {
					return false
				}
			}
		default:
			return false
		}
	}
	return true
}

func imageDetailCount(block map[string]any) int {
	if _, ok := block["detail"].(string); ok {
		return 1
	}
	return 0
}
