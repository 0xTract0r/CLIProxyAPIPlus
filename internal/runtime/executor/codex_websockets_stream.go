package executor

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/thinking"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	log "github.com/sirupsen/logrus"
)

func (e *CodexWebsocketsExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (result *cliproxyexecutor.StreamResult, err error) {
	log.Debugf("Executing Codex Websockets stream request with auth ID: %s, model: %s", auth.ID, req.Model)
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = helps.WithCodexCommentaryPolicy(ctx, e.cfg)
	if opts.Alt == "responses/compact" {
		return nil, statusErr{code: http.StatusBadRequest, msg: "streaming not supported for /responses/compact"}
	}

	baseModel := thinking.ParseSuffix(req.Model).ModelName
	fastEnabled := codexFastEnabled(auth, baseModel)
	isCompat, errExpand := e.expandCodexResponsesCompaction(auth, &req, &opts, baseModel)
	if errExpand != nil {
		return nil, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
	}
	if e.shouldCompactCompatResponsesTrigger(isCompat, req, opts) {
		executionSessionID := executionSessionIDFromOptions(opts)
		var sess *codexWebsocketSession
		if executionSessionID != "" {
			sess = e.getOrCreateSession(executionSessionID)
			if sess != nil {
				sess.reqMu.Lock()
				defer sess.reqMu.Unlock()
			}
		}
		res, errCompact := e.CodexExecutor.executeCodexResponsesCompactionStream(ctx, auth, req, opts)
		if errCompact == nil && sess != nil {
			sess.connMu.Lock()
			existingConn := sess.conn
			sess.connMu.Unlock()
			if existingConn != nil {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, existingConn, "local_compaction", nil)
			}
		}
		return res, errCompact
	}

	reporter := helps.NewExecutorUsageReporter(ctx, e, baseModel, auth)
	reporter.SetWebsocketTelemetry()
	httpFallbackAllowed, httpFallbackStarted := false, false
	wsBudget, wsMessageBytes, wsPhase := codexFastWebsocketMessageBytes(), 0, "prepare"
	defer func() {
		if !httpFallbackStarted {
			reporter.TrackFailure(ctx, &err)
		}
	}()
	defer func() {
		if httpFallbackAllowed && ctx.Err() == nil && isCodexWebsocketMessageTooBig(err) {
			httpFallbackStarted = true
			logCodexFastTransport(ctx, wsPhase, "http_upstream_1009", wsMessageBytes, wsBudget)
			result, err = e.executeHTTPFallbackStream(ctx, auth, req, opts, true)
		}
	}()

	executionSessionID := executionSessionIDFromOptions(opts)
	if executionSessionID == "" && fastEnabled {
		// See codex_websockets_execute.go: fast HTTP downstream needs a stable session
		// id to reuse the warm connection and run prewarm -> main. Fast path only.
		executionSessionID = codexFastSessionFallbackID(opts, req)
	}

	// Body prep runs before the session lease: the lease store key needs wsURL and the
	// fast-independence decision needs the pre-session-instruction body. Session
	// instructions then finalize on the leased session (finalizeCodexWebsocketStream).
	// This mirrors Execute and the a8ac0c20 ExecuteStream baseline, which acquire the lease
	// between the body derivation and the session-instruction step. The earlier stream path
	// indexed the session under a bare sessionID key (getOrCreateSession + reqMu), which does
	// not match the isolation store key Execute/acquireSessionLease use: a mixed execute/stream
	// pair then leaked a second store entry (sessions=2) and two streams serialized on one bare
	// session instead of taking independent leases.
	bodyPrepared, err := e.prepareCodexWebsocketStreamBody(ctx, auth, req, opts)
	if err != nil {
		return nil, codexWebsocketTurnEventID(err, req.Payload)
	}

	var sess *codexWebsocketSession
	isEphemeralSession := false
	var lease *codexWebsocketSessionLease
	streamOwnsConnection := false
	// unlockStreamSession releases the lease (base reqMu unlock + extra-session store cleanup).
	// lease.release() is sync.Once-idempotent, so the per-error-path calls, the deferred
	// !streamOwnsConnection cleanup, and the duplex goroutine handoff all stay safe.
	unlockStreamSession := func() {
		if lease != nil {
			lease.release()
		}
	}
	if executionSessionID != "" {
		var errLease error
		lease, errLease = e.acquireSessionLease(ctx, executionSessionID, auth, bodyPrepared.wsURL, codexFastIndependentRequest(ctx, req, opts, bodyPrepared.independenceBody, fastEnabled))
		if errLease != nil {
			return nil, errLease
		}
		if lease != nil {
			sess = lease.session
		}
	}
	if sess == nil {
		isEphemeralSession = true
		sess = newEphemeralCodexWebsocketSession()
	}
	if sess != nil {
		sess.connMu.Lock()
		sess.recoverTransport = cliproxyexecutor.DownstreamWebsocket(ctx)
		sess.turnContext = ctx
		sess.connMu.Unlock()
	}
	defer func() {
		if !streamOwnsConnection {
			unlockStreamSession()
		}
	}()

	prepared, err := e.finalizeCodexWebsocketStream(bodyPrepared, auth, req, opts, sess)
	if err != nil {
		unlockStreamSession()
		return nil, codexWebsocketTurnEventID(err, req.Payload)
	}
	if prepared.upstreamModel != "" && prepared.upstreamModel != baseModel {
		reporter.SetUpstreamModel(prepared.upstreamModel)
	}
	from := prepared.from
	responseFormat := prepared.responseFormat
	to := prepared.to
	preserveNativeOutput := prepared.preserveNativeOutput
	originalPayload := prepared.originalPayload
	clientBody := prepared.clientBody
	wsURL := prepared.wsURL
	wsHeaders := prepared.wsHeaders
	useSIWC := prepared.useSIWC
	replayScope := prepared.replayScope
	optimizeMultiAgentV2 := prepared.optimizeMultiAgentV2
	multiAgentV2Conflict := prepared.multiAgentV2Conflict
	reporter.SetTranslatedReasoningEffort(clientBody, to.String())

	// Fork anti-corr: re-inject the identity-confuse + fast service_tier hooks on the
	// body/headers that prepareCodexWebsocketStream produced. upstreamBody drives the fast
	// prewarm/main turn and the HTTP-fallback size gate; identityState feeds the response
	// rewriter in the streaming goroutine. Order mirrors codex_websockets_execute.go
	// (body -> service tier -> fast context -> high-water persist -> identity headers).
	upstreamBody, identityState := applyCodexIdentityConfuseBody(e.cfg, auth, originalPayload, clientBody)
	upstreamBody = applyCodexServiceTierPolicy(upstreamBody, fastEnabled)
	reporter.SetCodexFastContext(originalPayload, upstreamBody, fastEnabled)
	// codex 版本高水位持久化（真实 serving 路径：WS ExecuteStream 出站）。prepare 内的
	// applyCodexWebsocketHeaders 已解析本次 CLI 高水位画像，这里透出给 auth manager 做
	// “仅单调抬升才写盘”，与 HTTP serving 路径对称。见 WS Execute 注释。
	e.persistCodexDeviceHighWater(ctx, auth)
	// Apply the identity-confuse header rewrite after all other header mutations (done in
	// prepare) so the confused turn/session identifiers are not overwritten, and before the
	// upstream request log clone / dial below.
	applyCodexIdentityConfuseHeaders(wsHeaders, &identityState)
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
			unlockStreamSession()
			return e.executeHTTPFallbackStream(ctx, auth, req, opts, false)
		}
	}

	var authID, authLabel, authType, authValue string
	authID = auth.ID
	authLabel = auth.Label
	authType, authValue = auth.AccountInfo()

	// fork(anticorr ban-surface): send the post-policy upstreamBody (service_tier downgraded
	// for non-fast + installation_id normalized), not the pre-policy clientBody. upstreamBody
	// is derived above from the already session-instruction-finalized clientBody, so it keeps
	// the finalized instructions/input while applying the fork anti-corr hooks. Aligns with the
	// fast path and the a8ac0c20 baseline; clientBody stays the downstream rendering reference.
	// SIWC uses the caller's own ChatGPT credentials, so the CPA account policy does not apply;
	// keep its pre-policy clientBody (prior SIWC behavior).
	outboundBody := upstreamBody
	if useSIWC {
		outboundBody = clientBody
	}
	wsReqBody := frameCodexWebsocketRequestBody(outboundBody)
	wsReqLog := helps.UpstreamRequestLog{
		URL:       wsURL,
		Method:    "WEBSOCKET",
		Headers:   wsHeaders.Clone(),
		Body:      prepared.sessionInstructions.LogBody(wsReqBody),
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
	if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) || prepared.sessionInstructions.ConnectionBound() {
		conn, closer = existingWebsocketSessionConn(sess, authID, wsURL, executionProxyURL(ctx, sess.effectiveConfig(authID, e.cfg), auth), useSIWC)
		if conn == nil {
			unlockStreamSession()
			if errConn := prepared.sessionInstructions.OnConnection(nil); errConn != nil {
				return nil, codexWebsocketTurnEventID(errConn, originalPayload)
			}
			if cliproxyexecutor.DownstreamWebsocket(ctx) && sess != nil {
				sess.activeMu.Lock()
				lost := cliproxyexecutor.IsUpstreamWebsocketTurnError(sess.terminalErr)
				sess.activeMu.Unlock()
				if lost {
					// The socket this continuation refers to was lost, not replaced.
					return nil, &cliproxyexecutor.UpstreamWebsocketTurnError{FullContextRequired: true}
				}
			}
			return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
		}
	} else {
		dialCtx = cliproxyexecutor.WithUpstreamAttemptTracker(ctx)
		conn, closer, respHS, errDial = e.ensureUpstreamConnWithSIWC(dialCtx, auth, sess, authID, wsURL, wsHeaders, useSIWC)
	}
	var upstreamHeaders http.Header
	if respHS != nil {
		upstreamHeaders = respHS.Header.Clone()
	}
	if errDial != nil {
		if cliproxyexecutor.IsUpstreamWebsocketTurnError(errDial) {
			unlockStreamSession()
			return nil, codexWebsocketTurnEventID(errDial, originalPayload)
		}
		bodyErr := recordWebsocketDialFailure(ctx, e.cfg, wsReqLog, respHS, errDial)
		if respHS != nil && respHS.StatusCode == http.StatusUpgradeRequired {
			unlockStreamSession()
			if opts.ExecutionLifecycle == nil && !cliproxyexecutor.DownstreamWebsocket(ctx) {
				return e.CodexExecutor.ExecuteStream(ctx, auth, req, opts)
			}
			if cliproxyexecutor.UpstreamAttempted(dialCtx) {
				cliproxyexecutor.MarkUpstreamAttempt(ctx)
			}
			return nil, statusErr{code: respHS.StatusCode, msg: string(bodyErr)}
		}
		if cliproxyexecutor.UpstreamAttempted(dialCtx) {
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
		}
		if respHS != nil && respHS.StatusCode > 0 {
			unlockStreamSession()
			return nil, newCodexStatusErrWithHeadersAndCooling(respHS.StatusCode, respHS.Header, bodyErr, e.modelLevelCooling())
		}
		unlockStreamSession()
		return nil, errDial
	}
	if errConn := prepared.sessionInstructions.OnConnection(conn); errConn != nil {
		unlockStreamSession()
		return nil, codexWebsocketTurnEventID(errConn, originalPayload)
	}
	if errBind := sess.bindExecutionLifecycle(opts, conn, closer, req.Model); errBind != nil {
		closeWebsocketAfterBindFailure(sess, conn, closer)
		unlockStreamSession()
		return nil, errBind
	}
	recordAPIWebsocketHandshake(ctx, e.cfg, respHS)
	reporter.StartResponseTTFT()

	if sess == nil {
		logCodexWebsocketConnected(executionSessionID, authID, wsURL)
	}

	var readCh chan codexWebsocketRead
	if sess != nil {
		readCh = sess.activate(conn)
	}
	var stopFallbackCancel func() bool
	if httpFallbackAllowed {
		recoveryCloser := closer
		stopFallbackCancel = context.AfterFunc(ctx, func() { _ = recoveryCloser.Close() })
	}
	defer func() {
		if !streamOwnsConnection && stopFallbackCancel != nil {
			stopFallbackCancel()
		}
	}()

	// Codex fast: run the generate:false prewarm -> main turn link on this same
	// connection before the main send. Priority policy also applies over HTTP.
	if fastEnabled {
		wsPhase, wsMessageBytes = "prewarm", len(buildCodexWebsocketPrewarmBody(upstreamBody))
		prewarmID, errPrewarm := e.runCodexFastPrewarm(ctx, sess, conn, readCh, upstreamBody, identityState)
		if errPrewarm != nil {
			if ctx.Err() != nil {
				errPrewarm = ctx.Err()
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "fast_prewarm", errPrewarm)
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "fast_prewarm_error", errPrewarm)
				sess.clearActive(conn, readCh)
				unlockStreamSession()
			} else {
				logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "fast_prewarm_error", errPrewarm)
				if errClose := closer.Close(); errClose != nil {
					log.Errorf("codex websockets executor: close websocket error: %v", errClose)
				}
			}
			return nil, errPrewarm
		}
		wsReqBody = buildCodexWebsocketFastMainBody(upstreamBody, prewarmID)
		if httpFallbackAllowed && codexFastWebsocketSizeGate(ctx, wsReqBody, wsBudget, "main") {
			httpFallbackStarted = true
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "http_size_gate", nil)
				sess.clearActive(conn, readCh)
				unlockStreamSession()
			} else {
				_ = closer.Close()
			}
			return e.executeHTTPFallbackStream(ctx, auth, req, opts, false)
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

	restoreMultiAgentV2 := !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(conn))

	if sess != nil && !isEphemeralSession && cliproxyexecutor.DownstreamWebsocket(ctx) {
		if errLoss := cliproxyexecutor.WebsocketInputLossError(ctx); errLoss != nil {
			sess.clearActive(conn, readCh)
			unlockStreamSession()
			return nil, codexWebsocketTurnEventID(errLoss, originalPayload)
		}
	}
	prepared.sessionReceipt = sess.sessionInstructions.Sent(conn, prepared.sessionInstructions)
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if errSend := writeCodexWebsocketMessage(sess, conn, wsReqBody); errSend != nil {
		errSend = mapCodexWebsocketWriteError(sess, conn, errSend)
		helps.RecordAPIWebsocketError(ctx, e.cfg, "send", errSend)
		if sess != nil && !isEphemeralSession && cliproxyexecutor.DownstreamWebsocket(ctx) {
			// A failed write may still have delivered the create: never send it again.
			errSend = codexWebsocketTurnEventID(codexWebsocketTurnTransportError(errSend), originalPayload)
			if cliproxyexecutor.IsUpstreamWebsocketTurnError(errSend) {
				// The reader may not see the failure before the invalidation: record the loss
				// so the next continuation answers 409 instead of requiring a replay.
				sess.markTerminalError(conn, errSend)
				e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
				sess.clearActive(conn, readCh)
				// Release via the shared helper so streamSessionLocked is cleared; a bare
				// sess.reqMu.Unlock() here leaves the flag set, and the deferred
				// !streamOwnsConnection cleanup then unlocks the same mutex a second time
				// (fatal: unlock of unlocked mutex).
				unlockStreamSession()
				return nil, errSend
			}
		}
		if sess != nil && !isEphemeralSession {
			if cliproxyexecutor.RequiredUpstreamWebsocket(ctx) {
				e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "send_error", errSend)
				sess.clearActive(conn, readCh)
				unlockStreamSession()
				if !shouldRetryCodexWebsocketSend(errSend) {
					return nil, errSend
				}
				return nil, cliproxyexecutor.NewUpstreamWebsocketReplayRequiredError()
			}
			e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
			if !shouldRetryCodexWebsocketSend(errSend) {
				sess.clearActive(conn, readCh)
				unlockStreamSession()
				return nil, errSend
			}

			if errConn := prepared.sessionInstructions.OnConnection(nil); errConn != nil {
				sess.clearActive(conn, readCh)
				unlockStreamSession()
				return nil, codexWebsocketTurnEventID(errConn, originalPayload)
			}

			// Retry once with a new websocket connection for the same execution session.
			connRetry, closerRetry, respHSRetry, errDialRetry := e.ensureUpstreamConnWithSIWC(ctx, auth, sess, authID, wsURL, wsHeaders, useSIWC)
			if errDialRetry != nil || connRetry == nil {
				_ = recordWebsocketDialRetryFailure(ctx, e.cfg, wsReqLog, respHSRetry, errDialRetry)
				sess.clearActive(conn, readCh)
				unlockStreamSession()
				return nil, errDialRetry
			}
			previousConn, previousReadCh := conn, readCh
			conn = connRetry
			closer = closerRetry
			if errBind := sess.bindExecutionLifecycle(opts, conn, closer, req.Model); errBind != nil {
				clearRetryActiveState(sess, previousConn, previousReadCh)
				closeWebsocketAfterBindFailure(sess, conn, closer)
				unlockStreamSession()
				return nil, errBind
			}
			readCh = sess.activate(conn)
			restoreMultiAgentV2 = !multiAgentV2Conflict && (optimizeMultiAgentV2 || sess.isMultiAgentV2Optimized(conn))
			wsReqBodyRetry := frameCodexWebsocketRequestBody(outboundBody)
			helps.RecordAPIWebsocketRequest(ctx, e.cfg, helps.UpstreamRequestLog{
				URL:       wsURL,
				Method:    "WEBSOCKET",
				Headers:   wsHeaders.Clone(),
				Body:      prepared.sessionInstructions.LogBody(wsReqBodyRetry),
				Provider:  e.Identifier(),
				AuthID:    authID,
				AuthLabel: authLabel,
				AuthType:  authType,
				AuthValue: authValue,
			})
			recordAPIWebsocketHandshake(ctx, e.cfg, respHSRetry)
			reporter.StartResponseTTFT()
			prepared.sessionReceipt = sess.sessionInstructions.Sent(conn, prepared.sessionInstructions)
			cliproxyexecutor.MarkUpstreamAttempt(ctx)
			if errSendRetry := writeCodexWebsocketMessage(sess, conn, wsReqBodyRetry); errSendRetry != nil {
				errSendRetry = mapCodexWebsocketWriteError(sess, conn, errSendRetry)
				helps.RecordAPIWebsocketError(ctx, e.cfg, "send_retry", errSendRetry)
				e.invalidateUpstreamConn(sess, conn, "send_error", errSendRetry)
				sess.clearActive(conn, readCh)
				unlockStreamSession()
				return nil, errSendRetry
			}
			wsReqBody = wsReqBodyRetry
		} else {
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "send_error", errSend)
				sess.clearActive(conn, readCh)
				if isEphemeralSession {
					closeCodexWebsocketSession(sess, "send_error")
				}
			} else {
				logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "send_error", errSend)
				if closer != nil {
					_ = closer.Close()
				}
			}
			return nil, errSend
		}
	}

	if optimizeMultiAgentV2 || multiAgentV2Conflict {
		sess.setMultiAgentV2Optimized(conn, optimizeMultiAgentV2 && !multiAgentV2Conflict)
	}

	if input := cliproxyexecutor.WebsocketInputFromContext(ctx); input != nil && e.cfg != nil && (e.cfg.Codex.ResponseSteering || e.cfg.CodexResponseSteering) {
		// The duplex reader goroutine owns the session + connection and releases the lock
		// itself (codex_websockets_duplex.go), so transfer ownership here; otherwise the
		// deferred !streamOwnsConnection cleanup would unlock reqMu while duplex streams.
		// MERGE-VERIFY: go test -race duplex/session 并发 (duplex early-return vs fork sync defer)
		streamOwnsConnection = true
		return e.streamCodexDuplex(ctx, auth, req, opts, sess, conn, readCh, input, prepared, reporter, upstreamHeaders, unlockStreamSession), nil
	}

	stages := helps.StartCodexMainStream(ctx, time.Now(), e.cfg)
	stopLiveness := func() {}
	if closer != nil {
		stopLiveness = closer.liveness.Bind(stages)
	}
	defer func() {
		if !streamOwnsConnection {
			stopLiveness()
			reason := "read_error"
			if ctx.Err() != nil {
				reason = "context_done"
			}
			stages.ExecutorDone(reason)
		}
	}()
	readMain := func() codexWebsocketRead {
		started := time.Now()
		event := readCodexWebsocketEvent(ctx, sess, conn, readCh)
		stages.ObserveRead(started, event.arrival, event.readDuration, event.err != nil)
		return event
	}
	// StreamBootstrapBuffering defaults to false. When enabled the bootstrap window must start
	// before the httpFallback probe below reads the first frame: the probe blocks on that read,
	// so a first-frame overload/error that only arrives after the window has elapsed must still be
	// recognized as past-timeout and delivered in-stream rather than failed over. Setting the
	// start after the probe left the probe's own wait untimed, so a late first frame was processed
	// with timeSinceStart ~= 0 (failover) instead of counting against the timeout.
	buffering := e.cfg != nil && e.cfg.Codex.StreamBootstrapBuffering
	var bootstrapTimeout time.Duration
	var bootstrapStart time.Time
	var exhaustionLogged bool
	if buffering {
		bootstrapTimeout = e.cfg.Codex.StreamBootstrapTimeoutDuration()
		bootstrapStart = nowCodexBootstrap()
	}

	// Fork httpFallback probe runs first: read one frame to detect a 1009 too-big so the HTTP
	// fallback can take over. On success the frame is stashed in firstRead for the goroutine.
	// The bootstrap loop below consumes firstRead before reading readCh again (same pattern as the
	// non-buffering goroutine), so the two never pre-read readCh out of order. Previously buffering
	// was skipped whenever the probe ran (firstRead != nil), which disabled overload/capacity
	// fail-over on the production default path (httpFallback is allowed for most requests).
	var firstRead *codexWebsocketRead
	if httpFallbackAllowed {
		event := readMain()
		errRead := event.err
		if errRead != nil {
			mappedErr := mapCodexWebsocketReadError(errRead)
			if ctx.Err() != nil {
				mappedErr = ctx.Err()
			}
			if ctx.Err() == nil && isCodexWebsocketMessageTooBig(mappedErr) {
				stages.SuppressHTTPRecovery()
			}
			helps.RecordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
			if sess != nil {
				e.invalidateUpstreamConn(sess, conn, "read_error", mappedErr)
				sess.clearActive(conn, readCh)
				unlockStreamSession()
			} else {
				_ = closer.Close()
			}
			return nil, mappedErr
		}
		firstRead = &event
		httpFallbackAllowed = false
	}

	claudeInputTokens := helps.NewClaudeInputTokenState(from, to, responseFormat, originalPayload)
	var param any
	outputItemsByIndex := make(map[int64][]byte)
	var outputItemsFallback [][]byte

	var bufferedChunks [][]byte
	// bufferedFrames counts every websocket message read during bootstrap, including the ones the
	// loop skips, so a peer that only sends frames the loop ignores cannot keep the window open.
	bufferedFrames := 0
	bufferedBytes := 0
	var initialChunks [][]byte
	immediateTerminal := false
	immediateIncomplete := false
	// bootstrapTerminalErr holds a non-overload terminal failure seen while buffering. It is
	// delivered as an in-stream chunk after the buffered handshake so downstream behaviour stays
	// identical to the unbuffered path instead of silently turning into a credential failover.
	var bootstrapTerminalErr error
	sawOutputDelta := false

	if buffering {
		for {
			if ctx != nil && ctx.Err() != nil {
				if sess != nil {
					sess.clearActive(conn, readCh)
					unlockStreamSession()
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "context_done")
					}
				} else {
					_ = closer.Close()
				}
				return nil, ctx.Err()
			}
			var msgType int
			var payload []byte
			var errRead error
			if firstRead != nil {
				// Consume the frame the httpFallback probe already read before pulling more
				// from readCh, keeping frame order intact when buffering runs after the probe.
				msgType, payload, errRead = firstRead.msgType, firstRead.payload, firstRead.err
				firstRead = nil
			} else {
				msgType, payload, errRead = readCodexWebsocketMessage(ctx, sess, conn, readCh)
			}
			if errRead != nil {
				mappedErr := codexWebsocketTurnEventID(mapCodexWebsocketReadError(errRead), originalPayload)
				if sess != nil {
					e.invalidateUpstreamConn(sess, conn, "read_error", mappedErr)
					sess.clearActive(conn, readCh)
					unlockStreamSession()
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "read_error")
					}
				} else {
					logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "read_error", mappedErr)
					_ = closer.Close()
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
				reporter.PublishFailure(ctx, mappedErr)
				return nil, mappedErr
			}
			// Count every message ReadMessage returns, including the ones this loop goes on to skip,
			// so a peer sending only skippable text frames still closes the window. Control frames
			// are not counted: the websocket library answers ping and pong inside ReadMessage and
			// never returns them, so only the read deadline bounds a peer that sends nothing else.
			// windowOpen is carried into the skip branches below rather than breaking here, because
			// this message has not been processed yet and dropping it would lose a token, or a
			// terminal event, from the turn.
			bufferedFrames++
			timeSinceStart := nowCodexBootstrap().Sub(bootstrapStart)
			timeoutReached := bootstrapTimeout > 0 && timeSinceStart >= bootstrapTimeout
			windowOpen := bufferedFrames <= codexBootstrapMaxBufferedFrames && !timeoutReached
			if !windowOpen && !exhaustionLogged {
				exhaustionLogged = true
				exhausted := "frame budget"
				if timeoutReached {
					exhausted = "time budget"
				}
				helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap %s exhausted after %d messages read / %v; this message will be released", exhausted, bufferedFrames, timeSinceStart)
			}
			if msgType != websocket.TextMessage {
				if msgType == websocket.BinaryMessage {
					errBinary := fmt.Errorf("codex websockets executor: unexpected binary message")
					if sess != nil {
						e.invalidateUpstreamConn(sess, conn, "unexpected_binary", errBinary)
						sess.clearActive(conn, readCh)
						unlockStreamSession()
						if isEphemeralSession {
							closeCodexWebsocketSession(sess, "unexpected_binary")
						}
					} else {
						logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "unexpected_binary", errBinary)
						_ = closer.Close()
					}
					helps.RecordAPIWebsocketError(ctx, e.cfg, "unexpected_binary", errBinary)
					reporter.PublishFailure(ctx, errBinary)
					return nil, errBinary
				}
				// No window check here: ReadMessage only ever returns text or binary, and binary
				// returned just above, so nothing reaches this line. The empty-payload skip below
				// is the reachable one and does consult the window.
				continue
			}

			payload = bytes.TrimSpace(payload)
			if len(payload) == 0 {
				if !windowOpen {
					break
				}
				continue
			}
			observeCodexTokenEvent(reporter, payload)
			// Mirror the HTTP TeeReader content observation on the websocket transport: feed the
			// decoded upstream event so content chunks and terminal StreamCompleted telemetry are
			// recorded even while the bootstrap window is buffering frames.
			reporter.ObserveContentEvent(payload)
			helps.AppendCodexAPIWebsocketResponse(ctx, e.cfg, payload)
			helps.EmitWebSocketResponseEvent(ctx, opts, auth, e.Identifier(), req.Model, payload)
			payload = helps.RestoreCodexMultiAgentV2Response(payload, restoreMultiAgentV2)

			if wsErr, ok := parseCodexWebsocketErrorWithCooling(payload, e.modelLevelCooling()); ok {
				if sess != nil {
					if timeoutReached && len(bufferedChunks) > 0 {
						e.invalidateUpstreamConn(sess, conn, "upstream_error", wsErr)
					} else {
						e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "upstream_error", wsErr)
					}
					sess.clearActive(conn, readCh)
					unlockStreamSession()
				} else {
					logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "upstream_error", wsErr)
					_ = closer.Close()
				}
				if errClearReplay := clearCodexReasoningReplayOnWebsocketError(ctx, replayScope, payload); errClearReplay != nil {
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "replay_clear_error")
					}
					helps.RecordAPIWebsocketError(ctx, e.cfg, "replay_clear_error", errClearReplay)
					reporter.PublishFailure(ctx, errClearReplay)
					return nil, errClearReplay
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", wsErr)
				reporter.PublishFailure(ctx, wsErr)
				if timeoutReached {
					helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap error after %d messages read / %v, time budget exhausted; delivering in-stream", bufferedFrames, timeSinceStart)
					bootstrapTerminalErr = wsErr
					break
				}
				if isEphemeralSession {
					closeCodexWebsocketSession(sess, "upstream_error")
				}
				return nil, wsErr
			}
			if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(payload, e.modelLevelCooling()); ok {
				// A transient capacity or usage-limit rejection during bootstrap is retried on
				// another credential, so the downstream websocket session must survive this
				// upstream teardown. Notifying the disconnect here (or when no buffered payload
				// chunk precedes the error) would close the client connection before the retry
				// can deliver anything.
				overloadFailover := isCodexOverloadBootstrapFailure(terminalBody)
				usageLimitFailover := isCodexUsageLimitError(terminalBody)
				failoverPending := overloadFailover || usageLimitFailover
				if failoverPending && timeoutReached {
					failoverPending = false
					helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap overload rejection after %d messages read / %v, time budget exhausted; delivering in-stream", bufferedFrames, timeSinceStart)
				}
				notifyDisconnect := !failoverPending && len(bufferedChunks) > 0
				if sess != nil {
					if notifyDisconnect {
						e.invalidateUpstreamConn(sess, conn, "terminal_failure", streamErr)
					} else {
						e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "terminal_failure", streamErr)
					}
					sess.clearActive(conn, readCh)
					unlockStreamSession()
				} else {
					logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "terminal_failure", streamErr)
					_ = closer.Close()
				}
				if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "replay_clear_error")
					}
					helps.RecordAPIWebsocketError(ctx, e.cfg, "replay_clear_error", errClearReplay)
					reporter.PublishFailure(ctx, errClearReplay)
					return nil, errClearReplay
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", streamErr)
				reporter.PublishFailure(ctx, streamErr)
				if failoverPending {
					if isEphemeralSession {
						closeCodexWebsocketSession(sess, "bootstrap_overload")
					}
					// Fail the attempt before the downstream headers are committed so the
					// conductor can transparently retry on another credential, and report the
					// status the upstream refused to put on the wire.
					helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap overload rejection after %d messages read, failing over", bufferedFrames)
					if overloadFailover {
						if streamErr.StatusCode() == http.StatusTooManyRequests && streamErr.RetryAfter() != nil {
							return nil, streamErr
						}
						return nil, newCodexBootstrapOverloadErrWithRetryAfter(terminalBody, streamErr.RetryAfter())
					}
					return nil, streamErr
				}
				bootstrapTerminalErr = streamErr
				break
			}

			prepared.sessionReceipt.Observe(payload)
			eventType := ojson.GetBytesNoCopy(payload, "type").String()
			isTerminalEvent := eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" || eventType == "response.failed" || eventType == "error"
			if helps.HasMeaningfulCodexOutputDelta(payload) {
				sawOutputDelta = true
			}
			if helps.IsCodexTerminalEmptyIncomplete(payload, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
				streamErr := newCodexEmptyIncompleteStreamError()
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", streamErr)
				reporter.PublishFailure(ctx, streamErr)
				if sess != nil {
					e.invalidateUpstreamConn(sess, conn, "terminal_empty_incomplete", streamErr)
					sess.clearActive(conn, readCh)
					unlockStreamSession()
				} else if closer != nil {
					_ = closer.Close()
				}
				bootstrapTerminalErr = streamErr
				break
			}
			if eventType == "response.output_item.done" {
				collectCodexOutputItemDone(payload, outputItemsByIndex, &outputItemsFallback)
			}
			completedPayload := payload
			if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
				completedPayload = normalizeCodexWebsocketCompletion(completedPayload)
				if !preserveNativeOutput {
					completedPayload = patchCodexCompletedOutput(completedPayload, outputItemsByIndex, outputItemsFallback)
				}
				if eventType != "response.incomplete" {
					cacheCodexReasoningReplayFromCompleted(replayScope, completedPayload)
				}
				if detail, ok := helps.ParseCodexUsageWithOutputItems(completedPayload, outputItemsByIndex, outputItemsFallback); ok {
					reporter.Publish(ctx, detail)
				} else {
					reporter.EnsurePublished(ctx)
				}
				publishCodexImageToolUsageWithOutputItems(ctx, reporter, clientBody, completedPayload, outputItemsByIndex, outputItemsFallback)
			}

			var currentChunks [][]byte
			if cliproxyexecutor.DownstreamWebsocket(ctx) {
				if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
					payload = completedPayload
				}
				downstreamPayload := helps.EnsureResponsesUsageDetails(payload)
				currentChunks = [][]byte{downstreamPayload}
			} else {
				payload = normalizeCodexWebsocketCompletion(payload)
				if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
					payload = completedPayload
				}
				line := encodeCodexWebsocketAsSSE(payload)
				currentChunks = helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, originalPayload, clientBody, line, &param, claudeInputTokens)
			}

			// !isTerminalEvent is redundant against the closed allow-list, which admits no terminal
			// type, and the empty-payload rule cannot fire on a payload already known non-empty. It
			// stays as the guard a reader expects to find, and its SSE counterpart is !terminalSuccess.
			if windowOpen && isCodexBootstrapBufferableEvent(eventType, payload) && !isTerminalEvent {
				frameBytes := len(payload)
				for i := range currentChunks {
					frameBytes += len(currentChunks[i])
				}
				if bufferedBytes+frameBytes <= codexBootstrapMaxBufferedBytes {
					bufferedBytes += frameBytes
					bufferedChunks = append(bufferedChunks, currentChunks...)
					continue
				}
				helps.LogWithRequestID(ctx).Debugf("codex websockets executor: bootstrap byte limit reached after %d messages / %d bytes, releasing stream without overload probing", bufferedFrames, bufferedBytes)
			}

			initialChunks = currentChunks
			if isTerminalEvent {
				immediateTerminal = true
				immediateIncomplete = eventType == "response.incomplete"
			}
			break
		}
	}

	chanCapacity := len(bufferedChunks) + len(initialChunks)
	if bootstrapTerminalErr != nil || (immediateIncomplete && len(initialChunks) == 0) {
		chanCapacity++
	}
	out := make(chan cliproxyexecutor.StreamChunk, chanCapacity)
	for _, chunk := range bufferedChunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk}
	}
	for _, chunk := range initialChunks {
		out <- cliproxyexecutor.StreamChunk{Payload: chunk, Incomplete: immediateIncomplete}
	}
	if immediateIncomplete && len(initialChunks) == 0 {
		out <- cliproxyexecutor.StreamChunk{Incomplete: true}
	}
	if bootstrapTerminalErr != nil {
		if isEphemeralSession {
			closeCodexWebsocketSession(sess, "bootstrap_terminal_error")
		}
		// The upstream connection was already invalidated and released in the terminal-failure
		// branch above, so only the buffered payloads plus the in-stream error remain to emit.
		out <- cliproxyexecutor.StreamChunk{Err: bootstrapTerminalErr}
		close(out)
		return &cliproxyexecutor.StreamResult{Headers: upstreamHeaders, Chunks: out}, nil
	}
	if immediateTerminal {
		if sess != nil {
			sess.clearActive(conn, readCh)
			unlockStreamSession()
			if isEphemeralSession {
				closeCodexWebsocketSession(sess, "completed")
			}
		} else {
			logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, "completed", nil)
			if errClose := closer.Close(); errClose != nil {
				log.Errorf("codex websockets executor: close websocket error: %v", errClose)
			}
		}
		close(out)
		return &cliproxyexecutor.StreamResult{Headers: upstreamHeaders, Chunks: out}, nil
	}

	emittedPayload := len(bufferedChunks) > 0 || len(initialChunks) > 0

	// The streaming goroutine now owns the connection + session; the main-body deferred
	// cleanups (unlock, stopLiveness, stopFallbackCancel) are gated on !streamOwnsConnection.
	streamOwnsConnection = true
	go func() {
		terminateReason := "completed"
		var terminateErr error
		mainResponseCompleted := false

		defer close(out)
		defer func() { stages.ExecutorDone(terminateReason) }()
		defer func() {
			// Detach before releasing the lease: the next turn may already be waiting.
			stopLiveness()
			if stopFallbackCancel != nil {
				stopFallbackCancel()
			}
			if sess != nil {
				// Clearing the consumer alone leaves upstream generation running.
				// Discard that connection before another turn can activate it.
				if fastEnabled && !mainResponseCompleted {
					e.invalidateUpstreamConn(sess, conn, "fast_turn_incomplete", terminateErr)
				}
				sess.clearActive(conn, readCh)
				unlockStreamSession()
				if isEphemeralSession {
					closeCodexWebsocketSession(sess, terminateReason)
				}
				return
			}
			logCodexWebsocketDisconnected(executionSessionID, authID, wsURL, terminateReason, terminateErr)
			if errClose := closer.Close(); errClose != nil {
				log.Errorf("codex websockets executor: close websocket error: %v", errClose)
			}
		}()

		send := func(chunk cliproxyexecutor.StreamChunk) bool {
			started := time.Now()
			defer stages.ObserveSend(started)
			if ctx == nil {
				out <- chunk
				return true
			}
			select {
			case out <- chunk:
				return true
			case <-ctx.Done():
				return false
			}
		}

		for {
			if ctx != nil && ctx.Err() != nil {
				terminateReason = "context_done"
				terminateErr = ctx.Err()
				_ = send(cliproxyexecutor.StreamChunk{Err: ctx.Err()})
				return
			}
			var msgType int
			var payload []byte
			var errRead error
			if firstRead != nil {
				msgType, payload = firstRead.msgType, firstRead.payload
				firstRead = nil
			} else {
				event := readMain()
				msgType, payload, errRead = event.msgType, event.payload, event.err
			}
			if errRead != nil {
				if ctx != nil && ctx.Err() != nil {
					terminateReason = "context_done"
					terminateErr = ctx.Err()
					_ = send(cliproxyexecutor.StreamChunk{Err: ctx.Err()})
					return
				}
				mappedErr := codexWebsocketTurnEventID(mapCodexWebsocketReadError(errRead), originalPayload)
				terminateReason = "read_error"
				terminateErr = mappedErr
				helps.RecordAPIWebsocketError(ctx, e.cfg, "read", mappedErr)
				reporter.PublishFailure(ctx, mappedErr)
				_ = send(cliproxyexecutor.StreamChunk{Err: mappedErr})
				return
			}
			if msgType != websocket.TextMessage {
				if msgType == websocket.BinaryMessage {
					unexpectedErr := fmt.Errorf("codex websockets executor: unexpected binary message")
					terminateReason = "unexpected_binary"
					terminateErr = unexpectedErr
					helps.RecordAPIWebsocketError(ctx, e.cfg, "unexpected_binary", unexpectedErr)
					reporter.PublishFailure(ctx, unexpectedErr)
					if sess != nil {
						e.invalidateUpstreamConn(sess, conn, "unexpected_binary", unexpectedErr)
					}
					_ = send(cliproxyexecutor.StreamChunk{Err: unexpectedErr})
					return
				}
				continue
			}

			payload = bytes.TrimSpace(payload)
			if len(payload) == 0 {
				continue
			}
			reporter.MarkFirstResponseByte()
			observeCodexTokenEvent(reporter, payload)
			// The HTTP path observes decoded content events through an io.TeeReader into the
			// content observer; the websocket transport has no body reader, so feed each decoded
			// upstream event explicitly. This records content chunks and, on response.done /
			// response.completed, the terminal StreamCompleted telemetry the HTTP path already sets.
			reporter.ObserveContentEvent(payload)
			// Fork anti-corr: reverse the identity-confuse rewrite on the response so logs,
			// events, and the downstream client all observe the real turn/session identifiers.
			payload = applyCodexIdentityConfuseResponsePayload(payload, identityState)
			helps.AppendCodexAPIWebsocketResponse(ctx, e.cfg, payload)
			helps.EmitWebSocketResponseEvent(ctx, opts, auth, e.Identifier(), req.Model, payload)
			payload = helps.RestoreCodexMultiAgentV2Response(payload, restoreMultiAgentV2)

			if wsErr, ok := parseCodexWebsocketErrorWithCooling(payload, e.modelLevelCooling()); ok {
				terminateReason = "upstream_error"
				terminateErr = wsErr
				// The disconnect notification makes the downstream handler close the client and
				// cancel the request context, so it must follow delivery of the error to the
				// conductor; otherwise the cancellation can drop the error and its cooldown.
				// When no payload chunk has been emitted yet, the conductor may still fail over
				// to another credential on the same downstream websocket, so do not notify disconnect.
				if sess != nil {
					e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "upstream_error", wsErr)
					sess.clearActive(conn, readCh)
					unlockStreamSession()
				}
				if errClearReplay := clearCodexReasoningReplayOnWebsocketError(ctx, replayScope, payload); errClearReplay != nil {
					terminateErr = errClearReplay
					helps.RecordAPIWebsocketError(ctx, e.cfg, "replay_clear_error", errClearReplay)
					reporter.PublishFailure(ctx, errClearReplay)
					_ = send(cliproxyexecutor.StreamChunk{Err: errClearReplay})
					if emittedPayload {
						sess.notifyUpstreamDisconnect(wsErr)
					}
					return
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", wsErr)
				reporter.PublishFailure(ctx, wsErr)
				_ = send(cliproxyexecutor.StreamChunk{Err: wsErr})
				if emittedPayload {
					sess.notifyUpstreamDisconnect(wsErr)
				}
				return
			}
			if streamErr, terminalBody, ok := codexTerminalFailureErrWithCooling(payload, e.modelLevelCooling()); ok {
				terminateReason = "upstream_error"
				terminateErr = streamErr
				// Publish the downstream disconnect only after an in-stream error was delivered,
				// see the upstream error branch above.
				if sess != nil {
					e.invalidateUpstreamConnWithoutDisconnectNotify(sess, conn, "terminal_failure", streamErr)
					sess.clearActive(conn, readCh)
					unlockStreamSession()
				}
				if errClearReplay := clearCodexReasoningReplayOnInvalidSignature(ctx, replayScope, streamErr.StatusCode(), terminalBody); errClearReplay != nil {
					terminateErr = errClearReplay
					helps.RecordAPIWebsocketError(ctx, e.cfg, "replay_clear_error", errClearReplay)
					reporter.PublishFailure(ctx, errClearReplay)
					_ = send(cliproxyexecutor.StreamChunk{Err: errClearReplay})
					if emittedPayload {
						sess.notifyUpstreamDisconnect(streamErr)
					}
					return
				}
				helps.RecordAPIWebsocketError(ctx, e.cfg, "upstream_error", streamErr)
				reporter.PublishFailure(ctx, streamErr)
				_ = send(cliproxyexecutor.StreamChunk{Err: streamErr})
				if emittedPayload {
					sess.notifyUpstreamDisconnect(streamErr)
				}
				return
			}

			prepared.sessionReceipt.Observe(payload)
			eventType := ojson.GetBytesNoCopy(payload, "type").String()
			isTerminalEvent := eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" || eventType == "response.failed" || eventType == "error"
			if helps.HasMeaningfulCodexOutputDelta(payload) {
				sawOutputDelta = true
			}
			if helps.IsCodexTerminalEmptyIncomplete(payload, len(outputItemsByIndex)+len(outputItemsFallback), sawOutputDelta) {
				streamErr := newCodexEmptyIncompleteStreamError()
				helps.RecordAPIResponseError(ctx, e.cfg, streamErr)
				reporter.PublishFailure(ctx, streamErr)
				if sess != nil {
					e.invalidateUpstreamConn(sess, conn, "terminal_empty_incomplete", streamErr)
					unlockStreamSession()
				}
				_ = send(cliproxyexecutor.StreamChunk{Err: streamErr})
				terminateReason = "terminal_empty_incomplete"
				terminateErr = streamErr
				return
			}
			if eventType == "response.output_item.done" {
				collectCodexOutputItemDone(payload, outputItemsByIndex, &outputItemsFallback)
			}
			completedPayload := payload
			if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
				// Fork fast-transport flag: a real (non-empty) completion marks the main response
				// done so the deferred prewarm-tail invalidation is skipped; incomplete does not.
				if eventType != "response.incomplete" {
					mainResponseCompleted = true
				}
				completedPayload = normalizeCodexWebsocketCompletion(completedPayload)
				if !preserveNativeOutput {
					completedPayload = patchCodexCompletedOutput(completedPayload, outputItemsByIndex, outputItemsFallback)
				}
				if eventType != "response.incomplete" {
					cacheCodexReasoningReplayFromCompleted(replayScope, completedPayload)
				}
				if detail, ok := helps.ParseCodexUsageWithOutputItems(completedPayload, outputItemsByIndex, outputItemsFallback); ok {
					reporter.Publish(ctx, detail)
				} else {
					reporter.EnsurePublished(ctx)
				}
				publishCodexImageToolUsageWithOutputItems(ctx, reporter, clientBody, completedPayload, outputItemsByIndex, outputItemsFallback)
			}

			if cliproxyexecutor.DownstreamWebsocket(ctx) {
				if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
					payload = completedPayload
				}
				downstreamPayload := helps.EnsureResponsesUsageDetails(payload)
				if !send(cliproxyexecutor.StreamChunk{Payload: downstreamPayload, Incomplete: eventType == "response.incomplete"}) {
					terminateReason = "context_done"
					terminateErr = ctx.Err()
					return
				}
				emittedPayload = true
				if isTerminalEvent {
					return
				}
				continue
			}

			payload = normalizeCodexWebsocketCompletion(payload)
			if eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
				payload = completedPayload
			}
			eventType = ojson.GetBytesNoCopy(payload, "type").String()
			isIncomplete := eventType == "response.incomplete"
			line := encodeCodexWebsocketAsSSE(payload)
			chunks := helps.TranslateStreamWithClaudeInputTokens(ctx, to, responseFormat, req.Model, originalPayload, clientBody, line, &param, claudeInputTokens)
			for i := range chunks {
				if !send(cliproxyexecutor.StreamChunk{Payload: chunks[i], Incomplete: isIncomplete}) {
					terminateReason = "context_done"
					terminateErr = ctx.Err()
					return
				}
				emittedPayload = true
			}
			if isIncomplete && len(chunks) == 0 {
				if !send(cliproxyexecutor.StreamChunk{Incomplete: true}) {
					terminateReason = "context_done"
					terminateErr = ctx.Err()
					return
				}
			}
			if isTerminalEvent || eventType == "response.completed" || eventType == "response.done" || eventType == "response.incomplete" {
				return
			}
		}
	}()

	return &cliproxyexecutor.StreamResult{Headers: upstreamHeaders, Chunks: out}, nil
}

