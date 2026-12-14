package judge

import "regexp"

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
	LastSignalSeq int64 // 0 이면 떠난 뒤 신호 없음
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
	TakeNoWindow         = "no_window"
	TakeWindowUnproven   = "window_unproven"
	TakeNotCurrent       = "not_current"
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
//	C7 그 방문이 떠난 뒤 낸 신호가 없거나 R 의 진입보다 앞이다(holder_signaled)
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
