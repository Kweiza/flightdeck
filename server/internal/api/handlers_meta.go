package api

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"context"
	"errors"
	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/buildinfo"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 화면·알림·진단 표면.

// AuthStatus 는 /healthz 가 알리는 인증 상태다.
//
// ★ **조용한 무인증은 안 된다.** 토큰이 설정되지 않은 전환 단계 서버는 자격증명 없는 요청을 통과시킨다 - 그 사실이 여기
// 없으면 운영자는 서버가 열려 있다는 것을 알 방법이 없다. 루프백 면제는 없어졌다(두 단계 모두) - 그래서 루프백 설정 · 도달
// 관측 칸도 없다.
type AuthStatus struct {
	TokenSet bool   `json:"token_set"`
	Notice   string `json:"notice"`
}

// HealthzBody 는 /healthz 응답이다.
//
// ★ service.Health 를 그대로 내지 않는 **유일한** 자리다. 그 타입은 db_path 와
// 하류 오류 전문을 들고 있는데 이 표면은 인증 앞에 있다(배너 훅이 토큰 오설정
// 상황에서도 물어야 하므로). 서버의 파일 경로가 무인증으로 새는 것은
// "오류 응답에 내부 이름을 넣지 마라"와 같은 규율이고, 그래서 여기서 걷어낸다.
type HealthzBody struct {
	OK         bool   `json:"ok"`
	APIVersion string `json:"api_version"`
	DBOK       bool   `json:"db_ok"`
	DBError    string `json:"db_error,omitempty"`
	// DBLocaleOK 는 원장 DB 의 로케일이 기동 검사와 같은 관문을 지나는가다(service.Health 의 같은 칸).
	DBLocaleOK    bool      `json:"db_locale_ok"`
	DBLocaleError string    `json:"db_locale_error,omitempty"`
	DiskFreePct   float64   `json:"disk_free_pct"`
	DiskKnown     bool      `json:"disk_known"`
	DiskError     string    `json:"disk_error,omitempty"`
	At            time.Time `json:"at"`
	// AuthMode 는 인증 단계다(FD_AUTH: transition | accounts).
	AuthMode string `json:"auth_mode"`
	// TLS 는 전송 정책이다(FD_TLS: off | files | proxy | plaintext-private).
	TLS  string     `json:"tls"`
	Auth AuthStatus `json:"auth"`
	// Build 는 **응답하는 이 프로세스**의 빌드 좌표다. 파일의 것이 아니다.
	//
	// ★ api_version 으로는 판 나이를 못 나른다 — 그 값은 계약이 깨질 때만 오르므로
	// 판이 수십 커밋 벌어져도 "1" == "1" 이다. 그 구간에서 응답의 축 하나가 조용히
	// 사라지는 것이 실제로 관측됐다(fd-binary-vintage-has-no-signal).
	//
	// 좌표 누출이 아니다 — sha 는 이 저장소를 읽을 수 있는 사람에게만 의미가 있고,
	// db_path 처럼 서버의 파일 배치를 알리지 않는다.
	Build buildinfo.Coord `json:"build"`
	// SelfUpdate 는 이 서버가 자기 판을 따라가고 있는가다.
	SelfUpdate SelfUpdateStatus `json:"self_update"`
	// LedgerBackup 은 매시간 판단 원장 백업이 실제로 돌고 있는가다.
	LedgerBackup LedgerBackupStatus `json:"ledger_backup"`
	// Attachments 는 첨부가 도는가와, 멈췄으면 그 까닭 코드다(attachments_off · attachment_store_* - 수 · 경로는 안 싣는다).
	Attachments service.AttachmentHealth `json:"attachments"`
	// GitReader 는 서버 git 읽기 방식이다(FD_GIT_READER: mount · observed · observed-only - 설계 「마운트 제거」). observed-only 면 서버는
	// 저장소 마운트를 안 읽는다(git 0). 배치의 성질이라 전송 정책(tls)처럼 무인증 응답에 싣는다 - 경로 · 수는 안 싣는다. 옛 서버는 칸이 없다.
	GitReader string `json:"git_reader,omitempty"`
	// CardFields 는 이 서버가 카드 칸(decision · lines)의 전용 경로(/items/card · /amend/card · /finish/card)를 받는가다. 판 능력 표지일 뿐이다 -
	// 클라이언트는 쓰기를 전용 경로로 보내 확인과 쓰기를 한 요청으로 합친다(옛 서버는 404 no_route = 쓰기 0). 이 칸은 안내 문구의 근거다.
	CardFields bool `json:"card_fields"`
	// HumanAct 는 이 서버가 사람 동작 한 요청(POST /api/v1/items/{id}/act)을 받는가다 - 능력 표지라 늘 참이다. 칸반 보드가 이 칸으로
	// 길을 고른다: 참이면 /act 하나, 칸이 없는(옛 서버) 정상 응답일 때만 옛 두 요청 길(/label · /judgments). 상태가 아니라 판의
	// 능력이라 무인증 응답에 실어도 원장의 무엇도 알리지 않는다.
	HumanAct bool `json:"human_act"`
	// ItemParent 는 이 서버가 항목 등록(POST /api/v1/items)의 parent 를 아는가다 - 능력 표지라 늘 참이다. 옛 서버는 모르는 본문 칸을
	// 조용히 버려 부모 없는 카드를 성공으로 만든다. 그래서 parent 를 싣는 fd(CLI · MCP 백엔드)는 보내기 **전에** 이 칸을 읽고, 칸이
	// 없거나 못 읽었으면 보내지 않는다(human_act 와 같은 꼴 - 판의 능력이라 무인증 응답에 실어도 원장의 무엇도 알리지 않는다).
	ItemParent bool `json:"item_parent"`
	// PickOpenChildren 은 이 서버가 열린 자식이 있는 부모의 새 선점을 거절하는가다(409 open_children) - 능력 표지라 늘 참이다. 옛 서버는
	// 그 판정 없이 선점을 승인한다. 집는 fd(CLI · MCP 백엔드)의 경고는 이 칸이 아니라 선점 응답 자신의 같은 이름 표지로 판정한다
	// (service.PickResult.OpenChildrenJudged - 선점 뒤 따로 읽으면 그 사이 배포로 다른 서버를 잰다). 이 칸은 진단용으로 남긴다.
	PickOpenChildren bool `json:"pick_open_children"`
	// DeviceStreamV 는 이 서버의 기기 스트림(GET /api/v1/stream) 판이다 - ready.v 와 같은 수, 능력 표지라 늘 낸다(2 부터 plan 프레임과 기기
	// API - 세션 목록 · 시도 목록 · 시도 결과 보고). agent 는 옛 서버를 이 칸이 **없는** 정상 healthz 와 제품 고유 404 가 함께일 때만
	// 「스트림 없음」으로 가른다(일반 프록시 404 · 판별 불가는 백오프).
	DeviceStreamV int `json:"device_stream_v"`
	// Observations 는 이 서버가 기기 관측 올리기(PUT /api/v1/observations)를 받는가다 - 능력 표지라 늘 참이다. 수집기는 이 칸으로 길을
	// 고른다: 옛 서버는 키 없는 PUT 에 404 보다 400 idempotency_key_required 를 먼저 내므로 404 로 가를 수 없다. 401 · 429 · 503 은
	// 미지원이 아니다(기억하지 않는다).
	Observations bool `json:"observations"`
	// AskerGate 는 이 서버가 물은 차례 관문을 켰는가다(409 asker_only · finish 의 expect_turn 조건 · 409 turn_changed · 수신함의 for_cc
	// 가르기) - 능력 표지라 늘 참이다. 작업자 닫기의 다시 태우기 · fd finish --expect-turn 은 이 칸을 읽은 뒤에만 차례 조건을 싣는다 -
	// 옛 서버는 모르는 칸을 버리고 조건 없이 닫는다.
	AskerGate bool `json:"asker_gate"`
	// AskerHandoff 는 이 서버에 물은 세션 넘기기(POST /api/v1/handoffs · pick 대기열 · 409 handed_off · finish 의 expect_mark 조건 ·
	// 409 receiver_changed)가 있는가다 - 능력 표지라 늘 참이다. 작업자 닫기의 다시 태우기는 이 칸이 참인 서버에서만 세대(mark) 없는 옛
	// asker_only 묶음을 인계한다(그 묶음은 넘기기 앞 세대를 증명하지 못한다) - 표지 없는 서버에는 넘기기가 없다.
	AskerHandoff bool `json:"asker_handoff"`
	// CreatedCC 는 이 서버의 사람 차례 진입이 물은 대화 사다리를 「쓴 대화 → 앞 차례의 물은 대화 → 띄운 대화 → 만든 대화」로 고르는가다
	// (item.created_cc - 증분 040, 후속은 원래 카드의 띄운 대화를 물려받는다) - 능력 표지라 늘 참이다. 옛 서버는 세션 없는 쓰기가 들인
	// 차례를 「받을 세션 없음」으로 둔다. 훅이 그 차이에 기대는 기능은 이 칸이 참인 서버에서만 켠다.
	CreatedCC bool `json:"created_cc"`
	// DecisionTurn 은 이 서버가 결정 칸이 있는 새 카드(add · finish 후속)를 꼬리표 계획 앞에서 사람 차례(status:human)로 들이는가다 - 능력
	// 표지라 늘 참이다. 옛 서버는 꼬리표를 요청 그대로 둔다(결정 카드인데 사람 차례가 아닐 수 있다). 훅이 그 차이에 기대는 기능은 이 칸이
	// 참인 서버에서만 켠다.
	DecisionTurn bool `json:"decision_turn"`
	// Asks 는 이 서버가 notices(GET /api/v1/notices)에 대화를 밝힌 부름(session · session_cc)이면 그 대화 몫 물음 칸(asks - 열린 물음 ·
	// 대기열 인수 후보 · 최근 고름(닫힌 카드 · 고른 출처 포함), 목록별 잘림 표지, 대화 증명 for_cc)을 싣는가다 - 능력 표지라 늘 참이다. 옛 서버는 모르는 질의 인자를 버리고 칸 없이 낸다
	// (칸 없음을 「물음 없음」으로 읽지 않는다). 훅이 그 칸에 기대는 기능은 이 칸이 참인 서버에서만 켠다.
	Asks bool `json:"asks"`
	// ActBinding 은 사람 동작(POST /api/v1/items/{id}/act)이 채팅 답의 출처 · 결박 칸(via · session · session_cc · seq · expect_mark ·
	// opts_hash · candidate · take_queue)과 정정 · 후보 동작, 여럿 고름(choices), 결과 칸 outcome 을 받는가다 - 능력 표지라 늘 참이다. 옛
	// 서버는 모르는 칸을 버리고 보드 고르기로 적으므로 클라이언트는 이 표지가 있을 때만 채팅 답을 보낸다.
	ActBinding bool `json:"act_binding"`
	// Deliveries 는 이 서버가 보드 답의 전달 상태(notices asks 의 deliveries 칸 · POST /api/v1/deliveries/{id}/emitted · /received - 수령은
	// 묻기 카드 닫기와 한 Tx)를 계정 알림 확인과 따로 두는가다 - 능력 표지라 늘 참이다. 옛 서버에는 그 칸 · 경로가 없다(404 no_route). 훅의
	// 보드 답 주입 · 수령 보고는 이 칸이 참인 서버에서만 켠다.
	Deliveries bool `json:"deliveries"`
	// ChatAnswers 는 이 서버가 채팅 답 정산의 서버 몫을 하는가다: prompt 신호의 프롬프트 앞부분(head · seq - session.prompt_head 사건)과
	// notices asks 카드의 지금 후보 토큰(candidate - 확인 줄 「예」 승격의 대조값). 능력 표지라 늘 참이다. 옛 서버는 모르는 칸을 버리므로
	// 훅은 이 표지가 있을 때만 앞부분을 싣고 채팅 답 정산을 켠다.
	ChatAnswers bool `json:"chat_answers"`
	// ActAskHash 는 사람 동작(/act)이 채팅 답의 물음 지문(ask_hash - notices asks 카드의 같은 이름 칸, board.AskHash)을 받아 지금 카드와
	// 맞대는가다(다르면 409 ask_changed) - 능력 표지라 늘 참이다. 옛 서버는 모르는 칸을 버린다(질문 · 보기 설명이 바뀐 카드에 옛 답이 적힌다)
	// 이므로 훅은 이 표지가 있을 때만 채팅 답 정산을 켠다.
	ActAskHash bool `json:"act_ask_hash"`
	// AskTool 은 이 서버가 질문 도구(AskUserQuestion)의 결정 카드 꼴을 받는가다: 결정 칸의 출처 꼴 origin: tool(추천 · 판정자 없음 - 추천
	// 절을 「추천 없음(질문 도구)」으로 짓는다, 꼬리표 src:ask-tool 을 단 새 카드만). 능력 표지라 늘 참이다. 옛 서버는 모르는 칸을 버리고
	// 추천 없는 결정을 거절한다(400) - 훅은 이 표지가 있을 때만 질문 도구 카드를 연다.
	AskTool bool `json:"ask_tool"`
	// SessionMarks 는 이 서버가 세션 신호 길(POST /api/v1/sessions/{id}/signals)의 대화 표지 kind(ask_mark · unlinked · human - mark 몸,
	// 세션 행의 지금 cc 와 대조)를 받아 보드 세션 줄에 그리는가다 - 능력 표지라 늘 참이다. 옛 서버는 모르는 신호 kind 를 400 으로 거절한다 -
	// 훅의 표지 올리기는 이 표지가 있을 때만 켠다.
	SessionMarks bool `json:"session_marks"`
	// WorkerRuns 는 이 서버가 작업자 run 표시 경로(/api/v1/runs/* - display.go)를 배선했는가다(표시 원장이 열렸다). 판 능력이자 배선 표지라
	// 참일 때만 싣는다(omitempty). 옛 서버는 없는 경로에도 업무 한도 · 인증을 먼저 태우므로, 표시 훅은 이 칸을 본 서버에만 보고를 보낸다 -
	// 모르는 서버에는 확인용 요청도 보내지 않는다(훅이 이미 저장하는 능력 표지 캐시로만 안다).
	WorkerRuns bool `json:"worker_runs,omitempty"`
}

