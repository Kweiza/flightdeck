package board

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/model"
)

// 표 하나(testdata/cards.json)를 Go 판이 맞댄다. 같은 표를 Python 판(board/test_card_table.py)이 board.py 로 맞댄다 - 두 판이
// 같은 입력에 같은 답을 내는 것이 이 시험의 목적이다. 기대값은 JSON 전체 동등으로 잰다(칸 이름 · 빈 목록과 null 의 갈림까지).

type caseBody []string

func (b caseBody) text() string { return strings.Join(b, "\n") }

type cardTable struct {
	About      string `json:"about"`
	Directives []struct {
		Name  string          `json:"name"`
		Body  caseBody        `json:"body"`
		Bases Bases           `json:"bases"`
		Want  json.RawMessage `json:"want"`
	} `json:"directives"`
	Decision []struct {
		Name string          `json:"name"`
		Body caseBody        `json:"body"`
		Want json.RawMessage `json:"want"`
	} `json:"decision"`
	Chosen []struct {
		Name      string           `json:"name"`
		Judgments []model.Judgment `json:"judgments"`
		Labels    []string         `json:"labels"`
		Want      json.RawMessage  `json:"want"`
	} `json:"chosen"`
	Column []struct {
		Name    string          `json:"name"`
		Item    model.Item      `json:"item"`
		Claimed bool            `json:"claimed"`
		Want    json.RawMessage `json:"want"`
	} `json:"column"`
	HumanState []struct {
		Name   string          `json:"name"`
		Labels []string        `json:"labels"`
		Want   json.RawMessage `json:"want"`
	} `json:"human_state"`
	Summary []struct {
		Name string          `json:"name"`
		Body caseBody        `json:"body"`
		Want json.RawMessage `json:"want"`
	} `json:"summary"`
	GithubURL []struct {
		Remote string          `json:"remote"`
		Want   json.RawMessage `json:"want"`
	} `json:"github_url"`
	Card []struct {
		Name    string          `json:"name"`
		Item    model.Item      `json:"item"`
		Claimed bool            `json:"claimed"`
		Bases   Bases           `json:"bases"`
		Want    json.RawMessage `json:"want"`
	} `json:"card"`
	HumanNoteAct []struct {
		Name     string          `json:"name"`
		Judgment model.Judgment  `json:"judgment"`
		Want     json.RawMessage `json:"want"`
	} `json:"human_note_act"`
	MoveLabels []struct {
		Name string          `json:"name"`
		To   string          `json:"to"`
		Want json.RawMessage `json:"want"`
	} `json:"move_labels"`
	ChildrenClosed []struct {
		Name   string            `json:"name"`
		State  model.ItemState   `json:"state"`
		Family *model.ChildCount `json:"family"`
		Want   json.RawMessage   `json:"want"`
	} `json:"children_closed"`
	PySpace     []rune `json:"py_space"`
	PyLineBreak []rune `json:"py_line_break"`
	PyWord      []struct {
		Rune rune `json:"rune"`
		Want bool `json:"want"`
	} `json:"py_word"`
}

// loadTable 은 표를 읽는다. 못 읽거나 모르는 칸(종류 · 사례의 칸 · 항목 칸)이 있으면 실패다 - 한쪽 판만 아는 종류가 조용히
// 건너뛰어지지 않게.
func loadTable(t *testing.T) cardTable {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "cards.json"))
	if err != nil {
		t.Fatalf("표를 못 읽었다: %v", err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var tb cardTable
	if err := dec.Decode(&tb); err != nil {
		t.Fatalf("표를 못 풀었다(모르는 칸이면 이 시험과 Python 시험을 함께 고쳐라): %v", err)
	}
	return tb
}

// sameJSON 은 got 을 JSON 으로 낸 값이 want 와 같은가다(둘 다 일반 값으로 풀어 맞댄다).
func sameJSON(t *testing.T, got any, want json.RawMessage) {
	t.Helper()
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("결과를 JSON 으로 못 냈다: %v", err)
	}
	var g, w any
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &w); err != nil {
		t.Fatalf("기대값을 못 풀었다: %v", err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("Go 판이 표와 다르다\n got: %s\nwant: %s", b, want)
	}
}

