//go:build darwin || linux

package attach

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/board"
)

// fakeServer 는 첨부 서버 흉내다: HEAD · PUT 요청 수와 받은 바이트를 센다(거절 표의 「올라간 바이트 0」 단정).
type fakeServer struct {
	mu       sync.Mutex
	limits   blob.Limits
	limErr   error
	headErrs []error // 앞에서부터 하나씩 낸다
	putErr   error
	stored   map[string][]byte
	heads    int
	puts     int
	putBytes int64
}

func newFake() *fakeServer {
	return &fakeServer{limits: blob.DefaultLimits, stored: map[string][]byte{}}
}

func (f *fakeServer) Limits(context.Context) (blob.Limits, error) {
	if f.limErr != nil {
		return blob.Limits{}, f.limErr
	}
	return f.limits, nil
}

func (f *fakeServer) Head(_ context.Context, sha string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.heads++
	if len(f.headErrs) > 0 {
		e := f.headErrs[0]
		f.headErrs = f.headErrs[1:]
		if e != nil {
			return false, e
		}
	}
	_, ok := f.stored[sha]
	return ok, nil
}

func (f *fakeServer) Put(_ context.Context, sha string, body io.Reader, size int64) error {
	b, err := io.ReadAll(body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts++
	f.putBytes += int64(len(b))
	if err != nil {
		return err
	}
	if f.putErr != nil {
		return f.putErr
	}
	if int64(len(b)) != size || hexSHA(b) != sha {
		return &ServerError{Status: http.StatusBadRequest, Code: "attachment_hash_mismatch"}
	}
	f.stored[sha] = b
	return nil
}

func hexSHA(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func png(n int, fill byte) []byte {
	b := bytes.Repeat([]byte{fill}, n)
	copy(b, "\x89PNG\r\n\x1a\n")
	return b
}

// rig 는 허용 뿌리 하나(attach_roots)와 Claude 임시 뿌리 하나(0700)를 지은 시험 자리다.
type rig struct {
	t                  *testing.T
	root, tmp, outside string
	cc                 string
	srv                *fakeServer
	state              string
}

const testCC = "0b3c1f9e-1111-4222-8333-444455556666"

func newRig(t *testing.T) *rig {
	t.Helper()
	base := t.TempDir()
	r := &rig{t: t, root: filepath.Join(base, "allowed"), tmp: filepath.Join(base, "claude-tmp"), outside: filepath.Join(base, "outside"),
		cc: testCC, srv: newFake(), state: filepath.Join(base, "state")}
	for _, d := range []string{r.root, r.tmp, r.outside, r.state} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func (r *rig) env() Env {
	return Env{Scope: Scope{CC: r.cc, TmpRoots: []string{r.tmp}, Roots: []Root{idRoot(r.t, r.root)}}, Home: "/nonexistent-home",
		TmpDir: filepath.Join(r.state, "attach-tmp"), Server: r.srv}
}

// idRoot 는 허가한 뿌리다(fd attach --allow 처럼 지금 신원을 잰다).
func idRoot(t *testing.T, p string) Root {
	t.Helper()
	id, _, err := IdentifyRoot(p, "")
	if err != nil {
		t.Fatalf("뿌리 신원 %s: %v", p, err)
	}
	return Root{Path: p, ID: id}
}

func (r *rig) write(path string, b []byte) string {
	r.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		r.t.Fatal(err)
	}
	return path
}

func (r *rig) run(body string) (string, []Entry) {
	r.t.Helper()
	run := NewRun(r.env())
	defer run.Close()
	out := run.Body(context.Background(), body, "")
	assertV4(r.t, out)
	return out, run.Entries()
}

// assertV4 는 성공 기준 V4 의 단정 도우미다: 바꾼 본문을 보드 파서(DirectivesOf)로 읽어 그림 · 영상 · 파일 값 전부가 첨부 참조 · 못 올림 ·
// 외부 URL 가운데 하나인지 잰다(로컬 경로가 하나도 안 남는다).
func assertV4(t *testing.T, body string) {
	t.Helper()
	d := board.DirectivesOf(body, board.Bases{})
	for _, vs := range [][]string{d.Images, d.Videos, d.Files} {
		for _, v := range vs {
			if classify(v) == valuePath {
				t.Fatalf("V4: 바꾼 본문에 로컬 경로 값이 남았다 %q\n본문:\n%s", v, body)
			}
		}
	}
}

func TestRewriteUploadsAndLeavesOtherValues(t *testing.T) {
	r := newRig(t)
	img := png(600, 7)
	p := r.write(filepath.Join(r.root, "shots", "a b.png"), img)
	ref := strings.Repeat("a", 64)
	body := "머리\n그림: " + p + "\n그림: https://example.com/x.png\n파일: att:sha256:" + ref + " old.txt\n영상: (못 올림: v.mp4, 빈 파일)\n" +
		"파일: 상대/경로.txt\n그림: '" + p + "'\n끝"
	out, ents := r.run(body)
	sha := hexSHA(img)
	if !strings.Contains(out, "그림: att:sha256:"+sha+" a b.png\n") {
		t.Fatalf("참조 줄이 없다:\n%s", out)
	}
	for _, keep := range []string{"그림: https://example.com/x.png", "파일: att:sha256:" + ref + " old.txt", "영상: (못 올림: v.mp4, 빈 파일)", "머리\n", "\n끝"} {
		if !strings.Contains(out, keep) {
			t.Fatalf("둘 값 %q 이 바뀌었다:\n%s", keep, out)
		}
	}
	if !strings.Contains(out, "파일: (못 올림: 경로.txt, "+ReasonNotAbsolute+")") {
		t.Fatalf("상대 경로 줄:\n%s", out)
	}
	if strings.Contains(out, r.root) {
		t.Fatalf("본문에 로컬 경로가 남았다:\n%s", out)
	}
	if !bytes.Equal(r.srv.stored[sha], img) || r.srv.puts != 1 {
		t.Fatalf("서버가 받은 바이트가 다르거나 같은 경로를 두 번 올렸다: puts %d", r.srv.puts)
	}
	if len(ents) != 3 || ents[0].Outcome != Uploaded || ents[2].Outcome != Uploaded {
		t.Fatalf("결과 %+v", ents)
	}
	// 같은 주체 같은 sha 둘째 쓰기: HEAD 200 이면 PUT 0
	_, ents = r.run("그림: " + p)
	if r.srv.puts != 1 || ents[0].Outcome != Present {
		t.Fatalf("둘째 쓰기가 다시 올렸다: puts %d · %+v", r.srv.puts, ents)
	}
}

func TestGrammarFollowsBoardParser(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.root, "g.png"), png(100, 1))
	cases := []string{
		"그림:\n" + p + "\n뒤",              // 머리-콜론 줄바꿈 - 보드는 다음 줄을 값으로 읽는다
		"그림:\n\n\n" + p,                  // 빈 줄 여럿
		"그림: " + p + "\r\n뒤\r\n",         // CRLF
		"\u3000그림\u3000:\u3000" + p,      // 전각 공백
		"\u00a0그림:\u00a0" + p + "\u00a0", // NBSP
		"그림: " + p + "\u2028뒤",           // 줄 구분자 U+2028 도 줄 끝이다(값이 다음 글로 안 샌다)
		"그림: ~/" + "nothere.png",         // ~ 는 HOME 으로 편다(없는 곳 - 못 올림)
	}
	for _, body := range cases {
		out, _ := r.run(body)
		if strings.Contains(out, p) || strings.Contains(out, "nothere.png\n") && strings.Contains(out, "~/") {
			t.Fatalf("경로가 남았다 %q → %q", body, out)
		}
	}
	// 코드 덩이 안의 규약 꼴 줄은 예시 글이다 - 보드가 첨부로 안 그리니 바꾸지도 않는다(올리지 않는다)
	fenced := "```\n그림: " + p + "\n```"
	if out, ents := r.run(fenced); out != fenced || len(ents) != 0 {
		t.Fatalf("코드 덩이 안 줄을 바꿨다 %q → %q · %+v", fenced, out, ents)
	}
}

