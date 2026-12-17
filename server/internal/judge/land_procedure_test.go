package judge

import (
	"strings"
	"testing"
)

func TestLandProcedureRemote(t *testing.T) {
	seen := LandProcedureFacts{ProjectPath: "/srv/repo", ProjectPresence: PathPresent, Worktree: "/srv/repo/wt", TreePresence: PathPresent}
	for _, tc := range []struct {
		name   string
		edit   func(*LandProcedureFacts)
		remote bool
	}{
		{"서버가 저장소와 워크트리를 보면 지금처럼", func(*LandProcedureFacts) {}, false},
		{"서버가 마운트를 안 읽으면(observed-only) 원격", func(f *LandProcedureFacts) { f.MountOff = true }, true},
		{"마운트가 없으면 원격", func(f *LandProcedureFacts) { f.ProjectPath = " " }, true},
		{"마운트를 못 읽으면 원격", func(f *LandProcedureFacts) { f.ProjectPresence = PathUnknown }, true},
		{"마운트가 사라졌으면 원격", func(f *LandProcedureFacts) { f.ProjectPresence = PathAbsent }, true},
		{"워크트리 좌표가 없으면 원격", func(f *LandProcedureFacts) { f.Worktree = "" }, true},
		{"워크트리가 안 보이면 다른 기기", func(f *LandProcedureFacts) { f.TreePresence = PathAbsent }, true},
		{"워크트리를 못 재면 원격", func(f *LandProcedureFacts) { f.TreePresence = PathUnknown }, true},
	} {
		f := seen
		tc.edit(&f)
		remote, why := LandProcedureRemote(f)
		if remote != tc.remote || (remote && why == "") || (!remote && why != "") {
			t.Errorf("%s: (%v, %q) - 원격 %v 여야 한다", tc.name, remote, why, tc.remote)
		}
		// 워크트리 쪽 까닭은 하나다 - 경로 존재를 가르지 않는다.
		if tc.remote && strings.Contains(tc.name, "워크트리") && why != LandTreeUnseenWhy {
			t.Errorf("%s: 까닭 %q - 고정 문구여야 한다", tc.name, why)
		}
	}
}

func TestLandRefRefusal(t *testing.T) {
	for _, ok := range []string{"main", "trunk", "release/1.2", "origin", "team-a/feat_x", "v1.0+build", "user@feat"} {
		if why := LandRefRefusal(ok); why != "" {
			t.Errorf("%q 를 거절했다: %s", ok, why)
		}
	}
	for _, bad := range []string{"", "-main", "--upload-pack=x", "a b", "a..b", "a@{1}", "a:b", "https://h/o/r", "x~1", "a^", "a?", "a*", "a[b",
		`a\b`, "main;rm${IFS}-rf${IFS}~", "a$(id)", "a`id`", "a|b", "a&b", "a'b", `a"b`, "a(b)", "a>b", "a<b", "a!b", "a#b", "a%b", "a=b", "a,b",
		"브랜치", "a\tb", "a\nb", "/a", "a/", "a.lock", "a.", ".a", "a//b", "@"} {
		if LandRefRefusal(bad) == "" {
			t.Errorf("%q 를 받았다 - 거절해야 한다", bad)
		}
	}
}
