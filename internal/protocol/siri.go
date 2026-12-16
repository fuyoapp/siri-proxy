package protocol

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"
)

const (
	// SiriModelID is the response model field expected by iOS for Siri chat & Writing Tools.
	SiriModelID = "qwenapp-apple-tqa"
	// SiriVisionModelID is the response.done model field expected by iOS for Visual Intelligence.
	SiriVisionModelID = "qwenapp-apple-vqa-siri"
	// ImageNotice replaces image parts when vision is disabled.
	ImageNotice = "[图片：当前模型不支持识图，看不到图片内容]"
)

const (
	EventSessionCreated  = "session.created"
	EventResponseCreated = "session.response.created"
	EventChoiceAdded     = "session.response.choices[].added"
	EventItemAdded       = "session.response.choices[].items[].added"
	EventContentAdded    = "session.response.choices[].items[].message.content[].added"
	EventDelta           = "session.response.choices[].items[].message.content[].text.value.delta"
	EventValueDone       = "session.response.choices[].items[].message.content[].text.value.done"
	EventContentDone     = "session.response.choices[].items[].message.content[].done"
	EventItemDone        = "session.response.choices[].items[].done"
	EventChoiceCompleted = "session.response.choices[].completed"
	EventChoiceDone      = "session.response.choices[].done"
	EventResponseDone    = "session.response.done"
)

// SiriRequest mirrors the relevant fields of Apple Intelligence's /v1/sessions/responses payload.
type SiriRequest struct {
	Configuration  *SiriConfiguration  `json:"configuration"`
	ResponseFormat *SiriResponseFormat `json:"response_format"`
	Input          []SiriInputItem     `json:"input"`
	Stream         *bool               `json:"stream"`
}

type SiriConfiguration struct {
	ResponseConfigurationGroupID any `json:"response_configuration_group_id"`
}

type SiriResponseFormat struct {
	Type       string          `json:"type"`
	JSONSchema *SiriJSONSchema `json:"json_schema"`
}

type SiriJSONSchema struct {
	ContentProperty any             `json:"content_property"`
	Name            string          `json:"name,omitempty"`
	Strict          *bool           `json:"strict,omitempty"`
	Schema          json.RawMessage `json:"schema,omitempty"`
}

type SiriInputItem struct {
	Type    string       `json:"type"`
	Message *SiriMessage `json:"message"`
}

type SiriMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type siriContentPart struct {
	Type     string        `json:"type"`
	Text     string        `json:"text"`
	ImageURL *siriImageURL `json:"image_url"`
}

type siriImageURL struct {
	URL string `json:"url"`
}

// Part is an internal normalized message part (either text or image).
type Part struct {
	Type     string // "text" or "image"
	Text     string
	ImageURL string // data:mime;base64,... or http(s)://...
}

// Message is an internal normalized conversation turn.
type Message struct {
	Role  string // "user" or "assistant"
	Parts []Part
}

// RequestMode describes whether the client expects chat ({content,suggestions,summary}) or compose ({body,refinements}).
type RequestMode struct {
	Mode       string // "chat" or "compose"
	ContentKey string // usually "content" or "body"
}

var (
	reComposeGroup = regexp.MustCompile(`(?i)^compose`)
	reWake         = regexp.MustCompile(`(?i)^\s*(?:嘿|hey|hi)\s*siri[,，、\s]*`)
	reRouteVerb    = regexp.MustCompile(`(?i)^(?:帮我|帮忙|麻烦|请|替我|给我|你)?(?:去|来)?(?:问问|问一下|问下|问|请教|询问|告诉|让|叫|请|用|找|跟|对)\s*(?:通义千问|千问|Qwen)(?:大模型)?(?:一下|下|吧|呀|啊)?[,，、:：\s]*(?:帮我|给我|替我|来|去)?\s*`)
	reRouteName    = regexp.MustCompile(`(?i)^(?:通义千问|千问|Qwen)(?:大模型)?(?:[,，、:：]\s*|(?:帮我|帮忙|给我|替我)\s*[,，、:：]?\s*)`)
	reDataURL      = regexp.MustCompile(`^data:([^;,]+);base64,([\s\S]*)$`)
)

