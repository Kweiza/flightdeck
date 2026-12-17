package api

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/screen"
	"github.com/kweiza/flightdeck/internal/service"
)

// 관리 화면의 첨부 상한 고치기 - POST /actions/admin/attach-limits (관리자 화면 세션).
//
// 값은 첨부 자리의 LIMITS 에 네 값을 함께 적고(service.Attachments.SetLimits), 그 파일이 있는 동안 기동 환경(FD_ATTACH_*)을 이긴다.
// reset=1 이면 파일을 지워 기동 환경값으로 되돌린다. 판정 · 멱등은 다른 관리 쓰기와 같은 길이다(adminForm - /actions/admin/ 접두는
// AccountScreenWrite 가 관리자 화면 쓰기로 다시 잰다). 파일을 바꾸는 일은 SetLimits 가 쓰기 Tx 안에서 주체를 다시 잰 뒤에만 한다(첨부
// 지우기와 같은 결 - 그사이 강등 · 로그아웃이 먼저 커밋됐으면 안 바뀐다).

// adminAttachLimitsPath 는 첨부 상한 폼이 제출되는 자리다.
const adminAttachLimitsPath = "/actions/admin/attach-limits"

// attachLimitFields 는 폼 칸 이름과 그 이름표다(칸 순서 = 화면 순서).
var attachLimitFields = []struct{ name, label string }{{"image", "그림"}, {"video", "영상"}, {"file", "파일"}, {"total", "전체"}}

// ParseAttachLimitsForm 은 상한 폼의 네 칸을 읽는다. 순수 함수다(get 은 폼 값 읽기). 칸마다 blob.ParseSize 꼴(「20GiB」 · 「200M」 ·
// 「1048576」)이고 빈 칸은 오류다 - 빈 칸을 기본값으로 읽으면 사람이 지운 칸이 말없이 20GiB 따위로 넓어진다. 범위는 blob.CheckLimits.
func ParseAttachLimitsForm(get func(string) string) (blob.Limits, error) {
	var l blob.Limits
	dst := map[string]*int64{"image": &l.Image, "video": &l.Video, "file": &l.File, "total": &l.Total}
	for _, f := range attachLimitFields {
		raw := strings.TrimSpace(get(f.name))
		if raw == "" {
			return blob.Limits{}, fmt.Errorf("%s 상한 칸이 비었다", f.label)
		}
		n, err := blob.ParseSize(raw)
		if err != nil {
			return blob.Limits{}, fmt.Errorf("%s 상한: %w", f.label, err)
		}
		*dst[f.name] = n
	}
	if err := blob.CheckLimits(l); err != nil {
		return blob.Limits{}, err
	}
	return l, nil
}

// limitFormValue 는 바이트 수를 폼 칸 값으로 옮긴다. 순수 함수다. 나누어떨어지면 GiB · MiB · KiB, 아니면 십진 바이트 - 그대로 다시
// 보내면 ParseAttachLimitsForm 이 같은 수로 읽는다(왕복 시험).
func limitFormValue(n int64) string {
	for _, u := range []struct {
		size int64
		name string
	}{{blob.GiB, "GiB"}, {blob.MiB, "MiB"}, {1 << 10, "KiB"}} {
		if n > 0 && n%u.size == 0 {
			return strconv.FormatInt(n/u.size, 10) + u.name
		}
	}
	return strconv.FormatInt(n, 10)
}

// AdminAttachLimitsView 는 관리 화면의 상한 폼 값이다. 순수 함수다.
func AdminAttachLimitsView(st service.LimitsState) screen.AdminAttachLimits {
	l := st.Effective
	if st.Err != "" {
		l = st.Env // 못 읽은 동안의 전체 0 은 사람이 정한 값이 아니다 - 폼은 기동 환경값에서 다시 고르게 한다
	}
	v := screen.AdminAttachLimits{Image: limitFormValue(l.Image), Video: limitFormValue(l.Video), File: limitFormValue(l.File),
		Total: limitFormValue(l.Total), Saved: st.Saved || st.Err != "", Editable: st.Editable, Error: st.Err}
	switch {
	case st.Err != "":
		v.Source = "화면에서 정한 값(첨부 자리의 LIMITS)을 못 읽어 새 올리기를 껐다 - 다시 저장하면 풀린다"
	case st.Saved:
		v.Source = "화면에서 정한 값이다(첨부 자리의 LIMITS) - 기동 환경(FD_ATTACH_*)보다 먼저다"
	default:
		v.Source = "기동 환경(FD_ATTACH_IMAGE_MAX · FD_ATTACH_VIDEO_MAX · FD_ATTACH_FILE_MAX · FD_ATTACH_QUOTA)의 값이다"
	}
	return v
}

func (s *server) handleAdminAttachLimits(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.adminForm(w, r); !ok {
		return
	}
	var l *blob.Limits
	if r.PostFormValue("reset") != "1" {
		got, err := ParseAttachLimitsForm(r.PostFormValue)
		if err != nil {
			s.renderResult(w, r, http.StatusBadRequest, "하지 못했다", err.Error()+" - 관리 화면에서 다시 적어라", AdminPath, "관리")
			return
		}
		l = &got
	}
	if err := s.attachments().SetLimits(r.Context(), l); err != nil {
		s.screenFail(w, r, err, AdminPath, "관리")
		return
	}
	s.adminDone(w, r, pick(l == nil, "attach-limits-reset", "attach-limits"), "")
}
