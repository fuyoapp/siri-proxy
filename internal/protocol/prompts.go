package protocol

import (
	"fmt"
	"strings"
	"time"
)

// DefaultSystemPrompt is the default system prompt for Siri Q&A requests.
var DefaultSystemPrompt = strings.Join([]string{
	"你是 iPhone 上 Siri 背后的智能助手。用户用什么语言提问就用什么语言回答，直接给出结果，不要寒暄和自我介绍。",
	"回答排版简洁，不要使用 emoji。",
	"写作类请求（小说、文章、文案等）直接写出完整内容，不要先反问需求。",
	"用户是对 Siri 说「问千问」「让千问……」「帮我问千问……」这类话来唤起你的。这只是唤起方式，请忽略这些说法，直接回答问题本身，不要说你没法向千问提问。",
	"回答日期、星期、时间、节日、农历之类的问题时，以系统提示最后给出的「当前时间」为准，那是用户手机上的时间。",
	"你不能直接画图。用户要求画图时，如实说明，并给一段可以交给绘图工具的提示词。",
	"用户要求生成视频时，说明目前无法生成视频，并给一段可以交给视频工具的提示词。",
	"如果用户消息里出现「[图片：…]」这样的占位说明，说明你看不到图片，请如实告诉用户，不要编造图片内容。",
}, "\n")

var weekdaysZH = []rune("日一二三四五六")

// DescribeNow formats the current date, weekday, time, and timezone line appended to system prompts.
func DescribeNow(t time.Time, loc *time.Location, tzName string) string {
	if loc != nil {
		t = t.In(loc)
	}
	_, offsetSecs := t.Zone()
	sign := "+"
	absOffset := offsetSecs
	if absOffset < 0 {
		sign = "-"
		absOffset = -absOffset
	}
	hours := absOffset / 3600
	mins := (absOffset % 3600) / 60
	utc := fmt.Sprintf("UTC%s%d", sign, hours)
	if mins != 0 {
		utc = fmt.Sprintf("UTC%s%d:%02d", sign, hours, mins)
	}
	zone := utc
	if tzName != "" {
		zone = utc + "，" + tzName
	}
	return fmt.Sprintf("当前时间：%d年%d月%d日 星期%c %02d:%02d（%s）。",
		t.Year(), int(t.Month()), t.Day(), weekdaysZH[t.Weekday()], t.Hour(), t.Minute(), zone)
}

// AppendCurrentTime appends the localized current time footer to a system prompt.
func AppendCurrentTime(system string, now time.Time, loc *time.Location, tzName string) string {
	return strings.TrimSpace(system) + "\n\n" + DescribeNow(now, loc, tzName)
}
