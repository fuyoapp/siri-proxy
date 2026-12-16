package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"siri-proxy/internal/config"
	"siri-proxy/internal/protocol"
	"siri-proxy/internal/upstream"
)

type parsedFrame struct {
	Event string
	Data  map[string]any
}

func parseSSEFrames(t *testing.T, raw string) []parsedFrame {
	t.Helper()
	var frames []parsedFrame
	blocks := strings.Split(strings.TrimSpace(raw), "\n\n")
	for _, block := range blocks {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var ev, dataStr string
		for _, line := range strings.Split(block, "\n") {
			if strings.HasPrefix(line, "event: ") {
				ev = strings.TrimPrefix(line, "event: ")
			} else if strings.HasPrefix(line, "data: ") {
				dataStr = strings.TrimPrefix(line, "data: ")
			}
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(dataStr), &data); err != nil {
			t.Fatalf("failed to parse SSE data JSON %q: %v", dataStr, err)
		}
		frames = append(frames, parsedFrame{Event: ev, Data: data})
	}
	return frames
}

func joinSSEDeltas(t *testing.T, frames []parsedFrame) (string, map[string]any, int) {
	t.Helper()
	var sb strings.Builder
	count := 0
	for _, f := range frames {
		if f.Event == protocol.EventDelta {
			inner := f.Data[protocol.EventDelta].(map[string]any)
			sb.WriteString(inner["delta"].(string))
			count++
		}
	}
	raw := sb.String()
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		t.Fatalf("joined deltas is not valid JSON %q: %v", raw, err)
	}
	return raw, obj, count
}

func testConfig(upstreamURL string) config.Config {
	loc := time.FixedZone("Asia/Shanghai", 8*3600)
	return config.Config{
		ListenAddr:        ":0",
		BaseURL:           config.NormalizeBaseURL(upstreamURL),
		APIKey:            "sk-test-key",
		ModelName:         "test-chat-model",
		ComposeModelName:  "test-compose-model",
		VisionModelName:   "test-vision-model",
		VisionEnabled:     true,
		AuthToken:         "secret-proxy-token",
		MaxTokensField:    "max_tokens",
		RequestTimeout:    10 * time.Second,
		SystemPrompt:      protocol.DefaultSystemPrompt,
		ComposePrompt:     protocol.DefaultComposePrompt,
		VisionPrompt:      protocol.DefaultVisionPrompt,
		ContinueURL:       "https://example.test",
		Location:          loc,
		TimezoneName:      "Asia/Shanghai",
		LogLevel:          slog.LevelError,
		UpstreamUserAgent: "SiriProxy-Test/1.0",
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestAuthAndHealthz(t *testing.T) {
	cfg := testConfig("http://127.0.0.1:1")
	srv := New(cfg, upstream.NewClient(cfg, nil), discardLogger())
	ts := httptest.NewServer(srv.Routes())
	defer ts.Close()

	res, err := http.Get(ts.URL + "/healthz")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on /healthz, got %v %v", res, err)
	}
	res.Body.Close()

	res, err = http.Post(ts.URL+"/v1/sessions/responses", "application/json", strings.NewReader(`{}`))
	if err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 without token, got status=%d err=%v", res.StatusCode, err)
	}
	res.Body.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/v1/sessions/responses", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer wrong")
	res, err = http.DefaultClient.Do(req)
	if err != nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong token, got status=%d err=%v", res.StatusCode, err)
	}
	res.Body.Close()
}

