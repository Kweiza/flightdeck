package judge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
)

// 원장 초인종의 순수 판정 - 누가 울리나(입구), 시도 끝값의 까닭, 기기 점유(차지 · 세대), 세션 목록의 번호, 시도 결과 보고의 인가 · 전이,
// 기기 API 요청의 꼴. 읽는 것은 인자뿐이고 쓰는 자리(store 의 Tx.PutDeviceSessions · Tx.SettleAttempts · api 의 미들웨어)가 같은 쓰기
// 트랜잭션에서 다시 읽은 사실을 넣는다. 판정은 여기 하나다(입구마다 다시 짓지 않는다).
//
// ★ 409 는 두 갈래뿐이다: 요청 (agent, gen) 이 지금 점유가 아님(agent_superseded - 세대 비교)과 같은 임대의 상충 끝값(attempt_settled).
// 보고 항목의 임대(gen, lease)나 논리 키(알림 난 때 · 회차 · 세션)가 행과 어긋나는 것은 409 가 아니라 그 항목의 stale 이다 - 옛 세대 ·
// 옛 임대 · 덤프 복원 전의 시도는 새 임대를 못 바꾼다.

// DeviceRefusal 은 기기 API(세션 목록 PUT · 시도 GET · 시도 결과 보고)와 원장 발송 표지의 거절 하나다. 코드 하나에 HTTP 상태 하나이고
// (DeviceStatus), Current 는 응답의 error.current(model.AgentConflictDetail · model.AttemptsDetail · model.SessionsDetail - 없으면 nil)다. 판정 · store · api 가
// 이 한 타입으로 나른다(errors.As). 거절은 늘 쓰기 0 이다.
type DeviceRefusal struct {
	Code    string
	Reason  string
	Current any
}

func (e *DeviceRefusal) Error() string { return e.Reason }

// Status 는 그 코드의 HTTP 상태다(DeviceStatus).
func (e *DeviceRefusal) Status() int { return DeviceStatus(e.Code) }

var deviceStatus = map[string]int{
	model.CodeBadRing:          http.StatusBadRequest,
	model.CodeTooManySessions:  http.StatusBadRequest,
	model.CodeBadSessions:      http.StatusBadRequest,
	model.CodeSessionForbidden: http.StatusForbidden,
	model.CodeAgentConflict:    http.StatusConflict,
	model.CodeAgentSuperseded:  http.StatusConflict,
	model.CodeSeqConflict:      http.StatusConflict,
	model.CodeAttemptForbidden: http.StatusForbidden,
	model.CodeAttemptSettled:   http.StatusConflict,
	model.CodeDupAttempt:       http.StatusBadRequest,
	model.CodeBadWhy:           http.StatusBadRequest,
	model.CodeBadReport:        http.StatusBadRequest,
}

// DeviceStatus 는 기기 API 거절 코드의 HTTP 상태다. 모르는 코드는 500 이다(새 코드를 표에 안 실은 결함이 4xx 로 숨지 않게).
func DeviceStatus(code string) int {
	if s, ok := deviceStatus[code]; ok {
		return s
	}
	return http.StatusInternalServerError
}

// SupersededRefusal 은 요청 (agent, gen) 이 기기의 지금 점유가 아니라는 409 agent_superseded 다(세션 목록 PUT · 시도 목록 · 시도 결과
// 보고가 같은 거절을 낸다).
func SupersededRefusal() *DeviceRefusal {
	return &DeviceRefusal{Code: model.CodeAgentSuperseded,
		Reason: "요청의 (agent, gen) 이 이 기기의 지금 점유가 아니다 - 세션 목록을 다시 차지한다(gen 0)"}
}

// ConflictRefusal 은 다른 fd agent 실행이 이 기기를 맡고 있다는 409 agent_conflict 다(retryAfterS 초 뒤 다시 차지 - error.current).
func ConflictRefusal(retryAfterS int64) *DeviceRefusal {
	return &DeviceRefusal{Code: model.CodeAgentConflict, Current: model.AgentConflictDetail{RetryAfterS: retryAfterS},
		Reason: fmt.Sprintf("이 기기는 다른 fd agent 실행이 맡고 있다 - %d초 뒤 다시 차지한다", retryAfterS)}
}

// SessionForbiddenRefusal 은 세션 목록에 같은 계정의 다른 기기 세션 ids 가 있다는 403 session_forbidden 이다(목록 전부 0행). error.current 가
// 그 세션들을 짚는다(SessionsDetail). 남의 계정 세션은 여기 안 온다 - 원장에 없는 세션처럼 200 unknown 이다(있음을 알리지 않는다).
func SessionForbiddenRefusal(ids []string) *DeviceRefusal {
	return &DeviceRefusal{Code: model.CodeSessionForbidden, Current: sessionsDetail(ids),
		Reason: fmt.Sprintf("세션 목록의 세션 %d 개가 이 기기의 것이 아니다 - 목록은 이 기기에서 연 세션만 싣는다(아무것도 안 바꿨다)", len(ids))}
}

