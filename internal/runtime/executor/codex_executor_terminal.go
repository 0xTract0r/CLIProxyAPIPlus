package executor

import (
	"bytes"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

const codexIncompleteStreamMessage = "stream error: stream disconnected before completion: stream closed before response.completed"

type codexIncompleteStreamError struct {
	statusErr
}

func newCodexIncompleteStreamError() codexIncompleteStreamError {
	return codexIncompleteStreamError{statusErr: statusErr{
		code: http.StatusRequestTimeout,
		msg:  codexIncompleteStreamMessage,
	}}
}

func (codexIncompleteStreamError) IsRequestScoped() bool {
	return true
}

type codexEmptyIncompleteStreamError struct {
	statusErr
}

func newCodexEmptyIncompleteStreamError() codexEmptyIncompleteStreamError {
	return codexEmptyIncompleteStreamError{statusErr: statusErr{
		code: http.StatusBadGateway,
		msg:  helps.CodexEmptyIncompleteStreamMessage,
	}}
}

func (codexEmptyIncompleteStreamError) IsRequestScoped() bool {
	return true
}

// Streamed Codex responses may emit response.output_item.done events while leaving
// response.completed.response.output empty. Keep the stream path aligned with the
// already-patched non-stream path by reconstructing response.output from those items.
func collectCodexOutputItemDone(eventData []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback *[][]byte) {
	itemResult := ojson.GetBytesNoCopy(eventData, "item")
	if !itemResult.Exists() || itemResult.Type != ojson.JSON {
		return
	}
	outputIndexResult := ojson.GetBytesNoCopy(eventData, "output_index")
	if outputIndexResult.Exists() {
		outputItemsByIndex[outputIndexResult.Int()] = []byte(itemResult.Raw)
		return
	}
	*outputItemsFallback = append(*outputItemsFallback, []byte(itemResult.Raw))
}

func hydrateCodexCompletedOutputItemIDs(eventData []byte, outputItems []ojson.Result, outputItemsByIndex map[int64][]byte) []byte {
	var doc *ojson.Doc
	changed := false
	for outputIndex, outputItem := range outputItems {
		itemID := outputItem.Get("id")
		if itemID.Exists() && itemID.Type != ojson.Null && (itemID.Type != ojson.String || strings.TrimSpace(itemID.String()) != "") {
			continue
		}

		completedItem, ok := outputItemsByIndex[int64(outputIndex)]
		if !ok {
			continue
		}
		completedID := ojson.GetBytesNoCopy(completedItem, "id")
		if completedID.Type != ojson.String || strings.TrimSpace(completedID.String()) == "" {
			continue
		}

		if doc == nil {
			doc = ojson.NewDoc(eventData)
		}
		if errSet := doc.SetRawBytes("response.output."+strconv.Itoa(outputIndex)+".id", []byte(completedID.Raw)); errSet == nil {
			changed = true
		}
	}
	if !changed || doc == nil {
		return eventData
	}
	return doc.Bytes()
}

func patchCodexCompletedOutput(eventData []byte, outputItemsByIndex map[int64][]byte, outputItemsFallback [][]byte) []byte {
	outputResult := ojson.GetBytesNoCopy(eventData, "response.output")
	if outputResult.Exists() && outputResult.IsArray() && len(outputResult.Array()) > 0 {
		return hydrateCodexCompletedOutputItemIDs(eventData, outputResult.Array(), outputItemsByIndex)
	}

	shouldPatchOutput := (!outputResult.Exists() || !outputResult.IsArray() || len(outputResult.Array()) == 0) && (len(outputItemsByIndex) > 0 || len(outputItemsFallback) > 0)
	if !shouldPatchOutput {
		return eventData
	}

	indexes := make([]int64, 0, len(outputItemsByIndex))
	for idx := range outputItemsByIndex {
		indexes = append(indexes, idx)
	}
	sort.Slice(indexes, func(i, j int) bool {
		return indexes[i] < indexes[j]
	})

	items := make([][]byte, 0, len(outputItemsByIndex)+len(outputItemsFallback))
	for _, idx := range indexes {
		items = append(items, outputItemsByIndex[idx])
	}
	items = append(items, outputItemsFallback...)

	outputArray := []byte("[]")
	if len(items) > 0 {
		var buf bytes.Buffer
		totalLen := 2
		for _, item := range items {
			totalLen += len(item)
		}
		if len(items) > 1 {
			totalLen += len(items) - 1
		}
		buf.Grow(totalLen)
		buf.WriteByte('[')
		for i, item := range items {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.Write(item)
		}
		buf.WriteByte(']')
		outputArray = buf.Bytes()
	}

	completedDataPatched, _ := ojson.SetRawBytes(eventData, "response.output", outputArray)
	return completedDataPatched
}

func codexTerminalStreamContextLengthErr(eventData []byte) (statusErr, bool) {
	streamErr, body, ok := codexTerminalStreamErr(eventData)
	if !ok || !codexTerminalErrorIsContextLength(body) {
		return statusErr{}, false
	}
	return streamErr, true
}

func codexTerminalStreamErr(eventData []byte) (statusErr, []byte, bool) {
	return codexTerminalStreamErrWithCooling(eventData, false)
}

func codexTerminalStreamErrWithCooling(eventData []byte, modelLevelCooling bool) (statusErr, []byte, bool) {
	body, ok := codexTerminalFailureBody(eventData)
	if !ok || !codexTerminalStreamErrShouldHandle(body) {
		return statusErr{}, nil, false
	}
	headers := parseCodexWebsocketErrorHeaders(eventData)
	return newCodexStatusErrWithHeadersAndCooling(http.StatusBadRequest, headers, body, modelLevelCooling), body, true
}

func codexTerminalFailureErr(eventData []byte) (statusErr, []byte, bool) {
	return codexTerminalFailureErrWithCooling(eventData, false)
}

func codexTerminalFailureErrWithCooling(eventData []byte, modelLevelCooling bool) (statusErr, []byte, bool) {
	if streamErr, body, ok := codexTerminalStreamErrWithCooling(eventData, modelLevelCooling); ok {
		return streamErr, body, true
	}
	body, ok := codexTerminalFailureBody(eventData)
	if !ok {
		return statusErr{}, nil, false
	}
	headers := parseCodexWebsocketErrorHeaders(eventData)
	return newCodexStatusErrWithHeadersAndCooling(codexTerminalFailureStatus(body), headers, body, modelLevelCooling), body, true
}

func codexTerminalFailureStatus(body []byte) int {
	for _, path := range []string{"error.status_code", "error.status", "status_code", "status"} {
		if status := int(ojson.GetBytesNoCopy(body, path).Int()); status >= 400 && status <= 599 {
			return status
		}
	}

	errorType := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.type").String()))
	errorCode := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	switch {
	case errorCode == "websocket_connection_limit_reached":
		// Connection pressure is temporary upstream unavailability, not a bad
		// request or exhausted plan quota. Reuse transient cooldown scheduling
		// for subsequent requests without replaying this response's frames.
		return http.StatusServiceUnavailable
	// fork(regression-fix C6): not_found/model_not_found 必须在泛化
	// invalid_request_error→400 之前判定。上游 "model not found" 常以
	// error.type=invalid_request_error + error.code=model_not_found 下发,
	// 若 invalid_request_error 分支在前会把它误判成 400,丢掉 404 语义。
	case errorType == "not_found_error", errorCode == "not_found", errorCode == "model_not_found":
		return http.StatusNotFound
	case errorCode == "cyber_policy",
		errorCode == "cyber_policy_violation",
		errorCode == "bio_policy",
		errorCode == "misalignment_policy_violation",
		errorCode == "invalid_prompt",
		errorCode == "content_policy_violation",
		errorCode == "image_content_policy_violation",
		errorType == "invalid_request_error", errorType == "bad_request_error":
		return http.StatusBadRequest
	case errorType == "authentication_error", errorCode == "invalid_api_key", errorCode == "unauthorized":
		return http.StatusUnauthorized
	case errorType == "permission_error", errorCode == "forbidden", errorCode == "permission_denied":
		return http.StatusForbidden
	case errorType == "rate_limit_error", errorCode == "rate_limit_exceeded":
		return http.StatusTooManyRequests
	case errorType == "invalid_request_error", errorType == "bad_request_error", errorType == "image_generation_user_error", errorCode == "invalid_value", errorCode == "invalid_request_error":
		return http.StatusBadRequest
	default:
		return http.StatusBadGateway
	}
}

func codexTerminalFailureBody(eventData []byte) ([]byte, bool) {
	eventType := helps.CodexResponseEventType(eventData)
	paths := []string{"error", "body.error", "response.error"}
	switch eventType {
	case "error":
	case "response.failed":
		paths = []string{"response.error", "error", "body.error"}
	default:
		return nil, false
	}
	var doc *ojson.Doc
	for _, path := range paths {
		if doc = codexTerminalErrorBody(eventData, path); doc != nil {
			break
		}
	}
	if doc == nil && eventType == "error" {
		doc = codexTerminalTopLevelErrorBody(eventData)
	}
	if doc == nil {
		doc = ojson.NewDocString(`{"error":{"message":"upstream stream failed without error details"}}`)
	}
	for _, statusPath := range []string{"status_code", "status", "body.status_code", "body.status"} {
		if status := int(ojson.GetBytesNoCopy(eventData, statusPath).Int()); status >= 400 && status <= 599 {
			_ = doc.Set("status", status)
			break
		}
	}
	if seq := ojson.GetBytesNoCopy(eventData, "sequence_number"); seq.Exists() {
		_ = doc.Set("sequence_number", seq.Int())
	}
	return doc.Bytes(), true
}

func codexTerminalStreamErrShouldHandle(body []byte) bool {
	if isCodexWebsocketConnectionPressure(body) {
		return false
	}
	if codexTerminalErrorIsContextLength(body) {
		return true
	}
	if isCodexUsageLimitError(body) || isCodexTransientCapacityError(body) {
		return true
	}
	code, _, ok := codexStatusErrorClassification(http.StatusBadRequest, body)
	return ok && code == "thinking_signature_invalid"
}

func isCodexWebsocketConnectionPressure(body []byte) bool {
	return strings.EqualFold(strings.TrimSpace(gjson.GetBytes(body, "error.code").String()), "websocket_connection_limit_reached")
}

func codexTerminalErrorBody(eventData []byte, path string) *ojson.Doc {
	errorResult := ojson.GetBytesNoCopy(eventData, path)
	if !errorResult.Exists() || errorResult.Type == ojson.Null {
		return nil
	}
	doc := ojson.NewDoc([]byte(`{"error":{}}`))
	if errorResult.Type == ojson.JSON {
		_ = doc.SetRawBytes("error", []byte(errorResult.Raw))
	} else if message := strings.TrimSpace(errorResult.String()); message != "" {
		_ = doc.Set("error.message", message)
	}
	if strings.TrimSpace(doc.Get("error.message").String()) == "" {
		if message := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "response.error.message").String()); message != "" {
			_ = doc.Set("error.message", message)
		}
	}
	if strings.TrimSpace(doc.Get("error.message").String()) == "" {
		if code := strings.TrimSpace(doc.Get("error.code").String()); code != "" {
			_ = doc.Set("error.message", codexPolicyFallbackMessage(code))
		}
	}
	if strings.TrimSpace(doc.Get("error.message").String()) == "" {
		if errorType := strings.TrimSpace(doc.Get("error.type").String()); errorType != "" {
			_ = doc.Set("error.message", errorType)
		}
	}
	if strings.EqualFold(strings.TrimSpace(doc.Get("error.type").String()), "image_generation_user_error") {
		msg := strings.TrimSpace(doc.Get("error.message").String())
		param := strings.ToLower(strings.TrimSpace(doc.Get("error.param").String()))
		if (param == "complexity" || strings.Contains(strings.ToLower(msg), "complexity")) && !strings.Contains(msg, "/v1/images/generations") {
			_ = doc.Set("error.message", msg+` (Set tool_choice to {"type":"image_generation"}, use a compatible Responses model such as gpt-5.4-mini, or call /v1/images/generations directly.)`)
		}
	}
	return doc
}

