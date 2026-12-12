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
	only := AskedLimit{Only: true, Asker: asker}
	cases := []struct {
		name  string
		asked AskedLimit
		cands []LadderCandidate
		want  string
	}{
		{"제한 없음(차례 밖 · 물은 세션 기록이 없는 옛 차례) - 예전 사다리", AskedLimit{}, []LadderCandidate{made, proj, self},
			"1[card]:s-made 3[project]:s-ask,s-proj"},
		{"물은 세션 「없음」(세션 없는 쓰기가 연 차례)은 빈 사다리", AskedLimit{Only: true}, []LadderCandidate{made, proj, self}, ""},
		{"물은 세션만 선다", only, []LadderCandidate{made, proj, self}, "1[card]:s-ask"},
		{"직접 키 먼저(같은 cc 의 다른 행은 안 선다)", only, []LadderCandidate{self, resumed}, "1[card]:s-ask"},
		{"직접 키가 없으면 같은 대화의 --resume", only, []LadderCandidate{made, proj, resumed}, "1[card]:s-res"},
		{"rekey 로 cc 가 바뀐 같은 원장 행은 다른 대화", only, []LadderCandidate{made, proj, cleared}, ""},
		{"다른 기계의 같은 cc 는 다른 대화", only, []LadderCandidate{far, proj}, ""},
		{"조정 세션이 아닌 후보는 안 선다", only, []LadderCandidate{unattended, proj}, ""},
		{"받을 세션이 없으면 빈 사다리(아래로 안 떨어진다)", only, []LadderCandidate{made, proj}, ""},
	}
	for _, c := range cases {
		in := ladderIn(board, "", keys, c.cands...)
		in.Asked = c.asked
		got := DoorbellLadder(in)
		if s := ladderString(got); s != c.want {
			t.Errorf("%s: 사다리 = %q, want %q", c.name, s, c.want)
		}
		if got == nil {
			t.Errorf("%s: 빈 사다리는 빈 배열이어야 한다(nil 이 아니라)", c.name)
		}
	}
}

// 물은 세션 판정 표: 쓴 세션의 대화가 띄움 관측으로 조정 세션이면 그 세션, 아니면 띄운 조정 세션으로 접고, 다른 기계 토큰의 쓰기는
// 없음. 띄움 관측이 없는(미상) 세션은 조정 세션이 아니다 - 받는 곳 소켓 분류의 호환 예외를 여기 쓰지 않는다. 두 사다리(진입 · 대기열)에서
// 같은 값이어야 하는 줄이다(앞 차례 · 만든 대화 칸이 빈 재료).
func TestAskerOfTable(t *testing.T) {
	ts := func(id, cc, harness string, launched *bool) *TurnSession {
		return &TurnSession{CardSession: CardSession{ID: id, Machine: "m", CC: cc}, Harness: harness, Launched: launched}
	}
	coord := ts("w", "cc-w", model.HarnessClaude, bp(true))
	unobserved := ts("w", "cc-w", model.HarnessClaude, nil) // 띄움 관측 없음(-p 의 MCP 열기 · 옛 판 행)
	noHarness := ts("w", "cc-w", "", bp(true))
	worker := ts("w", "cc-w", model.HarnessClaude, bp(false))
	codex := ts("w", "cc-w", model.HarnessCodex, bp(true))
	nocc := ts("w", "", model.HarnessClaude, bp(true))
	disp := ts("d", "cc-d", model.HarnessClaude, bp(true))
	dispWorker := ts("d", "cc-d", model.HarnessClaude, bp(false))
	cases := []struct {
		name               string
		writer, dispatcher *TurnSession
		auth               string
		want               string
	}{
		{"조정 세션", coord, disp, "", "w"},
		{"띄움 관측 없는 세션 → 띄운 세션", unobserved, disp, "", "d"},
		{"하네스 미상 → 띄운 세션", noHarness, disp, "", "d"},
		{"무인 작업자 → 띄운 세션", worker, disp, "", "d"},
		{"다른 하네스 → 띄운 세션", codex, disp, "", "d"},
		{"cc 없는 세션 → 띄운 세션", nocc, disp, "", "d"},
		{"무인 작업자 · 띄운 세션 없음", worker, nil, "", ""},
		{"무인 작업자 · 띄운 세션도 작업자", worker, dispWorker, "", ""},
		{"기기 토큰의 기계 = 쓴 세션의 기계", coord, disp, "m", "w"},
		{"기기 토큰의 기계 ≠ 쓴 세션의 기계 - 없음(띄운 세션으로도 안 접는다)", coord, disp, "m2", ""},
		{"기기 토큰의 기계 ≠ 작업자의 기계 - 없음", worker, disp, "m2", ""},
	}
	for _, c := range cases {
		for _, l := range []Ladder{LadderEntry, LadderQueue} {
			got := ""
			if a := AskerOf(AskerMaterial{Writer: c.writer, Dispatcher: c.dispatcher, AuthMachine: c.auth}, l); a != nil {
				got = a.ID
			}
			if got != c.want {
				t.Errorf("%s(사다리 %d): 물은 세션 = %q, want %q", c.name, l, got, c.want)
			}
		}
	}
}

