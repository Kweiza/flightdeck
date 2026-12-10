package judge

import (
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

// 물은 세션이 있는 차례의 사다리 표: 같은 대화(기계 · cc)만, 그 안에서 직접 키 먼저, 없으면 빈 사다리. 다른 카드 세션 · 프로젝트 세션은
// 살아 있어도 서지 않는다. 칸 번호 · 이름은 ① 그대로다(옛 보드가 읽는 계약).
func TestDoorbellLadderAskerTable(t *testing.T) {
	asker := &CardSession{ID: "s-ask", Machine: "m", CC: "cc-a"}
	board := []string{"board/a.go"}
	keys := []CardSession{{ID: "s-made", Machine: "m", CC: "cc-m"}}
	made := rcand("s-made", "p", "cc-m", "board")
	proj := rcand("s-proj", "p", "cc-p", "")
	self := rcand("s-ask", "p", "cc-a", "")
	resumed := rcand("s-res", "q", "cc-a", "")  // 같은 cc 의 다른 원장 행(--resume) - 다른 프로젝트
	cleared := rcand("s-ask", "p", "cc-a2", "") // 같은 원장 행인데 rekey(/clear)로 cc 가 바뀌었다
	far := rcand("s-far", "p", "cc-a", "")      // 다른 기계의 같은 cc
	far.Machine = "m2"
	unattended := rcand("s-ask", "p", "cc-a", "")
	unattended.Attended = bp(false)
	cases := []struct {
		name  string
		asker *CardSession
		cands []LadderCandidate
		want  string
	}{
		{"물은 세션 없음 - 예전 사다리", nil, []LadderCandidate{made, proj, self}, "1[card]:s-made 3[project]:s-ask,s-proj"},
		{"물은 세션만 선다", asker, []LadderCandidate{made, proj, self}, "1[card]:s-ask"},
		{"직접 키 먼저(같은 cc 의 다른 행은 안 선다)", asker, []LadderCandidate{self, resumed}, "1[card]:s-ask"},
		{"직접 키가 없으면 같은 대화의 --resume", asker, []LadderCandidate{made, proj, resumed}, "1[card]:s-res"},
		{"rekey 로 cc 가 바뀐 같은 원장 행은 다른 대화", asker, []LadderCandidate{made, proj, cleared}, ""},
		{"다른 기계의 같은 cc 는 다른 대화", asker, []LadderCandidate{far, proj}, ""},
		{"조정 세션이 아닌 후보는 안 선다", asker, []LadderCandidate{unattended, proj}, ""},
		{"받을 세션이 없으면 빈 사다리(아래로 안 떨어진다)", asker, []LadderCandidate{made, proj}, ""},
	}
	for _, c := range cases {
		in := ladderIn(board, "", keys, c.cands...)
		in.Asker = c.asker
		got := DoorbellLadder(in)
		if s := ladderString(got); s != c.want {
			t.Errorf("%s: 사다리 = %q, want %q", c.name, s, c.want)
		}
		if got == nil {
			t.Errorf("%s: 빈 사다리는 빈 배열이어야 한다(nil 이 아니라)", c.name)
		}
	}
}

// 물은 세션 판정 표: 조정 세션이 쓰면 그 세션, 아니면 띄운 조정 세션으로 접고, 세션 없는 쓰기는 없음.
func TestAskerOfTable(t *testing.T) {
	ts := func(id, cc, harness string, attended *bool) *TurnSession {
		return &TurnSession{CardSession: CardSession{ID: id, Machine: "m", CC: cc}, Harness: harness, Attended: attended}
	}
	coord := ts("w", "cc-w", model.HarnessClaude, bp(true))
	legacy := ts("w", "cc-w", "", nil) // 옛 판 행 - 호환 예외로 조정 세션
	worker := ts("w", "cc-w", model.HarnessClaude, bp(false))
	codex := ts("w", "cc-w", model.HarnessCodex, bp(true))
	nocc := ts("w", "", model.HarnessClaude, bp(true))
	disp := ts("d", "cc-d", model.HarnessClaude, bp(true))
	dispWorker := ts("d", "cc-d", model.HarnessClaude, bp(false))
	cases := []struct {
		name               string
		writer, dispatcher *TurnSession
		want               string
	}{
		{"조정 세션", coord, disp, "w"},
		{"옛 판 행(미상)", legacy, disp, "w"},
		{"무인 작업자 → 띄운 세션", worker, disp, "d"},
		{"다른 하네스 → 띄운 세션", codex, disp, "d"},
		{"cc 없는 세션 → 띄운 세션", nocc, disp, "d"},
		{"무인 작업자 · 띄운 세션 없음", worker, nil, ""},
		{"무인 작업자 · 띄운 세션도 작업자", worker, dispWorker, ""},
		{"세션 없는 쓰기는 띄운 세션이 있어도 없음", nil, disp, ""},
	}
	for _, c := range cases {
		got := ""
		if a := AskerOf(c.writer, c.dispatcher); a != nil {
			got = a.ID
		}
		if got != c.want {
			t.Errorf("%s: 물은 세션 = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAskedTurnOpen(t *testing.T) {
	for labels, want := range map[string]bool{
		"status:human": true, "status:owner": true, " status:human-done ": true, "status:owner-done": true,
		"status:human-ask": false, "status:owner-ask": false, "status:running": false, "": false, "milestone:x": false,
	} {
		if got := AskedTurnOpen([]string{"x:y", labels}); got != want {
			t.Errorf("AskedTurnOpen(%q) = %v, want %v", labels, got, want)
		}
	}
}
