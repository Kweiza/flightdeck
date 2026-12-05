package judge

import (
	"slices"
	"testing"

	"github.com/kweiza/flightdeck/internal/model"
)

func notifyBool(b bool) *bool { return &b }

// 조정 세션으로 세는 띄움 기록은 claude 하네스 · attended 가 참으로 관측된 것 하나뿐이다(미상은 세지 않는다).
func TestLaunchedCoordinatorCountsOnlyObservedHumanClaude(t *testing.T) {
	for _, c := range []struct {
		harness  string
		attended *bool
		want     bool
	}{
		{model.HarnessClaude, notifyBool(true), true},
		{model.HarnessClaude, notifyBool(false), false},
		{model.HarnessClaude, nil, false},
		{"", notifyBool(true), false},
		{"codex", notifyBool(true), false},
	} {
		if got := LaunchedCoordinator(c.harness, c.attended); got != c.want {
			t.Errorf("LaunchedCoordinator(%q, %v) = %v (%v)", c.harness, c.attended, got, c.want)
		}
	}
}

// 받는 계정 표: ask 는 서브 프로젝트 S 의 조정 → 프로젝트 P 의 조정(띄운 자리 무관 · 모르는 자리 포함) → 만든 계정, 그 밖은 쥔 세션
// → 만든 계정. 동작한 계정을 빼지 않고, 받는 계정은 중복 없이 정렬된다. 아무도 없으면 줄도 빈 글이다.
func TestNotifyRecipientsTable(t *testing.T) {
	scope := SubprojectScopeOf("p", Roster{Root: "p"}, []model.Subproject{{Name: "board", Paths: []string{"board"}}})
	board, root, other := "board", "", "server"
	claude := func(acct string, rel *string) LaunchedSession {
		return LaunchedSession{Account: acct, Rel: rel, Harness: model.HarnessClaude, Attended: notifyBool(true)}
	}
	for _, c := range []struct {
		name     string
		in       NotifyInput
		rule     string
		accounts []string
	}{
		{"쥔 세션", NotifyInput{Kind: NotifyComment, Claimer: "b", Creator: "a"}, RuleClaimer, []string{"b"}},
		{"만든 계정", NotifyInput{Kind: NotifyDone, Creator: "a"}, RuleCreator, []string{"a"}},
		{"아무도 없다", NotifyInput{Kind: NotifyMove}, "", nil},
		{"닫을 차례도 같은 줄", NotifyInput{Kind: NotifyChildrenClosed, Claimer: "c", Creator: "a"}, RuleClaimer, []string{"c"}},
		{"ask 는 쥔 세션을 안 본다", NotifyInput{Kind: NotifyAsk, Claimer: "b", Creator: "a"}, RuleCreator, []string{"a"}},
		{"ask 서브 프로젝트", NotifyInput{Kind: NotifyAsk, Creator: "z", Sub: "board", Scope: scope,
			Launched: []LaunchedSession{claude("b", &board), claude("a", &root), claude("b", &board)}}, RuleCoordinatorsSub, []string{"b"}},
		{"ask 서브 프로젝트에 띄운 사람이 없으면 프로젝트", NotifyInput{Kind: NotifyAsk, Creator: "z", Sub: "board", Scope: scope,
			Launched: []LaunchedSession{claude("c", &other), claude("a", nil)}}, RuleCoordinators, []string{"a", "c"}},
		{"ask 갈래가 루트면 프로젝트", NotifyInput{Kind: NotifyAsk, Creator: "z", Scope: scope,
			Launched: []LaunchedSession{claude("b", &board)}}, RuleCoordinators, []string{"b"}},
		{"ask 무인 · 미상은 안 센다", NotifyInput{Kind: NotifyAsk, Creator: "z", Launched: []LaunchedSession{
			{Account: "a", Harness: model.HarnessClaude, Attended: notifyBool(false)},
			{Account: "b", Harness: model.HarnessClaude},
			{Account: "c", Harness: "codex", Attended: notifyBool(true)},
			{Account: "", Harness: model.HarnessClaude, Attended: notifyBool(true)},
		}}, RuleCreator, []string{"z"}},
		{"ask 아무도 없다", NotifyInput{Kind: NotifyAsk}, "", nil},
	} {
		rule, accounts := NotifyRecipients(c.in)
		if rule != c.rule || !slices.Equal(accounts, c.accounts) {
			t.Errorf("%s: %q %v (기대 %q %v)", c.name, rule, accounts, c.rule, c.accounts)
		}
	}
}

func TestNotifyKindsAreKnown(t *testing.T) {
	for _, k := range NotifyKinds {
		if !KnownNotifyKind(k) {
			t.Errorf("%s 를 모른다", k)
		}
	}
	if KnownNotifyKind("ring") || len(NotifyKinds) != 8 {
		t.Errorf("알림 종류 목록이 다르다: %v", NotifyKinds)
	}
}
