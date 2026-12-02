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
		t.Run("github_url/"+c.Remote, func(t *testing.T) { sameJSON(t, GithubURL(c.Remote), c.Want) })
	}
	for _, c := range tb.Card {
		t.Run("card/"+c.Name, func(t *testing.T) { sameJSON(t, CardOf(c.Item, c.Claimed, c.Bases), c.Want) })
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
