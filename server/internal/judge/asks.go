package judge

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"time"
)

// 이 대화 몫 물음(notices 의 asks 칸) - 부른 대화 하나가 지금 답할 수 있는 사람 차례 카드를 가르는 순수 함수다. 재료(카드 꼬리표 · 물은 차례
// 관문 판정 · 대기열 판정)는 service 가 한 읽기 스냅숏에서 읽고, 판정은 이 파일과 물은 차례 관문(asker_gate.go)이 한다.
//
// ★ 「이 대화 몫」은 새 판정이 아니다: 그 대화가 그 카드를 지금 pick 한다면의 물은 차례 관문(AskerGate - 사다리가 적은 진입 기록의 물은
// 세션과 쓴 대화를 맞댄다)을 수신함 몫(InboxShare)으로 옮긴 ShareMine 하나다. 수신함 가르기 · 추천의 asker-only 와 같은 함수다.

// AsksCap 은 asks 의 목록(open · queue_takeable · recent_chosen)마다 싣는 상한이다. 넘으면 그 목록의 잘림 표지다.
const AsksCap = 8

// AskCandidateReadMax 는 asks 가 몫을 가르려고 읽는 후보 카드의 상한이다(수신함 가르기의 읽기 상한과 같은 크기, 열린 물음 후보 · 최근
// 고름 후보 읽기마다). 닿으면 그 읽기를 쓰는 목록의 잘림 표지다 - 안 읽은 카드에 이 대화 몫이 없다는 뜻이 아니다.
const AskCandidateReadMax = 256

// AskChosenWindow 는 recent_chosen 이 싣는 고름의 나이 상한이다 - 이 대화가 고른 뒤 「바꿔」로 정정할 수 있는 카드의 창이다.
const AskChosenWindow = 24 * time.Hour

// AsksRefusal 은 asks 의 대화 증명(for_cc) 거절 표지다. 빈 글이면 증명이 섰다.
type AsksRefusal string

const (
	// AsksNoDevice 는 부른 주체가 기기 토큰이 아니라(공용 토큰 · 무인증 · 화면) 대화의 기계를 모른다는 것이다.
	AsksNoDevice AsksRefusal = "no_device"
	// AsksUnproven 은 요청의 (session, session_cc) 가 그 기기 토큰의 세션 행 · 그 행의 지금 대화가 아니다(없는 행 · 다른 기계 · 다른
	// cc - /clear 전 대화의 늦은 요청 포함). 셋을 가르지 않는다 - 남의 기계 세션 행이 있는지를 알려 주지 않는다.
	AsksUnproven AsksRefusal = "unproven"
)

// AsksProof 는 요청의 대화 증명을 잰다: 토큰의 기계 authMachine(기기 토큰이 아니면 빈 글), 요청의 세션 행 row(found 가 거짓이면 원장에
// 없다), 요청이 밝힌 대화 cc. 순수 함수다. 세션 행이 그 토큰의 기계 것이고 그 행의 **지금** cc 가 밝힌 cc 와 같을 때만 선다 - 쓰기의
// 대화 증명(WriterOf)은 지난 cc 를 Past 로 받아 관문이 거르지만, 읽기는 그 대화의 몫을 다른 대화(같은 행을 이어받은 /clear 뒤 대화)에
// 내주지 않도록 지금 대화만 받는다.
func AsksProof(authMachine string, row CardSession, found bool, cc string) AsksRefusal {
	switch {
	case authMachine == "":
		return AsksNoDevice
	case !found || row.Machine != authMachine || cc == "" || row.CC != cc:
		return AsksUnproven
	}
	return ""
}

// PastAsksProof 는 옛 대화 역조회(GET /api/v1/asks?for_cc=)의 증명을 잰다: 토큰의 기계 authMachine(기기 토큰이 아니면 빈 글), 옛 대화 cc 가
// 그 기계의 대화였나 mine(store.MachineConversationIn). 순수 함수다. 기기 토큰이고 그 기계의 대화일 때만 선다 - 다른 기계의 대화 · 원장에
// 없는 대화를 가르지 않는다(AsksUnproven 하나 - 남의 기계 대화가 있는지를 알려 주지 않는다).
//
// ★ AsksProof 와 다른 점은 「지금 대화」를 요구하지 않는 것 하나다: 역조회의 대상은 /clear 로 이미 끝난 대화라 세션 행의 지금 cc 가 아니다.
// 그래서 몫 읽기만 허락한다(쓰기 · 채팅 답 · 전달 보고는 AsksProof).
func PastAsksProof(authMachine string, mine bool, cc string) AsksRefusal {
	switch {
	case authMachine == "":
		return AsksNoDevice
	case cc == "" || !mine:
		return AsksUnproven
	}
	return ""
}

