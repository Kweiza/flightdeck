//go:build darwin || linux

package attach

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/kweiza/flightdeck/internal/board"
)

// 리뷰 처방 고침(설계 14절)의 internal/attach 몫 시험.

const otherCC = "99999999-1111-4222-8333-444455556666"

// TestScratchZoneHoldsWithoutSession 은 P1 이다: cc 를 몰라도 임시 뿌리는 지키는 구역이라, attach_roots 가 그 구역을 덮어도 그 안 파일
// (이 세션 · 남의 세션 모두)은 못 올림이고 서버에 0 이다. 임시 뿌리의 주인 · 권한을 입증 못 해도(0o777) 같다.
func TestScratchZoneHoldsWithoutSession(t *testing.T) {
	r := newRig(t)
	f := r.write(filepath.Join(r.tmp, "-slug", otherCC, "scratchpad", "o.png"), png(80, 2))
	r.cc = ""
	env := r.env()
	env.Scope.Roots = append(env.Scope.Roots, idRoot(t, r.tmp))
	run := NewRun(env)
	defer run.Close()
	run.Body(context.Background(), "그림: "+f, "")
	if e := run.Entries(); e[0].Reason != ReasonNoSession {
		t.Fatalf("세션 모름 + attach_roots 가 임시 뿌리를 덮음: %+v", e)
	}
	// 입증 못 한 임시 뿌리(남이 쓸 수 있음)는 cc 가 맞아도 구역 안 파일을 안 푼다
	r.cc = testCC
	mine := r.write(filepath.Join(r.tmp, "-slug", testCC, "scratchpad", "m.png"), png(80, 3))
	if err := os.Chmod(r.tmp, 0o777); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(r.tmp, 0o700) })
	env = r.env()
	env.Scope.Roots = append(env.Scope.Roots, idRoot(t, r.tmp))
	run2 := NewRun(env)
	defer run2.Close()
	run2.Body(context.Background(), "그림: "+mine, "")
	if e := run2.Entries(); e[0].Reason != ReasonScratchUnproven {
		t.Fatalf("입증 못 한 임시 뿌리: %+v", e)
	}
	if r.srv.heads+r.srv.puts != 0 {
		t.Fatalf("지키는 구역 안 파일이 서버에 갔다: HEAD %d PUT %d", r.srv.heads, r.srv.puts)
	}
}

// TestOtherSessionIsRefusedBeforeOpen 은 m5 다: 남의 cc 스크래치는 열기 전에(어휘 거름) 거절한다.
func TestOtherSessionIsRefusedBeforeOpen(t *testing.T) {
	r := newRig(t)
	f := r.write(filepath.Join(r.tmp, "-slug", otherCC, "o.png"), png(80, 2))
	opened := 0
	seamBeforeOpen = func(string) { opened++ }
	t.Cleanup(func() { seamBeforeOpen = nil })
	if _, ents := r.run("그림: " + f); ents[0].Reason != ReasonOtherSession || opened != 0 {
		t.Fatalf("남의 cc: %+v · 연 수 %d", ents, opened)
	}
}

// TestSlugSecretWordIsNotChecked 는 P3 의 스크래치 몫이다: 작업 폴더에서 나온 slug 에 비밀 낱말(private · key)이 있어도 이 세션 스크래치
// 첨부는 올라간다(slug 는 뿌리 몫이라 거절 규칙이 안 본다). 그 아래 조각의 비밀 낱말은 그대로 거절이다.
func TestSlugSecretWordIsNotChecked(t *testing.T) {
	r := newRig(t)
	ok := r.write(filepath.Join(r.tmp, "-home-x-work-private-keyboard", testCC, "scratchpad", "a.png"), png(70, 1))
	bad := r.write(filepath.Join(r.tmp, "-Users-x-proj", testCC, "private", "b.png"), png(70, 2))
	_, ents := r.run("그림: " + ok + "\n그림: " + bad)
	if ents[0].Outcome != Uploaded || ents[1].Reason != ReasonSecret {
		t.Fatalf("slug 비밀 낱말: %+v", ents)
	}
}

