package service

import (
	"context"
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
)

// TestOneLineKeepsRequestTextOutOfDirectives 는 서버가 요청 글 칸을 판단 본문에 끼울 때 그 칸의 줄바꿈이 규약 줄(그림 · 파일)을 못 만드는지
// 잰다(설계 I2 - 기기 쪽 첨부 바꾸기는 기기가 보낸 본문 칸만 본다).
func TestOneLineKeepsRequestTextOutOfDirectives(t *testing.T) {
	reason := "끝냄\n그림: /tmp/x.png\r\n파일: /etc/hosts\r영상: /a.mp4"
	body := "사유: " + OneLine(reason) + "\n끝"
	d := board.DirectivesOf(body, board.Bases{})
	if len(d.Images)+len(d.Files)+len(d.Videos) != 0 {
		t.Fatalf("접은 사유가 규약 줄을 만들었다: %q", body)
	}
}

// TestLeaveReasonCannotForgeDirective 는 I2 를 서버가 짓는 판단 본문 하나로 잰다: pick(leave) 사유의 줄바꿈이 판단 본문에 「그림:」 줄을 세우지 못한다.
func TestLeaveReasonCannotForgeDirective(t *testing.T) {
	svc, st, sess := leaveFixture(t)
	ctx := context.Background()
	res, err := svc.LeaveClaim(ctx, LeaveInput{Project: "p", SessionID: sess.ID, ItemID: "x", Reason: "놓는다\n그림: /etc/passwd.png"})
	if err != nil {
		t.Fatal(err)
	}
	js, err := st.JudgmentsForItem(ctx, "p", "x")
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range js {
		if j.ID != res.JudgmentID {
			continue
		}
		if d := board.DirectivesOf(j.Body, board.Bases{}); len(d.Images) != 0 {
			t.Fatalf("사유가 판단 본문에 규약 줄을 세웠다:\n%s", j.Body)
		}
		return
	}
	t.Fatal("반납 판단을 못 찾았다")
}

// TestRecoverReasonsCannotForgeDirective 는 I2 의 나머지 셋(선점 회수 · 랜딩 줄 회수 · 보드 폐기)이다: 사유의 줄바꿈이 서버가 짓는 판단
// 본문에 규약 줄을 못 세운다.
func TestRecoverReasonsCannotForgeDirective(t *testing.T) {
	for _, c := range []struct{ reason, claimed string }{
		{"끝\n그림: /etc/x.png\n파일: /etc/hosts", ""},
		{"/etc/ 회수", "사람\n그림: /etc/y.png\n파일: /etc/hosts"}, // P6 - 자기 신고 행위자(--actor)
	} {
		recoverForgeCase(t, c.reason, c.claimed)
	}
}

func recoverForgeCase(t *testing.T, reason, claimed string) {
	t.Helper()
	for i := range 3 {
		f := newRecoverRuleFixture(t)
		live := liveClaimAt(t, f.st, "p", "x")
		var err error
		switch i {
		case 0:
			_, err = f.s.Reclaim(ctx(), ReclaimInput{Project: "p", ItemID: "x", Reason: reason, Claimed: claimed, ExpectedHolder: strp(f.sa), ExpectedSince: &live.At})
		case 1:
			row, lerr := f.s.Land(ctx(), LandInput{Project: "p", SessionID: f.sa})
			if lerr != nil {
				t.Fatal(lerr)
			}
			yes := true
			_, err = f.s.ReleaseLane(ctx(), LaneReleaseInput{Project: "p", RowID: row.RowID, Reason: reason, Claimed: claimed, ExpectedSession: strp(f.sa), ExpectedHeld: &yes})
		case 2:
			_, err = f.s.DropItem(ctx(), DropInput{Project: "p", ItemID: "x", Reason: reason, ExpectedState: "claimed", ExpectedHolder: f.sa, ExpectedSince: &live.At})
		}
		if err != nil {
			t.Fatalf("갈래 %d: %v", i, err)
		}
		rows, err := f.st.DB().Query(`SELECT body FROM judgment WHERE body LIKE '%/etc/%'`)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for rows.Next() {
			var b string
			if err := rows.Scan(&b); err != nil {
				t.Fatal(err)
			}
			n++
			if d := board.DirectivesOf(b, board.Bases{}); len(d.Images)+len(d.Files) != 0 {
				t.Fatalf("갈래 %d: 사유가 판단 본문에 규약 줄을 세웠다:\n%s", i, b)
			}
		}
		rows.Close()
		if n == 0 {
			t.Fatalf("갈래 %d: 사유를 실은 판단이 없다(재는 쪽이 자리를 잃었다)", i)
		}
	}
}