// LedgerBackupStatus 는 판단 원장 주기 백업의 상태다.
//
// ★ **Running 이 먼저다.** SelfUpdateStatus.Watching·buildinfo.Coord.Known 과 같은 규율이다 —
// 잡이 안 떴는데 나머지가 비어 있으면 "아직 회차가 없었다"로 읽히고, 그것은 "안 돌고 있다"와
// 전혀 다르다. 이 축이 존재하는 이유가 정확히 그 둘을 가르는 것이다.
//
// ★ 이 축이 왜 필요했나. 잡을 세우면서 위험이 **옮겨갔다**: "손으로 부르는 것을 아무도
// 안 부른다" 에서 "도는 줄 알았는데 조용히 실패한다" 로. 로그만 남기면 `docker logs` 를
// 뒤지기 전까지 아무도 모르고, 그동안 설계 §7 은 "매시간 자동 실행: 있음"이라고 말한다.
//
// ★ **성공도 여기 남는다.** 자동 갱신과 다른 점이다 — 그쪽은 성공하면 프로세스가 갈아치워져
// 새 프로세스가 그 사실을 모르지만, 이 잡은 성공해도 같은 프로세스가 계속 돈다.
// 그래서 "마지막 회차가 언제 · 무엇을 했나"가 이 축의 본체다.
type LedgerBackupStatus struct {
	Running bool   `json:"running"`
	Reason  string `json:"reason,omitempty"`
	// LastAt 은 마지막 회차 시각이다. **nil 은 "아직 한 회차도 안 돌았다"** 이고,
	// 제로값과 접으면 1970년에 백업한 서버처럼 보인다(selfUpdateStatusOf 가 같은 갈래를 가른다).
	LastAt *time.Time `json:"last_at,omitempty"`
	// Outcome 은 wrote | unchanged | failed 다.
	//
	// ★ unchanged 를 failed 와 안 접는다. 안 바뀐 회차는 **정상이고 흔하다**(원장이
	// 안 바뀌면 안 쓴다) — 그것을 실패로 접으면 화면이 정상 운영을 사고로 보고한다.
	Outcome string `json:"outcome,omitempty"`
	Detail  string `json:"detail,omitempty"`
	// Route 는 산출물 자리다. 이 값이 없으면 "돌긴 도는데 어디에 쌓이는지 모른다"가 된다.
	Route string `json:"route,omitempty"`
	// Journal 은 세대가 bare 레포에 쌓였는가다: committed | unchanged | failed: <사유>.
	//
	// ★ **백업 결과와 따로 낸다.** 저널이 실패해도 JSONL 은 착지했고 그것이 복원의 정본이다 —
	// 한 축으로 접으면 "역사는 못 쌓았지만 원장은 성했다"가 "백업이 실패했다"로 읽힌다.
	Journal string `json:"journal,omitempty"`
	// ContendedAt 은 백업 자리의 쓰기 잠금을 다른 쓰기(다른 서버의 회차 · fd export --judgments)가 쥐고 있어 회차를 건너뛴 마지막
	// 시각이다(nil = 경합이 없었다). Skipped 는 그렇게 **연속으로** 건너뛴 회차 수다(회차가 잠금을 잡으면 0).
	//
	// ★ 위 완료 결과(LastAt · Outcome)와 따로 낸다. 건너뛴 회차는 끝난 회차가 아니라 그 칸을 안 바꾼다 - 접으면 「마지막 백업이
	// 무엇을 했나」와 「지금 자리를 못 잡고 있다」가 한 칸에서 서로를 지운다.
	ContendedAt *time.Time `json:"contended_at,omitempty"`
	Skipped     int        `json:"skipped,omitempty"`
}

