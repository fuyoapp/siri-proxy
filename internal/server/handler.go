package server

import (
	"compress/gzip"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"siri-proxy/internal/config"
	"siri-proxy/internal/protocol"
	"siri-proxy/internal/session"
	"siri-proxy/internal/upstream"
)

const maxRequestBodyBytes = 16 * 1024 * 1024 // 16 MB for high-res Visual Intelligence photos

// Server wires HTTP routes to the Apple Intelligence streaming protocol translator.
type Server struct {
	cfg      config.Config
	upstream *upstream.Client
	sessions *session.Store
	logger   *slog.Logger
	now      func() time.Time
}

// New constructs a Server with the given config, upstream client, and logger.
func New(cfg config.Config, upstreamClient *upstream.Client, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		cfg:      cfg,
		upstream: upstreamClient,
		sessions: session.NewStore(session.DefaultTTL),
		logger:   logger,
		now:      time.Now,
	}
}

// Routes returns the HTTP handler tree wrapped with access logging.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/v1/sessions/responses", func(w http.ResponseWriter, r *http.Request) {
		s.handleSessionsResponses(w, r, "")
	})
	mux.HandleFunc("/v1/sessions/", s.handleSessionSubpath)
	return s.withAccessLog(mux)
}

func (s *Server) handleSessionSubpath(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/v1/sessions/")
	parts := strings.Split(strings.Trim(sub, "/"), "/")

	if len(parts) == 2 && parts[0] != "" && parts[1] == "responses" {
		s.handleSessionsResponses(w, r, parts[0])
		return
	}

	if len(parts) == 1 && parts[0] != "" && r.Method == http.MethodDelete {
		if !s.authorize(r) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		s.sessions.Delete(parts[0])
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, protocol.MarshalJSON(map[string]any{
			"id":      parts[0],
			"object":  "session.deleted",
			"deleted": true,
		})+"\n")
		return
	}

	s.logger.Warn("unhandled sessions subpath", "method", r.Method, "path", r.URL.Path)
	writeJSONError(w, http.StatusNotFound, "not found")
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	if r.status == 0 {
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func (s *Server) withAccessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w}
		s.logger.Info("incoming request",
			"method", r.Method,
			"path", r.URL.Path,
			"remote", r.RemoteAddr,
			"ua", r.Header.Get("User-Agent"),
			"content_encoding", r.Header.Get("Content-Encoding"),
		)
		next.ServeHTTP(rec, r)
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		s.logger.Info("request finished",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"ms", time.Since(start).Milliseconds(),
		)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = io.WriteString(w, `{"status":"ok"}`+"\n")
	}
}

