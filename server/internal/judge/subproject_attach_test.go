package judge

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

func sub(name string, paths ...string) model.Subproject {
	return model.Subproject{Name: name, Paths: paths}
}

func sp(name string) BranchRef { return BranchRef{Kind: BranchSubproject, Name: name} }
func mb(name string) BranchRef { return BranchRef{Kind: BranchMember, Name: name} }

// attachText 는 결과 하나를 한 줄로 접는다 - 표의 기대와 실패 메시지가 같은 꼴을 본다.
func attachText(a SubprojectAttach) string {
	var b strings.Builder
	if a.Branch != nil {
		fmt.Fprintf(&b, "%s:%s", a.Branch.Kind, a.Branch.Name)
	} else {
		b.WriteString("몫")
	}
	fmt.Fprintf(&b, " %s", a.Why)
	if a.Pinned {
		b.WriteString(" pinned")
	}
	if len(a.Span) > 0 {
		var s []string
		for _, r := range a.Span {
			s = append(s, r.Kind+":"+r.Name)
		}
		fmt.Fprintf(&b, " [%s]", strings.Join(s, ","))
	}
	if a.SpanMore > 0 {
		fmt.Fprintf(&b, " +%d", a.SpanMore)
	}
	if a.PinLost != nil {
		fmt.Fprintf(&b, " lost{%s,%s}", a.PinLost.Name, a.PinLost.Why)
	}
	return b.String()
}

