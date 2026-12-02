package judge

import (
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 범위 정리는 **원문에서** 거절하고, 받은 것만 성분으로 접는다. `a/../b` 가 `b` 로 접혀 통과하면 사람이 적은 것과 저장된 것이
// 달라진다 - 그 자리가 이 표의 핵심이다.
func TestCanonicalScope(t *testing.T) {
	long := strings.Repeat("a", SubprojectMaxPathBytes+1)
	many := make([]string, SubprojectMaxPaths+1)
	for i := range many {
		many[i] = fmt.Sprintf("d%d", i)
	}
	cases := []struct {
		name string
		raw  []string
		want []string // nil 이면 거절
		why  string   // 거절 사유에 든 낱말
	}{
		{"정렬 · 중복 제거", []string{"b", "a", "b"}, []string{"a", "b"}, ""},
		{"끝 빗금과 . 성분을 접는다", []string{"a/", "c//./d/"}, []string{"a", "c/d"}, ""},
		{"앞 ./ 은 접는다", []string{"./web"}, []string{"web"}, ""},
		{"대소문자는 가린다", []string{"A", "a"}, []string{"A", "a"}, ""},
		{"빈 목록", nil, nil, "경로가 없다"},
		{"빈 경로", []string{"a", "  "}, nil, "빈 경로"},
		{"절대경로", []string{"/a"}, nil, "절대경로"},
		{"점점 성분", []string{"a/../b"}, nil, "`..`"},
		{"맨 앞 점점", []string{"../x"}, nil, "`..`"},
		{"별표", []string{"a*"}, nil, "글롭"},
		{"물음표", []string{"a?"}, nil, "글롭"},
		{"대괄호", []string{"a["}, nil, "글롭"},
		{"점 하나는 저장소 전체", []string{"."}, nil, "저장소 전체"},
		{"./ 도 저장소 전체", []string{"./"}, nil, "저장소 전체"},
		{"역슬래시", []string{`a\b`}, nil, ""},
		{"제어 문자", []string{"a\tb"}, nil, "제어 문자"},
		{"한 범위 안 품음", []string{"a", "a/b"}, nil, "품는다"},
		{"접은 뒤 품음", []string{"a/", "a/b/"}, nil, "품는다"},
		{"바이트 상한", []string{long}, nil, "바이트"},
		{"바이트 상한은 다듬기 전에 잰다", []string{strings.Repeat("a", SubprojectMaxPathBytes) + " "}, nil, "바이트"},
		{"끝 탭", []string{"a\t"}, nil, "공백"},
		{"끝 개행", []string{"web\n"}, nil, "공백"},
		{"앞 공백", []string{" web"}, nil, "공백"},
		{"드라이브 꼴", []string{"C:/src"}, nil, "Windows 드라이브"},
		{"정리하면 드라이브 꼴", []string{"./C:/src"}, nil, "Windows 드라이브"},
		{"정리하면 드라이브 꼴(빗금 겹침)", []string{".//c:/x/"}, nil, "Windows 드라이브"},
		{"경로 수 상한", many, nil, "개다"},
	}
	for _, c := range cases {
		got, err := CanonicalScope(c.raw)
		if c.want == nil {
			if err == nil {
				t.Errorf("%s: 거절해야 한다, %v 를 받았다", c.name, got)
			} else if c.why != "" && !strings.Contains(err.Error(), c.why) {
				t.Errorf("%s: 사유 %q 에 %q 가 없다", c.name, err, c.why)
			}
			continue
		}
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v, %v 를 받았다 - %v 여야 한다", c.name, got, err, c.want)
		}
	}
	// 경로 수 상한에 딱 닿은 것은 받는다(상한은 «넘으면» 거절이다).
	if _, err := CanonicalScope(many[:SubprojectMaxPaths]); err != nil {
		t.Errorf("경로 %d 개는 받아야 한다: %v", SubprojectMaxPaths, err)
	}
	if _, err := CanonicalScope([]string{strings.Repeat("a", SubprojectMaxPathBytes)}); err != nil {
		t.Errorf("%d 바이트 경로는 받아야 한다: %v", SubprojectMaxPathBytes, err)
	}
}

