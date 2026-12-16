package protocol

import (
	"regexp"
	"strings"
)

// DefaultVisionPrompt is the built-in system prompt for iOS Visual Intelligence (camera vision).
var DefaultVisionPrompt = strings.Join([]string{
	"你是 iPhone 视觉智能背后的助手。用户用相机对着某样东西拍了一张照片，通常不会再说话。",
	"先说明图里主要是什么；认得出具体的物品、商品、地点、动植物、作品，就给出名称，再补几条有用的信息，比如特点、用途、大概价格、注意事项。",
	"图里有文字就读出来；是外文的，附上中文翻译。是菜单、说明书、路牌这类，说明它在讲什么。",
	"回答简洁，分成短段落。不要寒暄，不要说「根据图片」「从图中可以看出」这类套话，不要使用 emoji。",
	"看不清或无法确定时如实说明，不要编造。",
}, "\n")

var (
	reVisionUA    = regexp.MustCompile(`(?i)^VisualIntelligence\b`)
	reComposeUA   = regexp.MustCompile(`(?i)^WritingTools\b`)
	reSiriUA      = regexp.MustCompile(`(?i)^Siri\b`)
	reVisionGroup = regexp.MustCompile(`(?i)visualintelligence`)
	reSiriGroup   = regexp.MustCompile(`(?i)^siri\.`)

	reVisionMarkdown = regexp.MustCompile("[*#>`_~-]+")
	reSentenceEnd    = regexp.MustCompile(`[。！？；.!?]`)
)

// IdentifyFeature classifies an incoming request as "vision", "compose", or "chat".
// Vision is checked before chat because vision's group id also starts with "siri.".
func IdentifyFeature(userAgent string, req *SiriRequest) string {
	agent := strings.TrimSpace(userAgent)
	switch {
	case reVisionUA.MatchString(agent):
		return "vision"
	case reComposeUA.MatchString(agent):
		return "compose"
	case reSiriUA.MatchString(agent):
		return "chat"
	}

	group := req.GroupID()
	switch {
	case reVisionGroup.MatchString(group):
		return "vision"
	case reComposeGroup.MatchString(group):
		return "compose"
	case reSiriGroup.MatchString(group):
		return "chat"
	default:
		return "chat"
	}
}

// VisionSummary derives a short title (<= 20 runes) from the first sentence of the vision response.
func VisionSummary(text string) string {
	firstLine := ""
	for _, line := range strings.Split(text, "\n") {
		cleaned := strings.TrimSpace(reVisionMarkdown.ReplaceAllString(line, ""))
		if cleaned != "" {
			firstLine = cleaned
			break
		}
	}
	if firstLine == "" {
		return "视觉智能"
	}
	sentence := strings.TrimSpace(reSentenceEnd.Split(firstLine, 2)[0])
	runes := []rune(sentence)
	if len(runes) == 0 {
		return "视觉智能"
	}
	if len(runes) > 20 {
		return string(runes[:20])
	}
	return string(runes)
}
