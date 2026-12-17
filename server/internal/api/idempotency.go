package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/nulesc"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
)

// 멱등 — 모든 쓰기는 Idempotency-Key 를 받는다(설계 §6).
//
// ★ 키를 **필수**로 두는 이유: 없어도 되게 두면 재시도의 안전성이 클라이언트의
// 자발적 규율이 되고, 그 규율은 반드시 뒤쪽부터 빠진다. 훅은 타임아웃으로 끊고
// 다시 부르는 경로가 정상 동작이라 이 축이 없으면 신호·발자국·항목이 조용히 두 번 들어간다.

// IdemVerdict 는 키 검사 결과다. 사유를 항상 채운다. Bad 는 키가 원장에 담길 수 없는 글일 때의 거절 갈래(nulesc 의
// ErrUTF8 · ErrNUL)다 - API 는 그것을 다른 입력 거절과 같은 400(classifyInput)으로 낸다.
type IdemVerdict struct {
	OK     bool
	Reason string
	Bad    error
}

// JudgeIdempotencyKey 는 쓰기 요청의 키가 성립하는지 본다. 순수 함수다.
//
// 읽기(GET·HEAD)에는 키를 요구하지 않는다 — 재생할 부작용이 없다.
//
// ★ 세션 이전 경로(/login·/logout) 면제는 **여기 없다.** withIdempotency 가 그 경로를
// 이 함수에 닿기 전에 통째로 건너뛴다(멱등 표 begin() 자체를 안 태우려고 — 키 요구만
// 면제하면 key 가 "" 인 채로 표에 들어가 서로 무관한 요청들이 한 슬롯을 공유한다).
// 그 건너뛰기를 지우면 이 함수까지 오지만, 여기서 면제해도 이미 표에 올라간 뒤라
// 늦다 — 그래서 면제 갈래를 이 함수에 두지 않는다. 미들웨어의 그 판정이 유일한 자리다.
//
// ★ 키는 원장(멱등 표의 이름 칸)에 담기는 글이라 이름 자리의 규칙(nulesc.CheckName)을 **키 조회 · 업무 전에** 잰다.
// 깨진 UTF-8 키를 들이면 업무(판단 · 발번)는 커밋되고 따로 도는 멱등 기록만 Postgres 에서 거절돼, 재기동 뒤 같은 요청이
// 다시 실행된다. 원장에 닿는 요청 머리는 이 키 하나다(X-Request-Id 는 로그 · 응답에만, 나머지는 판정에만 쓴다).
func JudgeIdempotencyKey(method, key string) IdemVerdict {
	if !isWrite(method) {
		return IdemVerdict{OK: true, Reason: "읽기 요청이라 키를 요구하지 않는다"}
	}
	k := strings.TrimSpace(key)
	switch {
	case k == "":
		return IdemVerdict{Reason: "Idempotency-Key 헤더가 없다 — 모든 쓰기에 필요하다"}
	case len(k) > 200:
		return IdemVerdict{Reason: fmt.Sprintf("Idempotency-Key 가 %d자다 — 200자 이하여야 한다", len(k))}
	}
	if err := nulesc.CheckName(k); err != nil {
		return IdemVerdict{Reason: fmt.Sprintf("Idempotency-Key 를 원장에 담을 수 없다(%v)", err), Bad: err}
	}
	for _, r := range k {
		if unicode.IsControl(r) || r == ' ' {
			return IdemVerdict{Reason: "Idempotency-Key 에 공백이나 제어문자가 있다"}
		}
	}
	return IdemVerdict{OK: true, Reason: "키가 있다"}
}

// ScopeIdempotencyKey 는 검사를 지난 키에 그 요청 주체의 범위를 붙인다. 순수 함수다. 멱등 표(메모리 · 원장)의 키는 이 결과다.
//
// ★ 키는 클라이언트가 고르는 글이라 주체를 안 가르면, 관리자가 쓴 키를 멤버가 다시 보내 관리자 응답을 재생받고(인가를 거치지
// 않은 응답이다) 그 반대로 멤버가 먼저 쓴 키가 관리자 요청을 409 로 막는다. 재생은 핸들러 앞이라 인가 판정이 그 응답에 닿지
// 않는다 - 그래서 범위는 인가가 아니라 키 자체에서 가른다.
//
// 범위의 축은 자격증명 하나다: 기기 토큰은 (계정, 기기), 화면 세션은 (계정, 세션 지문), 부트스트랩은 그 하나. 공유 토큰과 무인증은
// 빈 범위(원문 그대로)다 - 두 갈래는 계정이 없던 옛 판의 유일한 주체라, 올리기 전에 원장에 남은 재생 기록이 올린 뒤에도 그대로
// 맞는다. 범위를 붙인 키에는 공백이 있고 검사를 지난 원문에는 공백이 없으므로(JudgeIdempotencyKey) 빈 범위 키와 범위 키는
// 겹칠 수 없다. 칸은 %q 로 싸서 계정 · 기기 이름에 무엇이 와도 경계가 흐려지지 않는다.
func ScopeIdempotencyKey(p auth.Principal, key string) string {
	switch p.Kind {
	case auth.KindDevice:
		return fmt.Sprintf("d %q %q %s", p.AccountID, p.MachineID, key)
	case auth.KindWeb:
		return fmt.Sprintf("w %q %q %s", p.AccountID, p.WebSession, key)
	case auth.KindBootstrap:
		return "b " + key
	case auth.KindShared, auth.KindAnonymous:
		return key
	}
	// 모르는 갈래는 빈 범위에 넣지 않는다 - 새 주체가 생기면 옛 주체의 재생 기록을 받는 쪽이 아니라 자기 칸에 갇히는 쪽으로 넘어진다.
	return fmt.Sprintf("? %q %q %q %s", p.Kind, p.AccountID, p.MachineID+p.WebSession, key)
}

// PersistVerdict 는 이 쓰기의 멱등 기억을 **재기동 너머로** 남길지의 판정이다.
// 사유를 항상 채운다 — 사유가 없으면 "안 남기기로 했다"와 "이 라우트를 아예 안 본다"가
// 구분되지 않고, 라우트가 하나 늘 때 조용히 뒤엣것이 된다.
type PersistVerdict struct {
	Persist bool
	Reason  string
}

// finishRoute 는 마무리 경로(POST /api/v1/items/{id}/finish · …/finish/card)인가다.
func finishRoute(seg []string) bool {
	if len(seg) < 5 || seg[0] != "api" || seg[1] != "v1" || seg[2] != "items" || seg[4] != "finish" {
		return false
	}
	return len(seg) == 5 || len(seg) == 6 && seg[5] == "card"
}

