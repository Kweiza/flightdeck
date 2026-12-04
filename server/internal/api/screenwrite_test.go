package api

import "testing"

// JudgeScreenOrigin 의 갈래를 전부 잠근다.
//
// cmd/fd 의 조립 서버 시험이 이 판정의 **주 경로**(같은 출처 통과 · 다른 출처 거절)를
// 이미 누른다. 여기서 더 보는 것은 조립 서버로는 만들기 번거로운 갈래들이다 —
// 특히 **한쪽 축만 맞춰 통과를 노리는 손요청**. 브라우저는 그렇게 안 보내지만,
// 공격자는 브라우저가 아니다.
func TestJudgeScreenOrigin(t *testing.T) {
	const host = "127.0.0.1:7420"

	for _, c := range []struct {
		name, origin, secFetch string
		want                   bool
	}{
		{"둘 다 같은 출처", "http://127.0.0.1:7420", "same-origin", true},
		{"Origin 만 있고 같다", "http://127.0.0.1:7420", "", true},
		{"Sec-Fetch-Site 만 있고 same-origin", "", "same-origin", true},
		{"주소창에서 직접 온 요청(none)", "", "none", true},
		{"스킴만 다르고 Sec-Fetch-Site 가 same-origin — 브라우저가 스킴까지 맞댔다(프록시가 스킴을 바꾼 배치)", "https://127.0.0.1:7420", "same-origin", true},
		{"스킴만 다르고 Sec-Fetch-Site 가 없다 — 같은 호스트의 다른 스킴은 다른 출처다", "https://127.0.0.1:7420", "", false},
		{"Sec-Fetch-Site 없이 스킴 대소문자만 다르다", "HTTP://127.0.0.1:7420", "", true},
		{"대소문자만 다른 호스트", "http://127.0.0.1:7420", "same-origin", true},

		{"둘 다 없다", "", "", false},
		{"Origin 이 다른 호스트", "https://evil.example", "", false},
		{"포트가 다르다 — 다른 출처다", "http://127.0.0.1:9999", "same-origin", false},
		{"Sec-Fetch-Site 가 cross-site", "", "cross-site", false},
		{"Sec-Fetch-Site 가 same-site — 형제 서브도메인이다", "", "same-site", false},
		{"Origin 이 깨졌다", "://", "same-origin", false},
		{"Origin 이 호스트 없는 값", "null", "same-origin", false},
		// 평문 출처(http://사설 IP)의 브라우저는 Sec-Fetch-Site 를 안 싣는다 - Origin 이 null 이면(no-referrer 문서 · 불투명 출처) 그 한
		// 줄만으로 갈래가 서므로 닫힌 쪽이어야 한다. 계정 화면은 strict-origin 이라 평문 → 평문 폼에 null 이 안 생긴다.
		{"Sec-Fetch-Site 없이 Origin 이 null", "null", "", false},

		// ★ 이 둘이 이 시험의 존재 이유다. 한 축만 맞춰서는 못 통과한다.
		{"Sec-Fetch-Site 만 맞추고 Origin 은 남의 것", "https://evil.example", "same-origin", false},
		{"Origin 만 맞추고 Sec-Fetch-Site 는 cross-site", "http://127.0.0.1:7420", "cross-site", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := JudgeScreenOrigin(c.origin, c.secFetch, host, "http")
			if v.OK != c.want {
				t.Errorf("OK=%v, 기대 %v (사유: %s)", v.OK, c.want, v.Reason)
			}
			if v.Reason == "" {
				t.Error("사유가 비었다 — 판정은 항상 사유를 채운다")
			}
		})
	}
}

// TestJudgeScreenOriginScheme 은 Sec-Fetch-Site 가 없을 때 Origin 의 스킴을 이 서버의 외부 스킴(auth.ExternalScheme)과 맞대는지 잰다 - https
// 로 화면을 내는 배치(FD_TLS=files · proxy)에 같은 호스트의 http 페이지가 낸 쓰기는 다른 출처다. Sec-Fetch-Site 가 same-origin 이면
// 브라우저가 이미 스킴까지 맞댔다.
func TestJudgeScreenOriginScheme(t *testing.T) {
	const host = "fd.example:443"
	for _, c := range []struct {
		origin, secFetch, scheme string
		want                     bool
	}{
		{"https://fd.example:443", "", "https", true},
		{"http://fd.example:443", "", "https", false},
		{"https://fd.example:443", "", "http", false},
		{"http://fd.example:443", "same-origin", "https", true},
	} {
		if v := JudgeScreenOrigin(c.origin, c.secFetch, host, c.scheme); v.OK != c.want || v.Reason == "" {
			t.Errorf("JudgeScreenOrigin(%q, %q, scheme %q) = %+v, want %v", c.origin, c.secFetch, c.scheme, v, c.want)
		}
	}
}

// JudgeScreenWrite 는 **어디에 이 검사를 걸지**를 정한다. 이 판정이 넓어지면
// REST 쓰기가 출처 검사에 걸려 CLI 가 죽고, 좁아지면 화면 쓰기가 검사를 안 탄다.
func TestJudgeScreenWrite(t *testing.T) {
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/actions/reclaim", true},
		{"POST", "/actions/drop", true},
		{"GET", "/actions/reclaim", false}, // 읽기는 안 본다
		{"POST", "/api/v1/items", false},   // REST 쓰기는 토큰·멱등이 이미 지킨다
		{"POST", "/", false},               // 화면 자체는 쓰기 라우트가 아니다
		{"POST", "/actionsX/drop", false},  // 접두어를 흉내 낸 다른 경로
		{"PUT", "/actions/reclaim", true},  // 쓰기 메서드가 늘어도 같은 축이다
		{"DELETE", "/actions/drop", true},
		// 갈래 관리 화면 주소는 쿠키를 받는다 - 지금 쓰기 라우트가 없어도 그 쓰기는 출처 대조를 탄다(누가 POST 를 걸어도 SameSite 하나로
		// 줄지 않게). 읽기 · REST 의 같은 꼬리는 아니다.
		{"POST", "/projects/p/subprojects", true},
		{"POST", "/projects/a%2Fb/subprojects", true},
		{"GET", "/projects/p/subprojects", false},
		{"POST", "/api/v1/projects/p/subprojects", false},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			if got := JudgeScreenWrite(c.method, c.path); got.Screen != c.want {
				t.Errorf("Screen=%v, 기대 %v (사유: %s)", got.Screen, c.want, got.Reason)
			}
		})
	}
}