// SelfUpdateStatus 는 서버의 자동 갱신 축이다.
//
// ★ **Watching 이 먼저다.** 감시기가 안 떴는데 나머지가 비어 있으면
// "아직 갱신이 없었다"로 읽힌다 — 그것은 "안 보고 있다"와 전혀 다르다.
// buildinfo.Coord 의 Known 이 같은 규율이다.
//
// **성공은 여기 안 남는다.** 성공하면 프로세스가 갈아치워져 새 프로세스는 그 사실을 모른다.
type SelfUpdateStatus struct {
	Watching bool       `json:"watching"`
	Reason   string     `json:"reason,omitempty"`
	LastAt   *time.Time `json:"last_at,omitempty"`
	From     string     `json:"from,omitempty"`
	To       string     `json:"to,omitempty"`
	Outcome  string     `json:"outcome,omitempty"` // refused | failed
	Detail   string     `json:"detail,omitempty"`

	// ★ Stalled 는 **보고는 있는데 지금 실행 파일을 못 잰다**는 사실이다.
	// Watching=true 인데 이것이 차 있으면 "따라가는 중"이 아니라 "눈이 멀었다"다 —
	// 그 둘을 안 가르면 지워진 바이너리를 감시하는 서버가 화면에서는 정상으로 보인다.
	Stalled string `json:"stalled,omitempty"`

	// ★ Uncovered 는 보고 있는데도 **구조적으로 못 덮는 갈래**다 — 감시하는 자리의 이름에
	// 소스 트리가 박혀 있어, 플러그인 버전이 오르는 갱신은 다른 이름의 파일을 짓고 이 자리는
	// 아무도 안 덮는다. 그 서버는 영원히 "그대로다"를 보며 옛 코드로 산다.
	//
	// **Stalled 와 한 필드로 접지 않는다.** Stalled 는 회복되는 고장이고 이것은 회복이 없는
	// 성질이다 — 처방이 "왜 못 재는지 고쳐라" 대 "이 갱신은 사람이 재기동해야 한다"로 갈린다.
	// 판정의 주인은 cmd/fd 의 selfUpdateStatus.Uncovered 이고 이 표면은 그것을 옮기기만 한다.
	Uncovered string `json:"uncovered,omitempty"`
}