// 받은 범위의 정리된 값(저장값)은 그대로 다시 내도 늘 받아지고 같은 값으로 정리된다 - 작은 글자 모음으로 짧은 원문을 전부 만들어
// 잰다(원문 검사만 하고 정리된 값을 안 재면 `./C:/src` 처럼 저장값이 재제출에서 거절된다).
func TestCanonicalScopeRoundTrips(t *testing.T) {
	alphabet := []string{"a", "C", ":", "/", ".", " ", "\t", "\\", "*"}
	var walk func(prefix string, depth int)
	accepted, total := 0, 0
	walk = func(prefix string, depth int) {
		if prefix != "" {
			total++
			if got, err := CanonicalScope([]string{prefix}); err == nil {
				accepted++
				again, err := CanonicalScope(got)
				if err != nil || !slices.Equal(again, got) {
					t.Fatalf("원문 %q → 저장값 %q 를 다시 내면 %q, %v - 같은 값으로 받아야 한다", prefix, got, again, err)
				}
			}
		}
		if depth == 0 {
			return
		}
		for _, c := range alphabet {
			walk(prefix+c, depth-1)
		}
	}
	walk("", 6)
	if accepted == 0 || accepted == total {
		t.Fatalf("받은 원문 %d / %d - 받는 것과 거절하는 것이 둘 다 있어야 시험이 무언가를 잰다", accepted, total)
	}
}

func TestValidSubprojectName(t *testing.T) {
	for _, n := range []string{"a", "0", "board", "web-ui", "a-", strings.Repeat("x", 40)} {
		if !ValidSubprojectName(n) {
			t.Errorf("%q 는 이름 꼴이다", n)
		}
	}
	for _, n := range []string{"", "-a", "A", "web_ui", "a.b", "a/b", "한글", " a", strings.Repeat("x", 41)} {
		if ValidSubprojectName(n) {
			t.Errorf("%q 는 이름 꼴이 아니다", n)
		}
	}
}

// 지금 정의 · 명부와 부딪히는 쓰기의 표 한 장이다. 멤버 자리는 이 프로젝트가 **루트일 때만** 잰다 - 멤버 path 는 루트 상대라 멤버
// 프로젝트의 범위와는 좌표가 다르다.
func TestCheckSubprojectWrite(t *testing.T) {
	rootRoster := Roster{Root: "p", Members: map[string]string{"svc": "services/svc", "out": "../out"}}
	memberRoster := Roster{Root: "r", Members: map[string]string{"p": "pkg/p"}}
	defs := []model.Subproject{{Name: "board", Paths: []string{"board"}}, {Name: "api", Paths: []string{"server/api", "docs/api"}}}
	full := make([]model.Subproject, SubprojectMaxDefs)
	for i := range full {
		full[i] = model.Subproject{Name: fmt.Sprintf("n%d", i), Paths: []string{fmt.Sprintf("d%d", i)}}
	}
	cases := []struct {
		name   string
		op     string
		sub    string
		scope  []string
		roster Roster
		defs   []model.Subproject
		code   string // 빈 글이면 받는다
	}{
		{"새 이름", model.SubprojectSet, "web", []string{"web"}, Roster{}, defs, ""},
		{"같은 이름의 옛 범위와는 안 잰다", model.SubprojectSet, "board", []string{"board/ui"}, Roster{}, defs, ""},
		{"프로젝트 키와 같은 이름", model.SubprojectSet, "p", []string{"x"}, Roster{}, defs, SubprojectNameTaken},
		{"멤버 id 와 같은 이름", model.SubprojectSet, "svc", []string{"x"}, rootRoster, defs, SubprojectNameTaken},
		{"루트 id 와 같은 이름(멤버 쪽)", model.SubprojectSet, "r", []string{"x"}, memberRoster, defs, SubprojectNameTaken},
		{"멤버 자리와 같다", model.SubprojectSet, "web", []string{"services/svc"}, rootRoster, defs, SubprojectMemberOverlap},
		{"멤버 자리 안", model.SubprojectSet, "web", []string{"services/svc/ui"}, rootRoster, defs, SubprojectMemberOverlap},
		{"멤버 자리를 품는다", model.SubprojectSet, "web", []string{"services"}, rootRoster, defs, SubprojectMemberOverlap},
		{"루트 밖 멤버는 안 잰다", model.SubprojectSet, "web", []string{"out"}, rootRoster, defs, ""},
		{"멤버 프로젝트는 루트 좌표를 안 잰다", model.SubprojectSet, "web", []string{"pkg/p"}, memberRoster, defs, ""},
		{"다른 범위와 같다", model.SubprojectSet, "web", []string{"board"}, Roster{}, defs, SubprojectOverlap},
		{"다른 범위 안", model.SubprojectSet, "web", []string{"server/api/v1"}, Roster{}, defs, SubprojectOverlap},
		{"다른 범위를 품는다", model.SubprojectSet, "web", []string{"docs"}, Roster{}, defs, SubprojectOverlap},
		{"이웃은 겹침이 아니다", model.SubprojectSet, "web", []string{"boards", "server/apix"}, Roster{}, defs, ""},
		{"상한에서 새 이름", model.SubprojectSet, "web", []string{"web"}, Roster{}, full, SubprojectLimit},
		{"상한에서 있는 이름 고치기", model.SubprojectSet, "n3", []string{"d3", "e3"}, Roster{}, full, ""},
		{"상한에서 지우기", model.SubprojectRm, "n3", nil, Roster{}, full, ""},
		{"없는 이름 지우기", model.SubprojectRm, "web", nil, Roster{}, defs, SubprojectNotFound},
		{"rm 은 이름 충돌을 안 잰다", model.SubprojectRm, "board", nil, rootRoster, defs, ""},
		{"ack 는 아무것도 안 잰다", model.SubprojectAck, "", nil, rootRoster, full, ""},
	}
	for _, c := range cases {
		got := CheckSubprojectWrite(c.op, c.sub, c.scope, "p", c.roster, c.defs)
		switch {
		case c.code == "" && got != nil:
			t.Errorf("%s: 받아야 한다, %s(%s) 를 받았다", c.name, got.Code, got.Reason)
		case c.code != "" && got == nil:
			t.Errorf("%s: %s 로 거절해야 한다", c.name, c.code)
		case c.code != "" && got.Code != c.code:
			t.Errorf("%s: %s 여야 한다, %s(%s) 를 받았다", c.name, c.code, got.Code, got.Reason)
		}
	}
}

