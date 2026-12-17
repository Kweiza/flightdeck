package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/mail"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/web"
)

// TestAccountScreenSentencesAreEnglish 는 api 가 계정 화면에 싣는 고정 문장(결과 제목 · 글 · 관리 알림 · 설정 표 · 기기 승인 대상 · 프로젝트 지우기
// 거절 · 메일 안내 · 시도 한도 · 로그인 이름과 암호 판정)이 FD_LANG=en 에서 한글 없이 옮겨지는지 잰다 - 운영과 같은 렌더러(web.Screens)를 지난다.
// 문장은 그것을 짓는 함수 · 표에서 꺼낸다(adminNotices · adminSettings · transportSettings · attachment*Setting · resetDoneMessage ·
// DescribeDeviceTarget · store.JudgeHintAdoption · store.JudgeProjectRemoval · mail). 처리기 안에서 바로 짓는 문장(결과 제목 · 가입 · 기기 승인
// 글 · 초대 · 재설정 링크 글)은 그 꼴을 여기 옮겨 적었다 - 처리기의 문장을 고치면 여기와 표(internal/lang/screen_catalog.go)를 함께 고친다.
// 원장 · 판정의 거절 사유(store.AccountRefusedError 등)는 이 범위 밖이다(표에 없으면 그 줄은 한국어 그대로다).
func TestAccountScreenSentencesAreEnglish(t *testing.T) {
	e := newEnv(t, nil)
	var lines []string
	add := func(s ...string) { lines = append(lines, s...) }

	for code := range adminNotices {
		add(AdminNotice(code, ""), AdminNotice(code, "alpha"))
	}
	for _, s := range e.srv.adminSettings(context.Background()) {
		add(s.Name, s.Value, s.Note)
	}
	plain := auth.TLSPolicy{Mode: auth.TLSPlainPrivate, Hosts: []string{"nas.local"}}
	for _, p := range []auth.TLSPolicy{{}, plain} {
		for _, s := range transportSettings(p, map[string]uint64{}) {
			add(s.Name, s.Value, s.Note)
		}
	}
	lim := blob.Limits{Image: 10 * blob.MiB, Video: blob.GiB, File: 1000, Total: 2 * blob.GiB}
	for _, h := range []service.AttachmentHealth{{OK: true}, {Code: service.CodeAttachmentsOff}, {Code: "attachments_disk"}} {
		s := attachmentSetting(lim, h)
		add(s.Name, s.Value, s.Note)
	}
	for _, u := range []struct {
		used int64
		err  error
	}{{12, nil}, {3 * blob.MiB, nil}, {0, errors.New("x")}} {
		s := attachmentUsageSetting(u.used, u.err)
		add(s.Name, s.Value, s.Note)
	}
	for _, r := range []store.ResetResult{{Login: "kim"}, {Login: "kim", RevokedDevices: 2, DroppedCodes: 1}} {
		add(resetDoneMessage(r))
	}
	for _, f := range []store.HintFacts{
		{},
		{Hint: "m-1", ApproverPrivileged: true},
		{Hint: "m-1"},
		{Hint: "m-1", RowExists: true, RowRevoked: true},
		{Hint: "m-1", RowExists: true, RowHasToken: true},
		{Hint: "m-1", RowExists: true, RowAccount: "a", Approver: "a", RowHasToken: true, ProofMatches: true},
		{Hint: "m-1", RowExists: true, Owner: "o", Approver: "o"},
		{Hint: "m-1", RowExists: true, Owner: "o", Approver: "a"},
		{Hint: "m-1", RowExists: true, RowAccount: "b", Approver: "a"},
	} {
		v := store.JudgeHintAdoption(f)
		id := ""
		if v.Use {
			id = "m-1"
		}
		add(DescribeDeviceTarget(store.DeviceTarget{MachineID: id, Replaces: v.Replaces, Reason: v.Reason}))
	}
	for _, k := range []string{"item", "judgment", "judgment_foreign", "project_subproject_revision", "subproject_revision_foreign"} {
		_, why := store.JudgeProjectRemoval(map[string]int{k: 2})
		add(why)
	}
	rc, _ := mail.Screen{}.Deliver(context.Background(), mail.Message{})
	add(rc.Note, mail.FailedNote, attemptRefusal, attemptBusy, linkResubmit, screen.ResetEnds, "두 암호 칸이 다르다")
	for _, l := range []string{"", strings.Repeat("a", 65), "_a", "a b"} {
		add(auth.JudgeLogin(l).Error())
	}
	for _, p := range []string{"\xff\xfe", strings.Repeat("a", auth.PasswordMaxBytes+1), "short"} {
		add(auth.JudgePassword(p).Error())
	}
	// 처리기 안에서 짓는 글(account_screens.go) - 제목 · 돌아갈 자리 이름 · 글의 꼴
	add("하지 못했다", "폼을 읽을 수 없다", "다시 제출해라.", "잠시 뒤에", "가입했다", "암호를 정했다", "승인했다", "초대를 만들었다", "재설정 링크를 냈다",
		"처음으로", "보드", "기기 승인", "관리", "끄기 · 켜기 값이 없다 - 관리 화면의 단추로 다시 해라",
		"kim 계정(member)을 만들고 로그인했다. 기기 my laptop(ABCD-EFGH)를 함께 승인했다 - 터미널의 fd login 이 곧 끝난다.",
		"기기 my laptop(ABCD-EFGH)를 내 기기로 승인했다 - 터미널의 fd login 이 곧 끝난다.",
		"member 역할의 초대다. 2026-11-29T03:04:05Z 까지 한 번 쓴다.",
		"kim 계정의 암호를 정하는 링크다. 2026-11-29T03:04:05Z 까지 한 번 쓴다. 앞서 낸 링크는 이제 안 통한다. "+screen.ResetEnds)

	screens := web.Screens(web.WithLang(lang.English))
	tag := regexp.MustCompile(`(?s)<[^>]*>`)
	var left []string
	for _, s := range lines {
		if s == "" || !lang.HasHangul(s) {
			continue
		}
		rec := httptest.NewRecorder()
		screens.Render(rec, httptest.NewRequest(http.MethodGet, "/", nil), http.StatusOK, screen.Result{Title: "x", Message: s})
		doc := rec.Body.String()
		i, j := strings.Index(doc, "<h1>x</h1>"), strings.Index(doc, "</main>")
		if i < 0 || j < i {
			t.Fatalf("결과 화면을 못 읽었다:\n%s", doc)
		}
		if got := tag.ReplaceAllString(doc[i:j], ""); lang.HasHangul(got) {
			left = append(left, s)
		}
	}
	if len(lines) < 60 {
		t.Fatalf("문장 %d 개만 모았다 - 꺼내는 자리를 못 읽었다", len(lines))
	}
	if len(left) > 0 {
		t.Fatalf("FD_LANG=en 인데 한글이 남은 계정 화면 문장 %d 개 - internal/lang/screen_catalog.go 에 넣어라:\n  %s", len(left), strings.Join(left, "\n  "))
	}
}