func TestCardTableMatchesGo(t *testing.T) {
	tb := loadTable(t)
	for kind, n := range tableKinds(tb) {
		if n == 0 {
			t.Errorf("표의 %s 사례가 0건이다 - 한 건도 안 잰 종류는 통과가 아니다", kind)
		}
	}
	for _, c := range tb.Directives {
		t.Run("directives/"+c.Name, func(t *testing.T) { sameJSON(t, DirectivesOf(c.Body.text(), c.Bases), c.Want) })
	}
	for _, c := range tb.Decision {
		t.Run("decision/"+c.Name, func(t *testing.T) {
			body := c.Body.text()
			sameJSON(t, DecisionOf(body, DirectivesOf(body, Bases{}).Choices), c.Want)
		})
	}
	for _, c := range tb.Chosen {
		t.Run("chosen/"+c.Name, func(t *testing.T) { sameJSON(t, Chosen(c.Judgments, c.Labels), c.Want) })
	}
	for _, c := range tb.Column {
		t.Run("column/"+c.Name, func(t *testing.T) { sameJSON(t, Column(c.Item, c.Claimed), c.Want) })
	}
	for _, c := range tb.HumanState {
		t.Run("human_state/"+c.Name, func(t *testing.T) { sameJSON(t, HumanState(c.Labels), c.Want) })
	}
	for _, c := range tb.Summary {
		t.Run("summary/"+c.Name, func(t *testing.T) { sameJSON(t, Summary(c.Body.text()), c.Want) })
	}
	for _, c := range tb.GithubURL {
		t.Run("github_url/"+c.Remote, func(t *testing.T) { sameJSON(t, githubURL(c.Remote), c.Want) })
	}
	for _, c := range tb.Card {
		t.Run("card/"+c.Name, func(t *testing.T) { sameJSON(t, CardOf(c.Item, c.Claimed, c.Bases), c.Want) })
	}
	for _, c := range tb.HumanNoteAct {
		t.Run("human_note_act/"+c.Name, func(t *testing.T) { sameJSON(t, HumanNoteAct(c.Judgment), c.Want) })
	}
	for _, c := range tb.MoveLabels {
		t.Run("move_labels/"+c.Name, func(t *testing.T) { sameJSON(t, MoveLabels(c.To), c.Want) })
	}
	for _, c := range tb.ChildrenClosed {
		t.Run("children_closed/"+c.Name, func(t *testing.T) { sameJSON(t, ChildrenClosed(c.State, c.Family), c.Want) })
	}
}

// TestPythonTextRules 는 Python 글자 규칙 셋(공백 · 줄 끝 · 낱말 글자)을 옮긴 도움 함수가 표의 집합과 같은지 잰다. 공백과 줄 끝은
// 유니코드 전 범위로 잰다(Python 쪽도 전 범위를 표와 맞댄다). 정규식의 공백 묶음(spaceClass)과 isSpace 는 같은 집합이어야 한다.
func TestPythonTextRules(t *testing.T) {
	tb := loadTable(t)
	spaceRE := regexp.MustCompile(`^` + spaceClass + `$`)
	space, brk := map[rune]bool{}, map[rune]bool{}
	for _, r := range tb.PySpace {
		space[r] = true
	}
	for _, r := range tb.PyLineBreak {
		brk[r] = true
	}
	for r := rune(0); r <= utf8.MaxRune; r++ {
		if isSpace(r) != space[r] {
			t.Errorf("isSpace(%U)=%v, Python str.isspace 는 %v", r, isSpace(r), space[r])
		}
		if isLineBreak(r) != brk[r] {
			t.Errorf("isLineBreak(%U)=%v, Python splitlines 는 %v", r, isLineBreak(r), brk[r])
		}
		if utf8.ValidRune(r) && spaceRE.MatchString(string(r)) != space[r] {
			t.Errorf("spaceClass 가 %U 에서 Python \\s 와 다르다", r)
		}
	}
	for _, w := range tb.PyWord {
		if isWord(w.Rune) != w.Want {
			t.Errorf("isWord(%U)=%v, Python \\w 는 %v", w.Rune, isWord(w.Rune), w.Want)
		}
	}
	// CRLF 는 끊음 하나다(전 범위 표는 글자 하나씩이라 둘이 붙은 꼴을 따로 잰다).
	if got := splitLines("a\r\nb\r\n"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("splitLines(CRLF) = %q", got)
	}
}