// BadSessionsRefusal 은 세션 ids 하나하나가 까닭인 400 bad_sessions 다(꼴 틀림 · 겹침 · 관측 되감김 - why 는 첫 까닭). error.current 가 그
// 세션들을 짚는다. 목록 전체의 꼴(agent · run · gen · prev_gen · seq · sessions 칸)이 틀린 거절은 짚을 세션이 없어 이것을 안 쓴다.
func BadSessionsRefusal(why string, ids []string) *DeviceRefusal {
	return &DeviceRefusal{Code: model.CodeBadSessions, Current: sessionsDetail(ids),
		Reason: fmt.Sprintf("세션 목록의 꼴이 틀렸다(세션 %d 개, error.current.sessions): %s", len(ids), why)}
}

// SessionRefMax 는 세션 거절 본문(model.SessionsDetail)에 싣는 세션 id 하나의 바이트 상한이다. 세션 id 꼴의 상한(128)보다 커서, 잘린 값은
// 맞는 세션 id 와 겹치지 않는다.
const SessionRefMax = 256

// SessionRef 는 세션 id 를 거절 본문에 싣는 꼴이다. 순수 함수다. 깨진 UTF-8 바이트는 하나마다 U+FFFD 로(JSON 이 글을 실을 때와 같다), 그리고
// SessionRefMax 바이트를 넘으면 글자 경계에서 자른다 - 세션 id 꼴 안의 값은 그대로다. agent 는 제 세션 id 에 이 함수를 씌워 본문의 값과 맞댄다.
func SessionRef(id string) string {
	var b strings.Builder
	for _, r := range id { // 깨진 바이트는 range 가 하나마다 utf8.RuneError 로 낸다
		if b.Len()+utf8.RuneLen(r) > SessionRefMax {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sessionsDetail 은 세션 ids 를 요청 차례 · 겹침 없이 SessionRef 꼴로 싣는 error.current 다.
func sessionsDetail(ids []string) model.SessionsDetail {
	out := model.SessionsDetail{Sessions: []string{}}
	for _, id := range ids {
		if ref := SessionRef(id); !slices.Contains(out.Sessions, ref) {
			out.Sessions = append(out.Sessions, ref)
		}
	}
	return out
}

// DeviceCodes 는 기기 API 거절 코드 전부다(정렬 - 시험이 표와 맞댄다).
func DeviceCodes() []string {
	out := make([]string, 0, len(deviceStatus))
	for c := range deviceStatus {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

// ─────────────────────────────────────────────────────────────────────────────
// 누가 울리나 - 입구
// ─────────────────────────────────────────────────────────────────────────────

// 원장 발송 표지를 가르는 경로의 머리다.
const (
	ringUIPrefix  = "/ui/"
	ringAPIRoot   = "/api/v1"
	ringAPIPrefix = ringAPIRoot + "/"
)

// RingByEntry 는 요청 하나가 낼 알림의 ring_by 다(API 미들웨어 한 자리가 처리기 앞에서 부른다). 순수 함수다.
//   - 경로가 `/ui/` 로 시작하면(서버 보드의 쓰기 · 폐기) ledger 다 - 머리를 보지 않는다.
//   - `/api/v1` 아래의 쓰기(GET · HEAD · OPTIONS 밖의 메서드)는 머리 Fd-Ring 이 `ledger` 이거나 비었으면 ledger, 그 밖 값(outside 포함)이면
//     400 bad_ring(*DeviceRefusal - 처리기 전, 쓰기 0)이다. 머리가 여럿이면 부르는 쪽이 `,` 로 이어 넘긴다(한 값만 받는다).
//   - 그 밖(조회 · 다른 경로)은 outside 다(쓰기가 아니라 알림을 안 낸다).
//
// ★ 표지 없는 쓰기의 기본값은 ledger 다(표지 없이 쓰던 옛 Python 보드를 걷은 0.104 부터). 사람 대신 쓴 것은 울려야 하므로 「울리지 않음」
// 표지는 두지 않는다 - outside 는 서버 안 호출(model.RingOf 의 기본)만의 값이다. 새 fd 는 옛 서버와 섞여도 울리게 여전히 `ledger` 를
// 싣는다(기본값에 기대지 않는다).
// ★ 값을 다듬지 않는다(앞뒤 공백 · 대소문자) - 새 길은 원값 그대로 맞댄다.
func RingByEntry(method, path, header string) (string, error) {
	if strings.HasPrefix(path, ringUIPrefix) {
		return model.RingLedger, nil
	}
	if (path != ringAPIRoot && !strings.HasPrefix(path, ringAPIPrefix)) || !ringWrite(method) {
		return model.RingOutside, nil
	}
	switch header {
	case model.RingLedger, "":
		return model.RingLedger, nil
	}
	return "", &DeviceRefusal{Code: model.CodeBadRing, Reason: fmt.Sprintf("%s 머리는 %q 하나만 받는다(빼도 원장이 울린다) - 울리지 않게 하는 값은 없다",
		model.HeaderRing, model.RingLedger)}
}

// ringWrite 는 메서드가 쓰기인가다(조회 셋 밖은 모두 쓰기로 본다 - 모르는 메서드가 표지를 건너뛰지 않게).
func ringWrite(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false
	}
	return true
}

// ringWhy 는 끝값마다 받는 까닭이다. 비어 있는 목록은 까닭이 없어야 한다는 뜻이다(delivered).
var ringWhy = map[string][]string{
	model.OutcomeDelivered: nil,
	model.OutcomeUnknown:   {model.WhyWriteTimeout, model.WhyWriteBroken},
	model.OutcomeFailed: {model.WhyDeadNoSocket, model.WhyDeadRefused, model.WhyTimeout, model.WhyStaleRegistration, model.WhyNotLocal,
		model.WhyCCMismatch},
	model.OutcomeExpired: {model.WhyLease, model.WhyWithdrawn, model.WhyLapsed, model.WhySuperseded, model.WhyClosed, model.WhyTurnEnded,
		model.WhyReassigned},
	model.OutcomeSkipped: {model.WhyActor},
}

// RingWhy 는 끝값 outcome 이 까닭 why 를 받는가다. 순수 함수다. delivered 는 까닭이 없어야 하고, 나머지는 그 끝값의 허용 목록 안이어야
// 한다(빈 까닭도 거절). 모르는 끝값은 거짓이다.
func RingWhy(outcome, why string) bool {
	allowed, ok := ringWhy[outcome]
	if !ok {
		return false
	}
	if len(allowed) == 0 {
		return why == ""
	}
	return slices.Contains(allowed, why)
}

// ─────────────────────────────────────────────────────────────────────────────
// 기기 점유 - 세션 목록 PUT 의 ③ · ④
// ─────────────────────────────────────────────────────────────────────────────

// DeviceReportRow 는 기기 하나의 지금 점유(device_report 행)다.
type DeviceReportRow struct {
	Agent, Run string
	Gen, Seq   int64
	BodySHA    string
	ReportedAt time.Time
}

// ChargeKind 는 점유 판정의 갈래다.
type ChargeKind int

const (
	// ChargeHold 는 gen > 0 요청이 지금 점유다 - 세대 그대로 번호(SessionsSeq)로 간다.
	ChargeHold ChargeKind = iota + 1
	// ChargeReplay 는 같은 실행(agent · run)의 차지 재생이다 - 세대 · 시도 그대로 번호로 간다.
	ChargeReplay
	// ChargeNew 는 새 세대 Gen 이다 - 행을 갈고, 옛 세대 planned 를 끝내고(superseded), 목록을 통째 적용한다(번호를 안 본다).
	ChargeNew
	// ChargeConflict 는 409 agent_conflict 다 - 다른 실행이 ChargeHoldSeconds 안에 보고했다(RetryAfterS 뒤 다시).
	ChargeConflict
	// ChargeSuperseded 는 409 agent_superseded 다 - gen > 0 요청이 지금 점유가 아니다.
	ChargeSuperseded
)

// ChargeVerdict 는 점유 판정이다. Gen 은 Hold · Replay · New 의 세대 G 다.
type ChargeVerdict struct {
	Kind        ChargeKind
	Gen         int64
	RetryAfterS int64
}

// ChargeOccupancy 는 세션 목록 PUT 요청 req 가 기기의 지금 점유 row(없으면 nil)에 대해 무엇인가다. 순수 함수다. now 는 서버 시계다.
//   - gen > 0: 행이 있고 (agent, run, gen) 이 행과 같으면 Hold, 아니면 Superseded.
//   - gen = 0(차지): (a) 행의 agent · run 이 같으면 Replay(G = 행.gen) (b) 행이 없으면 New(G = prev_gen + 1) (c) 같은 agent 이고
//     prev_gen = 행.gen 이면 뒤 실행 New(G = 행.gen + 1) (d) 그 밖(다른 agent · 같은 agent 의 prev_gen 어긋남 - 옛 실행의 늦은 차지 포함)은
//     지금 − 행.reported_at < ChargeHoldSeconds 면 Conflict(남은 초, 올림), 아니면 New(G = 행.gen + 1).
//
// ★ 시계가 뒤로 가 지금이 reported_at 보다 앞이면 지난 시간을 0 으로 본다(남은 초는 창 길이를 안 넘는다).
func ChargeOccupancy(row *DeviceReportRow, req model.DeviceSessionsPut, now time.Time) ChargeVerdict {
	if req.Gen > 0 {
		if row == nil || row.Agent != req.Agent || row.Run != req.Run || row.Gen != req.Gen {
			return ChargeVerdict{Kind: ChargeSuperseded}
		}
		return ChargeVerdict{Kind: ChargeHold, Gen: row.Gen}
	}
	var prev int64
	if req.PrevGen != nil {
		prev = *req.PrevGen
	}
	switch {
	case row == nil:
		return ChargeVerdict{Kind: ChargeNew, Gen: prev + 1}
	case row.Agent == req.Agent && row.Run == req.Run:
		return ChargeVerdict{Kind: ChargeReplay, Gen: row.Gen}
	case row.Agent == req.Agent && prev == row.Gen:
		return ChargeVerdict{Kind: ChargeNew, Gen: row.Gen + 1}
	}
	hold := model.ChargeHoldSeconds * time.Second
	elapsed := max(now.Sub(row.ReportedAt), 0)
	if elapsed < hold {
		left := hold - elapsed
		return ChargeVerdict{Kind: ChargeConflict, Gen: row.Gen, RetryAfterS: int64((left + time.Second - 1) / time.Second)}
	}
	return ChargeVerdict{Kind: ChargeNew, Gen: row.Gen + 1}
}

// SeqKind 는 같은 세대 안 목록 번호의 판정이다.
type SeqKind int

const (
	SeqApply     SeqKind = iota + 1 // 새 번호 - 목록을 적용한다
	SeqStale                        // 옛 번호 - 200 stale, 쓰기 0
	SeqUnchanged                    // 같은 번호 · 같은 본문 - 200 unchanged, 쓰기 0
	SeqConflict                     // 같은 번호 · 다른 본문 - 409 seq_conflict
)

// SessionsSeq 는 지금 점유 row 에 대해 번호 seq · 본문 지문 sha 가 무엇인가다(Hold · Replay 뒤에만 부른다). 순수 함수다.
func SessionsSeq(row DeviceReportRow, seq int64, sha string) SeqKind {
	return SeqOrder(row.Seq, row.BodySHA, seq, sha)
}

// SeqOrder 는 한 세대 안의 마지막 번호 prev · 그 본문 지문 prevSHA 에 대해 새 번호 seq · 지문 sha 가 무엇인가다. 순수 함수다. 세대를
// 가르는 것(점유 세대 · 관측 자격 세대)은 부르는 쪽이 먼저 한다 - 번호는 같은 세대 안에서만 맞댄다(세션 목록 PUT · 관측 적재가 함께 쓴다).
func SeqOrder(prev int64, prevSHA string, seq int64, sha string) SeqKind {
	switch {
	case seq < prev:
		return SeqStale
	case seq > prev:
		return SeqApply
	case sha == prevSHA:
		return SeqUnchanged
	}
	return SeqConflict
}

// DeviceSessionState 는 기기 세션 관측 행 하나다(device_session). LaunchRel · Attended 는 nil 이 NULL 이다.
type DeviceSessionState struct {
	Reg         string
	LaunchRel   *string
	Attended    *bool
	ObsGen, Obs int64
	ObservedAt  time.Time
}

// ObsRewound 는 같은 세대의 관측 번호가 되감겼는가다(⑤ 적용 전 검사 - 참이면 400 bad_sessions, 쓰기 0). 순수 함수다.
func ObsRewound(prev *DeviceSessionState, o model.DeviceSessionObs, gen int64) bool {
	return prev != nil && prev.ObsGen == gen && o.Obs < prev.Obs
}

// CheckObsRewind 는 세션 목록 적용(⑤) 전의 되감김 검사다: 기기의 지금 관측 행 have(세션 id → 행)에 대해 세대 gen 의 목록 obs 가운데 관측
// 번호가 되감긴 세션을 모두 짚는 400 bad_sessions 다(없으면 nil). 순수 함수다.
func CheckObsRewind(have map[string]DeviceSessionState, obs []model.DeviceSessionObs, gen int64) *DeviceRefusal {
	var ids []string
	for _, o := range obs {
		if prev, ok := have[o.ID]; ok && ObsRewound(&prev, o, gen) {
			ids = append(ids, o.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return BadSessionsRefusal("obs 가 같은 세대의 앞 관측보다 작다(되감김)", ids)
}

// ObserveSession 은 세션 목록 적용(⑤)의 세션 하나다: 지금 행 prev(없으면 nil)에 관측 o 를 세대 gen · 서버 시각 now 로 얹은 다음 행과,
// 관측 열쇠가 올랐는가다. 순수 함수다(되감김은 ObsRewound 가 먼저 거른다).
//   - 관측: 새 행 ∨ obs_gen ≠ gen ∨ obs > 행.obs → (gen, obs) 와 observed_at = now(관측 오름). 같은 열쇠는 그대로(캐시 재전송 - 생존을
//     못 늘린다).
//   - 관측 칸: 새 행 ∨ reg 바뀜 → launch_rel · attended 를 요청 값으로 통째(생략 · null → NULL). 같은 reg → 생략은 있던 값, null 은 NULL,
//     값은 값.
func ObserveSession(prev *DeviceSessionState, o model.DeviceSessionObs, gen int64, now time.Time) (DeviceSessionState, bool) {
	next := DeviceSessionState{Reg: o.Reg, LaunchRel: o.LaunchRel.Ptr(), Attended: o.Attended.Ptr(), ObsGen: gen, Obs: o.Obs, ObservedAt: now}
	if prev == nil {
		return next, true
	}
	if prev.Reg == o.Reg {
		if !o.LaunchRel.Set {
			next.LaunchRel = prev.LaunchRel
		}
		if !o.Attended.Set {
			next.Attended = prev.Attended
		}
	}
	if prev.ObsGen == gen && o.Obs <= prev.Obs {
		next.ObsGen, next.Obs, next.ObservedAt = prev.ObsGen, prev.Obs, prev.ObservedAt
		return next, false
	}
	return next, true
}

// SessionsPutDigest 는 세션 목록 PUT 본문의 지문이다(sha256 16진수). 받은 바이트가 아니라 해석한 요청을 다시 지은 JSON 으로 잰다 - 같은
// 요청이면 공백 · 칸 순서와 무관하게 같은 지문이다. 순수 함수다.
func SessionsPutDigest(req model.DeviceSessionsPut) string {
	b, err := json.Marshal(req)
	if err != nil { // 이 꼴의 칸(글 · 수 · 세 갈래 칸)은 실패하지 않는다 - 실패하면 어느 지문과도 안 맞게 둔다
		return "!" + err.Error()
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// AgentIDOK 는 fd agent 의 상태 폴더 id(agent) · 실행 id(run) 꼴(32자리 소문자 16진수)인가다. 순수 함수다.
func AgentIDOK(s string) bool { return hex32.MatchString(s) }

var (
	hex32     = regexp.MustCompile(`^[0-9a-f]{32}$`)
	hex16     = regexp.MustCompile(`^[0-9a-f]{16}$`)
	sessionID = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z_.-]{0,127}$`)
)

// CheckSessionsPut 은 세션 목록 PUT 의 꼴(①)이다. 순수 함수다 - 서비스가 쓰기 Tx 앞에서, store 가 Tx 안에서 같은 함수를 부른다. 목록 전체의
// 꼴은 위에서부터 첫 거절에서 멈춘다: agent · run 32 hex, gen ≥ 0, gen = 0 이면 prev_gen ≥ 0 필수 · gen > 0 이면 prev_gen 없음, seq ≥ 1,
// sessions 있음(빈 목록은 `[]`) → 넘치면 too_many_sessions(부분 갈음 없음). 그다음 세션마다 id 꼴 · 겹침 · reg 16 hex · obs ≥ 1 · launch_rel
// 정규형을 끝까지 보고 틀린 세션을 모두 짚는다(BadSessionsRefusal). 거절은 bad_sessions · too_many_sessions 다. nil 이면 지난다.
func CheckSessionsPut(req model.DeviceSessionsPut) *DeviceRefusal {
	bad := func(why string) *DeviceRefusal {
		return &DeviceRefusal{Code: model.CodeBadSessions, Reason: "세션 목록의 꼴이 틀렸다: " + why}
	}
	switch {
	case !hex32.MatchString(req.Agent):
		return bad("agent 는 32자리 소문자 16진수다")
	case !hex32.MatchString(req.Run):
		return bad("run 은 32자리 소문자 16진수다")
	case req.Gen < 0:
		return bad("gen 은 0 이상이다")
	case req.Gen == 0 && (req.PrevGen == nil || *req.PrevGen < 0):
		return bad("차지(gen 0)는 prev_gen(0 이상)을 싣는다")
	case req.Gen > 0 && req.PrevGen != nil:
		return bad("gen 이 0 보다 크면 prev_gen 을 싣지 않는다")
	case req.Seq < 1:
		return bad("seq 는 1 이상이다")
	case req.Sessions == nil:
		return bad("sessions 칸이 없다(세션이 없으면 빈 목록 [])")
	case len(req.Sessions) > model.DeviceSessionsMax:
		return &DeviceRefusal{Code: model.CodeTooManySessions,
			Reason: fmt.Sprintf("세션이 %d 개다 - 한 번에 %d 개까지 싣는다(아무것도 안 바꿨다)", len(req.Sessions), model.DeviceSessionsMax)}
	}
	seen := make(map[string]bool, len(req.Sessions))
	var first string
	var ids []string
	for i, s := range req.Sessions {
		why := sessionObsWhy(s, seen[s.ID])
		seen[s.ID] = true
		if why != "" {
			if first == "" {
				first = fmt.Sprintf("sessions[%d]%s", i, why)
			}
			ids = append(ids, s.ID)
		}
	}
	if len(ids) > 0 {
		return BadSessionsRefusal(first, ids)
	}
	return nil
}

// sessionObsWhy 는 세션 관측 하나의 꼴이 틀린 까닭이다(맞으면 빈 글). dup 은 앞 항목에 같은 id 가 있었나다.
func sessionObsWhy(s model.DeviceSessionObs, dup bool) string {
	switch {
	case !sessionID.MatchString(s.ID):
		return ".id 가 세션 id 꼴이 아니다"
	case dup:
		return ".id 가 앞 항목과 겹친다"
	case !hex16.MatchString(s.Reg):
		return ".reg 는 16자리 소문자 16진수다"
	case s.Obs < 1:
		return ".obs 는 1 이상이다"
	}
	if v := s.LaunchRel.Ptr(); v != nil {
		if _, err := CanonicalLaunchRel(*v); err != nil {
			return ".launch_rel: " + err.Error()
		}
	}
	return ""
}

// ─────────────────────────────────────────────────────────────────────────────
// 시도 결과 보고 - POST /api/v1/notifications/{id}/delivered
// ─────────────────────────────────────────────────────────────────────────────

// reportOutcomes 는 보고가 싣는 끝값이다(expired · skipped 는 서버만 쓴다).
var reportOutcomes = []string{model.OutcomeDelivered, model.OutcomeUnknown, model.OutcomeFailed}

// CheckAttemptReport 는 시도 결과 보고의 꼴이다. 순수 함수다 - 쓰기 Tx 앞에서 거른다. agent 32 hex · gen ≥ 1 · 항목 1~16 개를 보고, 항목
// 차례로 id · gen · lease ≥ 1, 논리 키(created_at 이 정확히 model.StampLayout · round ≥ 1 · session 있음)와 끝값(delivered · unknown ·
// failed)이 틀리면 bad_report, 까닭이 그 끝값의 목록 밖이면 bad_why, 앞 항목과 id 가 겹치면 dup_attempt 다. nil 이면 지난다.
func CheckAttemptReport(rep model.AttemptReport) *DeviceRefusal {
	bad := func(why string) *DeviceRefusal {
		return &DeviceRefusal{Code: model.CodeBadReport, Reason: "시도 결과 보고의 꼴이 틀렸다: " + why}
	}
	switch {
	case !hex32.MatchString(rep.Agent):
		return bad("agent 는 32자리 소문자 16진수다")
	case rep.Gen < 1:
		return bad("gen 은 1 이상이다")
	case len(rep.Attempts) == 0:
		return bad("attempts 가 비었다")
	case len(rep.Attempts) > model.AttemptReportMax:
		return bad(fmt.Sprintf("attempts 가 %d 개다 - 한 번에 %d 개까지", len(rep.Attempts), model.AttemptReportMax))
	}
	seen := make(map[int64]bool, len(rep.Attempts))
	for i, a := range rep.Attempts {
		at := fmt.Sprintf("attempts[%d]", i)
		switch {
		case a.ID < 1 || a.Gen < 1 || a.Lease < 1:
			return bad(at + " 의 id · gen · lease 는 1 이상이다")
		case !stampExact(a.CreatedAt) || a.Round < 1 || a.Session == "":
			return bad(at + " 의 논리 키(created_at · round · session)는 GET attempts 가 준 값 그대로다(created_at 은 " + model.StampLayout + " 꼴)")
		case !slices.Contains(reportOutcomes, a.Outcome):
			return bad(at + ".outcome 은 delivered · unknown · failed 하나다")
		case !RingWhy(a.Outcome, a.Why):
			return &DeviceRefusal{Code: model.CodeBadWhy, Reason: fmt.Sprintf("%s.why 가 끝값 %s 의 까닭 목록 밖이다", at, a.Outcome)}
		case seen[a.ID]:
			return &DeviceRefusal{Code: model.CodeDupAttempt, Reason: fmt.Sprintf("%s.id 가 앞 항목과 겹친다", at)}
		}
		seen[a.ID] = true
	}
	return nil
}

// stampExact 는 s 가 원장 시각 표기(model.StampLayout - UTC · 마이크로초 6자리 고정) 그대로인가다. 읽은 시각을 다시 찍어 같은 글이어야
// 한다 - 고정 자리 레이아웃도 시(15)는 한 자리를 받으므로 읽기만으로는 꼴을 못 박는다.
func stampExact(s string) bool {
	t, err := time.Parse(model.StampLayout, s)
	return err == nil && t.Format(model.StampLayout) == s
}

// ReportedAttempt 는 보고 항목 하나가 가리킨 시도의 원장 사실이다. Found 가 거짓이면 그 id 의 행이 없다.
type ReportedAttempt struct {
	Found        bool
	Notification int64
	Account      string
	Machine      string
}

// ReportHolder 는 보고 요청이 댄 점유(Agent · Gen)와 토큰 기기의 지금 점유 행(Row - 없으면 nil)이다.
type ReportHolder struct {
	Agent string
	Gen   int64
	Row   *DeviceReportRow
}

// ReportAuthz 는 보고 항목 하나의 인가 판정이다.
type ReportAuthz int

const (
	ReportAllowed    ReportAuthz = iota + 1
	ReportNotFound               // 404 not_found(id 없음) - 남의 계정 · 다른 알림 · 없는 시도를 가르지 않는다
	ReportForbidden              // 403 attempt_forbidden - 내 계정 시도인데 다른 기기의 것이다
	ReportSuperseded             // 409 agent_superseded - 요청 (agent, gen) 이 토큰 기기의 지금 점유가 아니다
)

// CanReportAttempt 는 주체 p 가 경로 알림 notification 의 시도 a 를 요청 점유 h 로 보고해도 되는가다. 순수 함수다. 순서가 판정이다:
// ① 계정 - 계정 기기 토큰이고 그 시도가 있고 경로 알림 · 내 계정의 것 ② 기기 - 시도의 기기가 토큰 기기 ③ 점유 - 요청 (agent, gen) 이
// 토큰 기기의 지금 점유. 앞 단계가 거절하면 뒤를 안 본다.
func CanReportAttempt(p auth.Principal, notification int64, a ReportedAttempt, h ReportHolder) ReportAuthz {
	if p.Kind != auth.KindDevice || p.AccountID == "" || !a.Found || a.Notification != notification || a.Account != p.AccountID {
		return ReportNotFound
	}
	if p.MachineID == "" || a.Machine != p.MachineID {
		return ReportForbidden
	}
	if h.Row == nil || h.Row.Agent != h.Agent || h.Row.Gen != h.Gen {
		return ReportSuperseded
	}
	return ReportAllowed
}

// AttemptKey 는 시도의 논리 키다: 알림이 난 때(model.StampLayout 글 그대로) · 회차 · 세션. 시도 · 알림 번호와 세대 · 임대는 덤프 복원
// 뒤 다시 쓰일 수 있지만 이 셋은 다른 시도와 겹치지 않는다 - 기기는 GET attempts 가 준 값을 보고에 그대로 되싣는다.
type AttemptKey struct {
	CreatedAt string
	Round     int
	Session   string
}

// AttemptLease 는 시도 행의 지금 임대 · 논리 키와 끝값 · 까닭이다(Outcome 빈 글 = planned).
type AttemptLease struct {
	HolderGen, Lease int64
	Key              AttemptKey
	Outcome          string
	Why              string
}

// Transition 은 보고 항목 하나의 결과다.
type Transition int

const (
	TransitionSettled   Transition = iota + 1 // 이번에 끝값을 적는다
	TransitionUnchanged                       // 같은 임대 · 같은 끝값이 이미 있다(쓰기 0)
	TransitionStale                           // 임대(gen, lease) 또는 논리 키가 지금 행과 다르다(쓰기 0)
	TransitionConflict                        // 같은 임대에 다른 끝값이 이미 있다 - 409 attempt_settled(묶음 전부 0행)
)

// Result 는 응답의 result 글이다(Conflict 는 응답 항목이 없다 - 빈 글).
func (t Transition) Result() string {
	switch t {
	case TransitionSettled:
		return model.ReportSettled
	case TransitionUnchanged:
		return model.ReportUnchanged
	case TransitionStale:
		return model.ReportStale
	}
	return ""
}

// AttemptTransition 은 지금 행 cur 에 보고 항목 item 이 무엇인가다. 순수 함수다.
//   - 항목 (gen, lease) ≠ 행 (holder_gen, lease) → Stale(옛 세대 · 옛 임대는 새 임대를 못 바꾼다).
//   - 항목 논리 키(created_at · round · session) ≠ 행의 것 → Stale(같은 번호 · 같은 임대라도 다른 시도다 - 덤프 복원 뒤 다시 쓰인 번호에
//     옛 결과가 와도 새 행을 닫지 않는다). 끝값을 보기 전이다 - 다른 시도의 끝값은 상충이 아니다.
//   - expired · reassigned → Stale(넘기기가 다른 대화로 옮긴 임대다 - 옛 대화가 그 답을 받았다는 늦은 보고를 받지 않는다).
//   - planned · 그 밖의 expired → Settled(기한 · 철회로 끝낸 임대의 늦은 보고도 받는다).
//   - failed · delivered · unknown · skipped → 같은 끝값 Unchanged, 다른 끝값 Conflict.
func AttemptTransition(cur AttemptLease, item model.AttemptReportItem) Transition {
	if item.Gen != cur.HolderGen || item.Lease != cur.Lease || ReportKey(item) != cur.Key {
		return TransitionStale
	}
	switch cur.Outcome {
	case model.OutcomeExpired:
		if cur.Why == model.WhyReassigned {
			return TransitionStale
		}
		return TransitionSettled
	case "":
		return TransitionSettled
	case item.Outcome:
		return TransitionUnchanged
	}
	return TransitionConflict
}

// ReportKey 는 보고 항목이 실은 논리 키다.
func ReportKey(item model.AttemptReportItem) AttemptKey {
	return AttemptKey{CreatedAt: item.CreatedAt, Round: item.Round, Session: item.Session}
}

// ReportedRow 는 보고 항목 하나가 가리킨 시도의 원장 사실과 임대 · 논리 키다.
type ReportedRow struct {
	ReportedAttempt
	Lease AttemptLease
}

// ReportInput 은 시도 결과 보고 하나의 판정 재료다(쓰기 Tx 안에서 다시 읽은 값).
//   - Notification: 경로의 알림. TargetMine: (그 알림, 주체 계정)의 대상 행이 있다.
//   - Rows: 보고 항목 id → 원장 행(없는 id 는 빠진다). Holder: 토큰 기기의 지금 점유 행(없으면 nil).
type ReportInput struct {
	Principal    auth.Principal
	Notification int64
	TargetMine   bool
	Report       model.AttemptReport
	Rows         map[int64]ReportedRow
	Holder       *DeviceReportRow
}

// ReportVerdict 는 보고 하나의 판정이다. NotFound 나 Refusal 이면 쓰기 0 이다. 아니면 Results 가 항목 차례의 결과이고 Settle 이 끝값을
// 적을 항목이다.
type ReportVerdict struct {
	NotFound bool
	Refusal  *DeviceRefusal
	Results  []model.AttemptReportResult
	Settle   []model.AttemptReportItem
}

// JudgeReport 는 묶음 전체를 쓰기 전에 잰다. 순수 함수다. 단계마다 묶음 전체를 보고 다음 단계로 간다: 경로 알림이 내 계정 대상이 아님 ·
// 어느 항목이든 ① 거절 → 404 / ② 거절 → 403 attempt_forbidden{거절된 항목 id} / ③ 거절 → 409 agent_superseded / 항목마다 전이 - 상충이
// 하나라도면 409 attempt_settled{상충 항목 id}. 403 · 409 본문의 id 는 ① 을 지난 자기 계정 시도뿐이다(오라클 아님).
func JudgeReport(in ReportInput) ReportVerdict {
	if !in.TargetMine {
		return ReportVerdict{NotFound: true}
	}
	holder := ReportHolder{Agent: in.Report.Agent, Gen: in.Report.Gen, Row: in.Holder}
	authz := make([]ReportAuthz, len(in.Report.Attempts))
	for i, a := range in.Report.Attempts {
		authz[i] = CanReportAttempt(in.Principal, in.Notification, in.Rows[a.ID].ReportedAttempt, holder)
		if authz[i] == ReportNotFound {
			return ReportVerdict{NotFound: true}
		}
	}
	var forbidden []int64
	superseded := false
	for i, a := range in.Report.Attempts {
		switch authz[i] {
		case ReportForbidden:
			forbidden = append(forbidden, a.ID)
		case ReportSuperseded:
			superseded = true
		}
	}
	if len(forbidden) > 0 {
		return ReportVerdict{Refusal: &DeviceRefusal{Code: model.CodeAttemptForbidden, Current: model.AttemptsDetail{Attempts: forbidden},
			Reason: fmt.Sprintf("시도 %d 개가 이 기기의 것이 아니다 - 보고는 그 시도를 받은 기기만 한다", len(forbidden))}}
	}
	if superseded {
		return ReportVerdict{Refusal: SupersededRefusal()}
	}
	var out ReportVerdict
	var conflict []int64
	for _, a := range in.Report.Attempts {
		tr := AttemptTransition(in.Rows[a.ID].Lease, a)
		switch tr {
		case TransitionConflict:
			conflict = append(conflict, a.ID)
		case TransitionSettled:
			out.Settle = append(out.Settle, a)
		}
		out.Results = append(out.Results, model.AttemptReportResult{ID: a.ID, Result: tr.Result()})
	}
	if len(conflict) > 0 {
		return ReportVerdict{Refusal: &DeviceRefusal{Code: model.CodeAttemptSettled, Current: model.AttemptsDetail{Attempts: conflict},
			Reason: fmt.Sprintf("시도 %d 개는 같은 임대에 다른 끝값이 이미 적혔다 - 아무것도 안 바꿨다", len(conflict))}}
	}
	return out
}
