package judge

import (
	"regexp"

	"github.com/kweiza/flightdeck/internal/model"
)

// 넘겨받기(pick --take)의 자격 판정이다 - 같은 창의 다음 방문이 앞 방문 대화의 선점을 넘겨받아도 되는가. 재료(TakeFacts)는 store 가 쓰기 잠금
// 안에서 읽고(Tx.TakeFacts), 판정은 이 파일의 순수 함수 하나(TakeVerdict)다. 쓰기 · 배너 · 거절 한 줄이 모두 이것을 부른다.
//
// ★ 순서는 순번(seq)으로만 잰다. 순번은 원장이 쓰기 잠금 안에서 하나씩 올려 내는 값이라 순번 순서가 커밋 순서다. 시각 칸(entered_at 등)은
// 재료에 없다 - 잠금 전에 잡은 시각 · 같은 마이크로초의 두 쓰기로 판정이 갈리지 않는다.
// ★ 끝 관측(종료 훅 · 프로세스 사라짐)은 재료에 없다 - 끝은 표시 · 계측이지 자격이 아니다.
// ★ 요청 쪽의 주체(기기 토큰) · 요청 카드의 계정 · 기기 · 대화 공개 · 프로젝트 범위는 이 판정 앞의 관문이다(D0 의 OwnerWriter · 범위 관문).
//   이 판정은 그 뒤의 창 · 방문 줄(A5 · A6)과 쥔 쪽 줄(C1 ~ C7)이다.

// WindowIDShape 는 창 식별의 정규형이다(클라이언트가 하네스 pid · 시작 시각으로 짓는 해시 - "w" + 16진 16자).
var WindowIDShape = regexp.MustCompile(`^w[0-9a-f]{16}$`)

// WindowProof 는 요청이 댄 창 · 증표를 원장의 창 행에 맞댄 결과다.
type WindowProof int

const (
	// WindowUnknown 은 원장에 그 (기계, 창) 행이 없거나 요청이 창을 안 댔다(no_window).
	WindowUnknown WindowProof = iota
	// WindowRevoked 는 그 창이 폐기됐다(증명 실패 띄움 뒤 - window_unproven).
	WindowRevoked
	// WindowMismatch 는 창 행은 살아 있는데 증표가 없거나 틀리다(window_unproven).
	WindowMismatch
	// WindowProven 은 증표가 그 창 행의 지문과 맞다.
	WindowProven
)

// Visit 는 방문 한 행의 판정 재료다(순번만 - 시각은 없다).
type Visit struct {
	Seq           int64  // entered_seq
	Window        string // 빈 글이면 증명 안 된 방문(창을 증명하지 못한 띄움 - 닫히지 않는다)
	CC            string
	LeftSeq       int64 // 0 이면 열림
	LastSignalSeq int64 // 0 이면 떠난 뒤 신호 없음(신호 · 대화를 밝힌 쓰기 - store.Tx.NoteWriteAfterLeave)
}

// Open 은 방문이 아직 닫히지 않았나다.
func (v Visit) Open() bool { return v.LeftSeq == 0 }

