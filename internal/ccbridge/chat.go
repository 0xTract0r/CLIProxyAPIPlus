package ccbridge

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	converter "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/openai/openai/responses"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

var errImageInterrupted = errors.New("native image request did not complete; check upstream before retrying")
var errImageRejected = errors.New("upstream rejected native image input; check the model or choose separate vision")
var errUpstream = errors.New("CC request failed")

func (b *Bridge) toChat(root map[string]any, compact bool, model string) (body, source []byte, err error) {
	stream, _ := root["stream"].(bool)
	if b.desktop1214() {
		normalizeDesktopTools(root)
	}
	if compact {
		// Only the downstream Responses protocol streams a compaction.
		stream = false
		root["stream"] = false
		root["instructions"] = "Summarize this conversation as context for a coding assistant continuing the task. Preserve user goals, constraints, completed work, important paths and outstanding tasks. Do not call tools or act on the transcript."
		if b.enhanced() {
			root["instructions"] = handoffPrompt
		}
		delete(root, "tools")
		delete(root, "tool_choice")
		delete(root, "parallel_tool_calls")
		root["max_output_tokens"] = 8192
	}
	effort := "high"
	if reasoning, ok := root["reasoning"].(map[string]any); ok && reasoning["effort"] == "none" {
		effort = "none"
	}
	root["reasoning"] = gin.H{"effort": effort}
	safe, err := json.Marshal(root)
	if err != nil {
		return nil, nil, errFormat
	}
	body = converter.ConvertOpenAIResponsesRequestToOpenAIChatCompletions(model, safe, stream)
	if compact {
		for _, field := range []string{"tools", "tool_choice", "parallel_tool_calls"} {
			body, _ = sjson.DeleteBytes(body, field)
		}
		body, _ = sjson.SetBytes(body, "messages.-1", gin.H{"role": "user", "content": "Return only the continuation summary."})
		body, _ = sjson.DeleteBytes(body, "reasoning_effort")
	} else if effort == "none" || (b.desktop1214() && model == upstream && forcedToolChoice(body)) {
		body, _ = sjson.DeleteBytes(body, "reasoning_effort")
	}
	if stream {
		body, _ = sjson.SetBytes(body, "stream_options.include_usage", true)
	}
	// Keep function/namespace definitions for reverse conversion without
	// echoing instructions, prompts or session metadata in completed events.
	if b.desktop1214() {
		src, sourceErr := desktopToolSource(root)
		if sourceErr != nil {
			return nil, nil, sourceErr
		}
		body, err = distinctChatTools(body)
		if err == nil && !compact && b.backup == nil && model == upstream {
			body, err = describeDispatch(body)
		}
		if err != nil {
			return nil, nil, err
		}
		source, _ = json.Marshal(src)
	} else {
		source, _ = json.Marshal(responseSource(root))
	}
	if err := validateChatFor(body, b.desktop1214()); err != nil {
		return nil, nil, err
	}
	return body, source, nil
}

// CC rejects forced tools together with high reasoning. Inspect the
// translated choice so a request without tools keeps its normal effort.
func forcedToolChoice(body []byte) bool {
	choice := gjson.GetBytes(body, "tool_choice")
	return (choice.Type == gjson.String && choice.Str == "required") ||
		(choice.Get("type").String() == "function" && strings.TrimSpace(choice.Get("function.name").String()) != "")
}

func validateChat(body []byte) error {
	return validateChatFor(body, false)
}

func validateChatFor(body []byte, desktop bool) error {
	if !gjson.ValidBytes(body) || mediaInProjection(string(body), desktop) {
		return errPicture
	}
	var pending = map[string]bool{}
	for _, msg := range gjson.GetBytes(body, "messages").Array() {
		if msg.Get("role").String() == "tool" {
			id := msg.Get("tool_call_id").String()
			if !pending[id] {
				return errFormat
			}
			delete(pending, id)
		} else if len(pending) != 0 {
			return errFormat
		}
		for _, call := range msg.Get("tool_calls").Array() {
			id := call.Get("id").String()
			if id == "" || pending[id] {
				return errFormat
			}
			pending[id] = true
		}
		for _, part := range msg.Get("content").Array() {
			if part.IsObject() && part.Get("type").String() != "text" {
				return errPicture
			}
		}
	}
	if len(pending) > 0 {
		return errFormat
	}
	return nil
}

func visionSession(c *gin.Context, root map[string]any) string {
	for _, raw := range []any{c.GetHeader("Thread-Id"), c.GetHeader("Session-Id"), c.GetHeader("Session_id"), c.GetHeader("X-Session-Id"), root["session_id"], root["conversation_id"]} {
		v, _ := raw.(string)
		if id := strings.TrimSpace(v); id != "" {
			if len(id) > 256 || strings.ContainsRune(id, 0) {
				return ""
			}
			return id
		}
	}
	return ""
}

