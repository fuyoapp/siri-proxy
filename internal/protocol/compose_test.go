package protocol

import (
	"reflect"
	"strings"
	"testing"
)

func runComposeStreamChunks(t *testing.T, raw string, chunkRunes int) (string, []string, []string) {
	t.Helper()
	var emitted []string
	var sb strings.Builder
	f := NewComposeStreamFilter(func(s string) error {
		emitted = append(emitted, s)
		sb.WriteString(s)
		return nil
	})
	runes := []rune(raw)
	if chunkRunes <= 0 {
		if err := f.Write(raw); err != nil {
			t.Fatal(err)
		}
	} else {
		for i := 0; i < len(runes); i += chunkRunes {
			end := i + chunkRunes
			if end > len(runes) {
				end = len(runes)
			}
			if err := f.Write(string(runes[i:end])); err != nil {
				t.Fatal(err)
			}
		}
	}
	_, refs, err := f.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return sb.String(), refs, emitted
}

func TestComposeStreamFilterMatchesSplitCompose(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantBody string
		wantRefs []string
	}{
		{
			name:     "standard",
			input:    "尊敬的老板：\n我想请假一天。\n@@@\n改成更简短的版本\n换成更正式的语气\n改成要点列表",
			wantBody: "尊敬的老板：\n我想请假一天。",
			wantRefs: []string{"改成更简短的版本", "换成更正式的语气", "改成要点列表"},
		},
		{
			name:     "clean bullets numbering and quotes",
			input:    "正文\n@@@\n1. 改成更简短的版本\n- 换成更正式的语气\n「改成要点列表」",
			wantBody: "正文",
			wantRefs: []string{"改成更简短的版本", "换成更正式的语气", "改成要点列表"},
		},
		{
			name:     "mixed numbering and symbols",
			input:    "正文\n@@@\n3）分成三段\n  * 去掉客套话\n“加上结尾”",
			wantBody: "正文",
			wantRefs: []string{"分成三段", "去掉客套话", "加上结尾"},
		},
		{
			name:     "pad missing and dedup",
			input:    "正文\n@@@\n甲\n甲\n乙",
			wantBody: "正文",
			wantRefs: []string{"甲", "乙", "改成更简短的版本"},
		},
		{
			name:     "divider at EOF without refs",
			input:    "正文\n@@@",
			wantBody: "正文",
			wantRefs: DefaultRefinements,
		},
		{
			name:     "no divider trims surrounding whitespace",
			input:    "  写好的正文\n第二行  \n",
			wantBody: "写好的正文\n第二行",
			wantRefs: DefaultRefinements,
		},
		{
			name:     "empty whitespace only",
			input:    "  \n \n",
			wantBody: "",
			wantRefs: DefaultRefinements,
		},
		{
			name:     "markdown bold divider",
			input:    "正文\n**@@@**\n甲\n乙\n丙",
			wantBody: "正文",
			wantRefs: []string{"甲", "乙", "丙"},
		},
		{
			name:     "blockquote divider",
			input:    "正文\n> @@@\n甲\n乙\n丙",
			wantBody: "正文",
			wantRefs: []string{"甲", "乙", "丙"},
		},
		{
			name:     "dashed divider",
			input:    "正文\n---@@@---\n甲\n乙\n丙",
			wantBody: "正文",
			wantRefs: []string{"甲", "乙", "丙"},
		},
		{
			name:     "non-divider lines with @@@ or horizontal rule",
			input:    "第一行\n邮箱 a@@@b.com\n---\n@@\n@@@ 修改建议\n第三行",
			wantBody: "第一行\n邮箱 a@@@b.com\n---\n@@\n@@@ 修改建议\n第三行",
			wantRefs: DefaultRefinements,
		},
		{
			name:     "multiple dividers last one wins",
			input:    "第一部分\n@@@\n第二部分\n@@@\n甲\n乙\n丙",
			wantBody: "第一部分\n@@@\n第二部分",
			wantRefs: []string{"甲", "乙", "丙"},
		},
		{
			name:     "windows CRLF and blank lines",
			input:    "\n\n正文第一行\r\n正文第二行\r\n\r\n@@@\r\n\r\n甲\r\n\r\n乙\r\n",
			wantBody: "正文第一行\n正文第二行",
			wantRefs: []string{"甲", "乙", "改成更简短的版本"},
		},
		{
			name:     "divider at very start produces empty body",
			input:    "@@@\n甲\n乙\n丙",
			wantBody: "",
			wantRefs: []string{"甲", "乙", "丙"},
		},
		{
			name:     "bullet list body before divider",
			input:    "要点如下：\n- 第一点\n- 第二点\n\n@@@\n更简短\n更正式\n更口语",
			wantBody: "要点如下：\n- 第一点\n- 第二点",
			wantRefs: []string{"更简短", "更正式", "更口语"},
		},
		{
			name:     "long refinement capped at 30 runes",
			input:    "正文\n@@@\n" + strings.Repeat("字", 50) + "\n-\n「」\n乙",
			wantBody: "正文",
			wantRefs: []string{strings.Repeat("字", 30), "乙", "改成更简短的版本"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			splitBody, splitRefs := SplitCompose(tc.input)
			if splitBody != tc.wantBody || !reflect.DeepEqual(splitRefs, tc.wantRefs) {
				t.Fatalf("SplitCompose mismatch:\ngot:  (%q, %v)\nwant: (%q, %v)", splitBody, splitRefs, tc.wantBody, tc.wantRefs)
			}

			for _, chunkSize := range []int{0, 1, 2, 3, 7} {
				gotBody, gotRefs, _ := runComposeStreamChunks(t, tc.input, chunkSize)
				if gotBody != tc.wantBody || !reflect.DeepEqual(gotRefs, tc.wantRefs) {
					t.Fatalf("ComposeStreamFilter(chunk=%d) mismatch:\ngot:  (%q, %v)\nwant: (%q, %v)",
						chunkSize, gotBody, gotRefs, tc.wantBody, tc.wantRefs)
				}
			}
		})
	}
}

func TestComposeStreamFilterEmitsLiveBeforeDivider(t *testing.T) {
	var emitted []string
	f := NewComposeStreamFilter(func(s string) error {
		emitted = append(emitted, s)
		return nil
	})

	if err := f.Write("尊敬的老板："); err != nil {
		t.Fatal(err)
	}
	if len(emitted) != 1 || emitted[0] != "尊敬的老板：" {
		t.Fatalf("expected immediate live emission of first chunk, got %v", emitted)
	}

	if err := f.Write("\n我想请假一天。\n"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(emitted, "") != "尊敬的老板：\n我想请假一天。" {
		t.Fatalf("expected live emission of second line without trailing newline, got %q", strings.Join(emitted, ""))
	}

	beforeDivider := len(emitted)
	for _, tok := range []string{"@", "@", "@", "\n", "改成更简短的版本\n", "换成更正式的语气\n", "改成要点列表"} {
		if err := f.Write(tok); err != nil {
			t.Fatal(err)
		}
	}
	if len(emitted) != beforeDivider {
		t.Fatalf("divider or refinements leaked into live body stream: %v", emitted[beforeDivider:])
	}

	hasBody, refs, err := f.Finish()
	if err != nil {
		t.Fatal(err)
	}
	if !hasBody {
		t.Fatalf("expected hasBody=true")
	}
	wantRefs := []string{"改成更简短的版本", "换成更正式的语气", "改成要点列表"}
	if !reflect.DeepEqual(refs, wantRefs) {
		t.Fatalf("unexpected refinements: got %v want %v", refs, wantRefs)
	}
}
