package service

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 갈래(서브 프로젝트 붙이기)는 **읽는 화면의 축**이다: show · 보드 · 서브 프로젝트 목록 · 고정 쓰기 응답만 그것을 계산하고, 겹침 ·
// 선점 · 레인 · 추천 판정은 갈래도 고정도 안 받는다. 이 시험은 그 경계를 소스로 잰다(호출 그래프 · 칸 출현) - 누가 pick 이나
// overlap 에서 judge.AttachOf 를 부르거나 item.SubprojectPin 을 읽으면 그 파일 이름으로 빨갛다.

// branchCallees 는 갈래 판정의 순수 함수 셋이다.
var branchCallees = map[string]bool{"SubprojectScopeOf": true, "SubprojectOf": true, "AttachOf": true}

// branchCallers 는 그 셋을 불러도 되는 파일이다(server 기준). judge 안의 몸통과 service 의 두 이음매, 그리고 서브 프로젝트 낡음
// (judge.SubprojectDrift 와 그 원장 · git 재료를 모으는 service 쪽)이다 - 낡음은 같은 정의 · 명부 색인으로 「범위 · 자리가 덮는가」를
// 재는 읽기 표면(ls · doctor · 보드 JSON · 배너)이고, 그 결과는 겹침 · 선점 · 레인 · 추천 판정에 안 들어간다.
var branchCallers = []string{
	"internal/judge/subproject_attach.go",
	"internal/judge/subproject_drift.go",
	"internal/service/subproject_branch.go",
	"internal/service/subproject_health.go",
	"internal/service/subproject_pin.go",
	// 사람이 맡긴 일(ask)의 받는 계정 고르기 - 카드가 붙는 서브 프로젝트를 띄움 기록의 자리와 맞대는 읽기 재료다. 알림 행만 쓰고 겹침 ·
	// 선점 · 레인 · 추천 판정에는 안 들어간다.
	"internal/store/notification.go",
}

// branchHelperCallers 는 service 의 갈래 이음매(branchScope · tallyBranches · branchOfItem)를 불러도 되는 파일이다 - 읽는 화면
// (show · board · 서브 프로젝트 목록)과 고정 쓰기.
var branchHelperCallers = []string{
	"internal/service/board.go",
	"internal/service/show.go",
	"internal/service/subproject.go",
	"internal/service/subproject_branch.go",
	"internal/service/subproject_pin.go",
}

var branchHelpers = map[string]bool{"branchScope": true, "tallyBranches": true, "branchOfItem": true}

// pinReaders 는 항목의 고정 칸(model.Item.SubprojectPin)을 읽거나 쓰는 파일이다: 행을 읽는 store, 갈래 이음매, 고정 쓰기.
var pinReaders = []string{
	"internal/service/subproject_branch.go",
	"internal/service/subproject_pin.go",
	"internal/store/item.go",
}

// auditRoot 는 server 모듈 루트다. 좌표가 밀리면 아무것도 안 보며 초록이 되므로 go.mod 로 못박는다.
func auditRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("server 모듈 루트를 못 찾았다(%s): %v", root, err)
	}
	return root
}

