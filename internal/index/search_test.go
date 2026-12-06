package index_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alanhakhyeonsong/grimoire/internal/config"
	"github.com/alanhakhyeonsong/grimoire/internal/index"
)

// searchDB 는 notes/ 아래에 주어진 노트들을 공개 등록해 인덱싱한 DB 를 연다.
func searchDB(t *testing.T, files map[string]string) *index.DB {
	t.Helper()
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(root, "notes", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	c := &config.Config{}
	c.KB.Root = root
	c.KB.IndexPath = ".grimoire"
	c.Boundary.PrivateFrontmatter.Key = "ai_access"
	c.Boundary.PrivateFrontmatter.DenyValue = "private"
	c.Taxonomy.Directories = map[string]config.DirMeta{
		"notes": {Type: "note", Domain: "misc", AIAccess: "shared"},
	}
	_, db, err := index.Sync(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// 본문에 조사가 붙어 있어도("배포를") 어간("배포")으로 찾아야 한다.
func TestSearchMatchesKoreanWordWithParticle(t *testing.T) {
	db := searchDB(t, map[string]string{"a.md": "# 메모\n오늘 배포를 진행했다\n"})
	hits, mode, err := db.SearchWithMode("배포", nil, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || mode != index.SearchModeAnd {
		t.Fatalf("조사 붙은 단어 1건(and) 기대, got %d건 mode=%s", len(hits), mode)
	}
}

// 모든 단어를 포함한 노트가 없으면 OR 로 다시 찾고 모드를 알린다.
func TestSearchFallsBackToOrWhenAndIsEmpty(t *testing.T) {
	db := searchDB(t, map[string]string{
		"vault.md": "# Vault\noffsite vault 설정\n",
		"other.md": "# 기타\n관계없는 내용\n",
	})
	hits, mode, err := db.SearchWithMode("offsite vault seed", nil, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if mode != index.SearchModeOrFallback {
		t.Fatalf("or-fallback 기대, got %s", mode)
	}
	if len(hits) != 1 || hits[0].Path != "notes/vault.md" {
		t.Fatalf("vault.md 1건 기대, got %+v", hits)
	}
}

// 단어 하나로 0건이면 OR 재시도는 의미가 없으므로 and 모드 그대로 빈 결과다.
func TestSearchSingleTokenNoFallback(t *testing.T) {
	db := searchDB(t, map[string]string{"a.md": "# 메모\n내용\n"})
	hits, mode, err := db.SearchWithMode("kafka", nil, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 || mode != index.SearchModeAnd {
		t.Fatalf("빈 결과(and) 기대, got %d건 mode=%s", len(hits), mode)
	}
}

// FTS5 문법 문자나 기호뿐인 입력도 에러 없이 처리돼야 한다.
func TestSearchSpecialCharactersDoNotError(t *testing.T) {
	db := searchDB(t, map[string]string{"a.md": "# 메모\nNOT 연산자 설명\n"})
	for _, q := range []string{`"`, "-", "*", "NOT", "a:b (c)", "^x"} {
		if _, _, err := db.SearchWithMode(q, nil, "", 5); err != nil {
			t.Errorf("query %q 에서 에러: %v", q, err)
		}
	}
	if hits, _, _ := db.SearchWithMode("   ", nil, "", 5); len(hits) != 0 {
		t.Errorf("공백 질의는 빈 결과여야 함")
	}
}

// 제목 일치가 본문 일치보다 앞에 와야 한다(bm25 가중치).
func TestSearchRanksTitleAboveBody(t *testing.T) {
	db := searchDB(t, map[string]string{
		"body.md":  "# 일반 메모\n" + strings.Repeat("문장 ", 20) + "keycloak 언급\n",
		"title.md": "# Keycloak 설계\n" + strings.Repeat("문장 ", 20) + "\n",
	})
	hits, err := db.Search("keycloak", nil, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 || hits[0].Path != "notes/title.md" {
		t.Fatalf("제목 일치 노트가 첫 결과여야 함, got %+v", hits)
	}
}

// 결과에 판단 신호(summary, 일치 표시가 있는 snippet, bytes)가 실린다.
func TestSearchHitCarriesSignals(t *testing.T) {
	db := searchDB(t, map[string]string{
		"a.md": "---\ntitle: 테스트\nsummary: 요약 문장\n---\n# 테스트\nredis 단편화 분석\n",
	})
	hits, err := db.Search("redis", nil, "", 5)
	if err != nil || len(hits) != 1 {
		t.Fatalf("1건 기대, got %d err=%v", len(hits), err)
	}
	h := hits[0]
	if h.Summary == "" {
		t.Error("summary 가 비어 있음")
	}
	if !strings.Contains(h.Snippet, "«redis»") {
		t.Errorf("snippet 에 일치 표시가 없음: %q", h.Snippet)
	}
	if h.Bytes <= 0 {
		t.Errorf("bytes 가 0 이하: %d", h.Bytes)
	}
}

// 태그 필터는 쉼표 경계로 정확히 일치해야 한다("sre" 가 "sre-guides" 에 걸리면 안 됨).
func TestSearchTagFilterIsExact(t *testing.T) {
	db := searchDB(t, map[string]string{
		"a.md": "---\ntags: [sre-guides]\n---\n# A\nprometheus 설정\n",
		"b.md": "---\ntags: [sre, k8s]\n---\n# B\nprometheus 알림\n",
	})
	hits, err := db.Search("prometheus", []string{"sre"}, "", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Path != "notes/b.md" {
		t.Fatalf("태그 sre 정확 일치 b.md 1건 기대, got %+v", hits)
	}
}
