package judge

import (
	"slices"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

func TestNormalizeRemote(t *testing.T) {
	same := "host.example/team/app"
	cases := []struct {
		in, want string
		bad      bool
	}{
		{"https://host.example/team/app.git", same, false},
		{"https://user:tok@Host.Example/team/App.git/", same, false},
		{"http://host.example:8080/team/app", same, false},
		{"ssh://git@host.example:22/team/app.git", same, false},
		{"git@host.example:team/app.git", same, false},
		{"host.example:team/app", same, false},
		{"git://host.example/team/app", same, false},
		{"", "", false},
		{"   ", "", false},
		{"/srv/git/app.git", "", false},
		{"./app", "", false},
		{"file:///srv/git/app.git", "", false},
		{"https://host.example/team/app?x=1", "", true},
		{"https://host.example/team/app#frag", "", true},
		{"https://host.example/team%2Fapp", "", true},
		{"ftp://host.example/app", "", true},
		{"https://host.example/", "", true},
		{"https://host.example/a/../b", "", true},
		{"https://host.example/a b", "", true},
		{"https://host.example/" + strings.Repeat("a", RemoteMaxBytes), "", true},
	}
	for _, c := range cases {
		got, err := NormalizeRemote(c.in)
		if (err != nil) != c.bad || got != c.want {
			t.Errorf("NormalizeRemote(%q) = %q, %v - %q, 오류 %v 여야 한다", c.in, got, err, c.want, c.bad)
		}
	}
}

func TestProjectKeyRefusal(t *testing.T) {
	for key, ok := range map[string]bool{
		"flightdeck": true, "my.repo-2_x": true, "한글저장소": true,
		"": false, " a": false, "a ": false, ".": false, "..": false, "a/b": false, `a\b`: false, "a\x00b": false, "a\tb": false,
		string([]byte{0xff}): false,
	} {
		if got := ProjectKeyRefusal(key) == ""; got != ok {
			t.Errorf("ProjectKeyRefusal(%q) 받음=%v - %v 여야 한다", key, got, ok)
		}
	}
}

func TestCanonicalFingerprint(t *testing.T) {
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 64)
	f, why := CanonicalFingerprint([]string{b, a, a}, "git@h:o/r.git")
	if why != "" || !slices.Equal(f.Roots, []string{a, b}) || !slices.Equal(f.Remotes, []string{"h/o/r"}) {
		t.Fatalf("CanonicalFingerprint = %+v, %q", f, why)
	}
	if f, why := CanonicalFingerprint(nil, "/local/path"); why != "" || !f.Empty() {
		t.Fatalf("로컬 원격만 있는 지문이 %+v, %q 다 - 빈 지문이어야 한다", f, why)
	}
	for name, roots := range map[string][]string{
		"대문자":   {strings.Repeat("A", 40)},
		"짧다":    {"abc"},
		"너무 많다": slices.Repeat([]string{a}, model.ObsFingerprintsMax+1),
	} {
		if _, why := CanonicalFingerprint(roots, ""); why == "" {
			t.Errorf("%s: 거절이어야 한다", name)
		}
	}
	if _, why := CanonicalFingerprint(nil, "https://h/o/r?q"); why == "" {
		t.Error("질의가 든 원격은 거절이어야 한다")
	}
}