// AuthNotice 는 지금 인증 상태를 사람이 읽을 한 줄로 만든다. 순수 함수다.
//
// ★ 전환 단계는 다음 걸음을 같이 준다(FD_AUTH=accounts 로 좁히기). 그 걸음을 안 적으면 「FD_TOKEN 이 어디서나 통한다」가 정상
// 상태로 읽혀 좁히는 날이 안 온다.
func AuthNotice(tokenSet bool, mode auth.Mode, tls auth.TLSMode) string {
	var n string
	switch {
	case mode == auth.ModeAccounts:
		n = "계정 단계다(FD_AUTH=accounts) - 기기 토큰 · 화면 로그인만 받는다. FD_TOKEN 은 관리자가 0명일 때의 /admin/bootstrap 에만 통한다"
	case !tokenSet:
		n = "토큰이 설정되지 않았다 - 전환 단계라 자격증명이 없는 요청을 무인증으로 통과시킨다"
	default:
		n = "전환 단계다(FD_AUTH=transition) - FD_TOKEN 과 기기 토큰 · 화면 로그인을 함께 받는다. " +
			"기기마다 fd login 을 마치면 FD_AUTH=accounts 로 좁혀라"
	}
	switch tls {
	case auth.TLSOff:
		n += ". 전송은 평문이다(FD_TLS 꺼짐) - 루프백 밖에 묶었다면 토큰이 망에 평문으로 실린다"
	case auth.TLSPlainPrivate:
		n += ". 전송은 인증서 없는 평문이다(FD_TLS=" + string(auth.TLSPlainPrivate) + ") - 사설 주소에서 곧장 온 연결만 받지만, " +
			"같은 망에서는 기기 토큰 · 세션 쿠키 · 암호가 평문으로 보인다"
	}
	return n
}

// UnauthorizedGuidance 는 401 을 받은 사람에게 **무엇을 하면 되는지**를 낸다. 순수 함수다. 루프백 면제는 없다 - 어느
// 단계든 루프백도 자격증명이 필요하다는 것을 함께 적는다(옛 판의 면제를 믿고 토큰 없이 치는 도구가 원인을 찾게).
func UnauthorizedGuidance(mode auth.Mode) string {
	if mode == auth.ModeAccounts {
		return "Authorization: Bearer <기기 토큰> 을 실어라(fd login 이 받는다). 화면은 로그인 코드로 로그인한다. " +
			"FD_TOKEN 은 부트스트랩 전용이다. 루프백도 같다."
	}
	return "Authorization: Bearer <기기 토큰>(fd login) 이나 FD_TOKEN 을 실어라 - 전환 단계라 둘 다 통한다. 루프백도 같다."
}

// dbErrorRemote 는 Postgres 원장에 붙지 못했을 때 /healthz 가 내는 안내다. 서버 로그에 실제로 남는 것(종류 · SQLSTATE)을
// 가리킨다(HealthzOf 의 ★).
const dbErrorRemote = "DB 에 접속할 수 없다 - 서버 로그에 종류 · SQLSTATE 가 있다(드라이버 문구는 접속 문자열의 조각을 품어 남기지 않는다)"

