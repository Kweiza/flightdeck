package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/store"
)

// 카드에 서브 프로젝트 고정하기(PinSubproject) - 자동 갈래(경로로 읽을 때 판정)를 사람이 이름 하나로 덮거나 풀어 자동으로 돌린다.

// 고정 쓰기의 꼴 거절(400) 코드다.
const (
	CodeSubprojectPinTarget   = "subproject_pin_target"   // 이름과 auto 가 둘 다 왔거나 둘 다 없다
	CodeSubprojectPinExpected = "subproject_pin_expected" // expected_pin 이 빈 글(자동)도 이름 꼴도 아니다
)

// 고정 쓰기의 상태 거절 코드다(아무것도 쓰기 전이다).
const (
	CodeSubprojectShadowed    = "subproject_shadowed"     // 그 이름의 정의가 명부와 겹쳐 가려졌다(409)
	CodeSubprojectPinMismatch = "subproject_pin_mismatch" // expected_pin 이 지금 고정과 다르다(409, current 를 싣는다)
)

// SubprojectPinCurrent 는 expected_pin 거절(409)이 싣는 지금 값이다: 지금 고정(null 이면 자동)과 그것으로 읽은 갈래.
type SubprojectPinCurrent struct {
	Pin        *string                `json:"pin"`
	Subproject judge.SubprojectAttach `json:"subproject"`
}

// PinIdem 은 고정 쓰기의 멱등 몫이다(api 가 미들웨어에서 받은 것을 넘긴다). Key 는 주체 범위 키 그대로(공통 멱등 표의 키), FP 는
// 요청 지문, ContentType 은 응답 꼴, TTL · Max 는 공통 표의 보존 규칙이다. Key 가 비면(서버 안 호출) 멱등 기록을 안 읽고 안 쓴다.
type PinIdem struct {
	Key, FP, ContentType string
	TTL                  time.Duration
	Max                  int
}

// PinInput 은 고정 쓰기 한 건이다. 주체는 인자가 아니라 ctx 에서 읽는다.
type PinInput struct {
	Project, ItemID string
	Name            string // 고정할 서브 프로젝트 이름(Auto 와 둘 중 하나)
	Auto            bool   // 고정을 풀어 자동으로 돌린다
	// ExpectedPin 은 있을 때만 지금 고정과 맞댄다: 빈 글은 「자동이었다」, 이름은 「그 이름으로 고정돼 있었다」.
	ExpectedPin *string
	// ExpectedDefRev 는 있을 때만 지금 서브 프로젝트 개정 머리와 맞댄다 - 화면이 본 정의(이름의 뜻)가 그 사이 바뀌었으면 409 다.
	ExpectedDefRev *int64
	SessionID      string
	Idem           PinIdem
}

// PinResult 는 고정 쓰기 한 건의 결과이자 POST 응답의 꼴이다(api 가 내고 fd 가 같은 정의로 읽는다). Before · After 가 null 이면
// 자동이다. Subproject 는 쓴 뒤의 갈래, DefRev 는 판정에 쓴 정의의 개정 머리다 - 모두 그 처리 트랜잭션의 값이다.
type PinResult struct {
	Project    string                 `json:"project"`
	Item       string                 `json:"item"`
	Before     *string                `json:"before"`
	After      *string                `json:"after"`
	Unchanged  bool                   `json:"unchanged"`
	Subproject judge.SubprojectAttach `json:"subproject"`
	DefRev     int64                  `json:"def_rev"`
	Via        string                 `json:"via"`
	SessionID  string                 `json:"session_id,omitempty"`
}

// PinOutcome 은 PinSubproject 의 반환이다. Status · Body · ContentType 은 응답 그대로(첫 처리는 200 과 Result 를 직렬화한 것, 재생은
// 첫 처리 때 같은 트랜잭션에 남긴 기록의 상태 · 바이트) - api 는 이것을 손대지 않고 낸다. Replayed 면 같은 키의 재시도를 첫 응답으로
// 접었다(그때 Result 의 갈래는 첫 처리 당시의 것이다).
type PinOutcome struct {
	Result      PinResult
	Status      int
	Body        []byte
	ContentType string
	Replayed    bool
}

// pinName 은 고정 값(빈 글 = 자동)의 응답 꼴이다(null = 자동).
func pinName(pin string) *string {
	if pin == "" {
		return nil
	}
	return &pin
}

