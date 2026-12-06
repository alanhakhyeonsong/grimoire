package excerpt_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/alanhakhyeonsong/grimoire/internal/excerpt"
)

const doc = `---
title: 샘플
# yaml 주석은 헤딩이 아니다
---
# 샘플 문서
도입부

## 1) 결론
결론 본문

### 1.1 세부
세부 본문
` + "```bash\n# 코드 안의 주석은 헤딩이 아니다\n```" + `

## 2) 설계 (Design)
설계 본문
## C#
끝`

func TestOutlineSkipsFrontmatterAndFences(t *testing.T) {
	hs := excerpt.Outline(strings.Split(doc, "\n"))
	var got []string
	for _, h := range hs {
		got = append(got, fmt.Sprintf("%d:%s", h.Level, h.Text))
	}
	want := []string{"1:샘플 문서", "2:1) 결론", "3:1.1 세부", "2:2) 설계 (Design)", "2:C#"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("목차 불일치\n got %v\nwant %v", got, want)
	}
	if hs[0].Line != 5 {
		t.Errorf("첫 헤딩은 5번째 줄이어야 함, got %d", hs[0].Line)
	}
}

// 섹션은 하위 헤딩을 포함하고, 같은 수준의 다음 헤딩 직전에서 끝난다.
func TestSectionIncludesSubheadings(t *testing.T) {
	v := excerpt.Build(doc, excerpt.Request{Section: "1) 결론"}, 1<<20)
	if v.Mode != excerpt.ModeSection {
		t.Fatalf("section 모드 기대, got %s", v.Mode)
	}
	if !strings.Contains(v.Text, "세부 본문") || strings.Contains(v.Text, "설계 본문") {
		t.Fatalf("섹션 범위가 잘못됨:\n%s", v.Text)
	}
}

// 부분 일치·대소문자 무시로도 찾는다.
func TestSectionPartialCaseInsensitive(t *testing.T) {
	v := excerpt.Build(doc, excerpt.Request{Section: "design"}, 1<<20)
	if v.Mode != excerpt.ModeSection || !strings.Contains(v.Text, "설계 본문") {
		t.Fatalf("부분 일치 실패: mode=%s text=%q", v.Mode, v.Text)
	}
}

// 없는 섹션이면 본문 대신 목차와 안내를 준다.
func TestSectionNotFoundReturnsOutline(t *testing.T) {
	v := excerpt.Build(doc, excerpt.Request{Section: "없는 절"}, 1<<20)
	if v.Mode != excerpt.ModeOutline || v.Text != "" || len(v.Outline) == 0 || v.Note == "" {
		t.Fatalf("목차+안내 기대, got %+v", v)
	}
}

func TestRangeClampsAndHintsNext(t *testing.T) {
	v := excerpt.Build(doc, excerpt.Request{Offset: 2, Limit: 3}, 1<<20)
	if v.Start != 2 || v.End != 4 || !strings.Contains(v.Note, "offset=5") {
		t.Fatalf("범위 2-4와 다음 offset 안내 기대, got %+v", v)
	}
	last := excerpt.Build(doc, excerpt.Request{Offset: v.Total, Limit: 100}, 1<<20)
	if last.End != v.Total || last.Note != "" {
		t.Fatalf("마지막 줄에서 끝나야 함, got %+v", last)
	}
	over := excerpt.Build(doc, excerpt.Request{Offset: v.Total + 10}, 1<<20)
	if over.Text != "" || over.Note == "" {
		t.Fatalf("범위 밖 offset 은 빈 본문과 안내, got %+v", over)
	}
}

// 작으면 전문, 크면 목차와 앞부분, full 이면 크기와 상관없이 전문.
func TestBuildSizeThreshold(t *testing.T) {
	small := excerpt.Build(doc, excerpt.Request{}, len(doc))
	if small.Mode != excerpt.ModeFull || small.Text != doc {
		t.Fatalf("임계값 이하는 전문 기대, got %s", small.Mode)
	}
	big := excerpt.Build(doc, excerpt.Request{}, len(doc)-1)
	if big.Mode != excerpt.ModeOutline || len(big.Outline) == 0 {
		t.Fatalf("임계값 초과는 목차 기대, got %s", big.Mode)
	}
	if strings.Contains(big.Text, "결론 본문") {
		t.Errorf("앞부분은 두 번째 ## 헤딩 전에서 끊겨야 함:\n%s", big.Text)
	}
	full := excerpt.Build(doc, excerpt.Request{Full: true}, 1)
	if full.Mode != excerpt.ModeFull {
		t.Fatalf("full:true 는 전문 기대, got %s", full.Mode)
	}
}

// 렌더 결과는 JSON 이스케이프 없이 원문 기호를 그대로 담는다.
func TestRenderKeepsRawText(t *testing.T) {
	v := excerpt.Build("A --> B & <C>", excerpt.Request{}, 1<<20)
	out := excerpt.Render(v, [][2]string{{"path", "x.md"}, {"warning", ""}})
	if !strings.Contains(out, "A --> B & <C>") || strings.Contains(out, "warning:") {
		t.Fatalf("원문 유지·빈 메타 생략 실패:\n%s", out)
	}
	if !strings.HasPrefix(out, "path: x.md\nview: full") {
		t.Errorf("머리말 형식 불일치:\n%s", out)
	}
}

// 정보 문자열이 붙은 줄은 펜스를 닫지 않고, 긴 펜스는 짧은 펜스로 닫히지 않는다.
func TestOutlineFenceClosingRules(t *testing.T) {
	cases := map[string][]string{
		"````md\n```\n# inside\n````\n# Real\n## Real2": {"Real", "Real2"},
		"```\ncode\n```bash\n# fake\n```\n# Real":       {"Real"},
		"~~~\n# fake\n```\n~~~~\n# Real":                {"Real"},
	}
	for in, want := range cases {
		var got []string
		for _, h := range excerpt.Outline(strings.Split(in, "\n")) {
			got = append(got, h.Text)
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("입력 %q\n got %v\nwant %v", in, got, want)
		}
	}
}

// BOM 이 붙은 파일도 frontmatter 를 건너뛴다.
func TestOutlineSkipsFrontmatterWithBOM(t *testing.T) {
	hs := excerpt.Outline(strings.Split("\ufeff---\ntitle: x\n# yaml comment\n---\n# Real", "\n"))
	if len(hs) != 1 || hs[0].Text != "Real" {
		t.Fatalf("BOM 파일에서 Real 하나만 기대, got %+v", hs)
	}
}
