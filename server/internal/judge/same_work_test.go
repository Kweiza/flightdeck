package judge

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"math/rand"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 같은 일의 갈래 표지(SameWorkNote)의 시험이다. 표지가 서는 꼴 · 안 서는 꼴(표), 그리고 표지가 겹침 · 처방을 바꾸지 않는다는 성질
// (같은 입력을 표지 재료 없이 돌린 결과와 맞대기)을 잰다.

func pref(id string) model.ItemRef { return model.ItemRef{Project: "p", Item: id} }

func claim(id, parent string) model.ClaimRef {
	c := model.ClaimRef{Item: pref(id)}
	if parent != "" {
		r := pref(parent)
		c.Parent = &r
	}
	return c
}

func TestSameWorkNoteTable(t *testing.T) {
	link := func(parent, child string) SameWorkLink { return SameWorkLink{Parent: pref(parent), Child: pref(child)} }
	other := model.ItemRef{Project: "q", Item: "P"}
	cases := []struct {
		name         string
		mine, theirs []model.ClaimRef
		want         []SameWorkLink
	}{
		{"내가 자식, 상대가 부모", []model.ClaimRef{claim("C1", "P")}, []model.ClaimRef{claim("P", "")}, []SameWorkLink{link("P", "C1")}},
		{"내가 부모, 상대가 자식", []model.ClaimRef{claim("P", "")}, []model.ClaimRef{claim("C1", "P")}, []SameWorkLink{link("P", "C1")}},
		{"형제끼리(아무도 부모를 안 쥠)", []model.ClaimRef{claim("C1", "P")}, []model.ClaimRef{claim("C2", "P")}, nil},
		{"상대가 무관한 Q 를 함께 쥠 - 표지는 사실 그대로", []model.ClaimRef{claim("C1", "P")}, []model.ClaimRef{claim("P", ""), claim("Q", "")},
			[]SameWorkLink{link("P", "C1")}},
		{"같은 카드를 두 쪽이 쥠(가상 선점) - 부모 ↔ 부모 아님", []model.ClaimRef{claim("P", "")}, []model.ClaimRef{claim("P", "")}, nil},
		{"두 쪽에 함께 있는 카드는 재료에서 빠진다", []model.ClaimRef{claim("C1", "P"), claim("P", "")}, []model.ClaimRef{claim("P", "")}, nil},
		{"상대 쪽에서도 두 쪽에 함께 있는 카드는 빠진다", []model.ClaimRef{claim("P", "")}, []model.ClaimRef{claim("P", ""), claim("C1", "P")}, nil},
		{"부모 좌표의 프로젝트가 다르면 아니다", []model.ClaimRef{{Item: pref("C1"), Parent: &other}}, []model.ClaimRef{claim("P", "")}, nil},
		{"다른 프로젝트의 부모", []model.ClaimRef{{Item: model.ItemRef{Project: "q", Item: "C1"}, Parent: &model.ItemRef{Project: "p", Item: "P"}}},
			[]model.ClaimRef{claim("P", "")}, []SameWorkLink{{Parent: pref("P"), Child: model.ItemRef{Project: "q", Item: "C1"}}}},
		{"자식 둘은 좌표 순, 겹친 표지는 하나로", []model.ClaimRef{claim("C3", "P"), claim("C1", "P"), claim("C1", "P")}, []model.ClaimRef{claim("P", "")},
			[]SameWorkLink{link("P", "C1"), link("P", "C3")}},
		{"재료가 없다", nil, []model.ClaimRef{claim("P", "")}, nil},
		{"상대 재료가 없다", []model.ClaimRef{claim("C1", "P")}, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := SameWorkNote(c.mine, c.theirs); !slices.Equal(got, c.want) {
				t.Fatalf("표지 = %+v (기대 %+v)", got, c.want)
			}
		})
	}
}

// mineClaims 는 요청자 · 같은 대화 카드의 선점과 이번 호출의 항목만 합친다 - 남의 카드 선점은 내 쪽이 아니다.
func TestMineClaimsIsTheConversationPlusThisCall(t *testing.T) {
	live := []LiveSession{
		{ID: "me", CCSessionID: "cc", Claims: []model.ClaimRef{claim("A", "")}},
		{ID: "twin", CCSessionID: "cc", Claims: []model.ClaimRef{claim("B", "")}},
		{ID: "other", CCSessionID: "cc-o", Claims: []model.ClaimRef{claim("Z", "")}},
	}
	got := mineClaims(live, "me", "cc", []model.Item{{Project: "p", ID: "C", Parent: &model.ItemRef{Project: "p", Item: "P"}}})
	want := []model.ClaimRef{claim("A", ""), claim("B", ""), claim("C", "P")}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("내 쪽 = %+v (기대 %+v)", got, want)
	}
}

// stripNotes 는 겹침의 표지 칸만 비운 사본이다.
func stripNotes(os []Overlap) []Overlap {
	if os == nil {
		return nil
	}
	out := make([]Overlap, len(os))
	for i, o := range os {
		o.SameWork = nil
		out[i] = o
	}
	return out
}

