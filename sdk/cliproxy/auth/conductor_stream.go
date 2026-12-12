package auth

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoeForge/moego/json"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

func discardStreamChunks(ch <-chan cliproxyexecutor.StreamChunk) {
	if ch == nil {
		return
	}
	go func() {
		for range ch {
		}
	}()
}

type streamBootstrapError struct {
	cause   error
	headers http.Header
	// attemptID identifies the upstream attempt marker this wrapper was
	// built from, so syncPreferredUpstreamError can tell a retry hint
	// refreshed for the same attempt apart from one raised by a different
	// credential attempt that surfaced an equal error value.
	attemptID uint64
}

func cloneHTTPHeader(headers http.Header) http.Header {
	if headers == nil {
		return nil
	}
	return headers.Clone()
}

func newStreamBootstrapError(err error, headers http.Header) error {
	if err == nil {
		return nil
	}
	upstreamAttempt := hasUpstreamExecutionAttempt(err)
	provider := upstreamAttemptProviderFromError(err)
	var marked *upstreamExecutionAttemptError
	attemptID := uint64(0)
	if errors.As(err, &marked) && marked != nil {
		attemptID = marked.attemptID
	}
	err = unwrapUpstreamExecutionAttempt(err)
	if existing, ok := err.(*streamBootstrapError); ok && existing != nil {
		// Already wrapped: refresh the captured headers when the caller
		// supplies a newer set, but never nest another wrapper.
		if headers != nil {
			existing.headers = cloneHTTPHeader(headers)
		}
		if upstreamAttempt {
			return markUpstreamExecutionAttemptWithProviderAndID(existing, provider, attemptID)
		}
		return existing
	}
	bootstrapErr := &streamBootstrapError{
		cause:     err,
		headers:   cloneHTTPHeader(headers),
		attemptID: attemptID,
	}
	if upstreamAttempt {
		return markUpstreamExecutionAttemptWithProviderAndID(bootstrapErr, provider, attemptID)
	}
	return bootstrapErr
}

func (e *streamBootstrapError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *streamBootstrapError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *streamBootstrapError) Headers() http.Header {
	if e == nil {
		return nil
	}
	return cloneHTTPHeader(e.headers)
}

// streamHeaderError attaches upstream response headers to an error that must be
// returned directly (for example a request-fault bootstrap failure) without
// becoming a streamBootstrapError. It exposes Headers() so the error path can
// forward upstream diagnostic headers, while Unwrap preserves the original
// error classification and status.
type streamHeaderError struct {
	cause   error
	headers http.Header
}

func (e *streamHeaderError) Error() string {
	if e == nil || e.cause == nil {
		return ""
	}
	return e.cause.Error()
}

func (e *streamHeaderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *streamHeaderError) Headers() http.Header {
	if e == nil {
		return nil
	}
	return cloneHTTPHeader(e.headers)
}

func newStreamHeaderError(err error, headers http.Header) error {
	if err == nil {
		return nil
	}
	if headers == nil {
		return err
	}
	if existing, ok := err.(*streamHeaderError); ok && existing != nil {
		return &streamHeaderError{cause: existing.cause, headers: cloneHTTPHeader(headers)}
	}
	return &streamHeaderError{cause: err, headers: cloneHTTPHeader(headers)}
}

func streamErrorResult(headers http.Header, err error) *cliproxyexecutor.StreamResult {
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Err: err}
	close(ch)
	return &cliproxyexecutor.StreamResult{
		Headers: cloneHTTPHeader(headers),
		Chunks:  ch,
	}
}

func validateStreamResult(result *cliproxyexecutor.StreamResult, err error) (*cliproxyexecutor.StreamResult, error) {
	if err != nil {
		return result, err
	}
	if result == nil || result.Chunks == nil {
		return result, &Error{Code: "empty_stream", Message: "upstream stream has no source", Retryable: true}
	}
	return result, nil
}

func readStreamBootstrap(ctx context.Context, ch <-chan cliproxyexecutor.StreamChunk) ([]cliproxyexecutor.StreamChunk, bool, error) {
	if ch == nil {
		return nil, true, nil
	}
	sawIncomplete := false
	for {
		var (
			chunk cliproxyexecutor.StreamChunk
			ok    bool
		)
		if ctx != nil {
			// Prefer a chunk that is already available so an upstream error delivered together
			// with a context cancellation is not discarded.
			select {
			case chunk, ok = <-ch:
			default:
				select {
				case <-ctx.Done():
					return nil, false, ctx.Err()
				case chunk, ok = <-ch:
				}
			}
		} else {
			chunk, ok = <-ch
		}
		if !ok {
			return nil, true, nil
		}
		if chunk.Err != nil {
			return nil, false, chunk.Err
		}
		if len(chunk.Payload) == 0 {
			if chunk.Incomplete {
				sawIncomplete = true
			}
			continue
		}
		if sawIncomplete {
			chunk.Incomplete = true
		}
		return []cliproxyexecutor.StreamChunk{chunk}, false, nil
	}
}

// recordCanceledUpstreamCooldown keeps an upstream-confirmed cooldown (an error carrying
// RetryAfter) when the request context was canceled while the executor was returning, for
// example because the downstream connection was closed in response to the same upstream error.
// Errors without RetryAfter, such as plain client cancellations, are not recorded.
func (m *Manager) recordCanceledUpstreamCooldown(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, opts cliproxyexecutor.Options, err error, ephemeral bool, executionSeq uint64) {
	retryAfter := retryAfterFromError(err)
	if m == nil || auth == nil || retryAfter == nil {
		return
	}
	action, okAction := matchRequestScopedErrorAction(auth, err, m.requestScopedErrorConfig(ctx))
	result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: resultErrorFromError(err), Options: opts, RetryAfter: retryAfter, AccessToken: authAccessTokenForRequest(ctx, auth, opts.Headers), CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
	result.CredentialScope = isCredentialScopedError(err)
	applyRequestScopedActionToResult(action, okAction, &result)
	m.recordExecutionResult(context.WithoutCancel(ctx), result, auth, ephemeral)
}