// AskPlace 는 열린 물음 후보 카드 하나가 asks 의 어느 목록 후보인가다.
type AskPlace string

const (
	AskNone  AskPlace = ""      // 싣지 않는다(다른 대화 몫 · 차례 밖 · 사람 상태가 물음이 아님)
	AskOpen  AskPlace = "open"  // 이 대화가 물은 열린 차례, 아직 답 없음(status:human)
	AskQueue AskPlace = "queue" // 받을 세션 없음 · 조용함으로 열린 차례, 아직 답 없음 - 대기열 판정(HandoffFit)이 서면 queue_takeable
)

// AskPlaceOf 는 부른 대화가 그 카드를 pick 한다면의 관문 판정 v(AskerGate, Op 는 GatePick)와 카드 꼬리표 labels 로 카드의 asks 자리를
// 낸다. 순수 함수다. 이 대화 몫은 InboxShare 가 ShareMine 인 것뿐이다 - 수신함이 보이는 몫(mine)과 같은 집합이다. 대기열(v.Queued)
// 카드는 대기열 판정을 부르는 쪽이 따로 잰다(이 함수는 「아직 답 없음」만 거른다). 답한 카드(최근 고름)는 여기서 가르지 않는다 - 카드가
// 닫혀도 실려야 해서 부르는 쪽이 카드의 마지막 물은 차례에 같은 몫(InboxShare)을 따로 묻는다.
func AskPlaceOf(v GateVerdict, labels []string) AskPlace {
	if HumanState(labels) != StatusHuman {
		return AskNone
	}
	switch {
	case InboxShare(v) == ShareMine:
		return AskOpen
	case v.Queued():
		return AskQueue
	}
	return AskNone
}

// ChosenRecent 는 고른 보기 chosen(이 차례의 고르기 - 없으면 빈 글)이 고른 때 at 으로 지금 now 의 recent_chosen 창 안인가다. 순수 함수다.
// 고른 때가 지금 뒤(시계 어긋남)여도 창 안으로 본다 - 늦게 찍힌 고름을 「오래됨」으로 버리지 않는다.
func ChosenRecent(chosen string, at, now time.Time) bool {
	return chosen != "" && !at.IsZero() && now.Sub(at) < AskChosenWindow
}

// OptsHash 는 보기 목록(선택: 줄의 원문, 적힌 순서)의 지문이다. 순수 함수다. 보기 하나의 글자 · 순서 · 개수가 바뀌면 바뀐다 - 정산이
// 사람이 본 보기와 지금 보기를 맞대는 값이다(글자 순번 「A」 · 「첫째」는 순서로 맞추므로 순서도 지문에 든다). 원소마다 길이를 앞에 붙여
// 「a|b」와 「a」「b」를 가른다. 빈 목록도 지문이 있다.
func OptsHash(options []string) string {
	h := sha256.New()
	var n [8]byte
	for _, o := range options {
		binary.BigEndian.PutUint64(n[:], uint64(len(o)))
		h.Write(n[:])
		h.Write([]byte(o))
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// CandidateTokenOK 는 채팅 답 후보 토큰의 꼴인가다: 「c」 뒤 소문자 16진 8자(hash(cc, seq, 카드, 차례, 보기 집합)의 앞자리 - 클라이언트가
// 짓는다). 순수 함수다. 서버는 토큰을 짓지 않고 꼴만 재 저장 · 대조한다 - 같은 꼴이어야 확인 줄에 실린 토큰을 글자 그대로 맞댈 수 있다.
func CandidateTokenOK(tok string) bool {
	if len(tok) != 9 || tok[0] != 'c' {
		return false
	}
	for _, r := range tok[1:] {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}