func TestEndToEndTrueStreamingChat(t *testing.T) {
	releaseSecondChunk := make(chan struct{})
	var gotUpstreamReq map[string]any
	var gotUpstreamAuth string

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUpstreamAuth = r.Header.Get("Authorization")
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &gotUpstreamReq)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)

		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"第一段\"}}]}\n\n")
		flusher.Flush()

		<-releaseSecondChunk
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"第二段\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstreamSrv.Close()

	cfg := testConfig(upstreamSrv.URL)
	srv := New(cfg, upstream.NewClient(cfg, upstreamSrv.Client()), discardLogger())
	proxySrv := httptest.NewServer(srv.Routes())
	defer proxySrv.Close()

	payload := `{
		"configuration": {"response_configuration_group_id": "siri.multimodal.noRTI"},
		"response_format": {"type": "json_schema", "json_schema": {"content_property": "content"}},
		"input": [{"type": "message", "message": {"role": "user", "content": [{"type": "text", "text": "嘿 Siri 帮我问千问今天天气怎么样"}]}}],
		"stream": true
	}`
	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/sessions/responses", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Siri (iPhone - Version 27.3.0)")
	req.Header.Set("Authorization", "Bearer secret-proxy-token")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if resp.Header.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("expected X-Accel-Buffering: no")
	}

	reader := bufio.NewReader(resp.Body)
	var allRaw strings.Builder
	sawFirstDelta := false
	for {
		line, err := reader.ReadString('\n')
		allRaw.WriteString(line)
		if strings.Contains(line, "第一段") && !sawFirstDelta {
			sawFirstDelta = true
			close(releaseSecondChunk)
		}
		if err != nil {
			if err == io.EOF {
				break
			}
			t.Fatal(err)
		}
	}
	if !sawFirstDelta {
		t.Fatalf("did not receive first delta incrementally")
	}

	frames := parseSSEFrames(t, allRaw.String())
	raw, parsed, _ := joinSSEDeltas(t, frames)
	if parsed["content"] != "第一段第二段" {
		t.Fatalf("unexpected content: %v", parsed["content"])
	}
	if parsed["summary"] != "今天天气怎么样" {
		t.Fatalf("expected cleaned summary, got %v", parsed["summary"])
	}
	if !strings.HasSuffix(raw, `", "suggestions":["", "", ""], "summary": "今天天气怎么样"}`) {
		t.Fatalf("unexpected tail: %s", raw)
	}
	if gotUpstreamAuth != "Bearer sk-test-key" {
		t.Fatalf("expected upstream API key auth, got %q", gotUpstreamAuth)
	}
	if gotUpstreamReq["model"] != "test-chat-model" || gotUpstreamReq["stream"] != true {
		t.Fatalf("unexpected upstream request: %#v", gotUpstreamReq)
	}
	msgs := gotUpstreamReq["messages"].([]any)
	userMsg := msgs[1].(map[string]any)
	if userMsg["content"] != "今天天气怎么样" {
		t.Fatalf("expected cleaned user text sent to upstream, got %#v", userMsg["content"])
	}
}

func TestEndToEndComposeStreaming(t *testing.T) {
	var gotModel string
	var gotSystem string

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body["model"].(string)
		gotSystem = body["messages"].([]any)[0].(map[string]any)["content"].(string)

		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		chunks := []string{"尊敬的", "老板：\n我想请假一天。", "\n@", "@@\n", "1. 改成更简短的版本\n", "- 换成更正式的语气\n", "「改成要点列表」"}
		for _, c := range chunks {
			fmt.Fprintf(w, "data: %s\n\n", protocol.MarshalJSON(map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": c}}},
			}))
			flusher.Flush()
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
	}))
	defer upstreamSrv.Close()

	cfg := testConfig(upstreamSrv.URL)
	srv := New(cfg, upstream.NewClient(cfg, upstreamSrv.Client()), discardLogger())
	proxySrv := httptest.NewServer(srv.Routes())
	defer proxySrv.Close()

	payload := `{
		"configuration": {"response_configuration_group_id": "compose_none"},
		"response_format": {"type": "json_schema", "json_schema": {"content_property": "body"}},
		"input": [{"type": "message", "message": {"role": "user", "content": [{"type": "text", "text": "写一封请假邮件"}]}}],
		"stream": true
	}`
	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/sessions/responses", strings.NewReader(payload))
	req.Header.Set("User-Agent", "WritingTools (iPhone - Version 27.3.0)")
	req.Header.Set("Authorization", "Bearer secret-proxy-token")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if gotModel != "test-compose-model" {
		t.Fatalf("expected compose model, got %q", gotModel)
	}
	if !strings.Contains(gotSystem, "另起一行只写 @@@") {
		t.Fatalf("expected compose format instruction in system prompt")
	}

	frames := parseSSEFrames(t, string(body))
	raw, parsed, _ := joinSSEDeltas(t, frames)
	wantRaw := `{"body":"尊敬的老板：\n我想请假一天。", "refinements":["改成更简短的版本", "换成更正式的语气", "改成要点列表"]}`
	if raw != wantRaw {
		t.Fatalf("compose raw mismatch:\ngot:  %s\nwant: %s", raw, wantRaw)
	}
	if parsed["body"] != "尊敬的老板：\n我想请假一天。" {
		t.Fatalf("unexpected body: %v", parsed["body"])
	}
}

