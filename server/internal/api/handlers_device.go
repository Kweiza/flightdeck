package api

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 로그인 표면 - 기기 코드 흐름(`fd login`)과 `fd whoami` · 기기 목록(설계 「REST `/api/v1/` — 정본」 · 계정 단계).
//
// ★ 코드 내기 · 토큰 교환은 **자격증명 이전**이다(JudgePreSessionPath): 아직 토큰이 없는 기기가 부른다. 그래서 게이트 · 멱등 표를
// 안 탄다. 교환 응답은 기기 토큰 원값을 싣는 비밀이라 멱등 표에 들어가면 원장에 평문으로 산다 - 그 경로가 멱등 밖인 이유가 둘이다.
// 승인은 사람이 화면에서 한다(관리자 · 가입 화면 단계). 이 파일은 그 승인이 부르는 원장 술어(store.ApproveDeviceCode)를 안 판다.
//
// ★ 응답 · 오류 · 로그에 폴링 코드 · 기기 토큰 원값을 안 싣는다. 액세스 로그는 경로만 적고 본문을 안 본다.

// DeviceCodePath · DeviceTokenPath 는 기기 코드 흐름의 두 경로다 - 게이트 앞(JudgePreSessionPath)과 라우트가 같은 상수를 본다.
const (
	DeviceCodePath  = "/api/v1/device/code"
	DeviceTokenPath = "/api/v1/device/token"
	// DeviceVerifyPath 는 사람이 user_code 를 치는 화면이다(관리자 · 가입 화면 단계가 그린다). 응답이 이 경로를 알린다.
	DeviceVerifyPath = "/device"
)

// DeviceCodeResponse 는 코드 내기 응답이다. DeviceCode 는 CLI 만 쥐는 폴링 비밀이고 여기 한 번 보인다.
type DeviceCodeResponse struct {
	DeviceCode      string    `json:"device_code"`
	UserCode        string    `json:"user_code"`
	VerificationURI string    `json:"verification_uri"`
	ExpiresAt       time.Time `json:"expires_at"`
	IntervalSeconds int       `json:"interval_seconds"`
	// InviteBound 는 요청의 invite(초대 링크 토큰)로 이 코드를 그 초대에 묶었다는 것이다 - 가입 화면이 이 기기를 「함께 승인할 기기」로
	// 보인다. 칸이 없으면(옛 판 서버) 초대를 모른다는 뜻이다(fd login --invite 가 그것으로 가른다).
	InviteBound bool `json:"invite_bound,omitempty"`
	// ★ machine_hint 를 걷었는지 · 그 까닭은 싣지 않는다(자격증명 이전 응답이다 - store.DeviceCodeGrant.HintDropped). 싣으면 아무 기기
	// id 나 적어 그 행이 철회됐는지 · 토큰이 달렸는지를 묻는 길이 된다. 까닭은 인증된 승인 화면이 본다(store.PreviewDeviceCode).
}

// handleDeviceCode 는 기기 코드 하나를 낸다(POST /api/v1/device/code, 자격증명 없음).
func (s *server) handleDeviceCode(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		s.writeError(w, r, noLedger)
		return
	}
	// ★ 원장 Tx 를 열기 전에 요청자별 발급 한도와 전역 발급 속도를 잰다(device_limit.go).
	ip := requesterKey(r, s.opt.TLS)
	if !s.deviceIssue.allow(ip) {
		s.met.incRateLimited()
		s.writeError(w, r, Classified{Status: http.StatusTooManyRequests, Code: "device_code_rate_limited",
			Message: "이 주소에서 기기 코드를 너무 자주 냈다", Guidance: "1분쯤 뒤에 fd login 을 다시 해라."})
		return
	}
	if !s.deviceIssueGlobal.allow("") {
		s.met.incRateLimited()
		s.writeError(w, r, Classified{Status: http.StatusTooManyRequests, Code: "device_code_busy",
			Message: "이 서버가 지금 기기 코드를 너무 많이 내고 있다", Guidance: "잠시 뒤에 fd login 을 다시 해라."})
		return
	}
	var req struct {
		Name        string `json:"name" nul:"text"`
		MachineHint string `json:"machine_hint"`
		Proof       string `json:"proof"`
		// Invite 는 초대 링크의 토큰이다(fd login --invite). 틀린 · 끝난 초대는 404 invite_refused 하나다(store.ErrInviteRefused).
		Invite string `json:"invite"`
	}
	if !s.decode(w, r, &req) {
		return
	}
	g, err := s.st.CreateDeviceCode(r.Context(), store.DeviceCodeRequest{
		Name: req.Name, MachineHint: req.MachineHint, Proof: req.Proof, IP: ip, Invite: strings.TrimSpace(req.Invite),
	}, s.now)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, r, http.StatusCreated, DeviceCodeResponse{
		DeviceCode: g.DeviceCode, UserCode: g.UserCode, VerificationURI: DeviceVerifyPath,
		ExpiresAt: g.ExpiresAt, IntervalSeconds: int(g.Interval / time.Second), InviteBound: g.InviteBound,
	})
}