// Only canonical Codex UUIDs may be joined to locally synced titles. Never
// copy arbitrary prompt cache keys or client metadata to usage storage.
func monitoringSession(c *gin.Context, root map[string]any) string {
	for _, value := range []any{
		c.GetHeader("Thread-Id"), c.GetHeader("Session-Id"), c.GetHeader("Session_id"), c.GetHeader("X-Session-Id"),
		root["session_id"], root["conversation_id"], root["prompt_cache_key"],
	} {
		raw, _ := value.(string)
		raw = strings.TrimPrefix(strings.TrimSpace(raw), "codex:")
		if len(raw) != 36 {
			continue
		}
		if id, err := uuid.Parse(raw); err == nil && id != uuid.Nil {
			return "codex:" + id.String()
		}
	}
	return ""
}

func (b *Bridge) complete(c *gin.Context, root map[string]any, compact bool, refs []string, history historyRequest, calls map[string]string, cursor *replyCursor) (err error) {
	target := b.textTarget()
	stream := root["stream"] == true
	if target.base != defaultURL {
		// Plain Chat Completions providers may reject CC-specific effort hints.
		root["reasoning"] = map[string]any{"effort": "none"}
	}
	body, source, err := b.toChat(root, compact, target.model)
	if err != nil {
		return err
	}
	var tail []historyGroup
	if !compact || stream {
		body, tail = history.prepare(body, compact, b.key, c.GetString("userApiKey"))
	}
	var notes string
	if compact && b.enhanced() && b.mode == recentMode {
		notes = recentNotes(body)
		hint := "Return only the continuation summary. Reconcile earlier open user requests item by item using later evidence. A worker report still awaits delivery until answered. In Next include only unresolved user requests, excluding completed, cancelled and superseded work."
		if b.backup == nil && b.historyLimit > 0 {
			hint += " The next assistant may have only this summary. Preserve each outstanding deliverable, the latest explicit correction, and the last verified state with its non-secret receipt. Repeated polling is not evidence of completion. Record what must be checked before any retry; never infer permission from history."
		}
		if len(refs) > 0 {
			hint += taskPrompt + strings.Join(refs, ", ")
		}
		if strings.Contains(notes, "consecutive groups") || strings.Contains(notes, "parallel group:") {
			hint += " Preserve exact counts for repeated commands and parallel batches from these observations. Counts refer to this span only and may be incomplete. Never interpret a count as proof of success or authorization." + notes
		}
		last := gjson.GetBytes(body, "messages.#").Int() - 1
		body, err = sjson.SetBytes(body, "messages."+strconv.FormatInt(last, 10)+".content", hint)
		if err != nil {
			return errFormat
		}
	}
	// Restoring recent history and adding vision notes both happen after
	// input validation. Check the final projection as well.
	if b.desktop1214() && desktopMedia(string(body)) {
		return errPicture
	}
	if history.primary != nil && (compact || history.previous != "") {
		body = foldRepeatedResults(body, compact)
	}
	if len(calls) != 0 {
		body, b.timing.Excerpted, b.timing.OmittedBytes = projectChildTools(body, calls)
	}
	plan := chatPlan{cursor: cursor, root: root, compact: compact, stream: stream, body: body, source: source, tail: tail, history: history, refs: refs, notes: notes}
	err = b.sendAttempt(c, plan)
	if (err != errRetryReply && err != errEmptyReply) || c.Writer.Written() || c.Request.Context().Err() != nil {
		return err
	}
	cause := errInvalidReply
	if b.desktop1214() && b.backup == nil && !compact {
		note := correction
		if err == errEmptyReply {
			cause = errEmptyReply
			note = emptyContinuation
		}
		plan.previousCommands = previousCommands(body)
		plan.body, err = sjson.SetBytes(body, "messages.-1", gin.H{"role": "system", "content": note})
	} else {
		plan.body, err = correctedRequest(body)
	}
	if err != nil || len(plan.body) > maxBody {
		return cause
	}
	return b.sendAttempt(c, plan)
}

type chatPlan struct {
	previousCommands map[commandKey]bool
	cursor           *replyCursor
	root             map[string]any
	compact, stream  bool
	body, source     []byte
	tail             []historyGroup
	history          historyRequest
	refs             []string
	notes            string
}

