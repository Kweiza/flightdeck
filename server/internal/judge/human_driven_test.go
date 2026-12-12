package judge

import (
	"fmt"
	"testing"
)

const wrapperHost = "/opt/wrapper/bin/orca-provider-exec" // 경로는 일반화한 값이다 - 판정은 basename 만 본다

// 사람 손 판정의 금 표. 규칙 다섯 · 순서 · 모름 · 끄는 손잡이를 한 표에 둔다. 각 줄의 「규칙」은 그 줄을 결정하는 규칙 번호다 - 변이로
// 그 규칙 줄을 지우면 그 번호의 줄이 빨개져야 한다.
func TestHumanDrivenGolden(t *testing.T) {
	cases := []struct {
		name string
		rule int
		in   HumanObs
		want Human
	}{
		// 규칙 1: ATTENDED=1 → 예(env) - 부모 · argv 를 못 재도, -p 가 있어도(규칙 2 보다 앞).
		{"터미널 대화형", 1, HumanObs{Attended: strp("1"), Entrypoint: "cli", Argv: []string{"claude"}, Host: "/bin/zsh"}, Human{HumanYes, HumanViaEnv}},
		{"ATTENDED=1 · 관측 실패", 1, HumanObs{Attended: strp("1")}, Human{HumanYes, HumanViaEnv}},
		{"ATTENDED=1 이 -p 보다 앞", 1, HumanObs{Attended: strp(" 1 "), Argv: []string{"claude", "-p", "x"}, Host: "/bin/zsh"}, Human{HumanYes, HumanViaEnv}},
		// 규칙 2: 구조화 argv 의 -p · --print → 아니오(print) - 래퍼 짝이 맞아도, 부모를 못 재도(규칙 3 · 4 보다 앞).
		{"래퍼 아래 -p", 2, HumanObs{Attended: strp("0"), Entrypoint: "orca", Argv: []string{"claude", "-p", "say ok"}, Host: wrapperHost}, Human{HumanNo, HumanViaPrint}},
		{"--print · 부모 못 잼", 2, HumanObs{Attended: strp("0"), Argv: []string{"claude", "--model", "haiku", "--print", "hi"}}, Human{HumanNo, HumanViaPrint}},
		// 규칙 3: 부모를 못 쟀거나 입양 뿌리 → 모름.
		{"관측 실패(부모 없음)", 3, HumanObs{Attended: strp("0"), Entrypoint: "orca", Argv: []string{"claude"}}, Human{HumanUnknown, HumanViaUnobserved}},
		{"관측 실패(argv 도 없음)", 3, HumanObs{Attended: strp("0"), Entrypoint: "cli"}, Human{HumanUnknown, HumanViaUnobserved}},
		{"argv 못 읽음 · 래퍼 부모", 3, HumanObs{Attended: strp("0"), Entrypoint: "orca", Host: wrapperHost}, Human{HumanUnknown, HumanViaUnobserved}},
		{"입양 launchd", 3, HumanObs{Attended: strp("0"), Entrypoint: "orca", Argv: []string{"claude"}, Host: "/sbin/launchd"}, Human{HumanUnknown, HumanViaUnobserved}},
		{"입양 systemd", 3, HumanObs{Entrypoint: "orca", Argv: []string{"claude"}, Host: "/usr/lib/systemd/systemd"}, Human{HumanUnknown, HumanViaUnobserved}},
		{"입양 init", 3, HumanObs{Entrypoint: "orca", Argv: []string{"claude"}, Host: "/sbin/init"}, Human{HumanUnknown, HumanViaUnobserved}},
		// 규칙 4: entrypoint 와 부모 basename 이 같은 래퍼 짝 → 예(wrapper).
		{"래퍼 채팅 세션", 4, HumanObs{Attended: strp("0"), Entrypoint: "orca", Argv: []string{"claude", "--output-format", "stream-json", "--input-format", "stream-json"}, Host: wrapperHost}, Human{HumanYes, HumanViaWrapper}},
		{"래퍼 · 상대 경로 exec", 4, HumanObs{Entrypoint: "orca", Argv: []string{"claude"}, Host: "orca-provider-exec"}, Human{HumanYes, HumanViaWrapper}},
		{"설정이 더한 래퍼", 4, HumanObs{Attended: strp("0"), Entrypoint: "deskapp", Argv: []string{"claude"}, Host: "/x/deskapp-helper",
			Wrappers: []HumanWrapper{{"deskapp", "deskapp-helper"}}}, Human{HumanYes, HumanViaWrapper}},
		// 규칙 5: 그 밖 → 옛 규칙.
		{"래퍼 entrypoint 물려받은 셸 자식", 5, HumanObs{Attended: strp("0"), Entrypoint: "orca", Argv: []string{"claude"}, Host: "/bin/zsh"}, Human{HumanNo, HumanViaLegacy}},
		{"부모만 래퍼 · entrypoint 다름", 5, HumanObs{Attended: strp("0"), Entrypoint: "sdk-cli", Argv: []string{"claude"}, Host: wrapperHost}, Human{HumanNo, HumanViaLegacy}},
		{"래퍼 꼴 파이프 · 부모 python", 5, HumanObs{Attended: strp("0"), Entrypoint: "orca", Argv: []string{"claude", "--input-format", "stream-json"}, Host: "/usr/bin/python3"}, Human{HumanNo, HumanViaLegacy}},
		{"ATTENDED 없음 · cli", 5, HumanObs{Entrypoint: "cli", Argv: []string{"claude"}, Host: "/bin/zsh"}, Human{HumanYes, HumanViaLegacy}},
		{"ATTENDED 없음 · sdk", 5, HumanObs{Entrypoint: "sdk-cli", Argv: []string{"claude"}, Host: "/bin/zsh"}, Human{HumanNo, HumanViaLegacy}},
		{"프롬프트 글 속 -p 는 옵션이 아님", 5, HumanObs{Attended: strp("0"), Entrypoint: "sdk-cli", Argv: []string{"claude", "use -p flag"}, Host: "/bin/zsh"}, Human{HumanNo, HumanViaLegacy}},
		{"-- 뒤 -p 는 위치 인자", 4, HumanObs{Attended: strp("0"), Entrypoint: "orca", Argv: []string{"claude", "--", "-p"}, Host: wrapperHost}, Human{HumanYes, HumanViaWrapper}},
		// 끄는 손잡이: 옛 규칙 하나.
		{"끔 · 래퍼 세션은 옛 아니오", 0, HumanObs{Legacy: true, Attended: strp("0"), Entrypoint: "orca", Argv: []string{"claude"}, Host: wrapperHost}, Human{HumanNo, HumanViaLegacy}},
		{"끔 · 터미널은 옛 예", 0, HumanObs{Legacy: true, Attended: strp("1")}, Human{HumanYes, HumanViaLegacy}},
	}
	for _, c := range cases {
		c := c
		t.Run(fmt.Sprintf("규칙%d·%s", c.rule, c.name), func(t *testing.T) {
			in := c.in
			if in.Wrappers == nil {
				in.Wrappers = DefaultHumanWrappers
			}
			if got := HumanDriven(in); got != c.want {
				t.Fatalf("HumanDriven = %+v, want %+v", got, c.want)
			}
		})
	}
}