// JudgePersistIdempotency 는 라우트 하나를 판정한다. 순수 함수다.
//
// ★ 축은 하나다: **재생을 놓치면 중복이 영구히 남는가.**
//
// 메모리 표는 프로세스가 죽으면 통째로 사라진다. 그런데 그 조합이 나는 상황이
// 정확히 설계 §7 이 겨냥한 시나리오다 — 서버가 죽어 아웃박스가 쌓이고, 살아나서
// 재생이 돈다. 그때 서버는 방금 재기동해 기억이 비어 있다.
//
// 그래서 **중복이 안 지워지는 쓰기만** DB 로 내린다. 그 기록이 커밋 뒤의 따로 커밋만이면 두 커밋 사이에 죽었을 때 업무만 남으므로,
// Persist 라우트는 서비스가 업무와 같은 Tx 에 같은 키의 기록을 먼저 남긴다(api 의 sealIdem → service 의 sealCommitted). 나머지(신호·발자국·세션 열기·
// 워크스페이스·스냅숏)는 전부 upsert 라 두 번 들어와도 같은 한 행이고, 남기면
// 이득 없이 초당 오는 쓰기가 표를 채운다. 선점은 정반대 이유로 안 남긴다 —
// 응답이 **지금 상태**라 재생하면 남이 반납한 뒤에도 옛 거절이 나간다.
//
// r.Pattern 을 쓰지 않는 이유: 이 판정은 라우터 **앞**에서 필요하고, 그 시점에는
// ServeMux 가 아직 패턴을 안 채웠다. 그래서 경로 조각을 직접 본다.
func JudgePersistIdempotency(method, path string) PersistVerdict {
	if !isWrite(method) {
		return PersistVerdict{Reason: "읽기 요청이라 재생할 부작용이 없다"}
	}
	seg := pathSegments(path)
	post := strings.EqualFold(strings.TrimSpace(method), http.MethodPost)

	switch {
	// REST 등록도 미들웨어는 **안 남긴다** - 업무 트랜잭션이 멱등 정본이다(service.AddAsk 의 TxIdem, 보드의 새 카드와 같은 길).
	case post && len(seg) == 3 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "items",
		post && len(seg) == 4 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "items" && seg[3] == "card":
		return PersistVerdict{
			Reason: "카드 · 알림과 멱등 기록을 한 트랜잭션에 쓴다 - 커밋 뒤의 미들웨어 기록으로는 재기동 틈의 같은 키 재시도가 첫 201 대신 " +
				"(project,id) 중복 거절을 받고, 그사이 카드를 옮겼으면 옛 좌표에 카드와 알림이 다시 선다"}

	// 카드 칸 마무리(…/finish/card)는 같은 쓰기의 다른 입구다 - 같은 영속 정책(finishRoute 한 자리).
	case post && finishRoute(seg):
		return PersistVerdict{Persist: true,
			Reason: "종료는 판단 저장과 후속 항목 등록을 함께 한다 — 판단은 추가 전용이라 중복이 안 지워진다. 서비스가 같은 키의 " +
				"기록을 업무 Tx 에 먼저 남기고(sealCommitted) 커밋 뒤 이 기록이 그것을 다 지은 응답으로 갈아 끼운다"}

	// 사람 동작(REST /act · 서버 보드의 /ui/act)과 보드의 새 카드(/ui/add)도 미들웨어는 **안 남긴다** - 업무 트랜잭션이 멱등 정본이다
	// (service.HumanAct · AddAsk - 카드 부모와 같은 TxIdem). 판단은 추가 전용이고 새 카드의 id 는 서버가 요청마다 지어 PK 가 두 번째
	// 등록을 못 막으므로 중복이 영구히 남는 쓰기인데, 미들웨어 기록은 커밋 뒤라 그 사이 재기동이 끼면 같은 키의 재시도가 하나 더 쓴다.
	// 표시 축(/ui/project-view)은 값 쓰기라 /actions/project-view 와 같이 메모리 표다(기본 가지).
	case post && len(seg) == 5 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "items" && seg[4] == "act",
		post && len(seg) == 2 && seg[0] == "ui" && seg[1] == "act":
		return PersistVerdict{
			Reason: "사람 동작의 노트(판단) · 꼬리표와 멱등 기록을 한 트랜잭션에 쓴다 - 커밋 직후 재기동이 끼어도 같은 키의 재시도가 첫 " +
				"응답을 받는다. 미들웨어 기록은 커밋 뒤라 그 틈을 못 막고, 재생 앞의 지금 주체 · 담당자 관문을 못 지난다"}

	// 담당자 바꾸기(REST assign · 화면 /ui/assign)도 미들웨어는 **안 남긴다** - 업무 트랜잭션이 멱등 정본이다(service.Assign 의 TxIdem).
	case post && len(seg) == 5 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "items" && seg[4] == "assign",
		post && len(seg) == 2 && seg[0] == "ui" && seg[1] == "assign":
		return PersistVerdict{
			Reason: "담당자 · 알림과 멱등 기록을 한 트랜잭션에 쓴다 - 메모리 기록이었을 때는 재기동 뒤 같은 키의 재시도가 다시 돌아, 그 " +
				"사이 남이 바꾼 담당자를 되돌리고 알림을 하나 더 냈다. 재생 앞의 지금 주체 관문(처음 처리가 본 담당자)도 서비스가 잰다"}

	case post && len(seg) == 2 && seg[0] == "ui" && seg[1] == "add":
		return PersistVerdict{
			Reason: "새 카드와 멱등 기록을 한 트랜잭션에 쓴다 - id 를 서버가 요청마다 지어 PK 가 두 번째 등록을 못 막으므로, 커밋 뒤의 " +
				"미들웨어 기록으로는 재기동 틈의 재시도가 카드를 하나 더 만든다"}

	// 보드의 회수 셋도 미들웨어는 **안 남긴다** - 업무 트랜잭션이 멱등 정본이다(service.Reclaim · ReleaseLane · DropItem 의 TxIdem).
	case post && len(seg) == 2 && seg[0] == "ui" && (seg[1] == "reclaim" || seg[1] == "lane-release" || seg[1] == "drop"):
		return PersistVerdict{
			Reason: "회수 · 폐기와 멱등 기록을 한 트랜잭션에 쓴다 - 회수의 둘째 호출은 「이미 없다」로 거절되므로, 커밋 뒤의 미들웨어 " +
				"기록으로는 재기동 틈의 같은 키 재시도가 성공을 실패로 받는다. 재생 앞의 지금 주체 회수 판정도 서비스가 잰다"}

	// 서브 프로젝트 쓰기(REST · 갈래 관리 화면의 /ui/subprojects)는 개정(추가 전용)을 남기지만 **일부러 안 남긴다** - 개정 행에 멱등 키 · 지문을 같은 트랜잭션으로 쓰므로 그
	// 행이 재기동을 넘는 정본이다(KeepIdemResponse 도 이 라우트의 응답을 메모리 표에조차 안 남긴다).
	case post && len(seg) == 5 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "projects" && seg[4] == "subprojects",
		post && len(seg) == 2 && seg[0] == "ui" && seg[1] == "subprojects":
		return PersistVerdict{
			Reason: "개정 행이 멱등 기록이다 - 같은 트랜잭션에 키 · 지문을 써서 커밋 직후 재기동이 끼어도 같은 키의 재시도가 " +
				"두 번째 개정을 못 만든다. 미들웨어 기록은 커밋 뒤라 그 틈을 못 막는다"}

	// 카드 고정도 미들웨어는 **안 남긴다** - 서비스가 고정 · 이벤트와 같은 업무 트랜잭션에서 첫 응답 바이트를 공통 표에 남기고, 같은
	// 키의 재시도는 지금 관문(세션 · 명부)을 지난 뒤 그 바이트를 낸다.
	case post && len(seg) == 5 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "items" && seg[4] == "subproject":
		return PersistVerdict{
			Reason: "고정과 멱등 기록을 한 트랜잭션에 쓴다 - 커밋 직후 재기동이 끼어도 같은 키의 재시도가 첫 응답을 받는다. " +
				"미들웨어 기록은 커밋 뒤라 그 틈을 못 막고, 재생 앞의 세션 · 명부 관문을 못 지난다"}

	// 카드 부모도 같다(업무 트랜잭션이 멱등 정본 - service.SetItemParent).
	case post && len(seg) == 5 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "items" && seg[4] == "parent":
		return PersistVerdict{
			Reason: "부모 칸 · 기록과 멱등 기록을 한 트랜잭션에 쓴다 - 커밋 직후 재기동이 끼어도 같은 키의 재시도가 첫 응답을 받는다. " +
				"미들웨어 기록은 커밋 뒤라 그 틈을 못 막고, 재생 앞의 계정 · 세션 관문을 못 지난다"}

	// 보드의 저장된 보기 · 탭 자리도 미들웨어는 **안 남긴다** - 업무 트랜잭션이 멱등 정본이다(service.ReviseView · SetViewPrefs 의 TxIdem).
	case post && len(seg) == 2 && seg[0] == "ui" && (seg[1] == "views" || seg[1] == "view-prefs"):
		return PersistVerdict{
			Reason: "보기와 멱등 기록을 한 트랜잭션에 쓴다 - 보기 id 를 서버가 요청마다 지어 PK 가 두 번째 만들기를 못 막으므로, 커밋 " +
				"뒤의 미들웨어 기록으로는 재기동 틈의 재시도가 보기를 하나 더 만든다. 재생 앞의 지금 계정 관문도 서비스가 잰다"}

	case post && len(seg) == 3 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "judgments":
		return PersistVerdict{Persist: true,
			Reason: "판단은 추가 전용이다(UPDATE·DELETE 를 트리거가 막는다) — 중복이 들어가면 되돌릴 방법이 없다. 서비스가 같은 " +
				"키의 기록을 업무 Tx 에 먼저 남기고(sealCommitted) 커밋 뒤 이 기록이 그것을 다 지은 응답으로 갈아 끼운다"}

	case post && len(seg) == 5 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "counters" && seg[4] == "next":
		return PersistVerdict{Persist: true,
			Reason: "발번은 되돌릴 수 없다 — 재생을 놓치면 같은 요청이 번호를 하나 더 태운다. 서비스가 같은 키의 기록을 업무 Tx 에 " +
				"먼저 남기고(sealCommitted) 커밋 뒤 이 기록이 그것을 갈아 끼운다"}

	// ── 랜딩 레인 둘은 **일부러 안 남긴다.** 기본 가지로 떨어뜨려도 결과는 같지만,
	//    둘 다 "왜 안 남기나"가 기본 문구와 다른 사유라 여기에 적는다. 특히 회수는
	//    판단을 하나 만드는 쓰기라, 사유가 없으면 다음 사람이 "추가 전용인데 왜 안 남기지"에
	//    답을 못 찾고 표를 넓히러 간다.
	case post && len(seg) == 3 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "landing":
		return PersistVerdict{
			Reason: "응답이 '지금 내 차례인가'라 재생하면 앞사람이 반납한 뒤에도 옛 자리가 나간다 — " +
				"선점과 같은 처지다. 메모리 표로 충분하다"}

	case post && len(seg) == 6 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "landing" &&
		seg[3] == "rows" && seg[5] == "release":
		return PersistVerdict{
			Reason: "회수는 판단을 남기지만 중복이 원리적으로 안 생긴다 — 두 번째 호출은 그 줄 행이 " +
				"이미 죽어서 거절된다. 메모리 표로 충분하다"}

	case post && len(seg) == 4 && seg[0] == "api" && seg[1] == "v1" &&
		seg[2] == "claims" && seg[3] == "leave":
		return PersistVerdict{
			Reason: "자기 반납도 판단을 남기지만 중복이 원리적으로 안 생긴다 — 두 번째 호출은 " +
				"쥔 것이 없거나 살아 있는 선점이 없어서 거절된다. 메모리 표로 충분하다"}

	case post && len(seg) == 5 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "items" && seg[4] == "take":
		return PersistVerdict{
			Reason: "넘겨받기도 판단을 남기지만 중복이 원리적으로 안 생긴다 — 두 번째 호출은 선점이 이미 요청 카드의 것이라 " +
				"재개(쓰기 0)로 나온다. 메모리 표로 충분하다"}

	case post && len(seg) == 6 && seg[0] == "api" && seg[1] == "v1" && seg[2] == "items" &&
		seg[4] == "claim" && seg[5] == "release":
		return PersistVerdict{
			Reason: "선점 회수도 판단을 남기지만 중복이 원리적으로 안 생긴다 — 두 번째 호출은 " +
				"살아 있는 선점이 없어서 거절된다. 메모리 표로 충분하다"}
	}
	return PersistVerdict{
		Reason: "중복이 영구히 남지 않는 쓰기다(upsert 이거나 응답이 지금 상태다) — " +
			"메모리 표로 충분하고, 남기면 이득 없이 표만 큰다"}
}