func codexTerminalTopLevelErrorBody(eventData []byte) *ojson.Doc {
	message := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "message").String())
	code := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "code").String())
	errorType := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "error_type").String())
	param := strings.TrimSpace(ojson.GetBytesNoCopy(eventData, "param").String())
	if message == "" && code == "" && errorType == "" && param == "" {
		return nil
	}

	doc := ojson.NewDoc([]byte(`{"error":{}}`))
	if message != "" {
		_ = doc.Set("error.message", message)
	}
	if code != "" {
		_ = doc.Set("error.code", code)
	}
	if errorType != "" {
		_ = doc.Set("error.type", errorType)
	}
	if param != "" {
		_ = doc.Set("error.param", param)
	}
	if strings.TrimSpace(doc.Get("error.message").String()) == "" {
		if code != "" {
			_ = doc.Set("error.message", codexPolicyFallbackMessage(code))
		} else if errorType != "" {
			_ = doc.Set("error.message", errorType)
		}
	}
	return doc
}

func codexPolicyFallbackMessage(code string) string {
	switch strings.ToLower(strings.TrimSpace(code)) {
	case "bio_policy":
		return "This content was flagged for possible biological risk."
	case "cyber_policy", "cyber_policy_violation":
		return "This request has been flagged for possible cybersecurity risk."
	case "misalignment_policy_violation":
		return "This request was blocked due to a misalignment policy violation."
	case "invalid_prompt":
		return "Invalid request."
	default:
		return code
	}
}

