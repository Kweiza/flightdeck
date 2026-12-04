package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 화면 쓰기가 게이트 사슬을 통과하게 하는 자리다.
//
// ## 왜 이 파일이 있나
//
// 화면은 mux **안**에 있어 chain() 의 게이트를 전부 탄다(api.go 의 ★ — 바깥에 붙였다가
// 토큰을 켠 배포에서 무인증 폐기가 실제로 성공한 사고가 있었다). 그 사슬의
// withIdempotency 는 모든 쓰기에 Idempotency-Key **헤더**를 요구하는데,
// 대시보드의 폼은 평범한 <form method="post"> 라 헤더를 실을 자리가 없다.
// 그래서 버튼 둘이 조립된 서버에서 400 이었다.
//
// 폼 action 의 **쿼리**에 키를 싣고 여기서 헤더로 올린다. 본문을 안 건드리므로
// withIdempotency 의 본문 읽기와 안 부딪힌다.
//
// ## ★ 대가와 그 상환
//
// 이 레포에는 CSRF 토큰·SameSite·Origin 검사가 **하나도 없었다.** 지금까지 그 역할을
// 우연히 대신한 것이 다름 아닌 "쓰기에 헤더가 필요하다"였다 — 외부 사이트의 폼은
// 헤더를 못 싣기 때문이다. 쿼리로 우회하는 순간 그 우연한 방어가 사라진다.
// 그래서 같은 자리에서 화면 액션 경로 한정 출처 대조를 함께 세운다.
// **없애는 것을 대체물 없이 없애지 않는다.**

// ScreenWriteVerdict 는 이 요청이 화면 쓰기 경로인지의 판정이다.
// **불리언이 아니라 사유를 담는다** — 사유가 없으면 "화면 쓰기가 아니다"와
// "읽기라 안 본다"가 같은 값으로 접히고, 라우트가 하나 늘 때 조용히 뒤엣것이 된다.
type ScreenWriteVerdict struct {
	Screen bool
	Reason string // 항상 채운다
}

// JudgeScreenWrite 는 이 요청이 화면이 낸 쓰기인지 본다. 순수 함수다. escaped 는 이스케이프된 요청 경로(r.URL.EscapedPath())다 - 쿠키
// 인정(JudgeScreenPath)과 같은 꼴 · 같은 라우트 판정(screenRoute)이다.
func JudgeScreenWrite(method, escaped string) ScreenWriteVerdict {
	if !isWrite(method) {
		return ScreenWriteVerdict{false, "읽기 요청이라 화면 쓰기 축을 안 본다"}
	}
	path, err := url.PathUnescape(escaped)
	if err != nil {
		return ScreenWriteVerdict{false, "경로를 풀 수 없다 — 화면 경로가 아니라 쿠키도 안 받는다"}
	}
	if !screenRoute(path, escaped) {
		return ScreenWriteVerdict{false, "화면 액션 경로(" + strings.Join(screenPathPrefixes, " · ") + " · 갈래 관리 화면 주소)가 아니다 — REST 쓰기다"}
	}
	return ScreenWriteVerdict{true, "화면 라우트의 쓰기다"}
}

// screenWriteKeyParam 은 폼 action 이 키를 싣는 쿼리 이름이다.
const screenWriteKeyParam = "key"

// OriginVerdict 는 화면 쓰기의 출처 판정이다. 사유를 항상 채운다 —
// 거절 사유가 없으면 "다른 사이트가 냈다"와 "브라우저가 축을 안 실었다"가
// 같은 403 으로 접히고, 그러면 진짜 공격과 오래된 클라이언트가 구분되지 않는다.
type OriginVerdict struct {
	OK     bool
	Reason string
}

