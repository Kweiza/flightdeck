package store

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// 옛 판 바이너리를 이 저장소의 git 이력에서 지어 실제로 띄우는 시험 도우미다. 내림 왕복 시험이 「내린 원장을 옛 판 서버가 정말 연다」를
// 카탈로그 맞댐(필요조건)이 아니라 기동 · 요청으로 잰다.
//
// ★ 옛 판은 「증분 v+1 을 더한 커밋의 바로 앞 커밋」이다(README 의 옛 판 체크아웃과 같은 규칙). git 이력 · go 도구가 없으면 실패한다 -
//   건너뛰지 않는다(FD_TEST_PG 가 없을 때와 같다). 저장소를 건드리지 않게 워크트리를 만들지 않고 git archive 로 임시 디렉토리에 푼다.

// oldBinaryCtx 는 옛 판 시험이 띄우는 프로세스(git · go build · fd serve)의 기한이다: 시험 기한(go test -timeout)보다 조금 앞. 시간 초과로
// 시험이 죽으면 Cleanup 이 안 돌므로, 기한이 먼저 와서 exec 가 그 프로세스를 죽인다(고아 서버가 남지 않게). 기한 없는 실행이면 시험 끝까지다.
func oldBinaryCtx(t *testing.T) context.Context {
	t.Helper()
	dl, ok := t.Deadline()
	if !ok {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		return ctx
	}
	margin := 20 * time.Second
	if left := time.Until(dl); left < 2*margin {
		margin = left / 2
	}
	ctx, cancel := context.WithDeadline(context.Background(), dl.Add(-margin))
	t.Cleanup(cancel)
	return ctx
}

// cleanGitEnv 는 물려받은 환경에서 GIT_* 를 뺀 것이다 - 훅 안에서 시험을 돌리면 GIT_DIR · GIT_WORK_TREE · GIT_INDEX_FILE 같은 값이 남아
// rev-parse · archive 가 엉뚱한 저장소를 본다.
func cleanGitEnv() []string {
	var out []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "GIT_") {
			out = append(out, kv)
		}
	}
	return out
}

// buildFDAtSchema 는 원장 판 v 의 fd 바이너리를 지어 그 경로를 낸다. 증분 파일 이름(pg/0NN_*.sql)으로 판 v+1 을 더한 커밋을 찾고 그 앞
// 커밋을 짓는다. 지은 트리의 마지막 증분이 정말 v 인지도 잰다.
//
// ★ 빌드는 -trimpath 다 - 풀어 놓은 임시 디렉토리가 빌드 캐시 키에 안 들어가 두 번째부터 컴파일 캐시가 맞는다(링크만 다시 한다).
// ★ 판 v+1 의 증분 파일이 아직 커밋되지 않았으면(그 증분을 만드는 중) 이 시험은 못 선다 - 증분 파일을 커밋한 뒤 돌린다.
func buildFDAtSchema(t *testing.T, v int) string {
	t.Helper()
	ctx := oldBinaryCtx(t)
	env := cleanGitEnv()
	gitOut := func(args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Env = env
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %s: %v - 이 시험은 저장소의 git 이력으로 옛 판을 짓는다", strings.Join(args, " "), err)
		}
		return strings.TrimSpace(string(out))
	}
	root := gitOut("rev-parse", "--show-toplevel")
	next := fmt.Sprintf("server/internal/store/pg/%03d_*.sql", v+1)
	added := gitOut("-C", root, "log", "-1", "--format=%H", "--diff-filter=A", "--", next)
	if added == "" {
		t.Fatalf("증분 %03d 을 더한 커밋을 이력에서 못 찾았다(%s) - 판 %d 의 커밋을 정할 수 없다. 증분 %03d 을 만드는 중이면 그 파일을 커밋한 뒤 돌린다",
			v+1, next, v, v+1)
	}
	base := gitOut("-C", root, "rev-parse", added+"^")
	last := ""
	for _, f := range strings.Fields(gitOut("-C", root, "ls-tree", "--name-only", base, "server/internal/store/pg/")) {
		if m := regexp.MustCompile(`/(\d{3})_[^/]*\.sql$`).FindStringSubmatch(f); m != nil && m[1] > last {
			last = m[1]
		}
	}
	if last != fmt.Sprintf("%03d", v) {
		t.Fatalf("커밋 %s 의 마지막 증분이 %s 이다(기대 %03d)", base, last, v)
	}
	dir := t.TempDir()
	archive := exec.CommandContext(ctx, "git", "-C", root, "archive", "--format=tar", base, "server")
	archive.Env = env
	untar := exec.CommandContext(ctx, "tar", "-x", "-C", dir)
	pipe, err := archive.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	untar.Stdin = pipe
	var errb syncBuffer
	archive.Stderr, untar.Stderr = &errb, &errb
	if err := untar.Start(); err != nil {
		t.Fatal(err)
	}
	if err := archive.Run(); err != nil {
		t.Fatalf("git archive %s: %v %s", base, err, errb.String())
	}
	if err := untar.Wait(); err != nil {
		t.Fatalf("tar: %v %s", err, errb.String())
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		goBin = filepath.Join(runtime.GOROOT(), "bin", "go")
	}
	bin := filepath.Join(dir, fmt.Sprintf("fd%d", v))
	build := exec.CommandContext(ctx, goBin, "build", "-trimpath", "-buildvcs=false", "-o", bin, "./cmd/fd")
	build.Dir = filepath.Join(dir, "server")
	build.Env = append(env, "GOWORK=off", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("판 %d(%s) 빌드 실패: %v\n%s", v, base, err, out)
	}
	return bin
}