func TestAmendKeepsExistingLinesAsMultiset(t *testing.T) {
	r := newRig(t)
	old := "그림: /old/machine/a.png"
	run := NewRun(r.env())
	defer run.Close()
	out := run.Body(context.Background(), old+"\n"+old+"\n"+old, old+"\n"+old)
	if strings.Count(out, old) != 2 || !strings.Contains(out, FailPrefix) {
		t.Fatalf("있던 횟수만큼만 둬야 한다:\n%s", out)
	}
}

// rejectCase 는 거절 표 한 줄이다: 지은 경로와 기대 사유. 모든 줄에서 HEAD · PUT 요청 수와 올라간 바이트가 0 이어야 한다.
func TestRejectTableSendsNothing(t *testing.T) {
	r := newRig(t)
	secret := []byte("SECRET-OUTSIDE")
	outsideFile := r.write(filepath.Join(r.outside, "o.png"), append(png(50, 2), secret...))
	link := filepath.Join(r.root, "link.png")
	if err := os.Symlink(outsideFile, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(r.outside, filepath.Join(r.root, "mid")); err != nil {
		t.Fatal(err)
	}
	sibling := r.write(r.root+"x/s.png", png(50, 3)) // 접두만 같은 형제(allowedx)
	hidden := r.write(filepath.Join(r.root, ".env", "h.png"), png(50, 4))
	secretName := r.write(filepath.Join(r.root, "api_token.png"), png(50, 5))
	fifo := filepath.Join(r.root, "pipe.png")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	hard := r.write(filepath.Join(r.root, "hard.png"), png(50, 6))
	if err := os.Link(hard, filepath.Join(r.root, "hard2.png")); err != nil {
		t.Fatal(err)
	}
	empty := r.write(filepath.Join(r.root, "empty.png"), nil)
	big := r.write(filepath.Join(r.root, "big.png"), png(200, 8))
	ext := r.write(filepath.Join(r.root, "doc.pdf"), []byte("%PDF"))
	repo := filepath.Join(r.outside, "repo")
	r.write(filepath.Join(repo, ".git", "HEAD"), []byte("ref: refs/heads/main\n"))
	inRepo := r.write(filepath.Join(repo, "shot.png"), png(50, 9))

	cases := []struct{ name, path, want string }{
		{"뿌리 밖", outsideFile, ReasonOutside},
		{"끝 마디 링크로 밖", link, ReasonSymlink},
		{"중간 마디 링크로 밖", filepath.Join(r.root, "mid", "o.png"), ReasonOutside},
		{"접두만 같은 형제", sibling, ReasonOutside},
		{"숨김", hidden, ReasonHidden},
		{"비밀 꼴", secretName, ReasonSecret},
		{"FIFO", fifo, ReasonNotRegular},
		{"하드 링크", hard, ReasonHardLink},
		{"빈 파일", empty, ReasonEmpty},
		{"확장자", ext, ReasonExtension},
		{"등록 전 저장소", inRepo, ReasonRepo},
		{"없는 파일", filepath.Join(r.root, "none.png"), ReasonMissing},
	}
	for _, c := range cases {
		out, ents := r.run("그림: " + c.path)
		if len(ents) != 1 || ents[0].Reason != c.want {
			t.Fatalf("%s: 사유 %+v, 기대 %q\n%s", c.name, ents, c.want, out)
		}
	}
	// 상한 초과(서버가 알린 종류 상한) - 상한은 sha 없는 조회로만 안다
	r.srv.limits = blob.Limits{Image: 100, Video: 100, File: 100}
	if _, ents := r.run("그림: " + big); !strings.HasPrefix(ents[0].Reason, "상한 초과") {
		t.Fatalf("상한: %+v", ents)
	}
	if r.srv.heads != 0 || r.srv.puts != 0 || r.srv.putBytes != 0 {
		t.Fatalf("거절 표인데 서버에 갔다: HEAD %d · PUT %d · 바이트 %d", r.srv.heads, r.srv.puts, r.srv.putBytes)
	}
}

func TestDeviceHandleIsRejectedAtFstat(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.root, "dev.png"), png(50, 1))
	openFn = func(string) (*os.File, error) { return os.Open("/dev/null") } // 실제 장치 핸들
	t.Cleanup(func() { openFn = openFile })
	if _, ents := r.run("그림: " + p); ents[0].Reason != ReasonNotRegular {
		t.Fatalf("장치: %+v", ents)
	}
	if r.srv.heads+r.srv.puts != 0 {
		t.Fatal("장치인데 서버에 갔다")
	}
}

