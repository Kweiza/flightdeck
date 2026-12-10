package gitreader

import (
	"bytes"
	"context"
	"fmt"
	"strings"
)

// 서버의 관측 그림자(service/shadow.go)가 쓰는 정책 밖 옵션과 읽기다. 그림자 리더는 마운트 리더와 같은 git 을 부르되 호출당 시간 ·
// stdout 을 묶고, 로그 · 오류 문구에 경로 · stderr 원문을 싣지 않는다(이벤트 · 로그에 원문 0 - 그림자 설계 I6).

// WithStdoutCap 은 상한 없는 실행의 stdout 을 n 바이트로 묶는다(넘으면 ErrStdoutOverflow 로 닫힌 실패 - 일부를 내지 않는다). 0 이하는 무시한다.
func WithStdoutCap(n int64) Option {
	return func(r *Reader) {
		if n > 0 {
			r.stdoutCap = n
		}
	}
}

// WithRedactedLog 는 로그를 사유 코드 · 명령 이름 · 수만 남기는 처리기로 감싸고, git 실패의 오류 문구도 그 꼴로 줄인다(기기 정책의 redact 와
// 같은 처리기 - 나머지 정책은 안 건다).
func WithRedactedLog() Option {
	return func(r *Reader) { r.redact = true }
}

// ErrUntrackedTooMany 는 UntrackedUnder 가 상한을 넘은 것이다(일부를 내지 않는다).
var ErrUntrackedTooMany = fmt.Errorf("미추적 파일이 상한을 넘었다")

// UntrackedUnder 는 워크트리 worktree 의 디렉토리 dir(저장소 상대, `/` 로 끝남) 아래 미추적 파일 전부를 저장소 상대 경로로 낸다(무시 규칙을
// 따른다 - status 가 `d/` 로 요약한 그 디렉토리의 실제 파일). max 개를 넘으면 ErrUntrackedTooMany 다.
func (r *Reader) UntrackedUnder(ctx context.Context, worktree, dir string, max int) ([]string, error) {
	if dir == "" || !strings.HasSuffix(dir, "/") || strings.HasPrefix(dir, "/") || strings.HasPrefix(dir, "-") {
		return nil, fmt.Errorf("미추적 목록: 디렉토리는 `/` 로 끝나는 저장소 상대 경로여야 한다")
	}
	out, err := r.run(ctx, worktree, "ls-files", "--others", "--exclude-standard", "-z", "--full-name", "--", ":(top,literal)"+dir)
	if err != nil {
		return nil, fmt.Errorf("미추적 목록 실패: %w", err)
	}
	var files []string
	for _, f := range bytes.Split(out, []byte{0}) {
		if len(f) == 0 {
			continue
		}
		if len(files) >= max {
			return nil, ErrUntrackedTooMany
		}
		files = append(files, string(f))
	}
	return files, nil
}