// HealthzOf 는 내부 상태를 무인증으로 내보내도 되는 형태로 옮긴다. 순수 함수다.
//
// 오류 **전문**을 고정 문구로 갈아 끼운다. 그 문자열에는 DB 파일 경로와
// 드라이버 이름이 섞여 들어오고, 그것을 그대로 내면 걷어낸 db_path 가
// 다른 필드로 되살아난다 — 실제로 그 모양의 누출이 흔하다.
// ★ build 를 **인자로 받는다.** service.Health 에 필드를 더하지 않는 이유가 둘이다 —
// 빌드 좌표는 DB·디스크 상태가 아니라 프로세스의 성질이고, 인자로 받으면 이 함수가
// tokenSet·mode 와 같은 모양으로 순수하게 남아 시험이 값을 직접 준다.
// su 도 같은 이유로 인자다 — 핸들러가 body 에 따로 얹으면 순수 함수가 불완전한 body 를
// 만들고 그 시험은 통과한다. 실제 응답과 갈리는 그 모양을 이 저장소가 반복해서 문제 삼았다.
func HealthzOf(h service.Health, tokenSet bool, mode auth.Mode, tls auth.TLSMode, build buildinfo.Coord,
	su SelfUpdateStatus, lb LedgerBackupStatus) HealthzBody {
	b := HealthzBody{
		OK: h.OK, APIVersion: h.APIVersion, DBOK: h.DBOK, DBLocaleOK: h.DBLocaleOK, Build: build,
		SelfUpdate: su, LedgerBackup: lb,
		DiskFreePct: h.DiskFreePct, DiskKnown: h.DiskKnown, At: h.At,
		AuthMode: string(mode), TLS: string(tls),
		Auth:             AuthStatus{TokenSet: tokenSet, Notice: AuthNotice(tokenSet, mode, tls)},
		HumanAct:         true,
		ItemParent:       true,
		PickOpenChildren: true,
		AskerGate:        true,
		AskerHandoff:     true,
		CreatedCC:        true,
		DecisionTurn:     true,
		Asks:             true,
		ActBinding:       true,
		Deliveries:       true,
		ChatAnswers:      true,
		ActAskHash:       true,
		AskTool:          true,
		SessionMarks:     true,
		DeviceStreamV:    streamVersion,
		Observations:     true,
	}
	// ★ Postgres 면 서버 로그에도 원인 전문이 없다 - store 가 드라이버 문구(접속 문자열의 조각 · 원격 주소를 품는다)를
	//   걷고 종류 · SQLSTATE 만 남긴다. 「전문은 로그에」라고 하면 없는 것을 찾으러 간다.
	switch {
	case h.DBError == "":
	case h.DBRemote:
		b.DBError = dbErrorRemote
	default:
		b.DBError = "DB 에 접속할 수 없다 — 원인 전문은 서버 로그에 있다"
	}
	// ★ 로케일 사유는 고정 문구로 낸다. 거절 사유 자체(제공자 · 로케일 이름)는 비밀이 아니지만, 못 잰 갈래는 하류 오류
	//   본문이라 db_error 와 같은 규율을 따른다. 걸린 축 전부는 서버 로그와 인증 뒤 헬스(fd doctor)에 있다.
	switch {
	case h.DBLocaleError == "":
	case h.DBLocaleError == service.DBLocaleUnmeasured:
		b.DBLocaleError = h.DBLocaleError
	default:
		b.DBLocaleError = "DB 로케일이 관문을 못 지났거나 재지 못했다 - 걸린 축은 서버 로그에 있다"
	}
	// ★ 원격 DB 라 재지 않은 것은 측정 실패가 아니다 - 그 갈래는 서버 로그도 안 남기므로 「로그를 보라」는 헛걸음이다.
	//   그 사유는 고정 문구라 경로가 없고, 그대로 낸다.
	switch h.DiskError {
	case "":
	case service.DiskRemote:
		b.DiskError = h.DiskError
	default:
		b.DiskError = "디스크 여유를 재지 못했다 — 원인 전문은 서버 로그에 있다"
	}
	return b
}

// handleHealthz 는 서버 상태와 **인증 설정**을 알린다. 인증 게이트 앞에 있다.
func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	h := s.svc.Health(r.Context())
	// buildinfo.Self 는 파일이 아니라 **이 프로세스**를 읽는다. 실측에서 설치 파일은 이미
	// 최신으로 교체돼 있는데 프로세스는 지워진 아이노드의 옛 코드를 돌고 있었다 —
	// 파일을 재는 진단은 그 상황에서 "최신"이라 답한다.
	//
	// s.opt.SelfUpdate 가 nil 인 것은 정상 갈래다(시험 조립·다른 진입점이 안 줄 수 있다).
	// 그때 빈 구조체를 내면 "아직 갱신이 없었다"로 읽히는데 그것은 "배선이 안 됐다"와
	// 전혀 다르다 — 그래서 사유를 채운 값으로 대신한다.
	su := SelfUpdateStatus{Watching: false, Reason: "이 서버는 자동 갱신 축을 배선하지 않았다"}
	if s.opt.SelfUpdate != nil {
		su = s.opt.SelfUpdate()
	}
	// 같은 규율 — nil 이면 빈 구조체가 아니라 **사유를 채운 값**을 낸다.
	// 빈 값은 "아직 회차가 없었다"로 읽히는데 그것은 "배선이 안 됐다"와 전혀 다르다.
	lb := LedgerBackupStatus{Running: false, Reason: "이 서버는 판단 원장 백업 축을 배선하지 않았다"}
	if s.opt.LedgerBackup != nil {
		lb = s.opt.LedgerBackup()
	}
	body := HealthzOf(h, s.opt.Token != "", s.opt.AuthMode, s.opt.TLS.Mode, buildinfo.Self(), su, lb)
	body.Attachments = s.attachments().Health()
	body.GitReader = s.svc.GitReadMode().String()
	body.CardFields = true
	body.WorkerRuns = s.disp.on()
	status := http.StatusOK
	if !body.OK {
		status = http.StatusServiceUnavailable
	}
	s.writeJSON(w, r, status, body)
}

