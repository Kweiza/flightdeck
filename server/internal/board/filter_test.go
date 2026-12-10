package board

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/model"
)

// 거르기(Filter)의 표 시험: 키마다 · 조합 · 모르는 키 · 빈 값 · 되풀이 · 특수 값 · 질의 왕복.

var t0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// filterCards 는 거르기 표의 카드 사실이다. 열 넷 · 갈래 셋(share · subproject:web · 모름) · 계정 축 · 부모 · 시각이 갈린다.
func filterCards() map[string]CardFacts {
	card := func(id, column string, labels []string, at time.Time, owner ...string) Card {
		return Card{ID: id, Title: id + " 제목", Summary: "요약 " + id, Column: column, Labels: labels, StatusLabels: []string{},
			UpdatedAt: at, Directives: Directives{Owner: owner, Commits: []Commit{{SHA: "abc" + id}}}}
	}
	par := &model.ItemRef{Project: "p", Item: "par"}
	other := &model.ItemRef{Project: "q", Item: "par"}
	return map[string]CardFacts{
		"w1": {Card: card("w1", ColumnWaiting, []string{"api", "@ops"}, t0), Branch: FilterShare, BranchKnown: true, Author: "alice",
			WorkerKnown: true},
		"h1": {Card: card("h1", ColumnHuman, []string{"ui"}, t0.Add(time.Hour), "버튼 눌러 보기"), Branch: "subproject:web", BranchKnown: true,
			Assignee: "alice", Author: "admin", MyTurn: HumanTodo, WorkerKnown: true},
		"h2": {Card: card("h2", ColumnHuman, nil, t0.Add(2*time.Hour)), BranchKnown: false, Assignee: "bob", Author: "alice", MyTurn: HumanBack,
			Parent: par, WorkerKnown: true},
		"r1": {Card: card("r1", ColumnRunning, []string{"api", "ui"}, t0.Add(3*time.Hour)), Branch: "member:lib", BranchKnown: true,
			Author: "admin", Worker: "admin", WorkerKnown: true, Machine: "@m-a", Parent: other},
		"d1": {Card: card("d1", ColumnDone, nil, t0.Add(4*time.Hour)), Branch: FilterShare, BranchKnown: true, Author: "admin", Parent: par,
			WorkerKnown: true},
	}
}