func codexTerminalErrorIsContextLength(body []byte) bool {
	errorCode := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	message := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.message").String()))
	return errorCode == "context_length_exceeded" ||
		errorCode == "context_too_large" ||
		strings.Contains(message, "context window") ||
		strings.Contains(message, "context length") ||
		strings.Contains(message, "too many tokens")
}

// newCodexStatusErrWithHeadersAndCooling adopts the upstream cooling classification
// (credentialScoped / transientCapacity) while preserving the fork anti-burn retry:
// when a 429 carries Codex's exhausted-window reset in headers, that authoritative
// reset (5h / weekly plan limits) is honored before the coarser body-only parser.
func newCodexStatusErr(statusCode int, body []byte) statusErr {
	return newCodexStatusErrWithCooling(statusCode, body, false)
}

func newCodexStatusErrWithHeaders(statusCode int, headers http.Header, body []byte) statusErr {
	return newCodexStatusErrWithHeadersAndCooling(statusCode, headers, body, false)
}

func newCodexStatusErrWithCooling(statusCode int, body []byte, modelLevelCooling bool) statusErr {
	return newCodexStatusErrWithHeadersAndCooling(statusCode, nil, body, modelLevelCooling)
}

func newCodexStatusErrWithHeadersAndCooling(statusCode int, headers http.Header, body []byte, modelLevelCooling bool) statusErr {
	errCode := statusCode
	isUsageLimit := isCodexUsageLimitError(body)
	credentialScoped := isUsageLimit && !modelLevelCooling
	transientCapacity := !isUsageLimit && isCodexTransientCapacityError(body)
	if transientCapacity || isUsageLimit {
		errCode = http.StatusTooManyRequests
	}
	// MERGE-REVIEW: fork=codexExplicitLimitSignal+codexHeaderRetryAfterFor429 anti-burn
	// upstream=parseCodexRetryAfter/parseRetryAfterHeader cooling. Kept the fork header
	// exhausted-window preference for 429 (see retryAfter block below).
	explicitLimit := codexExplicitLimitSignal(body, headers)
	body = classifyCodexStatusError(errCode, body)
	err := statusErr{code: errCode, msg: string(body), credentialScoped: credentialScoped, transientRateLimit: transientCapacity && errCode == http.StatusTooManyRequests}
	now := time.Now()
	// Fork anti-burn: prefer the exhausted-window reset carried in Codex's rate-limit
	// headers. It is present even when the body uses "rate_limit_reached" rather than
	// "usage_limit_reached", and is only consulted for 429s so rotation cools an
	// exhausted credential for its real reset window. When no explicit header signal
	// exists it returns nil and we fall through to the upstream body/header parsers.
	var headerRetryAfter *time.Duration
	if errCode == http.StatusTooManyRequests {
		headerRetryAfter = codexHeaderRetryAfterFor429(headers, explicitLimit, now)
	}
	if headerRetryAfter != nil {
		err.retryAfter = headerRetryAfter
	} else if retryAfter := parseCodexRetryAfter(errCode, body, now); retryAfter != nil {
		err.retryAfter = retryAfter
	} else if shouldParseCodexRetryAfterHeader(errCode) {
		if retryAfter := parseRetryAfterHeader(headers, now); retryAfter != nil {
			err.retryAfter = retryAfter
		}
	}
	return err
}

