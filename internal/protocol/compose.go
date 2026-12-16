package protocol

import (
	"regexp"
	"strings"
	"unicode"
)

// DefaultComposePrompt is the built-in system prompt for iOS Writing Tools ("Compose").
var DefaultComposePrompt = strings.Join([]string{
	"你是写作助手，帮用户写文字、改文字。用户会说想写什么，或者给出一段文字并说明怎么改。",
	"直接给出完整的成品，不要寒暄，不要解释你做了什么，不要在前后加说明。",
	"用户用什么语言提要求，就用什么语言写；用户指定了语言的除外。",
	"信息不够时按常理补全；确实要用户自己填的地方，用【】标出来，不要反问。",
	"用户要求修改之前写的内容时，输出修改后的完整全文，不要只给改动的部分。",
	"需要写日期、星期时，以系统提示最后给出的「当前时间」为准。",
	"用纯文本写，不要使用 Markdown 的标题和加粗，需要列表时用数字或短横线开头，除非用户明确要求；不要使用 emoji。",
}, "\n")

var composeFormatInstructions = strings.Join([]string{
	"回答的格式：先写正文；正文写完后，另起一行只写 @@@，再写 3 行，每行一条后续修改建议。",
	"修改建议是用户可能想接着提的要求，比如「改成更简短的版本」「换成更正式的语气」「改成要点列表」。每条不超过 15 个字，不要编号，和正文用同一种语言。",
	"除了正文、@@@ 和这 3 行建议，不要写别的内容。",
}, "\n")

// ComposeSystem appends the mandatory @@@ + 3 refinements output format instructions to persona.
func ComposeSystem(persona string) string {
	return persona + "\n\n" + composeFormatInstructions
}

var (
	// DefaultRefinements fills missing refinements when the model omits or returns fewer than 3.
	DefaultRefinements = []string{"改成更简短的版本", "换成更正式的语气", "换成更口语化的语气"}
	// BlankRefinements is used when returning an error message to Writing Tools.
	BlankRefinements = []string{"", "", ""}

	reComposeDivider = regexp.MustCompile(`^[\s*_` + "`" + `>-]*@{3,}[\s*_` + "`" + `-]*$`)
	reRefNumbering   = regexp.MustCompile(`^\d{1,2}\s*[.)、）．]\s*`)
)

const maxRefinementRunes = 30

func isLeadingRefRune(r rune) bool {
	switch r {
	case '-', '*', '>', '•', '·', '–', '—', '「', '“', '"', '\'', ' ', '\t':
		return true
	default:
		return false
	}
}

func isTrailingRefRune(r rune) bool {
	switch r {
	case '」', '”', '"', '\'', ' ':
		return true
	default:
		return false
	}
}

// CleanRefinement strips list bullets, numbering, quotes, and caps length to 30 runes.
func CleanRefinement(line string) string {
	runes := []rune(strings.TrimSpace(line))
	for len(runes) > 0 && isLeadingRefRune(runes[0]) {
		runes = runes[1:]
	}
	for len(runes) > 0 && isTrailingRefRune(runes[len(runes)-1]) {
		runes = runes[:len(runes)-1]
	}
	cleaned := strings.TrimSpace(reRefNumbering.ReplaceAllString(string(runes), ""))
	out := []rune(cleaned)
	if len(out) > maxRefinementRunes {
		out = out[:maxRefinementRunes]
	}
	return string(out)
}

func parseRefinementLines(lines []string) []string {
	seen := make(map[string]struct{}, 3)
	out := make([]string, 0, 3)
	for _, line := range lines {
		item := CleanRefinement(line)
		if item == "" {
			continue
		}
		if _, dup := seen[item]; dup {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
		if len(out) == 3 {
			break
		}
	}
	for _, fb := range DefaultRefinements {
		if len(out) >= 3 {
			break
		}
		if _, dup := seen[fb]; !dup {
			seen[fb] = struct{}{}
			out = append(out, fb)
		}
	}
	return out
}

func copyDefaultRefinements() []string {
	out := make([]string, len(DefaultRefinements))
	copy(out, DefaultRefinements)
	return out
}

// SplitCompose splits a complete compose response into body and exactly 3 refinements.
func SplitCompose(raw string) (string, []string) {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")
	at := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if reComposeDivider.MatchString(lines[i]) {
			at = i
			break
		}
	}
	if at < 0 {
		return strings.TrimSpace(strings.Join(lines, "\n")), copyDefaultRefinements()
	}
	body := strings.TrimSpace(strings.Join(lines[:at], "\n"))
	return body, parseRefinementLines(lines[at+1:])
}

