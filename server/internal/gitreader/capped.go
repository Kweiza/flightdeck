package gitreader

import (
	"bytes"
	"context"
	"errors"
	"time"
)

// 상한 있는 실행 - 바깥 프로세스의 출력은 흐름(stdout · stderr)마다 **읽는 즉시** 바이트로 묶는다.
//
// ★ 왜 따로 있나. run 은 두 흐름을 다 버퍼에 담은 뒤에 오류 문구만 자른다. 저장소 내용(거대 나무 · 긴 이름 · 깨진 설정이 쏟는
// 경고)이 출력 크기를 정하는 읽기에서 그러면, 한 요청이 서버 메모리를 저장소 크기만큼 잡는다. 나무 사실(tree.go)은 그런 읽기라
// 이 실행기만 쓴다. 넘치면 자른 출력을 내지 않고 **닫힌 실패**다 - 잘린 최상위 목록은 잘린 뒤 이름을 「새 최상위」로 만든다.

// ErrStdoutOverflow · ErrStderrOverflow 는 그 흐름이 상한을 넘어 프로세스를 죽였다는 표식이다(errors.Is). 그때 출력은 하나도 안 낸다.
var (
	ErrStdoutOverflow = errors.New("git stdout 이 상한을 넘어 읽기를 멈췄다")
	ErrStderrOverflow = errors.New("git stderr 가 상한을 넘어 읽기를 멈췄다")
)

// errCapReached 는 capWriter 가 복사 고루틴을 멈추려고 내는 오류다. 밖으로는 흐름별 표식(위 둘)으로 바뀌어 나간다(exec).
var errCapReached = errors.New("출력 상한에 닿았다")

// limits 는 git 한 번의 흐름별 출력 상한(바이트)이다. 0 이면 그 흐름은 다 읽는다(run).
type limits struct {
	stdout, stderr int64
	// bareEnv 면 부모 환경의 GIT_* 를 **전부** 지운다(이름 목록이 아니라 접두로) - 세션이 댄 저장소에서 부르는 판정(CheckIgnore)이 바깥
	// GIT_DIR · GIT_WORK_TREE · GIT_INDEX_FILE 같은 값에 끌려가지 않게.
	bareEnv bool
}

// 상한 있는 실행의 상한들이다.
const (
	// smallStdoutMax 는 답이 몇 줄인 명령(rev-parse · for-each-ref · config · version)의 stdout 상한이다.
	smallStdoutMax = 64 << 10
	// stderrMax 는 상한 있는 실행의 stderr 상한이다. 정상 실행의 stderr 는 경고 몇 줄이다.
	stderrMax = 64 << 10
	// waitDelay 는 죽인 뒤 Wait 가 파이프 닫힘을 기다리는 상한이다(손자 프로세스가 파이프를 쥐어도 돌아오게).
	waitDelay = 2 * time.Second
)

// runCapped 는 **저장소 경로에서만** git 을 한 번 부르고(-C 에 다른 자리를 받지 않는다 - 세션이 댄 워크트리 경로를 열지 않는다),
// stdout 은 stdoutMax, stderr 는 stderrMax 바이트에서 끊는다. 성공해도 stderr 를 낸다(경고가 결과의 완전성을 말하는 명령이 있다).
func (r *Reader) runCapped(ctx context.Context, stdoutMax int64, args ...string) (stdout, stderr []byte, err error) {
	return r.exec(ctx, "", limits{stdout: stdoutMax, stderr: stderrMax}, args...)
}

// capWriter 는 limit 바이트까지만 받는 Writer 다. 넘는 쓰기가 오면 limit 까지만 담고 over 를 세운 뒤 kill 로 프로세스를 죽이고 오류를
// 낸다 - os/exec 의 복사 고루틴은 그 오류로 멈추고 파이프를 닫는다. limit 가 0 이면 다 받는다. 흐름 하나를 고루틴 하나가 쓰고, 읽기는
// Wait 뒤에만 한다.
//
// drop 이면 넘침이 실패가 아니다: limit 까지만 담고 그 뒤는 **읽어서 버린다**(truncated 를 세운다, 프로세스를 안 죽인다). 정책 Reader 의
// stderr 가 이것이다(policy.go) - 파일마다 경고를 내는 설정(core.autocrlf · safecrlf)의 큰 저장소에서 stderr 가 넘쳤다고 축을 영구
// 실패로 접지 않는다. 읽기는 계속한다 - 안 읽으면 git 이 꽉 찬 파이프에 서서 시간 상한까지 간다.
type capWriter struct {
	limit     int64
	kill      context.CancelFunc
	drop      bool
	buf       bytes.Buffer
	over      bool
	truncated bool
}

func (w *capWriter) Write(p []byte) (int, error) {
	if w.over {
		return 0, errCapReached
	}
	if w.limit > 0 && int64(w.buf.Len())+int64(len(p)) > w.limit {
		w.buf.Write(p[:w.limit-int64(w.buf.Len())])
		if w.drop {
			w.truncated = true
			return len(p), nil
		}
		w.over = true
		w.kill()
		return 0, errCapReached
	}
	return w.buf.Write(p)
}