// codexWebsocketPrepared contains the request pipeline output shared by the
// ordinary per-response stream and subsequent creates on a duplex connection.
type codexWebsocketPrepared struct {
	from                 sdktranslator.Format
	responseFormat       sdktranslator.Format
	to                   sdktranslator.Format
	preserveNativeOutput bool
	originalPayload      []byte
	clientBody           []byte
	upstreamModel        string
	wsURL                string
	wsHeaders            http.Header
	useSIWC              bool
	replayScope          codexReasoningReplayScope
	optimizeMultiAgentV2 bool
	multiAgentV2Conflict bool
	sessionInstructions  helps.CodexInstructionTurn
	sessionReceipt       helps.CodexInstructionReceipt

	// Immutable pre-payload JSON value for duplex inheritance; never rebuild from clientBody.
	// An empty Go string means absent, not an explicitly empty JSON string.
	unconfiguredInstructions string
}

// codexWebsocketStreamBody carries the pre-session-instruction body preparation so the
// session lease can be acquired between body prep and session-instruction finalization
// (see ExecuteStream). It mirrors how Execute derives the body/upstreamBody before
// acquireSessionLease and finalizes the session instructions afterward.
type codexWebsocketStreamBody struct {
	ctx                  context.Context
	doc                  *ojson.Doc
	from                 sdktranslator.Format
	responseFormat       sdktranslator.Format
	to                   sdktranslator.Format
	preserveNativeOutput bool
	originalPayload      []byte
	wsURL                string
	wsHeaders            http.Header
	apiKey               string
	baseModel            string
	useSIWC              bool
	replayScope          codexReasoningReplayScope
	optimizeMultiAgentV2 bool
	multiAgentV2Conflict bool

	// Immutable pre-payload JSON value for duplex inheritance; never rebuild from the body.
	unconfiguredInstructions string

	// independenceBody is the pre-session-instruction body used only for the fast-lease
	// independence decision (codexFastIndependentRequest), matching Execute. Session
	// instructions mutate the doc afterward, so this stays a stable copy.
	independenceBody []byte
}