func TestScratchIsThisSessionOnly(t *testing.T) {
	r := newRig(t)
	mine := r.write(filepath.Join(r.tmp, "-proj-slug", testCC, "scratchpad", "m.png"), png(80, 1))
	other := r.write(filepath.Join(r.tmp, "-proj-slug", "99999999-1111-4222-8333-444455556666", "scratchpad", "o.png"), png(80, 2))
	if _, ents := r.run("그림: " + mine); ents[0].Outcome != Uploaded {
		t.Fatalf("내 스크래치: %+v", ents)
	}
	puts := r.srv.puts
	// attach_roots 가 임시 뿌리를 덮어도 남의 cc 하위 트리는 안 푼다
	env := r.env()
	env.Scope.Roots = append(env.Scope.Roots, idRoot(t, r.tmp))
	run := NewRun(env)
	defer run.Close()
	run.Body(context.Background(), "그림: "+other, "")
	if e := run.Entries(); e[0].Reason != ReasonOtherSession {
		t.Fatalf("다른 세션: %+v", e)
	}
	r.cc = ""
	if _, ents := r.run("그림: " + mine); ents[0].Reason != ReasonNoSession {
		t.Fatalf("세션 모름: %+v", ents)
	}
	if r.srv.puts != puts {
		t.Fatal("다른 세션 · 세션 모름 파일이 올라갔다")
	}
}

