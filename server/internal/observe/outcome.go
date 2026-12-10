package observe

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
)

// 응답 분류. 능력 · 이번 적재 결과 · want 유효성 · 물러섬을 **따로** 적는다 - 한 판정으로 접으면 복구와 내림을 잘못 읽는다(예: 503
// 판 다름은 능력이 아니다, want_unknown 은 stale · unchanged 와도 같이 온다, 프록시의 404 는 옛 서버의 증거가 아니다).

// Outcome 의 갈래.
const (
	OutLoaded       = "loaded"        // 200 - Load 를 본다
	OutBug          = "bug"           // 400 꼴 거절 · 413 - 기기 쪽 결함, 물러섬 없음
	OutOldServer    = "old_server"    // 머리 없는 400 idempotency_key_required - 옛 서버(능력 음성 15분)
	OutNoProject    = "no_project"    // 머리 있는 404 not_found - 이 프로젝트 10분
	OutUnknownPlace = "unknown_place" // 머리 없는 404 · 405 · 그 밖 - 불명 5분(옛 서버로 확정하지 않는다)
	OutCredRefused  = "cred_refused"  // 401 · 403 - 자격 물러섬
	OutSeqReused    = "seq_reused"    // 409 - 다음 seq 가 더 크다
	OutBackoff      = "backoff"       // 429 · 503 - Retry-After
	OutServerError  = "server_error"  // 500 · 그 밖 5xx - 30초
	OutUnreachable  = "unreachable"   // 닿지 못했다
	OutResultLost   = "result_unknown"
)

// 적재 결과.
const (
	LoadAccepted  = "accepted"
	LoadUnchanged = "unchanged"
	LoadStale     = "stale"
)

// Outcome 은 응답 하나의 분류다.
type Outcome struct {
	Kind        string
	Load        string
	Status      int
	Code        string // 허용 목록 안의 서버 코드만(본문 원문 · message 는 싣지 않는다)
	WantUnknown bool
	Result      *model.ObservationResult
	RetryAfter  time.Duration
}

// 물러섬 길이.
const (
	capPositiveTTL  = time.Hour
	capNegativeTTL  = 15 * time.Minute
	unknownBackoff  = 5 * time.Minute
	noProjectFor    = 10 * time.Minute
	serverErrorBack = 30 * time.Second
	credFirst       = time.Minute
	credMax         = 30 * time.Minute
	retryDefault    = 2 * time.Second
	retryMax        = 300 * time.Second
)

// allowedCodes 는 출력 · 상태에 실어도 되는 서버 코드다(상태 숫자마다 한 목록). 목록 밖 코드는 빈 글로 접는다 - 프록시가 되비친
// 임의 글(토큰 포함)을 남기지 않는다.
var allowedCodes = map[int][]string{
	400: {"obs_field_missing", "obs_field_null", "obs_axis_unknown", "obs_bad_field", "obs_path_duplicate", "obs_answer_conflict",
		"obs_answer_shape", "path_not_canonical", "bad_json", "empty_body", "trailing_data", "body_read", "idempotency_key_required"},
	401: {"unauthorized", "actor_gone"},
	403: {"observation_forbidden", "forbidden"},
	404: {"not_found", "project_not_found"},
	405: {"method_not_allowed"},
	408: {"body_timeout"},
	409: {"obs_seq_reused", "obs_path_collision"},
	413: {"body_too_large"},
	429: {"obs_rate_limited", "obs_busy", "rate_limited"},
	500: {"obs_deadlock", "internal"},
	503: {"obs_schema_mismatch", "obs_ledger_busy", "auth_unavailable"},
}

// AllowedCode 는 status 의 허용 목록 안 코드면 그대로, 아니면 빈 글이다.
func AllowedCode(status int, code string) string {
	if slices.Contains(allowedCodes[status], code) {
		return code
	}
	return ""
}

// fdCode 는 제품 꼴 오류 본문({"error":{"code":…}})의 코드다. 제품 꼴이 아니면 ok 거짓.
func fdCode(body []byte) (string, bool) {
	var e struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || e.Error == nil || e.Error.Code == "" {
		return "", false
	}
	return e.Error.Code, true
}