func matched(t *testing.T, f Filter, viewer string) []string {
	t.Helper()
	if err := f.Validate(); err != nil {
		t.Fatalf("Validate(%+v): %v", f, err)
	}
	var out []string
	for id, c := range filterCards() {
		if f.Match(c, viewer) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out
}

func TestFilterMatchEachKey(t *testing.T) {
	all := []string{"d1", "h1", "h2", "r1", "w1"}
	cases := []struct {
		name   string
		f      Filter
		viewer string
		want   []string
	}{
		{"빈 거르기는 모두", Filter{Project: "p"}, "alice", all},
		{"갈래 share", Filter{Branch: []string{"share"}}, "", []string{"d1", "w1"}},
		{"갈래 서브 프로젝트", Filter{Branch: []string{"subproject:web"}}, "", []string{"h1"}},
		{"갈래 둘은 OR", Filter{Branch: []string{"subproject:web", "member:lib"}}, "", []string{"h1", "r1"}},
		{"갈래를 못 읽은 카드는 어느 값에도 안 든다", Filter{Branch: []string{"share", "subproject:web", "member:lib"}}, "", []string{"d1", "h1", "r1", "w1"}},
		{"열", Filter{Column: []string{ColumnHuman}}, "", []string{"h1", "h2"}},
		{"열 둘", Filter{Column: []string{ColumnWaiting, ColumnDone}}, "", []string{"d1", "w1"}},
		{"담당자 id", Filter{Assignee: []string{"alice"}}, "", []string{"h1"}},
		{"담당자 @me", Filter{Assignee: []string{FilterMe}}, "bob", []string{"h2"}},
		{"담당자 @me 인데 보는 사람 없음", Filter{Assignee: []string{FilterMe}}, "", nil},
		{"담당자 @none", Filter{Assignee: []string{FilterNone}}, "", []string{"d1", "r1", "w1"}},
		{"작성자", Filter{Author: []string{"admin"}}, "", []string{"d1", "h1", "r1"}},
		{"작성자 @me 또는 admin", Filter{Author: []string{FilterMe, "admin"}}, "alice", all},
		{"작업 중 사용자", Filter{Worker: []string{"admin"}}, "", []string{"r1"}},
		{"작업 중 사용자 @none", Filter{Worker: []string{FilterNone}}, "", []string{"d1", "h1", "h2", "w1"}},
		{"기기 이름은 원문 그대로(@ 머리도)", Filter{Machine: []string{"@m-a"}}, "", []string{"r1"}},
		{"기기 이름은 정확히", Filter{Machine: []string{"@M-A"}}, "", nil},
		{"꼬리표", Filter{Label: []string{"ui"}}, "", []string{"h1", "r1"}},
		{"꼬리표 @ops 는 원문 꼬리표다(특수 값이 아니다)", Filter{Label: []string{"@ops"}}, "", []string{"w1"}},
		{"꼬리표 둘은 OR", Filter{Label: []string{"ui", "api"}}, "", []string{"h1", "r1", "w1"}},
		{"부모 id 는 거르기 프로젝트의 카드", Filter{Project: "p", Parent: []string{"par"}}, "", []string{"d1", "h2"}},
		{"부모 @any", Filter{Parent: []string{FilterAny}}, "", []string{"d1", "h2", "r1"}},
		{"부모 @none", Filter{Parent: []string{FilterNone}}, "", []string{"h1", "w1"}},
		{"기간 from 포함", Filter{From: t0.Add(time.Hour).Format(time.RFC3339)}, "", []string{"d1", "h1", "h2", "r1"}},
		{"기간 to 제외", Filter{To: t0.Add(time.Hour).Format(time.RFC3339)}, "", []string{"w1"}},
		{"기간 [from, to)", Filter{From: t0.Add(time.Hour).Format(time.RFC3339), To: t0.Add(3 * time.Hour).Format(time.RFC3339)}, "",
			[]string{"h1", "h2"}},
		{"낱말 제목", Filter{Q: []string{"H1 제목"}}, "", []string{"h1"}},
		{"낱말은 앞뒤 공백 · 대소문자 무시", Filter{Q: []string{"  ABCR1 "}}, "", []string{"r1"}},
		{"낱말 할 일 줄", Filter{Q: []string{"버튼"}}, "", []string{"h1"}},
		{"낱말 꼬리표", Filter{Q: []string{"api"}}, "", []string{"r1", "w1"}},
		{"낱말의 탭 · 줄바꿈은 공백이다", Filter{Q: []string{"버튼\t눌러\n보기"}}, "", []string{"h1"}},
		{"낱말 요약", Filter{Q: []string{"요약 d1"}}, "", []string{"d1"}},
		// 값 하나의 낱말은 모두 들어야 맞는다(순서 · 붙어 있음 무관) - 떨어진 두 낱말(제목의 r1 · 커밋 abcr1 앞의 요약)도 찾고, 한 낱말이라도
		// 없으면 안 맞는다. 여러 값은 그중 하나다.
		{"낱말은 모두 · 순서 무관", Filter{Q: []string{"abcr1 제목"}}, "", []string{"r1"}},
		{"낱말 하나라도 없으면 안 맞는다", Filter{Q: []string{"r1 없는낱말"}}, "", nil},
		{"여러 값은 그중 하나 · 값 안은 모두", Filter{Q: []string{"h1 버튼", "d1 요약"}}, "", []string{"d1", "h1"}},
		{"내 차례", Filter{Turn: FilterMine}, "alice", []string{"h1", "h2"}},
		{"조합은 AND", Filter{Column: []string{ColumnHuman}, Author: []string{"alice"}, Parent: []string{FilterAny}}, "", []string{"h2"}},
		{"조합에 맞는 카드 없음", Filter{Column: []string{ColumnDone}, Label: []string{"ui"}}, "", nil},
	}
	for _, c := range cases {
		if got := matched(t, c.f, c.viewer); !slices.Equal(got, c.want) {
			t.Errorf("%s: 맞은 카드 %v, 기대 %v", c.name, got, c.want)
		}
	}
}

// TestFilterWorkerUnknown 은 작업 중 사용자 축을 못 읽은 카드(WorkerKnown 거짓 - 참조한 세션 · 그 계정을 못 풀었다)가 worker 거르기의 어느
// 값에도 안 드는가다: @none 은 작업 세션 참조가 없는 카드만이다(모름을 없음으로 접지 않는다 - 갈래의 BranchKnown 과 같은 규칙).
func TestFilterWorkerUnknown(t *testing.T) {
	cards := filterCards()
	h2 := cards["h2"]
	h2.WorkerKnown = false
	cards["h2"] = h2
	for _, c := range []struct {
		f    Filter
		want []string
	}{
		{Filter{Worker: []string{FilterNone}}, []string{"d1", "h1", "w1"}},
		{Filter{Worker: []string{FilterNone, "admin"}}, []string{"d1", "h1", "r1", "w1"}},
		{Filter{Worker: []string{FilterMe}}, nil},
		{Filter{Column: []string{ColumnHuman}}, []string{"h1", "h2"}}, // worker 거르기가 없으면 모름도 든다
	} {
		var got []string
		for id, cf := range cards {
			if c.f.Match(cf, "bob") {
				got = append(got, id)
			}
		}
		slices.Sort(got)
		if !slices.Equal(got, c.want) {
			t.Errorf("%+v: 맞은 카드 %v, 기대 %v", c.f, got, c.want)
		}
	}
}

func filterCode(err error) string {
	var fe *FilterError
	if errors.As(err, &fe) {
		return fe.Code + ":" + fe.Key
	}
	var ve *ViewSpecError
	if errors.As(err, &ve) {
		return CodeBadView
	}
	if err == nil {
		return ""
	}
	return "?" + err.Error()
}

func TestParseFilterQueryRefusals(t *testing.T) {
	long := strings.Repeat("a", FilterValueMax+1)
	many := url.Values{"project": {"p"}}
	for i := 0; i <= FilterValuesMax; i++ {
		many.Add("label", "l"+strings.Repeat("x", i))
	}
	cases := []struct {
		q    string
		v    url.Values
		want string
	}{
		{q: "project=p&colour=owner", want: "filter_unknown_key:colour"},
		{q: "project=p&Column=owner", want: "filter_unknown_key:Column"}, // 대소문자도 키다
		{q: "column=owner", want: "bad_filter:project"},
		{q: "project=p&project=q", want: "bad_filter:project"},
		{q: "project=p&turn=mine&turn=mine", want: "bad_filter:turn"},
		{q: "project=p&turn=all", want: "bad_filter:turn"},
		{q: "project=p&column=", want: "bad_filter:column"},
		{q: "project=p&column=todo", want: "bad_filter:column"},
		{q: "project=p&q=%20%20", want: "bad_filter:q"},
		{q: "project=p&assignee=%20alice", want: "bad_filter:assignee"},
		{q: "project=p&assignee=@all", want: "bad_filter:assignee"},
		{q: "project=p&parent=@me", want: "bad_filter:parent"},
		{q: "project=p&label=a%0Ab", want: ""},           // 꼬리표 · 기기는 원문을 맞댄다(꼴로 막지 않는다 - 없는 값이면 맞는 카드가 없다)
		{q: "project=p&label=@ops&machine=@m", want: ""}, // @ 머리는 계정 · 부모 축에만 예약이다
		{q: "project=p&label=%20ui", want: ""},
		{q: "project=p&label=%FF", want: "bad_filter:label"},
		{q: "project=p&machine=" + long, want: "bad_filter:machine"},
		{q: "project=p&author=@ops", want: "bad_filter:author"},
		{q: "project=p&q=" + url.QueryEscape(strings.Repeat("가", FilterValueMax/3)), want: ""},               // 198 바이트
		{q: "project=p&q=" + url.QueryEscape(strings.Repeat("가", FilterValueMax/3+1)), want: "bad_filter:q"}, // 201 바이트 - 낱말도 바이트다
		{q: "project=p&q=a%09b%0Ac%0Dd", want: ""},
		{q: "project=p&q=%09%0A", want: "bad_filter:q"},
		{q: "project=p&q=a%01b", want: "bad_filter:q"},
		{q: "project=p&q=a%7Fb", want: "bad_filter:q"},
		{q: "project=p&label=" + long, want: "bad_filter:label"},
		{q: "project=p&label=a&label=a", want: "bad_filter:label"},
		{q: "project=p&branch=web", want: "bad_filter:branch"},
		{q: "project=p&branch=subproject:Web", want: "bad_filter:branch"},
		{q: "project=p&branch=member:", want: "bad_filter:branch"},
		{q: "project=p&from=2026-12-01", want: "bad_filter:from"},
		{q: "project=p&from=2026-12-02T00:00:00Z&to=2026-12-01T00:00:00Z", want: "bad_filter:to"},
		{q: "project=p&from=2026-12-01T00:00:00Z&to=2026-12-01T00:00:00Z", want: "bad_filter:to"},
		{q: "project=%20p", want: "bad_filter:project"},
		{v: many, want: "bad_filter:label"},
		{q: "project=p&done=30", want: ""}, // 예약 칸은 거르기가 아니다
		{q: "project=p&branch=share&branch=subproject:web&branch=member:lib&assignee=@me&author=@none&parent=@any&turn=mine&q=x", want: ""},
	}
	for _, c := range cases {
		v := c.v
		if v == nil {
			var err error
			if v, err = url.ParseQuery(c.q); err != nil {
				t.Fatalf("%s: %v", c.q, err)
			}
		}
		_, err := ParseFilterQuery(v, "done")
		if got := filterCode(err); got != c.want {
			t.Errorf("%s: 거절 %q, 기대 %q (%v)", c.q, got, c.want, err)
		}
	}
}

// TestFilterQNormal 은 낱말이 읽을 때 정규형이 되는가다(탭 · 줄바꿈 → 공백, 앞뒤 공백 뺌) - 주소 · 저장된 보기가 같은 바이트를 싣는다.
func TestFilterQNormal(t *testing.T) {
	f, err := ParseFilterQuery(url.Values{"project": {"p"}, "q": {"  한\t낱말\r\n둘  ", "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.Q, []string{"한 낱말  둘", "x"}) {
		t.Errorf("정규 낱말 = %q", f.Q)
	}
	g, err := ParseFilterJSON([]byte(`{"q":["  한\t낱말\r\n둘  ","x"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(g.Q, f.Q) {
		t.Errorf("JSON 의 정규 낱말 = %q, 주소 = %q", g.Q, f.Q)
	}
}

// TestFilterQueryRoundTrip 은 Query 가 ParseFilterQuery 의 역인가다(저장된 보기 → 주소 → 같은 거르기).
func TestFilterQueryRoundTrip(t *testing.T) {
	f := Filter{Project: "p/x", Branch: []string{"subproject:web", "share"}, Column: []string{"owner"}, Assignee: []string{FilterMe, "a b"},
		Machine: []string{"맥 북"}, Label: []string{"x&y=z"}, Parent: []string{"a/b"}, From: "2026-12-01T00:00:00+09:00", Q: []string{"한 낱말"},
		Turn: FilterMine}
	v, err := url.ParseQuery(f.Query())
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseFilterQuery(v)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(f)
	b, _ := json.Marshal(back)
	if string(a) != string(b) {
		t.Errorf("왕복이 다르다:\n%s\n%s", a, b)
	}
	if !(Filter{Project: "p"}).Empty() || f.Empty() || !f.UsesMe() || (Filter{Author: []string{"x"}}).UsesMe() {
		t.Errorf("Empty · UsesMe 판정이 틀렸다")
	}
	// 키 표의 모든 키가 slot 을 가진다(키를 더하고 자리를 안 만들면 모르는 키가 된다).
	for _, k := range FilterKeys {
		if lst, one := (&Filter{}).slot(k); lst == nil && one == nil {
			t.Errorf("키 %s 의 자리가 없다", k)
		}
	}
}

func TestParseViewSpec(t *testing.T) {
	ok := `{"filter":{"column":["owner"],"assignee":["@me"],"turn":"mine"},"group":["branch","assignee"],"columns":["title","age"],` +
		`"sort":{"key":"updated_at","desc":true}}`
	s, canon, err := ParseViewSpec([]byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if s.Filter.Turn != FilterMine || len(s.Group) != 2 || s.Sort == nil || !s.Sort.Desc {
		t.Errorf("해석 = %+v", s)
	}
	again, canon2, err := ParseViewSpec(canon)
	if err != nil || string(canon2) != string(canon) || again.Filter.Query() != s.Filter.Query() {
		t.Errorf("정규 바이트 재제출 왕복이 다르다: %s / %s (%v)", canon, canon2, err)
	}
	if _, empty, err := ParseViewSpec([]byte(`{}`)); err != nil || string(empty) != `{"filter":{},"group":[],"columns":[],"sort":null}` {
		t.Errorf("빈 spec = %s (%v)", empty, err)
	}
	cases := []struct{ raw, want string }{
		{``, CodeBadView},
		{`[]`, CodeBadView},
		{`{"filters":{}}`, CodeBadView},
		{`{} {}`, CodeBadView},
		{`{"filter":{"project":"p"}}`, "bad_filter:project"},
		{`{"filter":{"colour":["x"]}}`, "filter_unknown_key:colour"},
		{`{"filter":{"column":"owner"}}`, "bad_filter:column"},
		{`{"filter":{"turn":["mine"]}}`, "bad_filter:turn"},
		{`{"filter":{"column":[]}}`, "bad_filter:column"},
		{`{"filter":{"column":null}}`, "bad_filter:column"},
		{`{"group":["branch","assignee","author"]}`, CodeBadView},
		{`{"group":["branch","branch"]}`, CodeBadView},
		{`{"group":["title"]}`, CodeBadView},
		{`{"columns":["nope"]}`, CodeBadView},
		{`{"sort":{"key":"nope"}}`, CodeBadView},
		{`{"sort":{"key":"title","dir":"up"}}`, CodeBadView},
		{`{"filter":{"q":["` + strings.Repeat("가", ViewSpecBytesMax) + `"]}}`, CodeBadView},
		{`{"filter":{}}}`, CodeBadView}, // 닫는 괄호 하나가 더 붙었다
		{`{} x`, CodeBadView},
		{`null`, CodeBadView},
		{` null `, CodeBadView},
		{"  \n", CodeBadView},
		{`{"filter":{"q":["a\u0001b"]}}`, "bad_filter:q"},
	}
	for _, c := range cases {
		_, _, err := ParseViewSpec([]byte(c.raw))
		if got := filterCode(err); got != c.want {
			t.Errorf("%.60s: 거절 %q, 기대 %q (%v)", c.raw, got, c.want, err)
		}
	}
	if _, canon, err := ParseViewSpec([]byte(`{"filter":{"q":["  a\tb\n "]}}`)); err != nil || !strings.HasPrefix(string(canon), `{"filter":{"q":["a b"]}`) {
		t.Errorf("낱말의 정규 바이트 = %s (%v) - 탭 · 줄바꿈을 편 정규형이어야 한다", canon, err)
	}
	for name, want := range map[string]bool{"내 차례": true, "": false, " 앞": false, "뒤 ": false, "줄\n바꿈": false,
		strings.Repeat("가", ViewNameRunesMax): true, strings.Repeat("가", ViewNameRunesMax+1): false} {
		if got := CheckViewName(name) == nil; got != want {
			t.Errorf("이름 %q: 통과 %v, 기대 %v", name, got, want)
		}
	}
	for _, k := range append(slices.Clone(ViewKinds), "board") {
		if got := CheckViewKind(k) == nil; got != slices.Contains(ViewKinds, k) {
			t.Errorf("종류 %q 판정이 틀렸다", k)
		}
	}
}

// canonSpec 은 정규 바이트가 꼭 target 바이트인 보기 spec 원문이다 - `&` 로 채운 낱말(정규 바이트에서 여섯 바이트)과 a 로 채운 낱말로 맞춘다.
func canonSpec(t *testing.T, target int) []byte {
	t.Helper()
	var q []string
	for i := range 6 { // 6 × 1195 정규 바이트 - 상한의 대부분을 & 가 채운다(같은 값 되풀이는 거절이라 끝 글자로 가른다)
		q = append(q, strings.Repeat("&", FilterValueMax-1)+string(rune('a'+i)))
	}
	raw := func() []byte {
		b, _ := json.Marshal(map[string]any{"filter": map[string]any{"q": q}})
		return bytes.ReplaceAll(b, []byte(`\u0026`), []byte("&")) // 원문은 & 를 한 바이트로 보낸다(화면 · curl 이 보내는 그 꼴)
	}
	canonLen := func() int {
		b, _ := json.Marshal(ViewSpec{Filter: Filter{Q: q}, Group: []string{}, Columns: []string{}})
		return len(b)
	}
	for canonLen()+3+FilterValueMax < target { // 값 하나 더(`,"` … `"`)가 들어가는 동안 200 바이트 낱말을 더한다
		q = append(q, strings.Repeat("x", FilterValueMax-1)+string(rune('a'+len(q))))
	}
	q = append(q, strings.Repeat("y", target-canonLen()-3))
	if canonLen() != target {
		t.Fatalf("정규 바이트를 %d 로 못 맞췄다(%d)", target, canonLen())
	}
	return raw()
}

// TestParseViewSpecCanonBound 는 상한이 정규 바이트에도 걸리는가다: 원문은 상한 안이어도 & 가 많아 정규 바이트가 넘는 spec 은 저장 전에
// 거절하고(받으면 다시 읽을 때 못 읽음), 꼭 상한인 정규 바이트는 받고 다시 읽힌다(저장한 바이트 → 같은 보기).
func TestParseViewSpecCanonBound(t *testing.T) {
	at := canonSpec(t, ViewSpecBytesMax)
	if len(at) > ViewSpecBytesMax/2 {
		t.Fatalf("원문이 %d 바이트다 - & 가 정규 바이트를 부풀리는 꼴이 아니다", len(at))
	}
	s, canon, err := ParseViewSpec(at)
	if err != nil || len(canon) != ViewSpecBytesMax {
		t.Fatalf("정규 바이트가 꼭 상한인 spec: %d 바이트 (%v)", len(canon), err)
	}
	back, canon2, err := ParseViewSpec(canon)
	if err != nil || !bytes.Equal(canon2, canon) || back.Filter.Query() != s.Filter.Query() {
		t.Errorf("저장한 정규 바이트를 다시 못 읽는다(%v)", err)
	}
	over := canonSpec(t, ViewSpecBytesMax+1)
	if len(over) > ViewSpecBytesMax {
		t.Fatalf("원문이 상한을 넘었다 - 정규 바이트 상한을 재는 시험이 아니다")
	}
	_, _, err = ParseViewSpec(over)
	var ve *ViewSpecError
	if !errors.As(err, &ve) || !strings.Contains(ve.Reason, "정규 spec") {
		t.Errorf("정규 바이트가 상한 + 1 인 spec = %v - 정규 바이트 상한 거절이어야 한다", err)
	}
}

// TestFilterSingleKeys 는 한 값 키 표가 FilterKeys 순서의 filterSingle 그대로이고, 보기 spec 의 거르기 해석과 같은 판정인지 잰다(글이면
// 받고 목록이면 거절 - 화면이 이 표로 글 · 목록을 가른다).
func TestFilterSingleKeys(t *testing.T) {
	got := FilterSingleKeys()
	if want := []string{FilterProject, FilterFrom, FilterTo, FilterTurn}; !slices.Equal(got, want) {
		t.Fatalf("한 값 키 = %v, 원하는 것 %v", got, want)
	}
	for _, k := range got {
		if k == FilterProject {
			continue // 보기의 거르기에는 프로젝트를 두지 않는다(좌표다)
		}
		if _, err := ParseFilterJSON([]byte(`{"` + k + `":["x"]}`)); err == nil {
			t.Errorf("한 값 키 %s 를 목록으로 받았다", k)
		}
	}
	for _, k := range FilterKeys {
		if slices.Contains(got, k) {
			continue
		}
		if _, err := ParseFilterJSON([]byte(`{"` + k + `":"x"}`)); err == nil {
			t.Errorf("여러 값 키 %s 를 글로 받았다", k)
		}
	}
}

// TestJudgmentLine 은 마지막 판단 한 줄이 제목의 첫 비지 않은 줄, 없으면 본문의 첫 비지 않은 줄(앞뒤 공백 걷음)이고 룬 상한에서 잘리는지 잰다.
func TestJudgmentLine(t *testing.T) {
	long := strings.Repeat("가", JudgmentLineRunes+30)
	for _, c := range []struct{ title, body, want string }{
		{"제목\n둘째", "본문", "제목"},
		{"", "\n\n   첫 줄  \n둘째 줄", "첫 줄"},
		{"  \n\t", "본문 줄", "본문 줄"},
		{"", "", ""},
		{"", "\n \n", ""},
		{long, "", strings.Repeat("가", JudgmentLineRunes)},
	} {
		got := JudgmentLine(c.title, c.body)
		if got != c.want || utf8.RuneCountInString(got) > JudgmentLineRunes {
			t.Errorf("JudgmentLine(%q, %q) = %q, 원하는 것 %q", c.title, c.body, got, c.want)
		}
	}
}
