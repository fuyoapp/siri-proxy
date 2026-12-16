package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"siri-proxy/internal/config"
	"siri-proxy/internal/protocol"
)

// Error represents an error returned by the upstream LLM API.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	return e.Message
}

var reImageRejected = regexp.MustCompile(`(?i)image|vision|multimodal|multi-modal|input_image|图`)

// IsImageRejected reports whether err indicates the upstream model rejected an image input.
func IsImageRejected(err error) bool {
	var ue *Error
	if !errors.As(err, &ue) {
		return false
	}
	switch ue.Status {
	case 400, 415, 422:
		return reImageRejected.MatchString(ue.Message)
	default:
		return false
	}
}

// Client calls an OpenAI-compatible /chat/completions endpoint with streaming enabled.
type Client struct {
	cfg        config.Config
	httpClient *http.Client
}

// NewClient constructs an OpenAI-compatible streaming upstream client.
func NewClient(cfg config.Config, httpClient *http.Client) *Client {
	if httpClient == nil {
		httpClient = &http.Client{
			// Per-request context deadline controls total SSE stream lifetime cleanly.
			Transport: http.DefaultTransport,
		}
	}
	return &Client{cfg: cfg, httpClient: httpClient}
}

// Stream wraps an open HTTP 200 response from the upstream LLM API.
type Stream struct {
	resp *http.Response
}

func (s *Stream) Close() error {
	if s == nil || s.resp == nil || s.resp.Body == nil {
		return nil
	}
	return s.resp.Body.Close()
}

// OpenStream sends a streaming /chat/completions request and validates the HTTP status.
func (c *Client) OpenStream(ctx context.Context, model, system string, messages []protocol.Message) (*Stream, error) {
	payload := buildOpenAIRequest(c.cfg, model, system, messages)
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("编码上游请求失败：%w", err)
	}

	endpoint := strings.TrimRight(c.cfg.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("构造上游请求失败：%w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream, application/json")
	req.Header.Set("User-Agent", c.cfg.UpstreamUserAgent)
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接上游服务失败：%w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		defer resp.Body.Close()
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		return nil, &Error{
			Status:  resp.StatusCode,
			Message: fmt.Sprintf("HTTP %d：%s", resp.StatusCode, extractErrorMessage(errBody)),
		}
	}

	return &Stream{resp: resp}, nil
}

// Consume reads text deltas from either an SSE stream or a single non-streaming JSON fallback response.
func (s *Stream) Consume(onDelta func(string) error) error {
	br := bufio.NewReaderSize(s.resp.Body, 64*1024)

	var firstByte byte
	for {
		b, err := br.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if b == ' ' || b == '\t' || b == '\r' || b == '\n' {
			continue
		}
		firstByte = b
		if err := br.UnreadByte(); err != nil {
			return err
		}
		break
	}

	if firstByte == '{' {
		return consumeSingleJSON(br, onDelta)
	}
	return consumeSSE(br, onDelta)
}

func consumeSingleJSON(r io.Reader, onDelta func(string) error) error {
	raw, err := io.ReadAll(io.LimitReader(r, 8*1024*1024))
	if err != nil {
		return err
	}
	text, err := extractChunkText(raw)
	if err != nil {
		return err
	}
	if text != "" {
		return onDelta(text)
	}
	return nil
}

func consumeSSE(br *bufio.Reader, onDelta func(string) error) error {
	var dataLines []string

	flushEvent := func() (done bool, err error) {
		if len(dataLines) == 0 {
			return false, nil
		}
		payload := strings.TrimSpace(strings.Join(dataLines, "\n"))
		dataLines = dataLines[:0]
		if payload == "" {
			return false, nil
		}
		if payload == "[DONE]" {
			return true, nil
		}
		text, err := extractChunkText([]byte(payload))
		if err != nil {
			return false, err
		}
		if text != "" {
			if err := onDelta(text); err != nil {
				return false, err
			}
		}
		return false, nil
	}

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				done, ferr := flushEvent()
				if ferr != nil {
					return ferr
				}
				if done {
					return nil
				}
			} else if strings.HasPrefix(trimmed, "data:") {
				val := strings.TrimPrefix(trimmed, "data:")
				if strings.HasPrefix(val, " ") {
					val = val[1:]
				}
				dataLines = append(dataLines, val)
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				_, ferr := flushEvent()
				return ferr
			}
			return err
		}
	}
}

