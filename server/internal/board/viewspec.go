package board

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"
)

// 저장된 보기(스펙 「보기」 4.14.3 의 4)의 꼴이다: 보기 하나 = 이름 · 종류 · 거르기 · 묶기 둘 · 열 목록 · 정렬. 이름 · 종류는 원장 칸이고, 나머지는
// spec(정규 JSON) 하나다. 순수 함수다 - 서비스(ReviseView)가 쓰기 전에 이것으로 재고, 원장에는 ParseViewSpec 이 다시 지은 정규 바이트만 남긴다.
//
// ★ 키 표는 닫혀 있다(ViewKinds · ViewGroupKeys · ViewColumnKeys). 모르는 칸 · 키는 거절한다 - 거르기와 같은 까닭(저장된 보기가 철자 하나로
//   조용히 다른 것을 보이지 않게). 표 · 타임라인 화면(뒤 카드)이 이 표를 그린다.

// 보기 종류다.
const (
	ViewKanban   = "kanban"
	ViewTable    = "table"
	ViewTimeline = "timeline"
)

// ViewKinds 는 보기 종류 전부다.
var ViewKinds = []string{ViewKanban, ViewTable, ViewTimeline}

// ViewGroupKeys 는 묶기 키다(두 단계까지). 갈래(branch)는 거르기의 branch 와 같은 뜻이다.
var ViewGroupKeys = []string{"column", "branch", "assignee", "author", "worker", "machine", "parent", "label"}

// ViewColumnKeys 는 표의 열 · 정렬 키다(스펙 4.14.3 의 1). git_branch 는 작업 중 세션의 git 브랜치, branch 는 갈래다.
var ViewColumnKeys = []string{"title", "column", "assignee", "author", "worker", "machine", "git_branch", "age", "branch", "parent",
	"after", "last_judgment", "updated_at"}

// 보기 한도다.
const (
	ViewNameRunesMax = 80
	ViewSpecBytesMax = 8192
	ViewGroupMax     = 2
)

// CodeBadView 는 보기 꼴 거절의 코드다(400). 거르기 꼴 거절은 FilterError 의 코드 그대로다.
const CodeBadView = "bad_view"

// ViewSpecError 는 보기 꼴 거절이다(400 bad_view - 원장을 읽기 전).
type ViewSpecError struct{ Reason string }

func (e *ViewSpecError) Error() string { return "보기 거절: " + e.Reason }

// ViewSort 는 정렬 하나다.
type ViewSort struct {
	Key  string `json:"key"`
	Desc bool   `json:"desc"`
}

// ViewSpec 은 보기 spec 이다. 빈 칸은 빈 목록 · null 이다(JSON 이 늘 같은 꼴).
type ViewSpec struct {
	Filter  Filter    `json:"filter"`
	Group   []string  `json:"group"`
	Columns []string  `json:"columns"`
	Sort    *ViewSort `json:"sort"`
}

// viewSpecWire 는 해석 꼴이다 - filter 는 거르기 해석(ParseFilterJSON)에 원문 그대로 넘긴다.
type viewSpecWire struct {
	Filter  json.RawMessage `json:"filter"`
	Group   []string        `json:"group"`
	Columns []string        `json:"columns"`
	Sort    *ViewSort       `json:"sort"`
}

