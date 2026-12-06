// Package index 는 SQLite FTS5 인덱스와 인덱서를 담당한다.
package index

import (
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/alanhakhyeonsong/grimoire/internal/frontmatter"
	_ "modernc.org/sqlite"
)

// DB 는 Grimoire 인덱스(재생성 가능한 파생 자산)다.
type DB struct{ sql *sql.DB }

// IndexEntry 는 get_index 결과 1건이다.
type IndexEntry struct {
	Path    string   `json:"path"`
	Title   string   `json:"title"`
	Type    string   `json:"type"`
	Domain  string   `json:"domain"`
	Tags    []string `json:"tags"`
	Date    string   `json:"date,omitempty"`
	Summary string   `json:"summary,omitempty"`
}

// SearchHit 는 search 결과 1건이다.
// Summary·Snippet·Bytes 는 호출자가 read_note 없이 "맞는 문서인가"와
// "전문을 읽을 만한 크기인가"를 판단하게 하는 신호다.
// Bytes 는 frontmatter 를 뺀 본문 크기라 파일 크기보다 조금 작다.
type SearchHit struct {
	Path    string `json:"path"`
	Title   string `json:"title"`
	Type    string `json:"type"`
	Date    string `json:"date,omitempty"`
	Summary string `json:"summary,omitempty"`
	Snippet string `json:"snippet,omitempty"`
	Bytes   int    `json:"bytes"`
}

// 검색 모드. 모든 토큰을 포함하는 AND 결과가 없을 때만 OR 로 한 번 더 찾는다.
const (
	SearchModeAnd        = "and"
	SearchModeOrFallback = "or-fallback"
)

// 검색 랭킹·스니펫 상수.
const (
	// bm25 컬럼 가중치: path(UNINDEXED), title, tags, body 순.
	// 제목·태그 일치를 본문 일치보다 앞세워 첫 결과 적중률을 높인다.
	bm25Weights = "0, 10, 5, 1"
	// snippet 토큰 수. 판단에 충분하면서 결과 1건당 토큰을 작게 유지한다.
	snippetTokens = 16
	// 이보다 짧은 토큰(rune 기준)은 prefix 검색하지 않는다(잡음 억제).
	minPrefixRunes = 2
)

// TypeCount 는 type 별 집계다.
type TypeCount struct {
	Type  string `json:"type"`
	Count int    `json:"count"`
}

func Open(indexDir string) (*DB, error) {
	if err := os.MkdirAll(indexDir, 0o755); err != nil {
		return nil, err
	}
	sdb, err := sql.Open("sqlite", filepath.Join(indexDir, "grimoire.db"))
	if err != nil {
		return nil, err
	}
	// 단일 연결로 직렬화: database/sql 의 연결 풀이 WAL 하에서 다중 연결로
	// 쓰기 경합 시 SQLITE_BUSY(database is locked)를 일으키는 것을 막는다.
	sdb.SetMaxOpenConns(1)
	for _, pragma := range []string{
		"PRAGMA journal_mode = WAL",
		"PRAGMA busy_timeout = 5000",
	} {
		if _, err := sdb.Exec(pragma); err != nil {
			return nil, err
		}
	}
	d := &DB{sql: sdb}
	if err := d.init(); err != nil {
		return nil, err
	}
	return d, nil
}

func (d *DB) init() error {
	_, err := d.sql.Exec(`
		CREATE TABLE IF NOT EXISTS notes (
			path TEXT PRIMARY KEY, title TEXT, type TEXT, domain TEXT,
			tags TEXT, status TEXT, ai_access TEXT, date TEXT,
			summary TEXT, mtime INTEGER, inferred INTEGER
		);
		CREATE TABLE IF NOT EXISTS links (src TEXT, dst TEXT);
		CREATE VIRTUAL TABLE IF NOT EXISTS notes_fts USING fts5(
			path UNINDEXED, title, tags, body, tokenize='unicode61'
		);
		CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT);
	`)
	return err
}

// GetMeta 는 인덱스 메타값을 읽는다. 없으면 "" 다.
func (d *DB) GetMeta(key string) (string, error) {
	var v string
	err := d.sql.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return v, err
}

// SetMeta 는 인덱스 메타값을 기록한다.
func (d *DB) SetMeta(key, value string) error {
	_, err := d.sql.Exec(`INSERT OR REPLACE INTO meta (key, value) VALUES (?, ?)`, key, value)
	return err
}

