package protocol

import (
	"bytes"
	"encoding/json"
	"reflect"
	"regexp"
	"strings"
	"testing"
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
		if f.Event == EventDelta {
			inner := f.Data[EventDelta].(map[string]any)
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

func TestSiriStreamWriterOrderAndEnvelope(t *testing.T) {
	var buf bytes.Buffer
	sw := NewSiriStreamWriter(&buf, "https://relay.test", "content")
	if err := sw.Start(); err != nil {
		t.Fatal(err)
	}
	if err := sw.Delta("你好"); err != nil {
		t.Fatal(err)
	}
	if err := sw.Delta("，世界 <tag> & \"引号\" \\反斜杠\\ \n第二行\t制表 😀"); err != nil {
		t.Fatal(err)
	}
	if err := sw.Finish(ChatRest("写小说夜归人"), SiriModelID); err != nil {
		t.Fatal(err)
	}

	frames := parseSSEFrames(t, buf.String())
	wantOrder := []string{
		EventSessionCreated,
		EventResponseCreated,
		EventChoiceAdded,
		EventItemAdded,
		EventContentAdded,
		EventDelta,
		EventValueDone,
		EventContentDone,
		EventItemDone,
		EventChoiceCompleted,
		EventChoiceDone,
		EventResponseDone,
	}

	var gotUnique []string
	for _, f := range frames {
		if f.Data["type"] != f.Event {
			t.Fatalf("frame type mismatch: got %v want %s", f.Data["type"], f.Event)
		}
		if _, ok := f.Data[f.Event]; !ok {
			t.Fatalf("frame missing double-wrapped key %s", f.Event)
		}
		if len(gotUnique) == 0 || gotUnique[len(gotUnique)-1] != f.Event {
			gotUnique = append(gotUnique, f.Event)
		}
	}
	if !reflect.DeepEqual(gotUnique, wantOrder) {
		t.Fatalf("event order mismatch:\ngot:  %v\nwant: %v", gotUnique, wantOrder)
	}

	created := frames[0].Data[EventSessionCreated].(map[string]any)
	respCreated := frames[1].Data[EventResponseCreated].(map[string]any)
	choiceAdded := frames[2].Data[EventChoiceAdded].(map[string]any)["choice"].(map[string]any)

	if !regexp.MustCompile(`^sess_[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(created["id"].(string)) {
		t.Fatalf("invalid session id: %v", created["id"])
	}
	if !regexp.MustCompile(`^resp_[0-9a-f]{32}$`).MatchString(respCreated["id"].(string)) {
		t.Fatalf("invalid response id: %v", respCreated["id"])
	}
	if !regexp.MustCompile(`^choice_[0-9a-f-]{36}$`).MatchString(choiceAdded["id"].(string)) {
		t.Fatalf("invalid choice id: %v", choiceAdded["id"])
	}
	if int64(created["expires_at"].(float64))-int64(created["created_at"].(float64)) != 600 {
		t.Fatalf("expected expires_at - created_at == 600")
	}
	if respCreated["model"] != SiriModelID {
		t.Fatalf("expected created model %s, got %v", SiriModelID, respCreated["model"])
	}

	raw, parsed, count := joinSSEDeltas(t, frames)
	if count != 3 {
		t.Fatalf("expected 3 delta frames (2 chunks + tail), got %d", count)
	}
	wantText := "你好，世界 <tag> & \"引号\" \\反斜杠\\ \n第二行\t制表 😀"
	if parsed["content"] != wantText {
		t.Fatalf("content mismatch:\ngot:  %q\nwant: %q", parsed["content"], wantText)
	}
	if strings.Contains(raw, `\u003c`) || strings.Contains(raw, `\u0026`) {
		t.Fatalf("HTML chars should not be unicode-escaped in JSON: %s", raw)
	}
	if !strings.HasSuffix(raw, `", "suggestions":["", "", ""], "summary": "写小说夜归人"}`) {
		t.Fatalf("unexpected raw tail: %s", raw)
	}

	var valueDone string
	for _, f := range frames {
		if f.Event == EventValueDone {
			valueDone = f.Data[EventValueDone].(map[string]any)["value"].(string)
		}
	}
	if valueDone != raw {
		t.Fatalf("valueDone mismatch:\ngot:  %s\nwant: %s", valueDone, raw)
	}
	last := frames[len(frames)-1].Data[EventResponseDone].(map[string]any)
	choice0 := last["choices"].([]any)[0].(map[string]any)
	if choice0["status"] != "completed" || choice0["continue_url"] != "https://relay.test" {
		t.Fatalf("unexpected closing choice: %#v", choice0)
	}
}

func TestSiriStreamWriterEmptyAndVisionModel(t *testing.T) {
	var buf bytes.Buffer
	sw := NewSiriStreamWriter(&buf, "https://x.test", "content")
	_ = sw.Start()
	_ = sw.Finish(ChatRest("视觉智能"), SiriVisionModelID)

	frames := parseSSEFrames(t, buf.String())
	_, parsed, _ := joinSSEDeltas(t, frames)
	if parsed["content"] != "" || parsed["summary"] != "视觉智能" {
		t.Fatalf("unexpected empty payload: %#v", parsed)
	}
	if frames[1].Data[EventResponseCreated].(map[string]any)["model"] != SiriModelID {
		t.Fatalf("session.response.created must remain %s", SiriModelID)
	}
	if frames[len(frames)-1].Data[EventResponseDone].(map[string]any)["model"] != SiriVisionModelID {
		t.Fatalf("session.response.done must be %s", SiriVisionModelID)
	}
}

func TestSiriStreamWriterComposeFormat(t *testing.T) {
	var buf bytes.Buffer
	sw := NewSiriStreamWriter(&buf, "https://example.test", "body")
	_ = sw.Start()
	_ = sw.Delta("尊敬的老板：\n我想请假一天。")
	_ = sw.Finish(ComposeRest([]string{"改成更简短的版本", "换成更正式的语气", "改成要点列表"}), SiriModelID)

	frames := parseSSEFrames(t, buf.String())
	raw, parsed, _ := joinSSEDeltas(t, frames)
	wantRaw := `{"body":"尊敬的老板：\n我想请假一天。", "refinements":["改成更简短的版本", "换成更正式的语气", "改成要点列表"]}`
	if raw != wantRaw {
		t.Fatalf("compose raw mismatch:\ngot:  %s\nwant: %s", raw, wantRaw)
	}
	if parsed["body"] != "尊敬的老板：\n我想请假一天。" {
		t.Fatalf("unexpected body: %v", parsed["body"])
	}
}

func TestDetectRequestAndIdentifyFeature(t *testing.T) {
	chatReq := &SiriRequest{
		Configuration:  &SiriConfiguration{ResponseConfigurationGroupID: "siri.multimodal.noRTI"},
		ResponseFormat: &SiriResponseFormat{JSONSchema: &SiriJSONSchema{ContentProperty: "content"}},
	}
	if got := DetectRequest(chatReq); got != (RequestMode{Mode: "chat", ContentKey: "content"}) {
		t.Fatalf("unexpected chat mode: %+v", got)
	}

	composeReq := &SiriRequest{
		Configuration:  &SiriConfiguration{ResponseConfigurationGroupID: "compose_none"},
		ResponseFormat: &SiriResponseFormat{JSONSchema: &SiriJSONSchema{ContentProperty: "body"}},
	}
	if got := DetectRequest(composeReq); got != (RequestMode{Mode: "compose", ContentKey: "body"}) {
		t.Fatalf("unexpected compose mode: %+v", got)
	}

	customKeyReq := &SiriRequest{
		ResponseFormat: &SiriResponseFormat{JSONSchema: &SiriJSONSchema{ContentProperty: "article"}},
	}
	if got := DetectRequest(customKeyReq); got != (RequestMode{Mode: "compose", ContentKey: "article"}) {
		t.Fatalf("unexpected custom key mode: %+v", got)
	}

	visionReq := &SiriRequest{
		Configuration: &SiriConfiguration{ResponseConfigurationGroupID: "siri.visualIntelligenceCamera"},
	}
	if got := IdentifyFeature("VisualIntelligence (iPhone - Version 27.3.0)", chatReq); got != "vision" {
		t.Fatalf("expected vision from UA, got %s", got)
	}
	if got := IdentifyFeature("WritingTools (iPhone - Version 27.3.0)", chatReq); got != "compose" {
		t.Fatalf("expected compose from UA, got %s", got)
	}
	if got := IdentifyFeature("Siri (iPhone - Version 27.3.0)", chatReq); got != "chat" {
		t.Fatalf("expected chat from UA, got %s", got)
	}
	if got := IdentifyFeature("", visionReq); got != "vision" {
		t.Fatalf("expected vision from group id (before siri.), got %s", got)
	}
	if got := IdentifyFeature("", composeReq); got != "compose" {
		t.Fatalf("expected compose from group id, got %s", got)
	}
	if got := IdentifyFeature("", chatReq); got != "chat" {
		t.Fatalf("expected chat from group id, got %s", got)
	}
}

func TestCleanSpeechAndUnwrapReply(t *testing.T) {
	if got := CleanSpeech("嘿Siri 帮我问千问写一封请假邮件"); got != "写一封请假邮件" {
		t.Fatalf("CleanSpeech failed: got %q", got)
	}
	if got := CleanSpeech("千问是什么"); got != "千问是什么" {
		t.Fatalf("CleanSpeech should preserve topic sentence, got %q", got)
	}
	if got := CleanSpeech("让通义千问帮我查一下今天天气"); got != "查一下今天天气" {
		t.Fatalf("CleanSpeech failed: got %q", got)
	}

	if got := UnwrapReply(`{"body":"老板：\n我想请假。","refinements":["甲","乙","丙"]}`); got != "老板：\n我想请假。" {
		t.Fatalf("UnwrapReply compose failed: got %q", got)
	}
	if got := UnwrapReply(`{"content":"你好呀","suggestions":["","",""],"summary":"问候"}`); got != "你好呀" {
		t.Fatalf("UnwrapReply chat failed: got %q", got)
	}
	for _, untouched := range []string{
		`{"body":"只有 body，没有 refinements"}`,
		`{"body":"x","refinements":"不是数组"}`,
		`{"content":"只有 content"}`,
		`{"body":"x","refinements":[]} 后面还有字`,
		`普通的回答`,
	} {
		if got := UnwrapReply(untouched); got != untouched {
			t.Fatalf("UnwrapReply altered %q -> %q", untouched, got)
		}
	}
}

func TestVisionSummary(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"这是一包**利群（新版）**香烟，属于中国烟草行业的老字号。", "这是一包利群（新版）香烟，属于中国烟草行"},
		{"这是一只猫。它在晒太阳。", "这是一只猫"},
		{"看起来是一张路牌！上面写着：前方施工", "看起来是一张路牌"},
		{"What is this? A cat.", "What is this"},
		{"# 标题行\n\n正文第一句。", "标题行"},
		{"\n\n  \n> 引用的一句话；后面的不要", "引用的一句话"},
		{"---\n这是一只猫。", "这是一只猫"},
		{"**", "视觉智能"},
		{"", "视觉智能"},
		{strings.Repeat("😀", 30), strings.Repeat("😀", 20)},
	}
	for _, tc := range cases {
		if got := VisionSummary(tc.in); got != tc.want {
			t.Fatalf("VisionSummary(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