func TestEndToEndVisionStreamingAndGzipRequest(t *testing.T) {
	var gotModel string
	var gotImageURL string

	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotModel = body["model"].(string)
		userParts := body["messages"].([]any)[1].(map[string]any)["content"].([]any)
		gotImageURL = userParts[0].(map[string]any)["image_url"].(map[string]any)["url"].(string)

		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"这是一只**橘猫**。\"}}]}\n\n")
		fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"它正在晒太阳。\"}}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstreamSrv.Close()

	cfg := testConfig(upstreamSrv.URL)
	srv := New(cfg, upstream.NewClient(cfg, upstreamSrv.Client()), discardLogger())
	proxySrv := httptest.NewServer(srv.Routes())
	defer proxySrv.Close()

	payload := `{
		"configuration": {"response_configuration_group_id": "siri.visualIntelligenceCamera"},
		"response_format": {"type": "json_schema", "json_schema": {"content_property": "content"}},
		"input": [{"type": "message", "message": {"role": "user", "content": [{"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,AAAA"}}]}}],
		"stream": true
	}`
	var gzBuf bytes.Buffer
	gz := gzip.NewWriter(&gzBuf)
	_, _ = gz.Write([]byte(payload))
	_ = gz.Close()

	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/sessions/responses", &gzBuf)
	req.Header.Set("Content-Encoding", "gzip")
	req.Header.Set("User-Agent", "VisualIntelligence (iPhone - Version 27.3.0)")
	req.Header.Set("X-Proxy-Token", "secret-proxy-token")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if gotModel != "test-vision-model" {
		t.Fatalf("expected vision model, got %q", gotModel)
	}
	if gotImageURL != "data:image/jpeg;base64,AAAA" {
		t.Fatalf("expected data URL forwarded, got %q", gotImageURL)
	}

	frames := parseSSEFrames(t, string(body))
	_, parsed, _ := joinSSEDeltas(t, frames)
	if parsed["content"] != "这是一只**橘猫**。它正在晒太阳。" {
		t.Fatalf("unexpected vision content: %v", parsed["content"])
	}
	if parsed["summary"] != "这是一只橘猫" {
		t.Fatalf("expected stripped first-sentence summary, got %v", parsed["summary"])
	}
	if frames[1].Data[protocol.EventResponseCreated].(map[string]any)["model"] != protocol.SiriModelID {
		t.Fatalf("created model must stay %s", protocol.SiriModelID)
	}
	if frames[len(frames)-1].Data[protocol.EventResponseDone].(map[string]any)["model"] != protocol.SiriVisionModelID {
		t.Fatalf("done model must be %s", protocol.SiriVisionModelID)
	}
}

func TestUpstreamErrorAndNonStreamJSONFallback(t *testing.T) {
	errUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"This model does not support image input"}}`)
	}))
	defer errUpstream.Close()

	cfg := testConfig(errUpstream.URL)
	srv := New(cfg, upstream.NewClient(cfg, errUpstream.Client()), discardLogger())
	proxySrv := httptest.NewServer(srv.Routes())
	defer proxySrv.Close()

	visionPayload := `{
		"configuration": {"response_configuration_group_id": "siri.visualIntelligenceCamera"},
		"input": [{"type": "message", "message": {"role": "user", "content": [{"type": "image_url", "image_url": {"url": "data:image/jpeg;base64,AAAA"}}]}}],
		"stream": true
	}`
	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/sessions/responses", strings.NewReader(visionPayload))
	req.Header.Set("Authorization", "Bearer secret-proxy-token")
	req.Header.Set("User-Agent", "VisualIntelligence (iPhone - Version 27.3.0)")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	frames := parseSSEFrames(t, string(body))
	_, parsed, _ := joinSSEDeltas(t, frames)
	content := parsed["content"].(string)
	if !strings.Contains(content, "请求失败") || !strings.Contains(content, "可能不支持识图") {
		t.Fatalf("expected readable vision error hint, got %q", content)
	}

	jsonUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"非流式兜底内容"}}]}`)
	}))
	defer jsonUpstream.Close()

	cfg2 := testConfig(jsonUpstream.URL)
	srv2 := New(cfg2, upstream.NewClient(cfg2, jsonUpstream.Client()), discardLogger())
	proxySrv2 := httptest.NewServer(srv2.Routes())
	defer proxySrv2.Close()

	chatPayload := `{"input":[{"type":"message","message":{"role":"user","content":[{"type":"text","text":"你好"}]}}]}`
	req2, _ := http.NewRequest(http.MethodPost, proxySrv2.URL+"/v1/sessions/responses", strings.NewReader(chatPayload))
	req2.Header.Set("Authorization", "Bearer secret-proxy-token")

	resp2, err := proxySrv2.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()

	frames2 := parseSSEFrames(t, string(body2))
	_, parsed2, _ := joinSSEDeltas(t, frames2)
	if !reflect.DeepEqual(parsed2["content"], "非流式兜底内容") {
		t.Fatalf("expected non-stream fallback text, got %#v", parsed2["content"])
	}
}

