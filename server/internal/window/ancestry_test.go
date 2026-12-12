package window

import (
	"errors"
	"maps"
	"os"
	"reflect"
	"testing"
	"time"
)

// fakeTable 은 가짜 프로세스 표다. 시험이 진짜 /proc 을 안 건드리게 하는 씰이다.
func fakeTable(m map[int]int) func(int) (int, error) {
	return func(pid int) (int, error) {
		pp, ok := m[pid]
		if !ok {
			return 0, errors.New("그런 pid 가 없다")
		}
		return pp, nil
	}
}

func TestAncestorsWalksToTheTop(t *testing.T) {
	// 훅 → sh → claude → bash → tmux → init
	table := fakeTable(map[int]int{100: 200, 200: 300, 300: 400, 400: 500, 500: 1, 1: 0})
	got := Ancestors(100, table, 16)
	want := []int{100, 200, 300, 400, 500}
	if len(got) != len(want) {
		t.Fatalf("Ancestors = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("Ancestors = %v, want %v", got, want)
		}
	}
}

func TestAncestorsStopsAtMaxDepth(t *testing.T) {
	table := fakeTable(map[int]int{1: 1}) // ★ 자기 자신이 부모인 표 — 무한 순회 유발
	got := Ancestors(1, table, 4)
	if len(got) > 4 {
		t.Fatalf("깊이 제한을 안 지켰다: %v", got)
	}
}

func TestAncestorsStopsWhenTheTableBreaks(t *testing.T) {
	table := fakeTable(map[int]int{7: 8}) // 8 은 표에 없다
	got := Ancestors(7, table, 16)
	if len(got) != 2 || got[0] != 7 || got[1] != 8 {
		t.Fatalf("Ancestors = %v, want [7 8] — 읽히는 데까지는 내야 한다", got)
	}
}

// ★ 이 시험은 실제 OS 씰을 친다. 리눅스에서는 자기 부모를 읽어야 하고,
// 다른 플랫폼에서는 **오류여야 한다**(빈 값이 아니라).
func TestProcSealAgreesWithTheRuntime(t *testing.T) {
	pp, err := PPidOf(os.Getpid())
	if errors.Is(err, ErrUnsupported) {
		t.Skip("이 플랫폼은 계보를 못 읽는다 — 오류를 냈으므로 계약은 지켜졌다")
	}
	if err != nil {
		t.Fatalf("PPidOf: %v", err)
	}
	if pp != os.Getppid() {
		t.Fatalf("PPidOf(self) = %d, os.Getppid() = %d", pp, os.Getppid())
	}
	st, err := StartedOf(os.Getpid())
	if errors.Is(err, ErrUnsupported) {
		t.Skip("부모는 읽지만 시작 시각은 아직 안 읽는 플랫폼이다(darwin - proc_other.go) - 오류를 냈으므로 계약은 지켜졌다")
	}
	if err != nil {
		t.Fatalf("StartedOf: %v", err)
	}
	if st == "" {
		t.Fatal("StartedOf 가 빈 문자열을 냈다 — 빈 값은 모든 비콘을 통과시킨다")
	}
}

// fakeProcs 는 가짜 프로세스 표 씰이다: 부모 · 실행 경로 · argv.
func fakeProcs(pp map[int]int, exec map[int]string, argv map[int][]string) ProcSeal {
	return ProcSeal{
		PPid: fakeTable(pp),
		Exec: func(pid int) (string, error) {
			if e, ok := exec[pid]; ok {
				return e, nil
			}
			return "", errors.New("못 읽음")
		},
		Argv: func(pid int) ([]string, error) {
			if a, ok := argv[pid]; ok {
				return a, nil
			}
			return nil, errors.New("못 읽음")
		},
	}
}

// 훅(100) → bash(200) → claude(300) → 래퍼(400) → 앱(500) → 1
var obsTable = map[int]int{100: 200, 200: 300, 300: 400, 400: 500, 500: 1}

// obsExec 는 obsTable 의 사슬(훅 · 셸 · 하네스) 실행 경로에 more 를 더한다 - 사이 프로세스 이름 비교가 설 재료다.
func obsExec(more map[int]string) map[int]string {
	m := map[int]string{100: "/x/fd", 200: "/bin/bash", 300: "/u/bin/claude"}
	for k, v := range more {
		m[k] = v
	}
	return m
}