// TakeFacts 는 넘겨받기 판정의 재료다. 요청 쪽 R(요청 카드의 원장 대화)과 쥔 쪽 H(쥔 카드의 원장 대화)를 같은 Tx 에서 읽는다.
type TakeFacts struct {
	// RequesterOwned 는 요청 카드가 요청 주체(기기 토큰)의 계정 · 기기 것인가다.
	RequesterOwned bool
	// Window 는 요청이 댄 창의 증명 결과, WindowID 는 그 창이다.
	Window   WindowProof
	WindowID string
	// RequesterCC 는 요청 카드의 원장 대화 R 이다(요청 카드가 주체의 것일 때만).
	RequesterCC string
	// Current 는 그 창의 열린 방문이다(없으면 nil). RequesterLatest 는 R 의 최신 방문(순번 최대, 창 무관)이다.
	Current, RequesterLatest *Visit
	// RequestVisit 는 요청이 댄 방문 순번이다 - 클라이언트가 호출을 시작할 때 이 창의 증표 파일에서 읽은 그 대화의 방문(기기 신고값). 같은
	// 창이 R → H → R 로 돌아오면 첫 R 에서 보낸 늦은 요청과 둘째 R 의 새 요청은 카드 · cc · 창 증표가 모두 같다 - 이 번호만 다르다.
	// 순번은 그 창 증표 아래에서만 뜻이 있다(A5 가 증표를 먼저 잰다 - 내림 왕복 · 정리로 창 행이 새로 서면 증표가 바뀌고 기기 파일의 방문
	// 목록도 비워진다). 0 이면 댄 번호가 없다(넘겨받기 쓰기는 꼴 관문이 먼저 거절하고, 일반 선점의 넘겨받기 한 줄은 서지 않는다).
	RequestVisit int64
	// HolderOwned 는 쥔 카드가 요청 주체(기기 토큰)의 계정 · 기기 것인가다.
	HolderOwned bool
	// HolderCC 는 쥔 카드의 원장 대화 H 다. HolderLatest 는 H 의 최신 방문(그 기기)이다(없으면 nil).
	HolderCC     string
	HolderLatest *Visit
	// HolderOpenElsewhere 는 H 에게 최신 방문(HolderLatest) 말고도 아직 열린 방문이 있나다 - H 가 다른 창에서 지금 대화로 열려 있을 수
	// 있다(그 창이 아직 다른 대화를 안 받았다). 증명 안 된 방문도 센다: 닫히지 않는 그 방문은 「어느 창인지 모르는 곳에 아직 열림」이라,
	// 같은 창의 옛 훅 다시 띄움인지 다른 창에 함께 열린 것인지 원장이 가를 수 없다 - 가를 수 없으면 거절이다(정리될 때까지).
	HolderOpenElsewhere bool
}

// 넘겨받기 거절의 사유 코드다(409 take_refused 의 current.why · item.claim.fail 의 why).
const (
	TakeNoWindow       = "no_window"
	TakeWindowUnproven = "window_unproven"
	TakeNotCurrent     = "not_current"
	// TakeStaleVisit 는 요청이 댄 방문 순번이 그 창의 지금 방문이 아니라는 거절이다 - 그 대화가 이 창을 떠났다 돌아온 뒤에 도착한 앞 방문의
	// 늦은 요청이다(R → H → R). 지금 방문의 자격으로 앞 방문의 요청을 받지 않는다.
	TakeStaleVisit       = "stale_visit"
	TakeOtherDevice      = "other_device"
	TakeHolderUnseen     = "holder_unseen"
	TakeOtherWindow      = "other_window"
	TakeHolderRelaunched = "holder_relaunched"
	TakeHolderCurrent    = "holder_current"
	TakeHolderSignaled   = "holder_signaled"
	// TakeHolderOpenElsewhere 는 쥔 대화가 다른 창(또는 증명 못 한 띄움)에 아직 열려 있다는 거절이다. 그 창이 죽었어도(하네스가 끝났는데
	// 그 창이 다음 대화를 안 받았다) 원장은 그것을 모른다 - 끝 관측은 자격이 아니므로 그 방문이 정리될 때까지(창은 마지막 띄움 · 폐기에서,
	// 증명 안 된 방문은 그 띄움에서 30일) 넘겨받기는 거절이고 사람 회수가 남는다. 흔한 길이다: 터미널을 닫고 새 창에서 재개한 뒤 /clear 하면
	// 닫은 창의 마지막 방문이 열린 채라 30일 동안 이 사유다(받아들인 대가 - 2주 계측 재료가 이 사유의 거절 수다).
	TakeHolderOpenElsewhere = "holder_open_elsewhere"
)