func (d *DB) Clear() error {
	_, err := d.sql.Exec(`DELETE FROM notes; DELETE FROM links; DELETE FROM notes_fts;`)
	return err
}

func (d *DB) Upsert(n frontmatter.Note) error {
	if _, err := d.sql.Exec(
		`INSERT OR REPLACE INTO notes
		 (path,title,type,domain,tags,status,ai_access,date,summary,mtime,inferred)
		 VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		n.Path, n.Title, n.Type, n.Domain, strings.Join(n.Tags, ","),
		n.Status, n.AIAccess, n.Date, n.Summary, n.Mtime, boolToInt(n.Inferred),
	); err != nil {
		return err
	}
	if _, err := d.sql.Exec(
		`INSERT INTO notes_fts (path,title,tags,body) VALUES (?,?,?,?)`,
		n.Path, n.Title, strings.Join(n.Tags, " "), n.Body,
	); err != nil {
		return err
	}
	for _, dst := range n.Links {
		if _, err := d.sql.Exec(`INSERT INTO links (src,dst) VALUES (?,?)`, n.Path, dst); err != nil {
			return err
		}
	}
	return nil
}

// DeletePath 는 단일 노트의 인덱스 흔적(notes/notes_fts/links)을 제거한다.
// write_note 후 증분 갱신 시 FTS/links 중복 적재를 막기 위해 Upsert 전에 호출한다.
func (d *DB) DeletePath(path string) error {
	stmts := []struct {
		q   string
		arg string
	}{
		{`DELETE FROM notes WHERE path = ?`, path},
		{`DELETE FROM notes_fts WHERE path = ?`, path},
		{`DELETE FROM links WHERE src = ?`, path},
	}
	for _, s := range stmts {
		if _, err := d.sql.Exec(s.q, s.arg); err != nil {
			return err
		}
	}
	return nil
}

func splitTags(csv string) []string {
	if csv == "" {
		return []string{}
	}
	return strings.Split(csv, ",")
}

// PathMtimes 는 인덱스에 적재된 모든 노트의 path→mtime 맵을 반환한다.
// 증분 동기화(Sync)가 변경/삭제 노트를 판정하는 기준이다.
func (d *DB) PathMtimes() (map[string]int64, error) {
	rows, err := d.sql.Query(`SELECT path, mtime FROM notes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := make(map[string]int64)
	for rows.Next() {
		var p string
		var mt int64
		if err := rows.Scan(&p, &mt); err != nil {
			return nil, err
		}
		m[p] = mt
	}
	return m, rows.Err()
}

// scanEntries 는 (path,title,type,domain,tags,date,summary) 순 행을 IndexEntry 로 읽는다.
func scanEntries(rows *sql.Rows) ([]IndexEntry, error) {
	defer rows.Close()
	var out []IndexEntry
	for rows.Next() {
		var e IndexEntry
		var tags string
		if err := rows.Scan(&e.Path, &e.Title, &e.Type, &e.Domain, &tags, &e.Date, &e.Summary); err != nil {
			return nil, err
		}
		e.Tags = splitTags(tags)
		out = append(out, e)
	}
	return out, rows.Err()
}

// Runbooks 는 type='runbook' 노트를 반환한다(name 지정 시 title/path/tags LIKE 필터).
func (d *DB) Runbooks(name string, limit int) ([]IndexEntry, error) {
	q := `SELECT path,title,type,domain,tags,date,summary FROM notes WHERE type = 'runbook'`
	var args []any
	if name != "" {
		q += ` AND (title LIKE ? OR path LIKE ? OR tags LIKE ?)`
		like := "%" + name + "%"
		args = append(args, like, like, like)
	}
	q += ` ORDER BY date DESC, path LIMIT ?`
	args = append(args, limit)
	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	return scanEntries(rows)
}

// ContextCandidates 는 project 어휘로 관련 런북·노트 후보를 선별한다.
// project 가 비면 런북은 최근순 전체, 일반 노트는 빈 결과를 반환한다.
func (d *DB) ContextCandidates(project string, limit int) (runbooks, notes []IndexEntry, err error) {
	like := "%" + project + "%"
	const cols = `SELECT path,title,type,domain,tags,date,summary FROM notes`

	rbQ := cols + ` WHERE type = 'runbook'`
	var rbArgs []any
	if project != "" {
		rbQ += ` AND (tags LIKE ? OR title LIKE ? OR path LIKE ?)`
		rbArgs = append(rbArgs, like, like, like)
	}
	rbQ += ` ORDER BY date DESC, path LIMIT ?`
	rbArgs = append(rbArgs, limit)
	rbRows, err := d.sql.Query(rbQ, rbArgs...)
	if err != nil {
		return nil, nil, err
	}
	if runbooks, err = scanEntries(rbRows); err != nil {
		return nil, nil, err
	}

	if project == "" {
		return runbooks, []IndexEntry{}, nil
	}
	nRows, err := d.sql.Query(
		cols+` WHERE type != 'runbook' AND (tags LIKE ? OR title LIKE ? OR path LIKE ?)
		       ORDER BY date DESC, path LIMIT ?`,
		like, like, like, limit)
	if err != nil {
		return nil, nil, err
	}
	if notes, err = scanEntries(nRows); err != nil {
		return nil, nil, err
	}
	return runbooks, notes, nil
}

// AllNotePaths 는 인덱스에 적재된 모든 노트 경로를 반환한다(lint 순회용).
func (d *DB) AllNotePaths() ([]string, error) {
	rows, err := d.sql.Query(`SELECT path FROM notes ORDER BY path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AllLinks 는 전체 [[wikilink]] 엣지(src,dst)를 반환한다(dangling 판정용).
func (d *DB) AllLinks() ([][2]string, error) {
	rows, err := d.sql.Query(`SELECT src, dst FROM links`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out [][2]string
	for rows.Next() {
		var s, dst string
		if err := rows.Scan(&s, &dst); err != nil {
			return nil, err
		}
		out = append(out, [2]string{s, dst})
	}
	return out, rows.Err()
}

// GetIndex 는 필터(type/domain/dir prefix)로 목차를 반환한다.
func (d *DB) GetIndex(typ, domain, dir string, limit int) ([]IndexEntry, error) {
	q := `SELECT path,title,type,domain,tags,date,summary FROM notes WHERE 1=1`
	var args []any
	if typ != "" {
		q += ` AND type = ?`
		args = append(args, typ)
	}
	if domain != "" {
		q += ` AND domain = ?`
		args = append(args, domain)
	}
	if dir != "" {
		q += ` AND path LIKE ?`
		args = append(args, dir+"/%")
	}
	q += ` ORDER BY date DESC, path LIMIT ?`
	args = append(args, limit)

	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	return scanEntries(rows)
}

// sanitizeFTSQuery 는 사용자 입력을 안전한 FTS5 MATCH 식으로 변환한다.
// 각 공백 구분 토큰을 큰따옴표로 감싼 phrase 로 처리해(내부 " 는 이중화)
// *, :, -, ^, (), AND/OR/NOT 등 FTS5 문법 특수문자의 의미를 무력화한다.
// SQL 인젝션은 파라미터 바인딩(?)이 막고, 본 함수는 FTS5 문법 에러를 막는다.
//
// 문자·숫자를 포함하고 minPrefixRunes 이상인 토큰은 phrase 뒤에 * 를 붙여
// prefix 검색한다. unicode61 토크나이저는 한국어 조사를 떼지 않아 본문의
// "배포를" 은 "배포" 와 일치하지 않기 때문이다. "배포"* 는 일치한다.
// orJoin 이 false 면 토큰을 공백(FTS5 암묵 AND)으로, true 면 OR 로 잇는다.
func sanitizeFTSQuery(query string, orJoin bool) string {
	fields := strings.Fields(query)
	terms := make([]string, 0, len(fields))
	for _, f := range fields {
		term := `"` + strings.ReplaceAll(f, `"`, `""`) + `"`
		if utf8.RuneCountInString(f) >= minPrefixRunes && hasWordRune(f) {
			term += "*"
		}
		terms = append(terms, term)
	}
	sep := " "
	if orJoin {
		sep = " OR "
	}
	return strings.Join(terms, sep)
}

// hasWordRune 은 토큰에 문자·숫자가 하나라도 있는지 본다.
// 기호뿐인 토큰은 토크나이저가 지워 빈 phrase 가 되므로 prefix 를 붙이지 않는다.
func hasWordRune(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			return true
		}
	}
	return false
}