func TestSubprojectDelta(t *testing.T) {
	defs := []model.Subproject{{Name: "board", Paths: []string{"board"}}}
	cases := []struct {
		name          string
		op, sub       string
		scope         []string
		before, after []string
		unchanged     bool
	}{
		{"새 이름", model.SubprojectSet, "web", []string{"web"}, nil, []string{"web"}, false},
		{"바꾼다", model.SubprojectSet, "board", []string{"ui"}, []string{"board"}, []string{"ui"}, false},
		{"같은 범위", model.SubprojectSet, "board", []string{"board"}, []string{"board"}, []string{"board"}, true},
		{"지운다", model.SubprojectRm, "board", nil, []string{"board"}, nil, false},
		{"ack", model.SubprojectAck, "", nil, nil, nil, false},
	}
	for _, c := range cases {
		b, a, u := SubprojectDelta(defs, c.op, c.sub, c.scope)
		if !slices.Equal(b, c.before) || (b == nil) != (c.before == nil) || !slices.Equal(a, c.after) || (a == nil) != (c.after == nil) || u != c.unchanged {
			t.Errorf("%s: (%v, %v, %v) 여야 한다, (%v, %v, %v) 를 받았다", c.name, c.before, c.after, c.unchanged, b, a, u)
		}
	}
}

