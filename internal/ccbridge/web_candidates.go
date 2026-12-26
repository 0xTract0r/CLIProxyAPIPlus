package ccbridge

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"hash/crc32"
	"image/png"
	"regexp"
	"strings"
)

// Recognize the common contiguous PNG or 24/32-bit DIB entries in favicons.
// This check authorizes omission only. Never register ICO as an upload format.
func completeIcon(payload string) bool {
	if len(payload) > base64.StdEncoding.EncodedLen(maxPictureBytes) {
		return false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(payload)
	if err != nil || len(raw) < 22 || len(raw) > maxPictureBytes || !bytes.Equal(raw[:4], []byte{0, 0, 1, 0}) {
		return false
	}
	le := binary.LittleEndian
	count := int(le.Uint16(raw[4:6]))
	offset := 6 + 16*count
	if count == 0 || count > 64 || offset > len(raw) {
		return false
	}
	for i := 0; i < count; i++ {
		d := raw[6+16*i:]
		n := int(le.Uint32(d[8:]))
		if d[3] != 0 || int(le.Uint32(d[12:])) != offset || n < 40 || n > len(raw)-offset {
			return false
		}
		w, h := int(d[0]), int(d[1])
		if w == 0 {
			w = 256
		}
		if h == 0 {
			h = 256
		}
		entry := raw[offset : offset+n]
		if bytes.HasPrefix(entry, []byte("\x89PNG\r\n\x1a\n")) {
			cfg, err := png.DecodeConfig(bytes.NewReader(entry))
			if err != nil || cfg.Width != w || cfg.Height != h || !completePNGChunks(entry) {
				return false
			}
		} else {
			bits := int(le.Uint16(entry[14:]))
			if le.Uint32(entry) != 40 || int(le.Uint32(entry[4:])) != w || int(le.Uint32(entry[8:])) != 2*h || le.Uint16(entry[12:]) != 1 ||
				(bits != 24 && bits != 32) || le.Uint32(entry[16:]) != 0 || n != 40+h*4*((w*bits+31)/32+(w+31)/32) {
				return false
			}
		}
		offset += n
	}
	return offset == len(raw)
}

// Deliberately narrow srcset grammar. Read the entire non-space URL token.
// A literal comma can occur anywhere inside an SVG, even after a nested tag. Keep external candidates and
// descriptors byte-for-byte. Ambiguous lists still hit the media guard.
var candidate = regexp.MustCompile(`(?i)^\s*([^\s]+)(?:\s+([1-9][0-9]*w|(?:[1-9][0-9]*(?:\.[0-9]+)?|0\.[0-9]*[1-9][0-9]*)x))?\s*(,|$)`)

func omitCandidates(value string) (string, bool) {
	var out strings.Builder
	var unit byte
	seen := make(map[string]bool)
	for count := 0; count < 64; count++ {
		// A data URL can contain commas. Only split off a trailing
		// separator followed by whitespace, then validate the whole URL.
		token := strings.TrimLeft(value, " \t\r\n\f")
		end := strings.IndexAny(token, " \t\r\n\f")
		input := value
		if end > 0 && token[end-1] == ',' && imageScheme.MatchString(token[:end]) {
			input = value[:len(value)-len(token)+end-1]
		}
		loc := candidate.FindStringSubmatchIndex(input)
		if loc == nil {
			return "", false
		}
		if len(input) != len(value) {
			loc[1]++
			loc[7]++
		}
		src := value[loc[2]:loc[3]]
		if strings.HasSuffix(src, ",") || count > 0 && loc[4] < 0 {
			return "", false
		}
		desc := "1x"
		if loc[4] >= 0 {
			desc = strings.ToLower(value[loc[4]:loc[5]])
		}
		kind := desc[len(desc)-1]
		if integer, frac, ok := strings.Cut(desc[:len(desc)-1], "."); ok {
			desc = integer + string(kind)
			if frac = strings.TrimRight(frac, "0"); frac != "" {
				desc = integer + "." + frac + string(kind)
			}
		}
		if seen[desc] || unit != 0 && kind != unit {
			return "", false
		}
		unit = kind
		seen[desc] = true
		out.WriteString(value[:loc[2]])
		if imageScheme.MatchString(src) {
			if !completeWebImage(src) {
				return "", false
			}
			out.WriteString("[embedded image omitted]")
		} else {
			if strings.HasPrefix(strings.ToLower(src), "data:") {
				return "", false
			}
			out.WriteString(src)
		}
		out.WriteString(value[loc[3]:loc[1]])
		if loc[6] == loc[7] {
			return out.String(), true
		}
		value = value[loc[1]:]
	}
	return "", false
}

// Check chunk bounds and checksums without inflating untrusted pixel data.
// Callers have already checked the signature and dimensions with DecodeConfig.
func completePNGChunks(data []byte) bool {
	if len(data) < 8 {
		return false
	}
	hasData := false
	for data = data[8:]; len(data) >= 12; {
		n := int(binary.BigEndian.Uint32(data[:4]))
		if n < 0 || n > len(data)-12 || crc32.ChecksumIEEE(data[4:8+n]) != binary.BigEndian.Uint32(data[8+n:12+n]) {
			return false
		}
		switch string(data[4:8]) {
		case "IDAT":
			hasData = hasData || n > 0
		case "IEND":
			return hasData && n == 0 && len(data) == 12
		}
		data = data[n+12:]
	}
	return false
}

// Validate the GIF envelope and complete sub-blocks without registering
// another upload codec or decompressing untrusted animation frames.
func completeGIF(payload string) bool {
	if len(payload) > base64.StdEncoding.EncodedLen(maxPictureBytes) {
		return false
	}
	data, err := base64.StdEncoding.Strict().DecodeString(payload)
	if err != nil || len(data) < 14 || len(data) > maxPictureBytes || (string(data[:6]) != "GIF87a" && string(data[:6]) != "GIF89a") {
		return false
	}
	size := func(raw []byte) int { return int(binary.LittleEndian.Uint16(raw)) }
	table := func(flags byte) int {
		if flags&128 == 0 {
			return 0
		}
		return 6 << (flags & 7)
	}
	width, height := size(data[6:]), size(data[8:])
	if width == 0 || height == 0 || width > maxPixels/height {
		return false
	}
	frames := 0
	for i := 13 + table(data[10]); i < len(data); {
		switch data[i] {
		case 0x3b:
			return frames > 0 && i == len(data)-1
		case 0x21:
			i += 2
		case 0x2c:
			if i+10 >= len(data) {
				return false
			}
			w, h := size(data[i+5:]), size(data[i+7:])
			if w == 0 || h == 0 || size(data[i+1:])+w > width || size(data[i+3:])+h > height {
				return false
			}
			i += 10 + table(data[i+9])
			if i+1 >= len(data) || data[i] < 2 || data[i] > 8 || data[i+1] == 0 {
				return false
			}
			frames++
			i++
		default:
			return false
		}
		for i < len(data) {
			n := int(data[i])
			i += 1 + n
			if n == 0 {
				break
			}
		}
	}
	return false
}
