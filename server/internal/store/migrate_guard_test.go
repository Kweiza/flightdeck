package store

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/store/pg"
)

// 이 파일이 지키는 것은 **설계 §7 의 판단이 뒤집히는 순간**이다.
//
// §7 은 "나쁜 스키마 변경으로 크래시루프"의 처방을 셋으로 적었다(one-shot 분리 · 백업 · 롤백 명령).
// 지금 있는 것은 백업뿐이고, 나머지 둘을 **일부러 안 만들었다** — 근거는 store.go 의
// 마이그레이션 절 주석에 있다: 증분이 한 단이고 순수 가산이라 실질 위험이 낮은 반면,
// 적용을 기동에서 떼면 fail-open 훅 4종이 "스키마가 안 올라간 DB" 를 만나는 새 경로가 생긴다.
//
// 그 판단에는 **만료 조건이 명시돼 있다**:
//
//	"이 판단이 뒤집히는 조건: 증분이 파괴적(컬럼 삭제·타입 변경·데이터 이행)이 되는 순간.
//	 그때는 fd migrate [--to N] / fd migrate --rollback 으로 적용을 기동에서 분리한다."
//
// ★ **그런데 그 순간을 보는 코드가 없었다.** 조건은 문서와 주석에만 있고, 파괴적 증분이
// 들어오는 날 아무도 알려 주지 않는다 — 만료된 판단 위에서 계속 도는 것이 이 항목이
// 겨냥한 위험("다음 세션이 '설계대로 돼 있다'고 믿는 것")의 정확한 모양이다.
// 이 파일이 그 자리를 메운다.

// destructiveOps 는 증분 SQL 하나에서 **파괴적 조작**을 찾는다. 순수 함수다.
//
// 파괴적의 정의는 설계 §7 이 준 셋이다 — 컬럼 삭제 · 타입 변경 · 데이터 이행.
// SQLite 에는 타입 변경 구문이 없어 표를 다시 만들어 옮기는 관용구로 하므로,
// 그 관용구의 자취(RENAME · INSERT…SELECT · DROP TABLE)를 함께 본다.
//
// ★ 주석을 먼저 걷어낸다. 이 레포의 증분 파일은 본문보다 주석이 길고, 그 주석은
// 무엇을 **안 하는지**를 설명하느라 파괴적 낱말을 자주 쓴다 — 걷어내지 않으면
// 설명이 잘 붙은 증분일수록 더 잘 걸리는, 정확히 거꾸로 된 시험이 된다.
//
// ★ DROP INDEX 는 여기 없다. 데이터가 사라지지 않고 다시 만들면 되는 조작이라
// §7 의 셋 어디에도 안 들어간다. 헛걸림이 늘면 이런 시험은 결국 꺼진다.
// ★ 반환은 사람이 읽는 라벨이 아니라 **op 상수**다. 예외 표가 라벨 문자열에 결합돼 있으면
// 라벨을 한 글자만 고쳐도 예외가 조용히 안 맞게 되고, 그때 방어가 사라진 것을 아무도 모른다.
// 라벨은 String() 으로 내려 표시 전용이 된다.
type op int

const (
	opDropTable op = iota
	opDropColumn
	opRename
	opDeleteFrom
	opUpdateSet
	opInsertSelect
)

// String 은 표시 전용이다. **어떤 판정의 축도 아니다** — 축이 되는 순간 위 ★ 가 무너진다.
func (o op) String() string {
	switch o {
	case opDropTable:
		return "DROP TABLE (표 삭제)"
	case opDropColumn:
		return "DROP COLUMN (컬럼 삭제)"
	case opRename:
		return "RENAME (표·컬럼 개명 — 표 재작성 관용구의 자취)"
	case opDeleteFrom:
		return "DELETE FROM (행 삭제)"
	case opUpdateSet:
		return "UPDATE … SET (데이터 이행)"
	case opInsertSelect:
		return "INSERT … SELECT (데이터 이행)"
	}
	return fmt.Sprintf("op(%d) — 이름 없는 조작. 상수를 늘렸으면 String 도 늘려라", int(o))
}

func destructiveOps(sql string) []op {
	var found []op
	for _, st := range destructiveSites(sql) {
		if !slices.Contains(found, st.op) {
			found = append(found, st.op)
		}
	}
	return found
}

// opSite 는 증분 글에서 찾은 파괴적 조작 하나와 그 대상(소문자)이다: DROP TABLE · DELETE FROM · INSERT … SELECT 는 표, UPDATE … SET
// 은 「표.칸」(SET 의 칸마다 하나 - 표는 적힌 이름 그대로라 한정 이름 `s.t` 는 「s.t.칸」이다), DROP COLUMN · RENAME 은 빈 대상이다
// (어차피 예외가 없다). 대상을 못 읽은 꼴(`SET (a, b) = …`, 꼴을 모르는 UPDATE 등)도 빈 대상이라 대상을 적은 예외(exemption.only)에
// 안 맞는다 - 좁은 예외는 읽은 대상만 연다.
type opSite struct {
	op     op
	target string
}

func (s opSite) String() string { return strings.TrimSpace(s.op.String() + " " + s.target) }

var (
	siteDropTable   = regexp.MustCompile(`\bDROP\s+TABLE\s+(?:IF\s+EXISTS\s+)?([A-Z_][A-Z0-9_.]*)?`)
	siteDropColumn  = regexp.MustCompile(`\bDROP\s+COLUMN\b`)
	siteRename      = regexp.MustCompile(`\bRENAME\s+(?:TO|COLUMN)\b`)
	siteDeleteFrom  = regexp.MustCompile(`\bDELETE\s+FROM\b\s*([A-Z_][A-Z0-9_.]*)?`)
	siteUpdate      = regexp.MustCompile(`\bUPDATE\b`)
	siteUpdateSet   = regexp.MustCompile(`^UPDATE\s+(?:OR\s+[A-Z]+\s+)?(?:ONLY\s+)?([A-Z_][A-Z0-9_]*(?:\.[A-Z_][A-Z0-9_]*)?)(?:\s+(?:AS\s+)?[A-Z_][A-Z0-9_]*)?\s+SET\b`)
	siteInsertInto  = regexp.MustCompile(`\bINSERT\s+INTO\b\s*([A-Z_][A-Z0-9_.]*)?`)
	siteSelect      = regexp.MustCompile(`\bSELECT\b`)
	siteIdent       = regexp.MustCompile(`^[A-Z_][A-Z0-9_]*$`)
	siteSetStopWord = []string{"WHERE", "FROM", "RETURNING"}
	// siteNotDML 은 UPDATE 바로 앞에 오면 그 UPDATE 가 문장이 아닌 낱말이다: 트리거 사건(BEFORE · AFTER · INSTEAD OF UPDATE), 외래 키
	// 동작(ON UPDATE), 행 잠금(FOR [NO KEY] UPDATE), 권한(GRANT · REVOKE UPDATE, 목록 안의 `, UPDATE`). 그 밖의 UPDATE 는 다
	// 문장으로 보고, 꼴(siteUpdateSet)을 못 읽으면 빈 대상으로 낸다 - `DO UPDATE SET`(upsert) · `THEN UPDATE`(MERGE) 도 그렇다.
	siteNotDML = []string{"BEFORE", "AFTER", "OF", "ON", "FOR", "KEY", "GRANT", "REVOKE", ","}
)