// JudgeScreenOrigin 은 화면 쓰기가 **이 화면 자신**에서 왔는지 본다. 순수 함수다.
//
// 규칙은 넷이다:
//   - Origin 이 있으면 그 호스트(포트 포함)가 요청 호스트와 같아야 한다
//   - Sec-Fetch-Site 가 있으면 same-origin 이거나 none 이어야 한다
//   - Sec-Fetch-Site 가 **없으면** Origin 의 스킴도 이 서버의 외부 스킴(scheme)과 같아야 한다
//   - 둘 다 없으면 거절한다 — 출처를 못 확인한 쓰기를 통과시키면 이 검사가 있으나 마나다
//
// 둘 다 있으면 **둘 다** 봐야 한다. 브라우저는 어긋나게 안 보내지만, 손으로 만든
// 요청은 한쪽만 맞춰 통과를 노릴 수 있다.
//
// ★ 스킴: 출처는 (스킴, 호스트, 포트)다 - 같은 호스트의 http 페이지는 https 화면과 다른 출처다. Sec-Fetch-Site 가 있으면 브라우저가 이미
// 스킴까지 맞대 same-origin 을 냈으므로 더 볼 것이 없다(앞단 프록시가 스킴을 바꿔도 브라우저가 본 출처 그대로다). 없을 때(그 머리를 안
// 싣는 옛 브라우저)만 Origin 의 스킴을 scheme 과 맞댄다. scheme 은 부르는 쪽이 세션 쿠키의 Secure 와 같은 판정(auth.ExternalScheme)으로
// 준다 - 브라우저가 그 쿠키를 싣는 쪽의 스킴이다. 평문 배치의 X-Forwarded-Proto 는 누구나 적지만, 출처 대조가 막는 것은 **남의 페이지가
// 낸 브라우저 요청**이고 그 요청은 그 머리를 지어 붙이지 못한다(fetch 의 사용자 머리는 교차 출처 사전 요청에 걸린다) - 손요청은 Origin
// 부터 지어 보내므로 이 머리가 새 신뢰를 만들지 않는다.
func JudgeScreenOrigin(origin, secFetchSite, host, scheme string) OriginVerdict {
	origin, secFetchSite = strings.TrimSpace(origin), strings.TrimSpace(secFetchSite)
	if origin == "" && secFetchSite == "" {
		return OriginVerdict{false, "Origin 도 Sec-Fetch-Site 도 없다 — 출처를 확인할 수 없는 화면 쓰기다"}
	}
	if origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" {
			return OriginVerdict{false, "Origin 을 읽을 수 없다: " + strconv.Quote(clip(origin, 64))}
		}
		if !strings.EqualFold(u.Host, host) {
			return OriginVerdict{false, "Origin 의 호스트가 " + strconv.Quote(clip(u.Host, 64)) +
				" 라 이 서버(" + strconv.Quote(clip(host, 64)) + ")가 아니다"}
		}
		if secFetchSite == "" && !strings.EqualFold(u.Scheme, scheme) {
			return OriginVerdict{false, "Origin 의 스킴이 " + strconv.Quote(clip(u.Scheme, 16)) + " 라 이 서버가 화면을 내는 스킴(" +
				strconv.Quote(scheme) + ")이 아니다 — 같은 호스트의 다른 스킴은 다른 출처다"}
		}
	}
	if secFetchSite != "" {
		// none = 주소창·북마크처럼 문서에서 시작하지 않은 요청이다. 다른 사이트가 만들 수 없다.
		if secFetchSite != "same-origin" && secFetchSite != "none" {
			return OriginVerdict{false, "Sec-Fetch-Site 가 " + strconv.Quote(clip(secFetchSite, 64)) +
				" 다 — 다른 사이트에서 시작한 요청이다"}
		}
	}
	return OriginVerdict{true, "출처가 이 화면 자신이다"}
}

// screenOrigin 은 이 요청의 출처 판정이다 - 화면 쓰기(withScreenWrite)와 로그인 · 로그아웃(refusedCrossSite)이 이 하나를 부른다. 외부
// 스킴은 세션 쿠키의 Secure 와 같은 판정이다(auth.ExternalScheme).
func (s *server) screenOrigin(r *http.Request) OriginVerdict {
	return JudgeScreenOrigin(r.Header.Get("Origin"), r.Header.Get("Sec-Fetch-Site"), r.Host,
		auth.ExternalScheme(s.opt.TLS, r.TLS != nil, r.Header.Get("X-Forwarded-Proto")))
}

// withScreenWrite 는 화면 폼의 출처와 주체(auth.JudgeScreenWriter)를 대조하고, 통과한 것의 쿼리 키를 헤더로 올린다. withAuth
// 안쪽이라 주체가 정해진 뒤다.
//
// chain 에서 **withIdempotency 앞**에 있어야 한다 — 뒤에 두면 이미 400 이 나간 뒤다.
//
// 순서가 계약이다: **출처를 먼저 본다.** 키를 먼저 올리면 거절된 요청도
// 멱등 표에 자리를 잡아, 외부가 키를 선점해 사람의 진짜 클릭을 접을 수 있다.
//
// 이미 헤더가 있으면 안 덮는다. 헤더를 실을 수 있는 클라이언트가 쿼리로 조용히
// 뒤집히면, 무엇이 키를 정했는지가 요청마다 달라진다.
func (s *server) withScreenWrite(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !JudgeScreenWrite(r.Method, r.URL.EscapedPath()).Screen {
			next.ServeHTTP(w, r)
			return
		}
		if v := s.screenOrigin(r); !v.OK {
			s.writeError(w, r, Classified{
				Status: http.StatusForbidden, Code: "cross_site_write_refused",
				Message: "화면 쓰기의 출처가 이 화면이 아니다 — " + v.Reason,
				Guidance: "서버 보드 화면에서 버튼을 눌러라. 자동화가 필요하면 " +
					"화면 액션이 아니라 REST 쓰기(/api/v1/...)를 토큰과 함께 써라.",
			})
			return
		}
		// ★ 출처 다음은 주체다(auth.JudgeScreenWriter) - 출처 머리는 브라우저 밖에서 지어 보낼 수 있으므로, 기기 토큰을 실은 요청이
		//   위조한 Origin 으로 화면 쓰기를 내지 못하게. 키를 올리기 전이다(거절된 요청이 멱등 표에 자리를 잡지 않게).
		if v := auth.JudgeScreenWriter(principal(r)); !v.OK {
			s.writeError(w, r, Classified{
				Status: http.StatusForbidden, Code: v.Code, Message: v.Reason,
				Guidance: "서버 보드 화면에서 버튼을 눌러라. 자동화가 필요하면 화면 액션이 아니라 REST 쓰기(/api/v1/...)를 토큰과 함께 써라.",
			})
			return
		}
		if strings.TrimSpace(r.Header.Get("Idempotency-Key")) == "" {
			if k := strings.TrimSpace(r.URL.Query().Get(screenWriteKeyParam)); k != "" {
				r.Header.Set("Idempotency-Key", k)
			}
		}
		next.ServeHTTP(w, r)
	})
}
