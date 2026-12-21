package ccbridge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/convtitle"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/access"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/session"
)

// Private routes capture the original client body before execution and settle
// the turn on every exit path: success offers, failure leaves state untouched.
func TestCCConversationTitleSettlement(t *testing.T) {
	svc := convtitle.Default()
	svc.Enable(true)
	t.Cleanup(func() { svc.Enable(false) })
	const caller = "synthetic-title-client"
	const sid = "01a26493-667a-7aff-b4ed-33bdf1a3a34d"
	candidates := func() int {
		n := 0
		for _, c := range svc.Exchange(convtitle.ExchangeRequest{}).Candidates {
			if c.SessionID == "codex:"+sid {
				n++
			}
		}
		return n
	}
	send := func(status int, input string) {
		t.Helper()
		b := fixture(t, nil)
		b.scope = session.CallerScope(caller)
		b.client.Transport = sendFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(reply))}, nil
		})
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
		c.Set("accessProvider", access.DefaultAccessProviderName)
		c.Set("userApiKey", caller)
		c.Request.Header.Set("Session_id", sid)
		if !b.Handle(c, []byte(`{"model":"cc-1214-sol","input":"`+input+`"}`), false) {
			t.Fatal("request not handled")
		}
	}
	send(429, "整理私有路由需求")
	if candidates() != 0 {
		t.Fatal("failed private turn offered")
	}
	send(200, "整理私有路由需求")
	if candidates() != 1 {
		t.Fatal("successful private turn not offered")
	}
	// A later successful sensitive turn withdraws; a later failure does not.
	send(429, "password 不能用")
	if candidates() != 1 {
		t.Fatal("failed turn changed state")
	}
	send(200, "password 不能用")
	if candidates() != 0 {
		t.Fatal("sensitive turn did not withdraw")
	}
}
