package board

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
)

// 서버 보드의 거르기 하나(스펙 「보기」 4.14.2) - 칸반 · 표 · 타임라인 · 대시보드 · 저장된 보기가 이 해석 하나를 쓴다. 순수 함수다.
//
// ★ 키 목록은 고정이다(FilterKeys). 모르는 키는 거절한다(filter_unknown_key) - 저장된 보기나 주소의 키 하나가 철자 · 판이 어긋나
//   조용히 빠지면 「거르기 없음」이나 빈 결과가 거르기처럼 보인다.
// ★ 같은 키의 여러 값은 그중 하나(OR), 다른 키끼리는 모두(AND)다. 빈 Filter 는 거르지 않는다.
// ★ 값은 다듬지 않는다(앞뒤 공백 · 대소문자로만 갈리는 두 값을 같은 것으로 접지 않는다). 낱말(q)만 다르다 - 정체가 아니라 검색이라,
//   읽을 때 붙여 넣은 탭 · 줄바꿈을 공백으로 펴고 앞뒤 공백을 걷어 정규형으로 싣고(normalQ), 맞댈 때 대소문자를 무시하고 값 하나를
//   공백으로 나눈 낱말이 모두 들어야 맞는다(qMatches).
// ★ 특수 값(@ 머리)은 특수 값이 있는 축(계정 assignee · author · worker 와 부모 parent)에만 예약이다. 꼬리표 · 기기 이름은 원장의 원문을 그대로
//   맞댄다(rawValue) - 원장에 `@ops` 꼬리표가 있으면 그것으로 거른다.
// ★ 값이 원장에 있는지는 재지 않는다: 없는 계정 · 정의 · 부모면 맞는 카드가 없는 것이 사실이다. 축을 못 읽어 판정 못 한 것은 「없음」이
//   아니다 - CardFacts.BranchKnown 이 거짓인 카드는 갈래 거르기에 안 들고, 서비스가 그 축을 unresolved 로 낸다.

// 거르기 키다. FilterKeys 가 그 전부이고 순서는 응답 · 문서의 순서다.
const (
	FilterProject  = "project"
	FilterBranch   = "branch"
	FilterColumn   = "column"
	FilterAssignee = "assignee"
	FilterAuthor   = "author"
	FilterWorker   = "worker"
	FilterMachine  = "machine"
	FilterLabel    = "label"
	FilterParent   = "parent"
	FilterFrom     = "from"
	FilterTo       = "to"
	FilterQ        = "q"
	FilterTurn     = "turn"
)

// FilterKeys 는 거르기 키 전부다(고정 목록).
var FilterKeys = []string{FilterProject, FilterBranch, FilterColumn, FilterAssignee, FilterAuthor, FilterWorker, FilterMachine,
	FilterLabel, FilterParent, FilterFrom, FilterTo, FilterQ, FilterTurn}

// filterSingle 은 한 값만 받는 키다(되풀이하면 거절). 보기 spec 의 filter 에서 이 키는 글이고 나머지는 목록이다.
var filterSingle = map[string]bool{FilterProject: true, FilterFrom: true, FilterTo: true, FilterTurn: true}

// FilterSingleKeys 는 한 값만 받는 키다(FilterKeys 순서) - 화면이 거르기 쌍을 보기 spec 의 filter 로 옮길 때 글 · 목록을 가르는 표다
// (projects.json 의 filter_single - 키 표를 화면에 두 벌 두지 않는다).
func FilterSingleKeys() []string {
	var out []string
	for _, k := range FilterKeys {
		if filterSingle[k] {
			out = append(out, k)
		}
	}
	return out
}

// 특수 값이다. 계정 축(assignee · author · worker)은 @me · @none, 부모는 @none · @any, 갈래는 share, 차례는 mine.
const (
	FilterMe            = "@me"   // 보는 사람의 계정
	FilterNone          = "@none" // 칸이 비었다
	FilterAny           = "@any"  // 부모가 있다
	FilterShare         = "share" // 프로젝트 몫(어느 갈래에도 안 붙은 카드)
	FilterMine          = "mine"  // 내 차례(MyTurn 이 빈 글이 아니다)
	filterSpecialPrefix = "@"
)