// PinSubproject 는 카드 하나의 서브 프로젝트 고정을 바꾼다(이름으로 고정 · auto 로 풀기).
//
// 잠금 밖(쓰기 0): 꼴(400) → 인가(403 - 정의 쓰기와 같은 CanReviseSubprojects) → 세션이 그 기기의 것인가(actOnSession).
// 쓰기 트랜잭션 안(전역 잠금): 주체(401) · 인가(403) → 세션 · 대상 프로젝트 관문(subprojectSessionGate - 없는 세션 404, 명부 밖 400)
// → 같은 키의 기록이면 재생(첫 응답 바이트) · 다른 요청이면 409 → 항목(404) → 닫힌 카드의 새 고정(409 item_closed - 풀기는 받는다)
// → 정의 · 명부를 다시 읽어 대상(가려짐 409 · 없음 404) → 이미 그 값이면 unchanged(쓰기 0) → expected_pin(409) · expected_def_rev(409)
// → 고정 UPDATE · 이벤트 INSERT → 응답 바이트를 멱등 기록으로(같은 트랜잭션).
//
// ★ 판정은 모두 트랜잭션 안에서 다시 읽은 값으로 한다. 세션 · 명부 관문이 재생과 항목 판정보다 **먼저**다 - 첫 호출과 재생이 같은
// 관문을 지나, 명부에서 빠진 뒤의 같은 키가 옛 성공을 받지 못한다.
// ★ 멱등 기록은 고정 · 이벤트와 한 트랜잭션이다 - 커밋 뒤 응답을 잃은 재전송은 (그 사이 남이 고정을 바꿨어도) 첫 응답 바이트를 그대로
// 받고 값을 되돌리지 않는다. 거절은 아무것도 안 남긴다(트랜잭션이 되감긴다) - 상태에 기댄 거절이 같은 키에 굳지 않는다.
// ★ 이미 원하는 값이면 기대값 검사보다 먼저 unchanged 다 - 원하는 끝 상태가 원장에 있으면 그 요청은 이룬 것이다.
// ★ 첫 응답을 남기는 자리에서 같은 키의 기록을 만나면(잠금을 안 거친 기록이 replayPin 과 저장 사이에 들어왔다 - store.ErrIdemKeyTaken)
// 그 트랜잭션은 되감기고, 같은 판정을 처음부터 **한 번 더** 지난다: 관문을 다시 지나 승자 기록을 읽고 같은 지문이면 재생, 다르면 409
// 다. 500 으로 끝내지 않는다 - 승자가 그 키의 결과다.
func (s *Service) PinSubproject(ctx context.Context, in PinInput) (PinOutcome, error) {
	if err := shapePinInput(&in); err != nil {
		return PinOutcome{}, err
	}
	p, err := s.subprojectWriteGate(ctx, in.SessionID, "subproject-pin")
	if err != nil {
		return PinOutcome{}, err
	}
	if s.afterGate != nil {
		s.afterGate()
	}
	out, err := s.pinOnce(ctx, p, in, 0)
	if errors.Is(err, store.ErrIdemKeyTaken) {
		out, err = s.pinOnce(ctx, p, in, 1)
	}
	if err != nil {
		return PinOutcome{}, err
	}
	return out, nil
}