// pathSegments 는 이스케이프된 경로를 빈 조각 없이 자르고 조각마다 푼다. 순수 함수다.
//
// 문자열 접두 검사(strings.HasPrefix)를 쓰지 않는 이유: `/api/v1/itemsXYZ` 가
// `/api/v1/items` 로 읽히는 것을 원리적으로 막지 못한다. 경계는 구조로 잡는다.
//
// ★ 자르기가 풀기보다 먼저다(mux 와 같은 순서). 푼 경로를 자르면 `/` 를 품은 항목 id(`a%2Fb`)가 마디 둘이 되어 그 카드의 쓰기만
// 판정 밖(메모리 표)으로 떨어진다 - 재기동 뒤의 재시도가 판단을 두 번 남긴다. 못 푸는 조각은 받은 글자 그대로다.
func pathSegments(escaped string) []string {
	var out []string
	for _, s := range strings.Split(escaped, "/") {
		if s == "" {
			continue
		}
		if u, err := url.PathUnescape(s); err == nil {
			s = u
		}
		out = append(out, s)
	}
	return out
}

// isWrite 는 부작용이 있는 메서드인지 본다.
func isWrite(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	default:
		return false
	}
}

// Fingerprint 는 "같은 요청인가"를 판정할 지문이다. 순수 함수다.
//
// 메서드·경로·본문 셋을 전부 넣는다. 키만 보면 클라이언트가 키를 재사용했을 때
// **다른 요청에 남의 응답을 돌려주게 된다** — 그것이 이 축의 유일한 위험이다.
//
// 메서드와 경로는 받은 글자 그대로다(경로는 이스케이프된 꼴). 같은 지문이면 mux 가 같은 라우트를 골라야 재생의 인가 재판정
// (ReplayRule)이 처음 처리와 같은 갈래로 간다 - mux 는 메서드의 대소문자를 가르므로(`patch` 는 `PATCH` 라우트가 아니다) 접어
// 넣으면 다른 라우트로 간 재시도가 관리자 쓰기의 옛 성공을 받는다.
func Fingerprint(method, path string, body []byte) string {
	h := sha256.New()
	h.Write([]byte(method))
	h.Write([]byte{0})
	h.Write([]byte(path))
	h.Write([]byte{0})
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// IdemMatch 는 같은 키로 다시 온 요청을 어떻게 할지 판정한다. 순수 함수다.
type IdemMatch struct {
	Replay   bool // 저장된 응답을 그대로 낸다
	Conflict bool // 같은 키에 다른 요청이다 — 거절한다
	Reason   string
}

// JudgeIdemMatch 는 저장된 지문과 이번 지문을 대조한다. 순수 함수다.
func JudgeIdemMatch(stored, current string) IdemMatch {
	switch {
	case stored == "":
		return IdemMatch{Reason: "이 키로 처리된 요청이 없다 — 새로 처리한다"}
	case stored == current:
		return IdemMatch{Replay: true, Reason: "같은 키에 같은 요청이다 — 저장된 응답을 그대로 낸다"}
	default:
		return IdemMatch{Conflict: true,
			Reason: "같은 Idempotency-Key 로 다른 내용의 요청이 왔다 — 키를 재사용하면 남의 응답을 받게 된다"}
	}
}

// KeepIdemResponse 는 라우트 종류 rule(ReplayRule - mux 가 이 요청에 고른 라우트)의 이 상태 응답을 멱등 표(메모리 · 원장)에 남기는가다.
// 순수 함수다.
//
//   - 5xx: 안 남긴다 — 일시 장애를 영구 응답으로 굳히면 하류가 복구된 뒤에도 같은 실패만 돌려주게 된다.
//   - 401 · 403: 안 남긴다 — 인가 거절은 아무것도 쓰지 않은 응답이고(service.CanActOnSession · 관리자 판정), 그 판정의 축(토큰 철회 ·
//     역할 · 계정 끄기)은 바뀐다. 남기면 역할을 받은 뒤의 같은 키 재시도에 옛 거절이 나가고, 거절된 쓰기 하나가 원장의 멱등 표에
//     행을 남긴다(「403 에 원장 변화 0」이 깨진다).
//   - 「아직 준비 안 됨」 거절(notReadyCodes - 계정이 없어 담당자를 못 정한 409 · 담당자로 앉힐 계정이 꺼진 409): 안 남긴다 — 아무것도
//     쓰지 않은 거절이고, 그 요청 밖의 한 동작(`fd admin bootstrap` · 계정 켜기)으로 풀린다. 남기면 그 뒤 같은 키의 재시도(훅의 고정
//     키)가 옛 409 를 재생한다. 어느 라우트의 것이든 같은 뜻이다(꼬리표 · 등록 · 담당자 쓰기가 같은 판정으로 낸다).
//   - 서브 프로젝트 쓰기 라우트(replaySubprojectWrite): 어느 응답도 안 남긴다 - 멱등은 개정 행이 정본이다(개정과 같은 트랜잭션에
//     키 · 지문을 쓴다). 미들웨어의 기록은 커밋 뒤라 그 사이 재기동이 끼면 없고, 있으면 옛 거절(지금 상태에 기댄 409 · 404 · 꼴
//     400)이나 옛 current 를 강등 뒤에도 재생한다. 같은 키의 재시도는 핸들러가 처음부터 다시 지나 개정을 찾는다.
//   - 업무 트랜잭션 멱등 라우트(txLedgerRule - 카드 고정 · 카드 부모 · 사람 동작 · 보드의 새 카드): 어느 응답도 안 남긴다 - 서비스가
//     쓰기와 같은 트랜잭션에서 성공의 바이트만 공통 표에 남긴다(거절은 저장 0 - 지금 표지를 싣는 사람 동작의 409 도, 그 요청 밖의
//     동작으로 풀리는 거절도 같은 키에 굳지 않는다). 같은 키의 재시도는 핸들러가 지금 관문을 지난 뒤 그 기록을 찾는다.
//   - 부모 판정 거절(judge.IsParentCode - 판정 표의 코드 전부: 부모 없음 · 워크스페이스 밖 · 자식 있음 · 부모를 선행으로 …): 안 남긴다 -
//     아무것도 쓰지 않은 거절이고 원장 상태에 기댄다. 남기면 부모 카드를 만든 뒤(또는 선행을 끊은 뒤) 같은 키의 재시도(CLI 의 add 는
//     본문으로 키를 고정한다)가 옛 404 · 409 를 재생한다. 어느 라우트의 것이든 같은 판정 표의 코드다.
//   - 기기 API 의 쓰기 둘(replayDeviceAPI - 세션 목록 PUT · 시도 결과 보고): 어느 응답도 안 남긴다 - 멱등은 업무가 정본이고(같은 번호 ·
//     같은 본문, 같은 임대 · 같은 끝값 → unchanged), 남긴 응답을 재생하면 철회 · 점유 바뀜 뒤에도 옛 성공이 나간다.
//   - 남의 선점 거절(409 claim_held - 어느 라우트의 것이든): 안 남긴다 - 아무것도 쓰지 않은 거절이고, 응답 글이 그 순간의 쥔 쪽 · 쥔 대화의
//     끝 관측 · 넘겨받기 한 줄(Takeable)을 싣는다. 남기면 같은 키의 재시도가 낡은 끝 줄 · 처방 · 쥔 세션을 재생하고, 쥔 쪽이 놓은 뒤에도 옛
//     거절이 나간다. 넘겨받기 거절과 같은 뜻이다 - 같은 키의 재시도는 매번 새로 판정한다.
//   - 그 밖(2xx · 다른 4xx): 남긴다.
//
// code 는 오류 응답 본문의 code 다(RecordedErrorCode, 오류 본문이 아니면 빈 글).
func KeepIdemResponse(rule replayRule, status int, code string) bool {
	switch {
	case rule == replaySubprojectWrite, rule == replayDeviceAPI, txLedgerRule(rule):
		return false
	case status >= http.StatusInternalServerError:
		return false
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		return false
	case status >= http.StatusBadRequest && (IsNotReadyCode(code) || judge.IsParentCode(code)):
		return false
	case status == http.StatusConflict && slices.Contains(service.HandoffCurrentCodes, code):
		return false // 넘겨받은 물은 세션 · 세대의 409 는 지금 상태를 싣는다 - 되넘기면 같은 요청이 선다(다시 태우기는 인계한다)
	case status == http.StatusConflict && (code == codeClaimHeld || slices.Contains(service.TakeRefusalCodes, code)):
		return false // 남의 선점 · 넘겨받기 거절은 선점 · 창 · 방문 상태에 기댄다 - 상태가 바뀌면 같은 키의 같은 요청이 선다(재생하면 옛 거절이 나간다)
	}
	return true
}

// codeClaimHeld 는 남의 선점 거절(store.ClaimHeldError)의 409 코드다 - 분류(classify)와 멱등 저장 판정(KeepIdemResponse)이 이 하나를 쓴다.
const codeClaimHeld = "claim_held"

// notReadyCodes 는 「아직 준비 안 됨」 거절의 코드다 - 원장이 그 쓰기를 받을 준비(첫 관리자 · 켜진 담당자 계정)가 되면 같은 요청이 선다.
var notReadyCodes = map[string]bool{
	service.CodeNoAssigneeAccount: true,
	service.CodeAssigneeDisabled:  true,
	// 열린 자식이 있는 부모의 새 선점 거절(단독 · 묶음 선두의 409)도 같다: 아무것도 안 쓴 거절이고 자식이 다 닫히면 같은 요청이 선다.
	// 이미 일부를 집은 묶음의 200(본문에 거절 구성원)은 이 코드가 아니라 2xx 라 남긴다 - 같은 키는 첫 부분 성공을 재생한다(재기동 너머로는
	// 서비스가 같은 바이트를 영속 공통 표에 남긴다 - service.sealPartialClaim).
	service.CodeOpenChildren: true,
	// 물은 차례 관문의 409 도 같다: 아무것도 안 쓴 거절이고 물은 대화가 조용해지면(유예 뒤) 같은 요청이 선다 - 남기면 그 뒤 같은 키의
	// 재시도가 옛 409 와 옛 current(살아 있는 끝)를 재생한다.
	service.CodeAskerOnly: true,
	// pick 대기열의 받을 대화 없음(409 asker_unfit)도 같다: 선점 앞의 거절이고 받을 대화(조정 대화)가 서면 같은 요청이 선다.
	service.CodeAskerUnfit: true,
	// 무언가 든 카드의 rekey 거절(409 rekey_holds_work)도 같다: 아무것도 안 쓴 거절이고 카드의 보유물이 풀리면 같은 요청이 선다.
	store.CodeRekeyHoldsWork: true,
	// 레인 · 줄 행을 든 카드의 비었을 때만 닫기 거절(409 session_holds_work)도 같다: 아무것도 안 쓴 거절이고 보유물이 풀리면 같은 요청이 선다.
	store.CodeSessionHoldsWork: true,
	// 미등록 프로젝트의 세션 열기 거절(409 project_unregistered)도 같다: 쓰기 0 의 거절이고 `fd project register` 뒤 같은 요청이 선다.
	service.CodeProjectUnregistered: true,
}

// IsNotReadyCode 는 code 가 「아직 준비 안 됨」 거절(notReadyCodes)인가다. 순수 함수다. CLI 의 다시 태우기가 같은 표를 읽는다 - 이
// 거절을 받은 같은 요청은 고치지 않아도 다시 보낼 수 있다(확정 거절과 다르다).
func IsNotReadyCode(code string) bool { return notReadyCodes[code] }

// RecordedErrorCode 는 응답 본문이 오류 본문(ErrorBody)이면 그 code, 아니면 빈 글이다. 순수 함수다.
func RecordedErrorCode(body []byte) string {
	var b ErrorBody
	if json.Unmarshal(body, &b) != nil {
		return ""
	}
	return b.Error.Code
}

// ReplaySessionWrite 는 멱등 재생 전에 다시 잴 세션 몫의 쓰기다. 순수 함수다. 세션을 부르지 않는 요청이면 거짓이다.
//
// 세션을 부르는 쓰기는 둘 중 하나로 세션을 댄다(ownership_test 의 감사와 같은 축): 경로 /api/v1/sessions/{id}… 이거나 본문 최상위
// session_id. PATCH /api/v1/sessions/{id} 는 세션 상태 쓰기라 상태 · 사유를 함께 싣는다 - 닫기(done)는 사람 동작의 판정을 탄다
// (service.AuthorizeSessionWrite 가 SetState 와 같은 판정을 부른다). 본문을 못 읽으면 경로만 본다.
func ReplaySessionWrite(method, path string, body []byte) (service.SessionWrite, bool) {
	var b struct {
		SessionID string `json:"session_id"`
		State     string `json:"state"`
		Why       string `json:"why"`
	}
	_ = json.Unmarshal(body, &b) // 못 읽는 본문은 처음 처리 때 400 이었다 - 저장된 400 의 재생에 잴 것이 없다
	const prefix = "/api/v1/sessions/"
	if rest, ok := strings.CutPrefix(path, prefix); ok && rest != "" {
		id, sub, _ := strings.Cut(rest, "/")
		if id == "" {
			return service.SessionWrite{}, false
		}
		w := service.SessionWrite{SessionID: id}
		if sub == "" && method == http.MethodPatch {
			w.State, w.Why = model.SessionState(b.State), b.Why
		}
		return w, true
	}
	if b.SessionID != "" {
		return service.SessionWrite{SessionID: b.SessionID}, true
	}
	return service.SessionWrite{}, false
}

// idemEntry 는 키 하나의 처리 상태다.
//
// done 채널이 있는 이유: 같은 키의 요청이 **동시에** 오면 뒤엣것이 앞엣것의
// 결과를 기다려야 한다. 안 기다리면 둘 다 처리로 들어가 멱등이 깨진다.
//
// settled 는 이 자리를 잡은 요청이 원장 조회(begin 의 ledgerVerdict)를 마치고 키의 임자로 섰다는 표식이다 - 닫히기 전의 자리는 임시
// 선점이라, 지문이 다른 뒤 요청은 그것만으로 충돌을 확정하지 않고 기다린다(claim 의 ★). 임자가 못 되면(abandon) done 이 닫힌다.
type idemEntry struct {
	fingerprint string
	done        chan struct{}
	settled     chan struct{}
	closeOnce   sync.Once // 결과 확정은 한 번뿐이다. 두 번 닫으면 그 자리에서 서버가 죽는다
	at          time.Time

	status int
	body   []byte
	ctype  string
	cached bool // KeepIdemResponse 가 거짓인 응답(5xx · 401 · 403 · 준비 안 됨 · 사람 동작의 지금 표지 409)은 저장하지 않는다
}

// idemStore 는 키 → 결과 표다. **두 층이다.**
//
//	메모리 — 전부. 같은 프로세스 안의 재시도와 동시 요청을 여기서 접는다
//	DB     — 중복이 영구히 남는 쓰기만(JudgePersistIdempotency 가 고른다)
//
// 앞 판은 메모리 하나뿐이었고, 그 주석은 "재기동하면 비는 것이 옳다"고 적혀 있었다.
// 그 판단이 틀렸다: 재기동 직후가 바로 클라이언트 아웃박스 재생이 도는 순간이고,
// 판단은 추가 전용이라 그때 들어간 중복은 되돌릴 수 없다.
type idemStore struct {
	mu      sync.Mutex
	entries map[string]*idemEntry
	ttl     time.Duration
	max     int
	now     func() time.Time

	// db 가 nil 이면 메모리 전용으로 돈다(시험이 그 축을 대조로 쓴다).
	db  idemBacking
	log *slog.Logger

	// seam 은 시험의 끼움 자리다(idemSeam 의 자리마다 부른다). 운영에서는 nil 이다.
	seam func(idemSeam)
}

// idemSeam 은 시험이 경합을 끼우는 자리다(idemStore.seam).
type idemSeam int

const (
	seamBeforeClaim   idemSeam = iota // begin 이 메모리 키를 잡기 직전
	seamClaimed                       // begin 이 메모리 키를 잡은 뒤 · 원장 조회 전(임시 선점)
	seamAwaitHolder                   // claim 이 원장 조회를 마치지 않은 다른 지문의 자리를 기다리기 직전
	seamBeforePersist                 // finish 가 영속 기록을 남기기 직전(업무는 커밋됐고 자리는 아직 쥐고 있다)
)

func (s *idemStore) at(p idemSeam) {
	if s.seam != nil {
		s.seam(p)
	}
}

// idemBacking 은 멱등 기록의 영속 계층이다.
//
// 인터페이스로 둔 이유는 시험이 **실패하는 저장소**를 끼울 수 있어야 하기 때문이다 —
// 저장이 실패했을 때 요청을 죽이지 않고 사유를 남기는지, 조회가 실패했을 때 쓰기 0 으로 거절하는지가
// 이 계층의 규율이고, 실물 DB 로는 그 축을 만들 수 없다.
type idemBacking interface {
	GetIdemRecord(ctx context.Context, key string) (store.IdemRecord, error)
	PutIdemRecord(ctx context.Context, r store.IdemRecord, ttl time.Duration, max int) error
	// SubprojectIdemTaken 은 서브 프로젝트 개정 원장에 그 키(idemKeyDigest)가 남았는가다 - 키 이름 공간을 나눠 쓰는 다른 원장이다.
	SubprojectIdemTaken(ctx context.Context, keyDigest string) (bool, error)
}

// idemRoute 는 begin 이 이 요청의 키를 어느 원장과 맞대는가다. 키 이름 공간은 주체마다 **하나**다 - 같은 주체의 키 K 가 어느
// 원장에서 쓰였든 다른 라우트의 K 는 충돌(409)이다.
//
//   - 공통 원장(메모리 · 영속 idempotency 표): 모든 라우트가 메모리 키를 **잡은 뒤** 둘 다 본다. 영속 표에는 미들웨어가 커밋 뒤에
//     남기는 라우트(persist)의 응답과 카드 고정 라우트(txLedger)가 업무 트랜잭션에서 남긴 첫 응답이 함께 산다.
//   - 서브 프로젝트 개정 원장(revision 행의 idem_key): 그 밖의 라우트가 **키를 잡은 뒤** 본다.
//
// ★ 다른 원장은 양쪽 모두 키를 잡은 **뒤에** 본다(begin 의 주석). 거절용 조회의 오류는 「없음」이 아니다 - 쓰기 0 으로 거절한다
// (errIdemLookup).
type idemRoute struct {
	persist  bool // 응답을 영속 표에 남긴다(JudgePersistIdempotency)
	revision bool // 멱등 정본이 서브 프로젝트 개정 행이다(replaySubprojectWrite)
	// txLedger 는 멱등 기록을 서비스가 업무 트랜잭션에서 영속 공통 표에 남기고 읽는 라우트다(txLedgerRule). begin 은 이
	// 라우트의 같은 지문 기록을 **재생하지 않고** 핸들러로 넘긴다 - 여기서 재생하면 서비스의 세션 · 명부 관문을 건너뛴다. 다른 지문은
	// 여기서도 충돌이다(재생이 아니라 거절이라 관문과 무관하다).
	txLedger bool
	// boardNS 는 보드 이름 공간의 화면 쓰기(회수 셋 · 부모 묶기 · 저장된 보기 · 탭 자리)다 - 서비스가 기록을 BoardIdemKey 이름 공간에 남기고 읽는다. 그 밖의
	// 라우트는 그 이름 공간에 같은 키가 있으면 충돌이다(ledgerVerdict).
	boardNS bool
	// rule 은 이 라우트의 재생 갈래다 - 영속 기록을 재생하기 전에 같은 저장 판정(KeepIdemResponse)을 다시 잰다(ledgerVerdict).
	rule replayRule
}

// idemRouteOf 는 미들웨어가 고른 라우트 종류와 영속 판정에서 idemRoute 를 짓는다(begin 의 입력).
func idemRouteOf(pv PersistVerdict, rule replayRule) idemRoute {
	return idemRoute{persist: pv.Persist, revision: rule == replaySubprojectWrite, txLedger: txLedgerRule(rule),
		boardNS: rule == replayUIRecover || rule == replayUIParent || rule == replayUIView || rule == replayHandoff, rule: rule}
}

// BoardIdemKey 는 보드 이름 공간 화면 쓰기(회수 셋 /ui/reclaim · /ui/lane-release · /ui/drop, 부모 묶기 /ui/parent, 저장된 보기 /ui/views ·
// /ui/view-prefs)의 업무 Tx 멱등 기록 키다 - 주체 범위 키(ScopeIdempotencyKey) 앞에 이름 공간 "rc " 를 붙인다. 순수 함수다. 접두는
// 회수 셋이 처음 쓴 그대로다(이미 남은 회수 기록이 그대로 읽힌다).
//
// ★ 왜 따로 두나(섞인 판): 그 라우트가 없는 옛 판의 미들웨어는 모르는 경로의 쓰기라도 공통 표에서 **주체 범위 키 그대로** 같은 지문
// 기록을 찾으면 라우팅 전에 재생한다(그 경로는 화면 Fallback 이라 replayAsIs - 대상 재인가가 없다). 새 판의 회수 성공이 옛 판으로 내린
// 뒤 강등된 주체의 같은 키 재시도에 그대로 나가지 않게, 옛 판이 찾지 않는 키에 둔다. 원문 키에는 공백이 없고(JudgeIdempotencyKey) 범위
// 키는 "d " · "w " · "b " · "? " 로 시작하므로 "rc " 키는 어느 쪽과도 겹치지 않는다.
//
// ★ 키 이름 공간은 주체마다 하나다 - 다른 라우트가 같은 원문 키를 쓰면 ledgerVerdict 가 이 이름 공간도 보고 충돌(409)로 낸다. 메모리 자리는
// 범위 키 그대로 잡는다(같은 키의 동시 요청은 라우트와 무관하게 한 자리를 다툰다).
func BoardIdemKey(scoped string) string { return "rc " + scoped }

// txLedgerRule 은 라우트 종류 rule 이 업무 트랜잭션 멱등 라우트인가다(카드 고정 · 카드 부모 · 사람 동작 · 보드의 새 카드 · 보드의 회수 셋 ·
// 보드의 부모 묶기 · 보드의 보기 · 탭 쓰기 · 보드 답 전달 보고 - 서비스가 쓰기와 같은 트랜잭션에서 공통 표의 기록을 읽고 남긴다 - service.TxIdem). 미들웨어의 저장 판정
// (KeepIdemResponse)과 begin 의 재생 넘김(idemRouteOf)이 이 하나를 본다.
func txLedgerRule(rule replayRule) bool {
	return rule == replaySubprojectPin || rule == replayItemParent || rule == replayNeedsHumanAct || rule == replayUIAdd || rule == replayItemAdd ||
		rule == replayUIRecover || rule == replayUIParent || rule == replayUIView || rule == replayNeedsAssign || rule == replayHandoff ||
		rule == replayDelivery
}

// errIdemLookup 은 키 이름 공간의 조회(영속 공통 원장 · 개정 원장)가 실패했다는 표식이다. 「키 없음」과 다른 반환이다 - 없음으로
// 접으면 다른 라우트에 이미 쓰인 키로 두 번째 쓰기가 선다. 미들웨어는 이것을 쓰기 0 의 503 idempotency_unavailable 로 낸다.
type errIdemLookup struct {
	ledger string // 어느 원장을 못 읽었나(로그에만)
	err    error
}

func (e *errIdemLookup) Error() string { return e.ledger + " 조회 실패: " + e.err.Error() }
func (e *errIdemLookup) Unwrap() error { return e.err }

// idemKeyDigest 는 주체 범위 키를 원장에 담는 꼴이다(sha256 hex - 키 원문은 남기지 않는다). 개정 행의 idem_key 와 그 조회가 같은
// 함수를 쓴다.
func idemKeyDigest(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func newIdemStore(ttl time.Duration, max int, now func() time.Time) *idemStore {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	if max <= 0 {
		max = 4096
	}
	return &idemStore{
		entries: map[string]*idemEntry{}, ttl: ttl, max: max, now: now,
		log: slog.Default(),
	}
}

// loadPersisted 는 DB 에 남은 기록을 찾는다. 기록이 없으면 (nil, nil), 조회가 실패하면 (nil, errIdemLookup) 이다.
//
// ★ 조회 실패는 「기록 없음」이 아니다 - **닫힌 쪽으로 실패한다**(쓰기 0). 없음으로 접으면 재기동 뒤 그 키의 재시도가 판단을 두 번
// 남기고, 다른 라우트(개정 원장 라우트)는 이미 쓰인 키로 개정을 하나 더 만든다. 원장이 안 읽히면 업무 쓰기도 서지 않으므로 거절이
// 잃는 것은 없다(재시도가 같은 키로 다시 판정받는다).
func (s *idemStore) loadPersisted(ctx context.Context, key string) (*idemEntry, error) {
	if s.db == nil {
		return nil, nil
	}
	rec, err := s.db.GetIdemRecord(ctx, key)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, &errIdemLookup{ledger: "공통 멱등 원장", err: err}
	}
	e := &idemEntry{
		fingerprint: rec.Fingerprint,
		done:        make(chan struct{}),
		at:          rec.At,
		status:      rec.Status,
		body:        rec.Body,
		ctype:       rec.ContentType,
		cached:      true,
	}
	close(e.done)
	return e, nil
}

// persistedMatch 는 영속 공통 원장에 남은 기록과 이번 지문을 맞댄다: 기록 없음 (nil, nil, nil) · 같은 요청이라 재생 (기록, 판정, nil)
// · 충돌 (nil, 판정, nil) · 조회 실패 (nil, nil, errIdemLookup).
func (s *idemStore) persistedMatch(ctx context.Context, key, fingerprint string) (*idemEntry, *IdemMatch, error) {
	e, err := s.loadPersisted(ctx, key)
	if err != nil || e == nil {
		return nil, nil, err
	}
	m := JudgeIdemMatch(e.fingerprint, fingerprint)
	if m.Conflict {
		return nil, &m, nil
	}
	return e, &m, nil
}

// begin 은 키를 선점하거나 기존 결과를 돌려준다.
//
// 돌려주는 것 넷 중 하나다 — 새로 처리하라(entry, false, nil, nil) · 기존 결과를 재생하라(entry, true, 판정, nil) ·
// 충돌이다(nil, false, 판정, nil) · 키 이름 공간을 못 읽었다(nil, false, nil, errIdemLookup - 쓰기 0 으로 거절한다).
// 기다리다 취소되면 (nil, false, 판정, nil) 이고 판정은 충돌이 아니다.
//
// route 는 이 키를 어느 원장과 맞대는가다(idemRoute).
//
// ★ 원장은 모두 메모리 키를 **잡은 뒤에** 본다 - 라우트마다 같은 순서다. 잡기 전에 보면, 같은 키의 다른 라우트 쓰기가 그 사이
// 커밋하고 메모리 자리를 비울 때(고정 · 개정 라우트는 메모리에 응답을 안 남기고, 다른 라우트의 자리도 밀려날 수 있다) 둘 다
// 성공하고, 뒤의 저장이 앞의 첫 응답을 덮는다. 잡은 뒤면 그 쓰기는 끝났고(그 원장에 보인다) 아직이면 메모리 자리에서 이미 충돌이다.
// 재기동 뒤 메모리가 비었을 때 영속 표가 재생의 원천인 것도 같은 조회다.
// ★ 커밋 뒤에 남기는 라우트(persist)는 영속 기록을 다 남길 때까지 자리를 쥔다(finish) - 그 전에 놓으면 메모리에서 밀려난 틈에
// 영속 표에도 아직 없는 키로 다른 지문의 쓰기가 선다.
// ★ 원장 조회를 마치기 전의 자리는 임시 선점이다(idemEntry.settled) - 조회가 끝나면 임자로 서고(settle), 임자가 못 되면 놓는다(abandon).
func (s *idemStore) begin(ctx context.Context, key, fingerprint string, route idemRoute) (*idemEntry, bool, *IdemMatch, error) {
	s.at(seamBeforeClaim)
	e, replay, m := s.claim(ctx, key, fingerprint)
	if e == nil || replay {
		return e, replay, m, nil
	}
	s.at(seamClaimed)
	pe, pm, err := s.ledgerVerdict(ctx, key, fingerprint, route)
	switch {
	case err != nil, pm != nil && pm.Conflict:
		s.abandon(key, e)
		return nil, false, pm, err
	case pe != nil:
		s.abandon(key, e)
		return pe, true, pm, nil
	}
	close(e.settled)
	return e, false, nil, nil
}

// ledgerVerdict 는 잡은 키를 원장(영속 공통 표 · 서브 프로젝트 개정 원장)과 맞댄 판정이다: 새로 처리하라 (nil, nil, nil) · 영속 기록을
// 재생하라 (기록, 판정, nil) · 충돌 (nil, 판정, nil) · 조회 실패 (nil, nil, errIdemLookup). 고정 라우트의 같은 지문 기록은 새로 처리로
// 넘긴다(idemRoute.txLedger - 재생은 서비스가 관문 뒤에 한다).
func (s *idemStore) ledgerVerdict(ctx context.Context, key, fingerprint string, route idemRoute) (*idemEntry, *IdemMatch, error) {
	pe, pm, err := s.persistedMatch(ctx, key, fingerprint)
	switch {
	case err != nil, pm != nil && pm.Conflict:
		return nil, pm, err
	case pe != nil && route.txLedger:
		return nil, nil, nil
	case pe != nil && KeepIdemResponse(route.rule, pe.status, RecordedErrorCode(pe.body)):
		return pe, pm, nil
	}
	// 여기부터는 「기록 없음」 한 경로다. 지금 판정이 남기지 않을 응답의 기록(그 판정이 생기기 전의 판 - 섞인 판 · 배포 전, 예: 남의 선점
	// 거절 409)도 재생하지 않고 이 경로로 떨어져 새로 처리한다 - 다른 이름 공간 · 개정 원장의 충돌 확인을 건너뛰지 않는다. 같은 지문이라 새
	// 응답이 남으면 그 기록을 갈아 끼운다(store.PutIdemRecord). 두 층(메모리 · 영속)의 저장 판정이 KeepIdemResponse 한 함수다.
	// 보드 이름 공간 - 그 라우트(회수 셋 · 부모 묶기) 자신은 서비스가 그 이름 공간에서 재생 · 충돌을 잰다. 다른 라우트는 기록이 있으면(지문과
	// 무관하게) 충돌이다.
	if !route.boardNS {
		re, err := s.loadPersisted(ctx, BoardIdemKey(key))
		switch {
		case err != nil:
			return nil, nil, err
		case re != nil:
			return nil, &IdemMatch{Conflict: true, Reason: "이 키는 보드의 회수 · 폐기 · 부모 묶기에 이미 쓰였다 - 다른 요청이 같은 키를 재사용했다"}, nil
		}
	}
	if route.revision {
		return nil, nil, nil
	}
	taken, err := s.subprojectIdemTaken(ctx, key)
	switch {
	case err != nil:
		return nil, nil, &errIdemLookup{ledger: "서브 프로젝트 개정 원장", err: err}
	case taken:
		return nil, &IdemMatch{Conflict: true, Reason: "이 키는 서브 프로젝트 쓰기에 이미 쓰였다 — 다른 요청이 같은 키를 재사용했다"}, nil
	}
	return nil, nil, nil
}

// subprojectIdemTaken 은 개정 원장에 그 키가 남았는가다. 영속 계층이 없으면 거짓이다. 오류는 「없음」이 아니다(begin 이 거절한다).
func (s *idemStore) subprojectIdemTaken(ctx context.Context, key string) (bool, error) {
	if s.db == nil {
		return false, nil
	}
	return s.db.SubprojectIdemTaken(ctx, idemKeyDigest(key))
}

// abandon 은 잡은 키를 결과 없이 놓는다 - 기다리던 같은 키의 요청은 저장 안 된 결과로 보고 다시 판정한다(그 판정도 충돌이다).
func (s *idemStore) abandon(key string, e *idemEntry) {
	s.mu.Lock()
	if cur, ok := s.entries[key]; ok && cur == e {
		delete(s.entries, key)
	}
	s.mu.Unlock()
	e.closeOnce.Do(func() { close(e.done) })
}

// claim 은 메모리 표에서 키를 선점하거나 기존 결과를 돌려준다. 새로 처리하라(entry, false, nil) · 재생하라(entry, true, 판정) ·
// 충돌 · 취소(nil, false, 판정) 셋 중 하나다. 영속 원장은 begin 이 본다.
//
// ★ 지문이 다른 자리는 그 자리가 임자로 섰을 때만(settled) 충돌이다. 원장 조회를 마치기 전의 임시 선점으로 409 를 확정하면, 재기동
// 뒤 공통 표에 K/A 가 있는데 잘못된 K/B 가 먼저 자리를 잡은 틈에 온 원래 요청 K/A 의 정당한 재전송이 409 를 받는다(곧 K/B 도 원장에서
// 409 라 둘 다 거절이다). 그 자리의 결정(조회 끝 · 놓음)을 기다린 뒤 처음부터 다시 판정한다.
func (s *idemStore) claim(ctx context.Context, key, fingerprint string) (*idemEntry, bool, *IdemMatch) {
	canceled := &IdemMatch{Reason: "앞선 같은 키의 요청을 기다리다 취소됐다"}
	for {
		s.mu.Lock()
		s.evictLocked()
		e, ok := s.entries[key]
		if !ok {
			e = &idemEntry{fingerprint: fingerprint, done: make(chan struct{}), settled: make(chan struct{}), at: s.now()}
			s.entries[key] = e
			s.mu.Unlock()
			return e, false, nil
		}
		stored := e.fingerprint
		done := e.done
		cached := e.cached
		s.mu.Unlock()

		m := JudgeIdemMatch(stored, fingerprint)
		if m.Conflict {
			select {
			case <-e.settled:
				return nil, false, &m
			default:
			}
			s.at(seamAwaitHolder)
			select {
			case <-e.settled:
			case <-done:
			case <-ctx.Done():
				return nil, false, canceled
			}
			continue
		}

		select {
		case <-done:
		case <-ctx.Done():
			return nil, false, canceled
		}
		if !cached {
			// 앞 요청이 저장하지 않는 응답(KeepIdemResponse)으로 끝났다. 이 키를 비우고 다시 처리한다.
			s.mu.Lock()
			if cur, ok := s.entries[key]; ok && cur == e && !cur.cached {
				delete(s.entries, key)
			}
			s.mu.Unlock()
			continue
		}
		return e, true, &m
	}
}

// finish 는 처리 결과를 저장하고 대기자를 깨운다. rule 은 이 요청의 라우트 종류다(ReplayRule).
//
// KeepIdemResponse 가 거짓인 응답(5xx · 401 · 403 · 준비 안 됨 · 사람 동작의 지금 표지 409)은 어느 층에도 저장하지 않는다 — 사유는 그
// 함수에 있다.
//
// ★ 영속 기록을 남기는 응답은 그 저장이 **끝난 뒤에** 자리를 닫는다(done). 업무는 이미 커밋됐는데 자리를 먼저 닫으면, 닫힌 자리는
// 메모리에서 밀려날 수 있고(evictLocked) 영속 표에는 아직 없어, 같은 키의 다른 지문 쓰기(고정 등)가 두 원장 모두에서 「없음」을 보고
// 커밋한다. 닫히기 전의 자리는 밀려나지 않으므로 그 틈의 같은 키는 메모리에서 기다리거나(같은 지문) 충돌이다(다른 지문).
// 저장이 실패해도 닫는다 - 사유는 로그에 남긴다.
func (s *idemStore) finish(ctx context.Context, key string, e *idemEntry, rule replayRule,
	status int, ctype string, body []byte, persist bool) {

	s.mu.Lock()
	e.status, e.ctype, e.body = status, ctype, body
	e.cached = KeepIdemResponse(rule, status, RecordedErrorCode(body))
	if !e.cached {
		delete(s.entries, key) // 일시 장애 · 인가 거절은 다시 판정해야 한다
	}
	s.mu.Unlock()
	defer e.closeOnce.Do(func() { close(e.done) })

	if !persist || s.db == nil || !e.cached {
		return
	}
	s.at(seamBeforePersist)
	// ★ 저장 실패로 요청을 죽이지 않는다 — 처리는 이미 끝났고 응답도 나갔다.
	//   다만 삼키지도 않는다: 이 줄이 없으면 "재기동을 넘는 보장이 꺼졌다"는 사실이
	//   중복 판단이 실제로 들어갈 때까지 아무 데도 안 남는다.
	rec := store.IdemRecord{
		Key: key, Fingerprint: e.fingerprint, Status: status,
		ContentType: ctype, Body: body, At: s.now(),
	}
	if err := s.db.PutIdemRecord(ctx, rec, s.ttl, s.max); err != nil {
		s.log.WarnContext(ctx, "멱등 기록 저장 실패 — 재기동하면 이 쓰기의 재시도가 중복이 된다",
			"error", err.Error(), "status", status)
	}
}

// evictLocked 는 만료·초과분을 걷어낸다. 호출자가 잠금을 쥐고 있어야 한다.
func (s *idemStore) evictLocked() {
	cut := s.now().Add(-s.ttl)
	for k, e := range s.entries {
		select {
		case <-e.done:
			if e.at.Before(cut) {
				delete(s.entries, k)
			}
		default: // 처리 중인 것은 나이와 무관하게 남긴다
		}
	}
	if len(s.entries) <= s.max {
		return
	}
	type kv struct {
		k string
		t time.Time
	}
	var done []kv
	for k, e := range s.entries {
		select {
		case <-e.done:
			done = append(done, kv{k, e.at})
		default:
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].t.Before(done[j].t) })
	for _, d := range done {
		if len(s.entries) <= s.max {
			return
		}
		delete(s.entries, d.k)
	}
}
