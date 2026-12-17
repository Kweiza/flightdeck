package judge

import "strings"

// 랜딩 차례 응답의 절차 고르기 - 설계 4.11 「머신 사이 랜딩」.
//
// 서버가 그 저장소와 세션의 워크트리를 **자기 파일시스템에서 본다**면(마운트가 있는 기기) 지금처럼 주 트리에서 ff 머지 · push 한다.
// 못 보면 그 세션은 서버가 읽는 저장소 밖이다 - 원격 기본 브랜치에 ff push 하는 원격 절차가 정본이다.
//
// ★ 모르면 원격이다. 원격 절차(fetch · rebase · push HEAD:<기본> · 주 트리 ff)는 저장소를 가진 어느 기기에서나 맞다 - 서버가 읽는
// 기기에서도 결과가 같다.
//
// ★ 이 판정은 표시용 길 고르기다 - 권한도 원장도 안 바꾼다. 경로가 우연히 같은 다른 기기(같은 홈 배치)는 「지금처럼」을 받지만, 지금
// 절차도 `git push origin <기본>` 으로 끝나 원격은 맞게 움직인다(서버 마운트의 주 트리만 다음 fetch 까지 늦다).
//
// ★ git 을 부르지 않는다(lstat · stat 만) - land 차례는 정의 없는 프로젝트에서 git 0 회다(subproject_tail_test 의 비용 단정).

// LandProcedureFacts 는 절차 고르기의 재료다. 서버가 모은다(service.landProcedure).
type LandProcedureFacts struct {
	MountOff        bool         // 서버가 마운트를 안 읽는다(FD_GIT_READER=observed-only) - 경로가 보여도 서버가 읽는 저장소가 아니다
	ProjectPath     string       // 서버가 읽는 저장소 경로(project.path, 비면 서버에 마운트가 없다)
	ProjectPresence PathPresence // 그 경로가 서버에서 디렉토리로 보이나
	Worktree        string       // 세션 카드의 워크트리(그 기기의 경로)
	TreePresence    PathPresence // 그 경로가 서버에서 디렉토리로 보이나
}

// LandProcedureRemote 는 원격 절차를 내야 하는가와 그 까닭 한 줄이다. 순수 함수다.
func LandProcedureRemote(f LandProcedureFacts) (remote bool, why string) {
	switch {
	case f.MountOff:
		return true, "서버가 저장소 마운트를 안 읽는다(FD_GIT_READER=observed-only)"
	case strings.TrimSpace(f.ProjectPath) == "":
		return true, "서버에 이 저장소의 마운트가 없다"
	case f.ProjectPresence != PathPresent:
		return true, "서버가 이 저장소의 마운트를 못 읽었다"
	case strings.TrimSpace(f.Worktree) == "":
		return true, "세션 카드에 워크트리 좌표가 없다"
	case f.TreePresence != PathPresent:
		return true, "서버에서 이 세션의 워크트리가 안 보인다(다른 기기)"
	}
	return false, ""
}