// pinOnce 는 PinSubproject 의 쓰기 트랜잭션 한 번이다(판정 순서는 PinSubproject 의 주석). attempt 는 몇 번째 시도인가다(시험 후크만 읽는다).
func (s *Service) pinOnce(ctx context.Context, p auth.Principal, in PinInput, attempt int) (PinOutcome, error) {
	var out PinOutcome
	err := s.st.Tx(ctx, func(t *store.Tx) error {
		p, err := s.subprojectActor(t, p)
		if err != nil {
			return err
		}
		if err := subprojectSessionGate(t, in.SessionID, in.Project); err != nil {
			return err
		}
		if done, err := replayPin(t, in, &out); done || err != nil {
			return err
		}
		it, err := t.GetItem(in.Project, in.ItemID)
		if err != nil {
			return err
		}
		if !in.Auto && (it.State == model.ItemDone || it.State == model.ItemDropped) {
			return &SubprojectConflictError{Code: "item_closed",
				Reason:   fmt.Sprintf("항목 %s 는 이미 %s 다 - 끝난 카드에는 새로 고정하지 않는다", clip(in.ItemID, 64), it.State),
				Guidance: "고정을 풀기만 할 수 있다: fd project sub pin <항목> --auto"}
		}
		src, err := t.BranchSource(in.Project)
		if err != nil {
			return err
		}
		scope := branchScope(in.Project, src)
		if err := pinTargetRefusal(scope, in); err != nil {
			return err
		}
		head, err := t.SubprojectHead(in.Project)
		if err != nil {
			return err
		}
		target, cur, via := in.Name, it.SubprojectPin, store.WriteVia(p, in.SessionID)
		unchanged := cur == target
		if !unchanged {
			if err := pinExpectRefusal(in, cur, head, it.Paths, scope, src.Defs); err != nil {
				return err
			}
			payload := store.ActorPayload(p, "", map[string]any{"item": clip(in.ItemID, 100), "before": pinName(cur),
				"after": pinName(target), "via": via})
			if err := t.SetSubprojectPin(in.Project, in.ItemID, target, in.SessionID, payload); err != nil {
				return err
			}
		}
		out.Result = PinResult{
			Project: in.Project, Item: in.ItemID, Before: pinName(cur), After: pinName(target), Unchanged: unchanged,
			Subproject: judge.AttachOf(it.Paths, target, scope), DefRev: head, Via: via,
			SessionID: in.SessionID,
		}
		if out.Body, err = json.Marshal(out.Result); err != nil {
			return fmt.Errorf("고정 응답 직렬화 실패: %w", err)
		}
		out.Status, out.ContentType = http.StatusOK, in.Idem.ContentType
		if in.Idem.Key == "" {
			return nil
		}
		if s.beforeIdemPut != nil {
			s.beforeIdemPut(attempt)
		}
		// ★ 같은 트랜잭션의 첫 응답이다 - 고정이 커밋되면 이 기록도 커밋된다. 위 replayPin 이 잠금 아래에서 「없음」을 봤는데 키가
		//   있으면 잠금 밖 기록이 끼었다(ErrIdemKeyTaken) - 덮지 않고 되감는다(PinSubproject 가 다시 판정한다).
		return t.PutIdemRecordOnce(store.IdemRecord{Key: in.Idem.Key, Fingerprint: in.Idem.FP, Status: out.Status,
			ContentType: in.Idem.ContentType, Body: out.Body}, in.Idem.TTL, in.Idem.Max)
	})
	if err != nil {
		return PinOutcome{}, err
	}
	return out, nil
}

// shapePinInput 은 고정 쓰기의 꼴이다(400, 쓰기 0). 이름은 다듬지 않는다 - 공백을 품은 이름은 이름 꼴이 아니다(정규형 하나).
func shapePinInput(in *PinInput) error {
	in.Project, in.ItemID = strings.TrimSpace(in.Project), strings.TrimSpace(in.ItemID)
	bad := func(code, reason, guidance string) error {
		return &SubprojectBadRequestError{Code: code, Reason: reason, Guidance: guidance}
	}
	switch {
	case in.Project == "":
		return &RefusedError{What: "subproject-pin", Reason: "프로젝트가 비었다", Guidance: "요청 본문의 project 를 채워라."}
	case in.ItemID == "":
		return &RefusedError{What: "subproject-pin", Reason: "고정할 항목 id 가 비었다", Guidance: "fd project sub pin <항목> <이름|--auto>"}
	case (in.Name == "") == !in.Auto:
		return bad(CodeSubprojectPinTarget, "이름과 auto 가운데 정확히 하나를 실어라",
			"고정은 fd project sub pin <항목> <이름>, 풀기는 fd project sub pin <항목> --auto 다.")
	case in.Name != "" && !judge.ValidSubprojectName(in.Name):
		return bad(CodeSubprojectName, fmt.Sprintf("이름 %q 는 서브 프로젝트 이름 꼴이 아니다", clip(in.Name, 64)),
			"소문자 · 숫자로 시작하고 소문자 · 숫자 · `-` 로 40자까지다.")
	case in.ExpectedPin != nil && *in.ExpectedPin != "" && !judge.ValidSubprojectName(*in.ExpectedPin):
		return bad(CodeSubprojectPinExpected, fmt.Sprintf("expected_pin %q 는 빈 글(자동)도 이름 꼴도 아니다", clip(*in.ExpectedPin, 64)),
			"자동이었으면 빈 글, 고정이었으면 그 이름을 실어라.")
	}
	return nil
}