// 거르기 한도다(서버 한 곳 - 화면 · 저장된 보기가 넘으면 거절). 값 하나의 상한은 키를 가리지 않고 바이트 하나다(낱말도 - 문서와 같은 한 규칙).
const (
	FilterValuesMax = 50  // 키 하나의 값 수
	FilterValueMax  = 200 // 값 하나의 바이트
)

// 거르기 거절의 코드다(400).
const (
	CodeFilterUnknownKey   = "filter_unknown_key"
	CodeBadFilter          = "bad_filter"
	CodeFilterNeedsAccount = "filter_needs_account"
)

// FilterError 는 거르기 거절이다(400 - 원장을 읽기 전). Key 는 걸린 키다.
type FilterError struct {
	Code, Key, Reason string
}

func (e *FilterError) Error() string {
	if e.Key == "" {
		return "거르기 거절: " + e.Reason
	}
	return fmt.Sprintf("거르기 %s 거절: %s", e.Key, e.Reason)
}

// Filter 는 거르기 하나다. JSON 은 저장된 보기 spec 의 filter 꼴이다(빈 칸은 빠진다).
type Filter struct {
	Project  string   `json:"project,omitempty"`
	Branch   []string `json:"branch,omitempty"`
	Column   []string `json:"column,omitempty"`
	Assignee []string `json:"assignee,omitempty"`
	Author   []string `json:"author,omitempty"`
	Worker   []string `json:"worker,omitempty"`
	Machine  []string `json:"machine,omitempty"`
	Label    []string `json:"label,omitempty"`
	Parent   []string `json:"parent,omitempty"`
	From     string   `json:"from,omitempty"`
	To       string   `json:"to,omitempty"`
	Q        []string `json:"q,omitempty"`
	Turn     string   `json:"turn,omitempty"`
}

// slot 은 키 하나의 자리다(여러 값 키는 lst, 한 값 키는 one).
func (f *Filter) slot(key string) (lst *[]string, one *string) {
	switch key {
	case FilterProject:
		return nil, &f.Project
	case FilterBranch:
		return &f.Branch, nil
	case FilterColumn:
		return &f.Column, nil
	case FilterAssignee:
		return &f.Assignee, nil
	case FilterAuthor:
		return &f.Author, nil
	case FilterWorker:
		return &f.Worker, nil
	case FilterMachine:
		return &f.Machine, nil
	case FilterLabel:
		return &f.Label, nil
	case FilterParent:
		return &f.Parent, nil
	case FilterFrom:
		return nil, &f.From
	case FilterTo:
		return nil, &f.To
	case FilterQ:
		return &f.Q, nil
	case FilterTurn:
		return nil, &f.Turn
	}
	return nil, nil
}

// values 는 키 하나의 값들이다(빈 한 값 키는 없음).
func (f Filter) values(key string) []string {
	lst, one := f.slot(key)
	switch {
	case lst != nil:
		return *lst
	case one != nil && *one != "":
		return []string{*one}
	}
	return nil
}

// Empty 는 좌표(project) 말고 거르는 키가 하나도 없는가다.
func (f Filter) Empty() bool {
	for _, k := range FilterKeys {
		if k != FilterProject && len(f.values(k)) > 0 {
			return false
		}
	}
	return true
}

// UsesMe 는 계정 축 어디에 @me 가 있는가다(계정 없는 주체는 이 거르기를 못 푼다 - 서비스의 filter_needs_account).
func (f Filter) UsesMe() bool {
	for _, v := range slices.Concat(f.Assignee, f.Author, f.Worker) {
		if v == FilterMe {
			return true
		}
	}
	return false
}

// Query 는 거르기를 질의 꼴로 되돌린다(FilterKeys 순, 값은 적힌 순) - ParseFilterQuery 의 역이다. 저장된 보기의 주소 · 화면 질의가 이것을 쓴다.
func (f Filter) Query() string {
	var b strings.Builder
	for _, k := range FilterKeys {
		for _, v := range f.values(k) {
			if b.Len() > 0 {
				b.WriteByte('&')
			}
			b.WriteString(url.QueryEscape(k))
			b.WriteByte('=')
			b.WriteString(url.QueryEscape(v))
		}
	}
	return b.String()
}

