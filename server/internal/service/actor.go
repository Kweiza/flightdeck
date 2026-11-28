package service

import (
	"context"
	"fmt"
	"strings"

	"github.com/kweiza/flightdeck/internal/auth"
)

// 행위자 - 쓰기의 「누가」.
//
// ★ 주체는 인증 관문이 ctx 에 실은 것 하나에서만 읽는다(auth.FromContext). 서비스 함수는 작성자 · 행위자 · 기기를 인자로
// 받지 않는다(DESIGN 「원칙 ①」) - 받으면 요청 본문의 자칭 이름이 주체를 덮는 길이 생긴다. 요청 본문이 적은 이름(CLI 의
// --actor, 보드의 actor 칸)은 버리지 않고 **자기 신고**(claimed)로 따로 싣는다: 계정이 없는 주체(전환 단계의 공용 토큰 ·
// 무인증)가 누구였는지는 그것밖에 말해 주지 않는다. 행위자 칸(judgment.author · item.created_by · item_revision.author ·
// session.account_id)은 저장 계층이 같은 ctx 에서 채운다(store 의 Tx.author).
//
// 서비스는 HTTP 를 모른다 - 게이트가 실은 ctx 만 안다. 게이트를 안 지난 ctx(서버 안 명령 · 시험의 직접 호출)의 주체는
// 영값이고, 그 이름은 unknown 이다(auth.Principal.Label).

// principalOf 는 이 쓰기의 주체다. 행위자를 읽는 서비스의 유일한 자리다.
func principalOf(ctx context.Context) auth.Principal {
	p, _ := auth.FromContext(ctx)
	return p
}

// ActorPayload 는 이벤트 payload 에 행위자를 싣는다. 순수 함수다. 원장 이벤트와 SSE 알림(api 의 publish)이 이 한 함수를
// 쓴다. actor 는 언제나 주체이고, 자기 신고는 비지 않았을 때만 claimed_actor 로 따로 싣는다 - 한 칸에 섞으면 감사 기록이 아무나 적은 이름을 계정 행위처럼 말한다.
func ActorPayload(p auth.Principal, claimed string, payload map[string]any) map[string]any {
	payload["actor"] = clip(p.Label(), 120)
	if strings.TrimSpace(claimed) != "" {
		payload["claimed_actor"] = clip(claimed, 120)
	}
	return payload
}

// ActorLine 은 세션이 아니라 사람이 한 쓰기(선점 회수 · 줄 행 회수 · 화면의 항목 폐기)의 판단 본문에 적는 행위자 문장이다. 순수
// 함수다. 그 셋이 이 한 함수를 쓴다(화면의 폐기는 web 이 저장 계층을 직접 무는 자리라 이름을 내보낸다).
//
// 화면에서 온 쓰기는 「대시보드(사람)」을 앞에 둔다 - 보드에서 누른 것과 셸에서 부른 것이 원장에서 갈려야 한다. 행위자는
// 언제나 주체이고, 자기 신고는 따로 「자기 신고」로 적는다(행위자가 아니다). 판단은 추가 전용이라 이 글꼴이 영구히 남는다.
func ActorLine(p auth.Principal, claimed string) string {
	var b strings.Builder
	if p.Screen {
		fmt.Fprintf(&b, "행위자: 대시보드(사람) · %s.", p.Label())
	} else {
		fmt.Fprintf(&b, "행위자: %s.", p.Label())
	}
	if c := strings.TrimSpace(claimed); c != "" {
		fmt.Fprintf(&b, " 자기 신고: %s(요청 본문이 적은 이름이라 행위자가 아니다).", claimed)
	}
	b.WriteString(" 세션이 아니라 사람이 한 일이라 judgment.session_id 는 비어 있다.")
	return b.String()
}

// machineOf 는 이 요청의 기기다. 순수 함수다. 기기 토큰의 주체면 **그 기기**이고 요청이 적은 기기(claimed)는 버린다 - 다른
// 기기 이름을 적어 남의 3중키로 세션을 열거나 찾는 길을 막는다. 기기가 정해지지 않은 주체(전환 단계의 공용 토큰 · 무인증)는
// 요청이 적은 기기를 그대로 쓴다: 그 배포에서는 그것이 기기를 아는 유일한 길이고(fd 바이너리가 로컬 machine-id 로 채운다),
// 계정 단계(FD_AUTH=accounts)의 REST 에는 그런 주체가 오지 않는다(게이트가 401). fromToken 은 기기가 토큰에서 왔는가다.
func machineOf(p auth.Principal, claimed string) (machine string, fromToken bool) {
	if p.MachineID != "" {
		return p.MachineID, true
	}
	return claimed, false
}