func TestCheckIgnoreInsideScratchRepo(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatal("git 이 없다")
	}
	r := newRig(t)
	repo := filepath.Join(r.tmp, "-slug", testCC, "wt")
	r.write(filepath.Join(repo, ".gitignore"), []byte("build/\n"))
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	ign := r.write(filepath.Join(repo, "build", "b.png"), png(50, 1))
	ok := r.write(filepath.Join(repo, "shots", "s.png"), png(50, 2))
	env := r.env()
	env.Ignore = func(ctx context.Context, wt, rel string) (bool, error) {
		cmd := exec.CommandContext(ctx, "git", "-C", wt, "check-ignore", "-q", "--", rel)
		err := cmd.Run()
		if err == nil {
			return true, nil
		}
		if ee, ok := err.(*exec.ExitError); ok && ee.ExitCode() == 1 {
			return false, nil
		}
		return false, err
	}
	run := NewRun(env)
	defer run.Close()
	run.Body(context.Background(), "그림: "+ign+"\n그림: "+ok, "")
	e := run.Entries()
	if e[0].Reason != ReasonIgnored || e[1].Outcome != Uploaded {
		t.Fatalf("check-ignore: %+v", e)
	}
	env.Ignore = nil // 판정 못 함은 닫힌 쪽
	run2 := NewRun(env)
	defer run2.Close()
	run2.Body(context.Background(), "그림: "+ok, "")
	if run2.Entries()[0].Reason != ReasonIgnoreUnsure {
		t.Fatalf("판정 못 함: %+v", run2.Entries())
	}
	// 판정의 기한 초과(git 이 감싼 오류 체인 포함)는 「판정 못 함」이 아니라 시간 초과 - 다시 할 사유다. 그 밖의 오류는 판정 못 함 그대로.
	for _, c := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("git check-ignore: %w", errors.Join(errors.New("signal: killed"), context.DeadlineExceeded)), ReasonTimeout},
		{errors.New("git 이 없다"), ReasonIgnoreUnsure},
	} {
		env.Ignore = func(context.Context, string, string) (bool, error) { return false, c.err }
		run3 := NewRun(env)
		run3.Body(context.Background(), "그림: "+ok, "")
		if got := run3.Entries()[0].Reason; got != c.want {
			t.Errorf("Ignore 오류 %v: 사유 %q, 바란 것 %q", c.err, got, c.want)
		}
		run3.Close()
	}
}

func TestSwapAfterJudgeSendsJudgedBytes(t *testing.T) {
	r := newRig(t)
	orig := png(300, 1)
	p := r.write(filepath.Join(r.root, "s.png"), orig)
	evil := r.write(filepath.Join(r.outside, "evil.png"), png(300, 9))
	seamAfterJudge = func(path string) {
		_ = os.Remove(path)
		if err := os.Symlink(evil, path); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { seamAfterJudge = nil })
	if _, ents := r.run("그림: " + p); ents[0].Outcome != Uploaded {
		t.Fatalf("%+v", ents)
	}
	for _, b := range r.srv.stored {
		if !bytes.Equal(b, orig) {
			t.Fatal("판정한 핸들이 아닌 바이트가 갔다")
		}
	}
}