// ParseFilterQuery 는 질의 q 를 거르기로 읽는다. reserved 는 그 경로가 따로 쓰는 거르기 밖 칸(예: done)이다 - 그 밖의 모르는 키는 거절이다.
// project 는 필수다(좌표). 키는 이름순으로 재서 같은 입력에 같은 거절을 낸다.
func ParseFilterQuery(q url.Values, reserved ...string) (Filter, error) {
	var f Filter
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if slices.Contains(reserved, k) {
			continue
		}
		if err := f.set(k, q[k]); err != nil {
			return Filter{}, err
		}
	}
	if f.Project == "" {
		return Filter{}, &FilterError{Code: CodeBadFilter, Key: FilterProject, Reason: "프로젝트가 없다 - 거르기의 좌표다"}
	}
	return f, f.Validate()
}

// ParseFilterJSON 은 저장된 보기 spec 의 filter(JSON 객체)를 읽는다: 한 값 키는 글, 여러 값 키는 글 배열이다. 모르는 키 · 꼴 밖 값은
// 거절이다. project 는 받지 않는다 - 보기의 프로젝트는 보기 칸이 정한다(좌표를 둘로 두지 않는다).
func ParseFilterJSON(raw json.RawMessage) (Filter, error) {
	var f Filter
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return f, nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return Filter{}, &FilterError{Code: CodeBadFilter, Reason: "filter 가 JSON 객체가 아니다"}
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if k == FilterProject {
			return Filter{}, &FilterError{Code: CodeBadFilter, Key: k, Reason: "저장된 보기의 거르기에는 프로젝트를 두지 않는다 - 보기의 프로젝트가 좌표다"}
		}
		if !slices.Contains(FilterKeys, k) {
			return Filter{}, unknownKey(k)
		}
		var vals []string
		if filterSingle[k] {
			var one string
			if err := json.Unmarshal(m[k], &one); err != nil {
				return Filter{}, &FilterError{Code: CodeBadFilter, Key: k, Reason: "한 값 키는 JSON 글이다"}
			}
			vals = []string{one}
		} else if err := json.Unmarshal(m[k], &vals); err != nil || vals == nil {
			return Filter{}, &FilterError{Code: CodeBadFilter, Key: k, Reason: "여러 값 키는 JSON 글 배열이다"}
		}
		if err := f.set(k, vals); err != nil {
			return Filter{}, err
		}
	}
	return f, f.Validate()
}

func unknownKey(k string) *FilterError {
	return &FilterError{Code: CodeFilterUnknownKey, Key: ClipRunes(k, 64),
		Reason: "모르는 거르기 키다 - 받는 키: " + strings.Join(FilterKeys, " · ")}
}

// set 은 키 k 에 값들을 싣는다(꼴은 Validate 가 잰다). 모르는 키 · 한 값 키의 되풀이 · 빈 값 목록은 거절이다.
func (f *Filter) set(k string, vals []string) error {
	lst, one := f.slot(k)
	switch {
	case lst == nil && one == nil:
		return unknownKey(k)
	case len(vals) == 0:
		return &FilterError{Code: CodeBadFilter, Key: k, Reason: "값이 없다 - 거르지 않으려면 키를 빼라"}
	case one != nil && len(vals) > 1:
		return &FilterError{Code: CodeBadFilter, Key: k, Reason: "한 값만 받는 키를 되풀이했다"}
	case one != nil:
		*one = vals[0]
		if vals[0] == "" {
			return &FilterError{Code: CodeBadFilter, Key: k, Reason: "값이 비었다 - 거르지 않으려면 키를 빼라"}
		}
	case k == FilterQ:
		for _, v := range vals {
			*lst = append(*lst, normalQ(v))
		}
	default:
		*lst = append(*lst, vals...)
	}
	return nil
}

// qMatches 는 낱말 값 q 하나가 카드 글 text(CardText - 이미 소문자)에 맞는가다: q 를 공백으로 나눈 낱말이 **모두** 들어 있어야 한다(순서 ·
// 붙어 있음은 안 따진다). 「a b」 를 이은 부분 문자열로 찾으면 두 낱말이 떨어진 카드를 못 찾는다. 여러 q 값은 그중 하나다(Matches).
func qMatches(text, q string) bool {
	words := strings.Fields(strings.ToLower(normalQ(q)))
	if len(words) == 0 {
		return false // 빈 낱말은 checkValue 가 이미 거절한다 - 여기 오면 맞지 않는 것으로 친다
	}
	for _, w := range words {
		if !strings.Contains(text, w) {
			return false
		}
	}
	return true
}

