package ccbridge

import (
	"encoding/base64"
	"encoding/binary"
	"github.com/tidwall/gjson"
	"strings"
	"testing"
)

func testWebIcon(t *testing.T) []byte {
	t.Helper()
	b := make([]byte, 6+2*16)
	b[2], b[4] = 1, 2
	for i, n := range []int{3, 5} {
		_, payload, _ := strings.Cut(pngFixture(t, n), ",")
		raw, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			t.Fatal(err)
		}
		d := b[6+i*16:]
		d[0], d[1], d[4], d[6] = byte(n), 2, 1, 32
		binary.LittleEndian.PutUint32(d[8:], uint32(len(raw)))
		binary.LittleEndian.PutUint32(d[12:], uint32(len(b)))
		b = append(b, raw...)
	}
	return b
}
func TestDesktopWebCandidates(t *testing.T) {
	url := "data:image/x-icon;base64," + base64.StdEncoding.EncodeToString(testWebIcon(t))
	const svg = "data:image/svg+xml,%3Csvg%20id=%22META_MARKER%22/%3E"
	png := pngFixture(t, 3)
	for _, row := range []struct {
		tag string
		n   int
	}{
		{`<link rel="icon" href="` + url + `">`, 1},
		{`<link rel="shortcut icon" href="` + strings.Replace(url, "x-icon", "vnd.microsoft.icon", 1) + `">`, 1},
		{`<img srcset="` + svg + ` 1x, ` + png + ` 2x" src="` + png + `">`, 3},
		{`<source SRCSET='https://example.invalid/a 20w, ` + png + ` 40w'>`, 1},
		{`<link imagesrcset="` + png + ` 1.5x" rel="preload" as="image">`, 1},
		{`<img src="` + strings.Replace(png, "image/png", "IMAGE/PNG", 1) + `">`, 1},
	} {
		for _, kind := range []string{"function_call", "custom_tool_call"} {
			hits := 0
			b := desktopFixture(t, func(body []byte) string {
				hits++
				got := gjson.GetBytes(body, "messages.1.content").Str
				if strings.Count(got, "[embedded image omitted]") != row.n || hasImageData(string(body)) || containsMedia(string(body)) || strings.Contains(string(body), "META_MARKER") || gjson.GetBytes(body, "messages.1.tool_call_id").Str != "web1" || !strings.HasSuffix(got, " AFTER") || !strings.HasPrefix(got, "BEFORE ") {
					t.Error("unsafe or lossy resource omission")
				}
				if strings.Contains(row.tag, "https:") && !strings.Contains(got, "https://example.invalid/a 20w, [embedded image omitted] 40w") {
					t.Error("lost non-media candidate")
				}
				return reply
			})
			b.model = "off"
			if w := request(t, b, compatInput(webResult(kind, "BEFORE "+row.tag+" AFTER")), "owner", historySession, false, false); w.Code != 200 || hits != 1 {
				t.Errorf("unexpected HTTP %d, attempts %d", w.Code, hits)
			}
		}
	}
}

func TestDesktopWebCandidateBoundaries(t *testing.T) {
	const svg = "data:image/svg+xml,%3Csvg/%3E"
	deny := func([]byte) string { t.Fatal("ambiguous web image reached text model"); return "" }
	b := desktopFixture(t, deny)
	for _, tag := range []string{
		`<source srcset="` + svg + ` 1x, other 1x">`,
		`<source srcset="` + svg + ` 1x, other 1.0x">`,
		`<source srcset="` + svg + ` 1x, other 20w">`,
		`<img srcset="` + svg + ` 2x,">`,
		`<img srcset="` + svg + ` 2x, data:image/png;base64,bad 3x">`,
		`<img data-srcset="` + svg + ` 1x">`,
		`<img srcset="` + svg + ` 1x" srcset="external 2x">`,
		`<video srcset="` + svg + ` 2x">`,
		`<link rel="preload" as="script" imagesrcset="` + svg + ` 2x">`,
		`<img srcset="` + svg + ` 1x"> ` + svg,
	} {
		if request(t, b, compatInput(webResult("function_call", tag)), "owner", historySession, false, false).Code != 400 {
			t.Fatal("bad srcset accepted")
		}
	}
	raw := testWebIcon(t)
	for _, pos := range []int{0, 2, 4, 6, 9, 14, 18, 34, len(raw) - 1} {
		broken := append([]byte(nil), raw...)
		broken[pos] ^= 0xff
		if completeIcon(base64.StdEncoding.EncodeToString(broken)) {
			t.Fatal("invalid icon accepted", pos)
		}
	}
	for _, bad := range [][]byte{raw[:len(raw)-1], append(raw, 0), raw[:12]} {
		if completeIcon(base64.StdEncoding.EncodeToString(bad)) {
			t.Fatal("bad icon boundary")
		}
	}
	icon := "data:image/x-icon;base64," + base64.StdEncoding.EncodeToString(raw)
	direct := compatInput(`{"type":"input_image","image_url":"` + icon + `"}`)
	if request(t, b, direct, "owner", historySession, false, false).Code != 400 {
		t.Fatal("new upload format exposed")
	}
	for _, payload := range []string{compatInput(webResult("function_call", `<link rel="icon" href="`+icon+`">`)), compatInput(webResult("function_call", `<img srcset="`+pngFixture(t, 3)+` 2x">`))} {
		if request(t, fixture(t, deny), payload, "owner", historySession, false, false).Code != 400 {
			t.Fatal("other route changed")
		}
	}
}

func TestDesktopCandidatePayloadBoundaries(t *testing.T) {
	const nested = "data:image/svg+xml,%3Csvg%3E%3Csvg%3E%3C/svg%3E,%3Ctext%3EHIDDEN%3C/text%3E%3C/svg%3E"
	const broken = "data:image/svg+xml,%3Csvg%3E%3Csvg%3E%3C/svg%3E"
	got, ok := omitCandidates(nested + " 2x")
	if !ok || got != "[embedded image omitted] 2x" {
		t.Error("nested comma split the URL")
	}
	_, s, _ := strings.Cut(pngFixture(t, 10), ",")
	raw, _ := base64.StdEncoding.DecodeString(s)
	damaged := append([]byte(nil), raw...)
	damaged[len(damaged)-18] ^= 1
	truncated := "data:image/png;base64," + base64.StdEncoding.EncodeToString(raw[:len(raw)-15])
	corrupt := "data:image/png;base64," + base64.StdEncoding.EncodeToString(damaged)
	icon := testWebIcon(t)
	icon[len(icon)-18] ^= 1
	if completeIcon(base64.StdEncoding.EncodeToString(icon)) {
		t.Error("corrupt ICO PNG accepted")
	}
	for _, value := range []string{truncated, corrupt, broken, nested + " 2x,"} {
		b := desktopFixture(t, func([]byte) string { t.Error("invalid or ambiguous resource forwarded"); return reply })
		tag := `<source srcset="` + value + ` 2x">`
		if w := request(t, b, compatInput(webResult("function_call", tag)), "owner", historySession, false, false); w.Code != 400 {
			t.Error("invalid resource accepted")
		}
	}
	b := desktopFixture(t, func(body []byte) string {
		if strings.Contains(string(body), "HIDDEN") || !strings.Contains(string(body), "[embedded image omitted] 2x") {
			t.Error("partial payload escaped")
		}
		return reply
	})
	if w := request(t, b, compatInput(webResult("function_call", `<img srcset="`+nested+` 2x">`)), "owner", historySession, false, false); w.Code != 200 {
		t.Fatal("valid nested SVG rejected")
	}
}