// 붙이기 표 한 장. 정의 board · hooks · cli 에 명부는 사례마다 루트(멤버 api=services/api, web=web) · 워크스페이스 아님 · 멤버
// 프로젝트다. 갈래 목록은 서브 프로젝트(이름순) 먼저, 멤버(id 순) 뒤다.
func TestAttachOfTable(t *testing.T) {
	base := []model.Subproject{sub("board", "board", "server/internal/board"), sub("hooks", "hooks"), sub("cli", "server/cmd/fd")}
	root := Roster{Root: "p", Members: map[string]string{"api": "services/api", "web": "web"}}
	twelve := []model.Subproject{}
	var all []string
	for i := range 12 {
		n := fmt.Sprintf("s%02d", i)
		twelve = append(twelve, sub(n, "d/"+n))
		all = append(all, "d/"+n+"/x")
	}
	cases := []struct {
		name   string
		defs   []model.Subproject
		roster Roster
		paths  []string
		pin    string
		want   string
	}{
		{"1 한 범위 안", base, Roster{}, []string{"server/internal/board/view.go"}, "", "subproject:board inside"},
		{"2 한 정의의 두 범위", base, Roster{}, []string{"server/internal/board/a.go", "board/b.py"}, "", "subproject:board inside"},
		{"3 범위 자신", base, Roster{}, []string{"hooks"}, "", "subproject:hooks inside"},
		{"4 두 범위 걸침", base, Roster{}, []string{"server/internal/board/a.go", "hooks/x.sh"}, "", "몫 span [subproject:board,subproject:hooks]"},
		{"5 범위보다 넓음", base, Roster{}, []string{"server"}, "", "몫 wider [subproject:board,subproject:cli]"},
		{"6 넓음 + 안", base, Roster{}, []string{"server", "hooks/x"}, "", "몫 wider [subproject:board,subproject:cli,subproject:hooks]"},
		{"7 범위 밖", base, Roster{}, []string{"README.md"}, "", "몫 outside"},
		{"8 안 + 밖", base, Roster{}, []string{"hooks/x", "README.md"}, "", "몫 outside [subproject:hooks]"},
		{"9 빈 paths", base, Roster{}, nil, "", "몫 no_paths"},
		{"10 공백뿐", base, Roster{}, []string{"  ", ""}, "", "몫 no_paths"},
		{"11 저장소 전체", base, Roster{}, []string{"."}, "", "몫 wider [subproject:board,subproject:cli,subproject:hooks]"},
		{"11b ./ 도 저장소 전체", base, Roster{}, []string{"./"}, "", "몫 wider [subproject:board,subproject:cli,subproject:hooks]"},
		{"12 마디 경계", base, Roster{}, []string{"server/internal/boardx/a.go"}, "", "몫 outside"},
		{"13 대소문자", base, Roster{}, []string{"Hooks/x"}, "", "몫 outside"},
		{"14 절대경로", base, Roster{}, []string{"/hooks/x"}, "", "몫 outside"},
		{"15 .. 성분", base, Roster{}, []string{"hooks/../server/internal/board/a.go"}, "", "몫 outside"},
		{"16 글롭 글자 안", base, Roster{}, []string{"hooks/*.sh"}, "", "subproject:hooks inside"},
		{"16b 글롭 글자 밖", base, Roster{}, []string{"*.sh"}, "", "몫 outside"},
		{"17 사람 고정", base, Roster{}, []string{"server/internal/board/a.go"}, "hooks", "subproject:hooks pinned pinned"},
		{"18 고정 + 빈 paths", base, Roster{}, nil, "board", "subproject:board pinned pinned"},
		{"19 정의에서 사라진 고정", base, Roster{}, []string{"hooks/x"}, "gone", "subproject:hooks inside lost{gone,gone}"},
		{"20 가려진 이름으로 고정", append(slices.Clone(base), sub("web", "site")), root, []string{"hooks/x"}, "web", "subproject:hooks inside lost{web,shadowed}"},
		{"21 명부와 겹쳐 가려짐(자리)", append(slices.Clone(base), sub("svc", "services")), root, []string{"services/other/x"}, "", "몫 outside"},
		{"22 같은 정의, 멤버 자리 안", append(slices.Clone(base), sub("svc", "services")), root, []string{"services/api/x"}, "", "member:api inside"},
		{"23 명부와 겹쳐 가려짐(이름)", append(slices.Clone(base), sub("web", "site")), root, []string{"site/x"}, "", "몫 outside"},
		{"24 멤버 자리 자신", base, root, []string{"services/api"}, "", "member:api inside"},
		{"25 멤버 + 범위", base, root, []string{"services/api/x", "hooks/y"}, "", "몫 span [subproject:hooks,member:api]"},
		{"26 멤버 프로젝트(귀속 끔)", []model.Subproject{sub("svcs", "services")}, Roster{Root: "r", Members: map[string]string{"p": "pkg/p", "api": "services/api"}}, []string{"services/api/x"}, "", "subproject:svcs inside"},
		{"27 루트 밖 멤버", base, Roster{Root: "p", Members: map[string]string{"other": "../other"}}, []string{"other/x"}, "", "몫 outside"},
		{"27b 루트 밖 멤버(정의 없음)", nil, Roster{Root: "p", Members: map[string]string{"other": "../other"}}, []string{"other/x"}, "", "몫 none"},
		{"28 중첩 멤버", nil, Roster{Root: "p", Members: map[string]string{"a": "a", "ab": "a/b"}}, []string{"a/b/x"}, "", "member:ab inside"},
		{"28b 중첩 멤버 자리 자신", nil, Roster{Root: "p", Members: map[string]string{"a": "a", "ab": "a/b"}}, []string{"a/b"}, "", "member:ab inside"},
		{"28c 바깥 멤버 안 · 안쪽 자리 밖", nil, Roster{Root: "p", Members: map[string]string{"a": "a", "ab": "a/b"}}, []string{"a/c"}, "", "member:a inside"},
		// 바깥 멤버 자리 자신은 안쪽 자리보다 넓다 - 손으로 겹친 정의(30b)와 같은 규칙이다.
		{"28d 중첩 멤버의 바깥 자리 자신", nil, Roster{Root: "p", Members: map[string]string{"a": "a", "ab": "a/b"}}, []string{"a"}, "", "몫 wider [member:a,member:ab]"},
		{"29 정의 없음", nil, Roster{}, []string{"x"}, "", "몫 none"},
		{"29b 정의 없음 + 빈 paths", nil, Roster{}, nil, "", "몫 none"},
		{"29c 멤버만 있고 루트 파일", nil, root, []string{"README.md"}, "", "몫 none"},
		{"29d 멤버만 있고 빈 paths", nil, root, nil, "", "몫 none"},
		{"30 손으로 겹친 정의(방어)", []model.Subproject{sub("x", "a"), sub("y", "a/b")}, Roster{}, []string{"a/b/c"}, "", "몫 span [subproject:x,subproject:y]"},
		{"30b 손으로 겹친 정의, 바깥 자리", []model.Subproject{sub("x", "a"), sub("y", "a/b")}, Roster{}, []string{"a"}, "", "몫 wider [subproject:x,subproject:y]"},
		{"31 걸침 상한", twelve, Roster{}, all, "", "몫 span [subproject:s00,subproject:s01,subproject:s02,subproject:s03,subproject:s04,subproject:s05,subproject:s06,subproject:s07] +4"},
		{"멤버의 조상 경로", base, root, []string{"services"}, "", "몫 wider [member:api]"},
		{"정의 없이 멤버만 있을 때 .", nil, root, []string{"."}, "", "몫 wider [member:api,member:web]"},
		{"이름 + 자리 동시 가려짐", append(slices.Clone(base), sub("api", "services/api/v2")), root, []string{"services/api/v2/x"}, "", "member:api inside"},
		{"이름 + 자리 동시 가려짐으로 고정", append(slices.Clone(base), sub("api", "services/api/v2")), root, []string{"hooks/x"}, "api", "subproject:hooks inside lost{api,shadowed}"},
		{"같은 자리 두 멤버는 id 사전순 첫째", nil, Roster{Root: "p", Members: map[string]string{"api-b": "svc", "api-a": "svc"}}, []string{"svc/x"}, "", "member:api-a inside"},
		{"같은 자리 두 멤버의 조상", nil, Roster{Root: "p", Members: map[string]string{"api-b": "svc/x", "api-a": "svc/x"}}, []string{"svc"}, "", "몫 wider [member:api-a]"},
		{"정리하면 멤버로 들어가는 .. 는 밖", base, root, []string{"other/../services/api/x"}, "", "몫 outside"},
		{"멤버 자리의 절대경로는 밖", base, root, []string{"/services/api/x"}, "", "몫 outside"},
		{"루트 밖 멤버 .. 는 밖", nil, Roster{Root: "p", Members: map[string]string{"api": "services/api", "out": "../out"}}, []string{"../out/x"}, "", "몫 none"},
		{"고정은 멤버 이름을 못 붙인다", base, root, []string{"hooks/x"}, "api", "subproject:hooks inside lost{api,gone}"},
	}
	for _, c := range cases {
		s := SubprojectScopeOf("p", c.roster, c.defs)
		got := attachText(AttachOf(c.paths, c.pin, s))
		if got != c.want {
			t.Errorf("%s: %q 여야 한다, %q 를 받았다", c.name, c.want, got)
		}
	}
}