// syncBuffer 는 잠금을 건 bytes.Buffer 다 - exec 가 자식의 출력을 별도 고루틴에서 쓰는 동안 시험이 읽어도 경합이 없다.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// oldServer 는 띄운 옛 판 서버다.
type oldServer struct {
	url    string
	cmd    *exec.Cmd
	logs   *syncBuffer
	exited chan struct{} // 서버 프로세스를 거두면(Wait) 닫힌다
	err    error         // Wait 의 결과 - exited 가 닫힌 뒤에만 읽는다
	once   sync.Once
	seq    int
}

// serveOld 는 바이너리 bin 을 원장 dsn 으로 띄워 /healthz 가 200 일 때까지 기다린다. 홈 · 판단 원장 내보내기 · 상태 자리는 모두 시험의
// 임시 디렉토리다(이 기계의 홈에 쓰지 않는다). 환경은 상속하지 않는다(FD_* 가 새지 않게). 시험이 끝나면 내린다(Cleanup).
//
// ★ 시간 초과로 시험이 죽어 Cleanup 이 안 돌아도 서버가 남지 않는다: 기한(oldBinaryCtx)이 시험 기한보다 먼저 와 exec 가 죽인다. 프로세스
// 그룹은 시험과 같게 둔다(따로 묶지 않는다) - 관문 셸 · 터미널이 그룹에 보내는 끊기 신호가 서버에도 닿는다.
func serveOld(t *testing.T, bin, dsn string) *oldServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	home := t.TempDir()
	cmd := exec.CommandContext(oldBinaryCtx(t), bin, "serve", "--addr", addr)
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + home, "FD_DB=" + dsn,
		"FD_LEDGER=" + filepath.Join(home, "ledger"), "FD_STATE_DIR=" + filepath.Join(home, "state")}
	o := &oldServer{url: "http://" + addr, cmd: cmd, logs: &syncBuffer{}, exited: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = o.logs, o.logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() {
		o.err = cmd.Wait()
		close(o.exited)
	}()
	t.Cleanup(o.stop)
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case <-o.exited:
			t.Fatalf("옛 판 서버가 떠 있지 못했다: %v\n%s", o.err, o.logs.String())
		default:
		}
		if resp, err := o.client().Get(o.url + "/healthz"); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return o
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("옛 판 서버가 30초 안에 /healthz 200 을 내지 않았다:\n%s", o.logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (o *oldServer) client() *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: nil}}
}

// stop 은 서버를 내린다(인터럽트 뒤 10초 안에 안 내리면 죽인다). 여러 번 불러도 된다 - 끝났는지는 Wait 고루틴이 닫는 채널로만 잰다.
func (o *oldServer) stop() {
	o.once.Do(func() {
		select {
		case <-o.exited:
			return
		default:
		}
		_ = o.cmd.Process.Signal(os.Interrupt)
		select {
		case <-o.exited:
		case <-time.After(10 * time.Second):
			_ = o.cmd.Process.Kill()
			<-o.exited
		}
	})
}

// post 는 JSON 본문 body 를 기기 토큰 tok 으로 보내 상태와 풀어 낸 응답을 낸다.
func (o *oldServer) post(t *testing.T, path, tok string, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, o.url+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	o.seq++
	req.Header.Set("Idempotency-Key", fmt.Sprintf("old-binary:%d", o.seq))
	resp, err := o.client().Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v\n%s", path, err, o.logs.String())
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	if out == nil {
		out = map[string]any{"raw": string(b)}
	}
	return resp.StatusCode, out
}
