package ccbridge

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestConfiguredCCModel(t *testing.T) {
	b := fixture(t, nil)
	b.settings = Settings{Alias: "ds-team", Upstream: "deepseek-v4.1-flash"}
	calls := 0
	b.client.Transport = sendFunc(func(r *http.Request) (*http.Response, error) {
		data, _ := io.ReadAll(r.Body)
		if r.URL.String() != endpoint || gjson.GetBytes(data, "model").String() != b.settings.Upstream {
			t.Fatal("incorrect provider")
		}
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(reply))}, nil
	})
	for _, id := range []string{Alias, "ds-team"} {
		w := request(t, b, `{"model":"`+id+`","input":"hi"}`, "owner", "", false, false)
		if w.Code != 200 || gjson.Get(w.Body.String(), "model").String() != id {
			t.Fatal("client alias lost")
		}
	}
	if calls != 2 {
		t.Fatal("missing call")
	}
}