// updateNotDML 은 s[i:] 의 UPDATE 가 문장이 아닌 낱말인가다(siteNotDML).
func updateNotDML(s string, i int) bool {
	head := strings.TrimRight(s[:i], " \t\r\n")
	if strings.HasSuffix(head, ",") {
		return true
	}
	words := strings.Fields(head)
	return len(words) > 0 && slices.Contains(siteNotDML, words[len(words)-1])
}

// destructiveSites 는 증분 SQL 하나의 파괴적 조작을 자리마다 낸다. 주석을 걷고(stripSQLComments) 글 상수를 비운 뒤(maskSQLStrings)
// 대문자로 읽는다 - 글 안의 `;` · 낱말이 문장 끝이나 조작으로 안 읽힌다. INSERT … SELECT 는 그 INSERT 문장 안(깊이 0 의 `;` 까지)의
// SELECT 만 본다 - 뒤 문장의 SELECT 를 이어 읽지 않는다.
func destructiveSites(sql string) []opSite {
	s := maskSQLStrings(strings.ToUpper(stripSQLComments(sql)))
	var out []opSite
	target := func(m []int) string {
		if len(m) < 4 || m[2] < 0 {
			return ""
		}
		return strings.ToLower(s[m[2]:m[3]])
	}
	for _, m := range siteDropTable.FindAllStringSubmatchIndex(s, -1) {
		out = append(out, opSite{opDropTable, target(m)})
	}
	for range siteDropColumn.FindAllStringIndex(s, -1) {
		out = append(out, opSite{opDropColumn, ""})
	}
	for range siteRename.FindAllStringIndex(s, -1) {
		out = append(out, opSite{opRename, ""})
	}
	for _, m := range siteDeleteFrom.FindAllStringSubmatchIndex(s, -1) {
		out = append(out, opSite{opDeleteFrom, target(m)})
	}
	for _, at := range siteUpdate.FindAllStringIndex(s, -1) {
		if updateNotDML(s, at[0]) {
			continue
		}
		m := siteUpdateSet.FindStringSubmatchIndex(s[at[0]:])
		if m == nil {
			out = append(out, opSite{opUpdateSet, ""}) // 꼴을 모르는 UPDATE - 대상을 못 읽었다
			continue
		}
		for k := range m {
			m[k] += at[0]
		}
		for _, col := range setColumns(s, m[1]) {
			t := ""
			if col != "" {
				t = target(m) + "." + strings.ToLower(col)
			}
			out = append(out, opSite{opUpdateSet, t})
		}
	}
	for _, m := range siteInsertInto.FindAllStringSubmatchIndex(s, -1) {
		if siteSelect.MatchString(s[m[1]:statementEnd(s, m[1])]) {
			out = append(out, opSite{opInsertSelect, target(m)})
		}
	}
	return out
}