// 32 결정성: 경로 순서 · 정의 순서를 뒤집어도, 같은 입력을 두 번 불러도 결과가 같다.
func TestSubprojectOfDeterministic(t *testing.T) {
	root := Roster{Root: "p", Members: map[string]string{"api": "services/api", "web": "web", "api2": "services/api"}}
	defs := []model.Subproject{sub("board", "board", "server/internal/board"), sub("hooks", "hooks"), sub("cli", "server/cmd/fd")}
	inputs := [][]string{
		{"server/internal/board/a.go", "hooks/x.sh"},
		{"services/api/x", "hooks/y"},
		{"server", "hooks/x", "web/a", "README.md"},
	}
	for _, paths := range inputs {
		want := attachText(SubprojectOf(paths, SubprojectScopeOf("p", root, defs)))
		rev := slices.Clone(paths)
		slices.Reverse(rev)
		rdefs := slices.Clone(defs)
		slices.Reverse(rdefs)
		for range 20 {
			if got := attachText(SubprojectOf(rev, SubprojectScopeOf("p", root, rdefs))); got != want {
				t.Fatalf("%v: 순서를 뒤집으니 %q → %q", paths, want, got)
			}
		}
	}
}

// SubprojectScopeOf 표: 이름 가려짐 · 자리 가려짐(루트일 때만) · 멤버 프로젝트는 자리 비교 안 함 · 루트 밖 멤버는 안 잰다.
func TestSubprojectScopeOf(t *testing.T) {
	root := Roster{Root: "p", Members: map[string]string{"api": "services/api", "out": "../out", "web": "web"}}
	defs := []model.Subproject{sub("zeta", "z"), sub("web", "site"), sub("svc", "services"), sub("out", "o"), sub("p", "pp"),
		sub("outdir", "../out-ish"), sub("alpha", "a")}
	s := SubprojectScopeOf("p", root, defs)
	var live []string
	for _, d := range s.Live {
		live = append(live, d.Name)
	}
	if got := strings.Join(live, ","); got != "alpha,outdir,zeta" {
		t.Errorf("Live = %s", got)
	}
	want := []SubprojectShadow{{Name: "out", Code: SubprojectNameTaken}, {Name: "p", Code: SubprojectNameTaken},
		{Name: "svc", Code: SubprojectMemberOverlap, Member: "api"}, {Name: "web", Code: SubprojectNameTaken}}
	if !slices.Equal(s.Shadowed, want) {
		t.Errorf("Shadowed = %+v", s.Shadowed)
	}
	if got := strings.Join(s.Members(), ","); got != "api,web" {
		t.Errorf("Members = %s(루트 밖 멤버는 자리가 없다)", got)
	}
	if s.Branches() != 5 {
		t.Errorf("Branches = %d", s.Branches())
	}
	// 멤버 프로젝트 쪽: 이름 충돌은 보지만 자리는 안 잰다(루트 좌표다), 멤버 갈래도 없다.
	m := SubprojectScopeOf("api", root, []model.Subproject{sub("svc", "services"), sub("web", "w"), sub("p", "x")})
	if len(m.Live) != 1 || m.Live[0].Name != "svc" || len(m.Shadowed) != 2 || len(m.Members()) != 0 {
		t.Errorf("멤버 프로젝트 = Live %+v Shadowed %+v Members %v", m.Live, m.Shadowed, m.Members())
	}
	// 워크스페이스가 아니면 프로젝트 키만 이름 충돌이다.
	n := SubprojectScopeOf("p", Roster{}, []model.Subproject{sub("p", "x"), sub("q", "y")})
	if len(n.Live) != 1 || n.Live[0].Name != "q" || len(n.Shadowed) != 1 {
		t.Errorf("워크스페이스 아님 = Live %+v Shadowed %+v", n.Live, n.Shadowed)
	}
	// PinTarget: 살아 있음 · 가려짐 · 없음.
	if sh, ok := s.PinTarget("alpha"); !ok || sh != nil {
		t.Errorf("alpha 는 받는다")
	}
	if sh, ok := s.PinTarget("svc"); ok || sh == nil || sh.Code != SubprojectMemberOverlap {
		t.Errorf("svc 는 가려졌다: %+v %v", sh, ok)
	}
	if sh, ok := s.PinTarget("nope"); ok || sh != nil {
		t.Errorf("nope 은 없다: %+v %v", sh, ok)
	}
}