// TestNestedRootKeepsUpperDenial 은 P3 의 겹친 뿌리 몫이다: 위 뿌리 기준으로 금지인 마디(.secret · private)가 아래 뿌리 자체가 돼도 그
// 아래 파일은 위 뿌리 기준 거절로 못 올린다(적힌 경로 · 실경로 둘 다).
func TestNestedRootKeepsUpperDenial(t *testing.T) {
	for _, sub := range []string{".hidden", "private"} {
		r := newRig(t)
		inner := filepath.Join(r.root, sub)
		f := r.write(filepath.Join(inner, "a.png"), png(70, 1))
		env := r.env()
		env.Scope.Roots = append(env.Scope.Roots, idRoot(t, inner))
		run := NewRun(env)
		run.Body(context.Background(), "그림: "+f, "")
		run.Close()
		if e := run.Entries(); e[0].Outcome != Failed || (e[0].Reason != ReasonHidden && e[0].Reason != ReasonSecret) {
			t.Fatalf("%s: 위 뿌리 금지 마디가 아래 뿌리로 풀렸다: %+v", sub, e)
		}
		// 아래 뿌리만 허가했으면(위 뿌리 없음) 그 마디는 뿌리 몫이라 통과한다 - 위 뿌리가 있을 때만 거절이 산다(한 겹 확인)
		env.Scope.Roots = []Root{idRoot(t, inner)}
		run = NewRun(env)
		run.Body(context.Background(), "그림: "+f, "")
		run.Close()
		if e := run.Entries(); e[0].Outcome != Uploaded {
			t.Fatalf("%s: 아래 뿌리 하나면 올라가야 한다: %+v", sub, e)
		}
	}
}

// TestReceivedLinesAreRebuilt 는 P4 다: 받은 att 줄 이름 칸 · 못 올림 줄의 경로는 밑이름 · 고정 사유로 다시 지어져 본문에 경로가 안 남는다.
func TestReceivedLinesAreRebuilt(t *testing.T) {
	r := newRig(t)
	sha := hexSHA([]byte("x"))
	in := "그림: att:sha256:" + sha + " /Users/x/secret/a.png\n" +
		"파일: (못 올림: /Users/x/b.png, 허용 폴더 밖)\n" +
		"영상: (못 올림: /Users/x/c.mp4, 아무 글 /etc)\n" +
		"그림: att:sha256:" + sha + " ok.png\n" +
		"그림: (못 올림: d.png, " + ReasonOutside + ")\n"
	if !Candidates(in) {
		t.Fatal("다시 지을 줄이 있는데 후보가 없다고 한다")
	}
	out, ents := r.run(in)
	want := "그림: att:sha256:" + sha + " a.png\n" +
		"파일: (못 올림: b.png, " + ReasonOutside + ")\n" +
		"영상: (못 올림: c.mp4, " + ReasonHandWritten + ")\n" +
		"그림: att:sha256:" + sha + " ok.png\n" +
		"그림: (못 올림: d.png, " + ReasonOutside + ")\n"
	if out != want || strings.Contains(out, "/Users") || len(ents) != 0 {
		t.Fatalf("다시 짓기:\n%s\n엔트리 %+v", out, ents)
	}
	// 엄격 꼴 줄만 있으면 후보가 아니다(아무 일도 안 한다)
	if Candidates("그림: att:sha256:" + sha + " ok.png\n그림: (못 올림: d.png, " + ReasonOutside + ")") {
		t.Fatal("엄격 꼴 줄을 후보로 봤다")
	}
	for _, v := range []string{"(못 올림: a.png, 상한 초과(그림 20 MiB))", "(못 올림: a.png, 서버 오류 502)"} {
		if got, _ := Normalize(v); got != v {
			t.Fatalf("숫자 사유 꼴이 다시 지어졌다: %q → %q", v, got)
		}
	}
}

// TestSnapshotUnlinkFailureStops 는 P13 이다: 사본 이름 지우기가 실패하면 쓰지 않고 사본 자리에 아무것도 남기지 않는다.
func TestSnapshotUnlinkFailureStops(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.root, "a.png"), png(70, 1))
	calls := 0
	removeFn = func(name string) error {
		calls++
		if calls == 1 {
			return errors.New("끼운 실패")
		}
		return os.Remove(name)
	}
	t.Cleanup(func() { removeFn = os.Remove })
	if _, ents := r.run("그림: " + p); ents[0].Reason != ReasonNoCopy || r.srv.heads != 0 {
		t.Fatalf("unlink 실패: %+v", ents)
	}
	if left, _ := os.ReadDir(filepath.Join(r.state, "attach-tmp")); len(left) != 0 {
		t.Fatalf("사본 자리에 %d개가 남았다", len(left))
	}
}