// normalQ 는 낱말 하나의 정규형이다: 붙여 넣은 탭 · 줄바꿈(\t \n \r)을 공백으로 펴고 앞뒤 공백을 걷는다. 그 밖의 제어 문자는 그대로 두어
// checkValue 가 거절한다. 두 입력(질의 · 보기 spec)이 set 하나를 지나므로 저장된 보기의 낱말도 이 꼴이다(화면 주소 왕복이 같은 값).
func normalQ(v string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '\t' || r == '\n' || r == '\r' {
			return ' '
		}
		return r
	}, v))
}

// filterColumns 는 column 이 받는 값이다.
var filterColumns = []string{ColumnWaiting, ColumnHuman, ColumnRunning, ColumnDone}

// Validate 는 값의 꼴을 잰다(원장은 읽지 않는다). 거절은 *FilterError 다.
func (f Filter) Validate() error {
	if f.Project != "" {
		if err := idValue(FilterProject, f.Project); err != nil {
			return err
		}
	}
	for _, k := range FilterKeys {
		vals := f.values(k)
		if len(vals) > FilterValuesMax {
			return &FilterError{Code: CodeBadFilter, Key: k, Reason: fmt.Sprintf("값이 %d개를 넘는다", FilterValuesMax)}
		}
		seen := map[string]bool{}
		for _, v := range vals {
			if seen[v] {
				return &FilterError{Code: CodeBadFilter, Key: k, Reason: "같은 값을 두 번 댔다"}
			}
			seen[v] = true
			if err := checkValue(k, v); err != nil {
				return err
			}
		}
	}
	from, to, err := f.period()
	if err != nil {
		return err
	}
	if from != nil && to != nil && !from.Before(*to) {
		return &FilterError{Code: CodeBadFilter, Key: FilterTo, Reason: "기간은 [from, to) 다 - to 가 from 보다 늦어야 한다"}
	}
	return nil
}

// checkValue 는 키 k 의 값 v 하나의 꼴이다.
func checkValue(k, v string) error {
	bad := func(reason string) error { return &FilterError{Code: CodeBadFilter, Key: k, Reason: reason} }
	switch k {
	case FilterProject, FilterFrom, FilterTo:
		return nil // project 는 Validate 머리, 기간은 period 가 잰다
	case FilterColumn:
		if !slices.Contains(filterColumns, v) {
			return bad("열은 " + strings.Join(filterColumns, " · ") + " 중 하나다")
		}
		return nil
	case FilterTurn:
		if v != FilterMine {
			return bad("turn 은 mine 하나다")
		}
		return nil
	case FilterQ:
		if !utf8.ValidString(v) || strings.TrimSpace(v) == "" || hasControl(normalQ(v)) {
			return bad("낱말이 비었거나 제어 문자를 품는다(탭 · 줄바꿈은 공백으로 편다)")
		}
		return maxBytes(k, v)
	case FilterLabel, FilterMachine:
		return rawValue(k, v)
	case FilterBranch:
		switch {
		case v == FilterShare:
			return nil
		case strings.HasPrefix(v, judge.BranchSubproject+":"):
			if !judge.ValidSubprojectName(strings.TrimPrefix(v, judge.BranchSubproject+":")) {
				return bad("서브 프로젝트 이름 꼴이 아니다(소문자 · 숫자 · - , 40자)")
			}
			return nil
		case strings.HasPrefix(v, judge.BranchMember+":"):
			return idValue(k, strings.TrimPrefix(v, judge.BranchMember+":"))
		}
		return bad("갈래는 share · subproject:<이름> · member:<id> 중 하나다")
	case FilterAssignee, FilterAuthor, FilterWorker:
		if v == FilterMe || v == FilterNone {
			return nil
		}
	case FilterParent:
		if v == FilterNone || v == FilterAny {
			return nil
		}
	}
	if strings.HasPrefix(v, filterSpecialPrefix) {
		return bad("모르는 특수 값이다(" + specialsOf(k) + ")")
	}
	return idValue(k, v)
}