// 속성: 무작위 명부 · 정의 200 벌에서 「Shadowed 에 든다 ⇔ CheckSubprojectWrite(set) 가 name_taken · member_overlap」. 쓸 때 막는
// 것과 나중에 가려지는 것이 한 판정이다.
func TestSubprojectShadowMatchesWriteRefusal(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	seg := []string{"a", "b", "c", "svc", "web"}
	randPath := func() string {
		n := 1 + rng.Intn(3)
		var c []string
		for range n {
			c = append(c, seg[rng.Intn(len(seg))])
		}
		return strings.Join(c, "/")
	}
	names := []string{"p", "r", "m1", "m2", "x", "y", "z"}
	for trial := range 200 {
		roster := Roster{}
		if rng.Intn(3) > 0 {
			roster.Root = []string{"p", "r"}[rng.Intn(2)]
			roster.Members = map[string]string{}
			for _, id := range []string{"m1", "m2", "p", "r"} {
				if id != roster.Root && rng.Intn(2) == 0 {
					mp := randPath()
					if rng.Intn(5) == 0 {
						mp = "../" + mp
					}
					roster.Members[id] = mp
				}
			}
		}
		var defs []model.Subproject
		used := map[string]bool{}
		for range 1 + rng.Intn(5) {
			nm := names[rng.Intn(len(names))]
			if used[nm] {
				continue
			}
			used[nm] = true
			defs = append(defs, sub(nm, randPath()))
		}
		s := SubprojectScopeOf("p", roster, defs)
		for _, d := range defs {
			r := CheckSubprojectWrite(model.SubprojectSet, d.Name, d.Paths, "p", roster, nil)
			clash := r != nil && (r.Code == SubprojectNameTaken || r.Code == SubprojectMemberOverlap)
			_, live := s.PinTarget(d.Name)
			if clash == live {
				t.Fatalf("벌 %d: %s %v 명부 %+v - 쓰기 거절 %v, 갈래 살아 있음 %v", trial, d.Name, d.Paths, roster, r, live)
			}
		}
	}
}

