package judge

import (
	"net/url"
	"testing"
)

// TestRelativeTo 는 깊이 셈을 표로 잠근다.
func TestRelativeTo(t *testing.T) {
	cases := []struct{ from, to, want string }{
		// 로그인 넷 — 기준이 언제나 /login · /logout 이라 깊이가 0 이다.
		{"/login", "/", "./"},
		{"/login", "/?project=Kweiza", "./?project=Kweiza"},
		{"/login", "/events", "./events"},
		{"/logout", "/", "./"},
		// 화면 쓰기 — /actions/* 는 깊이가 1 이다.
		{"/actions/reclaim", "/?notice=reclaim", "../?notice=reclaim"},
		{"/actions/reclaim", "/login", "../login"},
		{"/actions/", "/login", "../login"}, // 뒤 슬래시면 마디가 하나 더다
		{"/actions/reclaim/", "/", "../../"},
		{"/api/v1/items/next", "/login", "../../../login"},
		{"/a//b", "/login", "../../login"}, // 빈 마디도 해석이 한 마디로 센다
		// mux 가 정규화 요청(`/actions/../` 같은)에 내는 307 의 Location 이 여기로 들어온다 —
		// from 자체에 점 마디가 있다. 브라우저는 base 를 remove_dot_segments 로 정규화한
		// **뒤** 상대 참조를 푸므로, from 도 그렇게 셈해야 한다.
		{"/actions/../", "/", "./"}, // remove_dot_segments("/actions/../") == "/" 라 깊이 0
		// 뒤 슬래시 보존 케이스 — remove_dot_segments("/actions/reclaim/../") 는 "/actions/"
		// 다(path.Clean 이면 "/actions" 가 되어 깊이가 하나 어긋난다). 깊이 1이라
		// "/actions/" 와 같은 "../login" 이어야 한다({"/actions/", "/login", "../login"} 과 동일).
		{"/actions/reclaim/../", "/login", "../login"},
		// from 은 이스케이프된 경로다(RelativeFrom) - 점의 퍼센트 꼴은 점 마디로 걷고, 키의 `%2F` 는 한 마디로 센다.
		{"/a/%2e%2E/b", "/login", "./login"},
		{"/a/.%2e/b/", "/login", "../login"},
		{"/projects/a%2Fb/subprojects", "/login", "../../login"},
		{"/projects/a%2fb/subprojects", "/?page=subprojects", "../../?page=subprojects"},
		// 못 읽은 from 은 뿌리로 접는다 — 과하게 올라가면 접두 밖으로 나간다.
		{"", "/login", "./login"},
		{"*", "/login", "./login"},
		// to 가 이 서버 안의 절대경로가 아니면 뿌리로 접는다.
		{"/login", "//evil.example/x", "./"},
		{"/login", "https://evil.example/x", "./"},
		{"/login", "", "./"},
		{"/login", "relative", "./"},
		{"/login", "/../../etc", "./"},        // 점 마디 — 호스트는 그대로지만 접두 밖으로 나간다
		{"/actions/reclaim", "/a/../b", "./"}, // 중간의 점 마디도 막는다
		{"/login", "/a/%2e%2E/b", "./"},       // 퍼센트 꼴 점 마디도 브라우저가 오른다
		{"/login", "/a/.%2e", "./"},
		{"/login", "/a\\..\\b", "./"}, // 역슬래시도 브라우저에게는 경로 구분이다
		// 점 마디가 아닌 `..` 는 막지 않는다 - 마디 안(프로젝트 키 `lib..v2`) · 질의 · 조각은 경로를 오르지 않는다.
		{"/admin", "/projects/lib..v2/subprojects", "./projects/lib..v2/subprojects"},
		{"/projects/lib..v2/subprojects", "/?page=subprojects&project=lib..v2", "../../?page=subprojects&project=lib..v2"},
		{"/login", "/x?next=../..", "./x?next=../.."},
		{"/login", "/x#../..", "./x#../.."},
		{"/login", "/a..b/..c/...", "./a..b/..c/..."},
	}
	for _, c := range cases {
		if got := RelativeTo(c.from, c.to); got != c.want {
			t.Errorf("RelativeTo(%q, %q) = %q, 기대 %q", c.from, c.to, got, c.want)
		}
	}
}