// TakeRequester 는 요청 쪽 카드 · 창 · 방문 줄(A2 · A5 · A6)이다. 빈 글이면 통과, 아니면 사유 코드다. 순수 함수다. 쥔 선점을 보기 전에
// 재는 자리(쓰기 경로의 A 단)가 이것을 부르고, TakeVerdict 도 맨 앞에서 이것을 부른다 - 두 자리가 같은 줄을 따로 적지 않는다.
//
//	A2 요청 카드: 요청 주체의 계정 · 기기 것이다(other_device) - 창보다 먼저 잰다(남의 카드면 창 증명을 말하지 않는다).
//	A5 창: 그 (기계, 창) 행이 있고(no_window) · 폐기 안 됐고 · 증표가 맞다(window_unproven).
//	A6 현재 방문: 그 창의 열린 방문이 R 이고, R 의 최신 방문이 바로 그것이다(not_current) - R 이 다른 창에서 더 늦게 열렸거나 증명 안 된
//	   띄움으로 다시 열렸으면 이 창의 지금 대화가 아니다.
//	A7 요청의 방문: 요청이 댄 방문 순번이 그 열린 방문이다(stale_visit) - 같은 대화의 앞 방문이 보낸 늦은 요청을 가른다.
func TakeRequester(f TakeFacts) string {
	if !f.RequesterOwned {
		return TakeOtherDevice
	}
	switch f.Window {
	case WindowProven:
	case WindowUnknown:
		return TakeNoWindow
	default:
		return TakeWindowUnproven
	}
	cur, latest := f.Current, f.RequesterLatest
	if cur == nil || f.RequesterCC == "" || cur.CC != f.RequesterCC || latest == nil || latest.Seq != cur.Seq {
		return TakeNotCurrent
	}
	if f.RequestVisit != cur.Seq {
		return TakeStaleVisit
	}
	return ""
}

// TakeVerdict 는 넘겨받기의 자격이다: ok 면 넘겨받는다, 아니면 why 가 사유 코드다. 순수 함수다. 요청 쪽(TakeRequester) 다음에 쥔 쪽 줄을
// 순서대로 잰다:
//
//	C1 쥔 카드가 요청 주체의 계정 · 기기 것(other_device)
//	C2 · C3 쥔 카드의 원장 대화 H 가 있고 H 의 방문 기록이 있다(holder_unseen)
//	C4 H 의 최신 방문이 요청 창의 것(other_window - 증명 안 된 방문이면 holder_relaunched)
//	C4b H 에게 최신 방문 말고 열린 방문이 없다(holder_open_elsewhere) - H 가 W1 에 열린 채 W2 에서 재개됐다가 W2 가 /clear 한 경우,
//	    W1 의 compact 가 H 의 최신 방문을 W1 로 되돌린 뒤 W1 이 /clear 한 경우 모두 H 는 다른 창에 살아 있다. 조용하면 C7 이 못 잡는다.
//	    증명 안 된 방문(닫히지 않는다)도 센다 - 어느 창인지 가를 수 없다
//	C5 그 방문이 닫혔고 요청 창의 지금 방문(R)보다 앞에 닫혔다(holder_current)
//	C7 그 방문이 떠난 뒤 낸 신호(prompt · tool · mcp)나 대화를 밝힌 쓰기(pick · finish · leave · label · ack)가 없거나 R 의 진입보다 앞이다
//	   (holder_signaled - 쓰기도 그 대화가 살아 있다는 증거다, 안전 쪽)
//
// (C6 - 그 창이 폐기 안 됨 - 은 같은 창이라 A5 가 이미 쟀다.)
func TakeVerdict(f TakeFacts) (ok bool, why string) {
	if why := TakeRequester(f); why != "" {
		return false, why
	}
	if !f.HolderOwned {
		return false, TakeOtherDevice
	}
	hv := f.HolderLatest
	if f.HolderCC == "" || hv == nil {
		return false, TakeHolderUnseen
	}
	if hv.Window != f.WindowID {
		if hv.Window == "" {
			return false, TakeHolderRelaunched
		}
		return false, TakeOtherWindow
	}
	if f.HolderOpenElsewhere {
		return false, TakeHolderOpenElsewhere
	}
	cur := f.Current
	if hv.Open() || hv.LeftSeq > cur.Seq {
		return false, TakeHolderCurrent
	}
	if hv.LastSignalSeq != 0 && hv.LastSignalSeq >= cur.Seq {
		return false, TakeHolderSignaled
	}
	return true, ""
}