// MERGE-DECISION: keep-both — 合并 fork 的 onComplete slot 释放钩子（自适应调度在流真正结束时释放在途并发槽）
// 与上游的 routeModel/opts/executionSeq/cancelAttempt 拆分。wrapStreamResult 为瘦包装，实现在
// wrapStreamResultWithCancel；末尾 onComplete 变参承载 fork 钩子（fork slot/target 仍在实现里解析）。
func (m *Manager) wrapStreamResult(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, headers http.Header, buffered []cliproxyexecutor.StreamChunk, remaining <-chan cliproxyexecutor.StreamChunk, aliasResult OAuthModelAliasResult, ephemeralResult bool, opts cliproxyexecutor.Options, executionSeq uint64, onComplete ...func()) *cliproxyexecutor.StreamResult {
	return m.wrapStreamResultWithCancel(ctx, auth, provider, resultModel, routeModel, headers, buffered, remaining, aliasResult, ephemeralResult, opts, executionSeq, nil, onComplete...)
}

func (m *Manager) wrapStreamResultWithCancel(ctx context.Context, auth *Auth, provider, resultModel, routeModel string, headers http.Header, buffered []cliproxyexecutor.StreamChunk, remaining <-chan cliproxyexecutor.StreamChunk, aliasResult OAuthModelAliasResult, ephemeralResult bool, opts cliproxyexecutor.Options, executionSeq uint64, cancelAttempt context.CancelFunc, onComplete ...func()) *cliproxyexecutor.StreamResult {
	ctx = WithCodexClientRequest(ctx, isOpenAIImageExecutionOptions(opts) || IsCodexClientRequest(ctx, opts.Headers))
	accessToken := authAccessTokenForRequest(ctx, auth, opts.Headers)
	out := make(chan cliproxyexecutor.StreamChunk)
	slot := warmupExecutionSlotFromContext(ctx)
	target := slot != nil && slot.target
	streamStart := time.Now()
	go func() {
		defer close(out)
		if cancelAttempt != nil {
			defer cancelAttempt()
		}
		// Fork adaptive account scheduling (Phase 2): release the account's in-flight
		// concurrency slot when this forwarding goroutine finishes -- i.e. at true stream
		// completion (all chunks drained, ctx cancelled, an early return, or a panic), so
		// the slot is held for the stream's whole lifetime. onComplete is empty for callers
		// that pass no hook (e.g. unit tests and Home dispatch), making this a no-op there.
		for _, done := range onComplete {
			if done != nil {
				defer done()
			}
		}
		var failed bool
		var sawCompleted bool
		var sawIncomplete bool
		forward := true
		var rewriter *StreamRewriter
		if aliasResult.ForceMapping && strings.TrimSpace(aliasResult.OriginalAlias) != "" {
			rewriter = NewStreamRewriter(StreamRewriteOptions{RewriteModel: aliasResult.OriginalAlias})
		}
		emit := func(chunk cliproxyexecutor.StreamChunk) bool {
			if target && ctx.Err() != nil {
				return false
			}
			if chunk.Err != nil && !failed {
				if ctxErr := ctx.Err(); ctxErr != nil {
					if retryAfterFromError(chunk.Err) != nil {
						m.recordCanceledUpstreamCooldown(ctx, auth, provider, resultModel, routeModel, opts, chunk.Err, ephemeralResult, executionSeq)
						failed = true
						return false
					}
					// 收窄上游 3ad507bf1 的 ctx-cancelled skip（按 prod-first 决策重采纳记账）：
					// 仅当 chunk.Err 本身是纯客户端取消（context.Canceled/DeadlineExceeded）沿上游
					// 冒泡时才跳过 conductor failure 记账，保留 3ad507bf1「纯取消不误记为凭证失败」
					// 初衷（由 TestIssue7720_MidStreamPlainCancelDoesNotRecordFailure 守护）。对已浮现
					// 的真实上游错误（如 502/transient，非 request-scoped）即便撞上客户端取消，仍落入
					// 下方无条件记账，恢复 a8ac0c20 行为（由 aistudio/gemini 的
					// MalformedFunctionCallCancelAfterErrorRecordsConductorFailure 守护）。
					if !isRequestScopedError(chunk.Err) && (errors.Is(chunk.Err, context.Canceled) || errors.Is(chunk.Err, context.DeadlineExceeded)) {
						failed = true
						return false
					}
				}
				failed = true
				entry := logEntryWithRequestID(ctx)
				warnLogUpstreamFailure(ctx, entry, provider, resultModel, auth, time.Since(streamStart), chunk.Err)
				rerr := resultErrorFromError(chunk.Err)
				// MERGE-DECISION: 采上游更完整的 mid-stream 错误 Result 构造（routeModel/opts/accessToken/
				// credentialVersion/epoch/executionSeq + request-scoped action），它已含 fork 的 plan-quota
				// RetryAfter（result.RetryAfter = retryAfterFromError），故 fork 旧简版被其取代。
				action, okAction := matchRequestScopedErrorAction(auth, chunk.Err, m.requestScopedErrorConfig(ctx))
				result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: opts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(chunk.Err)
				result.CredentialScope = isCredentialScopedError(chunk.Err)
				applyRequestScopedActionToResult(action, okAction, &result)
				m.recordExecutionResult(ctx, result, auth, ephemeralResult)
				if okAction && !isRequestTerminatedError(chunk.Err) && !isRequestStopError(chunk.Err) && !isTOSViolationError(chunk.Err) {
					if isRequestScopedStop(action, okAction) {
						chunk.Err = wrapRequestStopError(chunk.Err)
					} else {
						chunk.Err = wrapRequestScopedContinueError(chunk.Err)
					}
				}
			}
			if !forward {
				return false
			}
			if chunk.Err != nil {
				if session := continuitySessionFromContext(ctx); session != nil {
					session.setLastStreamProvider(provider)
				}
				if ctx == nil {
					out <- chunk
					if cancelAttempt != nil {
						cancelAttempt()
					}
					forward = false
					return true
				}
				select {
				case <-ctx.Done():
					forward = false
					return false
				case out <- chunk:
					if cancelAttempt != nil {
						cancelAttempt()
					}
					forward = false
					return true
				}
			}
			if chunk.Incomplete {
				sawIncomplete = true
			}
			if len(chunk.Payload) == 0 {
				return true
			}
			completedChunk, incompleteChunk := streamPayloadCompletionFlags(chunk.Payload)
			if completedChunk {
				sawCompleted = true
			}
			if incompleteChunk {
				sawIncomplete = true
			}
			payload := rewriteForceMappedStreamChunk(rewriter, chunk.Payload)
			if len(payload) == 0 {
				return true
			}
			chunk.Payload = payload
			if ctx == nil {
				out <- chunk
				return true
			}
			select {
			case <-ctx.Done():
				forward = false
				return false
			case out <- chunk:
				return true
			}
		}
		for _, chunk := range buffered {
			// MERGE-DECISION: keep-both — 保 fork 的 target/non-target 分流（target 分支用于自适应调度，
			// 流结束即早返回释放在途槽；下方 `} else { for chunk := range remaining }` 是 non-target 分支），
			// 穿入上游的 cancelAttempt 清理与 prefer-available-chunk（取消时也优先取已就绪的错误块，确保携带
			// RetryAfter 的上游错误仍经 emit→recordCanceledUpstreamCooldown 记录冷却，反烧号）。
			if ok := emit(chunk); !ok || (target && chunk.Err != nil) {
				if cancelAttempt != nil {
					cancelAttempt()
				}
				if !target {
					discardStreamChunks(remaining)
				}
				return
			}
		}
		if target {
			for remaining != nil {
				var chunk cliproxyexecutor.StreamChunk
				var ok bool
				if ctx != nil {
					// Prefer a chunk that is already available so an upstream error delivered
					// together with cancellation can still record its RetryAfter cooldown.
					select {
					case chunk, ok = <-remaining:
					default:
						select {
						case <-ctx.Done():
							if cancelAttempt != nil {
								cancelAttempt()
							}
							return
						case chunk, ok = <-remaining:
						}
					}
				} else {
					chunk, ok = <-remaining
				}
				if !ok {
					remaining = nil
					break
				}
				if !emit(chunk) || chunk.Err != nil {
					if cancelAttempt != nil {
						cancelAttempt()
					}
					return
				}
			}
		} else {
			for remaining != nil {
				var chunk cliproxyexecutor.StreamChunk
				var ok bool
				if ctx != nil {
					// Issue7741：上游停滞期间调用方取消时，裸 `for range remaining` 会永久阻塞在
					// <-remaining，永远走不到 defer close(out)，导致 out 永不关闭。改为 ctx 感知读：
					// 优先取已就绪块（上游错误与取消同时到达时仍经 emit→记账保留 RetryAfter 冷却），
					// 否则在 ctx.Done() 时异步丢弃剩余块并收尾（close(out) 经 defer 触发）。
					select {
					case chunk, ok = <-remaining:
					default:
						select {
						case <-ctx.Done():
							discardStreamChunks(remaining)
							return
						case chunk, ok = <-remaining:
						}
					}
				} else {
					chunk, ok = <-remaining
				}
				if !ok {
					remaining = nil
					break
				}
				if !emit(chunk) {
					if ctx != nil && ctx.Err() != nil {
						// 调用方已取消：异步丢弃剩余块，避免被停滞的上游阻塞收尾。
						discardStreamChunks(remaining)
					} else {
						// a8ac0c20 回归修复（v8 merge）：中途错误停发后，账号在途选择必须 drain
						// 源直到源关闭才 release（由 TestAccountedHomeStreamErrorDrainsUntilSource
						// ClosesBeforeRelease 守护）。#7745 引入的 async discardStreamChunks 会在源关
						// 闭前就关 out，从而提前 release。此处恢复 a8ac0c20 的同步 drain：cancelAttempt
						// （若有）已请上游停流，故该 drain 会随源关闭而结束，不会无限阻塞。
						for range remaining {
						}
					}
					return
				}
			}
		}
		if target && ctx.Err() != nil {
			return
		}
		if forward {
			tail := finishForceMappedStreamChunks(rewriter)
			rewriter = nil
			if len(tail) > 0 {
				tailChunk := cliproxyexecutor.StreamChunk{Payload: tail}
				if !emit(tailChunk) {
					return
				}
			}
		}
		// MERGE-DECISION: keep-both — 采上游更完整的成功 Result（routeModel/CompletedResponse/opts/accessToken/
		// credentialVersion/epoch/executionSeq）与「取消则不记成功」门，并穿入 fork 的 codex 主动配额冷却
		// （流的上游配额头已报耗尽时置 QuotaExceeded + RetryAfter，使调度器在 429 前轮走）。
		if !failed && (ctx == nil || ctx.Err() == nil) {
			result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: true, CompletedResponse: sawCompleted && !sawIncomplete, Options: opts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			// Fork codex proactive quota cooldown: cool the auth down when the
			// stream's upstream quota headers already report exhaustion.
			if retryAfter := quotaRetryAfterFromHeadersNow(provider, headers); retryAfter != nil {
				result.QuotaExceeded = true
				result.RetryAfter = retryAfter
			}
			m.recordExecutionResult(ctx, result, auth, ephemeralResult)
		}
	}()
	return &cliproxyexecutor.StreamResult{Headers: headers, Chunks: out}
}