func (s *Server) handleSessionsResponses(w http.ResponseWriter, r *http.Request, sessionID string) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.authorize(r) {
		s.logger.Warn("unauthorized request",
			"remote", r.RemoteAddr,
			"has_auth_header", r.Header.Get("Authorization") != "",
			"has_proxy_token_header", r.Header.Get("X-Proxy-Token") != "",
		)
		writeJSONError(w, http.StatusUnauthorized, "unauthorized")
		return
	}

	body, err := readRequestBody(w, r)
	if err != nil {
		s.logger.Warn("failed to read request body", "err", err)
		writeJSONError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	var req protocol.SiriRequest
	if err := json.Unmarshal(body, &req); err != nil {
		s.logger.Warn("failed to parse Siri JSON request", "err", err)
		writeJSONError(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}

	mode := protocol.DetectRequest(&req)
	feature := protocol.IdentifyFeature(r.Header.Get("User-Agent"), &req)
	messages := protocol.ParseSiriRequest(&req, feature == "chat")

	var restoredHistory int
	if sessionID != "" {
		if prev, ok := s.sessions.Get(sessionID); ok {
			if req.GroupID() == "" && req.ContentProperty() == "" {
				mode = prev.Mode
				if strings.TrimSpace(r.Header.Get("User-Agent")) == "" {
					feature = prev.Feature
				}
			}
			if !session.HasAssistantTurn(messages) && len(prev.Messages) > 0 {
				restoredHistory = len(prev.Messages)
				combined := make([]protocol.Message, 0, len(prev.Messages)+len(messages))
				combined = append(combined, prev.Messages...)
				combined = append(combined, messages...)
				messages = combined
			}
		}
	}

	s.logger.Info("parsed siri request",
		"session_id", sessionID,
		"feature", feature,
		"mode", mode.Mode,
		"content_key", mode.ContentKey,
		"group_id", req.GroupID(),
		"msg_count", len(messages),
		"restored_history", restoredHistory,
	)
	s.logger.Debug("siri request schema",
		"session_id", sessionID,
		"response_format", protocol.MarshalJSON(req.ResponseFormat),
	)
	if len(messages) == 0 {
		s.logger.Warn("no valid messages in Siri request", "feature", feature, "mode", mode.Mode)
		writeJSONError(w, http.StatusBadRequest, "no valid input messages")
		return
	}

	started := s.now()
	switch {
	case mode.Mode == "compose":
		s.handleCompose(w, r, sessionID, mode, feature, messages, started)
	case feature == "vision":
		s.handleVision(w, r, sessionID, mode, messages, started)
	default:
		s.handleChat(w, r, sessionID, mode, messages, started)
	}
}

func (s *Server) newStreamWriter(w http.ResponseWriter, contentKey, sessionID string) *protocol.SiriStreamWriter {
	if sessionID != "" {
		return protocol.NewFollowUpStreamWriter(w, s.cfg.ContinueURL, contentKey, sessionID)
	}
	return protocol.NewSiriStreamWriter(w, s.cfg.ContinueURL, contentKey)
}

func (s *Server) saveSessionTurn(sessionID, feature string, mode protocol.RequestMode, messages []protocol.Message, assistantReply string) {
	if sessionID == "" || strings.TrimSpace(assistantReply) == "" {
		return
	}
	updated := make([]protocol.Message, 0, len(messages)+1)
	updated = append(updated, messages...)
	updated = append(updated, protocol.Message{
		Role:  "assistant",
		Parts: []protocol.Part{{Type: "text", Text: assistantReply}},
	})
	s.sessions.Save(sessionID, feature, mode, updated)
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request, sessionID string, mode protocol.RequestMode, messages []protocol.Message, started time.Time) {
	model := s.cfg.ModelName
	summary := protocol.DeriveSummary(messages)
	input := messages
	if !s.cfg.VisionEnabled {
		input = protocol.StripImages(messages)
	}
	system := protocol.AppendCurrentTime(s.cfg.SystemPrompt, started, s.cfg.Location, s.cfg.TimezoneName)

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	stream, err := s.upstream.OpenStream(ctx, model, system, input)
	if err != nil {
		s.logger.Warn("chat upstream error", "model", model, "err", err)
		s.writeErrorSSE(w, sessionID, "content", protocol.ChatRest(summary), protocol.SiriModelID, formatUserError(model, err))
		return
	}
	defer stream.Close()

	setSSEHeaders(w)
	sw := s.newStreamWriter(w, "content", sessionID)
	if err := sw.Start(); err != nil {
		s.logger.Warn("chat write start failed", "err", err)
		return
	}

	var replyBuf strings.Builder
	var chars int
	var firstToken time.Duration
	streamErr := stream.Consume(func(chunk string) error {
		if chars == 0 {
			firstToken = time.Since(started)
		}
		chars += len([]rune(chunk))
		replyBuf.WriteString(chunk)
		return sw.Delta(chunk)
	})

	if streamErr != nil && r.Context().Err() == nil {
		s.logger.Warn("chat mid-stream error", "model", model, "chars", chars, "err", streamErr)
		if chars == 0 {
			_ = sw.Delta(formatUserError(model, streamErr))
		} else {
			_ = sw.Delta("\n\n[流式传输中断：" + streamErr.Error() + "]")
		}
	} else if chars == 0 {
		_ = sw.Delta(formatPlainError(model, "模型没有返回内容。"))
	} else if streamErr == nil {
		s.saveSessionTurn(sw.SessionID(), "chat", mode, messages, replyBuf.String())
	}

	if err := sw.Finish(protocol.ChatRest(summary), protocol.SiriModelID); err != nil {
		s.logger.Warn("chat write finish failed", "err", err)
	}
	s.logger.Info("chat completed",
		"session_id", sw.SessionID(),
		"model", model,
		"ttft_ms", firstToken.Milliseconds(),
		"total_ms", time.Since(started).Milliseconds(),
		"chars", chars,
		"client_err", r.Context().Err(),
	)
}

func (s *Server) handleVision(w http.ResponseWriter, r *http.Request, sessionID string, mode protocol.RequestMode, messages []protocol.Message, started time.Time) {
	model := s.cfg.VisionModelName
	if !s.cfg.VisionEnabled {
		msg := strings.Join([]string{
			"当前服务未开启识图能力",
			"模型：" + model,
			"请在服务端配置支持多模态的 VISION_MODEL_NAME 并将 VISION_ENABLED 设为 true。",
		}, "\n")
		s.writeErrorSSE(w, sessionID, "content", protocol.ChatRest("视觉智能"), protocol.SiriVisionModelID, msg)
		return
	}

	system := protocol.AppendCurrentTime(s.cfg.VisionPrompt, started, s.cfg.Location, s.cfg.TimezoneName)

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	stream, err := s.upstream.OpenStream(ctx, model, system, messages)
	if err != nil {
		s.logger.Warn("vision upstream error", "model", model, "err", err)
		s.writeErrorSSE(w, sessionID, "content", protocol.ChatRest("视觉智能"), protocol.SiriVisionModelID, formatUserError(model, err))
		return
	}
	defer stream.Close()

	setSSEHeaders(w)
	sw := s.newStreamWriter(w, "content", sessionID)
	if err := sw.Start(); err != nil {
		s.logger.Warn("vision write start failed", "err", err)
		return
	}

	var replyBuf strings.Builder
	var chars int
	var firstToken time.Duration
	streamErr := stream.Consume(func(chunk string) error {
		if chars == 0 {
			firstToken = time.Since(started)
		}
		chars += len([]rune(chunk))
		replyBuf.WriteString(chunk)
		return sw.Delta(chunk)
	})

	if streamErr != nil && r.Context().Err() == nil {
		s.logger.Warn("vision mid-stream error", "model", model, "chars", chars, "err", streamErr)
		if chars == 0 {
			_ = sw.Delta(formatUserError(model, streamErr))
		} else {
			_ = sw.Delta("\n\n[流式传输中断：" + streamErr.Error() + "]")
		}
	} else if chars == 0 {
		_ = sw.Delta(formatPlainError(model, "模型没有返回内容。"))
	} else if streamErr == nil {
		s.saveSessionTurn(sw.SessionID(), "vision", mode, messages, replyBuf.String())
	}

	summary := protocol.VisionSummary(replyBuf.String())
	if err := sw.Finish(protocol.ChatRest(summary), protocol.SiriVisionModelID); err != nil {
		s.logger.Warn("vision write finish failed", "err", err)
	}
	s.logger.Info("vision completed",
		"session_id", sw.SessionID(),
		"model", model,
		"ttft_ms", firstToken.Milliseconds(),
		"total_ms", time.Since(started).Milliseconds(),
		"chars", chars,
		"client_err", r.Context().Err(),
	)
}

func (s *Server) handleCompose(w http.ResponseWriter, r *http.Request, sessionID string, mode protocol.RequestMode, feature string, messages []protocol.Message, started time.Time) {
	model := s.cfg.ComposeModelName
	input := messages
	if !s.cfg.VisionEnabled {
		input = protocol.StripImages(messages)
	}
	system := protocol.AppendCurrentTime(protocol.ComposeSystem(s.cfg.ComposePrompt), started, s.cfg.Location, s.cfg.TimezoneName)

	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout)
	defer cancel()

	stream, err := s.upstream.OpenStream(ctx, model, system, input)
	if err != nil {
		s.logger.Warn("compose upstream error", "model", model, "err", err)
		s.writeErrorSSE(w, sessionID, mode.ContentKey, protocol.ComposeRest(protocol.BlankRefinements), protocol.SiriModelID, formatUserError(model, err))
		return
	}
	defer stream.Close()

	setSSEHeaders(w)
	sw := s.newStreamWriter(w, mode.ContentKey, sessionID)
	if err := sw.Start(); err != nil {
		s.logger.Warn("compose write start failed", "err", err)
		return
	}

	var bodyBuf strings.Builder
	var chars int
	var firstToken time.Duration
	filter := protocol.NewComposeStreamFilter(func(bodyChunk string) error {
		if chars == 0 {
			firstToken = time.Since(started)
		}
		chars += len([]rune(bodyChunk))
		bodyBuf.WriteString(bodyChunk)
		return sw.Delta(bodyChunk)
	})

	streamErr := stream.Consume(func(chunk string) error {
		return filter.Write(chunk)
	})

	emitted, refinements, finishErr := filter.Finish()
	if streamErr != nil && r.Context().Err() == nil {
		s.logger.Warn("compose mid-stream error", "model", model, "chars", chars, "err", streamErr)
		if !emitted {
			_ = sw.Delta(formatUserError(model, streamErr))
			refinements = protocol.BlankRefinements
		} else {
			_ = sw.Delta("\n\n[流式传输中断：" + streamErr.Error() + "]")
		}
	} else if finishErr == nil && !emitted {
		_ = sw.Delta(formatPlainError(model, "模型没有返回内容。"))
		refinements = protocol.BlankRefinements
	} else if streamErr == nil && finishErr == nil {
		s.saveSessionTurn(sw.SessionID(), feature, mode, messages, bodyBuf.String())
	}

	if err := sw.Finish(protocol.ComposeRest(refinements), protocol.SiriModelID); err != nil {
		s.logger.Warn("compose write finish failed", "err", err)
	}
	s.logger.Info("compose completed",
		"session_id", sw.SessionID(),
		"model", model,
		"ttft_ms", firstToken.Milliseconds(),
		"total_ms", time.Since(started).Milliseconds(),
		"chars", chars,
		"refinements_count", len(refinements),
		"client_err", r.Context().Err(),
	)
	s.logger.Debug("compose refinements",
		"session_id", sw.SessionID(),
		"refinements", refinements,
	)
}