func TestComposeMultiTurnFollowUpSession(t *testing.T) {
	var turnRequests [][]map[string]any
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []map[string]any `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		turnRequests = append(turnRequests, body.Messages)

		w.Header().Set("Content-Type", "text/event-stream")
		if len(turnRequests) == 1 {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"今天天气真好。\\n@@@\\n写得更俏皮一点\\n改成更正式\\n缩成一句话\"}}]}\n\n")
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"太阳公公今天心情超级棒！\\n@@@\\n再短一点\\n加点诗意\\n换成英文\"}}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer upstreamSrv.Close()

	cfg := testConfig(upstreamSrv.URL)
	srv := New(cfg, upstream.NewClient(cfg, upstreamSrv.Client()), discardLogger())
	proxySrv := httptest.NewServer(srv.Routes())
	defer proxySrv.Close()

	turn1Payload := `{
		"configuration": {"response_configuration_group_id": "compose_none"},
		"response_format": {"type": "json_schema", "json_schema": {"content_property": "body"}},
		"input": [{"type": "message", "message": {"role": "user", "content": [{"type": "text", "text": "写一句夸天气的话"}]}}],
		"stream": true
	}`
	req1, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/sessions/responses", strings.NewReader(turn1Payload))
	req1.Header.Set("User-Agent", "WritingTools (iPhone - Version 27.3.0)")
	req1.Header.Set("Authorization", "Bearer secret-proxy-token")

	resp1, err := proxySrv.Client().Do(req1)
	if err != nil {
		t.Fatal(err)
	}
	body1, _ := io.ReadAll(resp1.Body)
	resp1.Body.Close()

	frames1 := parseSSEFrames(t, string(body1))
	sessionID := frames1[0].Data[protocol.EventSessionCreated].(map[string]any)["id"].(string)
	if !strings.HasPrefix(sessionID, "sess_") {
		t.Fatalf("expected sess_ id, got %q", sessionID)
	}

	turn2Payload := `{
		"configuration": {"response_configuration_group_id": "compose_none"},
		"response_format": {"type": "json_schema", "json_schema": {"content_property": "body"}},
		"input": [{"type": "message", "message": {"role": "user", "content": [{"type": "text", "text": "写得更俏皮一点"}]}}],
		"stream": true
	}`
	req2, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/sessions/"+sessionID+"/responses", strings.NewReader(turn2Payload))
	req2.Header.Set("User-Agent", "WritingTools (iPhone - Version 27.3.0)")
	req2.Header.Set("Authorization", "Bearer secret-proxy-token")

	resp2, err := proxySrv.Client().Do(req2)
	if err != nil {
		t.Fatal(err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()

	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on follow-up turn, got %d", resp2.StatusCode)
	}
	frames2 := parseSSEFrames(t, string(body2))
	if frames2[0].Event != protocol.EventResponseCreated {
		t.Fatalf("follow-up should start with %s, got %s", protocol.EventResponseCreated, frames2[0].Event)
	}
	if frames2[0].Data[protocol.EventResponseCreated].(map[string]any)["session_id"] != sessionID {
		t.Fatalf("follow-up response must reuse session_id %s", sessionID)
	}
	_, parsed2, _ := joinSSEDeltas(t, frames2)
	if parsed2["body"] != "太阳公公今天心情超级棒！" {
		t.Fatalf("unexpected turn 2 body: %#v", parsed2["body"])
	}

	if len(turnRequests) != 2 || len(turnRequests[1]) != 4 {
		t.Fatalf("expected 4 messages in turn 2 upstream request, got %d", len(turnRequests[1]))
	}
	if turnRequests[1][2]["role"] != "assistant" || turnRequests[1][2]["content"] != "今天天气真好。" {
		t.Fatalf("expected clean assistant draft in history, got %#v", turnRequests[1][2])
	}
	if turnRequests[1][3]["role"] != "user" || turnRequests[1][3]["content"] != "写得更俏皮一点" {
		t.Fatalf("expected follow-up prompt in history, got %#v", turnRequests[1][3])
	}

	delReq, _ := http.NewRequest(http.MethodDelete, proxySrv.URL+"/v1/sessions/"+sessionID, nil)
	delReq.Header.Set("Authorization", "Bearer secret-proxy-token")
	delResp, err := proxySrv.Client().Do(delReq)
	if err != nil || delResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on DELETE session, got %v %v", delResp, err)
	}
	delResp.Body.Close()
}