// handleMetrics 는 프로메테우스 텍스트 포맷을 직접 쓴다(의존성 0).
func (s *server) handleMetrics(w http.ResponseWriter, r *http.Request) {
	snap := s.met.snapshot(s.hub.Count(), s.hub.Dropped())
	snap.Stream.Devices = s.hub.DeviceStreams()
	// 파생 비용은 service 계층이 센다(비싼 일이 거기 있으므로). 표면은 옮기기만 한다.
	// svc 가 nil 인 조립이 시험에 있으므로 그 축은 0 으로 남긴다 — 0 과 "안 잰다"를
	// 여기서 가르지 않는 이유는, 그 조립에는 파생을 돌릴 경로 자체가 없어서다.
	if s.svc != nil {
		d := s.svc.DeriveStats()
		snap.DeriveRuns, snap.DeriveCards, snap.DeriveSeconds = d.Runs, d.Cards, d.Seconds
		snap.BoardUnfilled = s.svc.BoardUnfilled()
		snap.ObsShadow = s.svc.ObsShadowMetrics()
		if st := s.svc.Store(); st != nil {
			snap.DB = st.DBStats()
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if _, err := io.WriteString(w, RenderMetrics(snap)); err != nil {
		s.log.WarnContext(r.Context(), "지표 응답 쓰기 실패", "error", err.Error())
	}
}

// handleDashboard 는 화면 한 장분의 값을 낸다.
//
// 읽기 전용이다. 파생물에 손을 대는 표면을 열면 대시보드가 다시 손 기재 저장소가 되고,
// 그 순간 이 제품이 없애려던 병목 1위가 부활한다(설계 §6).
func (s *server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	project, ok := s.viewQuery(w, r, "어느 프로젝트의 화면인지 없이는 좌표가 없다.")
	if !ok {
		return
	}
	window, err := queryDuration(r, "window", 0)
	if err != nil {
		s.writeError(w, r, badRequest("bad_window", "window 가 구간 표기가 아니다", "예: window=8h"))
		return
	}
	queue, err := queryBool(r, "queue", true)
	if err != nil {
		s.writeError(w, r, badRequest("bad_queue", "queue 가 불리언이 아니다", "예: queue=false"))
		return
	}
	notes, err := queryBool(r, "notes", true)
	if err != nil {
		s.writeError(w, r, badRequest("bad_notes", "notes 가 불리언이 아니다", "예: notes=false"))
		return
	}
	limit, err := queryInt(r, "note_limit", 0)
	if err != nil {
		s.writeError(w, r, badRequest("bad_note_limit", "note_limit 이 정수가 아니다", "예: note_limit=20"))
		return
	}
	// ★ 기본값 false 다. 이 축을 켜면 응답이 멤버 수만큼 길어지고, 그 화면은 루트
	//   세션이 **일부러** 물었을 때만 뜻이 있다(service.BoardOptions.Workspace).
	workspace, err := queryBool(r, "workspace", false)
	if err != nil {
		s.writeError(w, r, badRequest("bad_workspace", "workspace 가 불리언이 아니다", "예: workspace=true"))
		return
	}
	self := strings.TrimSpace(r.URL.Query().Get("self"))
	infoFrom(r.Context()).setSession(self)

	view, err := s.svc.Board(r.Context(), project, service.BoardOptions{
		Window: window, Self: self, IncludeQueue: queue, IncludeNotes: notes, NoteLimit: limit,
		Workspace: workspace,
	})
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, view)
}

// handleNotices 는 **응답 꼬리에 실을 알림만** 낸다(최근 ask·blocked).
//
// ★ 이 표면이 왜 따로 있나. MCP 도구는 응답마다 꼬리에 미확인 알림을 붙이는데(설계 §6),
// 그 값을 가져올 표면이 dashboard.json 뿐이었다. 그래서 **도구 호출 1회마다**
// 세션 카드 파생(git worktree list · ChangedPaths · UncommittedPaths · UncommittedDelta)이
// 통째로 한 번 더 돌았다.
// 지금은 8~60ms 라 무해하지만, 세션·워크트리가 늘면 모든 도구 응답 지연에
// 저장소 전수 훑기가 얹힌다.
//
// dashboard.json 에 "파생을 건너뛰는 인자"를 더하는 쪽도 정당했지만 이쪽을 골랐다.
// 이유는 **비대칭이 이미 결함을 가리키고 있어서**다: service 계층에는 이 축만 여는
// RecentNotes 가 진작 있었고(그 함수 주석이 바로 이 비용을 이유로 든다),
// 없는 것은 그것을 밖으로 내는 REST 표면 하나뿐이었다. 인자를 더하면
// "무엇을 부르는가"가 여전히 화면 표면이라 /metrics 의 라우트 라벨에서 두 트래픽이
// 계속 한 덩어리로 남는다 — 표면을 가르면 그 라벨이 그대로 계측 축이 된다.
func (s *server) handleNotices(w http.ResponseWriter, r *http.Request) {
	project, ok := s.viewQuery(w, r, "알림은 프로젝트 안에서만 좌표가 있다.")
	if !ok {
		return
	}
	limit, err := queryInt(r, "limit", 0)
	if err != nil {
		s.writeError(w, r, badRequest("bad_limit", "limit 이 정수가 아니다", "예: limit=20"))
		return
	}
	// **거르지 않은 것을 낸다.** "내가 쓴 것은 알림이 아니다"는 표시 계층의 판정이고
	// (mcpsrv.FilterNotes), 그 축을 여기서 접으면 같은 목록을 다른 '나'로 다시 볼 수 없다.
	// session 은 노트를 거르지 않는다 - 알림 원장의 꼬리 셈(notify 칸)을 실을지만 가른다(부른 세션이 사람이 띄운 조정 세션일 때만,
	// service.NotifyTailOf). 안 실으면 그 칸이 없다(옛 fd · MCP 의 바이트 그대로).
	session, cc, asks, ok := s.noticesConversation(w, r)
	if !ok {
		return
	}
	out, err := s.svc.RecentNotes(r.Context(), project, session, limit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if asks {
		out.Asks = s.svc.NoticeAsks(r.Context(), session, cc)
	}
	s.writeJSON(w, r, http.StatusOK, out)
}

// noticesConversation 은 notices 의 부른 세션(session)과 밝힌 대화(session_cc)를 읽는다. session_cc 가 없으면 지금처럼 session 만 원문으로
// 넘기고(다듬기는 꼬리 셈 - service.NotifyTailOf 가 한다) asks 를 싣지 않는다(옛 fd · MCP 의 바이트 그대로). session_cc 가 있으면 asks 를 싣고, 둘 다 원값 그대로다 - 둘 중 하나라도 두 번 ·
// 빈 값 · 앞뒤 공백이면 400 bad_query 다(다듬으면 다른 대화의 몫을 읽는다). 질의 원문을 해석하지 못해도 400 이다 - r.URL.Query() 는
// 깨진 쌍을 조용히 버려 session_cc 를 실은 요청을 asks 없는 응답으로 바꾼다(그래서 해석 실패는 session_cc 유무와 무관하게 400).
func (s *server) noticesConversation(w http.ResponseWriter, r *http.Request) (session, cc string, asks, ok bool) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		s.writeError(w, r, badRequest("bad_query", "질의 문자열을 해석할 수 없다(깨진 퍼센트 인코딩 · ';' 등)",
			"값을 퍼센트 인코딩해 다시 보내라. 해석 못 한 인자를 빼고 읽지 않는다."))
		return "", "", false, false
	}
	if !query.Has("session_cc") {
		return query.Get("session"), "", false, true
	}
	raw := func(v []string) bool { return len(v) == 1 && v[0] != "" && strings.TrimSpace(v[0]) == v[0] }
	if !raw(query["session_cc"]) || !raw(query["session"]) {
		s.writeError(w, r, badRequest("bad_query", "질의 인자 session · session_cc 는 앞뒤 공백 없는 값 하나씩이어야 한다",
			"이 대화 몫 물음(asks)은 세션 행 id 와 그 행을 방금 읽은 순간의 cc 를 함께 그대로 한 번씩 적는다. 물음이 필요 없으면 session_cc 를 빼라."))
		return "", "", false, false
	}
	return query["session"][0], query["session_cc"][0], true, true
}