func streamPayloadCompletionFlags(payload []byte) (completed, incomplete bool) {
	if len(payload) == 0 {
		return false, false
	}
	for _, rawLine := range bytes.Split(payload, []byte("\n")) {
		line := bytes.TrimSpace(rawLine)
		if len(line) == 0 || bytes.HasPrefix(line, []byte(":")) || bytes.HasPrefix(line, []byte("event:")) || bytes.HasPrefix(line, []byte("id:")) || bytes.HasPrefix(line, []byte("retry:")) {
			continue
		}
		data := line
		if bytes.HasPrefix(line, []byte("data:")) {
			data = bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		}
		if bytes.Equal(data, []byte("[DONE]")) {
			continue
		}
		if len(data) < 2 || data[0] != '{' || data[len(data)-1] != '}' {
			continue
		}
		comp, incomp := jsonObjectCompletionFlags(data)
		if comp {
			completed = true
		}
		if incomp {
			incomplete = true
		}
	}
	return completed, incomplete
}

// anthropicStopReasonFlags classifies an Anthropic stop_reason value with the
// same allow/deny semantics for both streaming message_delta events and
// non-streaming message payloads.
func anthropicStopReasonFlags(stopReason string) (completed, incomplete bool) {
	switch strings.ToLower(strings.TrimSpace(stopReason)) {
	case "max_tokens", "stopsequencemaxtokens", "refusal", "model_context_window_exceeded", "pause_turn":
		return false, true
	case "end_turn", "stop_sequence", "tool_use":
		return true, false
	}
	return false, false
}