// DeviceTokenResponse 는 교환 응답이다. Token 은 기기 토큰 원값이고 여기 한 번 보인다.
type DeviceTokenResponse struct {
	Token     string `json:"token"`
	MachineID string `json:"machine_id"`
	AccountID string `json:"account_id"`
	Login     string `json:"login"`
	Name      string `json:"name"`
	// HintUsed 는 기기 id 가 그 머신의 machine-id 와 같은가다. 참이면 로그인 전에 그 머신이 연 세션이 그대로 이어진다.
	HintUsed bool `json:"hint_used"`
	// HintReason 은 그 판정의 까닭이다(CLI 가 machine-id 와 다르면 그대로 보인다).
	HintReason string `json:"hint_reason"`
}

// handleDeviceToken 은 승인된 기기 코드를 기기 토큰으로 한 번 바꾼다(POST /api/v1/device/token, 자격증명 없음). 승인 전이면 409
// authorization_pending 이다 - CLI 가 간격을 두고 다시 묻는다.
func (s *server) handleDeviceToken(w http.ResponseWriter, r *http.Request) {
	if s.st == nil {
		s.writeError(w, r, noLedger)
		return
	}
	// ★ 본문을 읽기 전에 요청자 · 서버 전체 폴링 예산을 잰다(device_limit.go). 코드마다의 간격만으로는 서로 다른 미등록 코드를 쏟는
	//   쪽이 요청마다 원장 조회를 돌린다.
	if !s.devicePollBudget.allow(requesterKey(r, s.opt.TLS)) {
		s.slowDown(w, r)
		return
	}
	var req struct {
		DeviceCode string `json:"device_code"`
		Origin     string `json:"origin"`
		Proof      string `json:"proof"`
	}
	if !s.decode(w, r, &req) {
		return
	}
	// ★ 원장 Tx 를 열기 전에 코드마다 폴링 간격을 잰다(device_limit.go). 키는 코드의 해시다 - 원값을 메모리 표에도 안 둔다.
	if !s.devicePoll.allow(auth.Hash(req.DeviceCode), s.now()) {
		s.slowDown(w, r)
		return
	}
	g, err := s.st.ExchangeDeviceCode(r.Context(), req.DeviceCode, req.Origin, req.Proof, s.now)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, r, http.StatusOK, DeviceTokenResponse{
		Token: g.Token, MachineID: g.MachineID, AccountID: g.AccountID, Login: g.Login, Name: g.Name, HintUsed: g.HintUsed,
		HintReason: g.HintReason,
	})
}

// slowDown 은 교환 폴링의 거절이다(RFC 8628 slow_down). 예산 · 간격 어느 쪽에 걸려도 같은 한 응답이다 - CLI 는 간격을 늘려 다시
// 묻는다(거절로 끝내지 않는다).
func (s *server) slowDown(w http.ResponseWriter, r *http.Request) {
	s.met.incRateLimited()
	s.writeError(w, r, Classified{Status: http.StatusTooManyRequests, Code: "slow_down",
		Message: "교환을 너무 자주 물었다", Guidance: "간격을 늘려 다시 물어라(RFC 8628 slow_down)."})
}

