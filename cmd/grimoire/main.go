// grimoire 는 stdio MCP 서버다.
//
// 툴: get_index / search / read_note / links / write_note / get_context /
// get_runbook / lint / suggest_frontmatter / new_study.
// 시작 시 KB 를 인덱싱하고 stdin/stdout 으로 MCP 프로토콜을 처리한다.
// 주의: stdio 의 stdout 은 JSON-RPC 채널이므로 로깅은 stderr 로만 한다.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/alanhakhyeonsong/grimoire/internal/boundary"
	"github.com/alanhakhyeonsong/grimoire/internal/compiler"
	"github.com/alanhakhyeonsong/grimoire/internal/config"
	"github.com/alanhakhyeonsong/grimoire/internal/contextsig"
	"github.com/alanhakhyeonsong/grimoire/internal/excerpt"
	"github.com/alanhakhyeonsong/grimoire/internal/frontmatter"
	"github.com/alanhakhyeonsong/grimoire/internal/index"
	"github.com/alanhakhyeonsong/grimoire/internal/ollama"
	"github.com/alanhakhyeonsong/grimoire/internal/study"
	"github.com/alanhakhyeonsong/grimoire/internal/writer"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// writeMu 는 write_note 의 파일·인덱스 갱신을 직렬화한다.
var writeMu sync.Mutex

// readMaxBytes 를 넘는 노트를 범위 지정 없이 읽으면 전문 대신 목차와 앞부분을 준다.
// ~/memo 기준 노트 크기 중앙값(약 12KB)에 맞춰, 절반가량은 지금처럼 한 번에 전문을 받는다.
const readMaxBytes = 12 * 1024

// runbookListLimit 는 get_runbook 의 기본 후보 목록 수다.
const runbookListLimit = 20

type getIndexInput struct {
	Type   string `json:"type,omitempty" jsonschema:"필터: 문서 타입(analysis, guide, runbook, log 등)"`
	Domain string `json:"domain,omitempty" jsonschema:"필터: 도메인(backend, sre, infra-network 등)"`
	Dir    string `json:"dir,omitempty" jsonschema:"필터: 디렉토리 prefix(예: sre-guides)"`
	Limit  int    `json:"limit,omitempty" jsonschema:"최대 결과 수(기본 50)"`
}

type searchInput struct {
	Query string   `json:"query" jsonschema:"검색어(FTS5 키워드)"`
	Tags  []string `json:"tags,omitempty" jsonschema:"태그 필터(AND)"`
	Dir   string   `json:"dir,omitempty" jsonschema:"디렉토리 prefix 필터"`
	Limit int      `json:"limit,omitempty" jsonschema:"최대 결과 수(기본 5)"`
}

type readNoteInput struct {
	Path    string `json:"path" jsonschema:"KB 루트 기준 상대경로(예: sre-guides/dev-sre-install-guide.md)"`
	Section string `json:"section,omitempty" jsonschema:"이 헤딩의 절만 읽는다(헤딩 텍스트, 부분 일치 허용). 하위 헤딩 포함"`
	Offset  int    `json:"offset,omitempty" jsonschema:"시작 줄(1부터). 목차의 L 번호를 그대로 쓴다"`
	Limit   int    `json:"limit,omitempty" jsonschema:"읽을 줄 수(offset 만 주면 200)"`
	Full    bool   `json:"full,omitempty" jsonschema:"크기와 상관없이 전문을 읽는다. 큰 노트는 컨텍스트를 크게 차지하니 꼭 필요할 때만"`
}

type linksInput struct {
	Path string `json:"path" jsonschema:"KB 루트 기준 상대경로"`
}

type lintInput struct {
	Limit int `json:"limit,omitempty" jsonschema:"findings 최대 수(기본 50, 0=무제한)"`
}

type suggestFrontmatterInput struct {
	Path  string `json:"path" jsonschema:"KB 루트 기준 상대경로. Ollama 가 frontmatter 후보를 제안한다(차단경로 거부)"`
	Apply bool   `json:"apply,omitempty" jsonschema:"true 면 누락된 frontmatter 키만 기록(기존 키는 절대 덮어쓰지 않음). 기본 false=제안만"`
}