// codexRateLimitReachedTypeHeader is set by the Codex upstream when a request hit
// an account limit (codex-rs api_bridge reads it); its presence is an explicit
// limit signal independent of the body.
const codexRateLimitReachedTypeHeader = "X-Codex-Rate-Limit-Reached-Type"

// codexExplicitLimitSignal reports whether a Codex error response explicitly says
// the account hit its plan limit, as opposed to a capacity / TPM blip. It covers:
//   - a usage-limit body (usage_limit_reached, "usage limit", quota exceeded, ...);
//   - error.type "rate_limit_reached": Codex reports sustained 5h / weekly plan
//     limits with this body type, which isUsageLimitBody does not match (the case
//     daba9a77 fixed so an exhausted account is not re-picked every minute);
//   - a non-empty X-Codex-Rate-Limit-Reached-Type response header.
//
// Any of these keeps the full window-reset cooldown even when the credit headers
// look usable, so optimistic credit headers cannot re-open the pool collapse.
func codexExplicitLimitSignal(body []byte, headers http.Header) bool {
	if isCodexUsageLimitError(body) || isUsageLimitBody(body) || isCodexRateLimitReachedError(body) {
		return true
	}
	return strings.TrimSpace(headers.Get(codexRateLimitReachedTypeHeader)) != ""
}