// 진입 사다리 표: 쓴 대화 → 앞 차례의 물은 대화 → 띄운 대화 → 만든 대화 가운데 위에서 처음 조정 대화. 앞 차례 칸이 서는지는 재료가 이미
// 걸렀다(PreviousStands - 아래 표) - 재료에 있으면 쓴 대화가 작업자여도 띄운 대화보다 먼저다. 세션 없는 쓰기(writer nil)는 첫 칸만 건너뛰고, 결박할 수 없는 기기 토큰 쓰기는 사다리 전체가 없음이다 - 둘이 다른 값이다. 대기열 사다리는 쓴 대화 → 띄운 대화뿐이고
// 세션 없는 쓰기는 없음이다 - 앞 차례 · 만든 대화 칸이 이미 대기열에 있는 답을 누가 집을 수 있는지 바꾸지 않는다.
func TestAskerLadderEntryAndQueue(t *testing.T) {
	ts := func(id, cc string, launched *bool) *TurnSession {
		return &TurnSession{CardSession: CardSession{ID: id, Machine: "m", CC: cc}, Harness: model.HarnessClaude, Launched: launched}
	}
	coord := ts("w", "cc-w", bp(true))
	worker := ts("w", "cc-w", bp(false))
	prev := ts("p", "cc-p", bp(true))
	prevGone := ts("p", "cc-p", nil) // 앞 차례의 물은 대화의 그 cc 관측이 없다
	disp := ts("d", "cc-d", bp(true))
	made := ts("c", "cc-c", bp(true))
	madeWorker := ts("c", "cc-c", bp(false))
	cases := []struct {
		name         string
		m            AskerMaterial
		entry, queue string
	}{
		{"쓴 대화가 먼저", AskerMaterial{Writer: coord, Previous: prev, Dispatcher: disp, Creator: made}, "w", "w"},
		{"작업자 쓰기 · 앞 차례가 선다 → 앞 차례(띄운 대화보다 먼저, 대기열은 띄운 대화)", AskerMaterial{Writer: worker, Previous: prev, Dispatcher: disp, Creator: made}, "p", "d"},
		{"작업자 쓰기 · 앞 차례가 안 선다(재료에 없음) → 띄운 대화", AskerMaterial{Writer: worker, Dispatcher: disp, Creator: made}, "d", "d"},
		{"작업자 쓰기 · 띄운 대화 없음 · 앞 차례가 선다 → 앞 차례(대기열은 없음)", AskerMaterial{Writer: worker, Previous: prev, Creator: made}, "p", ""},
		{"보드 쓰기 · 앞 차례가 부적격 → 띄운 대화", AskerMaterial{Previous: prevGone, Dispatcher: disp, Creator: made}, "d", ""},
		{"작업자 쓰기 · 띄운 대화 없음 → 만든 대화(대기열은 없음)", AskerMaterial{Writer: worker, Creator: made}, "c", ""},
		{"보드 쓰기(writer nil) → 첫 칸만 건너뛰고 앞 차례(띄운 대화보다 먼저)", AskerMaterial{Previous: prev, Dispatcher: disp, Creator: made}, "p", ""},
		{"보드 쓰기 · 앞 차례 · 띄운 대화 없음 → 만든 대화", AskerMaterial{Creator: made}, "c", ""},
		{"보드 쓰기 · 만든 대화가 작업자 → 없음", AskerMaterial{Creator: madeWorker}, "", ""},
		{"보드 쓰기 · 기기 토큰이어도 쓴 세션이 없으면 결박할 것이 없다 → 만든 대화", AskerMaterial{Creator: made, AuthMachine: "m2"}, "c", ""},
		{"다른 기계 기기 토큰 쓰기 → 사다리 전체 없음(만든 대화로도 안 접는다)", AskerMaterial{Writer: worker, Previous: prev, Dispatcher: disp, Creator: made, AuthMachine: "m2"}, "", ""},
	}
	for _, c := range cases {
		for _, x := range []struct {
			l    Ladder
			want string
		}{{LadderEntry, c.entry}, {LadderQueue, c.queue}} {
			got := ""
			if s := AskerSessionOf(c.m, x.l); s != nil {
				got = s.ID
			}
			if got != x.want {
				t.Errorf("%s(사다리 %d): 물은 대화 = %q, want %q", c.name, x.l, got, x.want)
			}
		}
	}
}