// maskSQLStrings 는 글 상수(작은따옴표 사이, 잇댄 작은따옴표 둘은 글 안의 따옴표 하나)의 내용을 비운다. 따옴표 쌍은 남긴다.
func maskSQLStrings(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	in := false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'' && in && i+1 < len(s) && s[i+1] == '\'':
			i++
		case c == '\'':
			in = !in
			b.WriteByte(c)
		case !in:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// statementEnd 는 s[i:] 에서 괄호 깊이 0 의 `;` 자리다(없으면 끝).
func statementEnd(s string, i int) int {
	depth := 0
	for j := i; j < len(s); j++ {
		switch s[j] {
		case '(':
			depth++
		case ')':
			depth--
		case ';':
			if depth <= 0 {
				return j
			}
		}
	}
	return len(s)
}

// setColumns 는 s[i:](UPDATE … SET 바로 뒤)의 SET 칸 이름들이다: 깊이 0 의 쉼표로 가른 「칸 = 식」마다 하나, 깊이 0 의 WHERE ·
// FROM · RETURNING 낱말이나 `;` · 짝 없는 `)` 에서 멈춘다. 칸 자리가 이름 하나가 아니면 빈 이름이다.
func setColumns(s string, i int) []string {
	var cols []string
	start := i
	flush := func(end int) {
		lhs, _, _ := strings.Cut(s[start:end], "=")
		name := strings.TrimSpace(lhs)
		if !siteIdent.MatchString(name) {
			name = ""
		}
		cols = append(cols, name)
	}
	word := func(j int, w string) bool {
		edge := func(k int) bool {
			return k < 0 || k >= len(s) || !(s[k] == '_' || s[k] >= 'A' && s[k] <= 'Z' || s[k] >= '0' && s[k] <= '9')
		}
		return strings.HasPrefix(s[j:], w) && edge(j-1) && edge(j+len(w))
	}
	depth := 0
	for j := i; j < len(s); j++ {
		switch c := s[j]; {
		case c == '(':
			depth++
		case c == ')' && depth > 0:
			depth--
		case depth > 0:
		case c == ',':
			flush(j)
			start = j + 1
		case c == ';' || c == ')' || slices.ContainsFunc(siteSetStopWord, func(w string) bool { return word(j, w) }):
			flush(j)
			return cols
		}
	}
	flush(len(s))
	return cols
}

// siteLabels 는 자리마다 표시용 라벨(조작 · 대상)을 쉼표로 잇는다. 오류 메시지 전용이다.
func siteLabels(sites []opSite) string {
	out := make([]string, 0, len(sites))
	for _, st := range sites {
		out = append(out, st.String())
	}
	return strings.Join(out, ", ")
}

// ─────────────────────────────────────────────────────────────────────────────
// 예외
// ─────────────────────────────────────────────────────────────────────────────

// exemption 은 증분 하나가 여는 예외다.
//
// ★ 사유가 값의 일부다. 위 시험(TestBundledMigrationsAreAdditive)의 갈래 (b) 는
// "그 증분이 **왜** 되돌릴 수 있는지를 적고 예외로 둔다" 이지 "예외 목록에 올린다" 가 아니다.
// 사유를 선택 항목으로 두면 목록은 자라고 근거는 안 자란다.
type exemption struct {
	ops []op
	// only 는 조작 하나를 대상(site.target)으로 더 좁힌다: 조작이 여기 오르면 적힌 대상의 그 조작만 예외다. 오르지 않은 조작은
	// ops 대로 그 증분 어디서든 예외다(옛 증분의 예외). 넓은 예외가 같은 증분 안의 다른 표 · 칸으로 새지 않게 한다.
	only map[op][]string
	why  string
}

// destructiveExempt 는 증분 번호 → 그 증분이 여는 예외다.
//
// ★ 여기 오르는 것은 **그 증분에 한정**된다. 조작 단위 허용이 아니라 증분 단위 허용이다 —
// "DELETE FROM 은 이제 괜찮다" 가 아니라 "005 의 DELETE FROM 은 이런 이유로 괜찮다" 여야
// 다음 증분이 같은 판정을 다시 받는다.
var destructiveExempt = map[int]exemption{
	// 005 · 절대경로 발자국 삭제.
	5: {
		ops: []op{opDeleteFrom},
		why: "footprint 는 D(파생) 계층이고 참조하는 표가 없다. 지우는 행은 judge.comparablePath 가 " +
			"이미 처방 축에서 배제한 절대경로뿐이며, 그 좌표계로는 관문(Beat·Pick)이 쓰는 " +
			"session.worktree 기준으로 상대화할 수 있는 행이 0건이라 살릴 방법 자체가 없다. " +
			"판올림 전 VACUUM INTO 백업이 자동으로 뜨고 RollbackHint 가 복구 절차를 낸다. " +
			"근거 전문은 005 머리말과 설계 §7 에 있다.",
	},
	// 006 · 워크트리 접두 발자국 삭제.
	//
	// ★ 005 의 사유를 복사하면 안 된다. 저쪽 ⒝ 는 "읽는 쪽이 이미 배제한 행"인데
	// 이 행들에는 그 문장이 **거짓**이다 — 접두 경로는 절대경로가 아니라 comparablePath 를
	// 통과하고, 그래서 배제되는 대신 거짓 증거로 인용된다.
	6: {
		ops: []op{opDeleteFrom},
		why: "footprint 는 D(파생) 계층이고 참조하는 표가 없다. 지우는 행은 judge.comparablePath 를 " +
			"통과해 grounded=true 로 세어지면서 pathRelated 에서는 성분 0번부터 갈려 100% 안 덮인 " +
			"것으로 인용되는 행이다 — 배제된 것이 아니라 **읽혀서 거짓 증거가 된다**(실측: 인용 처방 " +
			"22건, 전부 outside: 키). 접두를 벗겨 살리면 형제 워크트리의 같은 이름 파일이 한 문자열로 " +
			"합쳐져 4530e3c 의 판단과 DESIGN §3 이 없앤 조상 트리 상속이 되살아난다. 유입은 같은 " +
			"회차의 관문(service/session.go 의 judge.CarriesWorktreePrefix)이 막았고, 생산 문이 " +
			"Beat 하나뿐이라 그것으로 0이 된다. 판올림 전 VACUUM INTO 백업이 자동으로 뜬다. " +
			"근거 전문은 006 머리말에 있다.",
	},
	// 011 · 죽은 표 item_dependents 를 걷는다(DROP TABLE).
	//
	// ★ 005·006·008·010 의 사유를 복사하면 안 된다 — 저쪽은 전부 **데이터**가 사라지는 조작이고
	// 근거도 "그 값이 재구성된다"였다. 여기는 **구조**가 사라지고, 그래서 근거의 축이 다르다:
	// 값은 이미 010 이 비워서 지울 것이 없고, 이 예외가 서는 자리는 "실패해도 되돌아온다"다.
	11: {
		ops: []op{opDropTable},
		why: "지우는 것은 **빈 표 하나**다 — 010 이 값을 비웠고(143행→0행) 읽는 문·쓰는 문이 " +
			"모두 0이라, 이 DROP 이 없애는 것은 데이터가 아니라 구조뿐이다. 그리고 이 회차에 " +
			"설계 §7 처방 ⒜ 가 이행돼 **적용이 기동에서 분리됐다**: store.Open 은 어떤 적용도 " +
			"하지 않고 스키마가 안 맞으면 거절하며, 적용 실패는 `fd migrate` 한 명령 안에서 끝나고 " +
			"`fd migrate --rollback` 이 판올림 전 백업으로 되돌린다. 즉 이 조작이 실패해도 서버가 " +
			"크래시루프에 빠지지 않는다 — neverExempt 가 opDropTable 을 막던 상황이 구조적으로 " +
			"성립하지 않는다. 값이 다시 필요하면 item_after 에서 재계산된다(011 머리말 ⒝, " +
			"복원되는 것은 행 집합이 아니라 함수다). 그 전제는 " +
			"TestMigrationApplyIsSeparatedFromStartup 이 지킨다.",
	},
	// 008 · landing_queue_resource 백필(INSERT … SELECT).
	//
	// ★ 005·006 의 사유(읽는 쪽이 이미 배제/오염된 행)를 복사하면 안 된다 — 이 이행은
	// 지우는 쪽이 아니라 **새로 만든 표를 채우는 쪽**이라 축이 다르다.
	8: {
		ops: []op{opInsertSelect},
		why: "이 INSERT…SELECT 는 기존 표(landing_queue)를 한 글자도 안 바꾼다 — 이 증분이 " +
			"새로 만든 표 landing_queue_resource 에 파생 행을 채울 뿐이다. 채우는 값은 " +
			"결정적이다: 이 증분 이전에는 자원이 'landing' 하나뿐이었으므로 " +
			"`SELECT id, 'landing' FROM landing_queue` 는 원본이 그대로인 한 언제 다시 돌려도 " +
			"같은 결과를 낸다 — 즉 이 백필은 **재현 가능**하다. 되돌리기도 간단하다: " +
			"landing_queue_resource 를 참조하는 다른 표가 없으므로 DROP TABLE " +
			"landing_queue_resource 한 줄로 이 증분 이전 상태와 동일해진다. 판올림 전 " +
			"VACUUM INTO 백업도 자동으로 뜬다. 근거 전문은 008 머리말에 있다.",
	},
	// 010 · 죽은 역인덱스 item_dependents 를 비운다(DELETE FROM).
	//
	// ★ 005·006 의 사유("읽는 쪽이 이미 배제/오염된 행")를 복사하면 안 된다. 저쪽은 한 표
	//   안에서 지울 행과 살릴 행을 갈랐지만 여기는 **표 전체가 죽었다** — 읽는 문이 0이라
	//   배제할 읽는 쪽 자체가 없다. 그래서 근거의 축이 "안 읽힌다"가 아니라 **"재구성된다"** 다.
	10: {
		ops: []op{opDeleteFrom},
		why: "item_dependents 는 읽는 문이 0이고(2026-08-21 개정으로 Store.Dependents 가 파생이 됐다) " +
			"쓰는 문도 같은 커밋에서 0이 된다(bumpDependents 와 호출 셋 제거) — 그 부재는 " +
			"TestItemDependentsStaysRetired 가 쓰기 경로 넷을 실제로 태워 지킨다. **구조는 안 " +
			"건드린다**: 표도 인덱스도 남고 조작은 DELETE FROM 하나뿐이라, 구조가 사라지는 " +
			"neverExempt 셋에 안 걸린다(표 자체의 제거는 별도 항목이 지고 그때는 fd migrate 가 " +
			"먼저다). 지우는 값은 **100% 재구성된다** — 전수 실측(2026-08-22, 143행, 예외 0)으로 " +
			"n 이 item_after 의 dep_item 간선 수와 전부 일치했고 이 증분은 item_after 를 한 행도 " +
			"안 건드리므로, `INSERT INTO item_dependents SELECT project, dep_item, COUNT(*) FROM " +
			"item_after WHERE dep_item IS NOT NULL GROUP BY 1,2` 한 줄이 되돌리기다(중복 간선 0건이라 " +
			"COUNT(*) 와 COUNT(DISTINCT item_id) 가 같은 값을 낸다). **복원되는 것은 행 집합이 아니라 " +
			"함수다**: 운영 사본 예행에서 143행 중 141행이 값까지 살아났고 못 살아난 둘은 n=0 인 행이라 " +
			"되살릴 값 자체가 없다(읽는 쪽에게 '행 없음'과 'n=0' 은 같은 값이었다). 판올림 전 " +
			"VACUUM INTO 백업도 자동으로 뜬다. 근거 전문과 삭제 분포는 010 머리말에 있다.",
	},
	// 012 · 삼킴으로 죽은 판단↔항목 링크 21행 복구(INSERT … SELECT).
	//
	// ★ 008 의 사유("새로 만든 표를 채운다")를 복사하면 안 된다. 저쪽은 이 증분이 방금 만든
	//   빈 표가 대상이라 채우는 것 말고 할 수 있는 일이 없었지만, 여기는 **이미 8009행이
	//   살고 있는 표**에 행을 더한다. 그래서 축이 "빈 표를 채운다"가 아니라
	//   **"기존 행을 한 글자도 안 바꾼다"** 다.
	12: {
		ops: []op{opInsertSelect},
		why: "judgment_link 에 21행을 **더하기만** 한다 — 기존 8009행을 한 글자도 안 바꾸고, " +
			"judgment·item·item.close_reason 은 읽기만 한다(운영 사본 예행 2026-08-23: " +
			"judgment 4534 불변 · 오염 close_reason 20건 불변 · 링크 8009→8030). " +
			"되돌리기는 그 21행의 DELETE 다 — PK 가 (judgment_id, target_kind, target_id) 라 " +
			"정확히 지목되고, 지우면 이 증분 이전 상태와 동일해진다. **넣는 값이 결정적이다**: " +
			"각 항목 id 는 삼켜진 판단 본문의 꼬리에서 그대로 읽은 것이고 judgment 는 추가 전용이라 " +
			"(judgment_no_update·judgment_no_delete) 그 본문이 변하지 않는다 — 언제 다시 돌려도 " +
			"같은 21행이다. **멱등이다**: NOT EXISTS 가 이미 있는 링크를 거른다(사본에서 두 번 " +
			"돌려 8030 고정 확인). 신규 설치 DB 에서는 judgment 조인이 0행이라 아무것도 안 " +
			"들어간다 — 조건 없이 VALUES 로 밀면 judgment_id 의 REFERENCES judgment(id) 가 " +
			"FK 위반을 내 적용 자체가 실패하므로, 그 조건부가 opInsertSelect 를 부른 이유다. " +
			"판올림 전 VACUUM INTO 백업도 자동으로 뜬다. 근거 전문과 21쌍은 012 머리말에 있다.",
	},
	// 020 · 계정 표 · 행위자 칸을 더하고 옛 행을 소유자 계정에 귀속한다.
	20: {
		ops: []op{opUpdateSet, opInsertSelect, opDropTable},
		only: map[op][]string{
			opUpdateSet: {"machine.account_id", "machine.name", "session.account_id", "item.created_by", "judgment.author",
				"judgment.via", "item_revision.author"},
			opInsertSelect: {"account", "attribution_count"},
			opDropTable:    {"temp.attribution_count"},
		},
		why: "UPDATE 는 이 증분이 **방금 더한 칸**(machine.account_id · name, session.account_id, item.created_by, " +
			"judgment.author · via, item_revision.author)에만 쓴다 - 기존 칸은 읽기만 하므로 그 칸을 비우면 이 증분 이전 " +
			"값과 같다. INSERT … SELECT 는 둘이다: 원장에 업무 행이 있을 때만 소유자 계정 한 행을 넣는 조건부(빈 원장에는 " +
			"안 넣어 이관 · 역이관 대상이 원본의 계정 행을 그대로 받는다)와, 표마다 바꾼 행 수(changes())를 그 표의 행 " +
			"수와 함께 적는 대조 행이다. DROP TABLE 은 그 대조를 담은 TEMP 표(temp.attribution_count)를 같은 트랜잭션 " +
			"끝에서 지우는 것뿐이고 영구 표는 하나도 안 지운다. 추가 전용 트리거 둘(judgment_no_update · " +
			"item_revision_no_update)은 같은 트랜잭션에서 지웠다 다시 만든다(이 판정 밖의 DROP TRIGGER) - 되감기면 함께 " +
			"되돌아온다. 예외는 그 자리로 좁혔다(only) - 같은 증분의 다른 표 지우기 · 기존 칸 고치기는 막힌다" +
			"(TestMigration020ExemptionIsNarrow, 두 엔진). 판올림 전 VACUUM INTO 백업도 뜬다. 근거 전문은 020 머리말에 있다.",
	},
	// 022 · 항목 담당자 · 띄운 세션 칸을 더하고, 이미 새 이름 status:human 을 단 행의 빈 담당자를 소유자 계정으로 채운다.
	22: {
		ops: []op{opUpdateSet, opInsertSelect, opDropTable},
		only: map[op][]string{
			opUpdateSet:    {"item.assignee"},
			opInsertSelect: {"assignee_fill_count"},
			opDropTable:    {"temp.assignee_fill_owner", "temp.assignee_fill_want", "temp.assignee_fill_count"},
		},
		why: "UPDATE 는 이 증분이 **방금 더한 칸**(item.assignee)에만, 그 칸이 빈 사람 차례 행에만 쓴다 - 기존 칸은 읽기만 하므로 " +
			"그 칸을 비우면 이 증분 이전 값과 같다. INSERT … SELECT 는 바꾼 행 수(changes())를 미리 센 수와 함께 적는 대조 행 " +
			"하나다(SQLite). DROP TABLE 은 채울 소유자 · 셈 · 대조를 담은 TEMP 표 셋을 같은 트랜잭션 끝에서 지우는 것뿐이고 영구 표는 하나도 " +
			"안 지운다. 판올림 전 백업도 뜨고 `fd migrate --rollback` 이 되돌린다. 근거 전문은 022 머리말에 있다.",
	},
}

// neverExempt 는 예외로도 못 여는 조작이다. 데이터가 아니라 **구조**가 사라지는 것들이다.
//
// ★ 이 목록이 필요한 이유는 실측이다. 이 파일의 옛 주석은 "영구 표가 사라지는 쪽은 다른
// 시험이 본다 — TestFreshInstallAndUpgradeProduceTheSameSchema 와 TestDeclaredTablesMatchDesign"
// 이라고 적어 뒀는데, 증분에 `DROP TABLE` 을 넣어 실제로 돌려 보니 **둘 다 통과했다.**
// 전자는 신규 설치와 판올림이 양쪽 다 그 증분을 돌아 스키마가 똑같이 줄기 때문이고,
// 후자는 증분 텍스트의 CREATE TABLE 만 세기 때문이다. 즉 그 안전망은 없었다.
// 없는 안전망을 믿는 대신 여기서 막는다.
//
// ★ **opDropTable 은 2026-08-23 에 이 목록에서 빠졌다.** 그것을 막던 진짜 근거는 조작의
// 이름이 아니라 **그 조작이 도는 자리**였다 — 적용이 store.Open() 안에 있었고 그것이
// `fd serve` 기동 경로라, 나쁜 DROP 은 "서버가 안 뜬다"로 나타나고 고칠 수단도 같은
// 바이너리를 다시 띄우는 것뿐이었다(설계 §7 이 크래시루프라 부른 모양).
//
// 이 회차에 §7 처방 ⒜ 가 이행되면서 그 전제가 사라졌다: store.Open 은 **어떤 적용도 하지
// 않고**, 적용은 `fd migrate` 안에서만 일어나며 실패는 그 한 명령 안에서 끝난다. 그리고
// `fd migrate --rollback` 이 판올림 전 백업으로 되돌린다. 구조가 사라지는 조작이 위험한 것은
// 되돌릴 수 없어서인데, 이제 되돌리는 명령이 있다.
//
// ★ **그 전제는 이 파일이 지킨다** — TestMigrationApplyIsSeparatedFromStartup.
// 누가 적용을 store.Open 으로 되돌리면 그 시험이 빨개지고, 그것이 곧 여기서 opDropTable 을
// 뺀 근거가 무너졌다는 통지다. 근거가 주석에만 있으면 아무도 그 순간을 안 본다 —
// 이 파일이 이미 한 번 그 방식으로 틀렸다(위 문단의 "다른 시험이 본다").
//
// ★ opDropColumn·opRename 은 **그대로 남는다.** 이 회차가 산 근거는 "되돌릴 수 있다" 하나이고,
// 그것을 실제로 보인 것은 표 하나뿐이다. 목록은 근거가 선 만큼만 준다.
var neverExempt = []op{opDropColumn, opRename}

// exemptReason 은 증분 to 가 조작 o 를 써도 되는지와 그 사유를 낸다. 순수 함수다.
//
// ★ 표를 인자로 받는다. 전역을 직접 읽으면 이 판정을 시험할 때 전역을 바꿔치기해야 하고,
// 그렇게 얽힌 시험은 실행 순서에 따라 빨개진다.
func exemptReason(table map[int]exemption, to int, st opSite) (why string, ok bool) {
	if slices.Contains(neverExempt, st.op) {
		return "", false
	}
	ex, found := table[to]
	if !found || strings.TrimSpace(ex.why) == "" || !slices.Contains(ex.ops, st.op) {
		return "", false
	}
	if targets, narrowed := ex.only[st.op]; narrowed && (st.target == "" || !slices.Contains(targets, st.target)) {
		return "", false
	}
	return ex.why, true
}

// unexcused 는 판 to 의 증분 글 sql 에서 예외(destructiveExempt)로 못 지나가는 파괴적 조작 자리다.
func unexcused(to int, sql string) []opSite {
	var out []opSite
	for _, st := range destructiveSites(sql) {
		if _, ok := exemptReason(destructiveExempt, to, st); !ok {
			out = append(out, st)
		}
	}
	return out
}

// guardedMigrations 는 이 가드가 훑는 증분 전부다: SQLite 증분(migrations)과 Postgres 증분(pg.Steps - 기준선 위). 같은 판 번호는
// 같은 뜻이라 예외 표 하나를 함께 쓴다. 기준선(pg/001_baseline.sql)은 SQLite 판 18 을 접은 빈 DB 의 정의라 훑지 않는다.
func guardedMigrations() []Migration {
	out := slices.Clone(migrations)
	for _, st := range pg.Steps {
		out = append(out, Migration{To: st.To, Name: "pg/" + st.Name, SQL: st.SQL})
	}
	return out
}

// stripSQLComments 는 `--` 줄 주석과 `/* */` 블록 주석을 걷어낸다. 순수 함수다.
func stripSQLComments(sql string) string {
	var b strings.Builder
	b.Grow(len(sql))
	for i := 0; i < len(sql); {
		switch {
		case strings.HasPrefix(sql[i:], "--"):
			j := strings.IndexByte(sql[i:], '\n')
			if j < 0 {
				return b.String()
			}
			b.WriteByte('\n') // 줄바꿈은 남긴다 — 낱말이 붙어 버리면 없던 구문이 생긴다
			i += j + 1
		case strings.HasPrefix(sql[i:], "/*"):
			j := strings.Index(sql[i+2:], "*/")
			if j < 0 {
				return b.String()
			}
			b.WriteByte(' ')
			i += 2 + j + 2
		default:
			b.WriteByte(sql[i])
			i++
		}
	}
	return b.String()
}

// ─────────────────────────────────────────────────────────────────────────────

// ★ 이 시험과 아래 TestNeverExemptOpsAreActuallyDetected 가 왜 둘 다 필요한가:
// **op 와 정규식의 대응이 어긋나면 예외가 엉뚱한 조작을 면제한다.** len(got)>0 만 보면
// checks 표에서 복붙 실수로 {opDeleteFrom, `\bDROP\s+TABLE\b`} 가 돼도 "파괴적이다"는
// 여전히 참이라 이 시험이 안 잡는다 — 그러면 증분 5 안의 DROP TABLE 이 opDeleteFrom 으로
// 보고돼 destructiveExempt[5] 에 면제되고, neverExempt 가 막아야 할 DROP TABLE 이 조용히
// 빠져나간다. want=true 케이스는 그래서 **찾은 op 집합**까지 wantOps 로 대조한다.
func TestDestructiveOpsNamesWhatItFound(t *testing.T) {
	cases := []struct {
		name    string
		sql     string
		want    bool
		wantOps []op // want=true 일 때만 채운다. 순서 무관 집합 비교(sameOpSet)다.
	}{
		// ── 가산 — 걸리면 안 된다 ────────────────────────────────────────────
		{"표 생성", "CREATE TABLE t (a TEXT);", false, nil},
		{"인덱스 생성", "CREATE INDEX t_by_a ON t(a);", false, nil},
		{"컬럼 추가", "ALTER TABLE t ADD COLUMN b TEXT;", false, nil},
		{"트리거 생성", "CREATE TRIGGER g BEFORE DELETE ON t BEGIN SELECT 1; END;", false, nil},
		{"씨앗 삽입", "INSERT INTO t (a) VALUES ('x');", false, nil},
		{"인덱스 삭제는 파괴가 아니다", "DROP INDEX t_by_a;", false, nil},

		// ★ 헛걸림 회귀 — 이 스키마의 외래 키가 실제로 쓰는 구문이다.
		//   낱말 UPDATE 로 찾으면 제약을 적은 증분이 전부 데이터 이행으로 걸린다.
		{"ON UPDATE NO ACTION 은 이행이 아니다",
			"CREATE TABLE c (p TEXT REFERENCES t(a) ON UPDATE NO ACTION ON DELETE CASCADE);", false, nil},

		// ★ 주석 안의 낱말로 걸리면 안 된다 — 설명이 길수록 잘 걸리는 거꾸로 된 시험이 된다.
		{"줄 주석 속 낱말", "-- 옛 판은 DROP TABLE 을 썼다. 지금은 안 쓴다.\nCREATE TABLE t (a TEXT);", false, nil},
		{"블록 주석 속 낱말", "/* DELETE FROM t 를 하지 않는 이유 */ CREATE TABLE t (a TEXT);", false, nil},

		// ── 파괴적 — 반드시 걸려야 하고, **그 op 로** 걸려야 한다 ──────────────
		{"표 삭제", "DROP TABLE t;", true, []op{opDropTable}},
		{"컬럼 삭제", "ALTER TABLE t DROP COLUMN b;", true, []op{opDropColumn}},
		{"표 개명", "ALTER TABLE t RENAME TO t_old;", true, []op{opRename}},
		{"컬럼 개명", "ALTER TABLE t RENAME COLUMN a TO z;", true, []op{opRename}},
		{"행 삭제", "DELETE FROM t WHERE a = 'x';", true, []op{opDeleteFrom}},
		{"데이터 이행(UPDATE)", "UPDATE t SET a = 'y';", true, []op{opUpdateSet}},
		{"데이터 이행(INSERT SELECT)", "INSERT INTO t2 (a) SELECT a FROM t;", true, []op{opInsertSelect}},
		// ★ 이 SQL 은 opDropTable · opRename · opInsertSelect 셋을 동시에 건다. 아래
		// wantOps 는 checks 표 순서(destructiveOps 가 append 하는 순서)와 우연히 같지만,
		// 대조는 sameOpSet 으로 **순서 무관 집합**으로 한다 — 그 우연에 기대지 않는다.
		{"표 재작성 관용구", "CREATE TABLE t_new (a INTEGER);\nINSERT INTO t_new SELECT a FROM t;\nDROP TABLE t;\nALTER TABLE t_new RENAME TO t;",
			true, []op{opDropTable, opRename, opInsertSelect}},
	}

	for _, c := range cases {
		got := destructiveOps(c.sql)
		if (len(got) > 0) != c.want {
			t.Errorf("%s: 파괴적=%v 여야 하는데 %v 다 (찾은 것: %v)\nSQL: %s",
				c.name, c.want, len(got) > 0, got, c.sql)
			continue
		}
		if c.want && !sameOpSet(got, c.wantOps) {
			t.Errorf("%s: 찾은 op 가 %v 여야 하는데 %v 다 — op↔정규식 대응이 어긋났을 수 있다\nSQL: %s",
				c.name, c.wantOps, got, c.sql)
		}
	}
}

// sameOpSet 은 두 op 슬라이스가 **순서 무관하게** 같은 다중집합인지 본다.
func sameOpSet(a, b []op) bool {
	if len(a) != len(b) {
		return false
	}
	count := map[op]int{}
	for _, o := range a {
		count[o]++
	}
	for _, o := range b {
		count[o]--
	}
	for _, n := range count {
		if n != 0 {
			return false
		}
	}
	return true
}

// TestBundledMigrationsAreAdditive 는 **지금 번들된 증분이 전부 순수 가산인지**를 단정한다.
//
// 이 시험이 빨개지는 것은 결함이 아니라 **판단의 만료 통지**다. 설계 §7 과 store.go 의
// 마이그레이션 절이 "증분이 파괴적이 되는 순간 적용을 기동에서 분리한다"고 적어 뒀고,
// 여기가 그 순간을 알아채는 유일한 자리다.
func TestBundledMigrationsAreAdditive(t *testing.T) {
	// ── 대조가 성립했는지 먼저 단정한다 ─────────────────────────────────────
	// 증분 목록이 비면 이 시험은 아무것도 안 보면서 통과한다.
	if len(migrations) == 0 {
		t.Fatal("전제가 깨졌다 — 번들된 증분이 0건이다. 볼 것이 없으면 지킬 것도 없다")
	}

	if len(pg.Steps) == 0 {
		t.Fatal("전제가 깨졌다 — Postgres 증분(pg.Steps)이 0건이다")
	}
	for _, m := range guardedMigrations() {
		if strings.TrimSpace(m.SQL) == "" {
			t.Fatalf("전제가 깨졌다 — 증분 %d(%s) 의 SQL 이 비었다(//go:embed 확인)", m.To, m.Name)
		}
		// 예외에 오른 조작은 사유와 함께 통과시킨다. 나머지는 그대로 만료 통지다.
		unexcused := unexcused(m.To, m.SQL)
		if len(unexcused) > 0 {
			t.Errorf("증분 %d(%s) 에 예외 없는 파괴적 조작이 있다: %s\n\n"+
				"이것은 시험의 결함이 아니라 **판단의 만료 통지**다.\n"+
				"설계 §7 과 store.go 의 마이그레이션 절은 적용을 fd serve 기동 경로(store.Open)\n"+
				"안에 남겨 두기로 했고, 그 근거는 \"증분이 순수 가산이라 실질 위험이 낮다\"\n"+
				"였다. 파괴적 증분이 들어온 지금 그 근거가 사라졌다.\n\n"+
				"둘 중 하나를 하고 그 근거를 §7 과 store.go 주석에 함께 적어라:\n"+
				"  (a) 적용을 기동에서 분리한다 — fd migrate [--to N] / fd migrate --rollback.\n"+
				"      §7 이 이 순간을 위해 미리 이름 붙여 둔 처방이고, 2026-08-23 에 지어졌다.\n"+
				"  (b) 이 증분이 왜 되돌릴 수 있는지를 destructiveExempt 에 **사유와 함께** 올린다.\n"+
				"      사유가 비면 예외로 안 쳐 준다. neverExempt 에 오른 조작은 (b) 로도 못 연다.\n\n"+
				"어느 쪽이든 **문서와 코드를 갈린 채로 두지 마라.**",
				m.To, m.Name, siteLabels(unexcused))
		}
	}
}

// 예외 기제 자체를 시험한다.
//
// ★ 이 시험이 없으면 기제의 분기가 **한 번도 안 돈다.** 지금 예외에 오른 증분은 하나뿐이고
// 그 하나는 금지 목록에 안 걸리므로, 거절 경로는 시험이 직접 돌지 않으면 영영 안 돈다 —
// 그러면 "막는다고 적혀 있는데 실은 안 막는" 상태가 조용히 생긴다.
//
// ★ 표를 **인자로 받는다.** 전역 destructiveExempt 를 시험이 바꿔치기하면 그 시험은
// 다른 시험과 순서로 얽히고, 얽힌 시험은 언젠가 이유 없이 빨개진다.
func TestExemptionMechanism(t *testing.T) {
	ok5 := map[int]exemption{5: {ops: []op{opDeleteFrom}, why: "되돌릴 수 있고 읽는 쪽이 이미 배제한 행이다"}}

	cases := []struct {
		name   string
		table  map[int]exemption
		to     int
		o      op
		wantOK bool
	}{
		{"등록된 조작은 통과한다", ok5, 5, opDeleteFrom, true},
		{"등록 안 된 조작은 못 지나간다", ok5, 5, opUpdateSet, false},
		{"다른 증분으로 새지 않는다", ok5, 6, opDeleteFrom, false},
		{"표에 없는 증분은 예외가 없다", map[int]exemption{}, 5, opDeleteFrom, false},

		// ★ 사유가 없으면 예외가 아니다. 예외를 여는 값은 "허용 목록에 있다" 가 아니라
		//   "왜 안전한지가 적혀 있다" 다 — 근거 없는 예외는 다음 사람이 판정할 수 없다.
		{"사유가 비면 예외가 아니다",
			map[int]exemption{5: {ops: []op{opDeleteFrom}, why: ""}}, 5, opDeleteFrom, false},
		{"사유가 공백뿐이어도 예외가 아니다",
			map[int]exemption{5: {ops: []op{opDeleteFrom}, why: "   \n\t"}}, 5, opDeleteFrom, false},

		// ★ DROP TABLE 은 2026-08-23 에 **열렸다.** neverExempt 에서 빠졌으므로 사유가 있으면
		//   통과한다 — 그 근거는 적용이 기동에서 분리됐다는 것이고,
		//   TestMigrationApplyIsSeparatedFromStartup 이 그 전제를 지킨다.
		{"DROP TABLE 은 사유가 있으면 통과한다",
			map[int]exemption{5: {ops: []op{opDropTable}, why: "사유는 있다"}}, 5, opDropTable, true},
		{"DROP TABLE 도 사유가 없으면 거절한다",
			map[int]exemption{5: {ops: []op{opDropTable}, why: "   "}}, 5, opDropTable, false},

		// ★ 예외로도 못 여는 것들. 데이터가 아니라 **구조**가 사라지는 조작이다.
		{"DROP COLUMN 은 예외에 올려도 거절한다",
			map[int]exemption{5: {ops: []op{opDropColumn}, why: "사유는 있다"}}, 5, opDropColumn, false},
		{"RENAME 은 예외에 올려도 거절한다",
			map[int]exemption{5: {ops: []op{opRename}, why: "사유는 있다"}}, 5, opRename, false},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			why, ok := exemptReason(c.table, c.to, opSite{op: c.o, target: "t"})
			if ok != c.wantOK {
				t.Fatalf("예외 판정이 %v 여야 하는데 %v 다 (증분 %d, 조작 %s, 사유 %q)",
					c.wantOK, ok, c.to, c.o, why)
			}
			if ok && strings.TrimSpace(why) == "" {
				t.Fatalf("통과시키면서 사유가 비었다 — 사유 없는 예외는 이 기제가 막으라고 있는 바로 그것이다 (증분 %d, 조작 %s)",
					c.to, c.o)
			}
			if !ok && why != "" {
				t.Fatalf("거절하면서 사유를 냈다 %q — 거절의 사유를 통과의 사유 자리로 흘리면 호출부가 둘을 못 가른다", why)
			}
		})
	}
}