// geminiCandidatesCompletionFlags inspects a Gemini/Antigravity candidates slice
// and classifies terminal finishReason values as completed or incomplete.
func geminiCandidatesCompletionFlags(candidates []any) (completed, incomplete bool) {
	for _, item := range candidates {
		cand, okCand := item.(map[string]any)
		if !okCand {
			continue
		}
		fr, okFR := cand["finishReason"].(string)
		if !okFR {
			continue
		}
		switch strings.ToUpper(strings.TrimSpace(fr)) {
		case "MAX_TOKENS",
			"SAFETY",
			"RECITATION",
			"OTHER",
			"MALFORMED_FUNCTION_CALL",
			"UNEXPECTED_TOOL_CALL",
			"MALFORMED_RESPONSE",
			"PROHIBITED_CONTENT",
			"BLOCKLIST",
			"SPII",
			"IMAGE_SAFETY",
			"LANGUAGE",
			"NO_IMAGE":
			incomplete = true
		case "STOP":
			completed = true
		}
	}
	return completed, incomplete
}

func jsonObjectCompletionFlags(rawJSON []byte) (completed, incomplete bool) {
	var obj map[string]any
	if err := json.Unmarshal(rawJSON, &obj); err != nil || len(obj) == 0 {
		return false, false
	}
	if obj["error"] != nil {
		return false, true
	}
	eventType, _ := obj["type"].(string)
	eventType = strings.TrimSpace(eventType)
	status, _ := obj["status"].(string)
	status = strings.ToLower(strings.TrimSpace(status))
	respObj, hasRespObj := obj["response"].(map[string]any)
	if hasRespObj {
		if respObj["error"] != nil || respObj["incomplete_details"] != nil {
			incomplete = true
		}
		if respStatus, _ := respObj["status"].(string); strings.TrimSpace(respStatus) != "" {
			status = strings.ToLower(strings.TrimSpace(respStatus))
		}
	}
	switch status {
	case "incomplete", "failed", "cancelled", "canceled":
		return false, true
	}
	switch eventType {
	case "response.incomplete", "response.failed", "response.cancelled", "response.canceled", "error":
		return false, true
	case "response.completed", "response.done", "message_stop":
		if status == "" || status == "completed" {
			return true, incomplete
		}
		return false, true
	case "message_delta":
		if deltaObj, ok := obj["delta"].(map[string]any); ok {
			if sr, okSR := deltaObj["stop_reason"].(string); okSR {
				deltaCompleted, deltaIncomplete := anthropicStopReasonFlags(sr)
				if deltaIncomplete {
					incomplete = true
				}
				if deltaCompleted {
					completed = true
				}
			}
		}
	}
	if choices, ok := obj["choices"].([]any); ok {
		for _, item := range choices {
			choice, okChoice := item.(map[string]any)
			if !okChoice {
				continue
			}
			fr, okFR := choice["finish_reason"].(string)
			if !okFR {
				continue
			}
			switch strings.ToLower(strings.TrimSpace(fr)) {
			case "length", "content_filter":
				incomplete = true
			case "stop", "tool_calls", "function_call", "end_turn":
				completed = true
			}
		}
	}
	if candidates, ok := obj["candidates"].([]any); ok {
		candCompleted, candIncomplete := geminiCandidatesCompletionFlags(candidates)
		if candCompleted {
			completed = true
		}
		if candIncomplete {
			incomplete = true
		}
	}
	if hasRespObj {
		if candidates, ok := respObj["candidates"].([]any); ok {
			candCompleted, candIncomplete := geminiCandidatesCompletionFlags(candidates)
			if candCompleted {
				completed = true
			}
			if candIncomplete {
				incomplete = true
			}
		}
	}
	return completed, incomplete
}

func isCompletedExecutionPayload(payload []byte) bool {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) < 2 || trimmed[0] != '{' || trimmed[len(trimmed)-1] != '}' {
		return false
	}
	var obj map[string]any
	if err := json.Unmarshal(trimmed, &obj); err != nil || len(obj) == 0 {
		return false
	}
	if obj["error"] != nil || obj["incomplete_details"] != nil {
		return false
	}
	comp, incomp := jsonObjectCompletionFlags(trimmed)
	if incomp {
		return false
	}
	if comp {
		return true
	}
	status, _ := obj["status"].(string)
	status = strings.ToLower(strings.TrimSpace(status))
	if respObj, ok := obj["response"].(map[string]any); ok {
		if respObj["error"] != nil || respObj["incomplete_details"] != nil {
			return false
		}
		if respStatus, _ := respObj["status"].(string); strings.TrimSpace(respStatus) != "" {
			status = strings.ToLower(strings.TrimSpace(respStatus))
		}
	}
	switch status {
	case "incomplete", "failed", "cancelled", "canceled", "in_progress", "queued":
		return false
	case "completed":
		return true
	}
	if objType, _ := obj["type"].(string); strings.TrimSpace(objType) == "message" {
		if stopReason, ok := obj["stop_reason"].(string); ok {
			msgCompleted, msgIncomplete := anthropicStopReasonFlags(stopReason)
			if msgIncomplete {
				return false
			}
			if msgCompleted {
				return true
			}
		}
	}
	if output, ok := obj["output"].([]any); ok && len(output) > 0 && status == "" {
		return true
	}
	return false
}