// 원장 값 · 라우팅 값: 모름은 원장에 nil(안 적음), 라우팅은 옛 규칙으로 메운다.
func TestHumanAttendedAndRouting(t *testing.T) {
	if v := (Human{Verdict: HumanYes}).Attended(); v == nil || !*v {
		t.Fatalf("예 → %v, 참이어야 한다", v)
	}
	if v := (Human{Verdict: HumanNo}).Attended(); v == nil || *v {
		t.Fatalf("아니오 → %v, 거짓이어야 한다", v)
	}
	if v := (Human{Verdict: HumanUnknown}).Attended(); v != nil {
		t.Fatalf("모름 → %v, nil 이어야 한다(원장에 안 적는다)", *v)
	}
	unk := Human{Verdict: HumanUnknown, Via: HumanViaUnobserved}
	if !unk.Routing(HumanObs{Entrypoint: "cli"}) {
		t.Fatal("모름 · 옛 규칙 예 → 라우팅 거짓, 옛 규칙 값(참)이어야 한다")
	}
	if unk.Routing(HumanObs{Attended: strp("0"), Entrypoint: "cli"}) {
		t.Fatal("모름 · 옛 규칙 아니오 → 라우팅 참, 거짓이어야 한다")
	}
	if !(Human{Verdict: HumanYes}).Routing(HumanObs{Attended: strp("0")}) {
		t.Fatal("예 → 라우팅은 판정 값(참)이어야 한다 - 옛 규칙으로 덮지 않는다")
	}
}

func TestPrintMode(t *testing.T) {
	for _, c := range []struct {
		argv []string
		want bool
	}{
		{nil, false},
		{[]string{"-p"}, false}, // argv[0] 은 실행 파일이다
		{[]string{"claude", "-p"}, true},
		{[]string{"claude", "--print"}, true},
		{[]string{"claude", "--model", "haiku", "-p", "hi"}, true},
		{[]string{"claude", "--", "-p"}, false},
		{[]string{"claude", "say -p please"}, false},
		{[]string{"claude", "-pp"}, false},
		{[]string{"claude", "--printer"}, false},
	} {
		if got := PrintMode(c.argv); got != c.want {
			t.Errorf("PrintMode(%q) = %v, want %v", c.argv, got, c.want)
		}
	}
}