// AttributePath(발자국)와 붙이기는 같은 자리 목록 · 같은 고르기를 쓴다: 같은 자리 두 id 면 사전순 첫째, 가장 긴 자리가 이긴다.
func TestAttributePathSeatTie(t *testing.T) {
	r := Roster{Root: "p", Members: map[string]string{"api-b": "svc", "api-a": "svc", "deep": "svc/inner"}}
	for range 20 {
		if id, rel, ok := r.AttributePath("svc/x.go"); !ok || id != "api-a" || rel != "x.go" {
			t.Fatalf("svc/x.go = %s %s %v", id, rel, ok)
		}
	}
	if id, rel, ok := r.AttributePath("svc/inner/y.go"); !ok || id != "deep" || rel != "y.go" {
		t.Fatalf("svc/inner/y.go = %s %s %v", id, rel, ok)
	}
	if _, _, ok := r.AttributePath("svc"); ok {
		t.Fatalf("멤버 자리 자신은 발자국에서 안 접는다")
	}
}

// BranchRef · SubprojectAttach 의 JSON 은 소문자 키다(다른 응답과 같은 결).
func TestSubprojectAttachJSON(t *testing.T) {
	a := SubprojectAttach{Why: AttachSpan, Span: []BranchRef{sp("hooks"), mb("api")}, SpanMore: 2, PinLost: &PinLost{Name: "x", Why: PinGone}}
	b, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"why":"span","span":[{"kind":"subproject","name":"hooks"},{"kind":"member","name":"api"}],"span_more":2,"pin_lost":{"name":"x","why":"gone"}}`
	if string(b) != want {
		t.Errorf("JSON = %s", b)
	}
	p, _ := json.Marshal(SubprojectAttach{Branch: &BranchRef{Kind: BranchSubproject, Name: "board"}, Pinned: true, Why: AttachPinned})
	if string(p) != `{"branch":{"kind":"subproject","name":"board"},"pinned":true,"why":"pinned"}` {
		t.Errorf("JSON = %s", p)
	}
}

// 상한 근처: 정의 100 × 범위 32 에 카드 1000 장 × 경로 100 개. 스냅숏 한 번 색인, 카드마다 AttachOf.
func BenchmarkAttachOf1000x100(b *testing.B) {
	var defs []model.Subproject
	for i := range SubprojectMaxDefs {
		var ps []string
		for j := range SubprojectMaxPaths {
			ps = append(ps, fmt.Sprintf("area%02d/mod%02d", i, j))
		}
		defs = append(defs, sub(fmt.Sprintf("s%03d", i), ps...))
	}
	roster := Roster{Root: "p", Members: map[string]string{"api": "services/api", "web": "web"}}
	cards := make([][]string, 1000)
	for c := range cards {
		for k := range 100 {
			cards[c] = append(cards[c], fmt.Sprintf("area%02d/mod%02d/file%03d.go", (c+k)%120, k%40, k))
		}
	}
	b.ReportAllocs()
	b.ResetTimer()
	var bytes int
	for range b.N {
		s := SubprojectScopeOf("p", roster, defs)
		bytes = 0
		for _, paths := range cards {
			a := AttachOf(paths, "", s)
			bytes += len(a.Span)
		}
	}
	b.ReportMetric(float64(bytes), "span-refs/op")
}