// TestOverCountBeforeOpen 은 P13 이다: 서로 다른 sha 64개가 찬 본문의 새 경로는 열지도 사본을 뜨지도 않는다.
func TestOverCountBeforeOpen(t *testing.T) {
	r := newRig(t)
	var b strings.Builder
	for i := 0; i < board.AttachmentRefsMax; i++ {
		b.WriteString("그림: att:sha256:" + hexSHA([]byte{byte(i), byte(i >> 8)}) + "\n")
	}
	p := r.write(filepath.Join(r.root, "n.png"), png(100, 1))
	opened := 0
	seamBeforeOpen = func(string) { opened++ }
	t.Cleanup(func() { seamBeforeOpen = nil })
	if _, ents := r.run(b.String() + "그림: " + p); ents[0].Reason != ReasonOverCount || opened != 0 {
		t.Fatalf("64 찬 뒤 새 경로: %+v · 연 수 %d", ents, opened)
	}
}

// TestCopyBudgetAndSnapshotClose 는 P13 이다: 한 쓰기의 사본 바이트 합계 예산을 넘는 파일은 사본 전에 못 올림이고, 사본은 서버 결과 뒤
// 곧바로 닫힌다(쓰기 끝까지 쥐지 않는다).
func TestCopyBudgetAndSnapshotClose(t *testing.T) {
	r := newRig(t)
	a := r.write(filepath.Join(r.root, "a.png"), png(300, 1))
	b := r.write(filepath.Join(r.root, "b.png"), png(300, 2))
	env := r.env()
	env.CopyBudget = 400
	run := NewRun(env)
	defer run.Close()
	run.Body(context.Background(), "그림: "+a+"\n그림: "+b, "")
	e := run.Entries()
	if e[0].Outcome != Uploaded || e[1].Reason != ReasonCopyBudget {
		t.Fatalf("복사 예산: %+v", e)
	}
	for p, l := range run.local {
		if l.snap != nil {
			t.Fatalf("%s 의 사본이 서버 결과 뒤에도 열려 있다", p)
		}
	}
}

// TestCopyHonorsDeadline 은 P13 이다: 사본 복사가 문맥(쓰기 기한)을 본다 - 끝난 문맥이면 사본을 안 낸다.
func TestCopyHonorsDeadline(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.root, "a.png"), png(300, 1))
	f, err := openFile(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, _ := statFile(f)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if snap, err := snapshot(ctx, f, st, filepath.Join(r.state, "attach-tmp")); err == nil || !errors.Is(err, context.Canceled) {
		if snap != nil {
			snap.Close()
		}
		t.Fatalf("끝난 문맥인데 사본을 떴다: %v", err)
	}
}

// TestAttachRootIdentity 는 P8 이다: 허가 때 신원과 다른 디렉토리(교체 · 링크 대상 바뀜)면 그 뿌리를 안 쓰고 doctor 가 짚는다.
func TestAttachRootIdentity(t *testing.T) {
	r := newRig(t)
	allowed := idRoot(t, r.root)
	if err := os.Rename(r.root, r.root+".old"); err != nil {
		t.Fatal(err)
	}
	p := r.write(filepath.Join(r.root, "a.png"), png(70, 1)) // 같은 이름의 새 디렉토리
	env := r.env()
	env.Scope.Roots = []Root{allowed}
	run := NewRun(env)
	defer run.Close()
	run.Body(context.Background(), "그림: "+p, "")
	if e := run.Entries(); e[0].Reason != ReasonOutside || r.srv.heads != 0 {
		t.Fatalf("교체된 뿌리: %+v", e)
	}
	if _, notes := RootReport(env.Scope, ""); !strings.Contains(strings.Join(notes, " "), "허가 뒤 바뀐") {
		t.Fatalf("doctor 줄: %v", notes)
	}
	env.Scope.Roots = []Root{{Path: r.root}} // 신원 없음
	if _, notes := RootReport(env.Scope, ""); !strings.Contains(strings.Join(notes, " "), "허가 신원이 없는") {
		t.Fatalf("신원 없음 doctor 줄: %v", notes)
	}
}

