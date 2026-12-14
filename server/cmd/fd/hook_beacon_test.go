//go:build linux

// ★ 이 파일이 리눅스 전용인 이유. 창 비콘의 좌표는 window.StartedOf 로 조상의 시작 시각을 읽어야 서는데, 그 함수는 리눅스 밖에서
// ErrUnsupported 를 낸다(proc_other.go). 옛 판의 훅은 리눅스에서만 창 비콘으로 카드를 rekey 했다 - 그 길이 걷혔는지를 그 플랫폼에서 잰다.
// 다른 플랫폼에서 t.Skip 으로 초록을 내는 대신 **빌드 대상에서 뺀다**.
package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/window"
)

// ★ 옛 판의 훅이 남긴 창 비콘(이 창의 앞 대화 카드 id 를 적은 것)이 있어도 /clear 는 새 카드다 - 훅은 그 비콘으로 카드를 rekey 하지
// 않고 비콘을 고쳐 쓰지도 않는다. 앞 대화의 카드는 옛 cc 와 든 것을 그대로 든다. 빈 카드 줄이 훅 쪽을 잰다 - 선점을 든 카드는 서버의
// rekey 거절이 따로 막으므로, 훅의 rekey 갈래를 되살리면 빈 카드 줄에서 카드가 한 장으로 합쳐져 빨개진다.
func TestClearIgnoresAWindowBeaconNamingTheOldCard(t *testing.T) {
	for _, c := range []struct {
		name  string
		claim bool
	}{{"빈 카드", false}, {"선점을 든 카드", true}} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			ctx := context.Background()
			cwd := t.TempDir()
			app := newApp(envOf(h.env), quietLogger(), cwd, strings.NewReader(""))
			if app.beaconDir == "" || !strings.HasPrefix(app.beaconDir, h.state) {
				t.Fatalf("대조 전제가 깨졌다 — 비콘 디렉토리 %q 가 하네스 밖이다", app.beaconDir)
			}
			wt := app.proj.Worktree

			if code, out := h.run(sessionStartPayload("cc-old", cwd), "hook", "session-start"); code != 0 {
				t.Fatalf("첫 SessionStart 훅 종료코드 %d: %s", code, out)
			}
			cards := cardsFor(t, h, app.machine, wt)
			if len(cards) != 1 {
				t.Fatalf("전제: 첫 훅 뒤 카드 %+v", cards)
			}
			old := cards[0]
			want := 0
			if c.claim {
				want = 1
				if err := h.st.AddItem(ctx, model.Item{Project: h.project, ID: "beacon-held", Title: "t", Body: "b", CreatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
				if _, err := h.st.ClaimItem(ctx, h.project, "beacon-held", old.ID, time.Time{}); err != nil {
					t.Fatal(err)
				}
			}

			// 옛 판의 MCP 가 심고 옛 판의 훅이 카드 id 를 적은 비콘을 이 프로세스(훅의 조상 사슬 위)의 좌표로 둔다.
			pid := os.Getpid()
			started, err := window.StartedOf(pid)
			if err != nil {
				t.Fatalf("이 프로세스의 시작 시각을 못 읽었다: %v", err)
			}
			key := window.Key{MachineID: app.machine, ClaudePID: pid, Started: started}
			if _, err := window.Plant(app.beaconDir, key, wt, "cc-old", time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := window.SaveIdentity(app.beaconDir, key, "cc-old", old.ID, time.Now()); err != nil {
				t.Fatal(err)
			}

			if code, out := h.run(sessionStartPayload("cc-new", cwd), "hook", "session-start"); code != 0 {
				t.Fatalf("/clear 뒤 SessionStart 훅 종료코드 %d: %s", code, out)
			}
			cards = cardsFor(t, h, app.machine, wt)
			if len(cards) != 2 {
				t.Fatalf("/clear 뒤 카드가 %d장이다(%+v) - 옛 비콘으로 카드를 rekey 했다", len(cards), cards)
			}
			got, err := h.st.GetSession(ctx, old.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.CCSessionID != "cc-old" {
				t.Fatalf("앞 대화의 카드 cc 가 %q 로 옮겨졌다", got.CCSessionID)
			}
			if held, _ := h.st.ClaimedItems(ctx, old.ID); len(held) != want {
				t.Fatalf("앞 대화의 카드 선점이 %v 다(want %d건)", held, want)
			}
			b, err := window.Load(app.beaconDir, key)
			if err != nil {
				t.Fatal(err)
			}
			if b.CCSessionID != "cc-old" || b.SessionID != old.ID {
				t.Fatalf("훅이 창 비콘을 고쳐 썼다(cc=%q session=%q)", b.CCSessionID, b.SessionID)
			}
		})
	}
}

// ★★ **비콘 가지치기를 훅이 정말 부르는가 — 그리고 어느 훅에서 부르는가.**
//
// 형제인 `a.pruneBinCache()` 는 앞 라운드에 잠겼는데 바로 위 `a.pruneWindows()` 한 줄만
// 안 잠겨 있었다: 그 줄을 지워도 cmd/fd 가 통째로 초록이었다(앞 라운드 실측). 앞 브랜치가
// 만든 결함이 아니라 선재 결함인데, 이제 옆에 잠긴 형제가 있어 비대칭이 선명하다.
//
// 안 잠기면 무엇이 사는가. pruneWindows 는 반환값이 없고 사유를 Debug 로만 남긴다 —
// 그것이 정한 바다(청소가 세션 시작을 막으면 안 된다). 그래서 호출이 리베이스에서 떨어져
// 나가도 화면·로그·종료코드 어디에도 신호가 없고, ~/.flightdeck/windows/ 에는 창이 죽을
// 때마다 파일이 하나씩 상한 없이 남는다. doctor 는 이 디렉토리의 **자리와 사유**만 찍지
// 항목 수를 안 찍으므로, 침묵으로 사는 회귀다.
//
// ★ **부르는가만 재지 않고 자리도 잰다.** 부르는가만 재면 runHook 머리에 한 줄 넣는 판이
// 초록이 되는데, 그것은 매 프롬프트(2초)·매 턴 끝(3초)마다 디렉토리를 훑는 것이다.
// 왜 안 되는지의 판정은 hook.go 의 pruneWindows 머리말에 있다 — 여기서 다시 적지 않는다.
// 표의 false 행 다섯이 그 판을 빨간불로 만든다.
//
// ★ 이 표가 **일부러 안 재는 것**: "남의 머신 비콘은 안 건드린다" · "못 읽는 파일은 안
// 지운다" · "죽은 것만 지운다"는 window.Prune 자신의 계약이고 internal/window/find_test.go
// 가 이미 세 갈래로 잠갔다. 여기서 또 재면 한 판정이 두 화면에 산다. 이 표의 좌표는
// **훅 이음매** 하나다 — 살아 있는 창을 함께 심는 것만 예외인데, 그것 없이는 alive 자리에
// `func(int) bool { return false }` 를 넘기는 배선(=디렉토리를 통째로 비운다)도 초록이기
// 때문이다. 그 배선의 손해는 되돌릴 수 없다(window.Prune 머리말).
//
// ★ 진짜 홈을 안 건드린다: 하네스가 FD_STATE_DIR 를 못박으므로 비콘 자리는 `h.state/windows`
// 다. 그 전제를 결과보다 **먼저** 단정한다 — 이 시험은 지우는 쪽이라, 자리가 어긋나면
// 개발자의 살아 있는 창 비콘을 날리고도 초록일 수 있다.
func TestOnlySessionStartHookPrunesWindowBeacons(t *testing.T) {
	cases := []struct {
		event  string
		prunes bool
	}{
		{"session-start", true},
		{"user-prompt", false},
		{"post-tool", false},
		{"pre-compact", false},
		{"stop", false},
		{"session-end", false},
	}
	for _, c := range cases {
		t.Run(c.event, func(t *testing.T) {
			h := newHarness(t)
			cwd := t.TempDir()

			app := newApp(envOf(h.env), quietLogger(), cwd, strings.NewReader(""))
			if app.beaconDir == "" {
				t.Fatal("대조 전제가 깨졌다 — App.beaconDir 가 비었다")
			}
			if !strings.HasPrefix(app.beaconDir, h.state) {
				t.Fatalf("비콘 디렉토리가 하네스 밖이다(%s) — 이 시험은 지우는 쪽이라 "+
					"사용자의 진짜 창 비콘을 날린다", app.beaconDir)
			}

			// Started 를 **틱이 아닌 문자열**로 둔다 - 이 시험의 좌표는 가지치기 하나다(심은 둘이 이 프로세스의 실제 창 좌표와 안 겹친다).
			dead := window.Key{MachineID: app.machine, ClaudePID: freePID(t), Started: "틱이아니다"}
			live := window.Key{MachineID: app.machine, ClaudePID: os.Getpid(), Started: "틱이아니다"}
			for _, k := range []window.Key{dead, live} {
				if _, err := window.Plant(app.beaconDir, k, app.proj.Worktree, "cc-딴창", time.Now()); err != nil {
					t.Fatalf("비콘 심기 실패(pid %d): %v", k.ClaudePID, err)
				}
				if _, err := os.Stat(filepath.Join(app.beaconDir, k.FileName())); err != nil {
					t.Fatalf("대조 전제가 깨졌다 — 심은 비콘이 자리에 없다(%s): %v", k.FileName(), err)
				}
			}

			if code, out := h.run(sessionStartPayload("cc-session-uuid-1", cwd), "hook", c.event); code != 0 {
				t.Fatalf("%s 훅 종료코드 %d:\n%s", c.event, code, out)
			}

			_, err := os.Stat(filepath.Join(app.beaconDir, dead.FileName()))
			switch {
			case c.prunes && err == nil:
				t.Errorf("죽은 창(pid %d)의 비콘이 남았다 — 훅이 가지치기를 안 불렀다. "+
					"그 한 줄이 없으면 %s 에 파일이 상한 없이 쌓이고, 실패를 Debug 로만 남기는 "+
					"설계라 어느 화면에도 신호가 안 뜬다", dead.ClaudePID, app.beaconDir)
			case !c.prunes && err != nil:
				t.Errorf("%s 훅이 죽은 창의 비콘을 지웠다 — 가지치기는 session-start 의 일이다. "+
					"이 이벤트는 훨씬 자주 돌거나 예산이 훨씬 작다(hooks.json 의 타임아웃·async 표시). "+
					"왜 session-start 뿐인지는 hook.go 의 pruneWindows 머리말에 있다", c.event)
			}
			if _, err := os.Stat(filepath.Join(app.beaconDir, live.FileName())); err != nil {
				t.Errorf("살아 있는 창(pid %d)의 비콘이 사라졌다 — 청소가 아니라 파괴다. "+
					"잃었다는 신호도 없다: %v",
					live.ClaudePID, err)
			}
		})
	}
}

// freePID 는 프로세스 표에 없는 pid 하나다. pid_max 위는 커널이 ESRCH 로 답한다.
//
// ★ 짧게 살다 죽은 자식의 pid 를 안 쓴다 — 거둔 pid 는 커널이 되쓸 수 있어서, 그 판은
// 아주 가끔 "죽은 창인데 살아 있다"로 빨간불이 난다. 재현이 안 되는 빨간불은 그 시험을
// 아무도 안 믿게 만든다.
//
// ★ internal/window/proc_linux_test.go 에 같은 이름의 헬퍼가 있다. 부르지 못한다 —
// 시험 헬퍼는 패키지 밖으로 안 나가고, 이 네 줄을 위해 window 에 시험 전용 API 를
// 뚫지는 않는다. 같은 상수(pid_max)를 읽으므로 두 사본이 갈릴 여지는 없다.
func freePID(t *testing.T) int {
	t.Helper()
	raw, err := os.ReadFile("/proc/sys/kernel/pid_max")
	if err != nil {
		t.Fatalf("pid_max 를 못 읽었다: %v", err)
	}
	max, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("pid_max 가 수가 아니다(%q): %v", raw, err)
	}
	return max + 1
}