// TestPythonSuiteReadsTheSameTable 은 Python 판의 시험이 같은 표를 읽고 표의 종류를 다 돈다는 것을 그 소스에서 잰다. 이 시험만
// 초록이고 Python 쪽이 표를 안 읽으면 「두 판이 같은 답」이 아무것도 안 잰다. Python 시험 자체는 cmd/fd 의 TestBoardPythonSuite 가
// 같은 관문에서 돌린다 - PATH 의 python3 와 보드가 실제로 도는 판(BOARD_PYTHON, 기본 /usr/bin/python3) 둘로.
func TestPythonSuiteReadsTheSameTable(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "..", "..", "board", "test_card_table.py"))
	if err != nil {
		t.Fatalf("Python 쪽 표 시험을 못 읽었다: %v", err)
	}
	py := string(src)
	for _, part := range []string{`"server", "internal", "board", "testdata", "cards.json"`} {
		if !strings.Contains(py, part) {
			t.Errorf("board/test_card_table.py 가 표 경로 %s 를 안 읽는다", part)
		}
	}
	for kind := range tableKinds(cardTable{}) {
		if !strings.Contains(py, `"`+kind+`"`) {
			t.Errorf("board/test_card_table.py 가 표의 종류 %q 를 안 돈다", kind)
		}
	}
}

// tableKinds 는 표의 종류(목록 칸의 JSON 이름)와 그 사례 수다. 손으로 적은 목록이 아니라 cardTable 에서 읽는다 - 종류를
// 더하면 「0건이 아님」과 「Python 쪽도 돈다」 단정이 따로 고치지 않아도 그 종류를 잰다.
func tableKinds(tb cardTable) map[string]int {
	v := reflect.ValueOf(tb)
	out := map[string]int{}
	for i := range v.NumField() {
		if f := v.Field(i); f.Kind() == reflect.Slice {
			out[strings.Split(v.Type().Field(i).Tag.Get("json"), ",")[0]] = f.Len()
		}
	}
	return out
}

// note 는 시험용 사람 노트 하나다(세션 없음).
func note(id, title, body string, at time.Time) model.Judgment {
	return model.Judgment{ID: id, Title: title, Body: body, At: at}
}

