// Package excerpt 는 노트 본문에서 호출자가 필요한 부분만 잘라 낸다.
//
// read_note·get_runbook 이 큰 노트를 통째로 돌려주면 호출한 LLM 의
// 컨텍스트가 매 턴 그만큼 무거워진다. 이 패키지는 목차(헤딩과 줄 번호),
// 헤딩 단위 섹션, 줄 범위 읽기를 제공해 "목차를 보고 필요한 절만 읽는"
// 흐름을 가능하게 한다. 파일 I/O 와 접근 경계 판정은 호출자가 맡는다.
package excerpt

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	// DefaultRangeLines 는 offset 만 주고 limit 을 생략했을 때 읽는 줄 수다.
	DefaultRangeLines = 200
	// previewMaxLines 는 큰 노트를 목차 모드로 돌려줄 때 함께 주는 앞부분 상한이다.
	previewMaxLines = 40
	// previewHeadingLevel 이하(##까지)의 두 번째 헤딩에서 앞부분을 끊는다.
	previewHeadingLevel = 2
)

// 보기 모드.
const (
	ModeFull    = "full"
	ModeSection = "section"
	ModeRange   = "range"
	ModeOutline = "outline"
)

// CommonMark 헤딩: 앞 공백 0~3칸, # 1~6개, 그 뒤 공백 또는 줄 끝.
// 닫는 # 열은 앞에 공백이 있을 때만 떼어 낸다("# C#" 의 # 은 제목의 일부).
var headingRe = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*?))?(?:[ \t]+#+)?[ \t]*$`)

// Heading 은 목차 한 줄이다. Line 은 1부터 센다.
type Heading struct {
	Line  int    `json:"line"`
	Level int    `json:"level"`
	Text  string `json:"text"`
}

// Request 는 잘라 낼 범위다. 아무것도 주지 않으면 크기에 따라 전문 또는 목차다.
type Request struct {
	Section string // 헤딩 텍스트(정확 일치 우선, 없으면 부분 일치, 대소문자 무시)
	Offset  int    // 시작 줄(1부터). Limit 만 주면 1로 본다
	Limit   int    // 읽을 줄 수. Offset 만 주면 DefaultRangeLines
	Full    bool   // 크기와 상관없이 전문
}

// View 는 잘라 낸 결과다. Start·End 는 1부터 세는 포함 범위다.
type View struct {
	Mode    string
	Start   int
	End     int
	Total   int
	Bytes   int
	Text    string
	Outline []Heading
	Note    string
}

// Build 는 req 에 맞춰 content 를 자른다. maxBytes 를 넘는 노트를 범위 지정 없이
// 요청하면 전문 대신 목차와 앞부분을 돌려준다.
func Build(content string, req Request, maxBytes int) View {
	lines := strings.Split(content, "\n")
	total := len(lines)
	base := View{Total: total, Bytes: len(content)}

	switch {
	case strings.TrimSpace(req.Section) != "":
		hs := Outline(lines)
		start, end, ok := findSection(lines, hs, req.Section)
		if !ok {
			base.Mode = ModeOutline
			base.Outline = hs
			base.Note = fmt.Sprintf("섹션 %q 를 찾지 못했습니다. 아래 목차의 헤딩 텍스트로 다시 요청하세요.", req.Section)
			return base
		}
		return withLines(base, ModeSection, lines, start, end)

	case req.Offset > 0 || req.Limit > 0:
		start := req.Offset
		if start <= 0 {
			start = 1
		}
		limit := req.Limit
		if limit <= 0 {
			limit = DefaultRangeLines
		}
		if start > total {
			base.Mode = ModeRange
			base.Note = fmt.Sprintf("offset %d 가 전체 줄 수 %d 를 넘습니다.", start, total)
			return base
		}
		end := start + limit - 1
		if end > total {
			end = total
		}
		v := withLines(base, ModeRange, lines, start, end)
		if end < total {
			v.Note = fmt.Sprintf("이어서 읽으려면 offset=%d 로 요청하세요.", end+1)
		}
		return v

	case req.Full || len(content) <= maxBytes:
		base.Mode = ModeFull
		base.Start, base.End = 1, total
		base.Text = content
		return base

	default:
		hs := Outline(lines)
		v := withLines(base, ModeOutline, lines, 1, previewEnd(hs, total))
		v.Outline = hs
		v.Note = fmt.Sprintf("본문이 %d바이트라 목차와 앞부분만 반환했습니다. "+
			"section(헤딩 텍스트) 또는 offset/limit 으로 필요한 부분을 읽고, 전문이 꼭 필요할 때만 full:true 를 쓰세요.", len(content))
		return v
	}
}

// Outline 은 헤딩 목록을 돌려준다. 앞머리 frontmatter 와 코드 펜스 안의 # 은 제외한다.
func Outline(lines []string) []Heading {
	var hs []Heading
	var open fence // 열린 펜스(없으면 n == 0)
	i := skipFrontmatter(lines)
	for ; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if open.n > 0 {
			if open.closes(t) {
				open = fence{}
			}
			continue
		}
		if f, ok := openFence(t); ok {
			open = f
			continue
		}
		m := headingRe.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		hs = append(hs, Heading{Line: i + 1, Level: len(m[1]), Text: strings.TrimSpace(m[2])})
	}
	return hs
}