// 대상으로 좁힌 예외(exemption.only)는 적힌 대상의 그 조작만 연다: 다른 표 · 칸, 대상을 못 읽은 자리는 막고, 좁히지 않은 조작은
// 그 증분 어디서든 연다.
func TestNarrowExemption(t *testing.T) {
	narrow := map[int]exemption{5: {ops: []op{opDropTable, opDeleteFrom},
		only: map[op][]string{opDropTable: {"temp.x"}}, why: "임시 표만 지운다"}}
	for _, c := range []struct {
		st     opSite
		wantOK bool
	}{
		{opSite{opDropTable, "temp.x"}, true},
		{opSite{opDropTable, "item"}, false},
		{opSite{opDropTable, ""}, false},
		{opSite{opDeleteFrom, "item"}, true},
		{opSite{opUpdateSet, "item.title"}, false},
	} {
		if _, ok := exemptReason(narrow, 5, c.st); ok != c.wantOK {
			t.Errorf("%s: 예외 %v, 기대 %v", c.st, ok, c.wantOK)
		}
	}
}

// 자리 읽기: DROP TABLE · INSERT 의 표, UPDATE 의 SET 칸마다 「표.칸」(식 안의 쉼표 · 괄호 · 글 상수는 칸을 안 가른다), INSERT …
// SELECT 는 그 문장 안의 SELECT 만, 글 상수 안의 낱말 · `;` 는 조작이 아니다. UPDATE 는 별칭(`AS m` · `m`) · ONLY · `OR IGNORE` 를
// 건너 표를 읽고, 한정 이름은 적힌 그대로다. 꼴을 모르는 UPDATE(`DO UPDATE SET`)는 빈 대상이다. 문장이 아닌 UPDATE(트리거 사건 ·
// 외래 키 동작 · 행 잠금 · 권한)는 조작이 아니다.
func TestDestructiveSitesReadTheTarget(t *testing.T) {
	got := destructiveSites(`DROP TABLE temp.attribution_count; DROP TABLE IF EXISTS item;
		UPDATE judgment SET author = 'owner', via = CASE WHEN substr(coalesce(title, ''), 1, 9) = '[x;y]' THEN 'web' ELSE 'cli' END
		WHERE author IS NULL;
		UPDATE item SET (a, b) = (1, 2);
		INSERT INTO t(a) VALUES ('x'); SELECT 1;
		INSERT INTO c(a, n) VALUES ('m', (SELECT count(*) FROM m));
		UPDATE machine SET name = 'DELETE FROM project' RETURNING id;
		UPDATE machine AS m SET hostname = 'x'; UPDATE machine m SET hostname = 'x', name = 'y';
		UPDATE public.machine SET account_id = 'x'; UPDATE ONLY machine SET name = 'x'; UPDATE OR IGNORE item SET title = 'x';
		INSERT INTO machine(id) VALUES ('x') ON CONFLICT (id) DO UPDATE SET hostname = 'y';
		CREATE TRIGGER t1 BEFORE UPDATE ON judgment BEGIN SELECT 1; END;
		CREATE TRIGGER t2 AFTER UPDATE OF project ON item_revision BEGIN SELECT 1; END;
		CREATE TRIGGER t3 INSTEAD OF UPDATE ON v BEGIN SELECT 1; END;
		CREATE TABLE f(a TEXT REFERENCES g(id) ON UPDATE CASCADE);
		SELECT 1 FROM item FOR UPDATE; SELECT 1 FROM item FOR NO KEY UPDATE;
		GRANT SELECT, INSERT, UPDATE, DELETE ON account TO fd_app; REVOKE UPDATE ON schema_version FROM fd_app;`)
	want := []opSite{{opDropTable, "temp.attribution_count"}, {opDropTable, "item"},
		{opUpdateSet, "judgment.author"}, {opUpdateSet, "judgment.via"}, {opUpdateSet, ""}, {opUpdateSet, "machine.name"},
		{opUpdateSet, "machine.hostname"}, {opUpdateSet, "machine.hostname"}, {opUpdateSet, "machine.name"},
		{opUpdateSet, "public.machine.account_id"}, {opUpdateSet, "machine.name"}, {opUpdateSet, "item.title"},
		{opUpdateSet, ""},
		{opInsertSelect, "c"}}
	if !slices.Equal(got, want) {
		t.Fatalf("자리\n  %v\n기대\n  %v", got, want)
	}
}