func TestObserveClaudeValidatesThePIDAgainstTheChain(t *testing.T) {
	seal := fakeProcs(obsTable, obsExec(map[int]string{400: "/opt/w/wrapper-exec"}), map[int][]string{300: {"claude", "--verbose"}})
	o := ObserveClaude(100, "300", seal, 24)
	if o.Why != "" || o.PID != 300 || o.Host != "/opt/w/wrapper-exec" || !reflect.DeepEqual(o.Argv, []string{"claude", "--verbose"}) ||
		!reflect.DeepEqual(o.Chain, []int{100, 200, 300}) {
		t.Fatalf("검증된 하네스 관측 = %+v", o)
	}
	// ★ 사슬에 없는 pid(물려받은 남의 환경)는 쓰지 않는다 - 그 pid 의 argv · 부모를 읽지 않는다.
	for _, env := range []string{"999", "600"} {
		if o := ObserveClaude(100, env, seal, 24); o.Why != ClaudeNotAncestor || o.PID != 0 || o.Argv != nil || o.Host != "" {
			t.Fatalf("사슬 밖 CLAUDE_PID=%s → %+v, 관측 실패여야 한다", env, o)
		}
	}
	// 깊이 상한 밖이면 사슬에 없는 것이다.
	if o := ObserveClaude(100, "300", seal, 2); o.Why != ClaudeNotAncestor {
		t.Fatalf("깊이 2 → %+v", o)
	}
	for _, env := range []string{"", "abc", "0", "1", "-5"} {
		if o := ObserveClaude(100, env, seal, 24); o.Why != ClaudeNoPID {
			t.Fatalf("CLAUDE_PID=%q → %+v", env, o)
		}
	}
}

func TestObserveClaudeParentFailures(t *testing.T) {
	argv := map[int][]string{300: {"claude", "-p"}}
	// 부모 실행 경로를 못 읽어도 argv 는 낸다(-p 판정은 부모 없이 선다).
	o := ObserveClaude(100, "300", fakeProcs(obsTable, obsExec(nil), argv), 24)
	if o.Why != ClaudeNoParent || o.Host != "" || !reflect.DeepEqual(o.Argv, argv[300]) || o.PID != 300 {
		t.Fatalf("부모 못 읽음 = %+v", o)
	}
	// 입양(부모 pid 1).
	o = ObserveClaude(100, "300", fakeProcs(map[int]int{100: 200, 200: 300, 300: 1}, obsExec(map[int]string{1: "/sbin/launchd"}), argv), 24)
	if o.Why != ClaudeAdopted || o.Host != "" {
		t.Fatalf("입양 = %+v", o)
	}
	// argv 를 못 읽으면 nil 이고(부모는 그대로 읽는다) 까닭은 no_argv 다 - 진단이 부모 못 읽음과 가른다.
	o = ObserveClaude(100, "300", fakeProcs(obsTable, obsExec(map[int]string{400: "/w"}), nil), 24)
	if o.Why != ClaudeNoArgv || o.Argv != nil || o.Host != "/w" || o.PID != 300 {
		t.Fatalf("argv 못 읽음 = %+v", o)
	}
}

// CLAUDE_PID 가 이 프로세스 자신이면 조상이 아니다(사슬의 첫 칸은 자기 자신이다) - 자기 실행 경로가 읽혀도 패닉 없이 관측 실패다.
func TestObserveClaudeRefusesItsOwnPID(t *testing.T) {
	seal := fakeProcs(obsTable, obsExec(map[int]string{400: "/w"}), map[int][]string{100: {"fd", "hook"}})
	if o := ObserveClaude(100, "100", seal, 24); o.Why != ClaudeNotAncestor || o.PID != 0 || o.Argv != nil || o.Host != "" {
		t.Fatalf("CLAUDE_PID = 자기 pid → %+v, 관측 실패여야 한다", o)
	}
}