// isCodexRateLimitReachedError reports whether the body's error type is
// "rate_limit_reached" (case-insensitive), the Codex plan-limit body variant.
func isCodexRateLimitReachedError(body []byte) bool {
	if len(body) == 0 {
		return false
	}
	for _, path := range []string{"error.type", "type"} {
		if strings.EqualFold(strings.TrimSpace(gjson.GetBytes(body, path).String()), "rate_limit_reached") {
			return true
		}
	}
	return false
}

// codexHeaderRetryAfterFor429 picks the header-derived retry-after for a Codex 429
// (callers must only invoke it for 429s). When the account reports usable credits
// (cliproxyauth.CodexCreditsUsable) and the response carries NO explicit limit
// signal (codexExplicitLimitSignal), an exhausted main X-Codex window is not a
// plan-quota signal: the upstream is serving this account from credits, so this
// 429 is a capacity / TPM blip. Only the X-Codex-Bengalfox buckets (not covered by
// credits) are then considered; with none exhausted it returns nil and the caller
// falls back to the transient 429 handling instead of parking a credit-backed
// account until the weekly reset. An explicit limit signal, or a response without
// usable credits, keeps the full header behavior unchanged.
func codexHeaderRetryAfterFor429(headers http.Header, explicitLimit bool, now time.Time) *time.Duration {
	if explicitLimit || !cliproxyauth.CodexCreditsUsable(headers) {
		return codexRateLimitRetryAfterFromHeaders(headers, now)
	}
	if mainWindow := codexRateLimitRetryAfterForPrefixes(headers, now, "X-Codex"); mainWindow != nil {
		log.WithField("reset_in", mainWindow.Round(time.Second)).
			Debug("codex 429 with exhausted window but credits available and no explicit limit signal; treat as transient")
	}
	return codexRateLimitRetryAfterForPrefixes(headers, now, "X-Codex-Bengalfox")
}

func classifyCodexStatusError(statusCode int, body []byte) []byte {
	code, errType, ok := codexStatusErrorClassification(statusCode, body)
	if !ok {
		return body
	}
	message := ojson.GetBytesNoCopy(body, "error.message").String()
	if message == "" {
		message = ojson.GetBytesNoCopy(body, "message").String()
	}
	if message == "" {
		message = strings.TrimSpace(string(body))
	}
	if message == "" {
		message = http.StatusText(statusCode)
	}
	doc := ojson.NewDoc([]byte(`{"error":{}}`))
	_ = doc.Set("error.message", message)
	_ = doc.Set("error.type", errType)
	_ = doc.Set("error.code", code)
	return doc.Bytes()
}

func codexStatusErrorClassification(statusCode int, body []byte) (code string, errType string, ok bool) {
	errorMessage := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.message").String()))
	if errorMessage == "" {
		errorMessage = strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "message").String()))
	}
	lower := strings.ToLower(strings.TrimSpace(string(body)))
	upstreamCode := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	upstreamType := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.type").String()))
	isInvalidRequest := upstreamType == "" || upstreamType == "invalid_request_error"

	switch {
	case statusCode == http.StatusRequestEntityTooLarge || upstreamCode == "context_length_exceeded" || upstreamCode == "context_too_large" || isInvalidRequest && (strings.Contains(errorMessage, "context length") || strings.Contains(errorMessage, "context_length") || strings.Contains(errorMessage, "maximum context") || strings.Contains(errorMessage, "too many tokens")):
		return "context_too_large", "invalid_request_error", true
	case strings.Contains(lower, "invalid signature in thinking block") || strings.Contains(lower, "invalid_encrypted_content"):
		return "thinking_signature_invalid", "invalid_request_error", true
	case upstreamCode == "previous_response_not_found" || strings.Contains(lower, "previous_response_not_found") || strings.Contains(lower, "previous_response_id") && strings.Contains(lower, "not found"):
		return "previous_response_not_found", "invalid_request_error", true
	case statusCode == http.StatusUnauthorized || upstreamType == "authentication_error" || upstreamCode == "invalid_api_key" || strings.Contains(lower, "invalid or expired token") || strings.Contains(lower, "refresh_token_reused"):
		return "auth_unavailable", "authentication_error", true
	default:
		return "", "", false
	}
}