// ParseViewSpec 은 보기 spec 원문을 재고 정규 바이트(원장에 남길 것)와 함께 낸다. 거절은 *ViewSpecError 나 *FilterError 다.
//
// ★ 상한(ViewSpecBytesMax)은 두 번 잰다: 원문(해석할 바이트의 한도)과 정규 바이트(원장에 남길 바이트). json.Marshal 은 `&` · `<` · `>` 를
// 여섯 바이트(\u0026)로 쓰므로 원문 안의 spec 도 정규 바이트로는 넘을 수 있다 - 그 spec 을 받으면 다시 읽을 때(viewRow) 원문 상한에 걸려
// 방금 저장한 보기가 「못 읽음」이 된다. 저장을 허용한 spec 은 정규 바이트가 상한 안이라 반드시 다시 읽힌다(같은 바이트 → 같은 정규 바이트).
//
// ★ spec 이 없다(빈 글 · JSON null)는 한 뜻이다 - 거르기가 없어도 {} 를 보낸다. 뒤에 다른 값이 붙으면(닫는 괄호 하나라도) 거절이다.
func ParseViewSpec(raw []byte) (ViewSpec, []byte, error) {
	if len(raw) > ViewSpecBytesMax {
		return ViewSpec{}, nil, &ViewSpecError{Reason: fmt.Sprintf("spec 이 %d 바이트를 넘는다", ViewSpecBytesMax)}
	}
	if !ViewSpecGiven(raw) {
		return ViewSpec{}, nil, &ViewSpecError{Reason: "spec 이 없다 - 거르기가 없어도 {} 를 보내라"}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var w viewSpecWire
	if err := dec.Decode(&w); err != nil {
		return ViewSpec{}, nil, &ViewSpecError{Reason: "spec 을 못 읽었다(모르는 칸이거나 꼴이 다르다 - 칸은 filter · group · columns · sort): " +
			ClipRunes(err.Error(), 120)}
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return ViewSpec{}, nil, &ViewSpecError{Reason: "spec 뒤에 다른 값이 붙었다(JSON 객체 하나만 보낸다)"}
	}
	f, err := ParseFilterJSON(w.Filter)
	if err != nil {
		return ViewSpec{}, nil, err
	}
	s := ViewSpec{Filter: f, Group: nonNil(w.Group), Columns: nonNil(w.Columns), Sort: w.Sort}
	if err := closedList("group", s.Group, ViewGroupKeys, ViewGroupMax); err != nil {
		return ViewSpec{}, nil, err
	}
	if err := closedList("columns", s.Columns, ViewColumnKeys, len(ViewColumnKeys)); err != nil {
		return ViewSpec{}, nil, err
	}
	if s.Sort != nil && !slices.Contains(ViewColumnKeys, s.Sort.Key) {
		return ViewSpec{}, nil, &ViewSpecError{Reason: "정렬 키는 " + strings.Join(ViewColumnKeys, " · ") + " 중 하나다"}
	}
	canon, err := json.Marshal(s)
	if err != nil {
		return ViewSpec{}, nil, fmt.Errorf("보기 spec 직렬화 실패: %w", err)
	}
	if len(canon) > ViewSpecBytesMax {
		return ViewSpec{}, nil, &ViewSpecError{Reason: fmt.Sprintf("정규 spec 이 %d 바이트로 %d 바이트를 넘는다(& < > 는 여섯 바이트로 적힌다) - 거르기 값을 줄여라",
			len(canon), ViewSpecBytesMax)}
	}
	return s, canon, nil
}

// ViewSpecGiven 은 spec 원문 raw 가 무엇이든 보냈는가다 - 빈 글 · 공백뿐 · JSON null 은 「안 보냄」 하나다(만들기 · 고치기는 거절, 지우기는 받음).
func ViewSpecGiven(raw []byte) bool {
	t := bytes.TrimSpace(raw)
	return len(t) > 0 && !bytes.Equal(t, []byte("null"))
}

// closedList 는 목록 vals 가 닫힌 표 keys 안의 겹치지 않는 값 max 개 이하인가다.
func closedList(name string, vals, keys []string, max int) error {
	if len(vals) > max {
		return &ViewSpecError{Reason: fmt.Sprintf("%s 는 %d개까지다", name, max)}
	}
	for i, v := range vals {
		if !slices.Contains(keys, v) {
			return &ViewSpecError{Reason: fmt.Sprintf("%s 의 %q 를 모른다 - 받는 값: %s", name, ClipRunes(v, 40), strings.Join(keys, " · "))}
		}
		if slices.Contains(vals[:i], v) {
			return &ViewSpecError{Reason: fmt.Sprintf("%s 에 %q 가 두 번 있다", name, v)}
		}
	}
	return nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// CheckViewName 은 보기 이름의 꼴이다: 1..ViewNameRunesMax 룬, 앞뒤 공백 · 제어 문자 없이(다듬지 않는다 - 보낸 글 그대로 남긴다).
func CheckViewName(name string) error {
	switch {
	case name == "":
		return &ViewSpecError{Reason: "이름이 비었다"}
	case !utf8.ValidString(name) || hasControl(name):
		return &ViewSpecError{Reason: "이름에 제어 문자나 깨진 UTF-8 이 있다"}
	case strings.TrimSpace(name) != name:
		return &ViewSpecError{Reason: "이름 앞뒤에 공백이 있다 - 빼고 보내라"}
	case utf8.RuneCountInString(name) > ViewNameRunesMax:
		return &ViewSpecError{Reason: fmt.Sprintf("이름이 %d 룬을 넘는다", ViewNameRunesMax)}
	}
	return nil
}

// CheckViewKind 는 보기 종류의 꼴이다.
func CheckViewKind(kind string) error {
	if !slices.Contains(ViewKinds, kind) {
		return &ViewSpecError{Reason: "종류는 " + strings.Join(ViewKinds, " · ") + " 중 하나다"}
	}
	return nil
}