// prepareCodexWebsocketStreamBody runs every request mutation that does not need a bound
// session: translation, thinking, instruction/tool normalization, prompt-cache headers and
// the wsURL. It stops before prepareSessionInstructions so ExecuteStream can take the session
// lease (which needs wsURL + the independence body) first. finalizeCodexWebsocketStream then
// finalizes the session instructions on the leased session.
func (e *CodexWebsocketsExecutor) prepareCodexWebsocketStreamBody(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*codexWebsocketStreamBody, error) {
	if errPrev := rejectSyntheticCompactionPreviousResponseID(ctx, req.Payload); errPrev != nil {
		return nil, errPrev
	}
	baseModel := thinking.ParseSuffix(req.Model).ModelName
	isCompat, errExpand := e.expandCodexResponsesCompaction(auth, &req, &opts, baseModel)
	if errExpand != nil {
		return nil, statusErr{code: http.StatusBadRequest, msg: errExpand.Error()}
	}
	apiKey, baseURL := codexCredsForRequest(ctx, auth, opts.Headers)
	if errSIWC := ensureCodexSIWCCredentialsForRequest(ctx, auth, apiKey, opts.Headers); errSIWC != nil {
		return nil, errSIWC
	}
	useSIWC := codexUseSIWCForRequest(ctx, auth, opts.Headers)
	if baseURL == "" {
		if useSIWC {
			baseURL = defaultOpenAISIWCBaseURL
		} else {
			baseURL = "https://chatgpt.com/backend-api/codex"
		}
	}
	var err error
	from := opts.SourceFormat
	responseFormat := cliproxyexecutor.ResponseFormatOrSource(opts)
	preserveNativeOutput := helps.IsNativeCodexRequest(req.Payload, opts)
	to := sdktranslator.FromString("codex")
	originalPayloadSource := req.Payload
	if len(opts.OriginalRequest) > 0 {
		originalPayloadSource = opts.OriginalRequest
	}
	originalPayload := originalPayloadSource
	targetModel := resolveResponsesSignatureTargetModel(baseModel, req, opts)
	originalTranslated, body, updatesChanged, err := translateCodexRequestPairWithUpdateIntentContext(ctx, from, to, targetModel, originalPayload, req.Payload, true, isCompat)
	if err != nil {
		return nil, err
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
		return nil, err
	}

	instructionsResult := ojson.GetBytesNoCopy(req.Payload, "instructions")
	hasExplicitInstructions := instructionsResult.Exists() && strings.TrimSpace(instructionsResult.String()) != ""
	ctx = helps.WithPayloadFinalizer(ctx, helps.NewPayloadFinalizer(e.cfg, "codex-websockets", baseModel, to.String(), "", originalTranslated, req, opts, auth))
	helps.SetStringIfDifferentDoc(doc, "model", baseModel)
	ensureWebSearchToolForHistoryDoc(doc, opts.Headers)
	// Do not let a built-in empty default become caller-provided on the next turn.
	hadUnconfiguredInstructions := doc.Get("instructions").Exists()
	if !useSIWC {
		normalizeCodexInstructionsDoc(doc, preserveNativeOutput)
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
		return nil, errReplay
	}
	sanitizeOpenAIResponsesReasoningEncryptedContentWithCompatModelAndBaseURLDoc(ctx, "codex websockets executor", doc, isCompat, targetModel, baseURL)

	httpURL := strings.TrimSuffix(baseURL, "/") + "/responses"
	wsURL, err := buildCodexResponsesWebsocketURL(httpURL)
	if err != nil {
		return nil, err
	}

	wsHeaders, _, errPromptCache := applyCodexPromptCacheHeadersWithContextDoc(ctx, from, req, auth, doc, opts.Headers)
	if errPromptCache != nil {
		return nil, errPromptCache
	}
	helps.SanitizeCodexInputItemIDsDoc(doc)
	// Retain explicit clearing intent before SIWC removes empty instructions.
	// The outbound body still follows SIWC cleanup; only inheritance keeps the value.
	var unconfiguredInstructions string
	if hadUnconfiguredInstructions {
		unconfiguredInstructions = strings.Clone(doc.Get("instructions").Raw)
	}
	if useSIWC {
		applyCodexSIWCWebsocketBodyRulesDoc(doc, hasExplicitInstructions, cliproxyexecutor.Options{KeepTopLevelEffort: thinking.HasThinkingSuffix(req.Model)})
	}

	// Pre-session-instruction body for the fast-lease independence decision only; it feeds
	// codexFastIndependentRequest in ExecuteStream. Derived like Execute (identity-confuse +
	// service tier) so the lease decision matches the non-stream path. Session instructions
	// mutate the doc below, so this copy must be taken here. The outbound frame and fast turn
	// still use the post-instruction body derived in ExecuteStream; this copy is lease-only.
	independenceBody, _ := applyCodexIdentityConfuseBody(e.cfg, auth, originalPayload, doc.Bytes())
	independenceBody = applyCodexServiceTierPolicy(independenceBody, codexFastEnabled(auth, baseModel))

	return &codexWebsocketStreamBody{
		ctx:                      ctx,
		doc:                      doc,
		from:                     from,
		responseFormat:           responseFormat,
		to:                       to,
		preserveNativeOutput:     preserveNativeOutput,
		originalPayload:          originalPayload,
		wsURL:                    wsURL,
		wsHeaders:                wsHeaders,
		apiKey:                   apiKey,
		baseModel:                baseModel,
		useSIWC:                  useSIWC,
		replayScope:              replayScope,
		optimizeMultiAgentV2:     optimizeMultiAgentV2,
		multiAgentV2Conflict:     multiAgentV2Conflict,
		unconfiguredInstructions: unconfiguredInstructions,
		independenceBody:         independenceBody,
	}, nil
}