// TestRelativeToLandsInsideProxyPrefix 는 그 값이 **접두 안에 착지하는지** 본다.
//
// ★ 기대값을 손으로 적는 것만으로는 부족하다 — 표가 틀리면 코드와 함께 틀린다.
// 그래서 각 줄을 접두가 붙은 문서 URL 에 실제로 해석한다(RFC 3986 그대로인
// url.ResolveReference). 브라우저가 하는 계산이 그것이다.
func TestRelativeToLandsInsideProxyPrefix(t *testing.T) {
	const prefix = "/dcp-dev-board"
	cases := []struct{ from, to, wantPath, wantQuery string }{
		{"/login", "/", "/", ""},
		{"/login", "/?project=Kweiza", "/", "project=Kweiza"},
		{"/logout", "/", "/", ""},
		{"/actions/reclaim", "/?notice=reclaim", "/", "notice=reclaim"},
		{"/actions/reclaim", "/login", "/login", ""},
		{"/api/v1/items/next", "/login", "/login", ""},
		// mux 의 307 이 실어 오는 점 마디 from — TestRelativeTo 의 같은 줄과 짝이다.
		{"/actions/../", "/", "/", ""},
		{"/actions/reclaim/../", "/login", "/login", ""},
		// 키에 `..` 가 든 갈래 관리 화면 주소 - 관리자 링크와 그 303 이 접두 안 제자리에 착지한다.
		{"/admin", "/projects/lib..v2/subprojects", "/projects/lib..v2/subprojects", ""},
		{"/projects/lib..v2/subprojects", "/?page=subprojects&project=lib..v2", "/", "page=subprojects&project=lib..v2"},
	}
	for _, c := range cases {
		base, err := url.Parse("http://fd.example" + prefix + c.from)
		if err != nil {
			t.Fatalf("문서 URL 파싱 실패(%q): %v", c.from, err)
		}
		ref, err := url.Parse(RelativeTo(c.from, c.to))
		if err != nil {
			t.Fatalf("상대 참조 파싱 실패(%q→%q): %v", c.from, c.to, err)
		}
		got := base.ResolveReference(ref)
		if want := prefix + c.wantPath; got.Path != want {
			t.Errorf("%q 에서 %q 로 가면 %q 에 착지한다 — %q 여야 한다(접두 밖이면 배포가 깨진다)",
				c.from, c.to, got.Path, want)
		}
		if got.RawQuery != c.wantQuery {
			t.Errorf("%q 에서 %q 로 갈 때 질의가 %q 다 — %q 여야 한다",
				c.from, c.to, got.RawQuery, c.wantQuery)
		}
	}
}

// TestRelativeToWithoutPrefixIsUnchanged 는 접두가 **없는** 배포가 그대로인지 본다.
//
// ★ 이 축이 없으면 접두 대응이 기본 배포를 깨뜨려도 안 보인다. 이 서버의 기본
// 배포는 포트 직결(compose.yaml)이고 그쪽이 다수다.
func TestRelativeToWithoutPrefixIsUnchanged(t *testing.T) {
	cases := []struct{ from, to, wantPath string }{
		{"/login", "/", "/"},
		{"/login", "/?project=Kweiza", "/"},
		{"/actions/reclaim", "/?notice=reclaim", "/"},
	}
	for _, c := range cases {
		base, err := url.Parse("http://fd.example" + c.from)
		if err != nil {
			t.Fatalf("문서 URL 파싱 실패(%q): %v", c.from, err)
		}
		ref, err := url.Parse(RelativeTo(c.from, c.to))
		if err != nil {
			t.Fatalf("상대 참조 파싱 실패(%q→%q): %v", c.from, c.to, err)
		}
		if got := base.ResolveReference(ref); got.Path != c.wantPath {
			t.Errorf("접두 없는 배포에서 %q→%q 가 %q 에 착지한다 — %q 여야 한다",
				c.from, c.to, got.Path, c.wantPath)
		}
	}
}

// TestRelativeFrom 은 요청 URL 에서 상대 참조를 지을 때 기준이 이스케이프된 경로인 것을 잠근다: 키의 `%2F` 가 든 문서에서 지은
// 참조를 경로 접두 뒤 문서 URL 에 실제로 풀어(url.ResolveReference - 브라우저의 계산) 목표에 닿는지 본다. 푼 경로(u.Path)로 세면
// 한 마디 더 올라가 접두 밖에 착지한다.
func TestRelativeFrom(t *testing.T) {
	for _, c := range []struct{ doc, to string }{
		{"/projects/a%2Fb/subprojects", "/login"},
		{"/projects/a%2Fb/subprojects", "/?page=subprojects&project=a%2Fb"},
		{"/projects/lib..v2/subprojects", "/login"},
		{"/login", "/"},
	} {
		u, err := url.Parse("http://fd.example" + c.doc)
		if err != nil {
			t.Fatal(err)
		}
		ref := RelativeFrom(u, c.to)
		r, err := url.Parse(ref)
		if err != nil {
			t.Fatalf("%q: %v", ref, err)
		}
		base, _ := url.Parse("http://fd.example/dcp-dev-board" + c.doc)
		got := base.ResolveReference(r)
		path := got.EscapedPath()
		if got.RawQuery != "" {
			path += "?" + got.RawQuery
		}
		if want := "/dcp-dev-board" + c.to; path != want {
			t.Errorf("RelativeFrom(%s, %s) = %q → %s - %s 여야 한다", c.doc, c.to, ref, path, want)
		}
	}
}