func TestSwapIntermediateBeforeOpenIsRejected(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.root, "d", "s.png"), png(300, 1))
	r.write(filepath.Join(r.outside, "s.png"), png(300, 9))
	seamBeforeOpen = func(string) {
		_ = os.RemoveAll(filepath.Join(r.root, "d"))
		_ = os.Symlink(r.outside, filepath.Join(r.root, "d"))
	}
	t.Cleanup(func() { seamBeforeOpen = nil })
	if _, ents := r.run("그림: " + p); ents[0].Reason != ReasonOutside || r.srv.puts != 0 {
		t.Fatalf("%+v puts %d", ents, r.srv.puts)
	}
}

func TestChangeDuringCopyIsRejected(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.root, "c.png"), png(300, 1))
	seamAfterCopy = func(path string) {
		f, _ := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
		_, _ = f.Write([]byte("more"))
		_ = f.Close()
	}
	t.Cleanup(func() { seamAfterCopy = nil })
	if _, ents := r.run("그림: " + p); ents[0].Reason != ReasonChanged || r.srv.heads+r.srv.puts != 0 {
		t.Fatalf("%+v", ents)
	}
}

func TestServerOutcomes(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.root, "a.png"), png(100, 1))
	q := r.write(filepath.Join(r.root, "b.png"), png(100, 2))
	r.srv.limErr = ErrOldServer
	if _, ents := r.run("그림: " + p + "\n그림: " + q); ents[0].Reason != ReasonOldServer || ents[1].Reason != ReasonOldServer ||
		r.srv.heads+r.srv.puts != 0 {
		t.Fatalf("옛 서버: %+v", ents)
	}
	r.srv.limErr = nil
	r.srv.headErrs = []error{&ServerError{Status: 503, Code: "attachment_busy"}, &ServerError{Status: 503, Code: "attachment_busy"}}
	if _, ents := r.run("그림: " + p); ents[0].Outcome != Uploaded {
		t.Fatalf("일시 503 은 다시 해야 한다: %+v", ents)
	}
	r.srv.headErrs = []error{&ServerError{Status: 403, Code: "attachment_account_only"}}
	heads := r.srv.heads
	if _, ents := r.run("그림: " + q + "\n그림: " + p); ents[0].Reason != ReasonAccountOnly || ents[1].Reason != ReasonAccountOnly ||
		r.srv.heads != heads+1 {
		t.Fatalf("403 은 그 쓰기의 남은 왕복을 멈춘다: %+v (HEAD %d)", ents, r.srv.heads-heads)
	}
	r.srv.putErr = &ServerError{Status: 507, Code: "attachment_quota"}
	if _, ents := r.run("그림: " + q); ents[0].Reason != ReasonQuota {
		t.Fatalf("507: %+v", ents)
	}
	// 서버의 내용 머리 다시 재기(로컬 판정을 안 거친 바이트) - 로컬 거절과 같은 사유이고, 다시 하면 될 실패가 아니다.
	r.srv.putErr = &ServerError{Status: 422, Code: "attachment_secret_content"}
	if _, ents := r.run("그림: " + q); ents[0].Reason != ReasonSecretContent || Retryable(ents[0].Reason) {
		t.Fatalf("422 비밀 꼴 내용: %+v", ents)
	}
}

func TestOverCountPerBody(t *testing.T) {
	r := newRig(t)
	var b strings.Builder
	for i := 0; i < board.AttachmentRefsMax; i++ {
		b.WriteString("그림: att:sha256:" + hexSHA([]byte{byte(i), byte(i >> 8)}) + "\n")
	}
	p := r.write(filepath.Join(r.root, "n.png"), png(100, 1))
	if _, ents := r.run(b.String() + "그림: " + p); ents[0].Reason != ReasonOverCount || r.srv.heads != 0 {
		t.Fatalf("64 넘음: %+v", ents)
	}
}