type getContextInput struct {
	Cwd   string `json:"cwd" jsonschema:"현재 작업 디렉토리 절대경로. jump 레지스트리 역매핑으로 project 를 추론한다"`
	Limit int    `json:"limit,omitempty" jsonschema:"런북/노트 후보 각 최대 수(기본 10)"`
}

type getRunbookInput struct {
	Name    string `json:"name,omitempty" jsonschema:"런북 이름/키워드(title·path·tags 매칭). 생략 시 전체 런북 목록만 반환"`
	Section string `json:"section,omitempty" jsonschema:"런북에서 이 헤딩의 절만 읽는다"`
	Offset  int    `json:"offset,omitempty" jsonschema:"시작 줄(1부터). 목차의 L 번호를 그대로 쓴다"`
	Limit   int    `json:"limit,omitempty" jsonschema:"name 이 없으면 목록 최대 수(기본 20), name 이 있으면 읽을 줄 수(offset 과 함께)"`
	Full    bool   `json:"full,omitempty" jsonschema:"크기와 상관없이 런북 전문을 읽는다"`
}

type newStudyInput struct {
	Topic string `json:"topic" jsonschema:"학습 주제/자료 제목. 학습 디렉토리와 README 제목이 된다"`
	Kind  string `json:"kind,omitempty" jsonschema:"자료 종류: course(강의)/book(기술서적)/ai(AI 대화 기반)/docs(공식문서)/self(자가 탐구). 생략 시 self. 종류에 따라 메타 항목과 하위 구조가 달라진다"`
	Slug  string `json:"slug,omitempty" jsonschema:"디렉토리명(kebab). 생략 시 topic 에서 생성"`

	Source  string   `json:"source,omitempty" jsonschema:"출처. 강의=플랫폼, 책=출판사, ai=모델/도구, docs=문서명, self=참고한 것"`
	Author  string   `json:"author,omitempty" jsonschema:"강사/저자(해당하는 경우)"`
	URL     string   `json:"url,omitempty" jsonschema:"자료 URL"`
	Version string   `json:"version,omitempty" jsonschema:"대상 버전(공식문서·도구 학습 시 중요)"`
	Goal    string   `json:"goal,omitempty" jsonschema:"왜 배우는가, 무엇을 얻고 싶은가"`
	Units   []string `json:"units,omitempty" jsonschema:"커리큘럼 단위 목록(알고 있으면). 강의=섹션, 책=장, 그 외=다룰 주제. 진행 체크리스트가 된다"`

	// v0.3.0 필드명 하위호환. 신규 필드가 비었을 때만 쓰인다.
	Course     string   `json:"course,omitempty" jsonschema:"(구) topic 과 동일"`
	Platform   string   `json:"platform,omitempty" jsonschema:"(구) source 와 동일"`
	Instructor string   `json:"instructor,omitempty" jsonschema:"(구) author 와 동일"`
	Sections   []string `json:"sections,omitempty" jsonschema:"(구) units 와 동일"`
}

type writeNoteInput struct {
	Title     string   `json:"title" jsonschema:"문서 제목(H1/frontmatter title)"`
	Content   string   `json:"content" jsonschema:"마크다운 본문(frontmatter 제외; 엔진이 frontmatter 를 생성해 앞에 붙인다)"`
	Type      string   `json:"type,omitempty" jsonschema:"문서 타입(analysis/guide/runbook/reflection/blog 등). dir 미지정 시 분류에 사용"`
	Domain    string   `json:"domain,omitempty" jsonschema:"도메인(backend/sre/infra-network 등). type 와 함께 dir 역매핑을 좁힌다"`
	Dir       string   `json:"dir,omitempty" jsonschema:"저장 디렉토리(taxonomy 키) 직접 지정. 주면 type/domain 역매핑 생략"`
	Tags      []string `json:"tags,omitempty" jsonschema:"태그 목록(생략 시 도메인 기본값)"`
	Status    string   `json:"status,omitempty" jsonschema:"draft/active/done/archived(기본 active)"`
	Slug      string   `json:"slug,omitempty" jsonschema:"파일명 핵심부(kebab). 생략 시 title 에서 생성"`
	Date      string   `json:"date,omitempty" jsonschema:"YYYY-MM-DD. 날짜기반 네이밍 dir 에 사용(기본 오늘)"`
	Overwrite bool     `json:"overwrite,omitempty" jsonschema:"기존 파일 덮어쓰기 허용(기본 false)"`
}

