package gitreader

import (
	"context"
	"errors"
	"strings"
)

// withoutGitVars 는 GIT_ 로 시작하는 변수를 모두 뺀 환경이다.
func withoutGitVars(parent []string) []string {
	out := make([]string, 0, len(parent))
	for _, kv := range parent {
		if !strings.HasPrefix(kv, "GIT_") {
			out = append(out, kv)
		}
	}
	return out
}

// CheckIgnore 는 워크트리 worktree 에서 리터럴 상대 경로 rel 이 git 무시 대상인가다(기기 쪽 첨부 거절 - 스펙 4.6.1). 같은 실행기(프로세스
// 그룹 · 기한 · 출력 상한)로 `git -c core.fsmonitor=false -c core.hooksPath=/dev/null check-ignore -q -- ./<rel>` 를 부르고, 바깥
// GIT_* 는 전부 지운다. ★ `--` 는 경로를 리터럴로 만들지 않는다 - check-ignore 도 인자를 pathspec 으로 풀어 `:(top)` · `:/` 같은 마법
// 머리를 읽는다(그 이름이 다른 파일 판정이 된다). check-ignore 는 --literal-pathspecs 를 거절하므로 `./` 를 앞에 붙여 마법 머리가 못 서게
// 한다(P12 - 패턴 문자는 check-ignore 가 원래 글자 그대로 잰다). 종료 0 = 무시(참), 1 = 아님(거짓), 그 밖(실행 실패 ·
// 128 · 기한)은 오류다 - 부르는 쪽은 오류를 「판정 못 함」으로 닫는다.
// git 이 추적 중인 파일은 무시 대상으로 안 나온다(git 의 기본 동작 그대로).
func (r *Reader) CheckIgnore(ctx context.Context, worktree, rel string) (bool, error) {
	if strings.TrimSpace(worktree) == "" || rel == "" || strings.HasPrefix(rel, "/") {
		return false, errors.New("워크트리 · 상대 경로가 비었거나 절대 경로다")
	}
	_, _, err := r.exec(ctx, worktree, limits{stdout: 4 << 10, stderr: 4 << 10, bareEnv: true},
		"-c", "core.fsmonitor=false", "-c", "core.hooksPath=/dev/null", "check-ignore", "-q", "--", "./"+rel)
	if err == nil {
		return true, nil
	}
	var ce *CommandError
	if errors.As(err, &ce) && ce.ExitCode == 1 && ce.Err == nil {
		return false, nil
	}
	return false, err
}