func TestJudgeProjectRegistration(t *testing.T) {
	ra, rb, rc := strings.Repeat("a", 40), strings.Repeat("b", 40), strings.Repeat("c", 40)
	fp := func(roots []string, remotes ...string) model.RepoFingerprint {
		return model.RepoFingerprint{Roots: roots, Remotes: remotes}
	}
	cases := []struct {
		name        string
		exists      bool
		stored, req model.RepoFingerprint
		ok          bool
		by, code    string
		addRoots    int
		addRemotes  int
		adopt       *AdoptBasis // nil 이면 맡길 수 있는 주체
	}{
		{"지문 없음", false, fp(nil), fp(nil), false, "", RegCodeFingerprintMissing, 0, 0, nil},
		{"있는 키 · 지문 없음", true, fp([]string{ra}), fp(nil), false, "", RegCodeFingerprintMissing, 0, 0, nil},
		{"새 키", false, fp(nil), fp([]string{ra}, "h/o/r"), true, RegMatchNew, "", 1, 1, nil},
		{"옛 프로젝트", true, fp(nil), fp([]string{ra}), true, RegMatchAdopted, "", 1, 0, nil},
		// 맡길 수 없는 주체(소유자 밖 계정 기기)는 서버가 마운트에서 읽은 루트와 겹칠 때만 옛 프로젝트를 입양한다.
		{"옛 프로젝트 · 소유자 밖 · 근거 없음", true, fp(nil), fp([]string{ra}), false, "", RegCodeAdoptForbidden, 0, 0, &AdoptBasis{}},
		{"옛 프로젝트 · 소유자 밖 · 서버 루트 다름", true, fp(nil), fp([]string{ra}), false, "", RegCodeAdoptForbidden, 0, 0,
			&AdoptBasis{ServerRoots: []string{rb}}},
		{"옛 프로젝트 · 소유자 밖 · 원격만", true, fp(nil), fp(nil, "h/o/r"), false, "", RegCodeAdoptForbidden, 0, 0, &AdoptBasis{ServerRoots: []string{rb}}},
		{"옛 프로젝트 · 소유자 밖 · 서버 루트 겹침", true, fp(nil), fp([]string{ra, rc}), true, RegMatchAdopted, "", 2, 0,
			&AdoptBasis{ServerRoots: []string{ra}}},
		{"루트 겹침", true, fp([]string{ra, rb}), fp([]string{rb, rc}, "h/o/r"), true, RegMatchRoot, "", 1, 1, nil},
		{"루트 같음", true, fp([]string{ra}, "h/o/r"), fp([]string{ra}, "h/o/r"), true, RegMatchRoot, "", 0, 0, nil},
		// 원격 주소가 같아도 루트가 다르면 다른 저장소다(같은 주소에 다시 만든 저장소).
		{"루트 다름 · 원격 같음", true, fp([]string{ra}, "h/o/r"), fp([]string{rb}, "h/o/r"), false, "", RegCodeFingerprintMismatch, 0, 0, nil},
		{"얕은 클론 · 원격 같음", true, fp([]string{ra}, "h/o/r"), fp(nil, "h/o/r"), true, RegMatchRemote, "", 0, 0, nil},
		{"얕은 클론 · 원격 다름", true, fp([]string{ra}, "h/o/r"), fp(nil, "h/x/r"), false, "", RegCodeFingerprintMismatch, 0, 0, nil},
		{"원격만 있던 프로젝트 · 루트 받기", true, fp(nil, "h/o/r"), fp([]string{ra}, "h/o/r"), true, RegMatchRemote, "", 1, 0, nil},
		{"원격만 있던 프로젝트 · 원격 없음", true, fp(nil, "h/o/r"), fp([]string{ra}), false, "", RegCodeFingerprintMismatch, 0, 0, nil},
	}
	for _, c := range cases {
		adopt := AdoptBasis{Trusted: true}
		if c.adopt != nil {
			adopt = *c.adopt
		}
		v := JudgeProjectRegistration(c.exists, c.stored, c.req, adopt)
		if v.OK != c.ok || v.MatchedBy != c.by || v.Code != c.code || len(v.Add.Roots) != c.addRoots || len(v.Add.Remotes) != c.addRemotes ||
			(!v.OK && v.Reason == "") {
			t.Errorf("%s: %+v - OK=%v by=%q code=%q 더함 %d·%d 여야 한다", c.name, v, c.ok, c.by, c.code, c.addRoots, c.addRemotes)
		}
	}
}

func TestBranchNameRefusal(t *testing.T) {
	for b, ok := range map[string]bool{
		"main": true, "trunk": true, "release/1.0": true, "feat-x_y": true,
		"": false, "@": false, "a..b": false, "a b": false, "-x": false, "/x": false, "x/": false, "x.": false, "x.lock": false,
		"a/.b": false, "a@{1}": false, "a//b": false, "a:b": false, "a~1": false, "a^": false, "a?": false, "a*": false, "a[": false, `a\b`: false,
		strings.Repeat("b", 256): false,
	} {
		if got := BranchNameRefusal(b) == ""; got != ok {
			t.Errorf("BranchNameRefusal(%q) 받음=%v - %v 여야 한다", b, got, ok)
		}
	}
}

func TestMountMatchesFingerprint(t *testing.T) {
	ra, rb := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, c := range []struct {
		name   string
		stored model.RepoFingerprint
		mount  []string
		want   bool
	}{
		{"루트 겹침", model.RepoFingerprint{Roots: []string{rb, ra}}, []string{ra}, true},
		{"루트 다름", model.RepoFingerprint{Roots: []string{ra}}, []string{rb}, false},
		{"마운트 루트 못 읽음", model.RepoFingerprint{Roots: []string{ra}}, nil, false},
		{"저장 지문이 원격뿐", model.RepoFingerprint{Remotes: []string{"h/o/r"}}, []string{ra}, false},
		{"저장 지문 없음", model.RepoFingerprint{}, []string{ra}, false},
	} {
		if got := MountMatchesFingerprint(c.stored, c.mount); got != c.want {
			t.Errorf("%s: %v - %v 여야 한다", c.name, got, c.want)
		}
	}
}