// replayPin 은 같은 키의 기록이 있으면 그 첫 응답을 out 에 채우고 참이다. 키는 같은데 요청(지문)이 다르면 409 다 - 키는 요청 하나에
// 하나다. 쓰기 트랜잭션 안에서 인가 · 세션 관문을 지난 뒤에만 부른다(재생도 지금 관문을 지난다).
func replayPin(t *store.Tx, in PinInput, out *PinOutcome) (bool, error) {
	if in.Idem.Key == "" {
		return false, nil
	}
	rec, found, err := t.IdemRecord(in.Idem.Key)
	if err != nil || !found {
		return false, err
	}
	if rec.Fingerprint != in.Idem.FP {
		return true, &SubprojectConflictError{Code: CodeIdempotencyConflict,
			Reason:   "이 멱등 키는 다른 요청에 이미 쓰였다",
			Guidance: "키는 요청 1건에 하나다 - 새 키로 불러라."}
	}
	if err := json.Unmarshal(rec.Body, &out.Result); err != nil {
		return true, fmt.Errorf("고정 쓰기의 멱등 기록을 못 읽었다: %w", err)
	}
	out.Status, out.Body, out.ContentType, out.Replayed = rec.Status, rec.Body, rec.ContentType, true
	return true, nil
}

// pinTargetRefusal 은 고정할 이름이 지금 갈래로 살아 있는가다(풀기는 늘 받는다 - 복구 동작이다). 가려졌으면 409, 없으면 404 다.
func pinTargetRefusal(scope judge.SubprojectScope, in PinInput) error {
	if in.Auto {
		return nil
	}
	shadow, ok := scope.PinTarget(in.Name)
	switch {
	case ok:
		return nil
	case shadow != nil:
		why := "프로젝트 · 워크스페이스 멤버 이름과 같다"
		if shadow.Member != "" {
			why = fmt.Sprintf("범위가 워크스페이스 멤버 %q 의 자리와 겹친다", clip(shadow.Member, 64))
		}
		return &SubprojectConflictError{Code: CodeSubprojectShadowed,
			Reason:   fmt.Sprintf("서브 프로젝트 %q 는 명부와 겹쳐 가려졌다(%s) - 갈래로 쓰지 않는다", clip(in.Name, 64), why),
			Guidance: "`fd project sub ls` 로 가려진 정의를 보고 이름 · 범위를 고쳐라."}
	}
	return &SubprojectConflictError{Code: judge.SubprojectNotFound, NotFound: true,
		Reason:   fmt.Sprintf("서브 프로젝트 %q 가 정의에 없다", clip(in.Name, 64)),
		Guidance: "`fd project sub ls` 로 지금 정의를 보거나 `fd project sub set` 으로 먼저 정의해라."}
}

// pinExpectRefusal 은 화면 · 호출자가 본 값(expected_pin · expected_def_rev)이 지금과 다른가다. 바뀐 것이 있을 때만 부른다.
func pinExpectRefusal(in PinInput, cur string, head int64, paths []string, scope judge.SubprojectScope, defs []model.Subproject) error {
	if in.ExpectedPin != nil && *in.ExpectedPin != cur {
		return &SubprojectConflictError{Code: CodeSubprojectPinMismatch,
			Reason:   fmt.Sprintf("기대한 고정은 %s 인데 지금은 %s 다 - 그 사이 다른 쓰기가 있었다", pinText(*in.ExpectedPin), pinText(cur)),
			Guidance: "current 의 고정을 보고 다시 정해라.",
			Current:  &SubprojectPinCurrent{Pin: pinName(cur), Subproject: judge.AttachOf(paths, cur, scope)}}
	}
	if in.ExpectedDefRev != nil && *in.ExpectedDefRev != head {
		return &SubprojectConflictError{Code: CodeSubprojectRevMismatch,
			Reason:   fmt.Sprintf("기대한 정의 개정은 %d 인데 지금은 %d 다 - 그 사이 정의가 바뀌었다", *in.ExpectedDefRev, head),
			Guidance: "current 의 정의를 보고 다시 정해라.",
			Current:  &SubprojectCurrent{Rev: head, Subprojects: SubprojectViews(defs)}}
	}
	return nil
}

// pinText 는 고정 값의 사람 글이다.
func pinText(pin string) string {
	if pin == "" {
		return "자동"
	}
	return pin
}
