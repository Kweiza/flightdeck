package web

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/store"
)

// TestScreenRulesUseTokens 는 계정 화면 틀(screen_base.gohtml)의 스타일이 보드와 같은 출발표 토큰(palette.gohtml 의 boardTokens)을 부르고, 덩이 밖
// 선언은 토큰만 쓰는지 잰다(보드 원본과 같은 잣대 - rulesOutsideTokens). 그리고 html 에 data-board 가 있어 그 덩이가 걸린다.
func TestScreenRulesUseTokens(t *testing.T) {
	rest := rulesOutsideTokens(t, tokenStyle(t, "screen_base.gohtml"), 30)
	for _, v := range []string{"--ground", "--panel", "--ink", "--sans", "--amber-fill", "--stop"} {
		if !strings.Contains(rest, "var("+v+")") {
			t.Errorf("계정 화면 스타일이 출발표 토큰 %s 를 안 쓴다", v)
		}
	}
	for _, v := range allViews {
		if tag := regexp.MustCompile(`<html[^>]*>`).FindString(body(t, v)); tag != `<html lang="ko" data-board>` {
			t.Errorf("%T 의 html 이 %s 다 - data-board 가 없으면 출발표 토큰이 안 걸린다", v, tag)
		}
	}
}

// TestScreenFontFollowsDocumentDepth 는 계정 화면의 글꼴(@font-face 의 src · preload)이 문서 깊이마다 screen.FontPath 로 가는 상대경로인지,
// CSP 가 그 글꼴(font-src 'self')을 허락하는지, 그 자리를 이 패키지의 글꼴 라우트가 실제로 내는지 잰다. 깊이를 안 세면 /invite/<토큰> 의 가입
// 화면이 /invite/ui/font 를 찾아 대체 글꼴로 뜬다.
func TestScreenFontFollowsDocumentDepth(t *testing.T) {
	for path, want := range map[string]string{
		"/":                           "./ui/font/WantedSansVariable.woff2",
		"/login":                      "./ui/font/WantedSansVariable.woff2",
		"/invite/abc":                 "../ui/font/WantedSansVariable.woff2",
		"/actions/admin/invite":       "../../ui/font/WantedSansVariable.woff2",
		"/projects/a%2Fb/subprojects": "../../ui/font/WantedSansVariable.woff2",
		"/actions/../reset/tok":       "../ui/font/WantedSansVariable.woff2",
	} {
		rec := httptest.NewRecorder()
		Screens().Render(rec, httptest.NewRequest(http.MethodGet, path, nil), http.StatusOK, screen.Login{Action: "./login"})
		doc := rec.Body.String()
		for _, w := range []string{`src: url("` + want + `") format("woff2")`, `<link rel="preload" href="` + want + `" as="font" type="font/woff2" crossorigin>`} {
			if !strings.Contains(doc, w) {
				t.Errorf("%s: 글꼴 자리 %s 가 없다", path, w)
			}
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "font-src 'self'") {
			t.Errorf("%s: CSP 에 font-src 'self' 가 없다: %s", path, csp)
		}
	}
	rec := httptest.NewRecorder()
	New(nil).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, screen.FontPath, nil))
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "font/woff2" {
		t.Fatalf("GET %s 가 %d %q 다 - 계정 화면이 부르는 글꼴 자리를 글꼴 라우트가 안 낸다", screen.FontPath, rec.Code, rec.Header().Get("Content-Type"))
	}
}