// isCodexTurnRateLimitError reports whether the error body is Codex's
// per-turn admission rejection (issue 7017): the upstream is at capacity for
// this turn while the credential quota is not exhausted. The stable signal
// is the dedicated error code; when the code is absent, a rate_limit_error
// whose message says the service is at capacity is accepted. Generic
// rate_limit_exceeded rejections are intentionally excluded: they keep their
// existing generic 429 handling.
func isCodexTurnRateLimitError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	codes := []string{
		ojson.GetBytesNoCopy(errorBody, "error.code").String(),
		ojson.GetBytesNoCopy(errorBody, "code").String(),
		ojson.GetBytesNoCopy(errorBody, "body.error.code").String(),
	}
	hasOtherCode := false
	for _, candidate := range codes {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" {
			continue
		}
		if strings.EqualFold(candidate, "turn_rate_limit_exceeded") {
			return true
		}
		hasOtherCode = true
	}
	// The capacity-message fallback applies only when no dedicated error
	// code is present; an explicit other code keeps its existing handling.
	if hasOtherCode {
		return false
	}
	errorTypes := []string{
		ojson.GetBytesNoCopy(errorBody, "error.type").String(),
		ojson.GetBytesNoCopy(errorBody, "type").String(),
		ojson.GetBytesNoCopy(errorBody, "body.error.type").String(),
	}
	rateLimitTyped := false
	for _, candidate := range errorTypes {
		if strings.EqualFold(strings.TrimSpace(candidate), "rate_limit_error") {
			rateLimitTyped = true
			break
		}
	}
	if !rateLimitTyped {
		return false
	}
	messages := []string{
		ojson.GetBytesNoCopy(errorBody, "error.message").String(),
		ojson.GetBytesNoCopy(errorBody, "message").String(),
		ojson.GetBytesNoCopy(errorBody, "body.error.message").String(),
	}
	for _, candidate := range messages {
		if strings.Contains(strings.ToLower(strings.TrimSpace(candidate)), "at capacity") {
			return true
		}
	}
	return false
}

// codexErrorCodeOf returns the dedicated error code across the layouts the
// Codex upstream uses.
func codexErrorCodeOf(errorBody []byte) string {
	for _, path := range []string{"error.code", "code", "body.error.code"} {
		if code := strings.TrimSpace(ojson.GetBytesNoCopy(errorBody, path).String()); code != "" {
			return strings.Clone(code)
		}
	}
	return ""
}

// isCodexTransientCapacityError covers every Codex capacity rejection that
// is transient and model-scoped: the legacy model-at-capacity wording and
// the per-turn admission rejection. An explicit error code other than the
// capacity codes keeps its existing handling, so a generic
// rate_limit_exceeded rejection is never downgraded by message text.
func isCodexTransientCapacityError(errorBody []byte) bool {
	if code := codexErrorCodeOf(errorBody); code != "" &&
		!strings.EqualFold(code, "turn_rate_limit_exceeded") &&
		!strings.EqualFold(code, "model_at_capacity") &&
		!strings.EqualFold(code, "model_is_at_capacity") {
		return false
	}
	return isCodexModelCapacityError(errorBody) || isCodexTurnRateLimitError(errorBody)
}

func isCodexModelCapacityError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	candidates := []string{
		ojson.GetBytesNoCopy(errorBody, "error.message").String(),
		ojson.GetBytesNoCopy(errorBody, "message").String(),
		string(errorBody),
	}
	for _, candidate := range candidates {
		lower := strings.ToLower(strings.TrimSpace(candidate))
		if lower == "" {
			continue
		}
		if strings.Contains(lower, "model is at capacity") ||
			strings.Contains(lower, "model_at_capacity") ||
			strings.Contains(lower, "model_is_at_capacity") ||
			(strings.Contains(lower, "model") && strings.Contains(lower, "at capacity")) {
			return true
		}
	}
	return false
}

// isCodexUsageLimitError reports whether the error body represents a Codex
// quota/plan-limit exhaustion (error.type == "usage_limit_reached"). This is the
// signal Codex emits when a credential's usage quota is depleted, and it carries
// reset timing (resets_at/resets_in_seconds) parsed by parseCodexRetryAfter.
// Transient per-minute rate limits (rate_limit_error/rate_limit_exceeded) are
// intentionally excluded, as they should be retried rather than cooled down.
func isCodexUsageLimitError(errorBody []byte) bool {
	if len(errorBody) == 0 {
		return false
	}
	candidates := []string{
		ojson.GetBytesNoCopy(errorBody, "error.type").String(),
		ojson.GetBytesNoCopy(errorBody, "type").String(),
		ojson.GetBytesNoCopy(errorBody, "body.error.type").String(),
	}
	for _, candidate := range candidates {
		if strings.EqualFold(strings.TrimSpace(candidate), "usage_limit_reached") {
			return true
		}
	}
	return false
}