// Search 는 FTS5 검색을 수행한다(tags/dir 추가 필터). 모드가 필요 없는 호출자용.
func (d *DB) Search(query string, tags []string, dir string, limit int) ([]SearchHit, error) {
	hits, _, err := d.SearchWithMode(query, tags, dir, limit)
	return hits, err
}

// SearchWithMode 는 AND 로 먼저 찾고, 결과가 0건이며 토큰이 2개 이상이면
// OR 로 한 번 더 찾는다. 두 번째 결과에는 SearchModeOrFallback 을 돌려줘
// 호출자가 "모든 단어를 포함하지는 않는 결과"임을 알 수 있게 한다.
func (d *DB) SearchWithMode(query string, tags []string, dir string, limit int) ([]SearchHit, string, error) {
	and := sanitizeFTSQuery(query, false)
	if and == "" {
		return nil, SearchModeAnd, nil // 유효 토큰 없음(공백/특수문자뿐) → 빈 결과
	}
	hits, err := d.searchFTS(and, tags, dir, limit)
	if err != nil || len(hits) > 0 || len(strings.Fields(query)) < 2 {
		return hits, SearchModeAnd, err
	}
	hits, err = d.searchFTS(sanitizeFTSQuery(query, true), tags, dir, limit)
	return hits, SearchModeOrFallback, err
}

