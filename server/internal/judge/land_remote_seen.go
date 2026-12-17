package judge

import (
	"fmt"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 원격 랜딩 확인 - 설계 4.11 「머신 사이 랜딩」 4단계. 세션이 `fd land --push` 로 ok 를 보고하면 줄 행(landing_queue)의 left_detail 에
// 원격 끝 · push 한 sha 가 남는다(LandPushDetail). 서버는 그 sha 가 원격에 실렸는지를 **자기 보고가 아니라** 그 뒤 관측의 기본 브랜치
// 끝(PickDefaultTip - 관측의 remote_sha)과 조상 답으로 잰다. 못 보면 보드 레인 절에 「랜딩 보고했으나 원격에서 아직 못 봄」을 낸다.
//
// ★ 보고한 sha 는 「무엇을 찾을지」일 뿐이다 - 랜딩 sha(item.LandedRef)로 쓰지 않는다(model.LandingLeftOK 주석).

// LandPushDetailPrefix 는 원격 랜딩 ok 보고 한 줄의 머리다. 원장에서 원격 랜딩 행을 고르는 질의(store.RecentRemoteLandings)도 이 머리로 거른다.
const LandPushDetailPrefix = "원격 랜딩 "

const (
	landPushSeenText   = "원격 확인"
	landPushUnseenText = "원격 미확인"
)

// LandPushReport 는 원격 랜딩 ok 보고 한 줄의 뜻이다: 원격 끝(origin/main 꼴), push 한 sha, 클라이언트의 ls-remote 확인 여부.
type LandPushReport struct {
	Tip       string
	SHA       string
	Confirmed bool
}

// LandPushDetail 은 원격 랜딩 ok 보고의 한 줄(줄 행 left_detail)이다. 순수 함수다. 쓰는 쪽(fd land --push)과 읽는 쪽(ParseLandPushDetail)이
// 이 꼴 하나를 쓴다.
func LandPushDetail(r LandPushReport) string {
	seen := landPushSeenText
	if !r.Confirmed {
		seen = landPushUnseenText
	}
	return LandPushDetailPrefix + r.Tip + " " + r.SHA + " · " + seen
}

// ParseLandPushDetail 은 줄 행 left_detail 을 원격 랜딩 보고로 읽는다. 순수 함수다. 꼴이 아니면(손으로 친 ok 사유 · 로컬 절차) 거짓이다.
// 끝 이름은 LandRefRefusal 를 지나는 remote/branch 꼴이고 sha 는 관측 sha 꼴이어야 한다 - 손으로 친 사유가 우연히 머리를 맞춰도 엉뚱한
// 값으로 관측을 묻지 않는다.
func ParseLandPushDetail(detail string) (LandPushReport, bool) {
	rest, ok := strings.CutPrefix(detail, LandPushDetailPrefix)
	if !ok {
		return LandPushReport{}, false
	}
	head, seen, ok := strings.Cut(rest, " · ")
	if !ok || (seen != landPushSeenText && seen != landPushUnseenText) {
		return LandPushReport{}, false
	}
	f := strings.Split(head, " ")
	if len(f) != 2 || !ObsIsSHA(f[1]) || !strings.Contains(f[0], "/") || LandRefRefusal(f[0]) != "" {
		return LandPushReport{}, false
	}
	return LandPushReport{Tip: f[0], SHA: f[1], Confirmed: seen == landPushSeenText}, true
}

// 원격 랜딩 확인의 상태.
const (
	LandSeen          = "seen"           // 관측한 원격 끝이 그 sha 이거나 그 sha 의 자손이다
	LandUnseenNoObs   = "no-observation" // 원격 끝 관측이 없다(관측 없음 · 로컬 끝뿐)
	LandUnseenOther   = "other-tip"      // 관측한 끝이 보고한 원격 · 브랜치가 아니다
	LandUnseenBefore  = "before-report"  // 관측한 원격 끝이 보고 앞에 읽은 것이다
	LandUnseenAbsent  = "absent"         // 보고 뒤 원격 끝이 그 sha 를 담지 않는다(조상 아님)
	LandUnseenPending = "pending"        // 보고 뒤 원격 끝이 다른 값이고 조상 답이 아직 없다
)

// LandRemoteSeen 은 원격 랜딩 보고 r(보고 시각 at - 줄 행이 닫힌 때, 서버 시계)이 관측으로 원격에 실렸나다. 순수 함수다. tip 은 관측의
// 기본 브랜치 끝(PickDefaultTip), answers 는 조상 답이다(그 끝 무리 기기의 답만 센다 - tipRelations).
//
// 같은 값이거나 조상이면 시각과 무관하게 실렸다(원격 끝의 조상은 원격에 있다). 아니면 끝이 보고 뒤에 읽은 것인가를 먼저 가른다 - 보고 앞의
// 끝이 그 sha 를 안 담은 것은 「아직 관측이 안 따라왔다」지 「안 실렸다」가 아니다.
func LandRemoteSeen(r LandPushReport, at time.Time, tip TipPick, answers []TipAnswer) string {
	switch {
	case tip.Status == TipNone || tip.From != TipFromRemote:
		return LandUnseenNoObs
	case tip.Label() != r.Tip:
		return LandUnseenOther
	case tip.SHA == r.SHA:
		return LandSeen
	}
	switch tipRelations(tip.Machines, answers)[ObsKey{ObsKindAncestry, r.SHA, tip.SHA}] {
	case model.ObsAncestor:
		return LandSeen
	case model.ObsNotAncestor:
		if tip.At.Before(at) {
			return LandUnseenBefore
		}
		return LandUnseenAbsent
	}
	if tip.At.Before(at) {
		return LandUnseenBefore
	}
	return LandUnseenPending
}

// landUnseenWhy 는 못 봄 상태마다의 까닭 글이다(고정 글 - 값은 줄의 다른 칸이 싣는다).
var landUnseenWhy = map[string]string{
	LandUnseenNoObs:   "원격 끝 관측이 없다",
	LandUnseenOther:   "관측한 끝이 보고한 원격 · 브랜치가 아니다",
	LandUnseenBefore:  "보고 뒤의 원격 끝 관측이 아직 없다",
	LandUnseenAbsent:  "보고 뒤 원격 끝에 없다",
	LandUnseenPending: "보고 뒤 원격 끝의 조상인지 답이 아직 없다",
}

// LandUnseenView 는 못 봄 한 건의 보드 한 줄 재료다. Observed · ObservedSHA 는 관측한 끝(origin/main 꼴)과 그 sha(없으면 빈 글), Ago 는 보고
// 나이(사람 글)다.
type LandUnseenView struct {
	State                 string
	Report                LandPushReport
	Row                   int64
	Session               string
	Observed, ObservedSHA string
	Ago                   string
}

// LandUnseenLine 은 못 봄 한 건의 보드 한 줄이다. 순수 함수다. 상태가 못 봄이 아니면 빈 글이다.
func LandUnseenLine(v LandUnseenView) string {
	why, ok := landUnseenWhy[v.State]
	if !ok {
		return ""
	}
	observed := "-"
	if v.Observed != "" {
		observed = v.Observed + "=" + shortObsSHA(v.ObservedSHA)
	}
	return fmt.Sprintf("⚠ 랜딩 보고했으나 원격에서 아직 못 봄 — 줄 행 %d · 세션 %s · %s ← %s · 보고 %s 전 · 관측 끝 %s · %s",
		v.Row, v.Session, v.Report.Tip, shortObsSHA(v.Report.SHA), v.Ago, observed, why)
}

// shortObsSHA 는 sha 의 앞 12 글자다(짧으면 그대로).
func shortObsSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