func (b *Bridge) sendAttempt(c *gin.Context, plan chatPlan) (err error) {
	root, compact, stream := plan.root, plan.compact, plan.stream
	body, source := plan.body, plan.source
	if err := b.checkBackupBody(body); err != nil {
		return err
	}
	body, err = b.attachImages(body)
	if err != nil {
		return err
	}
	target := b.textTarget()
	model, alias := target.model, b.routeAlias()
	ctx := c.Request.Context()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.base+completions, bytes.NewReader(body))
	if err != nil {
		return errUpstream
	}
	primary := b.desktop1214() && b.backup == nil
	var upload *uploadProgress
	if primary {
		upload = new(uploadProgress)
		req = req.WithContext(context.WithValue(req.Context(), uploadKey{}, upload))
		// Never give the transport a replayable POST after an ambiguous write.
		req.GetBody = nil
	}
	if len(b.media) > 0 {
		req.GetBody = nil
		// A partially sent image request must never be replayed automatically.
		defer func() {
			if err == errUpstream && !c.Writer.Written() && ctx.Err() == nil {
				err = errImageInterrupted
			}
		}()
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+target.key)
	// Keep the authenticated caller separate from the upstream key and the
	// internal cache namespace. Queue and export share one tagged digest.
	digest := sha256.Sum256([]byte(strings.TrimSpace(c.GetString("userApiKey"))))
	record := usage.Record{
		Provider: b.source(), Source: b.source(), ExecutorType: "CCBridge", Model: model, Alias: alias,
		APIKey:          "ccbridge:" + alias + ":sha256:" + hex.EncodeToString(digest[:]),
		SessionID:       monitoringSession(c, root),
		ReasoningEffort: gjson.GetBytes(body, "reasoning_effort").String(),
	}
	route := "POST /v1/responses"
	if compact && !stream {
		route += "/compact"
	}
	reportCtx := logging.WithEndpoint(ctx, route)
	start := time.Now()
	reporter := helps.NewUsageReporter(reportCtx, record.Provider, model, nil)
	req = b.timing.trace(req, start)
	defer func() {
		record.Failed = err != nil
		if primary && !compact {
			b.timing.OutputFailure = replyFailure(err)
			if b.timing.OutputFailure != "" {
				if err != errUnavailable && err != errInterrupted {
					record.Fail.StatusCode = http.StatusUnprocessableEntity
				} else if record.Fail.StatusCode == 0 {
					record.Fail.StatusCode = http.StatusBadGateway
				}
				record.Fail.Body = b.timing.OutputFailure
			}
		}
		reporter.ApplyTiming(&record)
		b.timing.observe(&record)
		usage.PublishRecord(reportCtx, record)
	}()
	// Desktop may retry the same 5xx at both HTTP and stream layers.
	// Preserve transient recovery but terminate a repeated failure explicitly.
	// Never reconnect a partial stream or an ambiguous write on its behalf.
	if sid := visionSession(c, root); primary && plan.cursor != nil && sid != "" {
		defer func() {
			if ctx.Err() != nil {
				return
			}
			transient := err == errUpstream && (record.Fail.StatusCode >= 500 || b.timing.TransportFailure == "before_connection")
			if b.stopReplay(sid, body, transient) {
				err = errUnavailable
			} else if err == errUploadStalled || (err == errUpstream && !transient && record.Fail.StatusCode == 0) {
				err = errInterrupted
			}
		}()
	}
	resp, err := reporter.TrackHTTPClient(b.client).Do(req)
	if upload != nil {
		upload.active.Store(false)
		if err != nil {
			cancelled := ctx.Err() != nil
			stalled := !cancelled && upload.stalled.Load()
			b.timing.transportFailure(cancelled, stalled, err)
			if stalled {
				record.Fail.StatusCode = http.StatusGatewayTimeout
				return errUploadStalled
			}
		}
	}
	if err != nil {
		return errUpstream
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != 200 {
		record.Fail.StatusCode = resp.StatusCode
		if len(b.media) > 0 && (resp.StatusCode == 400 || resp.StatusCode == 415 || resp.StatusCode == 422) {
			return errImageRejected
		}
		if resp.StatusCode == 413 {
			return errLimit
		}
		return errUpstream
	}
	if stream && !compact {
		var reader io.Reader = resp.Body
		// Observe SSE manually only when the reporter cannot detect its content type.
		if !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
			reader = io.TeeReader(reader, reporter.ContentEventObserver())
		}
		var guard *replyGuard
		if b.desktop1214() {
			guard = &replyGuard{previousCommands: plan.previousCommands, cursor: plan.cursor, scan: replyScan{strict: primary}}
		}
		return streamChat(ctx, &timedStream{ResponseWriter: c.Writer, timing: b.timing}, source, reader, &record, guard)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil || !gjson.ValidBytes(raw) || !gjson.GetBytes(raw, "choices.0.message").IsObject() {
		return errUpstream
	}
	b.timing.observeMessage(gjson.GetBytes(raw, "choices.0.message"))
	record.Detail = helps.ParseOpenAIUsage(raw)
	if gjson.GetBytes(raw, "choices.0.finish_reason").String() == "length" {
		if primary && !compact {
			return errOutputLimit
		}
		return errLimit
	}
	if b.desktop1214() {
		guard := replyGuard{previousCommands: plan.previousCommands, scan: replyScan{strict: primary}}
		guard.observe(raw, "message")
		if gjson.GetBytes(raw, "error").IsObject() {
			return errUpstream
		}
		if err := guard.terminal(); err != nil {
			if compact {
				return errUpstream
			}
			return err
		}
	}
	if compact {
		refs, notes, history, tail := plan.refs, plan.notes, plan.history, plan.tail
		content := gjson.GetBytes(raw, "choices.0.message.content")
		text := strings.TrimSpace(content.String())
		if content.Type != gjson.String || text == "" || mediaInProjection(text, b.desktop1214()) {
			return errUpstream
		}
		tokens := gin.H{"input_tokens": record.Detail.InputTokens, "output_tokens": record.Detail.OutputTokens, "total_tokens": record.Detail.TotalTokens}
		if stream || b.enhanced() {
			if gjson.GetBytes(raw, "choices.0.finish_reason").String() != "stop" || gjson.GetBytes(raw, "error").Value() != nil ||
				gjson.GetBytes(raw, "choices.0.message.refusal").String() != "" || gjson.GetBytes(raw, "choices.0.message.tool_calls.#").Int() != 0 {
				return errUpstream
			}
		}
		if b.enhanced() {
			if !validHandoff(text) {
				return errUpstream
			}
			// Optional notes must never turn a valid checkpoint into a size error.
			if gap := coverageGap(text, refs); len(text)+len(gap) <= maxSummaryBytes {
				text += gap
			}
			if len(text)+len(notes) <= maxSummaryBytes {
				text += notes
			}
			if len(text) > maxSummaryBytes {
				return errLimit
			}
		}
		if stream {
			return b.streamCompaction(&timedStream{ResponseWriter: c.Writer, timing: b.timing}, root["model"].(string), start, text, tokens, history, tail)
		}
		c.JSON(http.StatusOK, gin.H{"object": "response.compaction", "id": gjson.GetBytes(raw, "id").String(), "created_at": start.Unix(), "output": []any{
			gin.H{"type": "message", "role": "user", "content": []any{gin.H{"type": "input_text", "text": "[Conversation summary]\n" + text}}},
		}, "usage": tokens})
		b.timing.writtenJSON(c)
		return nil
	}
	var state any
	out := converter.ConvertOpenAIChatCompletionsResponseToOpenAIResponsesNonStream(ctx, gjson.GetBytes(source, "model").String(), source, source, raw, &state)
	out, _ = sjson.SetBytes(out, "model", root["model"])
	c.Data(200, "application/json", out)
	b.timing.writtenJSON(c)
	return nil
}