// 증분 020 의 좁은 예외는 그 증분이 실제로 쓰는 자리만 연다. 같은 글에 영구 표 지우기나 기존 칸 고치기를 덧붙이면 두 엔진 모두
// 막힌다 - 예외가 「020 의 DROP TABLE · UPDATE 전부」였을 때는 지나갔다. 별칭을 단 UPDATE(`UPDATE machine AS m SET …`)는 예전에
// 자리 읽기에서 빠져 막히지 않았다. 한정 이름 · 꼴을 모르는 UPDATE 는 예외에 안 맞아 막힌다.
func TestMigration020ExemptionIsNarrow(t *testing.T) {
	for _, m := range guardedMigrations() {
		if m.To != 20 {
			continue
		}
		if got := unexcused(m.To, m.SQL); len(got) != 0 {
			t.Fatalf("%s 의 자리가 예외 밖이다: %s", m.Name, siteLabels(got))
		}
		for _, extra := range []struct {
			sql  string
			want opSite
		}{
			{"DROP TABLE item;", opSite{opDropTable, "item"}},
			{"UPDATE judgment SET body = 'x';", opSite{opUpdateSet, "judgment.body"}},
			{"UPDATE machine SET hostname = 'x';", opSite{opUpdateSet, "machine.hostname"}},
			{"UPDATE machine AS m SET hostname = 'x';", opSite{opUpdateSet, "machine.hostname"}},
			{"UPDATE machine m SET hostname = 'x';", opSite{opUpdateSet, "machine.hostname"}},
			{"UPDATE public.machine SET account_id = 'x';", opSite{opUpdateSet, "public.machine.account_id"}},
			{"INSERT INTO machine(id) VALUES ('x') ON CONFLICT (id) DO UPDATE SET hostname = 'y';", opSite{opUpdateSet, ""}},
			{"INSERT INTO project(id) SELECT id FROM item;", opSite{opInsertSelect, "project"}},
		} {
			if got := unexcused(m.To, m.SQL+"\n"+extra.sql); !slices.Equal(got, []opSite{extra.want}) {
				t.Errorf("%s + %q: 예외 밖 자리 %v, 기대 %v", m.Name, extra.sql, got, extra.want)
			}
		}
	}
}