// TakeNotPredecessor 는 넘겨받기 거절 사유 why 가 「그 선점은 이 창의 앞 대화 것이 아니다」인가다 - 쥔 카드가 이 계정 · 기기 것이 아니거나
// (other_device), 쥔 대화가 이 창을 떠난 뒤 다른 창 · 창을 증명 못 한 띄움에서 다시 열렸다(other_window · holder_relaunched). /clear 뒤
// 배너(service 의 predecessorClaims)는 이 선점을 말하지 않는다 - 다른 기기 · 다른 계정의 선점을 알리지 않고, 다른 곳에서 다시 열린 대화는
// 이 창의 앞 대화가 아니다. holder_relaunched 의 증명 안 된 띄움은 이 창의 옛 훅 다시 띄움일 수도 있다 - 원장이 어느 창인지 가를 수 없지만
// 그 대화는 지금 살아 있으므로(가를 수 없으면 거절 - C4 와 같은 쪽) 앞 대화로 말하지 않는다. 그 밖의 거절(다른 창에 아직 열림 · 떠난 뒤
// 신호 …)은 이 창의 앞 대화가 맞으니 배너가 넘겨받기 대신 그 사유를 낸다(TakeRefusal 의 사유 - 처방의 회수 명령은 싣지 않는다,
// mcpsrv.PredecessorClaimsLines). 순수 함수다.
func TakeNotPredecessor(why string) bool {
	switch why {
	case TakeOtherDevice, TakeOtherWindow, TakeHolderRelaunched:
		return true
	}
	return false
}

// TakeOutOfScope 는 /clear 뒤 배너(service 의 predecessorClaims)만 쓰는 표시 사유다: 넘겨받기 판정(TakeVerdict)은 서는데 그 선점의
// 프로젝트가 이 카드의 범위(자기 프로젝트 · 워크스페이스 명부 - 쓰기 경로의 A4 범위 관문) 밖이라, 이 카드로 친 넘겨받기는 범위 관문에서
// 거절된다. 쓰기 경로의 거절 코드가 아니다(쓰기의 A4 거절은 워크스페이스 관문의 오류 그대로다). 배너는 그 프로젝트 디렉토리에서 칠 명령으로
// 따로 낸다.
const TakeOutOfScope = "out_of_scope"

// 요청 쪽 앞 관문의 사유 코드다(쓰기 경로의 A1 · A3 - TakeVerdict 재료 앞). nothing_to_take 는 넘겨받을 선점이 없는 거절이다(409 의 코드 자체).
const (
	TakeNotDevice   = "not_device"
	TakeUndisclosed = "undisclosed"
	TakePast        = "past"
	TakeNothing     = "nothing_to_take"
)

// TakeOneItem 은 넘겨받기를 다른 갈래와 섞은 호출의 거절 사유다(CLI `fd pick --take` 와 MCP `pick(take: true)` 가 같은 글을 쓴다) - 항목 없는
// take 가 추천으로, leave 와 함께 온 take 가 반납으로 내려가지 않게 다른 갈래보다 먼저 거른다.
const TakeOneItem = "넘겨받기(take)는 항목 하나를 지목해서만 한다 - 추천 · 묶음 · 반납 · 회수 사유와 섞지 않는다"

// TakeWriter 는 요청 쪽 앞 관문 A1 · A3 이다: 주체가 기기 토큰이고(not_device), 요청이 대화를 밝혔고(undisclosed), 그 대화가 요청 카드의
// 원장 대화다(past - /clear 전 대화의 늦은 요청). 빈 글이면 통과다. 순수 함수다. 넘겨받기 쓰기 경로와 일반 pick 409 의 넘겨받기 한 줄이 이
// 하나를 지난 뒤 TakeVerdict 를 부른다.
func TakeWriter(device bool, w GateWriter) string {
	switch {
	case !device:
		return TakeNotDevice
	case w.Conv == nil || w.Unproven:
		return TakeUndisclosed
	case w.Past:
		return TakePast
	}
	return ""
}

