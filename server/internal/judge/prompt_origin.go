package judge

import (
	"strings"
	"unicode"
)

// 프롬프트 출처 - UserPromptSubmit 이 받은 글이 사람이 친 것인가, 하네스가 넣은 것(작업 알림 기상 턴 · 하위 작업자 되돌림 · 대화 사이
// 메시지)인가를 가르는 순수 규칙이다. 훅 payload 에는 출처 칸이 없어서 글 머리로만 가른다.
//
// ★ 사람 출처에만 거는 것: 채팅 답 매칭(MatchChatAnswer), 질문 표지 지움, 프롬프트 머리 기록, 확인 줄의 「다음 프롬프트」 셈.
//   하네스 출처는 원문 접수만 하고 매칭하지 않는다 - 조정 대화는 기상 턴이 사람 턴보다 훨씬 많다.
// ★ 사람 글과 바이트가 같은 자동 글(래퍼가 사람 글과 같은 길로 넣는 글)은 글로 못 가른다 - 그 판정은 세션의 사람 손(HumanDriven)이 맡는다.

// Origin 은 프롬프트 출처다.
type Origin string

const (
	OriginHuman   Origin = "human"
	OriginHarness Origin = "harness"
	OriginUnknown Origin = "unknown" // 빈 글 · 글을 못 받음 · 세션 사람 손 모름
)

// OriginHint 는 글 밖의 재료다: 훅이 글을 받았나(Received - payload 에 prompt 칸이 없거나 못 읽었으면 거짓), 세션 사람 손(Human -
// 예 · 아니오 밖의 값은 빈 글까지 모름이다).
type OriginHint struct {
	Received bool
	Human    HumanVerdict
}

// harnessHeads 는 하네스가 넣는 글의 첫 비공백 머리다: 작업 알림(백그라운드 셸 · 하위 작업자 끝), 대화형 하위 작업자 되돌림, 대화 사이
// 메시지 봉투(fd 초인종 봉투 DoorbellEnvelope 포함), 오케스트레이터의 보내기 머리.
var harnessHeads = []string{
	"<task-notification>",
	"<agent-message from=",
	"<cross-session-message",
	"──── From: ",
}

// reminderOnly 는 글이 <system-reminder> 덩이(와 사이 공백)만으로 됐나다. 덩이마다 첫 닫는 꼬리에서 끝난다 - 덩이 사이에 사람 글이 끼면 아니다.
func reminderOnly(s string) bool {
	const open, end = "<system-reminder>", "</system-reminder>"
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	for s != "" {
		rest, ok := strings.CutPrefix(s, open)
		if !ok {
			return false
		}
		i := strings.Index(rest, end)
		if i < 0 {
			return false
		}
		s = strings.TrimSpace(rest[i+len(end):])
	}
	return true
}

// PromptOrigin 은 UserPromptSubmit 의 글 prompt 와 재료 hint 로 출처를 낸다. 순수 함수다.
func PromptOrigin(prompt string, hint OriginHint) Origin {
	body := strings.TrimLeftFunc(prompt, unicode.IsSpace)
	switch {
	case !hint.Received, body == "", hint.Human != HumanYes && hint.Human != HumanNo:
		return OriginUnknown
	case reminderOnly(body):
		return OriginHarness
	}
	for _, h := range harnessHeads {
		if strings.HasPrefix(body, h) {
			return OriginHarness
		}
	}
	return OriginHuman
}