// neverExempt 에 오른 것이 destructiveOps 가 **그 op 로** 실제로 찾는 조작인지 확인한다.
//
// ★ 이 대조가 없으면 금지 목록이 **없는 조작을 금지**할 수 있다. 그러면 목록은 있는데
// 아무것도 안 막고, 그 사실은 아무 데도 안 보인다.
//
// ★ len(found)==0 만 보던 전판은 이 구멍을 못 잡았다. checks 표에서 opDropTable 에
// `\bDELETE\s+FROM\b` 같은 엉뚱한 정규식이 결합돼도, 그 SQL 이 다른 이유로 뭔가는
// 찾히면(예: 같은 문장에 RENAME 이 섞이면) len(found)>0 이라 통과한다 — **금지하려는 그
// op 자체**가 걸렸는지는 안 본 것이다. 그래서 slices.Contains(found, banned) 로
// 대상 op 가 정확히 그 자리에 있는지를 본다(TestDestructiveOpsNamesWhatItFound 의
// wantOps 대조와 같은 이유 — op 와 정규식의 대응이 어긋나면 예외가 엉뚱한 조작을 면제한다).
func TestNeverExemptOpsAreActuallyDetected(t *testing.T) {
	samples := map[op]string{
		opDropTable:  "DROP TABLE t;",
		opDropColumn: "ALTER TABLE t DROP COLUMN b;",
		opRename:     "ALTER TABLE t RENAME TO t_old;",
	}
	for _, banned := range neverExempt {
		sql, has := samples[banned]
		if !has {
			t.Fatalf("금지 목록의 %s 에 대응하는 표본이 이 시험에 없다 — 목록을 늘렸으면 표본도 늘려라", banned)
		}
		found := destructiveOps(sql)
		if !slices.Contains(found, banned) {
			t.Fatalf("금지 목록에 %s 가 있는데 destructiveOps 가 %q 에서 **그 조작으로는** 못 찾는다"+
				"(찾은 것: %v) — op↔정규식 대응이 어긋나 금지 목록이 없는 조작을 막고 있을 수 있다",
				banned, sql, found)
		}
	}
}