// withoutClaims 는 live 의 표지 재료만 비운 사본이다.
func withoutClaims(live []LiveSession) []LiveSession {
	out := make([]LiveSession, len(live))
	for i, s := range live {
		s.Claims = nil
		out[i] = s
	}
	return out
}

// ★ 핵심 성질: 표지는 아무것도 숨기지 않는다. 리뷰가 든 숨김 꼴 다섯(형제 P+C2 ↔ C1 · 요청자가 부모 · 남이 쥔 카드 이중 · 훅 밖
// git 편집 · 선점과 발자국의 스냅숏 틈)을 판정 입력으로 세우고, 표지 재료를 넣은 결과에서 표지 칸만 뺀 것이 재료 없이 돌린 결과
// (표지가 없던 때 - 앞 판의 겹침)와 바이트까지 같은지 잰다. 다섯 꼴 모두 겹침이 실제로 나야 한다.
func TestSameWorkNoteHidesNothingInTheReviewedShapes(t *testing.T) {
	c1 := model.Item{Project: "p", ID: "C1", Paths: []string{"src/a.go"}, Parent: &model.ItemRef{Project: "p", Item: "P"}}
	cases := []struct {
		name   string
		paths  []string
		live   []LiveSession
		inCall []model.Item
		self   string
	}{
		{"형제 P+C2 ↔ C1: K 가 P(src/)와 고친 C2(src/a.go)를 함께 쥠", c1.Paths, []LiveSession{
			{ID: "W", CCSessionID: "cc-w"},
			{ID: "K", CCSessionID: "cc-k", Paths: []string{"src/", "doc/x.md"}, Claims: []model.ClaimRef{claim("P", ""), claim("C2", "P")}},
		}, []model.Item{c1}, "W"},
		{"요청자가 부모: K 가 P 를 고쳐 docs/ 를 더함, 실제로 고친 src/a.go 는 K 의 발자국", []string{"src/", "docs/"}, []LiveSession{
			{ID: "K", CCSessionID: "cc-k", Paths: []string{"src/", "src/a.go"}, Claims: []model.ClaimRef{claim("P", "")}},
			{ID: "W", CCSessionID: "cc-w", Paths: []string{"src/a.go"}, Claims: []model.ClaimRef{claim("C1", "P")}},
		}, nil, "K"},
		{"남이 쥔 카드 이중: 안 쥔 B 가 A 가 쥔 P 를 고침", []string{"src/"}, []LiveSession{
			{ID: "B", CCSessionID: "cc-b", Claims: []model.ClaimRef{claim("C1", "P")}},
			{ID: "A", CCSessionID: "cc-a", Paths: []string{"src/", "src/a.go"}, Claims: []model.ClaimRef{claim("P", "")}},
		}, nil, "B"},
		{"훅 밖 git 편집: 부모 쪽 미커밋 src/a.go 가 경로에만 있다", c1.Paths, []LiveSession{
			{ID: "W", CCSessionID: "cc-w"},
			{ID: "K", CCSessionID: "cc-k", Paths: []string{"src/", "src/a.go"}, Claims: []model.ClaimRef{claim("P", "")},
				Delta: map[string]model.LineDelta{"src/a.go": {Added: 3}}},
		}, []model.Item{c1}, "W"},
		{"스냅숏 틈: 선점은 반납 뒤(P 만), 발자국은 반납 전(Q 의 x/ 와 편집)", []string{"src/a.go", "x/y"}, []LiveSession{
			{ID: "W", CCSessionID: "cc-w"},
			{ID: "K", CCSessionID: "cc-k", Paths: []string{"src/", "x/", "src/a.go"}, Claims: []model.ClaimRef{claim("P", "")}},
		}, []model.Item{c1}, "W"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := OverlapsWithLive(c.paths, c.live, c.self, "cc-"+strings.ToLower(c.self), c.inCall)
			want := OverlapsWithLive(c.paths, withoutClaims(c.live), c.self, "cc-"+strings.ToLower(c.self), nil)
			if len(want) == 0 {
				t.Fatal("전제가 깨졌다 - 이 꼴은 표지가 없던 때 겹침이 나야 한다")
			}
			if !reflect.DeepEqual(stripNotes(got), want) {
				t.Fatalf("표지 재료가 겹침을 바꿨다:\n 재료 있음 %+v\n 재료 없음 %+v", got, want)
			}
		})
	}
}

