package ccbridge

import (
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
)

// Only inspect closed resource tags printed in a tool result. Capture the
// original byte range; parsing and reserializing HTML would alter the report.
var (
	resourceTag       = regexp.MustCompile(`(?i)<(link|meta|video|image|img|source)\s(?:[^"'<>]|"[^"]*"|'[^']*')*>`)
	resourceAttr      = regexp.MustCompile(`^\s+([a-zA-Z_:][a-zA-Z0-9_.:-]*)(?:\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'<>]+)))?`)
	markdownImage     = regexp.MustCompile(`(?i)!\[[^\[\]\r\n]*\]\((data:image/[^\s\\"'()]+)(?:[ \t]+(?:"[^"\r\n]*"|'[^'\r\n]*'))?\)`)
	markdownReference = regexp.MustCompile(`(?im)^[ \t]{0,3}\[[^\[\]\r\n]+\]:[ \t]+(data:image/[^\s\"'()]+)[ \t]*\r?$`)
)

func omitWebResource(tag string) string {
	if !imageScheme.MatchString(tag) {
		return tag
	}
	name := strings.ToLower(tag[1:strings.IndexAny(tag, " \n\t\r\f")])
	attrs := map[string]string{}
	type edit struct {
		start, end int
		key, value string
	}
	var edits []edit
	for i := 1 + len(name); i < len(tag); {
		loc := resourceAttr.FindStringSubmatchIndex(tag[i:])
		if loc == nil {
			if tail := strings.TrimSpace(tag[i:]); tail != ">" && tail != "/>" {
				return tag
			}
			break
		}
		key := strings.ToLower(tag[i+loc[2] : i+loc[3]])
		if _, exists := attrs[key]; exists || len(attrs) >= 64 {
			return tag
		}
		attrs[key] = ""
		for j := 4; j < len(loc); j += 2 {
			if loc[j] < 0 {
				continue
			}
			lo, hi := i+loc[j], i+loc[j+1]
			value := tag[lo:hi]
			if imageScheme.MatchString(value) {
				if j == 8 && (key != "src" || name != "img") {
					return tag
				}
				replacement := "[embedded image omitted]"
				if key == "srcset" || key == "imagesrcset" {
					var valid bool
					replacement, valid = omitCandidates(value)
					if !valid {
						return tag
					}
				} else if !completeWebImage(value) {
					return tag
				}
				edits = append(edits, edit{lo, hi, key, replacement})
			} else if len(value) <= 128 {
				attrs[key] = strings.ToLower(strings.TrimSpace(value))
			}
			break
		}
		i += loc[1]
	}
	if len(edits) == 0 {
		return tag
	}
	var out strings.Builder
	pos := 0
	for _, e := range edits {
		if !webImageAttribute(name, e.key, attrs) {
			return tag
		}
		out.WriteString(tag[pos:e.start])
		out.WriteString(e.value)
		pos = e.end
	}
	out.WriteString(tag[pos:])
	return out.String()
}

func webImageAttribute(name, resourceKey string, attrs map[string]string) bool {
	var ok bool
	switch name {
	case "img":
		ok = resourceKey == "src" || resourceKey == "srcset"
	case "source":
		ok = resourceKey == "srcset"
	case "link":
		switch strings.Join(strings.Fields(attrs["rel"]), " ") {
		case "icon", "shortcut icon", "apple-touch-icon", "apple-touch-icon-precomposed", "mask-icon":
			ok = resourceKey == "href"
		case "preload":
			ok = (resourceKey == "href" || resourceKey == "imagesrcset") && attrs["as"] == "image"
		}
	case "meta":
		prop := attrs["property"]
		if prop == "" {
			prop = attrs["name"]
		}
		switch prop {
		case "og:image", "og:image:url", "og:image:secure_url", "twitter:image", "twitter:image:src":
			ok = resourceKey == "content"
		}
	case "video":
		ok = resourceKey == "poster"
	case "image":
		ok = resourceKey == "href" || resourceKey == "xlink:href"
	}
	return ok
}

// Before decoding a serialized media block, reject duplicate fields instead
// of losing an earlier result or image to JSON's last-value-wins behavior.
func distinctMediaFields(v gjson.Result, depth int) bool {
	if depth > 4 {
		return false
	}
	if !v.IsArray() && !v.IsObject() {
		return true
	}
	object := v.IsObject()
	seen := make(map[string]bool)
	valid := true
	v.ForEach(func(k, sub gjson.Result) bool {
		if object {
			if seen[k.Str] {
				valid = false
				return false
			}
			seen[k.Str] = true
		}
		valid = distinctMediaFields(sub, depth+1)
		return valid
	})
	return valid
}