// searchFTS 는 완성된 MATCH 식으로 검색한다.
func (d *DB) searchFTS(match string, tags []string, dir string, limit int) ([]SearchHit, error) {
	q := `SELECT n.path, n.title, n.type, n.date, COALESCE(n.summary, ''),
	             snippet(notes_fts, 3, '«', '»', '…', ` + strconv.Itoa(snippetTokens) + `),
	             length(CAST(f.body AS BLOB))
	      FROM notes_fts f JOIN notes n ON n.path = f.path
	      WHERE notes_fts MATCH ?`
	args := []any{match}
	for _, t := range tags {
		// 쉼표 경계로 정확히 비교한다. 부분 일치면 "sre" 가 "sre-guides" 에도 걸린다.
		q += ` AND (',' || n.tags || ',') LIKE ?`
		args = append(args, "%,"+t+",%")
	}
	if dir != "" {
		q += ` AND n.path LIKE ?`
		args = append(args, dir+"/%")
	}
	q += ` ORDER BY bm25(notes_fts, ` + bm25Weights + `) LIMIT ?`
	args = append(args, limit)

	rows, err := d.sql.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []SearchHit
	for rows.Next() {
		var h SearchHit
		if err := rows.Scan(&h.Path, &h.Title, &h.Type, &h.Date, &h.Summary, &h.Snippet, &h.Bytes); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// LinksOf 는 outgoing(이 노트가 가리키는)과 incoming(이 노트를 가리키는) 링크를 반환한다.
func (d *DB) LinksOf(path string) (outgoing, incoming []string, err error) {
	base := strings.TrimSuffix(filepath.Base(path), ".md")

	outRows, err := d.sql.Query(`SELECT dst FROM links WHERE src = ?`, path)
	if err != nil {
		return nil, nil, err
	}
	defer outRows.Close()
	outgoing = []string{}
	for outRows.Next() {
		var s string
		if err := outRows.Scan(&s); err != nil {
			return nil, nil, err
		}
		outgoing = append(outgoing, s)
	}

	inRows, err := d.sql.Query(`SELECT DISTINCT src FROM links WHERE dst = ? OR dst = ?`, base, path)
	if err != nil {
		return nil, nil, err
	}
	defer inRows.Close()
	incoming = []string{}
	for inRows.Next() {
		var s string
		if err := inRows.Scan(&s); err != nil {
			return nil, nil, err
		}
		incoming = append(incoming, s)
	}
	return outgoing, incoming, nil
}

func (d *DB) CountUnder(prefix string) int {
	var c int
	_ = d.sql.QueryRow(`SELECT COUNT(*) FROM notes WHERE path LIKE ?`, prefix+"%").Scan(&c)
	return c
}

func (d *DB) Total() int {
	var c int
	_ = d.sql.QueryRow(`SELECT COUNT(*) FROM notes`).Scan(&c)
	return c
}

func (d *DB) LinkCount() int {
	var c int
	_ = d.sql.QueryRow(`SELECT COUNT(*) FROM links`).Scan(&c)
	return c
}

func (d *DB) TypeCounts() ([]TypeCount, error) {
	rows, err := d.sql.Query(`SELECT type, COUNT(*) FROM notes GROUP BY type ORDER BY COUNT(*) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TypeCount
	for rows.Next() {
		var t TypeCount
		if err := rows.Scan(&t.Type, &t.Count); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (d *DB) Close() error { return d.sql.Close() }

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