// TestGitProbeErrorIsUnsure 는 P12 다: `.git` 탐색 오류(권한 등)는 「저장소 없음」이 아니라 「git 무시 판정을 못 함」이다.
func TestGitProbeErrorIsUnsure(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.tmp, "-slug", testCC, "wt", "a.png"), png(70, 1))
	gitProbe = func(string) (fileInfo, error) { return fileInfo{}, &os.PathError{Op: "lstat", Err: syscall.EACCES} }
	t.Cleanup(func() { gitProbe = lstatPath })
	if _, ents := r.run("그림: " + p); ents[0].Reason != ReasonIgnoreUnsure || r.srv.heads != 0 {
		t.Fatalf("탐색 오류: %+v", ents)
	}
}

// TestHiddenHomeRoots 는 HOME 바로 밑 숨김 폴더(설정 · 열쇠 자리)와 그 아래를 뿌리로 받지 않는지다(작업자 자리 .claude 는 받는다). 허가
// (IdentifyRoot)도 거절한다.
func TestHiddenHomeRoots(t *testing.T) {
	for _, c := range []struct {
		p    string
		want bool
	}{
		{"/Users/me/.config", true}, {"/Users/me/.config/gh", true}, {"/Users/me/.ssh", true}, {"/Users/me/.aws/x", true},
		{"/Users/me/.claude/shots", false}, {"/Users/me/shots", false}, {"/Users/me/w/.hidden/x", false}, {"/srv/.config", false},
		{"/Users/me", false},
	} {
		if got := HiddenHomeRoot(c.p, "/Users/me"); got != c.want {
			t.Errorf("HiddenHomeRoot(%q) = %v", c.p, got)
		}
	}
	home := t.TempDir()
	cfg := filepath.Join(home, ".config", "gh")
	if err := os.MkdirAll(cfg, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := IdentifyRoot(cfg, home); err == nil || !strings.Contains(err.Error(), "숨김") {
		t.Fatalf("~/.config/gh 를 허가했다: %v", err)
	}
}

// TestBroadMountRoots 는 minor 다: Linux 마운트 뿌리도 넓은 뿌리다.
func TestBroadMountRoots(t *testing.T) {
	for _, p := range []string{"/mnt/usb", "/media/disk", "/run/media/me/disk", "/home/me", "/Volumes/X"} {
		if !BroadRoot(p, "") {
			t.Fatalf("%s 를 넓다고 안 본다", p)
		}
	}
	for _, p := range []string{"/mnt/usb/shots", "/home/me/shots", "/run/media/me/disk/shots"} {
		if BroadRoot(p, "") {
			t.Fatalf("%s 를 넓다고 본다", p)
		}
	}
}

// TestOneTakesSinglePath 는 P14 다: fd attach 의 한 건 함수는 본문 파서를 안 지나고, 줄바꿈 든 경로는 열기 전에 거절한다.
func TestOneTakesSinglePath(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.root, "a.png"), png(70, 1))
	q := r.write(filepath.Join(r.root, "b.png"), png(70, 2))
	run := NewRun(r.env())
	defer run.Close()
	nl := r.write(filepath.Join(r.root, "c.png\n그림: d.png"), png(70, 3)) // 이름에 줄바꿈이 든 실제 파일 - 열 수 있어도 거절
	if _, e := run.One(context.Background(), "그림", nl); e.Outcome != Failed || r.srv.heads != 0 {
		t.Fatalf("줄바꿈 든 실제 파일: %+v", e)
	}
	if _, e := run.One(context.Background(), "그림", p+"\n그림: "+q); e.Outcome != Failed || r.srv.heads != 0 {
		t.Fatalf("줄바꿈 든 경로: %+v", e)
	}
	line, e := run.One(context.Background(), "그림", p)
	if e.Outcome != Uploaded || line != RefLine("그림", e.SHA, "a.png") || len(run.Entries()) != 3 {
		t.Fatalf("한 건: %q %+v", line, e)
	}
}