// 앞 차례 칸이 서나(PreviousStands): 앞 차례를 정한 기록이 띄운 대화 칸 쌍을 남겼으면 그 쌍이 지금과 같을 때만 선다 - 다른 대화가 카드를
// 실제로 다시 띄웠으면(쌍이 바뀜) 쓴 대화 유무와 무관하게 안 선다, 안 바뀌었으면 작업자 쓰기에도 선다. 쌍을 모르는 옛 기록은 이 판 앞
// 규칙(세션 없는 쓰기에만)이다. cc 가 다른 같은 세션의 다시 띄움(/clear 뒤)도 바뀐 것이다.
func TestPreviousStandsTable(t *testing.T) {
	a, b := Dispatch{By: "a", CC: "cc-a"}, Dispatch{By: "b", CC: "cc-b"}
	cases := []struct {
		name         string
		sessionWrite bool
		marked       *Dispatch
		now          Dispatch
		want         bool
	}{
		{"쌍 같음 · 작업자 쓰기 → 선다", true, &a, a, true},
		{"쌍 같음 · 세션 없는 쓰기 → 선다", false, &a, a, true},
		{"다른 대화가 다시 띄움 · 작업자 쓰기 → 안 선다", true, &a, b, false},
		{"다른 대화가 다시 띄움 · 세션 없는 쓰기 → 안 선다", false, &a, b, false},
		{"같은 세션의 다른 cc 가 다시 띄움 → 안 선다", true, &a, Dispatch{By: "a", CC: "cc-a2"}, false},
		{"띄운 대화 없던 차례 뒤 처음 띄움 → 안 선다", true, &Dispatch{}, a, false},
		{"띄운 대화 없음 그대로 → 선다", true, &Dispatch{}, Dispatch{}, true},
		{"쌍 모름 · 작업자 쓰기 → 안 선다(옛 규칙)", true, nil, a, false},
		{"쌍 모름 · 세션 없는 쓰기 → 선다(옛 규칙)", false, nil, b, true},
	}
	for _, c := range cases {
		if got := PreviousStands(c.sessionWrite, c.marked, c.now); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// 띄운 대화 칸 쌍(LadderDispatcher)과 후속이 물려받을 쌍(Heritable): 카드 자신의 띄운 세션이 먼저다. 진입 사다리만 물려받은 쌍을 쓰고(고정
// 주소일 때만) 대기열 사다리는 안 쓴다. 물려받을 쌍은 고정 주소만 - cc 가 빈 옛 띄움은 넘기지 않고 물려받은 쌍으로 내려간다.
func TestDispatchPairs(t *testing.T) {
	own, inh := Dispatch{By: "o", CC: "cc-o"}, Dispatch{By: "i", CC: "cc-i"}
	oldOwn := Dispatch{By: "o"} // 증분 035 앞의 띄움 - 띄운 순간의 cc 모름
	for _, c := range []struct {
		name         string
		own, inh     Dispatch
		entry, queue Dispatch
		heritable    Dispatch
	}{
		{"자신의 띄움이 먼저", own, inh, own, own, own},
		{"물려받기만 - 진입만 쓴다", Dispatch{}, inh, inh, Dispatch{}, inh},
		{"cc 없는 옛 자신의 띄움 - 사다리는 그 세션(지금 cc), 물려받기는 아래 쌍", oldOwn, inh, oldOwn, oldOwn, inh},
		{"cc 없는 옛 띄움뿐 - 물려받을 것 없음", oldOwn, Dispatch{}, oldOwn, oldOwn, Dispatch{}},
		{"cc 없는 물려받은 쌍은 안 쓴다", Dispatch{}, Dispatch{By: "i"}, Dispatch{}, Dispatch{}, Dispatch{}},
		{"둘 다 없음", Dispatch{}, Dispatch{}, Dispatch{}, Dispatch{}, Dispatch{}},
	} {
		if got := LadderDispatcher(c.own, c.inh, LadderEntry); got != c.entry {
			t.Errorf("%s: 진입 %+v, want %+v", c.name, got, c.entry)
		}
		if got := LadderDispatcher(c.own, c.inh, LadderQueue); got != c.queue {
			t.Errorf("%s: 대기열 %+v, want %+v", c.name, got, c.queue)
		}
		if got := Heritable(c.own, c.inh); got != c.heritable {
			t.Errorf("%s: 물려받을 쌍 %+v, want %+v", c.name, got, c.heritable)
		}
	}
}

// 칸 순서로 채우는 재료의 멈춤(AskerSettled): 정해진 뒤 아래 칸을 채워도 AskerSessionOf 의 값이 같다 - 모든 칸 조합에서 「정해졌다」고 한
// 재료에 아래 칸(조정 대화)을 더해 값이 그대로인지 잰다.
func TestAskerSettledNeverHidesALowerRung(t *testing.T) {
	ts := func(id string, launched *bool) *TurnSession {
		return &TurnSession{CardSession: CardSession{ID: id, Machine: "m", CC: "cc-" + id}, Harness: model.HarnessClaude, Launched: launched}
	}
	opts := []*TurnSession{nil, ts("x", bp(true)), ts("y", bp(false))}
	lower := ts("z", bp(true))
	for _, l := range []Ladder{LadderEntry, LadderQueue} {
		for _, auth := range []string{"", "m", "m2"} {
			for _, w := range opts {
				for _, p := range opts {
					for _, d := range opts {
						steps := []AskerMaterial{
							{Writer: w, AuthMachine: auth},
							{Writer: w, Previous: p, AuthMachine: auth},
							{Writer: w, Previous: p, Dispatcher: d, AuthMachine: auth},
						}
						for i, m := range steps {
							if !AskerSettled(m, l) {
								continue
							}
							full := m
							switch i {
							case 0:
								full.Previous, full.Dispatcher, full.Creator = lower, lower, lower
							case 1:
								full.Dispatcher, full.Creator = lower, lower
							case 2:
								full.Creator = lower
							}
							if a, b := AskerSessionOf(m, l), AskerSessionOf(full, l); a != b {
								t.Errorf("사다리 %d 단계 %d %+v: 정해졌다는데 아래 칸이 값을 바꾼다(%v → %v)", l, i, m, a, b)
							}
						}
					}
				}
			}
		}
	}
	if AskerSettled(AskerMaterial{Writer: ts("y", bp(false))}, LadderEntry) {
		t.Fatal("작업자 쓰기만으로 정해졌다고 한다 - 아래 칸을 못 읽는다")
	}
}

// 알림 하나의 계획이 쓸 제한: 묶음 없는 옛 알림은 지금 카드, 차례 밖에서 난 알림은 제한 없음, 같은 차례면 지금 제한, 다른 차례(다시 물음 ·
// 진행 중 · 차례 밖)면 멈춘다.
func TestNotificationAskedTable(t *testing.T) {
	a := &CardSession{ID: "s", Machine: "m", CC: "cc"}
	card := AskedLimit{Only: true, Asker: a}
	n := func(v int64) *int64 { return &v }
	cases := []struct {
		name  string
		bound *int64
		turn  int64
		card  AskedLimit
		want  AskedLimit
		stop  bool
	}{
		{"묶음 없음(이 판 앞의 알림) - 지금 카드", nil, 7, card, card, false},
		{"묶음 없음 · 지금 차례 밖", nil, 0, AskedLimit{}, AskedLimit{}, false},
		{"차례 밖에서 난 알림 - 뒤에 누가 물어도 제한 없음", n(0), 7, card, AskedLimit{}, false},
		{"같은 차례", n(7), 7, card, card, false},
		{"다시 물은 새 차례", n(7), 9, card, AskedLimit{}, true},
		{"차례가 끝났다(진행 중 · 차례 밖)", n(7), 0, AskedLimit{}, AskedLimit{}, true},
	}
	for _, c := range cases {
		got, stop := NotificationAsked(c.bound, c.turn, c.card)
		if stop != c.stop || got.Only != c.want.Only || got.Asker != c.want.Asker {
			t.Errorf("%s: = %+v, %v, want %+v, %v", c.name, got, stop, c.want, c.stop)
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
	// 진행 중(status:running)이 같이 붙은 카드는 보드의 「진행 중」 열이라 물은 차례 밖이다 - 사람 꼬리표가 남아 있어도.
	for _, labels := range [][]string{{StatusHumanDone, StatusRunning}, {StatusRunning, "status:owner-done"}, {StatusHuman, " status:running "}} {
		if AskedTurnOpen(labels) {
			t.Errorf("AskedTurnOpen(%q) = true, 진행 중이면 차례 밖이어야 한다", labels)
		}
		if !InRunning(labels) {
			t.Errorf("InRunning(%q) = false", labels)
		}
	}
}