// ReclaimLine 은 넘겨받기가 서지 않을 때의 처방 「사람 회수(조건): `<명령>`.」이다 - 서버의 거절(TakeRefusal)과 클라이언트가 보내기 전에
// 멈춘 거절(증표 없음 · 옛 서버), 보드의 앞 대화 카드 줄이 같은 글을 쓴다. 조건이 명령 앞에 선다(ReclaimUnconditioned - 명령만 떼어 읽는
// 쪽도 조건을 먼저 지난다). 명령은 ReclaimCommand 하나가 짓는다. 순수 함수다.
func ReclaimLine(project, item string) string {
	return "사람 회수(" + ReclaimOnlyWhenGone + "): `" + ReclaimCommand(project, item) + "`."
}

// TakeRefusalText 는 넘겨받기 거절 하나의 글이다. Reason 은 무엇이 막았나(한 줄), Lead 는 사람 회수 앞의 처방(그 사유에만 맞는 길 - 비면
// 없음), Reclaim 은 사람 회수 한 줄(ReclaimLine - 비면 회수가 처방이 아니다)이다. 넘겨받기 거절(409)은 Guidance(둘 다)를, 묻지 않은 /clear 뒤
// 배너는 Lead 만 쓴다(회수 명령을 싣지 않는다) - 두 자리가 같은 글에서 나온다.
type TakeRefusalText struct {
	Reason, Lead, Reclaim string
}

// Guidance 는 거절의 처방 전체다: Lead 와 Reclaim 을 「아니면」으로 잇는다(하나만 있으면 그것). 순수 함수다.
func (r TakeRefusalText) Guidance() string {
	switch {
	case r.Lead == "":
		return r.Reclaim
	case r.Reclaim == "":
		return r.Lead
	}
	return r.Lead + ". 아니면 " + r.Reclaim
}

