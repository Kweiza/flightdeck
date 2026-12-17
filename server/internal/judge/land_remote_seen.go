package judge

import (
	"fmt"
	"slices"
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
	if len(f) != 2 || !ObsIsSHA(f[1]) || !landTipName(f[0]) {
		return LandPushReport{}, false
	}
	return LandPushReport{Tip: f[0], SHA: f[1], Confirmed: seen == landPushSeenText}, true
}

// landTipName 은 tip 이 쓰는 쪽(fd land --push)이 지나게 한 꼴인가다: 원격 이름과 브랜치 이름이 **따로** LandRefRefusal 를 지나고 「/」로
// 이었다. 쓰는 쪽은 둘을 따로 재므로 합친 이름을 한 이름으로 재면(길이 상한) 긴 브랜치의 정상 보고를 버린다. 원격 이름에도 「/」가 올 수
// 있어 어디서 잘렸는지 모르니 자를 자리마다 잰다.
func landTipName(tip string) bool {
	for i := range len(tip) {
		if tip[i] == '/' && LandRefRefusal(tip[:i]) == "" && LandRefRefusal(tip[i+1:]) == "" {
			return true
		}
	}
	return false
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
// 같은 값이거나 조상이면 실렸다(원격 끝의 조상은 원격에 있다) - 다만 그 끝을 **보고 뒤에** 읽은 관측(tip.Seen)일 때만이다. 보고 앞 관측이
// 그 sha 를 담았어도 그 뒤 원격이 되감겼을 수 있다 - 보고 뒤 관측이 없으면 「보고 뒤 관측 없음」이다. 시각은 끝이 바뀐 때(tip.At - push 한
// 기기는 push 때)가 아니라 관측한 때다: push 한 그 값을 보고 뒤에 다시 읽었으면 끝은 그 뒤 안 바뀌었어도 실린 것이다.
// 아니면 끝이 보고 뒤에 바뀐 것인가를 먼저 가른다 - 보고 앞의 끝이 그 sha 를 안 담은 것은 「아직 관측이 안 따라왔다」지 「안 실렸다」가 아니다.
//
// ★ 끝 이름(tip.Label - 관측 기기의 원격 이름 · 기본 브랜치 이름)은 그 기기 로컬 기본 브랜치의 upstream 끝이다. 관측은 추적 ref 의 전체
// 이름을 싣지 않으므로, 로컬 main 이 다른 원격 브랜치를 추적하면 그 끝이 origin/main 으로 보인다 - 그 오판은 관측 꼴이 ref 이름을 실어야
// 막힌다(지금은 이름 대조까지만 한다).
func LandRemoteSeen(r LandPushReport, at time.Time, tip TipPick, answers []TipAnswer) string {
	switch {
	case tip.Status == TipNone || tip.From != TipFromRemote:
		return LandUnseenNoObs
	case tip.Label() != r.Tip:
		return LandUnseenOther
	case tip.SHA == r.SHA:
		return seenAfter(tip, at)
	}
	switch tipRelations(tip.Machines, answers)[ObsKey{ObsKindAncestry, r.SHA, tip.SHA}] {
	case model.ObsAncestor:
		return seenAfter(tip, at)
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

// LandReportAt 은 원격 랜딩 보고 하나와 그 보고 시각(줄 행이 닫힌 때, 서버 시계)이다.
type LandReportAt struct {
	Report LandPushReport
	At     time.Time
}

// LandAskSHAs 는 원격 랜딩 보고들 가운데 기기 machine 의 want 에서 끝에 대해 물을 sha 다(보고 순서, 중복 없이). 순수 함수다.
//   - 끝이 원격 끝이 아니면 없다 - 물어도 판정(관측 없음)이 안 바뀐다.
//   - 이 기기가 끝 무리(tip.Machines)가 아니면 없다 - 판정은 그 무리의 답만 센다(tipRelations). 무리 밖 기기에 묻는 것은 헛물음이다.
//   - 보드가 「봤다」로 읽는 보고(LandRemoteSeen - 같은 끝 · 같은 답)는 뺀다 - 본 보고를 다시 묻지 않는다.
func LandAskSHAs(machine string, lands []LandReportAt, tip TipPick, answers []TipAnswer) []string {
	if tip.Status == TipNone || tip.From != TipFromRemote || !slices.Contains(tip.Machines, machine) {
		return nil
	}
	var out []string
	for _, l := range lands {
		if LandRemoteSeen(l.Report, l.At, tip, answers) != LandSeen && !slices.Contains(out, l.Report.SHA) {
			out = append(out, l.Report.SHA)
		}
	}
	return out
}

// seenAfter 는 끝이 그 sha 를 담을 때의 판정이다: 그 끝을 보고 시각 at 뒤에 읽었으면 봤다, 아니면 보고 뒤 관측이 아직 없다.
func seenAfter(tip TipPick, at time.Time) string {
	if tip.Seen.Before(at) {
		return LandUnseenBefore
	}
	return LandSeen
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
// 나이(사람 글)다. More 는 이 줄에 접은 같은 까닭의 다른 보고 수다(보드가 같은 상태끼리 묶는다 - 0 이면 이 한 건뿐).
type LandUnseenView struct {
	State                 string
	Report                LandPushReport
	Row                   int64
	Session               string
	Observed, ObservedSHA string
	Ago                   string
	More                  int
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
	head := "⚠ 랜딩 보고했으나 원격에서 아직 못 봄"
	if v.More > 0 {
		head += fmt.Sprintf("(같은 까닭 외 %d건)", v.More)
	}
	return fmt.Sprintf("%s — 줄 행 %d · 세션 %s · %s ← %s · 보고 %s 전 · 관측 끝 %s · %s",
		head, v.Row, v.Session, v.Report.Tip, shortObsSHA(v.Report.SHA), v.Ago, observed, why)
}

// shortObsSHA 는 sha 의 앞 12 글자다(짧으면 그대로).
func shortObsSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