func specialsOf(k string) string {
	switch k {
	case FilterAssignee, FilterAuthor, FilterWorker:
		return FilterMe + " · " + FilterNone
	case FilterParent:
		return FilterNone + " · " + FilterAny
	}
	return "특수 값을 안 받는다"
}

// FilterValueOK 는 v 가 키 k 의 값 꼴을 지나는가다(checkValue - 원장은 읽지 않는다). 서비스가 화면에 보일 거르기 보기(꼬리표 목록)를 이것으로
// 가린다 - 보인 값은 고르면 거른다(400 이 아니다).
func FilterValueOK(k, v string) bool { return checkValue(k, v) == nil }

// maxBytes 는 값 하나의 바이트 상한이다(키를 가리지 않는 한 규칙).
func maxBytes(k, v string) error {
	if len(v) > FilterValueMax {
		return &FilterError{Code: CodeBadFilter, Key: k, Reason: fmt.Sprintf("값이 %d 바이트를 넘는다", FilterValueMax)}
	}
	return nil
}

// rawValue 는 원장 원문을 그대로 맞대는 값(꼬리표 · 기기 이름)의 꼴이다: 비지 않은 UTF-8 이고 바이트 상한 안 - 원장이 가질 수 있는 값을
// 꼴로 막지 않는다(@ 머리 · 공백 · 제어 문자도 원문 그대로 맞댄다).
func rawValue(k, v string) error {
	switch {
	case v == "":
		return &FilterError{Code: CodeBadFilter, Key: k, Reason: "값이 비었다"}
	case !utf8.ValidString(v):
		return &FilterError{Code: CodeBadFilter, Key: k, Reason: "값이 깨진 UTF-8 이다"}
	}
	return maxBytes(k, v)
}

// idValue 는 정체 값(계정 id · 부모 id · 프로젝트 · 갈래의 멤버 id)의 꼴이다: 비지 않고, 앞뒤 공백 · 제어 문자 없이, 바이트 상한 안.
func idValue(k, v string) error {
	bad := func(reason string) error { return &FilterError{Code: CodeBadFilter, Key: k, Reason: reason} }
	switch {
	case v == "":
		return bad("값이 비었다")
	case len(v) > FilterValueMax:
		return bad(fmt.Sprintf("값이 %d 바이트를 넘는다", FilterValueMax))
	case !utf8.ValidString(v) || hasControl(v):
		return bad("값에 제어 문자나 깨진 UTF-8 이 있다")
	case strings.TrimSpace(v) != v:
		return bad("값의 앞뒤에 공백이 있다 - 다듬지 않고 그대로 맞대니 공백을 빼라")
	}
	return nil
}

func hasControl(s string) bool { return strings.IndexFunc(s, unicode.IsControl) >= 0 }

// period 는 기간 끝 둘을 읽는다(빈 끝은 nil).
func (f Filter) period() (from, to *time.Time, err error) {
	for _, e := range []struct {
		key string
		raw string
		dst **time.Time
	}{{FilterFrom, f.From, &from}, {FilterTo, f.To, &to}} {
		if e.raw == "" {
			continue
		}
		t, perr := time.Parse(time.RFC3339, e.raw)
		if perr != nil {
			return nil, nil, &FilterError{Code: CodeBadFilter, Key: e.key, Reason: "RFC 3339 시각이 아니다(예: 2026-12-01T00:00:00Z)"}
		}
		*e.dst = &t
	}
	return from, to, nil
}

// CardFacts 는 거르기가 카드 하나에서 보는 사실이다. 서버가 지은 카드와 원장 칸에서만 채운다(요청이 대는 값이 아니다).
type CardFacts struct {
	Card Card
	// Branch 는 카드 갈래의 거르기 열쇠(BranchKey)다. BranchKnown 이 거짓이면 갈래 축을 못 읽었다 - 어느 갈래 값에도 안 든다.
	Branch      string
	BranchKnown bool
	Assignee    string // item.assignee(빈 글 = 없음)
	Author      string // item.created_by(빈 글 = 원장에 없음)
	// Worker 는 작업 중 세션의 계정이다. WorkerKnown 이 거짓이면 모른다(작업 세션을 가리키는데 그 세션 행 · 계정을 못 읽었다) - 어느 worker
	// 값에도(@none 포함) 안 든다. 참이고 빈 글이면 작업 세션이 없다(@none).
	Worker      string
	WorkerKnown bool
	Machine     string // 작업 중 세션의 기기 이름(People.Worker.Machine 과 같은 글)
	Parent      *model.ItemRef
	MyTurn      string
}