// WhoAmI 는 `GET /api/v1/whoami` 응답이다. 계정이 없는 주체(전환 단계의 공용 토큰 · 무인증)는 Kind 만 채운다.
type WhoAmI struct {
	Kind        string `json:"kind"`
	AccountID   string `json:"account_id,omitempty"`
	Login       string `json:"login,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	Role        string `json:"role,omitempty"`
	MachineID   string `json:"machine_id,omitempty"`
	MachineName string `json:"machine_name,omitempty"`
	// Board 는 이 요청의 Host 로 지은 화면 탑재 이름(`fd-<포트>-<꼬리>`)이다 - 보드 주소는 <서버 주소>/<Board>/ 다. 탑재 이름은 자격증명 없는
	// 요청자에게 알리지 않으므로(mount.go) 사람은 이 인증된 길(`fd whoami`)로 보드 주소를 얻는다. Host 가 브라우저와 다른 길(프록시 안쪽
	// 주소)이면 포트 자리가 다를 수 있다 - 그때는 브라우저 쪽 주소의 포트로 바꿔 읽는다(꼬리는 같다).
	Board string `json:"board,omitempty"`
}

// handleWhoAmI 는 이 요청의 주체가 누구인가다(GET /api/v1/whoami).
func (s *server) handleWhoAmI(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	out := WhoAmI{Kind: string(p.Kind), Role: p.Role}
	if p.AccountID != "" {
		if s.st == nil {
			s.writeError(w, r, noLedger)
			return
		}
		id, err := s.st.WhoAmI(r.Context(), p.AccountID, p.MachineID)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		out = WhoAmI{Kind: string(p.Kind), AccountID: id.AccountID, Login: id.Login, DisplayName: id.DisplayName, Role: id.Role,
			MachineID: id.MachineID, MachineName: id.MachineName}
	}
	out.Board = s.mountFor(r)
	s.writeJSON(w, r, http.StatusOK, out)
}

// DeviceView 는 기기 목록의 한 행이다. 토큰은 앞 8글자(token_prefix)뿐이다.
type DeviceView struct {
	ID          string     `json:"id"`
	AccountID   string     `json:"account_id,omitempty"`
	Name        string     `json:"name"`
	TokenPrefix string     `json:"token_prefix,omitempty"`
	TokenOrigin string     `json:"token_origin,omitempty"`
	HasToken    bool       `json:"has_token"`
	IssuedAt    *time.Time `json:"issued_at,omitempty"`
	LastSeen    *time.Time `json:"last_seen,omitempty"`
	RevokedAt   *time.Time `json:"revoked_at,omitempty"`
}

// JudgeDeviceListScope 는 이 주체가 볼 기기 목록의 계정이다. 순수 함수다. 관리자는 전부(빈 글), 계정은 자기 기기만. 계정이 없는
// 주체(관리자가 아닌 것)는 볼 것이 없다(ok 거짓).
func JudgeDeviceListScope(p auth.Principal) (account string, ok bool) {
	switch {
	case p.Admin():
		return "", true
	case p.AccountID != "":
		return p.AccountID, true
	}
	return "", false
}

// handleListDevices 는 기기 목록이다(GET /api/v1/devices).
func (s *server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	account, ok := JudgeDeviceListScope(principal(r))
	if !ok {
		s.writeError(w, r, forbidden("devices_forbidden", "계정이 없는 주체는 기기 목록을 볼 수 없다", "fd login 으로 기기 토큰을 받아라."))
		return
	}
	if s.st == nil {
		s.writeError(w, r, noLedger)
		return
	}
	ds, err := s.st.ListDevices(r.Context(), account)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := make([]DeviceView, 0, len(ds))
	for _, d := range ds {
		out = append(out, DeviceView{ID: d.ID, AccountID: d.AccountID, Name: d.Name, TokenPrefix: d.TokenPrefix,
			TokenOrigin: d.TokenOrigin, HasToken: d.HasToken,
			IssuedAt: timePtr(d.IssuedAt), LastSeen: timePtr(d.LastSeen), RevokedAt: timePtr(d.RevokedAt)})
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"devices": out})
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// ─────────────────────────────────────────────────────────────────────────────
// 기기 API - fd agent 가 원장 초인종을 맡는 세 표면(service 의 devices.go)
// ─────────────────────────────────────────────────────────────────────────────
//
//   - PUT  /api/v1/devices/self/sessions: 세션 목록 {agent, run, gen, prev_gen?, seq, sessions:[{id, reg, obs, launch_rel?, attended?}]}
//     → 200 {gen, accepted, unknown, alive_s, stale, unchanged}.
//   - GET  /api/v1/devices/self/attempts?agent&gen&after&limit: 이 기기가 지금 울릴 시도 → 200 {attempts, more}.
//   - POST /api/v1/notifications/{id}/delivered: 시도 결과 보고 {agent, gen, attempts:[{id, gen, lease, outcome, why}]} → 200 {results}.
//
// ★ 셋 다 계정 기기 토큰만이다 - 알림 표면과 같은 인가가 멱등 · 본문 · 질의 앞에서 먼저 건다(withNotifyGate · NotifySurface). 기기는
// 경로 · 본문이 아니라 토큰에서만 읽는다(경로의 self). 응답에 소켓 · 모드 칸은 없다.
// ★ 미들웨어 멱등 표는 이 쓰기 둘의 응답을 남기지 않는다(replayDeviceAPI) - 같은 키의 재시도도 처음부터 다시 지나 지금 자격 · 소유권 ·
// 점유를 다시 잰 뒤 업무 멱등(unchanged)에 닿는다.

// 기기 API 의 재생 규칙이 맞대는 라우트 패턴이다(routes 의 등록 글자와 같아야 한다 - TestReplayRuleNamesRegisteredRoutes).
const (
	deviceSessionsPattern = "PUT /api/v1/devices/self/sessions"
	attemptReportPattern  = "POST /api/v1/notifications/{id}/delivered"
)

// handlePutDeviceSessions 는 세션 목록 PUT 이다.
func (s *server) handlePutDeviceSessions(w http.ResponseWriter, r *http.Request) {
	if !s.requireNotifications(w, r) {
		return
	}
	var req model.DeviceSessionsPut
	if !s.decode(w, r, &req) {
		return
	}
	out, err := s.svc.PutDeviceSessions(r.Context(), req)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// handleDeviceAttempts 는 이 기기의 미완료 시도 한 쪽이다. 질의는 엄격히 읽는다 - 깨진 쌍 · 같은 인자 둘 · 정수 아님은 400 bad_query 다
// (r.URL.Query() 는 깨진 쌍을 말없이 버려 깨진 after 가 첫 쪽으로 바뀐다).
func (s *server) handleDeviceAttempts(w http.ResponseWriter, r *http.Request) {
	if !s.requireNotifications(w, r) {
		return
	}
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.fail(w, r, &service.DeviceQueryError{Reason: "질의 문자열을 해석할 수 없다(깨진 퍼센트 인코딩 · ';' 등)"})
		return
	}
	for _, k := range []string{"agent", "gen", "after", "limit"} {
		if len(q[k]) > 1 {
			s.fail(w, r, &service.DeviceQueryError{Reason: "질의 인자 " + k + " 가 둘 이상이다"})
			return
		}
	}
	ask := service.DeviceAttemptsAsk{Agent: q.Get("agent")}
	var limit int64
	for _, f := range []struct {
		name string
		dst  *int64
	}{{"gen", &ask.Gen}, {"after", &ask.After}, {"limit", &limit}} {
		if raw := q.Get(f.name); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				s.fail(w, r, &service.DeviceQueryError{Reason: "질의 인자 " + f.name + " 가 정수가 아니다"})
				return
			}
			*f.dst = v
		}
	}
	ask.Limit = int(min(max(limit, -1), int64(model.AttemptsPageMax)+1)) // 범위 판정은 서비스가 한다(넘친 값을 접지 않고 거절)
	out, err := s.svc.DeviceAttempts(r.Context(), ask)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// handleReportAttempts 는 시도 결과 보고다. 경로의 번호가 정수가 아니면 없는 알림과 같은 404 다.
func (s *server) handleReportAttempts(w http.ResponseWriter, r *http.Request) {
	if !s.requireNotifications(w, r) {
		return
	}
	id, ok := s.notificationID(w, r)
	if !ok {
		return
	}
	var rep model.AttemptReport
	if !s.decode(w, r, &rep) {
		return
	}
	out, err := s.svc.ReportAttempts(r.Context(), id, rep)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, out)
}
