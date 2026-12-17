package judge

import "testing"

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
	}
}