type openAIChunk struct {
	Error   json.RawMessage `json:"error"`
	Choices []struct {
		Delta struct {
			Content any `json:"content"`
		} `json:"delta"`
		Message struct {
			Content any `json:"content"`
		} `json:"message"`
		Text string `json:"text"`
	} `json:"choices"`
}

func extractChunkText(raw []byte) (string, error) {
	var chunk openAIChunk
	if err := json.Unmarshal(raw, &chunk); err != nil {
		return "", nil
	}
	if len(chunk.Error) > 0 && string(bytes.TrimSpace(chunk.Error)) != "null" {
		return "", &Error{Message: extractErrorMessage(raw)}
	}
	if len(chunk.Choices) == 0 {
		return "", nil
	}
	c := chunk.Choices[0]
	if text := extractAnyContent(c.Delta.Content); text != "" {
		return text, nil
	}
	if text := extractAnyContent(c.Message.Content); text != "" {
		return text, nil
	}
	return c.Text, nil
}

func extractAnyContent(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case []any:
		var sb strings.Builder
		for _, item := range val {
			if m, ok := item.(map[string]any); ok {
				if t, ok := m["text"].(string); ok {
					sb.WriteString(t)
				}
			}
		}
		return sb.String()
	default:
		return ""
	}
}

func buildOpenAIRequest(cfg config.Config, model, system string, messages []protocol.Message) map[string]any {
	outMsgs := make([]map[string]any, 0, len(messages)+1)
	if strings.TrimSpace(system) != "" {
		outMsgs = append(outMsgs, map[string]any{
			"role":    "system",
			"content": system,
		})
	}
	for _, m := range messages {
		outMsgs = append(outMsgs, map[string]any{
			"role":    m.Role,
			"content": toOpenAIContent(m.Parts),
		})
	}

	req := map[string]any{
		"model":    model,
		"stream":   true,
		"messages": outMsgs,
	}
	if cfg.MaxTokens > 0 {
		req[cfg.MaxTokensField] = cfg.MaxTokens
	}
	return req
}

func toOpenAIContent(parts []protocol.Part) any {
	hasImage := false
	for _, p := range parts {
		if p.Type == "image" {
			hasImage = true
			break
		}
	}
	if !hasImage {
		texts := make([]string, 0, len(parts))
		for _, p := range parts {
			texts = append(texts, p.Text)
		}
		return strings.Join(texts, "\n")
	}
	blocks := make([]map[string]any, 0, len(parts))
	for _, p := range parts {
		if p.Type == "image" {
			blocks = append(blocks, map[string]any{
				"type": "image_url",
				"image_url": map[string]any{
					"url": p.ImageURL,
				},
			})
		} else {
			blocks = append(blocks, map[string]any{
				"type": "text",
				"text": p.Text,
			})
		}
	}
	return blocks
}

func extractErrorMessage(body []byte) string {
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return "（没有返回错误内容）"
	}
	var obj map[string]any
	if err := json.Unmarshal(body, &obj); err == nil {
		for _, key := range []string{"error", "message", "detail"} {
			if val, ok := obj[key]; ok && val != nil {
				switch v := val.(type) {
				case string:
					if strings.TrimSpace(v) != "" {
						return clampRunes(collapseSpaces(v), 200)
					}
				case map[string]any:
					if msg, ok := v["message"].(string); ok && strings.TrimSpace(msg) != "" {
						return clampRunes(collapseSpaces(msg), 200)
					}
					return clampRunes(collapseSpaces(protocol.MarshalJSON(v)), 200)
				}
			}
		}
	}
	return clampRunes(collapseSpaces(trimmed), 200)
}

func collapseSpaces(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func clampRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[:limit])
}