func parseCodexRetryAfter(statusCode int, errorBody []byte, now time.Time) *time.Duration {
	// Delegate to the shared usage-limit parser so Codex 429s benefit from the full
	// fork logic: structured resets_at/resets_in_seconds, natural-language "try again
	// at 5:03 PM" bodies, and a defaultUsageLimitRetryAfter fallback when a usage-limit
	// body carries no explicit reset. The slimmed inline variant dropped the natural
	// language + fallback branches during the upstream merge.
	return parseUsageLimitRetryAfter(statusCode, errorBody, nil, now)
}

// codexBootstrapNowMu protects codexBootstrapNow across concurrent tests and goroutines.
var (
	codexBootstrapNowMu sync.RWMutex
	codexBootstrapNow   = time.Now
)

func nowCodexBootstrap() time.Time {
	codexBootstrapNowMu.RLock()
	fn := codexBootstrapNow
	codexBootstrapNowMu.RUnlock()
	if fn != nil {
		return fn()
	}
	return time.Now()
}

func setCodexBootstrapNowForTest(fn func() time.Time) func() {
	codexBootstrapNowMu.Lock()
	orig := codexBootstrapNow
	codexBootstrapNow = fn
	codexBootstrapNowMu.Unlock()
	return func() {
		codexBootstrapNowMu.Lock()
		codexBootstrapNow = orig
		codexBootstrapNowMu.Unlock()
	}
}

// codexBootstrapMaxBufferedFrames bounds how many upstream frames may be held back while probing
// for a rejection embedded in an HTTP 200 stream. It counts frames read from the upstream, not
// chunks handed downstream: a frame the downstream translator does not recognise renders as zero
// chunks, so a chunk count is a bound only for the formats that happen to render every frame.
//
// The two transports spend the budget differently: the SSE executor charges one unit per line it
// holds, the websocket executor one per message it reads whether or not it holds it. So the same
// number protects 15 heartbeats under the three-line event:/data:/blank shape a keepalive arrives
// in - 45 lines, with the rejection frame's own event: line spending a 46th - and more under terser
// framings; config.example.yaml lists the measured count for each. It is sized for that worst case
// rather than for a fixed event count, because deriving the unit from the framing is what lets an
// upstream evade the bound.
const codexBootstrapMaxBufferedFrames = 48

// codexBootstrapMaxBufferedBytes caps what a single bootstrap retains, counted over the upstream
// frames and the chunks they translate into. A frame budget alone would not bound that: on SSE
// scanner.Buffer allows 50MB per line, and the websocket dialer sets no read limit at all. The check
// runs before the frame is taken, so one oversized frame cannot be admitted on the strength of an
// empty buffer - but it bounds what is retained, not the peak: the transport has already
// materialised the frame by the time it is consulted.
const codexBootstrapMaxBufferedBytes = 1 << 20

// isCodexBootstrapBufferableEvent reports whether a frame may be held back before the downstream
// response headers are committed, i.e. whether nothing observable has happened yet.
//
// The list is closed on purpose. "Nothing has happened yet" cannot be derived from the absence of a
// TTFT token: TTFT deliberately ignores server-side tool traffic such as
// response.shell_call_output_content.delta and its .done counterpart, and holding one of those back
// would let a later rejection replay a tool call, and its side effects, on another credential. An
// unrecognised frame therefore releases the stream.
//
// Beyond the handshake preamble the list covers what upstream interleaves before the first token:
// keepalive heartbeats, and the *.added frames that announce an item or part with no content yet.
func isCodexBootstrapBufferableEvent(eventType string, payload []byte) bool {
	// An empty data: frame is the SSE heartbeat idiom and carries nothing at all, which is how the
	// websocket loop already treats an empty message. Without this it would fall through to the
	// default and release the stream, turning the feature off for any upstream that sends one.
	if len(bytes.TrimSpace(payload)) == 0 {
		return true
	}
	switch eventType {
	// response.metadata carries prompt-moderation flags, not generated output. Upstream now sends it
	// between response.in_progress and a server_is_overloaded rejection, so releasing on it leaked
	// the rejection to the client instead of failing over (issue #6856).
	case "response.created", "response.in_progress", "codex.rate_limits", "codex.response.metadata", "response.metadata", "keepalive":
		return true
	case "response.output_item.added":
		return isCodexBufferableOutputItem(payload)
	case "response.content_part.added":
		return isCodexEmptyPart(payload)
	case "response.reasoning_summary_part.added":
		return isCodexEmptyPart(payload)
	default:
		return false
	}
}