func streamChat(ctx context.Context, w gin.ResponseWriter, source []byte, reader io.Reader, record *usage.Record, guard *replyGuard) error {
	requested := gjson.GetBytes(source, "model").String()
	scan := bufio.NewScanner(reader)
	scan.Buffer(make([]byte, 64<<10), 4<<20)
	var state any
	limited := false
	completed := false
	send := func(line []byte) error {
		events := converter.ConvertOpenAIChatCompletionsResponseToOpenAIResponses(ctx, requested, source, source, line, &state)
		for _, event := range events {
			if guard != nil && guard.cursor != nil {
				guard.cursor.observe(event)
			}
			if !w.Written() {
				w.Header().Set("Content-Type", "text/event-stream")
				w.Header().Set("X-Accel-Buffering", "no")
			}
			if _, err := w.Write(append(event, '\n', '\n')); err != nil {
				return errUpstream
			}
			w.Flush()
		}
		if bytes.Equal(line, []byte("[DONE]")) && len(events) > 0 {
			completed = true
		}
		return nil
	}
	for scan.Scan() {
		line, ok := bytes.CutPrefix(scan.Bytes(), []byte("data:"))
		if !ok {
			continue
		}
		line = bytes.TrimSpace(line)
		done := bytes.Equal(line, []byte("[DONE]"))
		if !done {
			if !gjson.ValidBytes(line) || gjson.GetBytes(line, "error").IsObject() {
				return errUpstream
			}
			if gjson.GetBytes(line, "usage").IsObject() {
				record.Detail = helps.ParseOpenAIUsage(line)
			}
			if gjson.GetBytes(line, "choices.0.finish_reason").String() == "length" {
				limited = true
			}
		}
		if limited {
			if done {
				if guard != nil && guard.scan.strict {
					return errOutputLimit
				}
				return errLimit
			}
			continue
		}
		var err error
		if guard != nil {
			err = guard.forward(line, done, send)
		} else {
			err = send(line)
		}
		if err != nil {
			return err
		}
		if completed {
			return nil
		}
		if guard != nil && done {
			return errUpstream
		}
	}
	if limited && guard != nil && guard.scan.strict {
		return errOutputLimit
	}
	return errUpstream
}