// BranchKey 는 갈래 판정 a 의 거르기 · 묶기 열쇠다: 갈래면 "kind:name", 프로젝트 몫이면 share. a 가 nil(갈래 축을 못 읽었다)이면 거짓이다.
func BranchKey(a *judge.SubprojectAttach) (string, bool) {
	if a == nil {
		return "", false
	}
	if a.Branch == nil {
		return FilterShare, true
	}
	return a.Branch.Kind + ":" + a.Branch.Name, true
}

// CardText 는 낱말 거르기가 보는 글이다(소문자): 제목 · id · 요약 · 커밋 sha · 꼬리표 · 열 꼬리표 · 사람: 줄.
func CardText(c Card) string {
	parts := []string{c.Title, c.ID, c.Summary}
	for _, x := range c.Commits {
		parts = append(parts, x.SHA)
	}
	parts = append(parts, c.Labels...)
	parts = append(parts, c.StatusLabels...)
	parts = append(parts, c.Owner...)
	return strings.ToLower(strings.Join(parts, "\n"))
}

// Match 는 카드 사실 c 가 거르기 f 에 드는가다. viewer 는 보는 사람의 계정 id 다(@me - 빈 글이면 @me 는 아무 카드에도 안 든다; 서비스는
// 그 전에 filter_needs_account 로 거절한다). f 는 Validate 를 지난 것이다. 좌표(project)는 보지 않는다 - 질의가 그 프로젝트만 읽었다.
func (f Filter) Match(c CardFacts, viewer string) bool {
	if len(f.Branch) > 0 && (!c.BranchKnown || !slices.Contains(f.Branch, c.Branch)) {
		return false
	}
	if len(f.Column) > 0 && !slices.Contains(f.Column, c.Card.Column) {
		return false
	}
	if len(f.Worker) > 0 && !c.WorkerKnown {
		return false // 작업 중 사용자를 모른다 - 「없음」도 「그 계정」도 아니다
	}
	for _, a := range []struct {
		want []string
		have string
	}{{f.Assignee, c.Assignee}, {f.Author, c.Author}, {f.Worker, c.Worker}} {
		if len(a.want) > 0 && !slices.ContainsFunc(a.want, func(w string) bool { return accountIs(w, a.have, viewer) }) {
			return false
		}
	}
	if len(f.Machine) > 0 && (c.Machine == "" || !slices.Contains(f.Machine, c.Machine)) {
		return false
	}
	if len(f.Label) > 0 && !slices.ContainsFunc(f.Label, func(l string) bool { return slices.Contains(c.Card.Labels, l) }) {
		return false
	}
	if len(f.Parent) > 0 && !slices.ContainsFunc(f.Parent, func(p string) bool { return parentIs(p, f.Project, c.Parent) }) {
		return false
	}
	if from, to, _ := f.period(); (from != nil && c.Card.UpdatedAt.Before(*from)) || (to != nil && !c.Card.UpdatedAt.Before(*to)) {
		return false
	}
	if len(f.Q) > 0 {
		text := CardText(c.Card)
		if !slices.ContainsFunc(f.Q, func(q string) bool { return qMatches(text, q) }) {
			return false
		}
	}
	if f.Turn == FilterMine && c.MyTurn == "" {
		return false
	}
	return true
}

// accountIs 는 계정 축 값 want 가 칸 have 에 맞는가다.
func accountIs(want, have, viewer string) bool {
	switch want {
	case FilterNone:
		return have == ""
	case FilterMe:
		return viewer != "" && have == viewer
	}
	return have != "" && have == want
}

// parentIs 는 부모 값 want 가 카드 부모 좌표 have 에 맞는가다(id 는 거르기 프로젝트의 카드).
func parentIs(want, project string, have *model.ItemRef) bool {
	switch want {
	case FilterNone:
		return have == nil
	case FilterAny:
		return have != nil
	}
	return have != nil && have.Item == want && have.Project == project
}