// ComposeStreamFilter streams the compose body in real time while holding back potential "@@@" divider lines
// and capturing the trailing 3 refinement lines without leaking "@@@" into the body.
type ComposeStreamFilter struct {
	emit func(string) error

	hasEmitted      bool
	tailWS          strings.Builder
	curLine         strings.Builder
	inConfirmedLine bool
	pendingCR       bool
	batch           strings.Builder

	inRefinements       bool
	pendingDividerBlock string
	refBuf              strings.Builder
	refCurLine          strings.Builder
}

// NewComposeStreamFilter creates a real-time filter that invokes emit for definite body chunks.
func NewComposeStreamFilter(emit func(string) error) *ComposeStreamFilter {
	return &ComposeStreamFilter{emit: emit}
}

// Write processes an incoming token chunk from the upstream LLM stream.
func (f *ComposeStreamFilter) Write(chunk string) error {
	if chunk == "" {
		return nil
	}
	for _, r := range chunk {
		if f.pendingCR {
			f.pendingCR = false
			if r == '\n' {
				f.processRune('\n')
				continue
			}
			f.processRune('\n')
		}
		if r == '\r' {
			f.pendingCR = true
			continue
		}
		f.processRune(r)
	}
	return f.flushBatch()
}

// Finish flushes any remaining non-divider body text and returns whether body text was emitted plus the 3 refinements.
func (f *ComposeStreamFilter) Finish() (bool, []string, error) {
	if f.pendingCR {
		f.pendingCR = false
		f.processRune('\n')
	}

	if f.inRefinements {
		lastLine := f.refCurLine.String()
		f.refCurLine.Reset()
		if reComposeDivider.MatchString(lastLine) {
			f.flushPreviousDividerBlock(lastLine, "")
			if err := f.flushBatch(); err != nil {
				return f.hasEmitted, nil, err
			}
			return f.hasEmitted, copyDefaultRefinements(), nil
		}
		if lastLine != "" {
			f.refBuf.WriteString(lastLine)
		}
		if err := f.flushBatch(); err != nil {
			return f.hasEmitted, nil, err
		}
		lines := strings.Split(f.refBuf.String(), "\n")
		return f.hasEmitted, parseRefinementLines(lines), nil
	}

	if f.curLine.Len() > 0 {
		line := f.curLine.String()
		f.curLine.Reset()
		if !reComposeDivider.MatchString(line) {
			trimmed := strings.TrimRightFunc(line, unicode.IsSpace)
			if trimmed != "" {
				f.emitTextWithLeadingRule(trimmed)
			}
		}
	}
	f.tailWS.Reset()
	if err := f.flushBatch(); err != nil {
		return f.hasEmitted, nil, err
	}
	return f.hasEmitted, copyDefaultRefinements(), nil
}

func (f *ComposeStreamFilter) flushBatch() error {
	if f.batch.Len() == 0 {
		return nil
	}
	out := f.batch.String()
	f.batch.Reset()
	return f.emit(out)
}

