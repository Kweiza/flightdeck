package service

import (
	"github.com/kweiza/flightdeck/internal/board"
	"github.com/kweiza/flightdeck/internal/judge"
)

// ChatAsksOf 는 notices 의 asks 칸(클라이언트가 푼 그대로)을 채팅 답 판정의 스냅숏(judge.ChatAsks)으로 옮긴다. 순수 함수다. 칸이 없으면
// (캐시에서 꺼낸 응답 - decodeNotices 가 걷음 - 이거나 asks 를 모르는 옛 서버) Cached, 대화 증명이 안 섰거나(refused) 못 읽었으면
// (unknown) Unknown 이다 - 둘 다 「안 보인 것이 없다」를 말하지 못한다.
func ChatAsksOf(a *NoticeAsks) judge.ChatAsks {
	if a == nil {
		return judge.ChatAsks{Cached: true}
	}
	out := judge.ChatAsks{
		OpenTruncated:   a.OpenTruncated,
		QueueTruncated:  a.QueueTruncated,
		RecentTruncated: a.RecentTruncated,
		Unknown:         a.Unknown || a.ForCC != AsksForCCOK,
	}
	for _, c := range a.Open {
		out.Open = append(out.Open, chatCardOf(c))
	}
	for _, c := range a.QueueTakeable {
		out.Queue = append(out.Queue, chatCardOf(c))
	}
	for _, c := range a.RecentChosen {
		out.Recent = append(out.Recent, judge.ChatChosen{ChatCard: chatCardOf(c.AskCard), Chosen: c.View.Chosen, Via: c.Via, ViaCC: c.ViaCC})
	}
	return out
}

// chatCardOf 는 물음 카드 한 장의 판정 꼴이다. 지금 후보 토큰은 칸 그대로다(옛 서버는 칸이 없어 빈 글 - 「예」 승격이 서지 않는다).
func chatCardOf(c AskCard) judge.ChatCard {
	return judge.ChatCard{Project: c.Project, Item: c.Item, AskedTurn: c.AskedTurn, AskedMark: c.AskedMark, OptsHash: c.OptsHash,
		Options: board.ChatOptions(c.Options, c.Recommend), Candidate: c.Candidate}
}