// skipFrontmatter 는 첫 줄이 --- 인 YAML 블록 다음 줄의 인덱스를 돌려준다.
func skipFrontmatter(lines []string) int {
	if len(lines) == 0 || strings.TrimSpace(strings.TrimPrefix(lines[0], "\ufeff")) != "---" {
		return 0
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return i + 1
		}
	}
	return 0 // 닫히지 않은 frontmatter 는 본문으로 본다
}

// fence 는 열린 코드 펜스의 문자(` 또는 ~)와 길이다.
type fence struct {
	ch byte
	n  int
}

// openFence 는 ` 또는 ~ 가 3개 이상 이어지는 줄을 여는 펜스로 본다(뒤에 정보 문자열 허용).
func openFence(trimmed string) (fence, bool) {
	if len(trimmed) < 3 || (trimmed[0] != '`' && trimmed[0] != '~') {
		return fence{}, false
	}
	ch := trimmed[0]
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return fence{}, false
	}
	return fence{ch: ch, n: n}, true
}

// closes 는 같은 문자를 여는 펜스 길이 이상 쓰고 그 뒤가 비어 있는 줄만 닫는 펜스로 인정한다.
// 정보 문자열이 붙은 줄(```bash)이나 더 짧은 펜스는 펜스 안의 본문이다.
func (f fence) closes(trimmed string) bool {
	n := 0
	for n < len(trimmed) && trimmed[n] == f.ch {
		n++
	}
	return n >= f.n && n == len(trimmed)
}

// findSection 은 name 에 맞는 헤딩부터 같거나 더 높은 수준의 다음 헤딩 직전까지를
// 1부터 세는 포함 범위로 돌려준다. 정확 일치를 부분 일치보다 우선한다.
func findSection(lines []string, hs []Heading, name string) (start, end int, ok bool) {
	want := normalize(name)
	idx := -1
	for i, h := range hs {
		if normalize(h.Text) == want {
			idx = i
			break
		}
	}
	if idx < 0 {
		for i, h := range hs {
			if strings.Contains(normalize(h.Text), want) {
				idx = i
				break
			}
		}
	}
	if idx < 0 {
		return 0, 0, false
	}
	h := hs[idx]
	end = len(lines)
	for _, next := range hs[idx+1:] {
		if next.Level <= h.Level {
			end = next.Line - 1
			break
		}
	}
	return h.Line, end, true
}

func normalize(s string) string {
	s = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(s), "#"))
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// previewEnd 는 목차 모드 앞부분의 끝 줄이다. ## 이하 두 번째 헤딩 직전에서 끊고,
// previewMaxLines 를 넘기지 않는다.
func previewEnd(hs []Heading, total int) int {
	end := previewMaxLines
	seen := 0
	for _, h := range hs {
		if h.Level > previewHeadingLevel {
			continue
		}
		seen++
		if seen == 2 {
			if h.Line-1 < end {
				end = h.Line - 1
			}
			break
		}
	}
	if end > total {
		end = total
	}
	if end < 1 {
		end = 1
	}
	return end
}

func withLines(v View, mode string, lines []string, start, end int) View {
	v.Mode = mode
	v.Start, v.End = start, end
	v.Text = strings.Join(lines[start-1:end], "\n")
	return v
}

// Render 는 View 를 LLM 이 읽을 텍스트로 만든다. 본문은 JSON 문자열로 감싸지 않는다.
// JSON 으로 감싸면 줄바꿈·따옴표가 이스케이프되고 HTML 이스케이프까지 겹쳐
// Mermaid 의 --> 같은 문자가 몇 배로 부풀기 때문이다.
// meta 는 머리말에 "key: value" 로 순서대로 싣는다(빈 값은 생략).
func Render(v View, meta [][2]string) string {
	var b strings.Builder
	for _, kv := range meta {
		if kv[1] != "" {
			fmt.Fprintf(&b, "%s: %s\n", kv[0], kv[1])
		}
	}
	switch v.Mode {
	case ModeFull:
		fmt.Fprintf(&b, "view: full (%d줄, %d바이트)\n", v.Total, v.Bytes)
	default:
		if v.End > 0 {
			fmt.Fprintf(&b, "view: %s, %d-%d줄 / 전체 %d줄 (%d바이트)\n", v.Mode, v.Start, v.End, v.Total, v.Bytes)
		} else {
			fmt.Fprintf(&b, "view: %s, 전체 %d줄 (%d바이트)\n", v.Mode, v.Total, v.Bytes)
		}
	}
	if v.Note != "" {
		fmt.Fprintf(&b, "note: %s\n", v.Note)
	}
	if len(v.Outline) > 0 {
		b.WriteString("outline:\n")
		for _, h := range v.Outline {
			fmt.Fprintf(&b, "  L%d %s %s\n", h.Line, strings.Repeat("#", h.Level), h.Text)
		}
	}
	if v.Text != "" {
		b.WriteString("---\n")
		b.WriteString(v.Text)
	}
	return b.String()
}