func TestWithinIsSegmentWise(t *testing.T) {
	for _, c := range []struct {
		p, root string
		want    bool
	}{{"/a/b", "/a/b", true}, {"/a/b/c", "/a/b", true}, {"/a/bc", "/a/b", false}, {"/a", "/a/b", false}, {"/x", "/", true}} {
		if within(c.p, c.root) != c.want {
			t.Fatalf("within(%q, %q)", c.p, c.root)
		}
	}
	if BaseName(`C:\Users\x\a.png`) != "a.png" || BaseName("/a/b/\x01c.png") != "c.png" {
		t.Fatal("밑이름은 / · \\ 둘 다 구분자, 제어 문자 없음")
	}
	if !BroadRoot("/Users", "/Users/me") || !BroadRoot("/Users/me", "/Users/me") || !BroadRoot("/Volumes/Disk", "") || BroadRoot("/Users/me/shots", "/Users/me") {
		t.Fatal("넓은 뿌리 판정")
	}
}

// TestRealPathIsDeniedEvenWhenWrittenPathPasses 는 거절 규칙을 실경로에도 거는지다: 뿌리 안 링크 디렉토리(vis → .cache)를 지나 적힌 경로는
// 숨김이 아니지만 핸들 실경로는 숨김 조각을 지난다.
func TestRealPathIsDeniedEvenWhenWrittenPathPasses(t *testing.T) {
	r := newRig(t)
	r.write(filepath.Join(r.root, ".cache", "a.png"), png(60, 1))
	if err := os.Symlink(filepath.Join(r.root, ".cache"), filepath.Join(r.root, "vis")); err != nil {
		t.Fatal(err)
	}
	if _, ents := r.run("그림: " + filepath.Join(r.root, "vis", "a.png")); ents[0].Reason != ReasonHidden {
		t.Fatalf("실경로 숨김: %+v", ents)
	}
	if r.srv.heads+r.srv.puts != 0 {
		t.Fatal("숨김 실경로인데 서버에 갔다")
	}
}

// TestOverLimitIsNotCopied 는 상한을 사본 전에 재는지다: 가장 큰 종류 상한을 넘는 파일은 사본도 뜨지 않는다(큰 파일을 상태 자리에 복사하지 않는다).
func TestOverLimitIsNotCopied(t *testing.T) {
	r := newRig(t)
	big := r.write(filepath.Join(r.root, "big.png"), png(500, 1))
	r.srv.limits = blob.Limits{Image: 100, Video: 100, File: 100}
	copies := 0
	seamAfterCopy = func(string) { copies++ }
	t.Cleanup(func() { seamAfterCopy = nil })
	if _, ents := r.run("그림: " + big); !strings.HasPrefix(ents[0].Reason, "상한 초과") || copies != 0 {
		t.Fatalf("상한: %+v · 사본 %d", ents, copies)
	}
}

// TestBroadAttachRootIsIgnored 는 넓은 attach_roots(홈 자체)를 버리는지다 - 그 아래 파일은 허용 폴더 밖이다.
func TestBroadAttachRootIsIgnored(t *testing.T) {
	r := newRig(t)
	p := r.write(filepath.Join(r.root, "a.png"), png(60, 1))
	env := r.env()
	env.Home = r.root
	run := NewRun(env)
	defer run.Close()
	run.Body(context.Background(), "그림: "+p, "")
	if ents := run.Entries(); ents[0].Reason != ReasonOutside || r.srv.heads != 0 {
		t.Fatalf("홈 뿌리: %+v", ents)
	}
	if _, notes := RootReport(env.Scope, env.Home); len(notes) == 0 {
		t.Fatal("넓은 뿌리를 버린 것을 doctor 가 못 짚는다")
	}
}