func (m *Manager) executeStreamWithModelPool(ctx context.Context, executor ProviderExecutor, auth *Auth, provider string, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, routeModel, executionModel string, execModels []string, pooled bool, aliasResult OAuthModelAliasResult, routing *apiKeyModelRoutingSnapshot, allowRetry bool, ephemeralResult bool) (*cliproxyexecutor.StreamResult, error) {
	if executor == nil {
		return nil, &Error{Code: "executor_not_found", Message: "executor not registered"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	executor = executorForAuth(executor, auth)
	baseCtx := contextWithRequestedModelAlias(ctx, opts, routeModel)
	var lastErr error
	var upstreamErr error
	didRefreshOnUnauthorized := false
	for idx, execModel := range execModels {
		execCtx := withUpstreamAttemptProvider(m.newUpstreamAttemptContext(baseCtx), provider)
		resultModel := m.stateModelForExecution(auth, routeModel, execModel, pooled)
		execReq := req
		execReq.Model = execModel
		if executionModel != "" {
			execReq.Model = executionModel
		}
		execOpts := opts
		// MERGE-DECISION: keep-both — 合并 fork 的 warmup slot 准入 + pacing + authAllowsClaudeContext 订阅闸，
		// 与上游的 prepareRequestAfterAuth(errIntercept 3 返回) + attempt 生命周期 + executionSeq + mid-stream
		// auth refresh。applyRequestAfterAuthInterceptor 旧名已被 prepareRequestAfterAuth 取代（参照
		// conductor_home_execution.go 示范）。统一到 send() 封装 pacing+warmup+attempt，并把实际执行 context 记为
		// 外层 attemptCtx 供 shared 代码（abandonAttempt/markUpstreamExecutionAttemptFromContext）使用。
		// MERGE-REVIEW: 本函数是双执行流（fork warmup/pacing + 上游 attempt lifecycle）合并，高风险，需 lead 编译+真机复核。
		payload := execOpts.OriginalRequest
		if len(payload) == 0 {
			payload = execReq.Payload
		}
		execOpts.Metadata = ensureCanonicalSessionMetadata(execOpts.Metadata, execOpts.Headers, payload)
		var errIntercept error
		execReq, execOpts, errIntercept = prepareRequestAfterAuth(execCtx, executor, auth, provider, execReq, execOpts, requestedModelAliasFromOptions(execOpts, routeModel))
		if errIntercept != nil {
			if isCredentialTerminatedError(errIntercept) {
				if auth != nil {
					recordRequestRefusedAuth(execCtx, auth.ID)
				}
				if upstreamErr != nil {
					return nil, preferredExecutionAttemptError(lastErr, upstreamErr)
				}
			}
			return nil, errIntercept
		}
		// Fork subscription gate: a Claude context-1M request must only be served by a plan that allows it.
		if !authAllowsClaudeContext(auth, execReq.Model, execOpts) {
			return nil, claudeContextEntitlementError()
		}
		execReq = attachResolvedExecutionModelInfo(routing, execReq, auth, routeModel, execModel, executionModel != "")
		if errCtx := execCtx.Err(); errCtx != nil {
			return nil, errCtx
		}
		// Fork warmup slot admission (adaptive scheduling): admit this execution against the
		// account's warm-up budget, acquiring an in-flight slot. Ephemeral is a no-op.
		var slot *accountExecutionSlot
		target := false
		if !ephemeralResult {
			var admissionErr error
			slot, target, admissionErr = m.admitWarmupExecution(execCtx, auth, routeModel, execOpts)
			if admissionErr != nil {
				if local, ok := admissionErr.(*warmupAdmissionReselect); ok {
					local.previous = lastErr
					warmupSetModelResume(execCtx, auth.ID, execModel)
				}
				return nil, admissionErr
			}
		}
		modelCtx := m.pacingExecutionContext(withWarmupExecutionSlot(execCtx, slot), auth.ID)
		if holder, _ := modelCtx.Value(pacingOwnershipKey{}).(*pacingOwnership); holder != nil {
			holder.stream = true
		}
		entry := logEntryWithRequestID(modelCtx)
		modelCtx = syncMetadataSessionToContext(modelCtx, execOpts.Metadata)
		executionSeq := m.nextExecutionSeq()
		accessToken := authAccessTokenForRequest(modelCtx, auth, execOpts.Headers)
		var activeAuth atomic.Pointer[Auth]
		activeAuth.Store(auth)
		syncActiveAuth := func() {
			if currentAuth := activeAuth.Load(); currentAuth != nil && currentAuth != auth {
				auth = currentAuth
				accessToken = authAccessTokenForRequest(modelCtx, auth, execOpts.Headers)
			}
		}

		var cancelAttempt context.CancelFunc
		var attemptCleaned bool
		startAttempt := func(parent context.Context) context.Context {
			if cancelAttempt != nil {
				cancelAttempt()
			}
			var newCtx context.Context
			newCtx, cancelAttempt = context.WithCancel(parent)
			newCtx = m.withExecutionAuthRefresh(newCtx, executionAuthRefreshOptions{
				ephemeral: ephemeralResult,
				onAuthUpdated: func(updated *Auth) {
					if updated != nil {
						activeAuth.Store(updated.Clone())
					}
				},
			})
			attemptCleaned = false
			return newCtx
		}
		cancelCurrentAttempt := func() {
			if cancelAttempt != nil {
				cancelAttempt()
				cancelAttempt = nil
			}
		}
		abandonAttempt := func(res *cliproxyexecutor.StreamResult) {
			cancelCurrentAttempt()
			if attemptCleaned {
				return
			}
			attemptCleaned = true
			if res != nil && res.Chunks != nil {
				discardStreamChunks(res.Chunks)
			}
		}

		// Fork pacing/warmup finalization: release the slot + pacing call on exit unless the
		// stream forwarding goroutine took ownership (transferred via wrapStreamResult onComplete).
		transferred := false
		defer func() {
			if !transferred {
				m.finishPacingCall(modelCtx)
				cancelCurrentAttempt()
				slot.close(modelCtx)
			}
		}()

		var attemptCtx context.Context
		var preRefreshStreamErr error
		// send() unifies the fork pacing/warmup gates with the upstream attempt lifecycle
		// (per-attempt cancel + auth refresh). attemptCtx is the actual execution context so the
		// shared code's abandonAttempt / markUpstreamExecutionAttemptFromContext read the right one.
		send := func() (*cliproxyexecutor.StreamResult, error) {
			base := startAttempt(modelCtx)
			sendCtx, gateErr := m.pacingSendContext(base, executor, auth, routeModel, execOpts)
			if gateErr != nil {
				attemptCtx = base
				return nil, gateErr
			}
			attemptCtx = sendCtx
			if err := warmupBeforeSend(sendCtx, slot); err != nil {
				return nil, err
			}
			response, errSend := executor.ExecuteStream(sendCtx, auth, execReq, execOpts)
			syncActiveAuth()
			errSend = markUpstreamExecutionAttemptFromContext(sendCtx, errSend)
			return response, pacingExecutionError(errSend)
		}
		// v8: 上游新增的 abandonAttempt 已统一 cancelCurrentAttempt + discardStreamChunks 清理，
		// 替换了 fork 旧的 discard 闭包所有调用点；此处旧闭包已成死代码，删除以保编译。
		startStream := time.Now()
		streamResult, errStream := send()
		durationStream := time.Since(startStream)
		if errStream != nil {
			abandonAttempt(streamResult)
			if errCtx := execCtx.Err(); errCtx != nil {
				m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, errStream, ephemeralResult, executionSeq)
				return nil, errCtx
			}
			// MERGE-DECISION: keep-both — 采上游的 refresh 重试门（!ephemeralResult + tryRefreshAfterUnauthorized
			// 带 execOpts.Headers + preRefreshStreamErr）与 attempt 再推导（execCtx/executionSeq/accessToken），
			// 实际重试经 fork 的 send()（pacing/warmup/attempt）并用 pacingKeepPrevious 保前次错误。
			if allowRetry && !ephemeralResult {
				alreadyTried := didRefreshOnUnauthorized
				refreshed, okRefresh := m.tryRefreshAfterUnauthorized(newUpstreamAttemptContext(execCtx), auth, errStream, alreadyTried, execOpts.Headers)
				if okRefresh {
					preRefreshStreamErr = errStream
					priorErr := errStream
					auth = refreshed
					publishSelectedAuthMetadata(execOpts.Metadata, auth)
					didRefreshOnUnauthorized = true
					execCtx = m.newUpstreamAttemptContext(execCtx)
					execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
					// Issue7734 回归修复（errStream 分支，同 d3abf02ed 的 bootstrap 分支同构）：retry 的 send()
					// 经 startAttempt(modelCtx) 复用 modelCtx 携带的 upstream attempt tracker（共享指针）。pre-refresh
					// 的 MarkUpstreamAttempt 已把该 tracker 标记，若不为 post-refresh 重置，post-refresh 的本地失败/
					// 空流会被 markUpstreamExecutionAttemptFromContext 误判为"已达上游"，从而不回退到 pre-refresh 的
					// errStream（丢失真实上游失败与 X-Trace-Id 等可观测性 headers）。上面对 execCtx 的重置不生效
					// （send 读 modelCtx），故这里给 modelCtx 也装一个全新 tracker。
					modelCtx = m.newUpstreamAttemptContext(modelCtx)
					executionSeq = m.nextExecutionSeq()
					accessToken = authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
					activeAuth.Store(auth)
					startRetry := time.Now()
					streamResult, errStream = send()
					errStream = pacingKeepPrevious(errStream, priorErr)
					durationRetry := time.Since(startRetry)
					if errStream != nil {
						abandonAttempt(streamResult)
						warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, durationRetry, errStream)
						if errCtx := execCtx.Err(); errCtx != nil {
							m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, errStream, ephemeralResult, executionSeq)
							return nil, errCtx
						}
					}
				} else {
					warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, durationStream, errStream)
				}
			} else {
				warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, durationStream, errStream)
			}
		}
		// MERGE-DECISION: keep-both — fork 的 pacingLocalError（warmup reselect 返回本地错误）+ empty_stream 兜底，
		// 与上游的 claudeOAuthRequestCancellation（非 ephemeral 时识别 Claude OAuth 取消）。
		if local, rejected := pacingLocalError(errStream); rejected {
			var reselect *warmupAdmissionReselect
			if errors.As(local, &reselect) {
				reselect.previous = lastErr
				warmupSetModelResume(execCtx, auth.ID, execModel)
			}
			return nil, local
		}
		if !ephemeralResult {
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, errStream); errCancel != nil {
				abandonAttempt(streamResult)
				return nil, errCancel
			}
		}
		if errStream == nil && (streamResult == nil || streamResult.Chunks == nil) {
			errStream = &Error{Code: "empty_stream", Message: "upstream stream has no source", Retryable: true}
		}
		streamResult, errStream = validateStreamResult(streamResult, errStream)
		errStream = markUpstreamExecutionAttemptFromContext(attemptCtx, errStream)
		if errStream != nil {
			abandonAttempt(streamResult)
			rerr := resultErrorFromError(errStream)
			action, okAction := matchRequestScopedErrorAction(auth, errStream, m.requestScopedErrorConfig(execCtx))
			result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			result.RetryAfter = retryAfterFromError(errStream)
			// MERGE-DECISION: keep-both — 采上游完整的 request-scoped 错误处理（credentialScope / action /
			// annotateTrustedRetryAfterByHint / preferred upstream error / 各终止判定），但 recordExecutionResult
			// 用 fork 的 modelCtx（携带 warmup slot，MarkResult 据此记 warm-up 预算），并保 fork 的 slot.close +
			// target attempt 释放（自适应调度清理）。最终终止判定用上游更全的三条件。
			if isCredentialScopedError(errStream) {
				result.CredentialScope = true
			}
			applyRequestScopedActionToResult(action, okAction, &result)
			m.recordExecutionResult(modelCtx, result, auth, ephemeralResult)
			if target {
				cancelCurrentAttempt()
			}
			slot.close(modelCtx)
			errStream = annotateTrustedRetryAfterByHint(errStream)
			if okAction && !isRequestStopError(errStream) && !isTOSViolationError(errStream) && !isRequestScopedStop(action, okAction) {
				errStream = wrapRequestScopedContinueError(errStream)
			}
			if hasUpstreamExecutionAttempt(errStream) {
				syncPreferredUpstreamError(&upstreamErr, errStream)
			} else if preRefreshStreamErr != nil {
				syncPreferredUpstreamError(&upstreamErr, preRefreshStreamErr)
			}
			if isRequestStopError(errStream) {
				return nil, errStream
			}
			if isTOSViolationError(errStream) {
				if isRequestScopedStop(action, okAction) {
					return nil, wrapRequestStopError(errStream)
				}
				return nil, errStream
			}
			if okAction {
				if isRequestScopedStop(action, okAction) {
					return nil, wrapRequestStopError(errStream)
				}
				if isRequestTerminatedError(errStream) {
					return nil, errStream
				}
				lastErr = errStream
				if result.CredentialScope {
					return nil, preferredExecutionAttemptError(errStream, upstreamErr)
				}
				continue
			}
			if isTerminalRequestStopError(errStream) || isRequestInvalidError(errStream) || cliproxyexecutor.IsUpstreamWebsocketTurnError(errStream) {
				return nil, errStream
			}
			lastErr = errStream
			if result.CredentialScope {
				return nil, preferredExecutionAttemptError(errStream, upstreamErr)
			}
			continue
		}

		var preRefreshBootstrapErr error
		var preRefreshBootstrapHeaders http.Header
		buffered, closed, bootstrapErr := readStreamBootstrap(attemptCtx, streamResult.Chunks)
		bootstrapErr = markUpstreamExecutionAttemptFromContext(attemptCtx, bootstrapErr)
		if bootstrapErr != nil {
			// MERGE-DECISION: keep-both — bootstrap 失败也采上游结构（abandonAttempt + recordCanceledUpstreamCooldown
			// + !ephemeralResult + tryRefreshAfterUnauthorized 带 Headers + preRefreshBootstrapErr/Headers）。
			abandonAttempt(streamResult)
			if errCtx := execCtx.Err(); errCtx != nil {
				m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, bootstrapErr, ephemeralResult, executionSeq)
				return nil, errCtx
			}
			if allowRetry && !ephemeralResult {
				alreadyTried := didRefreshOnUnauthorized
				refreshed, okRefresh := m.tryRefreshAfterUnauthorized(newUpstreamAttemptContext(execCtx), auth, bootstrapErr, alreadyTried, execOpts.Headers)
				if okRefresh {
					preRefreshBootstrapErr = bootstrapErr
					preRefreshBootstrapHeaders = streamResult.Headers
					auth = refreshed
					publishSelectedAuthMetadata(execOpts.Metadata, auth)
					didRefreshOnUnauthorized = true
					// MERGE-DECISION: keep-both — 上游 attempt 再推导（execCtx/executionSeq/accessToken）+ fork send()
					// （pacing/warmup/attempt）+ pacingKeepPrevious + empty_stream 兜底 + validateStreamResult。
					execCtx = m.newUpstreamAttemptContext(execCtx)
					execCtx = syncMetadataSessionToContext(execCtx, execOpts.Metadata)
					// Issue7734 回归修复：send() 经 startAttempt(modelCtx) 复用 modelCtx 携带的 upstream
					// attempt tracker（共享指针）。pre-refresh 的 MarkUpstreamAttempt 已把该 tracker 标记，
					// 若不为 post-refresh 重置，post-refresh 的本地失败/空流会被 markUpstreamExecutionAttemptFromContext
					// 误判为"已达上游"，从而不回退到 pre-refresh bootstrap 的 headers（X-Trace-Id）。上面对 execCtx
					// 的重置不生效（send 读 modelCtx），故这里给 modelCtx 也装一个全新 tracker：只有 post-refresh
					// 真正 MarkUpstreamAttempt 才标记，本地失败则按 preRefreshBootstrapErr/Headers 回退。
					modelCtx = m.newUpstreamAttemptContext(modelCtx)
					executionSeq = m.nextExecutionSeq()
					accessToken = authAccessTokenForRequest(execCtx, auth, execOpts.Headers)
					activeAuth.Store(auth)
					startRetry := time.Now()
					retryStream, retryErr := send()
					retryErr = pacingKeepPrevious(retryErr, bootstrapErr)
					retryStream, retryErr = validateStreamResult(retryStream, retryErr)
					retryErr = markUpstreamExecutionAttemptFromContext(attemptCtx, retryErr)
					if retryErr == nil && (retryStream == nil || retryStream.Chunks == nil) {
						retryErr = &Error{Code: "empty_stream", Message: "upstream retry stream has no source", Retryable: true}
					}
					if retryErr != nil {
						abandonAttempt(retryStream)
						if errCtx := execCtx.Err(); errCtx != nil {
							m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, retryErr, ephemeralResult, executionSeq)
							return nil, errCtx
						}
						bootstrapErr = retryErr
						warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startRetry), bootstrapErr)
						streamResult = &cliproxyexecutor.StreamResult{}
					} else {
						streamResult = retryStream
						buffered, closed, bootstrapErr = readStreamBootstrap(attemptCtx, streamResult.Chunks)
						bootstrapErr = markUpstreamExecutionAttemptFromContext(attemptCtx, bootstrapErr)
						if bootstrapErr != nil {
							abandonAttempt(streamResult)
						}
						if errCtx := execCtx.Err(); errCtx != nil {
							m.recordCanceledUpstreamCooldown(execCtx, auth, provider, resultModel, routeModel, execOpts, bootstrapErr, ephemeralResult, executionSeq)
							abandonAttempt(streamResult)
							return nil, errCtx
						}
						if bootstrapErr != nil {
							warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startRetry), bootstrapErr)
						}
					}
				} else {
					warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startStream), bootstrapErr)
				}
			} else {
				warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startStream), bootstrapErr)
			}
		}
		if !ephemeralResult {
			if errCancel := claudeOAuthRequestCancellation(execCtx, auth, bootstrapErr); errCancel != nil {
				abandonAttempt(streamResult)
				return nil, errCancel
			}
		}
		if bootstrapErr != nil {
			abandonAttempt(streamResult)
			if !hasUpstreamExecutionAttempt(bootstrapErr) {
				if preRefreshBootstrapErr != nil {
					syncPreferredUpstreamError(&upstreamErr, newStreamBootstrapError(preRefreshBootstrapErr, preRefreshBootstrapHeaders))
				} else if preRefreshStreamErr != nil {
					syncPreferredUpstreamError(&upstreamErr, preRefreshStreamErr)
				}
			}
			action, okAction := matchRequestScopedErrorAction(auth, bootstrapErr, m.requestScopedErrorConfig(execCtx))
			if okAction {
				rerr := resultErrorFromError(bootstrapErr)
				result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(bootstrapErr)
				// MERGE-DECISION: keep-both — 上游完整 request-scoped stream-header 处理 + fork
				// recordExecutionResult(modelCtx 保 warmup slot)/slot.close/target 释放。
				if isCredentialScopedError(bootstrapErr) {
					result.CredentialScope = true
				}
				applyRequestScopedActionToResult(action, okAction, &result)
				m.recordExecutionResult(modelCtx, result, auth, ephemeralResult)
				if target {
					cancelCurrentAttempt()
				}
				slot.close(modelCtx)
				bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
				if isRequestStopError(bootstrapErr) {
					headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
					syncPreferredUpstreamError(&upstreamErr, headerErr)
					return nil, headerErr
				}
				if isTOSViolationError(bootstrapErr) {
					headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
					syncPreferredUpstreamError(&upstreamErr, headerErr)
					if isRequestScopedStop(action, okAction) {
						return nil, wrapRequestStopError(headerErr)
					}
					return nil, headerErr
				}
				if isRequestScopedStop(action, okAction) {
					headerErr := newStreamHeaderError(bootstrapErr, streamResult.Headers)
					syncPreferredUpstreamError(&upstreamErr, headerErr)
					return nil, wrapRequestStopError(headerErr)
				}
				bootstrapErr = wrapRequestScopedContinueError(bootstrapErr)
				bootstrapErr = newStreamBootstrapError(bootstrapErr, streamResult.Headers)
				syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
				if isRequestTerminatedError(bootstrapErr) {
					return nil, bootstrapErr
				}
				lastErr = bootstrapErr
				if result.CredentialScope {
					currentErr := bootstrapErr
					return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
				}
				continue
			}
			if isTerminalRequestStopError(bootstrapErr) || isTOSViolationError(bootstrapErr) || isRequestInvalidError(bootstrapErr) || cliproxyexecutor.IsUpstreamWebsocketTurnError(bootstrapErr) {
				rerr := resultErrorFromError(bootstrapErr)
				result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(bootstrapErr)
				if isCredentialScopedError(bootstrapErr) {
					result.CredentialScope = true
				}
				m.recordExecutionResult(execCtx, result, auth, ephemeralResult)
				bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
				syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
				return nil, newStreamHeaderError(bootstrapErr, streamResult.Headers)
			}
			if idx < len(execModels)-1 {
				rerr := resultErrorFromError(bootstrapErr)
				result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
				result.RetryAfter = retryAfterFromError(bootstrapErr)
				// MERGE-DECISION: keep-both — 上游 request-scoped 处理 + fork recordExecutionResult(modelCtx)/slot.close/target。
				if isCredentialScopedError(bootstrapErr) {
					result.CredentialScope = true
				}
				m.recordExecutionResult(modelCtx, result, auth, ephemeralResult)
				if target {
					cancelCurrentAttempt()
				}
				slot.close(modelCtx)
				bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
				bootstrapErr = newStreamBootstrapError(bootstrapErr, streamResult.Headers)
				syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
				lastErr = bootstrapErr
				if result.CredentialScope {
					currentErr := bootstrapErr
					return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
				}
				continue
			}
			rerr := resultErrorFromError(bootstrapErr)
			result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: rerr, Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			result.RetryAfter = retryAfterFromError(bootstrapErr)
			// MERGE-DECISION: keep-both — 末模型 bootstrap 失败：上游 request-scoped 处理 + fork
			// recordExecutionResult(modelCtx 保 warmup slot)/slot.close/target。
			if isCredentialScopedError(bootstrapErr) {
				result.CredentialScope = true
			}
			m.recordExecutionResult(modelCtx, result, auth, ephemeralResult)
			if target {
				cancelCurrentAttempt()
			}
			slot.close(modelCtx)
			bootstrapErr = annotateTrustedRetryAfterByHint(bootstrapErr)
			bootstrapErr = newStreamBootstrapError(bootstrapErr, streamResult.Headers)
			syncPreferredUpstreamError(&upstreamErr, bootstrapErr)
			currentErr := bootstrapErr
			return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
		}

		// MERGE-DECISION: keep-both — 采上游更完整的空流处理（closed || 无 buffered：attempt 清理 +
		// preRefresh 优选错误 + warnLog），recordExecutionResult 用 fork modelCtx（保 warmup slot）并 slot.close。
		if closed || len(buffered) == 0 {
			cancelCurrentAttempt()
			if !closed && !attemptCleaned {
				attemptCleaned = true
				discardStreamChunks(streamResult.Chunks)
			}
			emptyErr := markUpstreamExecutionAttemptFromContext(attemptCtx, &Error{Code: "empty_stream", Message: "upstream stream closed before first payload", Retryable: true})
			currentErr := newStreamBootstrapError(emptyErr, streamResult.Headers)
			if hasUpstreamExecutionAttempt(emptyErr) {
				syncPreferredUpstreamError(&upstreamErr, currentErr)
			} else if preRefreshBootstrapErr != nil {
				syncPreferredUpstreamError(&upstreamErr, newStreamBootstrapError(preRefreshBootstrapErr, preRefreshBootstrapHeaders))
			} else if preRefreshStreamErr != nil {
				syncPreferredUpstreamError(&upstreamErr, preRefreshStreamErr)
			}
			warnLogUpstreamFailure(execCtx, entry, provider, execModel, auth, time.Since(startStream), emptyErr)
			result := Result{AuthID: auth.ID, Provider: provider, Model: resultModel, RouteModel: routeModel, Success: false, Error: resultErrorFromError(emptyErr), Options: execOpts, AccessToken: accessToken, CredentialVersion: auth.CredentialVersion, RegistrationEpoch: auth.RegistrationEpoch, ExecutionSeq: executionSeq}
			m.recordExecutionResult(modelCtx, result, auth, ephemeralResult)
			slot.close(modelCtx)
			if idx < len(execModels)-1 {
				lastErr = emptyErr
				continue
			}
			return nil, preferredExecutionAttemptError(currentErr, upstreamErr)
		}

		// MERGE-DECISION: keep-both — 把流所有权交给 wrapper：采上游的 attemptAliasResult + handoffCancel（取消
		// 权移交 wrapper）+ routeModel/opts/executionSeq，并保 fork 的 warmup slot 分流（ephemeral / target 转移
		// 在途槽 / legacy post-bootstrap 记账）经 onComplete 变参释放 slot+pacing（cancelAttempt 已 handoff，
		// onComplete 不再重复调用它）。
		remaining := streamResult.Chunks
		if closed {
			closedCh := make(chan cliproxyexecutor.StreamChunk)
			close(closedCh)
			remaining = closedCh
		}
		attemptAliasResult := resolveAttemptAliasResult(routing, auth, routeModel, execModel, aliasResult)
		handoffCancel := cancelAttempt
		cancelAttempt = nil
		if ephemeralResult {
			return m.wrapStreamResultWithCancel(execCtx, auth.Clone(), provider, resultModel, routeModel, streamResult.Headers, buffered, remaining, attemptAliasResult, ephemeralResult, execOpts, executionSeq, handoffCancel), nil
		}
		if target {
			transferred = true
			return m.wrapStreamResultWithCancel(modelCtx, auth.Clone(), provider, resultModel, routeModel, streamResult.Headers, buffered, remaining, attemptAliasResult, false, execOpts, executionSeq, handoffCancel, func() {
				slot.close(modelCtx)
				m.finishPacingCall(modelCtx)
			}), nil
		}
		legacySlot, _ := m.beginAccountExecution(auth)
		transferred = true
		return m.wrapStreamResultWithCancel(modelCtx, auth.Clone(), provider, resultModel, routeModel, streamResult.Headers, buffered, remaining, attemptAliasResult, ephemeralResult, execOpts, executionSeq, handoffCancel, func() { legacySlot.release(); m.finishPacingCall(modelCtx) }), nil
	}
	if lastErr == nil {
		lastErr = &Error{Code: "auth_not_found", Message: "no upstream model available"}
	}
	return nil, preferredExecutionAttemptError(lastErr, upstreamErr)
}