// GroupID returns the normalized response_configuration_group_id string.
func (r *SiriRequest) GroupID() string {
	if r == nil || r.Configuration == nil || r.Configuration.ResponseConfigurationGroupID == nil {
		return ""
	}
	switch v := r.Configuration.ResponseConfigurationGroupID.(type) {
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

// ContentProperty returns response_format.json_schema.content_property when it is a string.
func (r *SiriRequest) ContentProperty() string {
	if r == nil || r.ResponseFormat == nil || r.ResponseFormat.JSONSchema == nil {
		return ""
	}
	s, ok := r.ResponseFormat.JSONSchema.ContentProperty.(string)
	if !ok {
		return ""
	}
	return s
}

// DetectRequest classifies a request as "chat" or "compose" and picks the output JSON content key.
func DetectRequest(req *SiriRequest) RequestMode {
	key := req.ContentProperty()
	group := req.GroupID()
	compose := reComposeGroup.MatchString(group) || (key != "" && key != "content")
	mode := "chat"
	contentKey := "content"
	if compose {
		mode = "compose"
		contentKey = "body"
	}
	if key != "" {
		contentKey = key
	}
	return RequestMode{Mode: mode, ContentKey: contentKey}
}

// CleanSpeech removes leading Siri + Qianwen wake/routing phrases from voice-transcribed prompts.
func CleanSpeech(text string) string {
	noWake := strings.TrimLeft(reWake.ReplaceAllString(text, ""), " \t\r\n")
	if loc := reRouteVerb.FindStringIndex(noWake); loc != nil {
		if cleaned := strings.TrimSpace(noWake[loc[1]:]); cleaned != "" {
			return cleaned
		}
	} else if loc := reRouteName.FindStringIndex(noWake); loc != nil {
		if cleaned := strings.TrimSpace(noWake[loc[1]:]); cleaned != "" {
			return cleaned
		}
	}
	if trimmed := strings.TrimSpace(noWake); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(text)
}

// UnwrapReply extracts the plain text from a previous assistant turn if it matches our wrapped JSON shape.
func UnwrapReply(text string) string {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(trimmed, "{") {
		return text
	}
	var obj map[string]any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	if err := dec.Decode(&obj); err != nil {
		return text
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return text
	}
	if body, ok := obj["body"].(string); ok {
		if _, hasRef := obj["refinements"].([]any); hasRef {
			return body
		}
		return text
	}
	if content, ok := obj["content"].(string); ok {
		_, hasSuggestions := obj["suggestions"].([]any)
		_, hasSummary := obj["summary"].(string)
		if hasSuggestions || hasSummary {
			return content
		}
	}
	return text
}

// ParseSiriRequest converts Apple's nested input items into internal messages.
func ParseSiriRequest(req *SiriRequest, clean bool) []Message {
	if req == nil {
		return nil
	}
	var messages []Message
	for _, item := range req.Input {
		if item.Type != "message" || item.Message == nil {
			continue
		}
		role := item.Message.Role
		rawContent := bytes.TrimSpace(item.Message.Content)
		if len(rawContent) == 0 {
			continue
		}

		var rawParts []siriContentPart
		if rawContent[0] == '"' {
			var s string
			if err := json.Unmarshal(rawContent, &s); err == nil {
				rawParts = []siriContentPart{{Type: "text", Text: s}}
			}
		} else if rawContent[0] == '[' {
			_ = json.Unmarshal(rawContent, &rawParts)
		}

		var parts []Part
		for _, p := range rawParts {
			if p.Type == "image_url" {
				if p.ImageURL != nil && isValidImageURL(p.ImageURL.URL) {
					parts = append(parts, Part{Type: "image", ImageURL: p.ImageURL.URL})
				}
				continue
			}
			if strings.TrimSpace(p.Text) != "" {
				val := p.Text
				if role == "assistant" {
					val = UnwrapReply(val)
				} else if clean {
					val = CleanSpeech(val)
				}
				if strings.TrimSpace(val) != "" {
					parts = append(parts, Part{Type: "text", Text: val})
				}
			}
		}
		if len(parts) > 0 {
			normalizedRole := "user"
			if role == "assistant" {
				normalizedRole = "assistant"
			}
			messages = append(messages, Message{Role: normalizedRole, Parts: parts})
		}
	}
	return messages
}

func isValidImageURL(u string) bool {
	if reDataURL.MatchString(u) {
		return true
	}
	return strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")
}

// StripImages replaces image parts with a text placeholder for non-vision models.
func StripImages(messages []Message) []Message {
	out := make([]Message, len(messages))
	for i, m := range messages {
		parts := make([]Part, len(m.Parts))
		for j, p := range m.Parts {
			if p.Type == "image" {
				parts[j] = Part{Type: "text", Text: ImageNotice}
			} else {
				parts[j] = p
			}
		}
		out[i] = Message{Role: m.Role, Parts: parts}
	}
	return out
}

// UserText extracts the first line of the latest user message text, cleaned of wake phrases.
func UserText(messages []Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "user" {
			continue
		}
		for _, p := range messages[i].Parts {
			if p.Type == "text" && !strings.HasPrefix(p.Text, "[图片：") {
				cleaned := CleanSpeech(p.Text)
				firstLine, _, _ := strings.Cut(cleaned, "\n")
				return strings.TrimSpace(firstLine)
			}
		}
		return ""
	}
	return ""
}

// DeriveSummary returns up to 20 runes from the latest user text, or "对话" if empty.
func DeriveSummary(messages []Message) string {
	runes := []rune(UserText(messages))
	if len(runes) == 0 {
		return "对话"
	}
	if len(runes) > 20 {
		return string(runes[:20])
	}
	return string(runes)
}

// SiriStreamWriter streams Apple Intelligence /v1/sessions/responses SSE frames incrementally.
type SiriStreamWriter struct {
	w                 io.Writer
	flusher           http.Flusher
	continueURL       string
	contentKey        string
	existingSessionID string
	now               func() int64
	uuid              func() string

	sessionID  string
	responseID string
	choiceID   string
	createdAt  int64

	head    string
	full    strings.Builder
	started bool
	opened  bool
}

// NewSiriStreamWriter creates a streaming writer for a new /v1/sessions/responses response.
func NewSiriStreamWriter(w io.Writer, continueURL, contentKey string) *SiriStreamWriter {
	return newSiriStreamWriterWithHooks(w, continueURL, contentKey, "", func() int64 { return time.Now().Unix() }, randomUUIDv4)
}

// NewFollowUpStreamWriter creates a streaming writer bound to an existing session ID
// (e.g., POST /v1/sessions/{session_id}/responses).
func NewFollowUpStreamWriter(w io.Writer, continueURL, contentKey, sessionID string) *SiriStreamWriter {
	return newSiriStreamWriterWithHooks(w, continueURL, contentKey, sessionID, func() int64 { return time.Now().Unix() }, randomUUIDv4)
}

func newSiriStreamWriterWithHooks(w io.Writer, continueURL, contentKey, existingSessionID string, now func() int64, uuid func() string) *SiriStreamWriter {
	if contentKey == "" {
		contentKey = "content"
	}
	flusher, _ := w.(http.Flusher)
	return &SiriStreamWriter{
		w:                 w,
		flusher:           flusher,
		continueURL:       continueURL,
		contentKey:        contentKey,
		existingSessionID: existingSessionID,
		now:               now,
		uuid:              uuid,
		head:              "{" + MarshalJSON(contentKey) + `:"`,
	}
}

// SessionID returns the session ID used by this response (valid after Start).
func (s *SiriStreamWriter) SessionID() string {
	return s.sessionID
}

// Start writes the opening SSE events and flushes immediately.
func (s *SiriStreamWriter) Start() error {
	if s.opened {
		return nil
	}
	s.opened = true
	if s.existingSessionID != "" {
		s.sessionID = s.existingSessionID
	} else {
		s.sessionID = "sess_" + s.uuid()
	}
	s.responseID = "resp_" + strings.ReplaceAll(s.uuid(), "-", "")
	s.choiceID = "choice_" + s.uuid()
	s.createdAt = s.now()

	var buf strings.Builder
	if s.existingSessionID == "" {
		buf.WriteString(formatSSEFrame(EventSessionCreated, map[string]any{
			"expires_at":     s.createdAt + 600,
			"expires_after":  map[string]any{"seconds": 600, "anchor": "last_active_at"},
			"last_active_at": s.createdAt,
			"created_at":     s.createdAt,
			"id":             s.sessionID,
			"object":         "session",
		}))
	}
	buf.WriteString(formatSSEFrame(EventResponseCreated, map[string]any{
		"notices":    []any{},
		"session_id": s.sessionID,
		"created_at": s.createdAt,
		"model":      SiriModelID,
		"id":         s.responseID,
		"choices":    []any{},
		"object":     "session.response",
	}))
	buf.WriteString(formatSSEFrame(EventChoiceAdded, map[string]any{
		"index": 0,
		"choice": map[string]any{
			"output":       []any{},
			"id":           s.choiceID,
			"continue_url": s.continueURL,
			"status":       "incomplete",
		},
	}))
	buf.WriteString(formatSSEFrame(EventItemAdded, map[string]any{
		"choice_index": 0,
		"item":         siriMessageItem([]any{}),
		"index":        0,
	}))
	buf.WriteString(formatSSEFrame(EventContentAdded, map[string]any{
		"item_index":   0,
		"choice_index": 0,
		"index":        0,
		"content":      siriTextContent(""),
	}))

	return s.writeAndFlush(buf.String())
}

// Delta writes one incremental text chunk as a JSON-escaped delta frame and flushes immediately.
func (s *SiriStreamWriter) Delta(chunk string) error {
	if chunk == "" {
		return nil
	}
	if !s.opened {
		if err := s.Start(); err != nil {
			return err
		}
	}
	prefix := ""
	if !s.started {
		prefix = s.head
		s.started = true
	}
	fragment := prefix + escapeInner(chunk)
	return s.writeDeltaFragment(fragment)
}

// Finish closes the JSON string payload with trailing members (e.g. suggestions/summary or refinements)
// and emits all closing done/completed events.
func (s *SiriStreamWriter) Finish(rest string, model string) error {
	if !s.opened {
		if err := s.Start(); err != nil {
			return err
		}
	}
	if model == "" {
		model = SiriModelID
	}
	prefix := ""
	if !s.started {
		prefix = s.head
		s.started = true
	}
	tail := prefix + `"` + rest + "}"
	s.full.WriteString(tail)
	fullVal := s.full.String()

	var buf strings.Builder
	buf.WriteString(formatSSEFrame(EventDelta, map[string]any{
		"item_index":    0,
		"choice_index":  0,
		"content_index": 0,
		"delta":         tail,
	}))
	buf.WriteString(formatSSEFrame(EventValueDone, map[string]any{
		"item_index":    0,
		"choice_index":  0,
		"content_index": 0,
		"value":         fullVal,
	}))
	buf.WriteString(formatSSEFrame(EventContentDone, map[string]any{
		"item_index":   0,
		"choice_index": 0,
		"index":        0,
		"content":      siriTextContent(fullVal),
	}))
	msgItem := siriMessageItem([]any{siriTextContent(fullVal)})
	buf.WriteString(formatSSEFrame(EventItemDone, map[string]any{
		"choice_index": 0,
		"item":         msgItem,
		"index":        0,
	}))
	completed := map[string]any{
		"output":       []any{msgItem},
		"moderation":   []any{},
		"id":           s.choiceID,
		"continue_url": s.continueURL,
		"status":       "completed",
	}
	buf.WriteString(formatSSEFrame(EventChoiceCompleted, map[string]any{
		"index":  0,
		"choice": completed,
	}))
	buf.WriteString(formatSSEFrame(EventChoiceDone, map[string]any{
		"index":  0,
		"choice": completed,
	}))
	buf.WriteString(formatSSEFrame(EventResponseDone, map[string]any{
		"notices":    []any{},
		"session_id": s.sessionID,
		"created_at": s.now(),
		"model":      model,
		"id":         s.responseID,
		"choices":    []any{completed},
		"object":     "session.response",
	}))

	return s.writeAndFlush(buf.String())
}

// ChatRest formats the trailing JSON members for Siri chat and Visual Intelligence responses.
func ChatRest(summary string) string {
	return `, "suggestions":["", "", ""], "summary": ` + MarshalJSON(summary)
}

// ComposeRest formats the trailing JSON members for Writing Tools responses.
func ComposeRest(refinements []string) string {
	parts := make([]string, len(refinements))
	for i, item := range refinements {
		parts[i] = MarshalJSON(item)
	}
	return `, "refinements":[` + strings.Join(parts, ", ") + `]`
}

// MarshalJSON encodes v without HTML-escaping '<', '>', '&', matching JS JSON.stringify.
func MarshalJSON(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(buf.String(), "\n")
}

func (s *SiriStreamWriter) writeDeltaFragment(fragment string) error {
	s.full.WriteString(fragment)
	frame := formatSSEFrame(EventDelta, map[string]any{
		"item_index":    0,
		"choice_index":  0,
		"content_index": 0,
		"delta":         fragment,
	})
	return s.writeAndFlush(frame)
}

func (s *SiriStreamWriter) writeAndFlush(data string) error {
	if _, err := io.WriteString(s.w, data); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

func siriTextContent(value string) map[string]any {
	return map[string]any{
		"text": map[string]any{
			"annotations": []any{},
			"value":       value,
		},
		"type": "text",
	}
}

func siriMessageItem(content []any) map[string]any {
	return map[string]any{
		"type": "message",
		"message": map[string]any{
			"role":    "assistant",
			"content": content,
		},
	}
}

func formatSSEFrame(name string, payload any) string {
	wrapped := map[string]any{
		name:   payload,
		"type": name,
	}
	return "event: " + name + "\ndata: " + MarshalJSON(wrapped) + "\n\n"
}

func escapeInner(text string) string {
	encoded := MarshalJSON(text)
	if len(encoded) < 2 {
		return ""
	}
	return encoded[1 : len(encoded)-1]
}

func randomUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