// englishScreenViews 는 영어 시험의 화면 값이다 - 화면 꼴마다 칸을 다 채운 것(값 속 문장은 api 가 그 칸에 싣는 고정 문장의 대표다. api 의 문장
// 전수는 api 의 TestAccountScreenSentencesAreEnglish 가 잰다). 사람이 적는 값(표시 이름 · 사유)은 ASCII 로 둔다 - 한글 값이 든 줄은 원문으로 남는
// 것이 규칙이다(lang 의 translate).
func englishScreenViews() []screen.View {
	admin := adminFixture()
	admin.Accounts[1].DisplayName = "Kim"
	admin.Notice = "프로젝트를 지웠다 (alpha)"
	admin.Error = "두 암호 칸이 다르다"
	admin.Settings = []screen.AdminSetting{
		{Name: "인증 단계", Value: "accounts", Note: "FD_AUTH"},
		{Name: "가입", Value: "초대만", Note: "관리자가 낸 초대 링크로만 계정을 만든다"},
		{Name: "전송 모드", Value: "plaintext-private", Note: "FD_TLS"},
		{Name: "받는 Host 이름", Value: "적은 이름 없음", Note: "FD_ALLOWED_HOSTS - plaintext-private 에서 받는 Host 이름이다(사설 IP · localhost 는 적지 않아도 받는다). 다른 모드는 Host 를 보지 않는다"},
		{Name: "링크 전하기", Value: "화면에 보이기(메일을 안 보낸다 - 링크를 관리자가 직접 전한다)"},
		{Name: "첨부 상한", Value: "그림 10 MiB · 영상 100 MiB · 파일 1000 바이트 · 전체 1 GiB", Note: "첨부가 멈췄다(attachments_disk) - FD_ATTACH_IMAGE_MAX · FD_ATTACH_QUOTA"},
		{Name: "첨부 사용량", Value: "2097152 바이트 (2.0 MiB)", Note: "서로 다른 첨부 바이트의 합 - 전체 상한(FD_ATTACH_QUOTA)과 맞댄다"},
		{Name: "요청 본문 상한", Value: "1048576 바이트"},
		{Name: "시도 한도", Value: "요청자마다 분당 10회 · 계정마다 분당 5회"},
	}
	attachAdmin := screen.Admin{Base: "./", Key: "k"}
	attachAdmin.AttachLimits = screen.AdminAttachLimits{Image: "10MiB", Video: "100MiB", File: "1000", Total: "1GiB", Editable: true, Saved: true,
		Source: "화면에서 정한 값이다(첨부 자리의 LIMITS) - 기동 환경(FD_ATTACH_*)보다 먼저다"}
	devices := []screen.PendingDevice{{UserCode: "ABCD-EFGH", Name: "laptop", IP: "10.0.0.2", RequestedAt: at0}}
	_, refusal := store.JudgeProjectRemoval(map[string]int{"item": 3})
	counts := map[string]int{"item": 0, "session": 2}
	return []screen.View{
		screen.Login{Action: "./login", Error: "로그인 코드를 적어라"},
		screen.Login{Action: "./login", Password: true, Error: "토큰이 일치하지 않는다"},
		screen.Signup{Role: "member", ExpiresAt: at0, Login: "kim", DisplayName: "Kim", Devices: devices, Error: "로그인 이름이 비었다"},
		screen.Signup{Role: "admin", ExpiresAt: at0},
		screen.Reset{Login: "kim", ExpiresAt: at0, LiveDevices: 2, Error: "두 암호 칸이 다르다"},
		screen.Device{PreviewAction: "actions/device/preview", ApproveAction: "actions/device/approve", Error: "시도가 너무 잦다 - 1분쯤 뒤에 다시 해라"},
		screen.Device{PreviewAction: "p", ApproveAction: "a", Preview: &screen.DevicePreview{UserCode: "ABCD-EFGH", Name: "laptop", IP: "10.0.0.2",
			RequestedAt: at0, ExpiresAt: at0, Target: "기존 기기 m-1 의 토큰을 갈아 끼운다(그 machine-id 는 이 계정의 기기다 - 그 행에 토큰을 단다)"}},
		screen.Result{Title: "초대를 만들었다", Message: "member 역할의 초대다. 2026-11-29T03:04:05Z 까지 한 번 쓴다.", Link: "../invite/x",
			LinkNote: "이 서버는 메일을 안 보낸다 - 아래 링크를 받을 사람에게 직접 전해라(한 번만 보인다).", Back: "../admin", BackLabel: "관리"},
		screen.Result{Title: "하지 못했다", Message: "다시 제출해라.", Back: "./"},
		admin,
		screen.Admin{Base: "./", Key: "k"},
		attachAdmin,
		screen.PurgeAttachment{SHA: "ab", Reason: "stale", Rows: 1, Refs: 2, Items: 1, Judgments: 1, ProjectCount: 2, Projects: []string{"p", ""}, Size: "2.0 MiB", Mime: "image/png",
			Placed: true, Orphans: 1, Held: true, Changed: "확인한 뒤 그 첨부의 행 · 참조 수가 바뀌었다 - 다시 세어 확인해라", Action: "attachment-purge", Key: "k", Back: "admin"},
		screen.PurgeAttachment{SHA: "ab", Action: "attachment-purge", Key: "k"},
		screen.RemoveProject{Project: "p", Reason: "stale", Action: "project-remove", Key: "k", Back: "admin", Deleted: counts, Kept: counts, Cleared: map[string]int{"item_parent_foreign": 1}},
		screen.RemoveProject{Project: "p", Reason: "stale", Back: "admin", Blocking: map[string]int{"item": 3}, Cleared: map[string]int{"item_parent_foreign": 1}, Refusal: refusal},
		screen.Landing{Target: "./" + screen.LandingSlot + "/device"},
	}
}