// TestMigrationApplyIsSeparatedFromStartup 은 neverExempt 에서 opDropTable 을 뺀 **근거**를 지킨다.
//
// ★ 이 시험이 여기 있는 이유. 같은 사실을 open_refuses_migration_test.go 도 보지만, 그 파일은
// "Open 의 행동"을 시험하는 자리이고 여기는 **"예외 목록의 근거"** 를 시험하는 자리다. 근거와
// 그 근거가 여는 문이 다른 파일에 있으면, 근거가 무너질 때 무엇이 함께 무너지는지가 안 보인다.
// 이 파일의 옛 주석이 정확히 그 방식으로 틀렸다 — "다른 시험이 본다"고 적어 뒀는데 안 봤다.
//
// 빨개졌다면 고칠 것은 이 시험이 아니다. 적용이 기동 경로로 돌아간 것이고, 그러면
// destructiveExempt[11] 의 DROP TABLE 예외가 근거를 잃는다.
func TestMigrationApplyIsSeparatedFromStartup(t *testing.T) {
	log := testLogger()

	// ① 빈 자리에 DB 를 만들지 않는다.
	fresh := filepath.Join(t.TempDir(), "fd.db")
	if s, err := OpenWithLogger(fresh, log); err == nil {
		s.Close()
		t.Error("Open 이 빈 자리에 DB 를 만들었다 — 신규 설치 경로가 기동 안에 있다. " +
			"neverExempt 에서 opDropTable 을 뺀 근거가 무너진다")
	}

	// ② 판올림이 필요한 DB 를 적용하지 않는다.
	//    ★ 여기가 진짜 축이다. ①만 보면 "빈 파일을 안 만든다"까지만 지켜지고,
	//      기존 DB 에 증분을 얹는 경로는 그대로 열어 둔 채로도 초록이 된다.
	//
	//    ★ **진짜 1판 DB 를 만든다.** 앞선 판은 최신까지 올린 뒤 schema_version 만 지웠는데,
	//      그러면 객체는 최신 모양인 채 버전만 1이라 판정이 MigrateUpgrade 가 아니라
	//      MigrateReject(재적용 거절)로 빠진다 — 적용을 기동에 되돌리는 변이를 심어도
	//      **다른 이유로** 거절돼서 이 시험이 초록이었다(2026-08-23 변이로 확인).
	//      그 함정을 피하는 수단이 이 회차에 생긴 --to 다.
	old := filepath.Join(t.TempDir(), "old.db")
	mustMigrateTo(t, old, BaseSchemaVersion)

	// ── 대조가 성립했는지 먼저 단정한다 ──
	// 이 DB 의 판정이 정말 "증분을 얹어야 한다"여야 아래 단정이 무언가를 지킨다.
	hasTable, dbVersion, objects, perr := func() (bool, int, int, error) {
		raw, err := sql.Open("sqlite", dsn(old))
		if err != nil {
			return false, 0, 0, err
		}
		defer raw.Close()
		return readMigrationState(context.Background(), &conn{raw: raw, eng: engineSQLite})
	}()
	if perr != nil {
		t.Fatalf("전제 확인 실패: %v", perr)
	}
	if plan := PlanMigration(hasTable, dbVersion, objects, SchemaVersion); plan.Action != MigrateUpgrade {
		t.Fatalf("전제가 깨졌다 — 이 DB 의 판정이 %q 다(기대 upgrade): %s\n"+
			"이 상태가 아니면 아래 단정은 '적용을 안 한다'가 아니라 다른 거절을 볼 뿐이다",
			plan.Action, plan.Reason)
	}

	if s, err := OpenWithLogger(old, log); err == nil {
		s.Close()
		t.Error("Open 이 판올림이 필요한 DB 를 열었다 — 적용이 기동 경로에 남아 있다. " +
			"neverExempt 에서 opDropTable 을 뺀 근거가 무너진다")
	}
}