// handleEvents 는 SSE 구독이다.
//
// ★ 하트비트 주석 줄을 주기적으로 보낸다. 프록시와 로드밸런서는 조용한 연결을
// 유휴로 보고 끊는데, 그러면 "이벤트가 안 온다"와 "연결이 끊겼다"가 구분되지 않는다.
//
// ★ 클라이언트가 끊으면 이 핸들러가 **반드시 반환한다**. 반환 경로가 하나뿐이도록
// 구독 해제를 defer 에 두고, 쓰기 실패도 전부 반환으로 접는다 —
// 여기서 새는 고루틴은 세션 수만큼 누적되고 그 사실은 어디에도 안 남는다.
//
// ★ 자격증명은 **구독을 건 뒤에 한 번 더** 잰다. 철회 · 끄기 · 로그아웃은 커밋 뒤 신호(onCommit → Hub.End)로 열린 스트림을 고르는데,
// 게이트의 판정과 Subscribe 사이에 그 커밋이 끼면 신호는 아직 없는 구독을 못 고르고 이 스트림은 철회된 자격증명으로 계속 받는다.
// 구독 뒤에 다시 재면 철회 커밋이 재기 전이면 여기서 거절되고, 잰 뒤면 신호가 이미 걸린 구독을 고른다 - 틈이 없다. 그 재인가와 구독 범위의
// 프로젝트 조회는 스트림 DB 자리 안에서 등록 즉시 끝에 묶인 문맥으로 한다(기기 스트림과 같은 예산). 본문을 실은 요청 · 드레인 뒤의 구독은
// 머리 전에 거절한다.
// 화면 세션은 만료 시각에 스스로 닫는다(Principal.ExpiresAt) - 열린 스트림에는 게이트가 만료를 다시 볼 다음 요청이 없다.
//
// ★ 모든 쓰기는 프레임 관문(frameGate)을 지난다: 끝 표시 뒤에는 한 줄도 시작하지 않고, 진행 중 쓰기는 끝 표시가 기한을 당겨 깬다. 쓰기마다
// 기한(StreamWriteTimeout)이 있어 읽지 않는 피어도 처리기를 붙들지 못한다.
func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if s.refusedStreamBody(w, r) {
		return
	}
	project := strings.TrimSpace(r.URL.Query().Get("project"))
	if !s.viewable(w, r, project) {
		return
	}
	rc := s.deadlineHandle(w, r)
	if rc == nil {
		return
	}

	// 주체는 게이트가 실었다. 철회 · 끄기 · 로그아웃의 커밋 뒤 신호가 이 열쇠로 이 스트림을 고른다(Hub.Cut).
	who, _ := auth.FromContext(r.Context())
	subscriber := s.hub.Subscribe(project, OwnerOf(who))
	defer s.hub.Unsubscribe(subscriber)
	gate := subscriber.gate
	gate.attach(rc)
	// 드레인 뒤의 등록은 허브가 곧바로 끝을 표시한다 - DB 일 없이 503 으로 거절한다.
	if gate.ended() == reasonDraining {
		s.refuseStream(w, r, refuseDraining)
		return
	}
	// 재인가 · 프로젝트 조회는 스트림 DB 자리 안에서, 등록 즉시 끝에 묶인 문맥으로 한다 - 끊기 · 드레인이 대기를 곧 깨운다.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	gate.setCancel(cancel)
	var scope string
	d, _ := s.slotAuth(ctx, authRequest(r), func(ctx context.Context) { scope = s.subscriptionScope(ctx, project) })
	// 재인가 동안 끝이 표시됐으면(철회 · 드레인 - 그 끝이 재인가를 깨웠을 수도 있다) 판정과 무관하게 머리를 쓰고, 관문이 성립 줄
	// 대신 작별을 첫 줄로 낸다. 끝 없이 거절된 판정만 거절 응답이다.
	if !d.OK && gate.ended() == "" {
		s.refuseAdmitAuth(w, r, d)
		return
	}
	expiresAt := d.Principal.ExpiresAt
	var expired <-chan time.Time
	if !expiresAt.IsZero() {
		t := time.NewTimer(expiresAt.Sub(s.now()))
		defer t.Stop()
		expired = t.C
	}
	streamHeaders(w)
	w.WriteHeader(http.StatusOK)

	// 첫 줄을 즉시 보낸다 — 구독이 성립했다는 사실 자체가 소비자에게 필요한 신호다.
	//
	// ★ **무엇을 구독했는지 함께 말한다.** 범위를 안 말하면 뒤이은 침묵이
	// "아무 일도 없다"인지 "필터가 아무것도 안 맞춘다"인지 구분되지 않는다 —
	// 프로젝트 이름 오타 하나로 영원히 조용한 스트림을 정상으로 읽게 된다.
	// 알려진 프로젝트인지도 함께 본다: 모르는 이름이면 그 사실이 첫 줄에 뜬다.
	out := []byte(": connected " + scope + "\n\n")

	beat := time.NewTicker(s.opt.Heartbeat)
	defer beat.Stop()

	for {
		// ★ 쓰기 직전에 끝낼 사유를 **먼저** 본다(streamEnding). select 는 준비된 갈래 중 무작위로 고르므로, 종료 · 만료와 프레임이 함께
		// 준비돼 있으면 프레임을 고르기도 한다 - 그러면 만료된 자격증명으로 데이터가 한 번 더 나가고, 버퍼에 프레임이 쌓여 있으면 종료
		// 통지를 받고도 버퍼 길이(기본 32)만큼 더 쓴다. 철회 · 끄기 · 밀기 · 드레인의 끝 표시는 관문이 같은 잠금에서 가른다.
		if bye := s.streamEnding(gate, expiresAt); bye != "" {
			gate.end(bye)
			gate.bye(w, screenBye(gate.ended()))
			return
		}
		ended, err := gate.write(w, out, s.opt.StreamWriteTimeout)
		if ended != "" {
			gate.bye(w, screenBye(ended))
			return
		}
		if err != nil {
			return
		}
		select {
		case <-s.draining:
			// 서버가 종료 중이다 — 클라이언트 절단과 **다른 사실**이고, 그래서
			// 다른 채널로 온다(api.go 의 draining 주석).
			gate.end(reasonDraining)
			gate.bye(w, screenBye(gate.ended()))
			return
		case <-r.Context().Done():
			return // 클라이언트가 끊었다
		case <-subscriber.Done():
			// 이 주체의 자격증명이 끝났다(기기 철회 · 계정 끄기 · 로그아웃 · 토큰 교체 · 역할 바꾸기) 또는 서버 종료. 다시 붙으면 게이트가 가른다.
			gate.bye(w, screenBye(gate.ended()))
			return
		case <-expired:
			// 화면 세션이 만료됐다. 다시 붙으면 게이트가 401(로그인 폼)을 낸다.
			gate.end(reasonExpired)
			gate.bye(w, screenBye(gate.ended()))
			return
		case <-beat.C:
			out = heartbeatLine
		case frame, ok := <-subscriber.ch:
			if !ok {
				// ★ **도달 불가다.** 이 채널을 닫는 자리는 Hub.Unsubscribe 하나뿐이고 그
				// 유일한 프로덕션 호출자는 이 핸들러 자신의 defer — 즉 루프가 반환한 뒤에 돈다.
				// 방어로만 남긴다(없으면 닫힌 채널에서 빈 프레임을 무한히 쓴다).
				// **서버 종료는 위 s.draining 이 말한다.** 두 사실을 한 채널로 접지 않는다 —
				// 접으면 !ok 하나가 "허브가 닫혔다"와 "내 구독이 해지됐다" 둘의 신호가 된다.
				return
			}
			out = frame
		}
	}
}