// TestAccountScreensAreEnglish 는 FD_LANG=en 에서 계정 화면 꼴 전부(평문 알림이 꺼진 벌 · 켜진 벌)의 보이는 글에 한글이 안 남는지 잰다 - 화면 틀의
// 글 · 보이는 속성과 api 가 싣는 대표 문장이 계정 화면 표(lang 의 screenCatalog)로 옮겨진다. 빨개지면 남은 줄을 그 표에 넣는다.
func TestAccountScreensAreEnglish(t *testing.T) {
	kinds := map[string]bool{}
	for _, plain := range []bool{false, true} {
		for _, v := range englishScreenViews() {
			rec := httptest.NewRecorder()
			Screens(WithLang(lang.English), WithPlaintextNotice(plain && auth.PlaintextOnScreens(plainPolicy))).
				Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), http.StatusOK, v)
			doc := rec.Body.String()
			if !strings.Contains(doc, `<html lang="en" data-board>`) {
				t.Fatalf("%T: 영어 문서가 아니다", v)
			}
			for _, line := range visibleLines(doc) {
				if lang.HasHangul(line) {
					t.Errorf("%T(평문 %v): 한글이 남았다 - internal/lang/screen_catalog.go 에 넣어라: %q", v, plain, line)
				}
			}
			kinds[fmt.Sprintf("%T", v)] = true
		}
	}
	if len(kinds) != len(allViews) {
		t.Errorf("화면 꼴 %d 개를 쟀다 - allViews 의 %d 개 전부여야 한다(%v)", len(kinds), len(allViews), kinds)
	}
	// 옮김이 실제로 돌았다는 대조 - 한글 0 의 까닭이 「글이 비었다」면 이 시험은 아무것도 안 잰다.
	all := ""
	for _, v := range englishScreenViews() {
		rec := httptest.NewRecorder()
		Screens(WithLang(lang.English)).Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), http.StatusOK, v)
		all += rec.Body.String()
	}
	for _, w := range []string{"Sign in", "flightdeck sign-up", "Role: member · invite expires:", "Approve a device", "Link shown once",
		"Accounts (3)", "Manage subprojects", "Rows removed along with it", "The board address has changed", "Project removed (alpha)"} {
		if !strings.Contains(all, w) {
			t.Errorf("영어 화면에 %q 가 없다", w)
		}
	}
}
