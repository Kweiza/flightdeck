package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/model"
)

// J 계층 — 판단·링크·전문 검색·스냅숏. 사람이 쓰는 유일한 것이고 **추가 전용**이다.
//
// ★ 이 파일에 UpdateJudgment·DeleteJudgment 가 없다. 스키마의 BEFORE UPDATE/DELETE 트리거가
// 물리적으로 막지만, 애초에 **호출부가 없어야** 한다 — 트리거를 우회할 코드가 존재하지 않으면
// 우회할 것도 없다. 정정은 새 행 + Supersedes 다.
// 기존 게시판은 같은 파일을 두 세션이 쓸 수 있어 앞 세션의 절이 통째로 덮였고,
// 저장소가 버전관리 밖이라 원문이 영구 소실됐다. 두 번 났다.

// ─────────────────────────────────────────────────────────────────────────────
// judgment
// ─────────────────────────────────────────────────────────────────────────────

// LinkTargetKinds 는 판단 링크가 가리킬 수 있는 것의 전부다.
//
// ★ **schema.sql 의 `judgment_link.target_kind` CHECK 열거와 같아야 한다.** 두 벌이 갈리면
// 한쪽은 통과시키고 다른 쪽은 CHECK 로 죽이는데, 그 죽음은 트랜잭션 안이라 **함께 있던 판단이
// 롤백된다.** 그 일치를 사람이 지키게 두지 않는다 — internal/store 의 시험이 schema.sql 을
// 읽어 이 슬라이스와 대조한다(TestLinkTargetKindsMatchSchemaCheck).
var LinkTargetKinds = []string{"item", "job", "commit", "session"}

// ValidateLink 는 판단 링크 하나가 저장 가능한지다. 순수 함수다.
//
// ★ **이 함수가 존재하는 이유는 자리다.** 열거 위반은 지금까지 `judgment_link` 의 CHECK 가
// 잡았고, 그것은 트랜잭션 **안**이다. `Finish` 는 판단·후속·종료·반납을 한 tx 로 묶으므로
// 거기서 오류가 되면 **원리적으로 파생 불가한 판단이 함께 사라진다.** 그래서 같은 판정을
// 순수 함수로 꺼내 호출부가 **tx 진입 전에** 부를 수 있게 한다(service.Finish 의 전단 관문).
// CHECK 는 그대로 최후 방어로 남는다 — 이 함수를 안 부르는 경로가 생겨도 DB 는 지킨다.
func ValidateLink(l model.JudgmentLink) error {
	if strings.TrimSpace(l.TargetKind) == "" || strings.TrimSpace(l.TargetID) == "" {
		return fmt.Errorf("판단 링크가 비었다(kind=%q id=%q)",
			clip(l.TargetKind, 32), clip(l.TargetID, 64))
	}
	for _, k := range LinkTargetKinds {
		if l.TargetKind == k {
			return nil
		}
	}
	return fmt.Errorf("판단 링크의 target_kind %q 는 열거 밖이다 — %s 중 하나여야 한다",
		clip(l.TargetKind, 32), strings.Join(LinkTargetKinds, "·"))
}

// AddJudgment 는 판단 하나와 그 링크를 저장한다. ID 가 비어 있으면 발급한다.
//
// 반환은 저장된 판단이다(발급된 ID 를 호출부가 알아야 링크를 걸 수 있다).
func (t *Tx) AddJudgment(j model.Judgment) (model.Judgment, error) {
	if strings.TrimSpace(j.Body) == "" {
		// 스키마 CHECK(body <> '') 가 최후 방어이지 1차 방어가 아니다.
		// 공백만 든 본문은 CHECK 를 통과하는데, 그건 판단이 아니다.
		return j, errors.New("판단 본문이 비었다 — 무엇을 왜 그렇게 했는지가 이 표의 존재 이유다")
	}
	if j.ID == "" {
		j.ID = NewID()
	}
	if j.At.IsZero() {
		j.At = nowStamp()
	}
	if _, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO judgment(id, project, session_id, at, kind, title, body, supersedes, author, via)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.ID, nullStr(j.Project), nullStr(j.SessionID), fmtTime(j.At),
		string(j.Kind), nullStr(j.Title), j.Body, nullStr(j.Supersedes),
		t.author(), t.via(j.SessionID, j.Title)); err != nil {
		// ★ 등록 안 된 프로젝트로 판단을 쓰면 여기서 FK 위반이 난다. 항목 id 중복과 **같은 형태**다 —
		//   호출자가 고칠 거리인데 500 으로 나가면 "서버가 고장났다"로 읽힌다.
		return j, writeErr(err, writeTarget{
			Target: TargetJudgment, Project: j.Project, ID: j.ID,
			RefHint: fmt.Sprintf("프로젝트 %s · 세션 %s · supersedes %s",
				clip(j.Project, 64), clip(j.SessionID, 64), clip(j.Supersedes, 64)),
		}, "판단 저장 실패(id=%q kind=%q session=%q)",
			clip(j.ID, 64), clip(string(j.Kind), 32), clip(j.SessionID, 64))
	}
	for _, l := range j.Links {
		if err := ValidateLink(l); err != nil {
			return j, err
		}
		// ★ 빈 TargetProject 는 NULL 로 들어간다 — 빈 문자열과 NULL 이 갈리면
		//   COALESCE 가 빈 문자열을 "값이 있다"로 읽어 어느 프로젝트와도 안 맞는
		//   링크가 된다. 그게 정확히 이 컬럼이 없애려던 죽은 링크의 모양이다.
		if _, err := t.tx.ExecContext(t.ctx,
			`INSERT INTO judgment_link(judgment_id, target_kind, target_id, target_project)
			 VALUES (?, ?, ?, ?)`,
			j.ID, l.TargetKind, l.TargetID, nullStr(l.TargetProject)); err != nil {
			return j, writeErr(err, writeTarget{
				Target: TargetJudgmentLink, Project: j.Project, ID: j.ID,
				RefHint: fmt.Sprintf("판단 %s", clip(j.ID, 64)),
			}, "판단 링크 저장 실패(judgment=%q target=%s/%s)",
				clip(j.ID, 64), clip(l.TargetKind, 32), clip(l.TargetID, 64))
		}
	}
	if err := t.fillAttachmentRefs(attachTarget{Project: j.Project, JudgmentID: j.ID}, j.Body); err != nil {
		return j, err
	}
	// 카드에 건 세션의 판단은 처리 흔적이다 - 그 세션의 계정 몫 알림을 확인으로 친다(같은 Tx). 링크의 프로젝트가 비면 판단의 프로젝트다.
	// 흔적의 주체 · 시각은 이 판단 행의 작성자(author 와 같은 주체)와 판단 시각이다.
	if j.SessionID != "" {
		by := TraceBy{Principal: t.principal(), At: j.At}
		for _, l := range j.Links {
			if l.TargetKind != "item" {
				continue
			}
			project := l.TargetProject
			if project == "" {
				project = j.Project
			}
			if err := t.NotifyTrace(by, project, l.TargetID, j.SessionID, AckJudgment, ""); err != nil {
				return j, err
			}
		}
	}
	return j, nil
}