// TakeRefusalOf 는 넘겨받기 거절 사유 why 의 글이다. 칠 명령은 project · item 으로 짓는다(사람 회수는 holder_open_elsewhere 줄에도 싣는다 - 흔한
// 길 「터미널을 닫고 새 창에서 재개 → /clear」의 처방이 곧 사람 회수다). 순수 함수다.
func TakeRefusalOf(why, project, item string) TakeRefusalText {
	reclaim := ReclaimLine(project, item)
	switch why {
	case TakeNothing:
		lead := "그냥 집어라: "
		if cmd, ok := PickCommand(model.ItemRef{Project: project, Item: item}); ok {
			lead += "`" + cmd + "`."
		} else {
			lead += "`fd pick <항목>`."
		}
		return TakeRefusalText{Reason: "넘겨받을 선점이 없다 - 그 항목은 지금 아무도 쥐지 않았다", Lead: lead}
	case TakeOtherWindow:
		return TakeRefusalText{Reason: "그 선점은 이 창의 앞 대화가 아니다(다른 창에서 연 대화이거나 다른 창에서 다시 열렸다)",
			Lead: "그 대화에 묻는다", Reclaim: reclaim}
	case TakeHolderCurrent, TakeHolderRelaunched:
		return TakeRefusalText{Reason: "그 대화가 이 창의 지금 방문보다 뒤에 다시 열렸다 - 넘겨받지 않는다", Lead: "그 대화에 묻는다", Reclaim: reclaim}
	case TakeHolderSignaled:
		return TakeRefusalText{Reason: "그 대화가 이 창을 떠난 뒤 신호나 대화를 밝힌 쓰기를 냈다(다른 곳에서 살아 있거나, 이 창의 fd MCP 가 대화를 " +
			"못 따라가는 옛 판이라 옛 대화로 기록했거나, FD_SESSION 이 그 카드를 가리킨 셸이 그 카드로 썼다)",
			Lead: "살아 있으면 그 대화에 묻는다. 옛 MCP 라면 /mcp 로 다시 연결하고, FD_SESSION 셸이라면 그 셸을 닫은 뒤 이 창에서 /clear 로 새 " +
				"대화를 열면 그 대화는 적격이다(옛 신호 · 쓰기가 새 방문보다 앞선다)",
			Reclaim: reclaim}
	case TakeStaleVisit:
		return TakeRefusalText{Reason: "이 요청은 이 대화가 이 창을 떠났다 돌아오기 전의 방문에서 만든 늦은 요청이다 - 지금 방문의 자격으로 받지 않는다",
			Lead: "지금 대화에서 다시 불러라(그 대화가 이 창의 지금 대화면 새 요청은 지금 방문 번호를 싣는다). 다시 불러도 거듭 나면 이 창의 증표 " +
				"파일이 지금 방문을 못 받았다(이 대화의 띄움 응답을 놓쳤다) - 이 대화를 다시 띄워(같은 대화로 재개) 지금 방문을 받은 뒤 부른다",
			Reclaim: reclaim}
	case TakeNoWindow, TakeWindowUnproven, TakeNotCurrent:
		return TakeRefusalText{Reason: "이 창을 증명하지 못했다(옛 fd 로 띄운 창 · 증표 파일 없음 · 이 창이 폐기됨 · 이 대화가 다른 곳에서 다시 열림)",
			Reclaim: reclaim}
	case TakeHolderOpenElsewhere:
		return TakeRefusalText{Reason: "그 대화가 다른 창(또는 창을 증명 못 한 띄움)에서 아직 지금 대화로 열려 있다 - 그 창이 끝났어도 다음 대화를 받기 " +
			"전까지는 원장이 모른다", Lead: "그 창에서 이어 하거나(그 대화를 끝낼 거면 그 창에서 /clear - 창을 닫기만 하면 원장이 모른다) 그 대화에 묻는다", Reclaim: reclaim}
	case TakeHolderUnseen:
		return TakeRefusalText{Reason: "그 대화의 창 기록이 없다(옛 fd 로 연 대화 · 서버 판 내림 왕복 · 오래돼 지워짐)", Reclaim: reclaim}
	case TakeUndisclosed:
		return TakeRefusalText{Reason: "요청이 대화(session_cc)를 밝히지 않았다 - 넘겨받기는 대화를 밝힌 요청만 받는다",
			Lead: "대화를 밝히는 클라이언트(fd · 플러그인을 올린 것)로 다시 불러라."}
	case TakePast:
		return TakeRefusalText{Reason: SameCardNotOwner, Lead: SameCardNotOwnerGuidance}
	case TakeNotDevice:
		return TakeRefusalText{Reason: "넘겨받기는 계정에 묶인 기기 토큰으로만 한다", Lead: "fd login 으로 기기 토큰을 받은 기기에서 다시 불러라."}
	case TakeOtherDevice:
		return TakeRefusalText{Reason: "쥔 선점이 이 토큰의 계정 · 기기 것이 아니다 - 넘겨받기는 한 계정의 한 기기 안에서만 선다", Lead: SessionNotYoursGuidance}
	}
	return TakeRefusalText{Reason: "넘겨받기 거절(" + why + ")", Reclaim: reclaim}
}

// TakeRefusal 은 넘겨받기 거절 사유 why 의 한 줄(무엇이 막았나)과 처방 전체다(TakeRefusalOf 의 Reason · Guidance). 순수 함수다.
func TakeRefusal(why, project, item string) (reason, guidance string) {
	r := TakeRefusalOf(why, project, item)
	return r.Reason, r.Guidance()
}

// TakeNoProof 는 이 창의 증명(증표 · 그 대화의 방문)이 없어 보내지 않은 넘겨받기의 거절 사유와 처방이다(CLI · MCP 가 같은 글). why 는
// 증명이 없는 까닭이다. 순수 함수다.
func TakeNoProof(why, project, item string) (reason, guidance string) {
	return "이 창을 증명할 증표가 없다(" + why + ") - 넘겨받기를 보내지 않았다", ReclaimLine(project, item)
}