// Classify 는 PUT 결과 하나를 분류한다. 순수 함수다.
func Classify(r Reply) Outcome {
	if r.Err != nil {
		if r.Unreached {
			return Outcome{Kind: OutUnreachable}
		}
		return Outcome{Kind: OutResultLost}
	}
	o := Outcome{Status: r.Status}
	code, fd := fdCode(r.Body)
	o.Code = AllowedCode(r.Status, code)
	marked := r.Header.Get(model.HeaderObservations) != ""
	switch s := r.Status; {
	case s == http.StatusOK:
		res, ok := decodeResult(r.Body)
		if !ok {
			o.Kind = OutResultLost
			return o
		}
		o.Kind, o.Result, o.WantUnknown = OutLoaded, &res, res.WantUnknown
		switch {
		case res.StaleSeq:
			o.Load = LoadStale
		case res.Unchanged:
			o.Load = LoadUnchanged
		case res.Accepted:
			o.Load = LoadAccepted
		default:
			o.Kind = OutResultLost
		}
	case s == http.StatusBadRequest && fd && code == "idempotency_key_required" && !marked:
		o.Kind = OutOldServer
	case s == http.StatusBadRequest || s == http.StatusRequestEntityTooLarge:
		o.Kind = OutBug
	case (s == http.StatusNotFound || s == http.StatusMethodNotAllowed) && marked && fd && strings.Contains(code, "not_found"):
		o.Kind = OutNoProject
	case s == http.StatusUnauthorized || s == http.StatusForbidden:
		o.Kind = OutCredRefused
	case s == http.StatusConflict:
		o.Kind = OutSeqReused
	case s == http.StatusTooManyRequests || s == http.StatusServiceUnavailable:
		o.Kind, o.RetryAfter = OutBackoff, retryAfter(r.Header.Get("Retry-After"))
	case s >= 500:
		o.Kind = OutServerError
	default:
		o.Kind = OutUnknownPlace
	}
	return o
}

// retryAfter 는 Retry-After(정수 초)다. 없음 · 깨짐 → 2초, 상한 300초.
func retryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 0 {
		return retryDefault
	}
	return min(time.Duration(n)*time.Second, retryMax)
}

// Apply 는 분류 o 를 상태에 반영한다. 순수 함수다(값을 받아 값을 낸다). send.lock 안에서 그 잠금 안에서 읽은 상태로만 부른다.
func Apply(sv ServerState, rs RepoState, o Outcome, t Target, now time.Time) (ServerState, RepoState) {
	switch o.Kind {
	case OutLoaded:
		sv.CapKnown, sv.Observations, sv.CapAt = true, true, now
		sv.BackoffUntil, sv.BackoffWhy, sv.Cred = time.Time{}, "", CredBack{}
		sv.Unreachable = time.Time{}
		rs.NoProjectUntil = time.Time{}
		res := o.Result
		rs.NextAfterS = res.NextAfterS
		if !res.WantUnknown && res.Want != nil {
			paths := slices.Clone(res.Want.TreePaths)
			if paths == nil {
				paths = []string{}
			}
			rs.TreePaths = &paths
			anc, files, _ := AllowWant(res.Want.Ancestry, res.Want.Files)
			rs.Want = &StoredWant{Origin: t.Origin, Project: t.Project, CredFP: t.CredFP, At: now, Ancestry: anc, Files: files}
		}
	case OutOldServer:
		sv.CapKnown, sv.Observations, sv.CapAt = true, false, now
	case OutNoProject:
		rs.NoProjectUntil = now.Add(noProjectFor)
	case OutUnknownPlace:
		sv.BackoffUntil, sv.BackoffWhy = now.Add(unknownBackoff), OutUnknownPlace
	case OutCredRefused:
		step := credFirst
		if sv.Cred.CredFP == t.CredFP && sv.Cred.Step > 0 {
			step = min(sv.Cred.Step*2, credMax)
		}
		sv.Cred = CredBack{CredFP: t.CredFP, Until: now.Add(step), Step: step}
	case OutBackoff:
		sv.BackoffUntil, sv.BackoffWhy = now.Add(o.RetryAfter), OutBackoff
	case OutServerError:
		sv.BackoffUntil, sv.BackoffWhy = now.Add(serverErrorBack), OutServerError
	case OutUnreachable:
		sv.Unreachable = now
	}
	return sv, rs
}

// capFresh 는 기억한 능력이 아직 쓸 만한가다(양성 1시간 · 음성 15분).
func capFresh(sv ServerState, now time.Time) bool {
	if !sv.CapKnown || now.Before(sv.CapAt) {
		return false
	}
	ttl := capPositiveTTL
	if !sv.Observations {
		ttl = capNegativeTTL
	}
	return now.Sub(sv.CapAt) < ttl
}

// rememberAnswers 는 답한 조상(ancestor · not-ancestor)을 답 캐시에 넣는다(512 칸, 오래된 것부터 버린다).
func rememberAnswers(rs RepoState, answers []model.ObsAncestryAnswer) RepoState {
	for _, a := range answers {
		if a.Result != model.ObsAncestor && a.Result != model.ObsNotAncestor {
			continue
		}
		k := answeredKey(a.SHA, a.TipSHA)
		if rs.Answered == nil {
			rs.Answered = map[string]string{}
		}
		if _, ok := rs.Answered[k]; !ok {
			rs.AnsweredOrder = append(rs.AnsweredOrder, k)
		}
		rs.Answered[k] = a.Result
	}
	for len(rs.AnsweredOrder) > answeredMax {
		delete(rs.Answered, rs.AnsweredOrder[0])
		rs.AnsweredOrder = rs.AnsweredOrder[1:]
	}
	return rs
}