// TestSecretFilesRefusedOnEveryEntry 는 넓힌 비밀 꼴(이름 꼴 변형 · 이름을 바꾼 키 내용)이 자동 첨부(Body) · 수동 fd attach(One) ·
// backfill 세 입구 모두에서 거절되고 서버에 한 바이트도 안 가는지 잰다. 같은 판(내용 머리만 다른 평범한 글)은 올라가야 한다 - 거절이
// 판 탓이 아님을 보인다.
func TestSecretFilesRefusedOnEveryEntry(t *testing.T) {
	r := newRig(t)
	key := []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----\n")
	cases := []struct{ name, path, want string }{
		{"id_rsa.txt", r.write(filepath.Join(r.root, "id_rsa.txt"), []byte("plain words\n")), ReasonSecret},
		{"대문자 · 구분자", r.write(filepath.Join(r.root, "ID-ED25519.md"), []byte("plain words\n")), ReasonSecret},
		{".env 계열", r.write(filepath.Join(r.root, "prod.env.json"), []byte("{}\n")), ReasonSecret},
		{"키 확장자 낱말", r.write(filepath.Join(r.root, "cert.pem.txt"), []byte("plain words\n")), ReasonSecret},
		{"이름을 바꾼 키", r.write(filepath.Join(r.root, "notes.txt"), key), ReasonSecretContent},
		{"UTF-16 키", r.write(filepath.Join(r.root, "wide.txt"), utf16Bytes(string(key))), ReasonSecretContent},
		{"512 경계에 걸친 키", r.write(filepath.Join(r.root, "straddle.txt"), append(bytes.Repeat([]byte("a"), 500), key...)), ReasonSecretContent},
	}
	entries := map[string]func(path string) Entry{
		"Body": func(p string) Entry { _, ents := r.run("파일: " + p); return ents[0] },
		"One": func(p string) Entry {
			run := NewRun(r.env())
			defer run.Close()
			_, e := run.One(context.Background(), "파일", p)
			return e
		},
		"Backfill": func(p string) Entry {
			run := NewRun(r.env())
			defer run.Close()
			if out := run.Backfill(context.Background(), "파일: "+p); out != "파일: "+p {
				t.Fatalf("backfill 이 못 올린 줄을 바꿨다: %q", out)
			}
			return run.Entries()[0]
		},
	}
	for entry, call := range entries {
		for _, c := range cases {
			if e := call(c.path); e.Outcome != Failed || e.Reason != c.want {
				t.Errorf("%s · %s: %+v, 기대 %q", entry, c.name, e, c.want)
			}
		}
	}
	if r.srv.heads != 0 || r.srv.puts != 0 || r.srv.putBytes != 0 {
		t.Fatalf("비밀 꼴인데 서버에 갔다: HEAD %d · PUT %d · 바이트 %d", r.srv.heads, r.srv.puts, r.srv.putBytes)
	}
	plain := r.write(filepath.Join(r.root, "notes2.txt"), append([]byte("plain words\n"), key[5:]...)) // 머리 꼴이 깨진 같은 바이트
	if _, ents := r.run("파일: " + plain); ents[0].Outcome == Failed {
		t.Fatalf("평범한 글이 거절됐다: %+v", ents[0])
	}
}

// shortReader 는 앞 n 바이트만 내고 오류를 내는 ReaderAt 이다(사본을 다 못 읽은 꼴).
type shortReader struct {
	b   []byte
	n   int
	err error
}

func (s shortReader) ReadAt(p []byte, off int64) (int, error) {
	k := copy(p, s.b[off:min(int64(len(s.b)), int64(s.n))])
	if k < len(p) {
		return k, s.err
	}
	return k, nil
}

// TestReadHeadRefusesShortRead 는 사본 머리를 다 못 읽으면(짧은 읽기 · 읽기 오류) 판정하지 않고 거절하는지 잰다 - 버린 오류가 앞 몇 바이트만
// 보고 키 머리를 놓치는 꼴.
func TestReadHeadRefusesShortRead(t *testing.T) {
	data := bytes.Repeat([]byte("a"), 1000)
	if h, ok := readHead(shortReader{b: data, n: 1000}, 1000); !ok || len(h) != blob.HeadScanLen {
		t.Fatalf("다 읽힌 머리: ok=%v len=%d", ok, len(h))
	}
	if h, ok := readHead(shortReader{b: data[:10], n: 10, err: io.EOF}, 10); !ok || len(h) != 10 {
		t.Fatalf("작은 파일은 크기만큼: ok=%v len=%d", ok, len(h))
	}
	if _, ok := readHead(shortReader{b: data, n: 100, err: io.EOF}, 1000); ok {
		t.Fatal("크기보다 짧게 끝난 사본을 받아들였다")
	}
	if _, ok := readHead(shortReader{b: data, n: 0, err: io.ErrUnexpectedEOF}, 1000); ok {
		t.Fatal("읽기 오류(0 바이트)를 버렸다")
	}
}

// utf16Bytes 는 s(ASCII) 를 BOM 붙은 UTF-16 LE 바이트로 바꾼다.
func utf16Bytes(s string) []byte {
	out := []byte{0xff, 0xfe}
	for _, c := range []byte(s) {
		out = append(out, c, 0)
	}
	return out
}