func (f *ComposeStreamFilter) processRune(r rune) {
	if f.inRefinements {
		if r == '\n' {
			line := f.refCurLine.String()
			f.refCurLine.Reset()
			if reComposeDivider.MatchString(line) {
				f.flushPreviousDividerBlock(line, "\n")
				return
			}
			f.refBuf.WriteString(line)
			f.refBuf.WriteByte('\n')
			return
		}
		f.refCurLine.WriteRune(r)
		return
	}

	if f.inConfirmedLine {
		if r == '\n' {
			f.tailWS.WriteByte('\n')
			f.inConfirmedLine = false
			return
		}
		if unicode.IsSpace(r) {
			f.tailWS.WriteRune(r)
			return
		}
		if f.tailWS.Len() > 0 {
			f.emitRaw(f.tailWS.String())
			f.tailWS.Reset()
		}
		f.emitRune(r)
		return
	}

	if r == '\n' {
		line := f.curLine.String()
		f.curLine.Reset()
		if reComposeDivider.MatchString(line) {
			f.inRefinements = true
			f.pendingDividerBlock = f.tailWS.String() + line + "\n"
			f.tailWS.Reset()
			f.refBuf.Reset()
			f.refCurLine.Reset()
			return
		}
		if strings.TrimSpace(line) == "" {
			if f.hasEmitted {
				f.tailWS.WriteString(line)
				f.tailWS.WriteByte('\n')
			}
			return
		}
		trimmedRight := strings.TrimRightFunc(line, unicode.IsSpace)
		trailingSpaces := line[len(trimmedRight):]
		f.emitTextWithLeadingRule(trimmedRight)
		f.tailWS.WriteString(trailingSpaces)
		f.tailWS.WriteByte('\n')
		return
	}

	if canBeDividerPrefix(f.curLine.String(), r) {
		f.curLine.WriteRune(r)
		return
	}

	f.curLine.WriteRune(r)
	combined := f.curLine.String()
	f.curLine.Reset()
	f.inConfirmedLine = true

	trimmedRight := strings.TrimRightFunc(combined, unicode.IsSpace)
	trailingSpaces := combined[len(trimmedRight):]
	if trimmedRight != "" {
		f.emitTextWithLeadingRule(trimmedRight)
	}
	if trailingSpaces != "" && f.hasEmitted {
		f.tailWS.WriteString(trailingSpaces)
	}
}

func (f *ComposeStreamFilter) flushPreviousDividerBlock(newDividerLine, suffix string) {
	block := f.pendingDividerBlock + f.refBuf.String()
	f.refBuf.Reset()

	trimmedRight := strings.TrimRightFunc(block, unicode.IsSpace)
	newTailWS := block[len(trimmedRight):]
	if trimmedRight != "" {
		if !f.hasEmitted {
			trimmedRight = strings.TrimLeftFunc(trimmedRight, unicode.IsSpace)
		}
		if trimmedRight != "" {
			f.emitRaw(trimmedRight)
		}
	}
	f.pendingDividerBlock = newTailWS + newDividerLine + suffix
}

func (f *ComposeStreamFilter) emitTextWithLeadingRule(text string) {
	if !f.hasEmitted {
		text = strings.TrimLeftFunc(text, unicode.IsSpace)
		f.tailWS.Reset()
		if text == "" {
			return
		}
		f.emitRaw(text)
		return
	}
	if f.tailWS.Len() > 0 {
		f.emitRaw(f.tailWS.String())
		f.tailWS.Reset()
	}
	f.emitRaw(text)
}

func (f *ComposeStreamFilter) emitRaw(s string) {
	if s == "" {
		return
	}
	f.hasEmitted = true
	f.batch.WriteString(s)
}

func (f *ComposeStreamFilter) emitRune(r rune) {
	f.hasEmitted = true
	f.batch.WriteRune(r)
}

func canBeDividerPrefix(prefix string, next rune) bool {
	seenAt := false
	afterAtNonAt := false
	for _, r := range prefix {
		if r == '@' {
			seenAt = true
		} else if seenAt {
			afterAtNonAt = true
		}
	}
	if !seenAt {
		return next == '@' || isPreAtDividerRune(next)
	}
	if !afterAtNonAt {
		return next == '@' || isPostAtDividerRune(next)
	}
	return isPostAtDividerRune(next)
}

func isPreAtDividerRune(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '*', '_', '`', '>', '-':
		return true
	default:
		return false
	}
}

func isPostAtDividerRune(r rune) bool {
	if unicode.IsSpace(r) {
		return true
	}
	switch r {
	case '*', '_', '`', '-':
		return true
	default:
		return false
	}
}