// textResult 는 v 를 JSON 텍스트로 돌려준다. HTML 이스케이프를 끈다.
// 켜 두면 <, >, & 가 \u003c 같은 6자로 바뀌어 Mermaid·제네릭 표기가 부풀어 오른다.
func textResult(v any) (*mcp.CallToolResult, any, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, nil, err
	}
	return plainResult(strings.TrimRight(buf.String(), "\n"))
}

// plainResult 는 본문을 JSON 으로 감싸지 않고 그대로 돌려준다(read_note·get_runbook).
func plainResult(text string) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: text}},
	}, nil, nil
}

func main() {
	cfgPath := "kb.config.json"
	if v := os.Getenv("GRIMOIRE_CONFIG"); v != "" {
		cfgPath = v
	}
	if len(os.Args) > 1 {
		cfgPath = os.Args[1]
	}

	c, err := config.Load(cfgPath)
	if err != nil {
		log.Fatalln("설정 로드 실패:", err)
	}

	// 시작 시 mtime 기반 증분 동기화. 전체 재인덱싱을 없애
	// idle 메모리·시작 시간을 절감한다. 인덱스 손상 시 reindex CLI 로 전체 복구.
	st, db, err := index.Sync(c)
	if err != nil {
		log.Fatalln("인덱싱 실패:", err)
	}
	defer db.Close()
	log.Printf("grimoire: 동기화 완료 (총 %d건 / 갱신 %d, 변경없음 %d, 삭제 %d, 차단 %d 제외)",
		st.Indexed, st.Updated, st.Unchanged, st.Deleted, st.ExcludedByPolicy)
	rememberUnclassified(st)
	warnUnclassified(st)

	s := mcp.NewServer(&mcp.Implementation{Name: "grimoire", Version: "0.4.0"}, nil)

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_index",
		Description: "KB 목차 조회(제목·태그·요약·경로). Claude가 읽을 페이지를 고르는 라우팅용. 차단 경로는 제외됨.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in getIndexInput) (*mcp.CallToolResult, any, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		entries, err := db.GetIndex(in.Type, in.Domain, in.Dir, limit)
		if err != nil {
			return nil, nil, err
		}
		return textResult(withUnclassified(map[string]any{"count": len(entries), "notes": entries}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "search",
		Description: "KB 전문검색(FTS5 키워드 + 태그/디렉토리 필터). 단어는 앞부분 일치라 조사가 붙어도 찾는다. 모든 단어를 포함하는 결과가 없으면 OR 로 다시 찾아 mode:or-fallback 을 붙인다. 결과의 summary·snippet 으로 맞는 문서인지, bytes(frontmatter 를 뺀 본문 크기)로 전문을 읽을지 판단하라. 차단 경로는 제외됨.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in searchInput) (*mcp.CallToolResult, any, error) {
		if strings.TrimSpace(in.Query) == "" {
			return nil, nil, fmt.Errorf("query 가 비어 있습니다")
		}
		limit := in.Limit
		if limit <= 0 {
			limit = 5
		}
		hits, mode, err := db.SearchWithMode(in.Query, in.Tags, in.Dir, limit)
		if err != nil {
			return nil, nil, err
		}
		out := map[string]any{"count": len(hits), "hits": hits}
		if mode == index.SearchModeOrFallback {
			out["mode"] = mode
			out["note"] = "모든 단어를 포함한 결과가 없어 일부 단어만 일치하는 결과입니다."
		}
		return textResult(withUnclassified(out))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "read_note",
		Description: "노트 본문 읽기(경로 명시 단건). 12KB 를 넘는 노트는 범위를 주지 않으면 목차(L 줄번호)와 앞부분만 준다. section(헤딩) 또는 offset/limit 으로 필요한 부분만 읽고, full:true 는 전문이 꼭 필요할 때만 쓴다. 차단 경로도 명시 지목 시 허용되나 사적 자료 경고가 붙는다.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in readNoteInput) (*mcp.CallToolResult, any, error) {
		rel := filepath.ToSlash(filepath.Clean(in.Path))
		if strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return nil, nil, fmt.Errorf("잘못된 경로입니다: %s", in.Path)
		}
		abs := filepath.Join(c.KB.Root, rel)
		data, err := os.ReadFile(abs)
		if err != nil {
			return nil, nil, fmt.Errorf("노트를 읽을 수 없습니다: %s", rel)
		}
		// 디렉토리 차단에 더해, 파일의 현재 ai_access(명시값 + 미등록 dir
		// fail-safe 추론값)도 실시간 판정에 포함한다. 인덱스가 갱신되기 전이라도
		// 사적 노트를 즉시 인지·경고하기 위함이다.
		note, _ := frontmatter.Parse(string(data), rel, 0, c)
		isPrivate := boundary.IsPrivateDir(rel, c) || boundary.IsPrivateAccess(note.AIAccess, c)
		if isPrivate && !c.Boundary.SingleReadAllowedInPrivate {
			return nil, nil, fmt.Errorf("차단 경로입니다(읽기 비허용): %s", rel)
		}
		warning := ""
		if isPrivate {
			warning = "이 문서는 지식베이스에서 제외된 사적 자료입니다. 다른 작업의 판단 근거로 사용하지 마세요."
		}
		view := excerpt.Build(string(data), excerpt.Request{
			Section: in.Section, Offset: in.Offset, Limit: in.Limit, Full: in.Full,
		}, readMaxBytes)
		return plainResult(excerpt.Render(view, [][2]string{{"path", rel}, {"warning", warning}}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "links",
		Description: "노트의 [[wikilink]] 그래프 조회(outgoing/incoming).",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in linksInput) (*mcp.CallToolResult, any, error) {
		rel := filepath.ToSlash(filepath.Clean(in.Path))
		out, inc, err := db.LinksOf(rel)
		if err != nil {
			return nil, nil, err
		}
		return textResult(map[string]any{"path": rel, "outgoing": out, "incoming": inc})
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_context",
		Description: "작업 경로 인지 컨텍스트. cwd 를 jump 레지스트리로 역매핑해 project 를 추론하고, 관련 런북·노트 후보를 좁혀 반환한다. 사용자가 프로젝트를 말하지 않아도 맥락을 확보하는 라우팅용. 신호원 미설정 시 enabled:false.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in getContextInput) (*mcp.CallToolResult, any, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = 10
		}
		res := contextsig.Resolve(c, in.Cwd)
		runbooks, notes, err := db.ContextCandidates(res.Project, limit)
		if err != nil {
			return nil, nil, err
		}
		hint := res.Note
		if res.Project != "" {
			hint = "project '" + res.Project + "' 추론됨. 아래 런북/노트를 read_note 로 확인하세요."
		} else if res.Enabled && hint == "" {
			hint = "project 미추론 — 사용 가능한 런북 목록만 반환."
		}
		return textResult(withUnclassified(map[string]any{
			"cwd": in.Cwd, "enabled": res.Enabled, "project": res.Project,
			"projectPath": res.ProjectPath, "runbooks": runbooks, "notes": notes,
			"hint": hint,
		}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "get_runbook",
		Description: "반복 작업 절차(type:runbook) 반환. name 지정 시 가장 잘 맞는 런북 본문을 바로 반환(배포·클러스터 접속 등), 생략 시 전체 런북 목록. 12KB 를 넘는 런북은 목차와 앞부분만 주니 section 또는 offset/limit 으로 필요한 부분을 읽는다. 차단 경로는 제외.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in getRunbookInput) (*mcp.CallToolResult, any, error) {
		// name 이 있으면 limit 은 본문 줄 수다. 후보 목록 수는 기본값으로 고정한다.
		limit := runbookListLimit
		if in.Name == "" && in.Limit > 0 {
			limit = in.Limit
		}
		list, err := db.Runbooks(in.Name, limit)
		if err != nil {
			return nil, nil, err
		}
		if in.Name == "" {
			return textResult(map[string]any{"count": len(list), "runbooks": list})
		}
		if len(list) == 0 {
			return textResult(map[string]any{"count": 0, "message": "일치하는 런북이 없습니다: " + in.Name})
		}
		// best match: 파일명(확장자 제외) 또는 title 이 name 과 정확히 일치하면 우선, 아니면 최신순 1번째
		best := list[0]
		for _, e := range list {
			base := strings.TrimSuffix(filepath.Base(e.Path), ".md")
			if base == in.Name || e.Title == in.Name {
				best = e
				break
			}
		}
		abs := filepath.Join(c.KB.Root, best.Path)
		data, rerr := os.ReadFile(abs)
		if rerr != nil {
			return nil, nil, fmt.Errorf("런북 본문을 읽을 수 없습니다: %s", best.Path)
		}
		others := make([]string, 0, len(list))
		for _, e := range list {
			if e.Path != best.Path {
				others = append(others, e.Path)
			}
		}
		view := excerpt.Build(string(data), excerpt.Request{
			Section: in.Section, Offset: in.Offset, Limit: in.Limit, Full: in.Full,
		}, readMaxBytes)
		return plainResult(excerpt.Render(view, [][2]string{
			{"matched", best.Path}, {"title", best.Title}, {"others", strings.Join(others, ", ")},
		}))
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "lint",
		Description: "KB 건강검진(Ollama 불필요). frontmatter 결손/누락 코어필드/dangling [[wikilink]] 을 노트별로 보고한다. 차단 경로는 제외.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in lintInput) (*mcp.CallToolResult, any, error) {
		limit := in.Limit
		if limit == 0 {
			limit = 50
		}
		rep, err := compiler.Lint(c, db, limit)
		if err != nil {
			return nil, nil, err
		}
		return textResult(rep)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "suggest_frontmatter",
		Description: "Ollama 컴파일러(옵션). 노트 본문을 읽고 frontmatter 후보(title/type/tags/summary)를 제안한다. apply:true 면 누락된 코어 키만 기록(기존 키 덮어쓰기 금지, atomic). config ollama.enabled=false 거나 서버 미가동이면 ok:false. 차단 경로 거부.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in suggestFrontmatterInput) (*mcp.CallToolResult, any, error) {
		if strings.TrimSpace(in.Path) == "" {
			return nil, nil, fmt.Errorf("path 가 필요합니다")
		}
		oll, oerr := ollama.New(c)
		if oerr != nil {
			return textResult(map[string]any{"ok": false, "reason": "ollama-disabled", "message": oerr.Error()})
		}
		if !oll.Available(ctx) {
			return textResult(map[string]any{"ok": false, "reason": "ollama-unreachable",
				"message": "Ollama 서버에 연결할 수 없습니다(ollama serve 실행 확인)."})
		}
		prop, err := compiler.Suggest(ctx, c, oll, in.Path)
		if err != nil {
			return textResult(map[string]any{"ok": false, "reason": "suggest-failed", "message": err.Error()})
		}
		out := map[string]any{"ok": true, "path": in.Path, "model": oll.Model(), "proposal": prop, "applied": false}
		if !in.Apply {
			out["note"] = "제안만 반환(apply:false). 검수 후 apply:true 로 누락 키만 기록하세요."
			return textResult(out)
		}

		// apply: 파일·인덱스 변경을 write_note 와 같은 mutex 로 직렬화
		writeMu.Lock()
		defer writeMu.Unlock()
		fields := compiler.BuildFields(c, in.Path, prop)
		ar, aerr := compiler.Apply(c, in.Path, fields)
		if aerr != nil {
			return textResult(map[string]any{"ok": false, "reason": "apply-failed", "message": aerr.Error(), "proposal": prop})
		}
		out["applied"] = true
		out["apply_result"] = ar
		// 인덱스 증분 갱신(차단/사적은 제외 유지)
		if !boundary.IsPrivateDir(ar.Path, c) {
			abs := filepath.Join(c.KB.Root, ar.Path)
			if raw, rerr := os.ReadFile(abs); rerr == nil {
				mtime := time.Now().UnixMilli()
				if info, serr := os.Stat(abs); serr == nil {
					mtime = info.ModTime().UnixMilli()
				}
				note, _ := frontmatter.Parse(string(raw), ar.Path, mtime, c)
				if !boundary.IsPrivateAccess(note.AIAccess, c) {
					_ = db.DeletePath(ar.Path)
					_ = db.Upsert(note)
				}
			}
		}
		return textResult(out)
	})

	mcp.AddTool(s, &mcp.Tool{
		Name:        "write_note",
		Description: "분류 규약에 맞춰 KB 에 노트 저장. type/domain 으로 dir 자동결정(또는 dir 명시), 파일명·frontmatter 자동생성, atomic write. 분류 모호 시 후보 dir 와 함께 ok:false 반환. redact 대상 dir 은 사내 식별자 발견 시 저장 거부.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in writeNoteInput) (*mcp.CallToolResult, any, error) {
		// write 는 파일 stat/rename + 인덱스 갱신이 얽혀 있어 직렬화한다
		// (동시 호출 시 exists 판정·쓰기 레이스 방지).
		writeMu.Lock()
		defer writeMu.Unlock()
		if strings.TrimSpace(in.Title) == "" && strings.TrimSpace(in.Slug) == "" {
			return nil, nil, fmt.Errorf("title 또는 slug 가 필요합니다")
		}
		res, err := writer.Write(c, writer.Request{
			Title: in.Title, Content: in.Content, Type: in.Type, Domain: in.Domain,
			Dir: in.Dir, Tags: in.Tags, Status: in.Status, Slug: in.Slug,
			Date: in.Date, Overwrite: in.Overwrite,
		}, time.Now())
		if err != nil {
			var ce *writer.ClassifyError
			var re *writer.RedactError
			var ee *writer.ExistsError
			switch {
			case errors.As(err, &ce):
				return textResult(map[string]any{"ok": false, "reason": "classify", "message": ce.Msg, "candidates": ce.Candidates})
			case errors.As(err, &re):
				return textResult(map[string]any{"ok": false, "reason": "redact", "dir": re.Dir, "matches": re.Matches, "message": re.Error()})
			case errors.As(err, &ee):
				return textResult(map[string]any{"ok": false, "reason": "exists", "path": ee.Path, "message": ee.Error()})
			default:
				return nil, nil, err
			}
		}

		// 인덱스 증분 갱신 (차단/사적 경로는 인덱스에서 제외 유지)
		indexed := false
		indexErr := ""
		private := boundary.IsPrivateDir(res.Path, c)
		if !private {
			abs := filepath.Join(c.KB.Root, res.Path)
			raw, rerr := os.ReadFile(abs)
			if rerr != nil {
				indexErr = "read: " + rerr.Error()
			} else {
				// 실제 파일 mtime 으로 인덱싱해야 다음 시작의 Sync 가
				// 이 노트를 변경됨으로 오인(중복 재인덱싱)하지 않는다.
				mtime := time.Now().UnixMilli()
				if info, serr := os.Stat(abs); serr == nil {
					mtime = info.ModTime().UnixMilli()
				}
				note, _ := frontmatter.Parse(string(raw), res.Path, mtime, c)
				if boundary.IsPrivateAccess(note.AIAccess, c) {
					private = true
				} else if derr := db.DeletePath(res.Path); derr != nil {
					indexErr = "delete: " + derr.Error()
				} else if uerr := db.Upsert(note); uerr != nil {
					indexErr = "upsert: " + uerr.Error()
				} else {
					indexed = true
				}
			}
		}

		warn := ""
		if private {
			warn = "차단/사적 경로에 저장됨 — 인덱스/검색에서 제외(push 허용)."
		}
		if indexErr != "" {
			warn = strings.TrimSpace(warn + " 인덱스 갱신 실패(" + indexErr + ") — reindex 로 복구 가능.")
		}
		if res.RedactScanned && len(c.Redact.Patterns) == 0 {
			warn = strings.TrimSpace(warn + " redact 대상 dir 이나 redact.patterns 가 비어 스캔이 사실상 비활성입니다.")
		}
		return textResult(map[string]any{
			"ok": true, "path": res.Path, "dir": res.Dir, "file": res.File,
			"type": res.Type, "ai_access": res.AIAccess, "indexed": indexed,
			"private": private, "warning": warn,
		})
	})

	mcp.AddTool(s, &mcp.Tool{
		Name: "new_study",
		Description: "새 학습 주제의 노트 공간을 만든다. '주제 1개 = 디렉토리 1개' 규칙으로 " +
			"README(메타·고정 관점·진행 체크리스트) + notes/(요약) + deep-dive/(직접 판 심화)를 생성한다. " +
			"kind 로 자료 종류(강의/기술서적/AI 대화/공식문서/자가 탐구)를 지정하면 메타 항목과 하위 구조가 그에 맞게 바뀐다. " +
			"모든 요약이 거쳐야 할 고정 관점은 config 의 study.lenses 로 정한다. 이미 있으면 덮지 않고 거부한다.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in newStudyInput) (*mcp.CallToolResult, any, error) {
		// 디렉토리 생성 + 인덱스 갱신이 얽히므로 write_note 와 같은 락으로 직렬화한다.
		writeMu.Lock()
		defer writeMu.Unlock()

		res, err := study.Scaffold(c, study.Request{
			Topic: in.Topic, Kind: in.Kind, Slug: in.Slug,
			Source: in.Source, Author: in.Author, URL: in.URL,
			Version: in.Version, Goal: in.Goal, Units: in.Units,

			Course: in.Course, Platform: in.Platform,
			Instructor: in.Instructor, Sections: in.Sections,
		}, time.Now())
		if err != nil {
			var ee *study.ExistsError
			if errors.As(err, &ee) {
				return textResult(map[string]any{
					"ok": false, "reason": "exists", "dir": ee.Dir,
					"message": ee.Error() + " (이어서 쓰려면 그 디렉토리에 직접 노트를 추가하세요)",
				})
			}
			return nil, nil, err
		}

		// 생성한 README 를 인덱스에 즉시 반영한다(차단 경로면 건너뛴다).
		indexed := false
		if !boundary.IsPrivateDir(res.Index, c) {
			abs := filepath.Join(c.KB.Root, res.Index)
			if raw, rerr := os.ReadFile(abs); rerr == nil {
				mtime := time.Now().UnixMilli()
				if info, serr := os.Stat(abs); serr == nil {
					mtime = info.ModTime().UnixMilli()
				}
				note, _ := frontmatter.Parse(string(raw), res.Index, mtime, c)
				if !boundary.IsPrivateAccess(note.AIAccess, c) {
					_ = db.DeletePath(res.Index)
					if uerr := db.Upsert(note); uerr == nil {
						indexed = true
					}
				}
			}
		}

		return textResult(map[string]any{
			"ok": true, "dir": res.Dir, "index": res.Index, "kind": res.Kind,
			"created": res.Created, "lenses": res.Lenses, "indexed": indexed,
			"next": "학습하며 " + res.Dir + "/notes/ 를 채우세요. 자료 범위를 넘어 " +
				"직접 판 주제는 deep-dive/ 로 분리합니다. 자세한 구조는 " + res.Index + " 참고.",
		})
	})

	// 주기 백그라운드 동기화: 시작 시 1회 Sync 에 더해, 세션 중 Obsidian 등으로
	// 추가/수정/사적전환(ai_access:private)된 노트를 재시작 없이 반영한다.
	// write_note 와 같은 writeMu 로 직렬화해 인덱스 갱신 레이스를 막는다.
	// (음수 간격 = 비활성, 시작 시 1회만)
	if c.Index.SyncIntervalSeconds > 0 {
		interval := time.Duration(c.Index.SyncIntervalSeconds) * time.Second
		go func() {
			ticker := time.NewTicker(interval)
			defer ticker.Stop()
			for range ticker.C {
				writeMu.Lock()
				st, serr := index.SyncWith(c, db)
				writeMu.Unlock()
				if serr != nil {
					log.Printf("grimoire: 주기 동기화 실패: %v", serr)
				} else if st.Updated+st.Deleted > 0 {
					log.Printf("grimoire: 주기 동기화 (갱신 %d, 삭제 %d, 차단 %d 제외)",
						st.Updated, st.Deleted, st.ExcludedByPolicy)
				}
				// 세션 중 새로 만든 폴더가 미등록이면 그 시점에 알린다.
				if serr == nil {
					rememberUnclassified(st)
				}
				warnUnclassified(st)
			}
		}()
		log.Printf("grimoire: 주기 동기화 활성 (%d초 간격)", c.Index.SyncIntervalSeconds)
	}

	log.Println("grimoire: stdio MCP 서버 시작")
	if err := s.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		log.Fatalln("서버 종료:", err)
	}
}

var (
	warnedDirsMu sync.Mutex
	warnedDirs   = map[string]bool{}

	unclassifiedMu     sync.Mutex
	unclassifiedNotice string
)

// rememberUnclassified 는 마지막 동기화의 미분류 누락 안내를 보관한다.
// 미분류 노트는 인덱스에 들어가지 않아 매 동기화마다 다시 집계되므로,
// 마지막 값이 곧 현재 상태다.
func rememberUnclassified(st index.Stats) {
	unclassifiedMu.Lock()
	defer unclassifiedMu.Unlock()
	unclassifiedNotice = index.UnclassifiedNotice(st.ExcludedUnclassified, st.UnclassifiedDirs)
}

// withUnclassified 는 검색·목차 응답에 미분류 누락 안내를 싣는다.
// stderr 경고는 아무도 읽지 않으므로, 결과가 비거나 모자랄 때 Claude 가
// "문서가 없다"고 단정하지 않고 원인을 사용자에게 전할 수 있게 한다.
func withUnclassified(m map[string]any) map[string]any {
	unclassifiedMu.Lock()
	defer unclassifiedMu.Unlock()
	if unclassifiedNotice != "" {
		m["unclassified"] = unclassifiedNotice
	}
	return m
}

// warnUnclassified 는 taxonomy 미등록이라 인덱스에서 빠진 디렉토리를 경고한다.
//
// 정책상 차단(locked_dirs 등)은 정상 동작이라 알릴 필요가 없지만, 미분류 누락은
// 대개 "새 폴더를 만들고 분류 규약을 갱신하지 않은" 사고다. 경고가 없으면 사용자는
// 문서가 검색되지 않는 이유를 알 수 없다.
// 같은 디렉토리를 주기 동기화마다 반복 출력하면 로그가 무의미해지므로,
// 이번에 처음 관측한 디렉토리만 알린다(세션 중 새 폴더 생성 시점에 1회).
func warnUnclassified(st index.Stats) {
	if st.ExcludedUnclassified == 0 {
		return
	}
	warnedDirsMu.Lock()
	defer warnedDirsMu.Unlock()

	fresh := make([]string, 0, len(st.UnclassifiedDirs))
	for _, d := range st.UnclassifiedDirs {
		if !warnedDirs[d] {
			warnedDirs[d] = true
			fresh = append(fresh, d)
		}
	}
	if len(fresh) == 0 {
		return
	}
	log.Printf("grimoire: [경고] 미분류 누락 %d건 — 아래 디렉토리가 taxonomy 미등록이라 검색에서 빠집니다: %s",
		st.ExcludedUnclassified, strings.Join(fresh, ", "))
	log.Printf("grimoire:   → 공개하려면 kb.config.json 의 taxonomy.directories 에 등록, " +
		"의도된 비공개라면 boundary.locked_dirs 에 추가하세요.")
}