// TestTurnActIsChooseOrDone 는 사람 차례를 끝내는 동작(고르기 · 했어)의 노트만 TurnAct 가 이름을 내는지 잰다 - 옮기기 · 댓글 · 세션
// 노트 · 손으로 쓴 노트 · 본문만 흉내 낸 댓글은 빈 글이다(사람 동작 기록과 옛 길의 인가가 이것으로 가린다).
func TestTurnActIsChooseOrDone(t *testing.T) {
	t0 := time.Date(2026, 11, 23, 1, 0, 0, 0, time.UTC)
	session := note("j-8", ChoiceTitle("나"), ChoicePrefix+"나", t0)
	session.SessionID = "s-1"
	cases := []struct {
		name string
		j    model.Judgment
		want string
	}{
		{"고르기", note("j-1", ChoiceTitle("가"), ChoicePrefix+"가", t0), ActChoose},
		{"했어", note("j-2", NoteTitle(DoneText), DoneText, t0), ActDone},
		{"옮기기는 차례를 끝내지 않는다", note("j-3", NoteTitle(MovePrefix+"대기"), MovePrefix+"대기", t0), ""},
		{"댓글(본문이 고르기를 흉내 내도)", note("j-9", NoteTitle(CommentTitle), ChoicePrefix+"나", t0), ""},
		{"세션 노트", session, ""},
		{"손으로 쓴 노트", note("j-7", NoteMark+" 메모", ChoicePrefix+"나", t0), ""},
		{"했어 제목에 다른 본문", note("j-6", NoteTitle(DoneText), "했다", t0), ""},
	}
	for _, c := range cases {
		if got := TurnAct(c.j); got != c.want {
			t.Errorf("%s: TurnAct = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestTurnResponseIsAHumanNoteButNotTheEntry 는 지표 V1 의 응답이 사람 노트 전부(옛 길의 모르는 꼴 포함)이되 「사람 차례로 옮김」은 아닌지
// 잰다 - 그 노트는 진입 자신의 자취다. 다른 열로 옮김은 응답이다(사람이 카드를 사람 차례에서 꺼냈다).
func TestTurnResponseIsAHumanNoteButNotTheEntry(t *testing.T) {
	t0 := time.Date(2026, 11, 23, 1, 0, 0, 0, time.UTC)
	session := note("j-8", NoteTitle(CommentTitle), "세션이 쓴 댓글", t0)
	session.SessionID = "s-1"
	into := MovePrefix + ColumnNames[ColumnHuman]
	cases := []struct {
		name string
		j    model.Judgment
		want bool
	}{
		{"고르기", note("j-1", ChoiceTitle("가"), ChoicePrefix+"가", t0), true},
		{"했어", note("j-2", NoteTitle(DoneText), DoneText, t0), true},
		{"댓글", note("j-3", NoteTitle(CommentTitle), "봤다", t0), true},
		{"대기로 옮김", note("j-4", NoteTitle(MovePrefix+"대기"), MovePrefix+"대기", t0), true},
		{"진행 중으로 옮김", note("j-5", NoteTitle(MovePrefix+"진행 중"), MovePrefix+"진행 중", t0), true},
		{"사람 차례로 옮김(진입 자신)", note("j-6", NoteTitle(into), into, t0), false},
		{"손으로 쓴 노트(옛 길)", note("j-7", NoteMark+" 메모", "아무 글", t0), true},
		{"세션 노트", session, false},
		{"사람 노트 아님", note("j-9", "그냥 판단", "글", t0), false},
	}
	for _, c := range cases {
		if got := TurnResponse(c.j); got != c.want {
			t.Errorf("%s: TurnResponse = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestViewOfReadsOneSnapshot 는 상세 표지가 열 · 사람 상태 · 세대 · 이 세대의 동작 · 고른 보기를 같은 입력에서 읽는지 잰다. 고른
// 보기는 이 세대의 동작이 남긴 노트(HumanTurn.Note)에서만 읽는다.
func TestViewOfReadsOneSnapshot(t *testing.T) {
	t0 := time.Date(2026, 11, 23, 1, 0, 0, 0, time.UTC)
	won := note("j-1", ChoiceTitle("가"), ChoicePrefix+"가", t0)
	it := model.Item{ID: "a", State: model.ItemOpen, Labels: []string{"status:human-done"}}
	got := ViewOf(it, false, 3, model.HumanTurn{Turn: 7, Acted: ActChoose, Note: &won})
	want := View{Mark: Mark{Rev: 3, Column: ColumnHuman}, HumanState: HumanBack, Turn: 7, Acted: true, Chosen: "가"}
	if got != want {
		t.Errorf("ViewOf = %+v, want %+v", got, want)
	}
	// 다시 묻는 중(새 세대, 이 세대의 동작 없음)이면 고른 보기는 빈다.
	it.Labels = []string{"status:owner"}
	if got := ViewOf(it, false, 4, model.HumanTurn{Turn: 9}); got.Chosen != "" || got.Turn != 9 || got.Acted ||
		got.HumanState != HumanTodo || got.Rev != 4 {
		t.Errorf("다시 묻는 중의 ViewOf = %+v", got)
	}
	// 옛 길이 고르기 노트만 쓰고 꼬리표에서 실패한 반쪽: 꼬리표는 아직 사람 차례지만 이 세대의 고르기가 남았다 - 고른 보기를 보인다.
	if got := ViewOf(it, false, 4, model.HumanTurn{Turn: 9, Acted: ActChoose, Note: &won}); got.Chosen != "가" || !got.Acted {
		t.Errorf("반쪽 고르기의 ViewOf = %+v", got)
	}
	// 이 세대의 동작이 했어면 고른 보기는 빈다(노트가 고르기 꼴이 아니다).
	done := note("j-2", NoteTitle(DoneText), DoneText, t0)
	if got := ViewOf(it, false, 4, model.HumanTurn{Turn: 9, Acted: ActDone, Note: &done}); got.Chosen != "" || !got.Acted {
		t.Errorf("반쪽 했어의 ViewOf = %+v", got)
	}
	// 고르기 기록인데 노트를 모르면(노트 없이 이어 남긴 기록) 고른 보기는 빈다 - 지난 노트로 메우지 않는다.
	if got := ViewOf(it, false, 4, model.HumanTurn{Turn: 9, Acted: ActChoose}); got.Chosen != "" || !got.Acted {
		t.Errorf("노트 없는 고르기 기록의 ViewOf = %+v", got)
	}
	// 선점이 사람 차례를 이긴다(Column 과 같은 판정).
	if got := MarkOf(it, true, 5); got != (Mark{Rev: 5, Column: ColumnRunning}) {
		t.Errorf("선점된 카드의 MarkOf = %+v", got)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"rev":3,"column":"owner","human_state":"back","turn":7,"acted":true,"chosen":"가"}` {
		t.Errorf("View JSON = %s", b)
	}
}

// TestChoiceTitleClipsCodePoints 는 고르기 노트 제목이 보기를 80 코드 포인트에서 자르는지 잰다(board.py 의 choice[:80]).
func TestChoiceTitleClipsCodePoints(t *testing.T) {
	long := strings.Repeat("가", 81)
	if got, want := ChoiceTitle(long), NoteMark+" "+ChoicePrefix+strings.Repeat("가", 80); got != want {
		t.Errorf("ChoiceTitle(81자) = %q", got)
	} else if HumanNoteAct(note("j", got, ChoicePrefix+long, time.Time{})) != ActChoose {
		t.Errorf("자른 제목의 고르기 노트를 고르기로 못 읽는다")
	}
	if got := ChoiceTitle("나"); got != "[fdboard] 소유자 선택: 나" {
		t.Errorf("ChoiceTitle = %q", got)
	}
}

// TestMoveDeltaIgnoresSpelling 은 옮기기의 실제 몫이 붙은 꼬리표를 철자와 무관하게 「있다」로 재는지 본다(같은 열로 옮기면 쓰기 0).
func TestMoveDeltaIgnoresSpelling(t *testing.T) {
	cases := []struct {
		name   string
		labels []string
		to     string
		add    []string
		rm     []string
	}{
		{"옛 철자 사람 차례로 같은 열", []string{"status:owner", "x"}, ColumnHuman, []string{}, []string{}},
		{"새 철자 사람 차례로 같은 열", []string{"status:human"}, ColumnHuman, []string{}, []string{}},
		{"사람 차례에서 진행 중으로", []string{"status:owner-done"}, ColumnRunning, []string{"status:running"}, []string{"status:human-done"}},
		{"대기로: 붙은 것만 뺀다", []string{"status:running", "status:owner-ask"}, ColumnWaiting, []string{}, []string{"status:human-ask", "status:running"}},
		{"대기에서 대기로", []string{"x"}, ColumnWaiting, []string{}, []string{}},
	}
	for _, c := range cases {
		got := MoveLabels(c.to).Delta(c.labels)
		if !slices.Equal(got.Add, c.add) || !slices.Equal(got.Rm, c.rm) {
			t.Errorf("%s: Delta = %+v, want add %v rm %v", c.name, got, c.add, c.rm)
		}
	}
}