func (s *Server) authorize(r *http.Request) bool {
	if s.cfg.AllowUnauthenticated && s.cfg.AuthToken == "" {
		return true
	}
	token := config.TrimBearer(r.Header.Get("Authorization"))
	if token == "" {
		token = strings.TrimSpace(r.Header.Get("X-Proxy-Token"))
	}
	if len(token) != len(s.cfg.AuthToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(s.cfg.AuthToken)) == 1
}

func (s *Server) writeErrorSSE(w http.ResponseWriter, sessionID, contentKey, rest, model, text string) {
	setSSEHeaders(w)
	sw := s.newStreamWriter(w, contentKey, sessionID)
	_ = sw.Start()
	_ = sw.Delta(text)
	_ = sw.Finish(rest, model)
}

func setSSEHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, protocol.MarshalJSON(map[string]string{"error": message})+"\n")
}

func readRequestBody(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	limited := http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer limited.Close()

	var reader io.Reader = limited
	if strings.EqualFold(strings.TrimSpace(r.Header.Get("Content-Encoding")), "gzip") {
		gz, err := gzip.NewReader(limited)
		if err != nil {
			return nil, fmt.Errorf("gzip decode: %w", err)
		}
		defer gz.Close()
		reader = io.LimitReader(gz, maxRequestBodyBytes+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, err
	}
	if len(data) > maxRequestBodyBytes {
		return nil, fmt.Errorf("request body too large")
	}
	return data, nil
}

func formatUserError(model string, err error) string {
	lines := []string{
		"请求失败",
		"模型：" + model,
		"原因：" + err.Error(),
	}
	if upstream.IsImageRejected(err) {
		lines = append(lines, "提示：当前模型可能不支持识图，请配置支持多模态的 VISION_MODEL_NAME 或 MODEL_NAME。")
	}
	return strings.Join(lines, "\n")
}

func formatPlainError(model, reason string) string {
	return strings.Join([]string{
		"请求失败",
		"模型：" + model,
		"原因：" + reason,
	}, "\n")
}