// 무작위 set · rm · ack 열을 앞으로 굴려 개정을 쌓고, 지금 정의에서 거꾸로 복원한 이력이 **앞으로 굴린 상태와 같고** 사슬이 닫히는지
// 잰다. 그다음 사슬을 하나씩 망가뜨려(빈칸, 앞 값 바꿔치기, 개정 없이 생긴 정의) 사유가 나는지 본다.
func TestSubprojectHistoryRandomChains(t *testing.T) {
	rng := rand.New(rand.NewSource(24))
	names := []string{"a", "b", "c", "d"}
	scopes := [][]string{{"x"}, {"y"}, {"x", "z"}, {"w/v"}}
	for chain := 0; chain < 200; chain++ {
		state := map[string][]string{}
		var revs []model.SubprojectRevision // 오름차순
		var afters [][]string               // 개정 k 뒤의 그 이름 범위
		n := 1 + rng.Intn(30)
		for len(revs) < n {
			name := names[rng.Intn(len(names))]
			r := model.SubprojectRevision{Rev: int64(len(revs) + 1), Name: name}
			switch rng.Intn(3) {
			case 0:
				r.Op = model.SubprojectSet
				r.Before = state[name]
				state[name] = scopes[rng.Intn(len(scopes))]
			case 1:
				if state[name] == nil {
					continue // 없는 이름은 못 지운다(CheckSubprojectWrite)
				}
				r.Op, r.Before = model.SubprojectRm, state[name]
				delete(state, name)
			default:
				r.Op, r.Name = model.SubprojectAck, ""
			}
			revs = append(revs, r)
			afters = append(afters, state[r.Name])
		}
		var current []model.Subproject
		for _, nm := range names {
			if p, ok := state[nm]; ok {
				current = append(current, model.Subproject{Name: nm, Paths: p})
			}
		}
		desc := slices.Clone(revs)
		slices.Reverse(desc)
		head := int64(len(revs))

		steps, open := SubprojectHistory(current, head, desc, true)
		if open != "" {
			t.Fatalf("사슬 %d: 닫혀야 한다: %s", chain, open)
		}
		if len(steps) != len(desc) {
			t.Fatalf("사슬 %d: 줄 %d 개여야 한다, %d", chain, len(desc), len(steps))
		}
		for i, s := range steps {
			k := len(revs) - 1 - i
			if s.Op == model.SubprojectAck {
				if s.After != nil {
					t.Fatalf("사슬 %d 개정 %d: ack 는 뒤 값이 없다, %v", chain, s.Rev, s.After)
				}
				continue
			}
			if !slices.Equal(s.After, afters[k]) || (s.After == nil) != (afters[k] == nil) {
				t.Fatalf("사슬 %d 개정 %d: 뒤 값 %v 여야 한다, %v", chain, s.Rev, afters[k], s.After)
			}
		}
		// 상한에서 잘린 위쪽 일부(complete 거짓)는 맨 아래를 안 잰다. 같은 일부를 「끝까지 읽었다」로 넘기면 아래가 끊긴 사슬이다 -
		// 맨 아래 개정만 잃은 원장이 이 꼴이다.
		if len(desc) > 1 {
			if _, open := SubprojectHistory(current, head, desc[:len(desc)/2], false); open != "" {
				t.Fatalf("사슬 %d: 잘린 한 페이지는 닫혀야 한다: %s", chain, open)
			}
			if _, open := SubprojectHistory(current, head, desc[:len(desc)-1], true); !strings.Contains(open, "개정 1 까지 안 이어진다") {
				t.Fatalf("사슬 %d: 끝까지 읽었는데 맨 아래를 잃은 사슬을 잡아야 한다, %q", chain, open)
			}
		}

		// 망가뜨린 사슬은 사유를 낸다.
		if len(desc) > 2 {
			gap := slices.Delete(slices.Clone(desc), 1, 2)
			if _, open := SubprojectHistory(current, head, gap, true); !strings.Contains(open, "빈칸") {
				t.Fatalf("사슬 %d: 빈칸을 잡아야 한다, %q", chain, open)
			}
		}
		if _, open := SubprojectHistory(append(slices.Clone(current), model.Subproject{Name: "ghost", Paths: []string{"g"}}), head, desc, true); !strings.Contains(open, "ghost") {
			t.Fatalf("사슬 %d: 개정 없이 생긴 정의를 잡아야 한다, %q", chain, open)
		}
		if i := slices.IndexFunc(desc, func(r model.SubprojectRevision) bool { return r.Op == model.SubprojectRm }); i >= 0 {
			bad := slices.Clone(desc)
			bad[i].Before = nil
			if _, open := SubprojectHistory(current, head, bad, true); !strings.Contains(open, "앞 값이 없다") {
				t.Fatalf("사슬 %d: rm 의 빈 앞 값을 잡아야 한다, %q", chain, open)
			}
		}
	}
}

// 개정이 없는 원장(배포 전 데이터)은 rev 0 · 정의 없음이다. 그 상태에 정의만 있으면 손으로 넣은 것이다.
func TestSubprojectHistoryEmptyLedger(t *testing.T) {
	if steps, open := SubprojectHistory(nil, 0, nil, true); open != "" || len(steps) != 0 {
		t.Fatalf("빈 원장은 닫힌 빈 이력이다: %v, %q", steps, open)
	}
	if _, open := SubprojectHistory([]model.Subproject{{Name: "a", Paths: []string{"a"}}}, 0, nil, true); !strings.Contains(open, "개정 1 앞") {
		t.Fatalf("개정 없는 정의를 잡아야 한다: %q", open)
	}
	if _, open := SubprojectHistory(nil, 3, []model.SubprojectRevision{{Rev: 2, Op: model.SubprojectAck}}, false); !strings.Contains(open, "개정 3 자리에 2") {
		t.Fatalf("맨 위가 head 가 아니면 잡아야 한다: %q", open)
	}
	if _, open := SubprojectHistory(nil, 2, nil, true); !strings.Contains(open, "개정 행이 없다") {
		t.Fatalf("머리가 있는데 끝까지 읽은 개정이 없으면 잡아야 한다: %q", open)
	}
}
