package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func (e *CodexWebsocketsExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (resp cliproxyexecutor.Response, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	if opts.Alt == "responses/compact" {
		return e.CodexExecutor.executeCompact(ctx, auth, req, opts)
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	fastEnabled := codexFastEnabled(auth, baseModel)
	isCompat, errExpand := e.expandCodexResponsesCompaction(auth, &req, &opts, baseModel)
	if errExpand != nil {
		return resp, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
	}
	if e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		return e.CodexExecutor.executeCodexResponsesCompaction(ctx, auth, req, opts)
	}
	if errPrev := rejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return resp, errPrev
	}
	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return resp, errSIWC
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	if baseURL == "" {
		if useSIWC {
			baseURL = defaultOpenAISIWCBaseURL
		} else {
			baseURL = "https://chatgpt.com/backend-api/codex"
		}
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	reporter.SetWebsocketTelemetry()
	httpFallbackAllowed, httpFallbackStarted, receivedMainResponse := false, false, false
	wsBudget, wsMessageBytes, wsPhase := codexFastWebsocketMessageBytes(), 0, "prepare"
	defer func() {
		if !httpFallbackStarted {
			reporter.TrackFailure(ctx, &err)
		}
	}()
	// Connection cleanup/unlock executes before HTTP; only HTTP owns its outcome.
	defer func() {
		if httpFallbackAllowed && !receivedMainResponse && ctx.Err() == nil && isCodexWebsocketMessageTooBig(err) {
			httpFallbackStarted = true
			logCodexFastTransport(ctx, wsPhase, "http_upstream_1009", wsMessageBytes, wsBudget)
			resp, err = e.httpFallbackExecutor().Execute(ctx, auth, req, opts)
			err = scopedCodexHTTPFallbackError(err)
		}
	}()

	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	nativeRequest := helps.IsNativeCodexRequest(req.Payload, opts)
	to := sdktranslator.FromString("codex")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, body, updatesChanged, err := translateCodexRequestPairWithUpdateIntentContext(ctx, from, to, targetModel, originalPayload, req.Payload, false, isCompat)
	if err != nil {
		return resp, err
	}
	originalTranslated = helps.SetStringIfDifferent(originalTranslated, "model", baseModel)
	doc := ojson.NewDoc(body)
	if shouldPreserveFullCodexOpenAIInclude(ctx, auth, baseURL, opts.Headers) {
		originalTranslated = helps.PreserveCodexOpenAIResponsesInclude(originalTranslated, originalPayload, from)
		helps.PreserveCodexOpenAIResponsesIncludeDoc(doc, req.Payload, from)
	}
	normalizeCodexOutputBudgetDoc(doc)
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)

	if err = helps.ApplyRequestThinkingDoc(doc, req, opts, from.String(), to.String(), e.Identifier(), updatesChanged); err != nil {
		return resp, err
	}

	instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
	hasExplicitInstructions := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, "codex-websockets", baseModel, to.String(), "", originalTranslated, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	helps.SetBoolIfDifferentDoc(doc, "stream", true)
	_ = doc.Delete("prompt_cache_retention")
	_ = doc.Delete("safety_identifier")
	ensureWebSearchToolForHistoryDoc(doc, opts.Headers)
	if !useSIWC {
		normalizeCodexInstructionsDoc(doc, nativeRequest)
		if e.cfg == nil || e.cfg.DisableImageGeneration == config.DisableImageGenerationOff {
			checkModel := req.Model
			if strings.TrimSpace(checkModel) == "" {
				checkModel = baseModel
			}
			ensureImageGenerationToolDoc(doc, checkModel, auth, opts.Headers)
			if !codexAuthUsesAPIKey(auth) {
				normalizeCodexImageGenerationToolsDoc(doc)
			}
		}
	}
	normalizeCodexWebsocketParallelToolCallsDoc(doc, opts.Headers)
	helps.NormalizeCodexToolSchemasDoc(doc)
	multiAgentV2Conflict := helps.HasCodexMultiAgentV2NamespaceConflictDoc(doc)
	optimizeMultiAgentV2 := helps.OptimizeCodexMultiAgentV2RequestForAuthDoc(doc, ctx, opts.Headers, e.cfg, auth, isCompat)
	replayScope, _, errReplay := applyCodexReasoningReplayCacheRequiredDoc(ctx, from, req, opts, doc)
	if errReplay != nil {
		return resp, errReplay
	}
	sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLDoc(ctx, "codex websockets executor", doc, isCompat, targetModel, baseURL)

	httpURL := strings.TrimSuffix(baseURL, "/") + "/responses"
	wsURL, err := buildCodexResponsesWebsocketURL(httpURL)
	if err != nil {
		return resp, err
	}

	wsHeaders, _, errPromptCache := applyCodexPromptCacheHeadersWithContextDoc(ctx, from, req, auth, doc, opts.Headers)
	if errPromptCache != nil {
		return resp, errPromptCache
	}
	helps.SanitizeCodexInputItemIDsDoc(doc)
	if useSIWC {
		applyCodexSIWCWebsocketBodyRulesDoc(doc, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
	}
	// Fork anti-corr: derive the confused identity + fast service_tier body from the
	// current doc bytes (which already carry upstream's doc mutations). upstreamBody
	// drives the fast prewarm/main turn and the HTTP-fallback size gate; identityState
	// feeds the header + response rewriters below.
	// MERGE-REVIEW: upstreamBody is derived here BEFORE prepareSessionInstructions /
	// FinalizePayloadDoc, so it lacks session-instruction finalization. The non-fast send
	// no longer frames this pre-policy body: it builds a post-policy outboundBody from the
	// finalized body further down (service_tier downgrade + identity normalization),
	// closing the ban-surface leak (see TestCodexAutoExecutorWebsocketsWithoutFast). The
	// fast path (buildCodexWebsocketFastMainBody) still reads this upstreamBody; its
	// session-instruction coverage is a separate open item, out of scope for this change.
	upstreamBody, identityState := applyCodexIdentityConfuseBody(e.cfg, auth, originalPayloadSource, doc.Bytes())
	upstreamBody = applyCodexServiceTierPolicy(upstreamBody, auth, baseModel)
	reporter.SetCodexFastContext(originalPayloadSource, upstreamBody, fastEnabled)
	httpFallbackAllowed = codexHTTPFallbackAllowed(ctx, req, opts, upstreamBody)
	if httpFallbackAllowed {
		mainBody := buildCodexWebsocketRequestBody(upstreamBody)
		if fastEnabled {
			mainBody = buildCodexWebsocketFastMainBody(upstreamBody, "")
			if prewarmBody := buildCodexWebsocketPrewarmBody(upstreamBody); len(prewarmBody) > len(mainBody) {
				mainBody = prewarmBody
			}
		}
		if codexFastWebsocketSizeGate(ctx, mainBody, wsBudget, "prepare") {
			httpFallbackStarted = true
			return e.httpFallbackExecutor().Execute(ctx, auth, req, opts)
		}
	}
	executionSessionID := executionSessionIDFromOptions(opts)
	if executionSessionID == "" && fastEnabled {
		// Codex fast needs a session to reuse the warm upstream connection across
		// turns and to run the prewarm -> main turn link on one connection. Plain HTTP
		// downstream carries no execution_session_id, so fall back to a stable
		// per-conversation id. Scoped to the fast path only.
		executionSessionID = codexFastSessionFallbackID(opts, req)
	}
	var sess *codexWebsocketSession
	isEphemeralSession := false
	var lease *codexWebsocketSessionLease
	unlockSession := func() {
		if lease != nil {
			lease.release()
		}
	}
	// A persistent fast/session request takes a session lease (the fork model). When the base
	// session is busy an eligible fast request gets its own extra session, and lease.release()
	// closes that extra session and removes it from the store. The earlier getOrCreateSession +
	// reqMu path indexed a session under a bare sessionID key and only unlocked reqMu on release,
	// so a concurrent/fault turn leaked its session in the store (extra=0 but sessions=2).
	if executionSessionID != "" {
		var errLease error
		lease, errLease = e.acquireSessionLease(ctx, executionSessionID, auth, wsURL, codexFastIndependentRequest(ctx, req, opts, upstreamBody, fastEnabled))
		if errLease != nil {
			return resp, errLease
		}
		if lease != nil {
			sess = lease.session
		}
		defer unlockSession()
	}
	if sess == nil {
		isEphemeralSession = true
		sess = newEphemeralCodexWebsocketSession()
	}

	sessionInstructions, errSession := e.prepareSessionInstructions(ctx, doc, auth, req, opts, sess, wsURL, useSIWC)
	if errSession != nil {
		return resp, errSession
	}
	helps.FinalizePayloadDoc(ctx, doc)
	body = doc.Bytes()
	if errMarker := helps.ValidateCodexSessionInstructionMarker(body, from); errMarker != nil {
		return resp, errMarker
	}
	if errFinal := sessionInstructions.CheckFinal(body); errFinal != nil {
		return resp, errFinal
	}
	upstreamModel := strings.TrimSpace(doc.Get("model").String())
	if upstreamModel != "" && upstreamModel != baseModel {
		reporter.SetUpstreamModel(upstreamModel)
	}
	reporter.SetTranslatedReasoningEffort(body, to.String())
	// fork(anticorr ban-surface): the non-fast outbound frame and routing hint must carry
	// the post-policy body — service_tier downgraded (non-fast priority/fast -> default) and
	// installation_id normalized — matching the fast path's upstreamBody, the HTTP executor,
	// and the a8ac0c20 baseline. Sending the pre-policy body here leaked the client priority
	// tier and the raw installation_id to upstream for non-fast accounts (fingerprint/ban
	// surface + premium-credit theft). body is already past session instructions and
	// FinalizePayloadDoc (whose user override rules can re-set service_tier), so the
	// service-tier policy is applied last. applyCodexIdentityConfuseBody is deterministic
	// (seeded by auth.ID + the original payload), so the frame's normalized identifiers match
	// the identityState used for the outbound headers and the response rewrite below.
	// SIWC (Sign-In-With-ChatGPT) uses the caller's own ChatGPT credentials, so the CPA
	// account policy does not apply; keep its pre-policy body (prior SIWC behavior).
	outboundBody := body
	if !useSIWC {
		outboundBody, _ = applyCodexIdentityConfuseBody(e.cfg, auth, originalPayloadSource, body)
		outboundBody = applyCodexServiceTierPolicy(outboundBody, auth, baseModel)
	}
	wsHeaders = applyCodexWebsocketHeaders(ctx, wsHeaders, auth, apiKey, e.cfg, nativeRequest, opts.Headers)
	applyCodexRoutingHint(ctx, wsHeaders, auth, upstreamModel, outboundBody, opts.Headers)
	applyModelHeaderOverrides(wsHeaders, upstreamModel)
	// codex 版本高水位持久化（真实 serving 路径：WS Execute 出站）。applyCodexWebsocketHeaders
	// 内部的 ResolveCodexClientProfile 已解析出本次 CLI 高水位画像；这里透出给 auth manager
	// 做"仅单调抬升才写盘"，与 HTTP serving 路径对称。ctx 携带 gin headers。
	e.persistCodexDeviceHighWater(ctx, auth)
	// Fork anti-corr: apply the identity-confuse header rewrite after all other header
	// mutations so the confused turn/session identifiers are not overwritten.
	applyCodexIdentityConfuseHeaders(wsHeaders, &identityState)
	if errValidate := helps.ValidateCodexHostedImageGenerationDoc(doc, wsHeaders, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
		return resp, errValidate
	}

	var authID, authLabel, authType, authValue string
	if auth != nil {
		authID = auth.ID
		authLabel = auth.Label
		authType, authValue = auth.AccountInfo()
	}

	wsReqBody := frameCodexWebsocketRequestBody(outboundBody)
	wsReqLog := helps.UpstreamRequestLog{
		URL:       wsURL,
		Method:    "WEBSOCKET",
		Headers:   wsHeaders.Clone(),
		Body:      sessionInstructions.LogBody(wsReqBody),
		Provider:  e.Identifier(),
		AuthID:    authID,
		AuthLabel: authLabel,
		AuthType:  authType,
		AuthValue: authValue,
	}
	helps.RecordAPIWebsocketRequest(ctx, e.cfg, wsReqLog)

	var conn *websocket.Conn
	var closer *websocketConnectionCloser
	var respHS *http.Response
	var errDial error
	dialCtx := ctx
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) || sessionInstructions.ConnectionBound() {
		conn, closer = existingWebsocketSessionConn(sess, authID, wsURL, executionProxyURL(ctx, sess.effectiveConfig(authID, e.cfg), auth), useSIWC)
		if conn == nil {
			if errConn := sessionInstructions.OnConnection(nil); errConn != nil {
				return resp, errConn
			}
			return resp, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
	} else {
		dialCtx = cliproxyexecutor.WithUpstreamAttemptTracker(ctx)
		conn, closer, respHS, errDial = e.ensureUpstreamConnWithSIWC(dialCtx, auth, sess, authID, wsURL, wsHeaders, useSIWC)
	}
	if errDial != nil {
		bodyErr := recordWebsocketDialFailure(ctx, e.cfg, wsReqLog, respHS, errDial)
		if respHS != nil && respHS.StatusCode == http.StatusUpgradeRequired {
			if opts.ExecutionLifecycle == nil && !cliproxyexecutor.DownstreamWebsocket(ctx) {
				// Release the (possibly extra) lease before HTTP recovery so the fallback does
				// not run while this request still holds a temporary session in the store.
				unlockSession()
				return e.CodexExecutor.Execute(ctx, auth, req, opts)
			}
			if cliproxyexecutor.UpstreamAttempted(dialCtx) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
			}
			return resp, statusErr{code: respHS.StatusCode, msg: string(bodyErr)}
		}
		if cliproxyexecutor.UpstreamAttempted(dialCtx) {
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
		}
		if respHS != nil && respHS.StatusCode > 0 {
			return resp, newCodexStatusErrWithHeadersAndCooling(respHS.StatusCode, respHS.Header, bodyErr, e.modelLevelCooling())
		}
		return resp, errDial
	}
	if errConn := sessionInstructions.OnConnection(conn); errConn != nil {
		return resp, errConn
	}
	if errBind := sess.bindExecutionLifecycle(opts, conn, closer, req.Model); errBind != nil {
		closeWebsocketAfterBindFailure(sess, conn, closer)
		unlockSession()
		return resp, errBind
	}
	recordAPIWebsocketHandshake(ctx, e.cfg, respHS)
	reporter.StartResponseTTFT()
	if isEphemeralSession {
		defer func() {
			reason := "completed"
			if err != nil {
				reason = "error"
			}
			closeCodexWebsocketSession(sess, reason)
		}()
	}

	mainResponseCompleted := false
	var readCh chan codexWebsocketRead
	if sess != nil {
		readCh = sess.activate(conn)
		defer func() {
			// An unread main response can outlive cancellation. Do not let the
			// next fast prewarm consume its tail as its own completion.
			if fastEnabled && !mainResponseCompleted {
				e.invalidateUpstreamConn(sess, conn, "fast_turn_incomplete", err)
			}
			sess.clearActive(conn, readCh)
		}()
	}
	restoreMultiAgentV2 := !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(conn))

	if httpFallbackAllowed {
		recoveryCloser := closer
		stopCancel := context.AfterFunc(ctx, func() { _ = recoveryCloser.Close() })
		defer stopCancel()
	}
	// Preserve the preferred Fast WS prewarm/turn link for eligible small requests.
	if fastEnabled {
		wsPhase, wsMessageBytes = "prewarm", len(buildCodexWebsocketPrewarmBody(upstreamBody))
		prewarmID, errPrewarm := e.runCodexFastPrewarm(ctx, sess, conn, readCh, upstreamBody, identityState)
		if errPrewarm != nil {
			if ctx.Err() != nil {
				errPrewarm = ctx.Err()
			}
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "fast_prewarm_error", errPrewarm)
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "fast_prewarm", errPrewarm)
			return resp, errPrewarm
		}
		wsReqBody = buildCodexWebsocketFastMainBody(upstreamBody, prewarmID)
		if httpFallbackAllowed && codexFastWebsocketSizeGate(ctx, wsReqBody, wsBudget, "main") {
			httpFallbackStarted = true
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "http_size_gate", nil)
				sess.clearActive(conn, readCh)
			} else {
				_ = closer.Close()
			}
			unlockSession()
			return e.httpFallbackExecutor().Execute(ctx, auth, req, opts)
		}
		helps.RecordAPIWebsocketRequest(ctx, e.cfg, helps.UpstreamRequestLog{
			URL:       wsURL,
			Method:    "WEBSOCKET",
			Headers:   wsHeaders.Clone(),
			Body:      wsReqBody,
			Provider:  e.Identifier(),
			AuthID:    authID,
			AuthLabel: authLabel,
			AuthType:  authType,
			AuthValue: authValue,
		})
	}

	wsPhase, wsMessageBytes = "main", len(wsReqBody)
	sessionReceipt := sess.sessionInstructions.Sent(conn, sessionInstructions)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if errSend := writeCodexWebsocketMessage(sess, conn, wsReqBody); errSend != nil {
		errSend = mapCodexWebsocketWriteError(sess, conn, errSend)
		if sess != nil && !isEphemeralSession {
			if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "send_error", errSend)
				if !shouldRetryCodexWebsocketSend(errSend) {
					helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
					return resp, errSend
				}
				return resp, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
			}
			e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
			helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
			if !shouldRetryCodexWebsocketSend(errSend) {
				return resp, errSend
			}

			if errConn := sessionInstructions.OnConnection(nil); errConn != nil {
				return resp, errConn
			}

			// Retry once with a fresh websocket connection. This is mainly to handle
			// upstream closing the socket between sequential requests within the same
			// execution session.
			connRetry, closerRetry, respHSRetry, errDialRetry := e.ensureUpstreamConnWithSIWC(ctx, auth, sess, authID, wsURL, wsHeaders, useSIWC)
			if errDialRetry == nil && connRetry != nil {
				previousConn, previousReadCh := conn, readCh
				conn = connRetry
				closer = closerRetry
				if errBind := sess.bindExecutionLifecycle(opts, conn, closer, req.Model); errBind != nil {
					clearRetryActiveState(sess, previousConn, previousReadCh)
					closeWebsocketAfterBindFailure(sess, conn, closer)
					unlockSession()
					return resp, errBind
				}
				readCh = sess.activate(conn)
				restoreMultiAgentV2 = !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(conn))
				wsReqBodyRetry := frameCodexWebsocketRequestBody(outboundBody)
				helps.RecordAPIWebsocketRequest(ctx, e.cfg, helps.UpstreamRequestLog{
					URL:       wsURL,
					Method:    "WEBSOCKET",
					Headers:   wsHeaders.Clone(),
					Body:      sessionInstructions.LogBody(wsReqBodyRetry),
					Provider:  e.Identifier(),
					AuthID:    authID,
					AuthLabel: authLabel,
					AuthType:  authType,
					AuthValue: authValue,
				})
				recordAPIWebsocketHandshake(ctx, e.cfg, respHSRetry)
				reporter.StartResponseTTFT()
				sessionReceipt = sess.sessionInstructions.Sent(conn, sessionInstructions)
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
				if errSendRetry := writeCodexWebsocketMessage(sess, conn, wsReqBodyRetry); errSendRetry == nil {
					wsReqBody = wsReqBodyRetry
				} else {
					errSendRetry = mapCodexWebsocketWriteError(sess, connRetry, errSendRetry)
					e.invalidateUpstreamConn(sess, connRetry, "send_error", errSendRetry)
					helps.RecordAPIWebsocketError(ctx, e.cfg, "send_retry", errSendRetry)
					return resp, errSendRetry
				}
			} else {
				_ = recordWebsocketDialRetryFailure(ctx, e.cfg, wsReqLog, respHSRetry, errDialRetry)
				return resp, errDialRetry
			}
		} else {
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
				sess.clearActive(conn, readCh)
				if isEphemeralSession {
					closeCodexWebsocketSession(sess, "send_error")
				}
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
			return resp, errSend
		}
	}

	if optimizeMultiAgentV2 || multiAgentV2Conflict {
		sess.setMultiAgentV2Optimized(conn, optimizeMultiAgentV2 && !multiAgentV2Conflict)
	}

	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte
	sawOutputDelta := false
	for {
		if ctx != nil && ctx.Err() != nil {
			return resp, ctx.Err()
		}
		msgType, payload, errRead := readCodexWebsocketMessage(ctx, sess, conn, readCh)
		if errRead != nil {
			if ctx.Err() != nil {
				errRead = ctx.Err()
			}
			mappedErr := mapCodexWebsocketReadError(errRead)
			helps.RecordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
			return resp, mappedErr
		}
		receivedMainResponse = true
		if msgType != websocket.TextMessage {
			if msgType == websocket.BinaryMessage {
				err = fmt.Errorf("codex websockets executor: unexpected binary message")
				if sess != nil {
					e.invalidateUpstreamConn(sess, conn, "unexpected_binary", err)
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "unexpected_binary", err)
				return resp, err
			}
			continue
		}

		payload = bytes.TrimSpace(payload)
		if len(payload) == 0 {
			continue
		}
		reporter.MarkFirstResponseByte()
		observeCodexTokenEvent(reporter, payload)
		// Fork anti-corr: reverse the identity-confuse rewrite on the response so logs,
		// events, and the downstream client all observe the real turn/session identifiers.
		payload = applyCodexIdentityConfuseResponsePayload(payload, identityState)
		helps.AppendCodexAPIWebsocketResponse(ctx, e.cfg, payload)
		helps.EmitWebSocketResponseEvent(ctx, opts, auth, e.Identifier(), req.Model, payload)
		payload = helps.RestoreCodexMultiAgentV2Response(payload, restoreMultiAgentV2)

		if wsErr, ok := parseCodexWebsocketErrorWithCooling(payload, e.modelLevelCooling()); ok {
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "upstream_error", wsErr)
			}
			if errClearReplay := clearCodexReasoningReplayOnWebsocketError(ctx, replayScope, payload); errClearReplay != nil {
				return resp, errClearReplay
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", wsErr)
			return resp, wsErr
		}
		if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(payload, e.modelLevelCooling()); ok {
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "terminal_failure", streamErr)
				unlockSession()
			}
			if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
				return resp, errClearReplay
			}
			return resp, streamErr
		}

		sessionReceipt.Observe(payload)
		payload = normalizeCodexWebsocketCompletion(payload)
		eventType := ojson.GetBytesNoCopy(payload, "type").String()
		if helps.HasMeaningfulCodexOutputDelta(payload) {
			sawOutputDelta = true
		}
		switch eventType {
		case "response.output_item.done":
			collectCodexOutputItemDone(payload, outputItemsByIndex, &outputItemsFallback)
		case "response.completed", "response.done", "response.incomplete":
			if helps.IsCodexTerminalEmptyIncomplete(payload, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
				if sess != nil {
					e.invalidateUpstreamConn(sess, conn, "terminal_empty_incomplete", nil)
					unlockSession()
				}
				streamErr := newCodexEmptyIncompleteStreamError()
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				reporter.PublishFailure(ctx, streamErr)
				return resp, streamErr
			}
			// Fork fast-transport flag: a real (non-empty) completion marks the main
			// response done so the deferred prewarm-tail invalidation is skipped.
			if eventType != "response.incomplete" {
				mainResponseCompleted = true
			}
			payload = patchCodexCompletedOutput(payload, outputItemsByIndex, outputItemsFallback)
			if eventType != "response.incomplete" {
				cacheCodexReasoningReplayFromCompleted(replayScope, payload)
			}
			if detail, ok := helps.ParseCodexUsageWithOutputItems(payload, outputItemsByIndex, outputItemsFallback); ok {
				reporter.Publish(ctx, detail)
			} else {
				reporter.EnsurePublished(ctx)
			}
			publishCodexImageToolUsageWithOutputItems(ctx, reporter, body, payload, outputItemsByIndex, outputItemsFallback)
			var param any
			out := sdktranslator.TranslateNonStream(ctx, to, responseFormat, req.Model, originalPayload, body, payload, &param)
			if responseFormat == sdktranslator.FormatOpenAIResponse {
				out = helps.EnsureResponsesUsageDetails(out)
			}
			resp = cliproxyexecutor.Response{Payload: out, Incomplete: eventType == "response.incomplete"}
			return resp, nil
		}
	}
}