// branchUses 는 시험 아닌 Go 파일마다 match 가 참인 노드가 있는 파일의 집합이다.
func branchUses(t *testing.T, match func(file string, n ast.Node) bool) map[string]bool {
	t.Helper()
	root := auditRoot(t)
	out := map[string]bool{}
	files := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if name := d.Name(); name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".") && p != root {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		files++
		ast.Inspect(f, func(n ast.Node) bool {
			if n != nil && match(rel, n) {
				out[rel] = true
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if files < 100 {
		t.Fatalf("Go 파일을 %d 개만 읽었다 - 좌표가 밀렸다", files)
	}
	return out
}

func outside(got map[string]bool, allowed []string) []string {
	var bad []string
	for _, f := range slices.Sorted(maps.Keys(got)) {
		if !slices.Contains(allowed, f) {
			bad = append(bad, f)
		}
	}
	return bad
}

func TestBranchJudgeIsCalledOnlyByReadSurfaces(t *testing.T) {
	got := branchUses(t, func(file string, n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return false
		}
		switch fn := c.Fun.(type) {
		case *ast.SelectorExpr:
			return branchCallees[fn.Sel.Name]
		case *ast.Ident: // judge 패키지 안의 호출
			return strings.HasPrefix(file, "internal/judge/") && branchCallees[fn.Name]
		}
		return false
	})
	if bad := outside(got, branchCallers); len(bad) > 0 {
		t.Errorf("갈래 판정(SubprojectScopeOf · SubprojectOf · AttachOf)을 읽는 화면 밖에서 부른다: %v", bad)
	}
	if !got["internal/service/subproject_branch.go"] || !got["internal/service/subproject_pin.go"] {
		t.Errorf("이음매 호출을 못 찾았다(%v) - 그물이 헛돈다", slices.Sorted(maps.Keys(got)))
	}

	helpers := branchUses(t, func(file string, n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return false
		}
		id, ok := c.Fun.(*ast.Ident)
		return ok && strings.HasPrefix(file, "internal/service/") && branchHelpers[id.Name]
	})
	if bad := outside(helpers, branchHelperCallers); len(bad) > 0 {
		t.Errorf("갈래 이음매(branchScope · tallyBranches · branchOfItem)를 읽는 화면 밖에서 부른다: %v", bad)
	}
	for _, f := range []string{"internal/service/board.go", "internal/service/show.go", "internal/service/subproject.go"} {
		if !helpers[f] {
			t.Errorf("%s 의 갈래 이음매 호출을 못 찾았다 - 그물이 헛돈다", f)
		}
	}
}

func TestSubprojectPinFieldStaysInItsFiles(t *testing.T) {
	got := branchUses(t, func(_ string, n ast.Node) bool {
		s, ok := n.(*ast.SelectorExpr)
		return ok && s.Sel.Name == "SubprojectPin"
	})
	if bad := outside(got, pinReaders); len(bad) > 0 {
		t.Errorf("항목의 고정 칸을 갈래 이음매 · 고정 쓰기 · 행 읽기 밖에서 만진다(겹침 · 선점 · 추천은 고정을 안 본다): %v", bad)
	}
	if len(got) != len(pinReaders) {
		t.Errorf("고정 칸을 만지는 파일 %v - 허용 목록 %v 가 낡았다", slices.Sorted(maps.Keys(got)), pinReaders)
	}
}

// 큰 명부: 루트 프로젝트에 멤버 200 자리 · 정의 50 × 범위 32 · 열린 카드 1000 장 × 경로 100 개(멤버 자리 · 범위 · 밖이 섞인다). 스냅숏
// 한 번 색인(judge.SubprojectScopeOf)하고 보드와 같은 집계(tallyBranches)로 보드 응답의 갈래 필드(BoardSubprojects)를 지어 그 JSON
// 바이트를 잰다 - 경로마다 멤버 자리를 다시 훑지 않는다(성분 나무 한 번). 보고하는 수는 갈래 필드 크기다(보드 응답 전체가 아니다).
func BenchmarkBoardSubprojectsLargeRoster(b *testing.B) {
	var defs []model.Subproject
	for i := range 50 {
		var ps []string
		for j := range judge.SubprojectMaxPaths {
			ps = append(ps, fmt.Sprintf("area%02d/mod%02d", i, j))
		}
		defs = append(defs, model.Subproject{Name: fmt.Sprintf("s%02d", i), Paths: ps})
	}
	var members []model.WorkspaceMember
	for i := range 200 {
		members = append(members, model.WorkspaceMember{Project: fmt.Sprintf("m%03d", i), Path: fmt.Sprintf("members/g%02d/m%03d", i%20, i)})
	}
	cards := make([]store.BranchCard, 1000)
	for c := range cards {
		cards[c].ID = fmt.Sprintf("card-%04d", c)
		for k := range 100 {
			var p string
			switch (c + k) % 3 {
			case 0:
				p = fmt.Sprintf("members/g%02d/m%03d/f%03d.go", (c+k)%200%20, (c+k)%200, k)
			case 1:
				p = fmt.Sprintf("area%02d/mod%02d/f%03d.go", (c+k)%60, k%40, k)
			default:
				p = fmt.Sprintf("docs/d%03d.md", k)
			}
			cards[c].Paths = append(cards[c].Paths, p)
		}
	}
	src := store.BranchSource{Defs: defs, Root: "p", Members: members}
	b.ReportAllocs()
	b.ResetTimer()
	var size int
	for range b.N {
		counts, attached := tallyBranches(branchScope("p", src), cards)
		raw, err := json.Marshal(BoardSubprojects{Cards: attached, SubprojectBranches: counts})
		if err != nil {
			b.Fatal(err)
		}
		size = len(raw)
	}
	b.ReportMetric(float64(size), "subprojects-field-bytes/op")
}