// finalizeCodexWebsocketStream completes stream preparation on an already-resolved session:
// session instructions, payload finalization, outbound headers and the routing hint. sess is
// the session the caller leased (ExecuteStream) or the active duplex session. It reuses the
// finalizer-augmented ctx captured during body prep so FinalizePayloadDoc behaves as before.
func (e *CodexWebsocketsExecutor) finalizeCodexWebsocketStream(bodyPrepared *codexWebsocketStreamBody, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, sess *codexWebsocketSession) (*codexWebsocketPrepared, error) {
	ctx := bodyPrepared.ctx
	doc := bodyPrepared.doc
	from := bodyPrepared.from
	useSIWC := bodyPrepared.useSIWC
	wsURL := bodyPrepared.wsURL
	wsHeaders := bodyPrepared.wsHeaders

	sessionInstructions, errSession := e.prepareSessionInstructions(ctx, doc, auth, req, opts, sess, wsURL, useSIWC)
	if errSession != nil {
		return nil, errSession
	}
	helps.FinalizePayloadDoc(ctx, doc)
	body := doc.Bytes()
	if errMarker := helps.ValidateCodexSessionInstructionMarker(body, from); errMarker != nil {
		return nil, errMarker
	}
	if errFinal := sessionInstructions.CheckFinal(body); errFinal != nil {
		return nil, errFinal
	}
	upstreamModel := strings.TrimSpace(doc.Get("model").String())
	wsHeaders = applyCodexWebsocketHeaders(ctx, wsHeaders, auth, bodyPrepared.apiKey, e.cfg, bodyPrepared.preserveNativeOutput, opts.Headers)
	// fork(anticorr ban-surface): the routing hint must reflect the post-policy service_tier
	// (non-fast downgrades client priority/fast to default) so it matches the outbound frame,
	// which ExecuteStream sends from the post-policy upstreamBody. applyCodexServiceTierPolicy
	// only touches service_tier, so deriving the hint body here keeps hint<->frame tier
	// consistent; the identity rewrite (applied to the frame) does not affect the tier.
	hintBody := applyCodexServiceTierPolicy(body, codexFastEnabled(auth, bodyPrepared.baseModel))
	applyCodexRoutingHint(ctx, wsHeaders, auth, upstreamModel, hintBody, opts.Headers)
	applyModelHeaderOverrides(wsHeaders, upstreamModel)
	if errValidate := helps.ValidateCodexHostedImageGenerationDoc(doc, wsHeaders, e.cfg, !useSIWC && !codexAuthUsesAPIKey(auth)); errValidate != nil {
		return nil, errValidate
	}

	return &codexWebsocketPrepared{
		from:                 from,
		responseFormat:       bodyPrepared.responseFormat,
		to:                   bodyPrepared.to,
		preserveNativeOutput: bodyPrepared.preserveNativeOutput,
		originalPayload:      bodyPrepared.originalPayload,
		clientBody:           body,
		upstreamModel:        upstreamModel,
		wsURL:                wsURL,
		wsHeaders:            wsHeaders,
		useSIWC:              useSIWC,
		replayScope:          bodyPrepared.replayScope,
		optimizeMultiAgentV2: bodyPrepared.optimizeMultiAgentV2,
		multiAgentV2Conflict: bodyPrepared.multiAgentV2Conflict,
		sessionInstructions:  sessionInstructions,

		unconfiguredInstructions: bodyPrepared.unconfiguredInstructions,
	}, nil
}

// prepareCodexWebsocketStream keeps the single-call form for the duplex continuation path,
// which already owns an active session. It runs body prep then finalizes on that session.
func (e *CodexWebsocketsExecutor) prepareCodexWebsocketStream(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options, sessions ...*codexWebsocketSession) (*codexWebsocketPrepared, error) {
	bodyPrepared, err := e.prepareCodexWebsocketStreamBody(ctx, auth, req, opts)
	if err != nil {
		return nil, err
	}
	var sess *codexWebsocketSession
	if len(sessions) > 0 {
		sess = sessions[0]
	}
	return e.finalizeCodexWebsocketStream(bodyPrepared, auth, req, opts, sess)
}