// 같은 성질을 무작위 입력으로 넓힌다: 경로 · 선점 · 부모 · 대화 · 이번 호출 항목을 섞어도 표지 칸 밖은 재료 없이 돌린 결과와 같고, 표지가
// 실제로 서는 입력이 섞여 있다(성질이 빈 표지로 지나가지 않게).
func TestSameWorkNoteNeverChangesOverlapsRandomized(t *testing.T) {
	r := rand.New(rand.NewSource(20261203))
	pool := []string{"src/", "src/a.go", "src/b.go", "doc/", "doc/x.md", "x/y", "a.go"}
	items := []string{"P", "C1", "C2", "C3", "Q"}
	pick := func(xs []string, n int) []string {
		var out []string
		for range n {
			out = append(out, xs[r.Intn(len(xs))])
		}
		return out
	}
	randClaims := func() []model.ClaimRef {
		var out []model.ClaimRef
		for _, id := range pick(items, r.Intn(3)) {
			parent := ""
			if id != "P" && id != "Q" && r.Intn(4) > 0 {
				parent = "P"
			}
			out = append(out, claim(id, parent))
		}
		return out
	}
	noted := 0
	for i := range 2000 {
		var live []LiveSession
		for j := range 1 + r.Intn(4) {
			live = append(live, LiveSession{ID: fmt.Sprintf("s%d", j), CCSessionID: fmt.Sprintf("cc%d", r.Intn(3)),
				Paths: pick(pool, r.Intn(4)), Claims: randClaims()})
		}
		var inCall []model.Item
		if r.Intn(2) == 0 {
			inCall = []model.Item{{Project: "p", ID: "C1", Parent: &model.ItemRef{Project: "p", Item: "P"}}}
		}
		paths := pick(pool, 1+r.Intn(3))
		got := OverlapsWithLive(paths, live, "s0", live[0].CCSessionID, inCall)
		want := OverlapsWithLive(paths, withoutClaims(live), "s0", live[0].CCSessionID, nil)
		if !reflect.DeepEqual(stripNotes(got), want) {
			t.Fatalf("입력 %d: 표지 재료가 겹침을 바꿨다:\n 재료 있음 %+v\n 재료 없음 %+v", i, got, want)
		}
		for _, o := range got {
			if len(o.SameWork) > 0 {
				noted++
			}
		}
	}
	if noted == 0 {
		t.Fatal("표지가 한 번도 안 섰다 - 성질이 빈 표지로 지나갔다")
	}
}

// 턴 끝 처방(「조율하라」)은 표지 재료를 안 본다 - 같은 입력에서 재료가 있든 없든 처방이 같다.
func TestOverlapPrescriptionsIgnoreSameWork(t *testing.T) {
	in := PrescribeInput{SessionID: "W", SelfCC: "cc-w", TurnPaths: []string{"src/a.go"}, Others: []LiveSession{
		{ID: "K", CCSessionID: "cc-k", Paths: []string{"src/"}, Claims: []model.ClaimRef{claim("P", "")}},
		{ID: "W", CCSessionID: "cc-w", Claims: []model.ClaimRef{claim("C1", "P")}},
	}}
	got := overlapPrescriptions(in)
	bare := in
	bare.Others = withoutClaims(in.Others)
	if want := overlapPrescriptions(bare); len(got) != 1 || !reflect.DeepEqual(got, want) {
		t.Fatalf("처방 = %+v (재료 없이 %+v, 부모 선언과 겹친 턴은 처방 1)", got, want)
	}
}

// 소스 감사: 표지 함수를 부르는 자리는 OverlapsWithLive 하나이고, 겹침의 표지 칸(.SameWork)을 만지는 함수는 그것과 화면 렌더뿐이다 - 표지로
// 겹침을 거르거나 세는 자리가 새로 생기면 빨개진다. 개수는 모듈의 비시험 소스 전부에서 찾는다.
func TestSameWorkNoteOnlyAnnotates(t *testing.T) {
	allowed := map[string]bool{
		"judge.OverlapsWithLive":   true, // 표지를 다는 단 한 자리
		"mcpsrv.countSameWork":     true, // 화면: 「그중 같은 일의 갈래 M」
		"mcpsrv.renderOverlapLine": true, // 화면: 겹침 줄 옆 표지
	}
	callers, touchers := map[string]bool{}, map[string]bool{}
	fset := token.NewFileSet()
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == "testdata" || strings.HasPrefix(d.Name(), ".")) && path != root {
			return filepath.SkipDir
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		af, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range af.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			name := af.Name.Name + "." + fn.Name.Name
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.CallExpr:
					switch f := x.Fun.(type) {
					case *ast.Ident:
						if f.Name == "SameWorkNote" {
							callers[name] = true
						}
					case *ast.SelectorExpr:
						if f.Sel.Name == "SameWorkNote" {
							callers[name] = true
						}
					}
				case *ast.SelectorExpr:
					if x.Sel.Name == "SameWork" {
						touchers[name] = true
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(callers, map[string]bool{"judge.OverlapsWithLive": true}) {
		t.Errorf("SameWorkNote 를 부르는 자리 = %v - 표지는 OverlapsWithLive 한 자리에서만 단다", callers)
	}
	for name := range touchers {
		if !allowed[name] {
			t.Errorf("%s 가 겹침의 표지 칸(.SameWork)을 만진다 - 표지로 겹침을 거르거나 세면 안 된다. 화면 표시 전용이면 이 시험의 목록에 적어라", name)
		}
	}
	for name := range allowed {
		if !touchers[name] {
			t.Errorf("%s 가 표지 칸을 안 만진다 - 시험의 목록이 낡았다", name)
		}
	}
}