// 이름 비교에 쓸 실행 경로(하네스 · 사이 프로세스)를 하나라도 못 읽으면 바깥 값인지 못 가리므로 모름이다 - 「못 읽음」을 「이름이 다름」으로
// 치면 물려받은 바깥 pid 의 argv · 부모로 안쪽 작업자를 판정한다. 대조: 사이가 없으면(하네스가 바로 부모) 이름을 안 읽는다.
func TestObserveClaudeUnreadableNamesAreUnknown(t *testing.T) {
	// 훅(100) → sh(200) → 안쪽 claude(300) → zsh(400) → 바깥 claude(500) → 래퍼(600)
	pp := map[int]int{100: 200, 200: 300, 300: 400, 400: 500, 500: 600, 600: 1}
	full := map[int]string{100: "/x/fd", 200: "/bin/sh", 300: "/u/bin/claude", 400: "/bin/zsh", 500: "/u/bin/claude", 600: "/opt/w/wrapper-exec"}
	argv := map[int][]string{300: {"claude", "-p", "x"}, 500: {"claude"}}
	for _, miss := range []int{300, 200, 500} { // 안쪽 하네스(리뷰가 짚은 꼴) · 셸 · 그 pid 자신
		exec := maps.Clone(full)
		delete(exec, miss)
		if o := ObserveClaude(100, "500", fakeProcs(pp, exec, argv), 24); o.Why != ClaudeNoExec || o.PID != 0 || o.Argv != nil || o.Host != "" {
			t.Fatalf("pid %d 의 실행 경로 못 읽음 → %+v, 모름이어야 한다", miss, o)
		}
	}
	// 사이가 없으면 이름을 안 읽는다: 하네스(300)가 훅(100)의 바로 부모.
	o := ObserveClaude(100, "300", fakeProcs(map[int]int{100: 300, 300: 400, 400: 1}, map[int]string{400: "/opt/w/wrapper-exec"}, argv), 24)
	if o.Why != "" || o.PID != 300 || o.Host != "/opt/w/wrapper-exec" {
		t.Fatalf("사이 없는 하네스 → %+v", o)
	}
}

func TestObserveClaudeWithinBudget(t *testing.T) {
	block := make(chan struct{})
	defer close(block)
	seal := fakeProcs(obsTable, obsExec(map[int]string{400: "/w"}), map[int][]string{300: {"claude"}})
	slow := seal
	slow.PPid = func(pid int) (int, error) { <-block; return seal.PPid(pid) }
	if o := ObserveClaudeWithin(20*time.Millisecond, 100, "300", slow, 24); o.Why != ClaudeBudget || o.PID != 0 {
		t.Fatalf("예산 초과 = %+v", o)
	}
	if o := ObserveClaudeWithin(time.Second, 100, "300", seal, 24); o.Why != "" || o.Host != "/w" {
		t.Fatalf("예산 안 = %+v", o)
	}
}

// 이 프로세스와 CLAUDE_PID 사이에 같은 이름의 하네스가 또 있으면(안쪽 하네스가 바깥 값을 물려받음) 바깥 하네스를 쓰지 않는다 - 모름.
// 대조: 사이가 셸뿐이면 그대로 쓴다.
func TestObserveClaudeRefusesAnInheritedOuterPID(t *testing.T) {
	// 훅(100) → sh(200) → 안쪽 claude(300) → zsh(400) → 바깥 claude(500) → 래퍼(600)
	pp := map[int]int{100: 200, 200: 300, 300: 400, 400: 500, 500: 600, 600: 1}
	exec := map[int]string{100: "/x/fd", 200: "/bin/sh", 300: "/u/bin/claude", 400: "/bin/zsh", 500: "/u/bin/claude", 600: "/opt/w/wrapper-exec"}
	argv := map[int][]string{300: {"claude", "-p", "x"}, 500: {"claude"}}
	if o := ObserveClaude(100, "500", fakeProcs(pp, exec, argv), 24); o.Why != ClaudeNested || o.PID != 0 || o.Argv != nil || o.Host != "" {
		t.Fatalf("물려받은 바깥 CLAUDE_PID → %+v, 모름이어야 한다", o)
	}
	if o := ObserveClaude(100, "300", fakeProcs(pp, exec, argv), 24); o.Why != "" || o.PID != 300 || o.Host != "/bin/zsh" {
		t.Fatalf("제 하네스 CLAUDE_PID → %+v", o)
	}
}