// isCodexBufferableOutputItem reports whether an announced output item is one the model produces by
// itself and has not started producing, so nothing is running upstream yet. The emptiness checks
// cover message and reasoning text, tool arguments, and encrypted reasoning. Every other item type
// is released, which covers the server-side operations that may already have been dispatched - a
// web_search_call is announced with status "in_progress" and its searching event follows
// immediately, and failing the attempt over after one would run it again on another credential - and
// errs the same way for anything else this list has not been taught about.
func isCodexBufferableOutputItem(payload []byte) bool {
	item := ojson.GetBytesNoCopy(payload, "item")
	switch item.Get("type").String() {
	case "message":
		return isCodexEmptyContentList(item.Get("content"))
	case "reasoning":
		if item.Get("encrypted_content").String() != "" {
			return false
		}
		return isCodexEmptyContentList(item.Get("summary")) && isCodexEmptyContentList(item.Get("content"))
	case "function_call":
		return item.Get("arguments").String() == ""
	case "custom_tool_call":
		return item.Get("input").String() == ""
	default:
		return false
	}
}

// isCodexEmptyContentList reports whether every entry of an item's content or summary array is a
// textual shape this list knows about and is still empty. An entry whose type is not on the list may
// carry content in a field this check cannot see - an output_audio entry keeps it in "audio" - so it
// is treated as already produced.
func isCodexEmptyContentList(list ojson.Result) bool {
	for _, entry := range list.Array() {
		switch entry.Get("type").String() {
		case "output_text", "summary_text", "text", "reasoning_text":
			if entry.Get("text").String() != "" {
				return false
			}
		case "refusal":
			if entry.Get("refusal").String() != "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// isCodexEmptyPart reports whether an announced part is a textual one that is still empty. The part
// type is matched against a closed list for the same reason the event type is: a part shape this
// list has not been taught about may carry content in a field the emptiness check cannot see, so it
// releases the stream instead.
func isCodexEmptyPart(payload []byte) bool {
	part := ojson.GetBytesNoCopy(payload, "part")
	switch part.Get("type").String() {
	case "output_text", "summary_text", "text", "reasoning_text":
		return part.Get("text").String() == ""
	case "refusal":
		return part.Get("refusal").String() == ""
	default:
		return false
	}
}

// observeCodexTokenEvent inspects a stream payload, marks TTFT on the first substantive
// token event, and records the model the upstream reports serving.
func observeCodexTokenEvent(reporter *helps.UsageReporter, payload []byte) {
	helps.ObserveResponsesTokenEvent(reporter, payload)
	reporter.ObserveResponseModel(payload)
}

// newCodexBootstrapOverloadErr reports a buffered overload rejection with its real status.
//
// The status is deliberately produced here instead of in codexTerminalFailureStatus: that mapping
// is shared with the unbuffered path, where the rejection is delivered in-stream and a status
// change would alter cooldown classification and retry-after parsing for everyone. Keeping 503
// scoped to this path means disabling the feature restores the previous behaviour exactly.
func newCodexBootstrapOverloadErr(body []byte) statusErr {
	return newCodexStatusErrWithHeaders(http.StatusServiceUnavailable, parseCodexWebsocketErrorHeaders(body), body)
}

func newCodexBootstrapOverloadErrWithRetryAfter(body []byte, preferredRetryAfter *time.Duration) statusErr {
	err := newCodexStatusErr(http.StatusServiceUnavailable, body)
	if preferredRetryAfter != nil {
		delay := *preferredRetryAfter
		err.retryAfter = &delay
	}
	return err
}

// isCodexOverloadBootstrapFailure reports whether a terminal failure delivered inside an HTTP 200
// stream is a transient capacity rejection that a different credential may be able to serve.
// Only these failures justify replacing the whole attempt during bootstrap; every other terminal
// failure keeps the original in-stream delivery semantics so downstream behaviour is unchanged.
func isCodexOverloadBootstrapFailure(body []byte) bool {
	if isCodexTransientCapacityError(body) {
		return true
	}
	errorType := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.type").String()))
	errorCode := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.code").String()))
	errorMessage := strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "error.message").String()))
	if errorMessage == "" {
		errorMessage = strings.ToLower(strings.TrimSpace(ojson.GetBytesNoCopy(body, "message").String()))
	}
	switch {
	case errorType == "service_unavailable_error", errorCode == "server_is_overloaded":
		return true
	case errorType == "rate_limit_error", errorCode == "rate_limit_exceeded":
		return true
	case (errorType == "server_error" || errorCode == "server_error") && strings.Contains(errorMessage, "you can retry your request"):
		return true
	default:
		return false
	}
}