// 화면 스트림을 닫는 작별 줄들이다. 주석 줄(`:`)이라 소비자(EventSource)는 무시하고 재연결한다 - 이 줄을 읽는 것은 `curl -N` 으로 보는
// 운영자와 시험이고, 그 둘에게 「서버가 내려갔다」와 「자격증명이 끝났다」를 가른다. 보장하지 않는다(frameGate.bye).
const (
	byeDraining = ": bye 서버가 종료한다 — 재연결하면 이어진다\n\n"
	byeRevoked  = ": bye 자격증명이 철회됐다 - 다시 로그인해라\n\n"
	byeReplaced = ": bye 이 기기의 토큰이 새것으로 바뀌었다 - 새 토큰으로 다시 붙어라\n\n"
	byeReauth   = ": bye 계정의 역할이 바뀌었다 - 다시 붙으면 새 역할로 받는다\n\n"
	byeExpired  = ": bye 세션이 만료됐다 - 다시 로그인해라\n\n"
)

// screenBye 는 끝 사유의 화면 작별 줄이다. 순수 함수다. 모르는 사유는 철회로 읽는다(다시 붙으면 게이트가 가른다).
func screenBye(reason string) string {
	switch reason {
	case reasonDraining:
		return byeDraining
	case store.EndReplaced:
		return byeReplaced
	case store.EndReauth:
		return byeReauth
	case reasonExpired:
		return byeExpired
	}
	return byeRevoked
}

var heartbeatLine = []byte(": heartbeat\n\n")

// streamEnding 은 이 스트림을 지금 닫아야 하는 사유다. 없으면 빈 글이다. 막지 않는다.
//
// 셋을 본다: 서버 종료(draining) · 끝 표시(끊기 · 드레인 - 관문) · 화면 세션 만료(만료 시각). 만료는 타이머가 아니라 **시각**으로 잰다 -
// 타이머가 아직 안 울린 찰나에 프레임이 먼저 오면 타이머 채널만 봐서는 만료를 못 본다.
func (s *server) streamEnding(g *frameGate, expiresAt time.Time) string {
	select {
	case <-s.draining:
		return reasonDraining
	default:
	}
	if r := g.ended(); r != "" {
		return r
	}
	if !expiresAt.IsZero() && !s.now().Before(expiresAt) {
		return reasonExpired
	}
	return ""
}

// handleUnmatched 는 라우트를 못 맞춘 요청에 JSON 으로 답한다.
//
// 기본 404 는 평문이라 클라이언트의 오류 파싱 경로가 두 벌이 된다.
// 그리고 **경로를 응답에 되비추지 않는다** — 되비추면 그것이 반사형 노출 통로가 된다.
func (s *server) handleUnmatched(w http.ResponseWriter, r *http.Request) {
	s.writeError(w, r, Classified{
		Status: http.StatusNotFound, Code: "no_route",
		Message:  "그런 표면이 없다",
		Guidance: "정본 표면은 /api/v1/ 아래에 있다. 목록은 설계 §6 의 REST 표다.",
	})
}

// subscriptionScope 는 이 구독이 무엇을 받는지 한 줄로 말한다.
//
// 침묵과 부재를 가르기 위한 것이다 — 스트림이 조용할 때 그것이 "일이 없다"인지
// "이 필터에 맞는 것이 애초에 없다"인지는 이 줄이 없으면 답할 수 없다.
func (s *server) subscriptionScope(ctx context.Context, project string) string {
	if project == "" {
		return "— 전 프로젝트(필터 없음)"
	}
	if s.st == nil {
		return "— 프로젝트 " + clip(project, 64)
	}
	if _, err := s.st.GetProject(ctx, project); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return "— 프로젝트 " + clip(project, 64) +
				" (★ 등록되지 않은 이름이다 — 이 구독은 아무것도 받지 못한다. 오타이거나 아직 안 만든 프로젝트다)"
		}
		return "— 프로젝트 " + clip(project, 64) + " (등록 여부를 확인하지 못했다)"
	}
	return "— 프로젝트 " + clip(project, 64)
}
