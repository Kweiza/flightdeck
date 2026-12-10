package gitreader

import (
	"bytes"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

// 관측 그림자용 옵션 · 읽기(shadow.go)의 시험.

// UntrackedUnder 는 그 디렉토리 아래 미추적 파일 전부(무시 규칙 적용)를 저장소 상대로 내고, 상한을 넘으면 일부 대신 오류다.
func TestUntrackedUnder(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, "keep.txt", "k")
	write(t, repo, ".gitignore", "*.log\n")
	commit(t, repo, "init")
	write(t, repo, "d/a.go", "a")
	write(t, repo, "d/sub/b.go", "b")
	write(t, repo, "d/x.log", "ignored")
	write(t, repo, "e/c.go", "c")
	write(t, repo, "d*/z.go", "literal")
	r := New(repo)

	got, err := r.UntrackedUnder(ctxT(t), repo, "d/", 10)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if want := []string{"d/a.go", "d/sub/b.go"}; !slices.Equal(got, want) {
		t.Fatalf("미추적 %v, 기대 %v(무시 파일 · 다른 디렉토리 · 글롭 아님)", got, want)
	}
	// 경로는 글자 그대로다 - `d*/` 가 d/ 를 집지 않는다.
	if got, err := r.UntrackedUnder(ctxT(t), repo, "d*/", 10); err != nil || !slices.Equal(got, []string{"d*/z.go"}) {
		t.Fatalf("글자 그대로 경로 %v err=%v", got, err)
	}
	if _, err := r.UntrackedUnder(ctxT(t), repo, "d/", 1); !errors.Is(err, ErrUntrackedTooMany) {
		t.Fatalf("상한을 넘었는데 %v", err)
	}
	for _, bad := range []string{"", "d", "/d/", "-d/"} {
		if _, err := r.UntrackedUnder(ctxT(t), repo, bad, 10); err == nil {
			t.Errorf("디렉토리 %q 를 받았다", bad)
		}
	}
}

// WithStdoutCap 은 상한 없는 읽기의 출력을 묶는다(넘으면 닫힌 실패). WithRedactedLog 는 로그 · 오류에 경로 원문을 안 싣는다.
func TestShadowReaderCapAndRedaction(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, "secret-name.txt", "s")
	commit(t, repo, "init")
	if _, err := New(repo, WithStdoutCap(8)).Worktrees(ctxT(t)); !errors.Is(err, ErrStdoutOverflow) {
		t.Fatalf("stdout 상한을 넘었는데 %v", err)
	}
	if _, err := New(repo).Worktrees(ctxT(t)); err != nil {
		t.Fatalf("상한 없는 대조군 실패: %v", err)
	}

	var buf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	_, err := New(repo, WithRedactedLog(), WithLogger(log)).BranchTip(ctxT(t), "no-such-secret-branch")
	if err == nil {
		t.Fatal("없는 브랜치인데 오류가 없다")
	}
	// 로그에는 원문이 없다. 오류 값은 부르는 쪽(그림자)이 사유 코드(ReasonCode)로만 접는다 - 문구를 내보내지 않는다.
	for _, raw := range []string{repo, "no-such-secret-branch"} {
		if strings.Contains(buf.String(), raw) {
			t.Fatalf("줄인 로그에 원문 %q 가 있다:\n%s", raw, buf.String())
		}
	}
	if ReasonCode(err) == "" {
		t.Fatalf("실패에 사유 코드가 없다: %v", err)
	}
	// 대조군: 줄이지 않으면 원문이 있다(시험이 닿았다).
	buf.Reset()
	_, err = New(repo, WithLogger(log)).BranchTip(ctxT(t), "no-such-secret-branch")
	if !strings.Contains(buf.String()+err.Error(), "no-such-secret-branch") {
		t.Fatalf("대조군에도 원문이 없다 - 시험이 닿지 않았다")
	}
}