// AddJudgment 는 단발 트랜잭션으로 감싼 것이다.
func (s *Store) AddJudgment(ctx context.Context, j model.Judgment) (model.Judgment, error) {
	var out model.Judgment
	err := s.Tx(ctx, func(t *Tx) error {
		var e error
		out, e = t.AddJudgment(j)
		return e
	})
	return out, err
}

const judgmentCols = `id, project, session_id, at, kind, title, body, supersedes`

func scanJudgment(sc interface{ Scan(...any) error }) (model.Judgment, error) {
	var j model.Judgment
	var project, session, title, supersedes sql.NullString
	var at, kind string
	if err := sc.Scan(&j.ID, &project, &session, &at, &kind, &title, &j.Body, &supersedes); err != nil {
		return j, err
	}
	j.Project, j.SessionID, j.Title, j.Supersedes = str(project), str(session), str(title), str(supersedes)
	j.Kind = model.JudgmentKind(kind)
	var err error
	if j.At, err = parseTime(at); err != nil {
		return j, err
	}
	return j, nil
}

func linksOf(ctx context.Context, q Reader, judgmentID string) ([]model.JudgmentLink, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT target_kind, target_id, target_project FROM judgment_link
		  WHERE judgment_id = ? ORDER BY target_kind, target_id`,
		judgmentID)
	if err != nil {
		return nil, fmt.Errorf("판단 링크 조회 실패(judgment=%q): %w", clip(judgmentID, 64), err)
	}
	defer rows.Close()

	var out []model.JudgmentLink
	for rows.Next() {
		var l model.JudgmentLink
		var project sql.NullString
		if err := rows.Scan(&l.TargetKind, &l.TargetID, &project); err != nil {
			return nil, fmt.Errorf("판단 링크 행 해석 실패: %w", err)
		}
		l.TargetProject = str(project)
		out = append(out, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("판단 링크 순회 실패: %w", err)
	}
	return out, nil
}

// GetJudgment 는 판단 하나를 링크째로 읽는다.
func (s *Store) GetJudgment(ctx context.Context, id string) (model.Judgment, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+judgmentCols+` FROM judgment WHERE id = ?`, id)
	j, err := scanJudgment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return j, notFound(NFJudgment, "", id)
	}
	if err != nil {
		return j, fmt.Errorf("판단 조회 실패(id=%q): %w", clip(id, 64), err)
	}
	if j.Links, err = linksOf(ctx, s.db, id); err != nil {
		return j, err
	}
	return j, nil
}

// ListJudgmentsBySession 은 한 세션이 남긴 판단을 시간순으로 낸다.
func (s *Store) ListJudgmentsBySession(ctx context.Context, sessionID string) ([]model.Judgment, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+judgmentCols+` FROM judgment WHERE session_id = ? ORDER BY at, id`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("세션 판단 조회 실패(session_id=%q): %w", clip(sessionID, 64), err)
	}
	out, err := collectJudgments(rows)
	if err != nil {
		return nil, err
	}
	return s.fillLinks(ctx, out)
}

// LastJudgmentBySession 은 한 세션이 그 프로젝트에 남긴 가장 늦은 판단이다(없으면 nil). 세션은 워크스페이스 안 다른 프로젝트에도 판단을
// 남긴다 - 프로젝트 하나의 보드 · 진행 화면이 남의 프로젝트 판단의 id · 제목을 싣지 않게 프로젝트로 거른다.
func (s *Store) LastJudgmentBySession(ctx context.Context, project, sessionID string) (*model.Judgment, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+judgmentCols+` FROM judgment WHERE project = ? AND session_id = ? ORDER BY at DESC, id DESC LIMIT 1`, project, sessionID)
	if err != nil {
		return nil, fmt.Errorf("세션의 마지막 판단 조회 실패(project=%q session_id=%q): %w", clip(project, 64), clip(sessionID, 64), err)
	}
	out, err := collectJudgments(rows)
	if err != nil || len(out) == 0 {
		return nil, err
	}
	if out, err = s.fillLinks(ctx, out); err != nil {
		return nil, err
	}
	return &out[0], nil
}

// ListJudgmentsByKind 는 프로젝트의 특정 종류 판단을 최신순으로 낸다.
func (s *Store) ListJudgmentsByKind(ctx context.Context, project string, kind model.JudgmentKind, limit int) ([]model.Judgment, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+judgmentCols+` FROM judgment WHERE project = ? AND kind = ? ORDER BY at DESC, id DESC LIMIT ?`,
		project, string(kind), limit)
	if err != nil {
		return nil, fmt.Errorf("판단 종류별 조회 실패(project=%q kind=%q): %w",
			clip(project, 64), clip(string(kind), 32), err)
	}
	out, err := collectJudgments(rows)
	if err != nil {
		return nil, err
	}
	return s.fillLinks(ctx, out)
}

// SupersededBy 는 이 프로젝트에서 **정정당한 판단 id → 그것을 대체한 판단 id** 다.
//
// 원장은 추가 전용이라(위 트리거) 옛 행을 지우거나 표시를 켜는 경로가 없다.
// "이것은 정정됐다"는 사실은 **새 행이 거는 역참조로만** 읽힌다 — 그래서 이 질의가
// 필요하다. 옛 행 자체는 아무것도 모른다.
//
// ★ 있음/없음이 아니라 **값**을 내는 이유: 화면이 "정정됐다"까지만 말하면 반쪽이다.
// 어디로 가야 정정문을 읽는지가 없으면 사람이 옛 행을 그대로 믿거나, 대체한 행을
// 찾느라 전체를 훑는다. 거르기만 하는 호출부(service)는 존재 검사로 쓰면 된다.
//
// ★ 거르는 것은 호출부(service)의 판정이다. ListJudgmentsByKind 를 여기서 좁히지 않는
// 이유가 그것이다 — 백업(legacy/export.go)은 정정된 행까지 전수로 가져가야 한다.
//
// 한 행을 여럿이 대체하면(스키마가 막지 않는다) **가장 나중 것이 이긴다** — 정렬이
// 그래서 붙어 있다. 정정의 정정이 났을 때 화면이 첫 정정으로 보내면 한 칸 뒤처진다.
func (s *Store) SupersededBy(ctx context.Context, project string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT supersedes, id FROM judgment WHERE project = ? AND supersedes IS NOT NULL
		 ORDER BY at ASC, id ASC`,
		project)
	if err != nil {
		return nil, fmt.Errorf("정정 대상 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var old, cur string
		if err := rows.Scan(&old, &cur); err != nil {
			return nil, fmt.Errorf("정정 대상 행 해석 실패: %w", err)
		}
		out[old] = cur
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("정정 대상 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	return out, nil
}

func collectJudgments(rows *rowSet) ([]model.Judgment, error) {
	defer rows.Close()
	var out []model.Judgment
	for rows.Next() {
		j, err := scanJudgment(rows)
		if err != nil {
			return nil, fmt.Errorf("판단 행 해석 실패: %w", err)
		}
		out = append(out, j)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("판단 목록 순회 실패: %w", err)
	}
	return out, nil
}

func (s *Store) fillLinks(ctx context.Context, js []model.Judgment) ([]model.Judgment, error) {
	return fillLinks(ctx, s.db, js)
}

// fillLinks 는 판단마다 링크를 채운다(읽는 면 q - 트랜잭션 · 스냅숏 안에서도 같은 면으로 읽는다).
func fillLinks(ctx context.Context, q Reader, js []model.Judgment) ([]model.Judgment, error) {
	for i := range js {
		l, err := linksOf(ctx, q, js[i].ID)
		if err != nil {
			return nil, err
		}
		js[i].Links = l
	}
	return js, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// 전문 검색
// ─────────────────────────────────────────────────────────────────────────────

// cleanSearchText 는 검색어에서 두 엔진이 글로 받지 못하는 것(NUL · 깨진 UTF-8 바이트)을 빈칸으로 바꾼다. 순수 함수다.
// 나머지 글자는 그대로 둔다. 순위의 유사도 인자(trgmSearch)에 쓴다. 빈칸이 가름표라 NUL · 깨진 바이트를 가름표로 두는
// SearchTerms 와 낱말 경계가 같다.
func cleanSearchText(s string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(s, " "), "\x00", " ")
}

// SearchTerms 는 사람이 친 검색어를 판단 검색의 조각으로 나눈다. 순수 함수다. Postgres 판(trgmSearch)은 조각마다 부분
// 일치(ILIKE)를 AND 로 건다. 조각 수에 상한은 없다(trgmSearch 의 ★).
//
// 가름표는 FTS5 의 unicode61 과 코드포인트 하나까지 같다(unicode61.go 의 표, SQLite 에 물어 지었고 시험이 SQLite 와
// 견준다). Go 의 범주로 가르지 않는 까닭은 unicode61 의 표가 Unicode 6.1 에 멈춰 있어서다 - 그 뒤에 생긴 이모지 `🦊` 는
// unicode61 에서 낱말 글자다. 결합 기호 중 unicode61 이 떼어 내는 것(remove_diacritics)도 가름표다: unicode61 은 기호를
// 떼고 앞뒤를 한 낱말로 잇지만(`cafe` + U+0301 + `bar` 는 `cafebar`) Postgres 는 기호를 떼지 못하므로, 이어 붙인 조각은
// 원문에 없는 글자열이 되고 갈라 두면 조각마다 원문 안에 그대로 있다. 깨진 UTF-8 바이트도 가름표다 - 조각을 Postgres 에
// 넘길 때 22021(인코딩 오류)로 질의가 통째로 거절되지 않게. 옛 SQLite 판도 그 바이트를 가름표로 봤다.
//
// ★ 왜 공백만이 아니라 가름표로도 나누나. 옛 SQLite 판(FTS5)은 공백 토큰 하나를 **구절**로 넘기고 unicode61 이 그것을
// 구두점에서 낱말로 가른다 - 그래서 `fd-update` 는 구절 「fd update」 라 `fd update` · `fd, update` 에도 맞는다.
// `ILIKE '%fd-update%'` 는 거기에 안 맞는다. 조각으로 나누면 FTS5 가 맞힌 판단은 조각을 다 품으므로 이쪽도 맞힌다
// (낱말 단위 검색의 상위집합). 거꾸로는 아니다 - `판단` 이 `판단을` 에 맞는 것처럼 더 맞힌다.
//
// ★ 상위집합이 깨지는 자리는 셋이고 셋 다 받아들인 예외다. 앞의 둘은 글자 접기다(Postgres 의 ILIKE 는 양쪽을 lower() 로
// 견주고, FTS5 는 제 접기 표로 견준다. 코드포인트 전부를 두 엔진에서 접어 견준 결과다):
//   - 발음 구별 기호 접기: FTS5 는 `é` · `É` · `e` + U+0301 을 `e` 로 접는다. `cafe` 로 친 검색은 `café` 에 안 맞는다.
//   - 대소문자 특수 접기 11자: `ſ` `ẛ`(→s) · `µ`(→μ) · `ς`(→σ) · `ϐ` `ϵ` `ϑ` `ϰ` `ϖ` `ϱ` `ϕ`(그리스 기호꼴). lower() 는
//     이 글자들을 그대로 둔다. `ΛΟΓΟΣ` 로 친 검색은 `λογος` 에 안 맞는다.
//
// FTS5 는 낱말을 32,768 바이트에서 자르지만(fts5Int.h 의 FTS5_MAX_TOKEN_SIZE) 예외가 아니다 - 검색어 원문이
// MaxSearchQueryBytes(4KB)를 넘으면 질의 전에 거절하므로 그 길이의 검색 낱말이 닿지 않는다.
//
// 6.1 이후에 생긴 글자는 예외가 아니다 - 가름표는 표로 맞췄고, 접기는 FTS5 가 그 글자를 안 접어 Postgres 쪽이 더 맞힌다.
//
// 조각이 없으면(가름표만 친 검색) 빈 슬라이스다 - 맞을 판단이 없다. 옛 SQLite 판도 그 검색에 0건이었다.
func SearchTerms(raw string) []string {
	return strings.FieldsFunc(raw, func(r rune) bool {
		return r == utf8.RuneError || unicode61Separator(r) // 깨진 바이트는 RuneError 로 온다
	})
}

// runeRange 는 코드포인트의 닫힌 구간 [lo, hi] 다.
type runeRange struct{ lo, hi rune }

// unicode61Separator 는 unicode61 이 r 을 낱말 글자로 두지 않는가다(unicode61.go 의 표).
func unicode61Separator(r rune) bool {
	t := unicode61Separators[:]
	i := sort.Search(len(t), func(i int) bool { return t[i].hi >= r })
	return i < len(t) && t[i].lo <= r
}

// likeEscaper 는 LIKE 무늬의 특수 글자(`%` · `_` 와 이스케이프 글자 `\`)를 글자 그대로 찾게 막는다.
var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

// likeContains 는 글을 「어디든 품는다」 LIKE 무늬로 만든다. Postgres 의 LIKE 는 `\` 가 기본 이스케이프 글자다.
//
// SearchTerms 의 조각에는 특수 글자가 없다(셋 다 가름표다). 그래도 막는 까닭은 이 함수의 계약이 「글자 그대로」라서다 -
// 가름표 규칙이 바뀌는 날 무늬가 조용히 와일드카드가 되지 않게.
func likeContains(text string) string {
	return "%" + likeEscaper.Replace(text) + "%"
}

// searchQuery 는 판단 검색 질의 하나다. sql 이 비면 맞을 수 있는 판단이 없다(검색어에 글자 · 숫자가 없다).
type searchQuery struct {
	sql   string
	args  []any
	shown string // 오류 문구에 싣는 바꾼 검색어
}

// searchCols 는 검색 결과의 칸이다(judgmentCols 순서, 판단 표의 별칭 j).
const searchCols = `j.id, j.project, j.session_id, j.at, j.kind, j.title, j.body, j.supersedes`

// judgmentText 는 Postgres 판 검색이 훑는 판단의 글이다.
//
// ★ 기준선의 식 인덱스 judgment_text_trgm 과 **같은 식**이어야 그 인덱스를 탄다(칸 앞의 별칭은 상관없다). 식이 갈리면
// 검색은 그대로 맞지만 매번 표 전체를 훑는다 - 결과로는 안 보이는 결함이라 시험이 실행 계획으로 잠근다.
const judgmentText = `(coalesce(j.title, '') || ' ' || j.body)`

// indexedTerms 는 Postgres 판 검색이 식 인덱스의 조건으로 거는 조각 수의 상한이다. 넘는 조각은 행 거르기로 맞춘다
// (trgmSearch 의 ★). 검색어의 조각 수 상한이 아니다 - 조각 수에는 상한이 없다.
const indexedTerms = 32

// trgmSearch 는 Postgres 판의 검색이다(pg_trgm 부분 일치). 조각(SearchTerms)을 모두 AND 로 부분 일치시키고, 순위는
// 원문과의 trigram 유사도 내림차순, 같으면 최신 먼저다. 조각이 없으면 빈 질의다.
//
// ★ 조각 수에 상한이 없다(SQLite 판도 없다). 조각을 두 갈래로 건다:
//   - 긴 조각부터 indexedTerms 개는 조각마다 `식 ILIKE ?` 다. 식 인덱스의 조건이 되어 한 번의 인덱스 훑기에 함께 든다
//     (시험이 실행 계획으로 잠근다). 긴 조각이 trigram 이 많아 더 좁힌다.
//   - 나머지는 무늬 배열 바인드 하나(text[])로 넘겨 행 거르기 `lower(식) LIKE ALL(소문자 무늬)` 로 맞춘다. Postgres 의
//     ILIKE 는 양쪽을 lower() 로 접어 LIKE 로 견주므로 뜻이 같다.
//
// 그래서 바인드는 많아야 indexedTerms + 5 개이고 문장 하나의 바인드 한도(65,535)에 닿지 않는다. 쓰지 않는 꼴과 까닭:
//   - 조각마다 바인드 하나: 조각이 수만 개면 한도를 넘어 질의를 못 짓고, 조각마다 행을 다시 확인하며 본문을 접는다.
//   - 인덱스 조건을 `식 ILIKE ALL(배열)` 로: 플래너가 ALL 꼴을 인덱스 조건으로 받지 않아 매번 표 전체를 훑는다.
//   - 배열 하나를 조각마다 `식 ILIKE 배열[k]` 로 집기: 인덱스는 타지만, 플래너가 값을 아는 계획에서 조건마다 배열
//     전체를 복사해 계획 메모리가 조각 수의 제곱이다(조각 수천 개에 GB, 수만 개면 백엔드가 메모리 부족으로 죽는다).
//   - 거르기를 `식 ILIKE ALL(배열)` 로: ILIKE 는 무늬 하나마다 본문을 새로 접어(lower) 행 하나의 메모리가 조각 수 x
//     본문 길이다. `lower(식)` 을 왼쪽에 두면 행마다 한 번만 접는다. 소문자 무늬는 부분질의가 질의마다 한 번 짓는다.
//
// ★ 유사도에는 원문에서 NUL · 깨진 UTF-8 만 빈칸으로 바꾼 글(cleanSearchText)을 넘긴다. Postgres 는 그 둘이 든 글자열
// 인자를 22021 로 거절해 질의가 통째로 죽는다. 조각을 이은 글을 넘기면 가름표가 빈칸으로 접혀 `xⓐy` 로 친 검색에서
// 원문과 똑같은 판단보다 `x y` 판단이 먼저 온다.
func trgmSearch(project, raw string, limit int) searchQuery {
	terms := SearchTerms(raw)
	if len(terms) == 0 {
		return searchQuery{}
	}
	match, margs := trgmMatch(terms)
	args := append([]any{project, project}, margs...)
	return searchQuery{
		sql: `SELECT ` + searchCols + `
		FROM judgment j
		WHERE (? = '' OR j.project = ?)` + match + `
		ORDER BY ` + trgmOrder + `, j.at DESC, j.id DESC
		LIMIT ?`,
		args:  append(args, cleanSearchText(raw), limit),
		shown: strings.Join(terms, " "),
	}
}

// trgmOrder 는 검색 순위의 첫 열쇠다(원문과의 trigram 유사도 내림차순). 바인드 하나 - cleanSearchText(원문)를 받는다(trgmSearch 의 ★).
const trgmOrder = `similarity(` + judgmentText + `, ?) DESC`

// trgmMatch 는 조각(SearchTerms, 하나 이상)을 모두 품는 판단의 일치 조건(` AND …` 꼴)과 그 바인드다. 판단 표의 별칭은 j 다.
// 검색(trgmSearch)과 판단 목록(ListJudgments)이 이 한 벌을 쓴다 - 인덱스 조건 · 행 거르기의 두 갈래와 바인드 상한은 trgmSearch 의 ★.
func trgmMatch(terms []string) (string, []any) {
	// 같은 조각이 되풀이되면 인덱스 조건 자리를 차지해 좁히는 데 보태지 않으므로 일치 조건에서만 한 번으로 줄인다
	// (뜻은 AND 라 같다). 순위는 원문(cleanSearchText)으로 매기므로 되풀이가 그대로 남는다.
	byLen := make([]string, 0, len(terms))
	seenTerm := make(map[string]bool, len(terms))
	for _, t := range terms {
		if !seenTerm[t] {
			seenTerm[t] = true
			byLen = append(byLen, t)
		}
	}
	slices.SortStableFunc(byLen, func(a, b string) int {
		return cmp.Compare(utf8.RuneCountInString(b), utf8.RuneCountInString(a))
	})
	indexed, rest := byLen, []string(nil)
	if len(byLen) > indexedTerms {
		indexed, rest = byLen[:indexedTerms], byLen[indexedTerms:]
	}
	var args []any
	var match strings.Builder
	for _, t := range indexed {
		match.WriteString(` AND ` + judgmentText + ` ILIKE ?`)
		args = append(args, likeContains(t))
	}
	if len(rest) > 0 {
		pats := make([]string, len(rest))
		for i, t := range rest {
			pats[i] = likeContains(t)
		}
		match.WriteString(` AND lower(` + judgmentText + `) LIKE ALL(ARRAY(SELECT lower(p) FROM unnest(?::text[]) p))`)
		args = append(args, pats)
	}
	return match.String(), args
}

// MaxSearchQueryBytes 는 검색어 원문의 바이트 상한이다.
//
// ★ 낱말 수가 아니라 바이트로 자른다. 낱말 수 상한은 예전 판이 찾던 정상 검색(낱말 수십 개)을 깨뜨렸다. 막을 것은
// 머리글 한도(기본 1MB)까지 부풀린 검색어다. 그때는 SQLite FTS5 가 구절 수만 개에 10초 넘게 연결을 쥐고, Postgres 는
// 행마다 조각 수에 비례한 거르기를 한다. 4KB 는 사람이 치는 검색어로 닿지 않는 크기다.
const MaxSearchQueryBytes = 4096

// SearchQueryTooLongError 는 검색어가 MaxSearchQueryBytes 를 넘는다는 입력 오류다(질의를 돌리기 전에 거절한다).
type SearchQueryTooLongError struct{ Bytes int }

func (e *SearchQueryTooLongError) Error() string {
	return fmt.Sprintf("검색어가 %d 바이트다 - 상한은 %d 바이트다", e.Bytes, MaxSearchQueryBytes)
}

// SearchJudgments 는 판단을 전문 검색한다.
//
// project 가 비어 있으면 전 프로젝트를 본다. 결과는 관련도 높은 순이다. 조각(SearchTerms)마다 부분 일치를 걸고 trigram
// 유사도로 줄 세운다(trgmSearch). 맞히는 집합은 받아들인 예외 둘(SearchTerms 의 ★: 발음 구별 기호 접기 · 대소문자 특수
// 접기 11자)을 빼면 옛 SQLite 판(FTS5 의 낱말 구절 검색)의 상위집합이다. 순위는 같지 않으므로 상한(limit)에 잘린 목록끼리는
// 상위집합이 안 선다. 검색어의 낱말 수에는 상한이 없고, 원문 바이트에만 상한이 있다(MaxSearchQueryBytes).
// 판단이 쌓이면 grep 이 유일한 도달 경로가 되는 것을 막는 자리다.
func (s *Store) SearchJudgments(ctx context.Context, project, query string, limit int) ([]model.Judgment, error) {
	if strings.TrimSpace(query) == "" {
		// 빈 결과와 구분되는 오류로 거절한다 - 「찾았는데 없다」와 「찾을 것이 없다」는 다르다(빈 질의를 MATCH 에
		// 넘기면 구문 오류로 죽기도 한다). 표면은 이 자리에 닿기 전에 빈 검색어를 거절한다(api 의 requireQuery).
		return nil, fmt.Errorf("검색어가 비었다(원문 %q)", clip(query, 64))
	}
	if len(query) > MaxSearchQueryBytes {
		return nil, &SearchQueryTooLongError{Bytes: len(query)}
	}
	if limit <= 0 {
		limit = 50
	}
	sq := trgmSearch(project, query, limit)
	if sq.sql == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, sq.sql, sq.args...)
	if err != nil {
		// 원인 전문을 담는다 — 변환된 질의까지 실어야 "무엇이 틀렸나"에 답이 된다.
		return nil, fmt.Errorf("판단 검색 실패(원문=%q 변환=%q project=%q): %w",
			clip(query, 64), clip(sq.shown, 128), clip(project, 64), err)
	}
	out, err := collectJudgments(rows)
	if err != nil {
		return nil, err
	}
	return s.fillLinks(ctx, out)
}

// ─────────────────────────────────────────────────────────────────────────────
// 판단 목록(거르기 · 찾기 · 쪽) - 서버 보드의 결정 화면 · 진행 화면 판단 절
// ─────────────────────────────────────────────────────────────────────────────

// JudgmentQuery 는 프로젝트 하나의 판단 목록 질의다. 빈 칸은 거르지 않는다.
type JudgmentQuery struct {
	Project string               // 필수 - 질의는 이 프로젝트의 행만 읽는다
	Kinds   []model.JudgmentKind // 비면 모든 종류
	// Item 은 걸린 카드다: 이 프로젝트의 그 항목을 가리키는 item 링크가 있는 판단만. 그 항목이 이 프로젝트에 없으면 NotFound(항목)다 -
	// 「명시했지만 없음」이 0건으로 읽히지 않게(남의 프로젝트 항목 id 도 여기서 막힌다).
	Item string
	// Author 는 쓴 계정이다(없는 계정이면 NotFound(계정)). NoAuthor 는 쓴 사람 칸이 빈 판단(옛 행)만이다. 둘을 함께 걸 수 없다 - 계정 id 가
	// 자유 글자라 빈 글 같은 약속 값으로 「계정 없음」을 싣지 않는다.
	Author   string
	NoAuthor bool
	// From · To 는 기간 [From, To) 의 두 끝이다. nil 이면 그 끝을 안 막는다 - 유무를 값과 따로 든다(영 시각 0001-01-01 도 끝이다). 끝은 원장
	// 표기(StampLayout - 마이크로초 · 4자리 해)로 손실 없이 옮겨지는 순간만 받는다(ExactStamp - 아니면 PeriodBoundError).
	From, To *time.Time
	// Text 는 검색어다: 조각(SearchTerms)을 모두 품는 판단만(trgmMatch), 순위는 유사도 · 최신. 비면 최신 순이다. 조각이 없으면(가름표만)
	// 맞을 판단이 없다(0건). 원문 상한은 MaxSearchQueryBytes 다.
	Text   string
	Offset int
	Limit  int // 0 이하면 50
	// CountAuthors 면 JudgmentPage.AuthorCounts 를 채운다(프로젝트 · Kinds 로만 거른 수 - 다른 거르기와 무관한 쓴 사람 보기 목록).
	CountAuthors bool
}

// JudgmentPage 는 판단 목록 한 쪽이다. 모든 칸이 **한 읽기 트랜잭션**의 같은 시점이다 - 쪽의 목록과 총수가 다른 시점이 아니다.
type JudgmentPage struct {
	Judgments    []model.Judgment          // 링크까지 채운다
	Authors      map[string]JudgmentAuthor // 판단 id -> 쓴 사람(ItemPeople 과 같은 꼴)
	Total        int                       // Offset · Limit 에 안 잘린, 맞는 판단 수
	Items        map[string]string         // 이 쪽의 판단이 거는 이 프로젝트 항목 id -> 제목(지워진 항목은 키가 없다)
	AuthorCounts map[string]int            // 쓴 계정 -> 판단 수(쓴 사람 없음은 빈 글 키). CountAuthors 일 때만 채운다
	Accounts     map[string]BoardAccount
}

// judgmentTail 은 scanJudgment 뒤에 칸을 더 읽는 Scan 이다 - 판단 칸 해석을 한 벌(scanJudgment)로 두고 목록만 쓴 사람 칸을 덧붙인다.
type judgmentTail struct {
	sc   interface{ Scan(...any) error }
	tail []any
}

func (t judgmentTail) Scan(dest ...any) error { return t.sc.Scan(append(dest, t.tail...)...) }

// ExactStamp 는 순간 t 가 원장 표기(StampLayout - UTC · 마이크로초 6자리 · 4자리 해)로 손실 없이 옮겨지는지다. 순수 함수다.
//
// ★ 기간 경계는 저장 표기 글끼리 사전순으로 맞댄다(timeLayout 의 ★). 마이크로초보다 잘게 온 경계를 표기로 찍으면 잘려서(.1234565 → .123456)
// 그 마이크로초의 행이 반대편으로 넘어가고, UTC 로 0000~9999 해 밖이면 표기의 폭이 바뀌어(10000-… · -0001-…) 사전순 비교가 시간순이 아니다.
// 둘 다 「표기로 찍어 다시 읽으면 같은 순간」이 아니다 - 그 왕복 하나로 가른다(parseStamp).
func ExactStamp(t time.Time) bool {
	back, ok := parseStamp(fmtTime(t))
	return ok && back.Equal(t)
}

// parseStamp 는 원장 표기(timeLayout - model.StampLayout, 마이크로초 6자리 고정)를 정확히 그 꼴일 때만 읽는다 - ExactStamp 의 왕복의
// 돌아오는 쪽이다. 고정 자리 레이아웃이라 time.Parse 가 소수부가 정확히 6자리가 아니거나(더 길면 남은 글, 짧으면 자리 부족) 시간대가 Z 가
// 아니면 거절한다. RFC3339Nano 로 읽으면 7자리 넘는 소수부 · 다른 시간대를 받아 들여, 찍고 다시 읽은 값이 같은 순간이라는 판정이
// 표기 폭 · 절삭을 못 본다.
func parseStamp(s string) (time.Time, bool) {
	t, err := time.Parse(timeLayout, s)
	return t, err == nil
}

// PeriodBoundError 는 기간의 한 끝이 원장 표기로 손실 없이 옮겨지지 않는다는 입력 오류다(ExactStamp - 질의를 돌리기 전에 거절한다).
type PeriodBoundError struct{ Bound string }

func (e *PeriodBoundError) Error() string {
	return "기간의 " + e.Bound + " 이 원장의 시각 단위(UTC · 마이크로초까지 · 0000~9999년)로 정확히 옮겨지지 않는다"
}

// judgmentWhere 는 판단 목록의 WHERE 조건과 그 바인드다(판단 표의 별칭 j). 목록과 총수가 이 한 벌을 쓴다.
func judgmentWhere(q JudgmentQuery, terms []string) (string, []any) {
	var w strings.Builder
	w.WriteString(`j.project = ?`)
	args := []any{q.Project}
	if len(q.Kinds) > 0 {
		w.WriteString(` AND j.kind IN (?` + strings.Repeat(`, ?`, len(q.Kinds)-1) + `)`)
		for _, k := range q.Kinds {
			args = append(args, string(k))
		}
	}
	if q.Item != "" {
		w.WriteString(` AND EXISTS (SELECT 1 FROM judgment_link jl WHERE jl.judgment_id = j.id AND jl.target_kind = 'item'
		   AND jl.target_id = ? AND COALESCE(jl.target_project, j.project) = ?)`)
		args = append(args, q.Item, q.Project)
	}
	if q.NoAuthor {
		w.WriteString(` AND j.author IS NULL`)
	} else if q.Author != "" {
		w.WriteString(` AND j.author = ?`)
		args = append(args, q.Author)
	}
	if q.From != nil {
		w.WriteString(` AND j.at >= ?`)
		args = append(args, fmtTime(*q.From))
	}
	if q.To != nil {
		w.WriteString(` AND j.at < ?`)
		args = append(args, fmtTime(*q.To))
	}
	if len(terms) > 0 {
		match, margs := trgmMatch(terms)
		w.WriteString(match)
		args = append(args, margs...)
	}
	return w.String(), args
}

// ListJudgments 는 프로젝트 하나의 판단 목록 한 쪽이다(거르기 · 검색 · offset 쪽). 결정 화면과 진행 화면 판단 절이 이 한 질의를 쓴다.
//
// ★ 「명시했지만 없음」은 0건이 아니라 NotFound 다: 이 프로젝트에 없는 Item(항목) · 없는 Author(계정). 생략은 거르기 없음이다.
// ★ 쪽은 offset 이다. 검색 순위가 유사도라 (at, id) 열쇠 쪽 나누기가 안 맞고, 두 갈래(검색 · 최신)를 한 규칙으로 둔다.
// ★ 총수는 같은 조건의 COUNT 를 같은 트랜잭션에서 센다.
func (s *Store) ListJudgments(ctx context.Context, q JudgmentQuery) (JudgmentPage, error) {
	if q.Project == "" {
		return JudgmentPage{}, errors.New("판단 목록: 프로젝트가 비었다 - 목록은 프로젝트 하나 단위다")
	}
	if q.Author != "" && q.NoAuthor {
		return JudgmentPage{}, errors.New("판단 목록: 쓴 계정과 「계정 없음」을 함께 걸 수 없다")
	}
	if len(q.Text) > MaxSearchQueryBytes {
		return JudgmentPage{}, &SearchQueryTooLongError{Bytes: len(q.Text)}
	}
	for _, b := range []struct {
		name string
		at   *time.Time
	}{{"시작(from)", q.From}, {"끝(to)", q.To}} {
		if b.at != nil && !ExactStamp(*b.at) {
			return JudgmentPage{}, &PeriodBoundError{Bound: b.name}
		}
	}
	if q.Limit <= 0 {
		q.Limit = 50
	}
	q.Offset = max(q.Offset, 0)
	terms := SearchTerms(q.Text)
	out := JudgmentPage{Judgments: []model.Judgment{}, Authors: map[string]JudgmentAuthor{}, Items: map[string]string{}}
	err := s.readTx(ctx, func(tx *txConn) error {
		if q.Item != "" {
			if _, err := getItem(ctx, tx, q.Project, q.Item); err != nil {
				return err
			}
		}
		if q.Author != "" {
			var one int
			err := tx.QueryRowContext(ctx, `SELECT 1 FROM account WHERE id = ?`, q.Author).Scan(&one)
			if errors.Is(err, sql.ErrNoRows) {
				return notFound(NFAccount, "", q.Author)
			}
			if err != nil {
				return fmt.Errorf("판단 목록의 쓴 계정 조회 실패(account=%q): %w", clip(q.Author, 64), err)
			}
		}
		var err error
		if out.Accounts, err = readBoardAccounts(ctx, tx); err != nil {
			return err
		}
		if q.CountAuthors {
			out.AuthorCounts = map[string]int{}
			where, args := judgmentWhere(JudgmentQuery{Project: q.Project, Kinds: q.Kinds}, nil)
			if err := eachRow(ctx, tx, `SELECT COALESCE(j.author, ''), count(*) FROM judgment j WHERE `+where+` GROUP BY 1`, args,
				"판단의 쓴 사람 수", func(r *rowSet) error {
					var a string
					var n int
					if err := r.Scan(&a, &n); err != nil {
						return err
					}
					out.AuthorCounts[a] = n
					return nil
				}); err != nil {
				return err
			}
		}
		if strings.TrimSpace(q.Text) != "" && len(terms) == 0 {
			return nil // 가름표만 친 검색 - 맞을 판단이 없다(SearchTerms)
		}
		where, args := judgmentWhere(q, terms)
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM judgment j WHERE `+where, args...).Scan(&out.Total); err != nil {
			return fmt.Errorf("판단 목록 총수 조회 실패(project=%q): %w", clip(q.Project, 64), err)
		}
		if q.Offset >= out.Total {
			return nil
		}
		order := `j.at DESC, j.id DESC`
		if len(terms) > 0 {
			order = trgmOrder + `, ` + order
			args = append(args, cleanSearchText(q.Text))
		}
		if err := eachRow(ctx, tx, `SELECT `+searchCols+`, COALESCE(j.author, ''), COALESCE(j.via, '')
		   FROM judgment j WHERE `+where+` ORDER BY `+order+` LIMIT ? OFFSET ?`, append(args, q.Limit, q.Offset),
			"판단 목록", func(r *rowSet) error {
				var a JudgmentAuthor
				j, err := scanJudgment(judgmentTail{sc: r, tail: []any{&a.Author, &a.Via}})
				if err != nil {
					return err
				}
				out.Judgments = append(out.Judgments, j)
				out.Authors[j.ID] = a
				return nil
			}); err != nil {
			return err
		}
		if out.Judgments, err = fillLinks(ctx, tx, out.Judgments); err != nil {
			return err
		}
		var ids []string
		for _, j := range out.Judgments {
			for _, l := range j.Links {
				if l.TargetKind == "item" && (l.TargetProject == "" || l.TargetProject == q.Project) {
					ids = append(ids, l.TargetID)
				}
			}
		}
		if len(ids) == 0 {
			return nil
		}
		return eachRow(ctx, tx, `SELECT id, title FROM item WHERE project = ? AND id = ANY(?::text[])`, []any{q.Project, ids},
			"판단이 거는 항목의 제목", func(r *rowSet) error {
				var id, title string
				if err := r.Scan(&id, &title); err != nil {
					return err
				}
				out.Items[id] = title
				return nil
			})
	})
	if err != nil {
		return JudgmentPage{}, err
	}
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// snapshot
// ─────────────────────────────────────────────────────────────────────────────

// ValidateSnapshot 은 스냅숏이 저장 가능한지 판정한다. 순수 함수다.
//
// ★ method='manual' 인데 근거가 없으면 **호출 전에** 거절한다.
// 스키마 CHECK 가 최후 방어이지 1차 방어가 아니다 — DB 제약 위반 문구는
// "무엇이 왜 빠졌나"를 말하지 않고, 그러면 호출부가 사용자에게 옮길 말이 없다.
// 규율이 제약이 되는 자리다: "손으로 올리면 근거 없는 숫자가 되고, 그 순간 이 표를 아무도 못 믿는다."
func ValidateSnapshot(s model.Snapshot) error {
	switch {
	case s.Project == "":
		return errors.New("스냅숏의 project 가 비었다")
	case s.Key == "":
		return errors.New("스냅숏의 key 가 비었다")
	case s.Method != model.SnapshotCommand && s.Method != model.SnapshotManual:
		return fmt.Errorf("스냅숏 method 는 command 또는 manual 이어야 한다(받은 값 %q)",
			clip(string(s.Method), 32))
	case s.Method == model.SnapshotManual && strings.TrimSpace(s.Evidence) == "":
		return fmt.Errorf("스냅숏 %q 는 method=manual 인데 근거(evidence)가 없다 "+
			"— 손으로 올린 숫자에 근거가 없으면 그 순간 이 표를 아무도 못 믿는다", clip(s.Key, 64))
	default:
		return nil
	}
}

// PutSnapshot 은 스냅숏을 저장한다(같은 키면 덮는다 — 파생이 아니라 재계산 결과이므로).
func (t *Tx) PutSnapshot(s model.Snapshot) error {
	if err := ValidateSnapshot(s); err != nil {
		return err
	}
	if s.ComputedAt.IsZero() {
		s.ComputedAt = nowStamp()
	}
	// 충돌 대상은 기본키다. 키 쪽 칸은 키 원문이 아니라 그 지문이다(pg/001_baseline.sql - 원문은 길이 제한이 없는데 B-tree
	// 항목은 상한이 있다). 지문이 같은 다른 키는 넣기 전 트리거가 거절하므로 「프로젝트 안에서 키 하나에 행 하나」다.
	if _, err := t.tx.ExecContext(t.ctx, `
		INSERT INTO snapshot(project, key, value, method, evidence, input_digest, computed_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project, key_digest) DO UPDATE SET
		  value = excluded.value, method = excluded.method, evidence = excluded.evidence,
		  input_digest = excluded.input_digest, computed_at = excluded.computed_at`,
		s.Project, s.Key, s.Value, string(s.Method),
		nullStr(s.Evidence), nullStr(s.InputDigest), fmtTime(s.ComputedAt)); err != nil {
		return writeErr(err, writeTarget{
			Target: TargetSnapshot, Project: s.Project, ID: s.Key,
			RefHint: "프로젝트 " + clip(s.Project, 64),
		}, "스냅숏 저장 실패(project=%q key=%q method=%q)",
			clip(s.Project, 64), clip(s.Key, 64), clip(string(s.Method), 32))
	}
	return nil
}

// PutSnapshot 은 단발 트랜잭션으로 감싼 것이다.
func (s *Store) PutSnapshot(ctx context.Context, sn model.Snapshot) error {
	return s.Tx(ctx, func(t *Tx) error { return t.PutSnapshot(sn) })
}

// ─────────────────────────────────────────────────────────────────────────────
// 항목별 판단 링크
// ─────────────────────────────────────────────────────────────────────────────

// JudgmentLinksForItems 는 항목 id 들에 걸린 판단 id 를 한 번에 읽는다.
//
// ★ judgment_link_by_target 인덱스(schema.sql:261)는 처음부터 있었고 접근자만 없었다.
// 그래서 service/pick.go 가 종류 9개를 훑어 링크로 거르는 방식으로 우회했는데,
// 묶음 N건이면 그것이 N×9 질의가 된다.
//
// 링크가 없는 항목은 **키를 안 만든다.** 빈 슬라이스를 넣으면
// "이 항목에 판단이 없다"와 "이 항목을 안 봤다"가 같은 값이 된다.
//
// 입력이 비면 DB 를 건드리지 않고 바로 돌아간다 — 결과가 애초에 빈 맵일 게 뻔한데
// 왕복을 한 번 더 할 이유가 없어서다. (이전에는 "IN () 가 SQLite 구문 오류를 낸다"고
// 여기 적어 뒀는데 틀린 주장이었다 — 실측하니 이 저장소가 쓰는 modernc.org/sqlite 는
// `x IN ()` 을 오류 없이 "항상 거짓"으로 받아들인다. 엔진이 뭘 허용하는지에 기대는 이유가
// 아니라는 뜻이라, 다음 사람이 또 확인하지 않도록 여기 사실대로 남긴다.)
func (s *Store) JudgmentLinksForItems(ctx context.Context, project string, itemIDs []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(itemIDs) == 0 {
		return out, nil // 결과가 뻔히 빈 맵일 왕복을 생략한다 — 엔진의 IN () 처리에 기대지 않는다
	}
	ph := make([]string, len(itemIDs))
	args := make([]any, 0, len(itemIDs)+1)
	args = append(args, project)
	for i, id := range itemIDs {
		ph[i] = "?"
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT jl.target_id, jl.judgment_id
		   FROM judgment_link jl JOIN judgment j ON j.id = jl.judgment_id
		  WHERE j.project = ? AND jl.target_kind = 'item'
		    AND jl.target_id IN (`+strings.Join(ph, ",")+`)
		  ORDER BY jl.target_id, jl.judgment_id`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("항목별 판단 링크 조회 실패(project=%q, 항목 %d건): %w",
			clip(project, 64), len(itemIDs), err)
	}
	defer rows.Close()
	for rows.Next() {
		var item, jid string
		if err := rows.Scan(&item, &jid); err != nil {
			return nil, fmt.Errorf("판단 링크 행 해석 실패: %w", err)
		}
		out[item] = append(out[item], jid) // ORDER BY 가 사전순을 보장한다
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("판단 링크 순회 실패: %w", err)
	}
	return out, nil
}

// JudgmentsForItem 은 항목 하나에 걸린 판단 **전문**이다. 최신 먼저, 동점이면 id 역순.
//
// service/pick.go 의 linkedJudgments 가 종류 9개를 훑던 자리를 대신한다.
func (s *Store) JudgmentsForItem(ctx context.Context, project, itemID string) ([]model.Judgment, error) {
	return judgmentsForItem(ctx, s.db, project, itemID)
}

// judgmentsForItem 은 JudgmentsForItem 의 몸이다(읽는 면 q). 정렬 at DESC, id DESC 는 board.Chosen 의 동률 규칙과 같은 순서다.
func judgmentsForItem(ctx context.Context, q Reader, project, itemID string) ([]model.Judgment, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT `+judgmentCols+`
		   FROM judgment j JOIN judgment_link jl ON jl.judgment_id = j.id
		  WHERE `+itemJudgmentWhere+` AND jl.target_id = ?
		  ORDER BY j.at DESC, j.id DESC`,
		project, itemID)
	if err != nil {
		return nil, fmt.Errorf("항목의 판단 조회 실패(project=%q item=%q): %w",
			clip(project, 64), clip(itemID, 64), err)
	}
	js, err := collectJudgments(rows)
	if err != nil {
		return nil, err
	}
	return fillLinks(ctx, q, js)
}

// GetSnapshot 은 스냅숏 하나를 읽는다.
// "낡음" 판정은 여기서 하지 않는다 — input_digest 를 현재 트리와 대조하는 것은
// git 을 읽는 계층의 몫이고, 저장 계층이 그 판정을 흉내 내면 두 벌이 된다.
//
// GetJudgment 와 같은 형태(SELECT snapshotCols + scanSnapshot)다 — 컬럼 목록과
// Scan 순서를 이 함수가 따로 손으로 적으면 snapshotCols 옆에 같은 목록이 또 생기고,
// 그 순간 이 태스크가 없애려던 이중화가 store 파일 **안에서** 되살아난다.
func (s *Store) GetSnapshot(ctx context.Context, project, key string) (model.Snapshot, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+snapshotCols+` FROM snapshot WHERE project = ? AND key = ?`, project, key)
	sn, err := scanSnapshot(row)
	if errors.Is(err, sql.ErrNoRows) {
		return sn, notFound(NFSnapshot, project, key)
	}
	if err != nil {
		return sn, fmt.Errorf("스냅숏 조회 실패(project=%q key=%q): %w",
			clip(project, 64), clip(key, 64), err)
	}
	return sn, nil
}

// snapshotCols 는 스냅숏 조회의 컬럼 목록이다.
//
// judgmentCols 와 같은 이유로 상수다 — 목록을 손으로 다시 적으면 순서가 어긋나는 순간
// Scan 이 조용히 엉뚱한 값을 채운다(전부 문자열이라 타입 오류도 안 난다).
const snapshotCols = `project, key, value, method, evidence, input_digest, computed_at`

// ListSnapshots 는 프로젝트의 스냅숏 전부를 키 순으로 낸다.
//
// 수는 사람이 넣은 만큼이라 페이징이 없다. 없는 프로젝트는 오류가 아니라 빈 목록이다 —
// GetSnapshot 과 달리 "아직 없다"와 "그런 프로젝트가 없다"를 가를 필요가 없다.
func (s *Store) ListSnapshots(ctx context.Context, project string) ([]model.Snapshot, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+snapshotCols+` FROM snapshot WHERE project = ? ORDER BY key`, project)
	if err != nil {
		return nil, fmt.Errorf("스냅숏 목록 조회 실패(project=%q): %w", clip(project, 64), err)
	}
	defer rows.Close()

	var out []model.Snapshot
	for rows.Next() {
		sn, err := scanSnapshot(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, sn)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("스냅숏 목록 순회 실패: %w", err)
	}
	return out, nil
}

// scanSnapshot 은 snapshotCols 순서의 한 행을 읽는다.
// scanJudgment 과 같은 면(row 와 rowSet 둘 다)을 받는다.
func scanSnapshot(sc interface{ Scan(...any) error }) (model.Snapshot, error) {
	var sn model.Snapshot
	var evidence, digest sql.NullString
	var method, at string
	if err := sc.Scan(&sn.Project, &sn.Key, &sn.Value, &method, &evidence, &digest, &at); err != nil {
		return sn, fmt.Errorf("스냅숏 행 해석 실패: %w", err)
	}
	sn.Method = model.SnapshotMethod(method)
	sn.Evidence, sn.InputDigest = str(evidence), str(digest)
	var err error
	if sn.ComputedAt, err = parseTime(at); err != nil {
		return sn, err
	}
	return sn, nil
}
