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
	"testing"
	"time"
)

// 옛 판 바이너리를 이 저장소의 git 이력에서 지어 실제로 띄우는 시험 도우미다. 내림 왕복 시험이 「내린 원장을 옛 판 서버가 정말 연다」를
// 카탈로그 맞댐(필요조건)이 아니라 기동 · 요청으로 잰다.
//
// ★ 옛 판은 「증분 v+1 을 더한 커밋의 바로 앞 커밋」이다(README 의 옛 판 체크아웃과 같은 규칙). git 이력 · go 도구가 없으면 실패한다 -
//   건너뛰지 않는다(FD_TEST_PG 가 없을 때와 같다). 저장소를 건드리지 않게 워크트리를 만들지 않고 git archive 로 임시 디렉토리에 푼다.

// buildFDAtSchema 는 원장 판 v 의 fd 바이너리를 지어 그 경로를 낸다. 증분 파일 이름(pg/0NN_*.sql)으로 판 v+1 을 더한 커밋을 찾고 그 앞
// 커밋을 짓는다. 지은 트리의 마지막 증분이 정말 v 인지도 잰다.
func buildFDAtSchema(t *testing.T, v int) string {
	t.Helper()
	gitOut := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", args...).Output()
		if err != nil {
			t.Fatalf("git %s: %v - 이 시험은 저장소의 git 이력으로 옛 판을 짓는다", strings.Join(args, " "), err)
		}
		return strings.TrimSpace(string(out))
	}
	root := gitOut("rev-parse", "--show-toplevel")
	next := fmt.Sprintf("server/internal/store/pg/%03d_*.sql", v+1)
	added := gitOut("-C", root, "log", "-1", "--format=%H", "--diff-filter=A", "--", next)
	if added == "" {
		t.Fatalf("증분 %03d 을 더한 커밋을 이력에서 못 찾았다(%s) - 판 %d 의 커밋을 정할 수 없다", v+1, next, v)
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
	archive := exec.Command("git", "-C", root, "archive", "--format=tar", base, "server")
	untar := exec.Command("tar", "-x", "-C", dir)
	pipe, err := archive.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	untar.Stdin = pipe
	var errb bytes.Buffer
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
	build := exec.Command(goBin, "build", "-o", bin, "./cmd/fd")
	build.Dir = filepath.Join(dir, "server")
	build.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("판 %d(%s) 빌드 실패: %v\n%s", v, base, err, out)
	}
	return bin
}

// oldServer 는 띄운 옛 판 서버다.
type oldServer struct {
	url  string
	cmd  *exec.Cmd
	logs *bytes.Buffer
	done chan error
	seq  int
}

// serveOld 는 바이너리 bin 을 원장 dsn 으로 띄워 /healthz 가 200 일 때까지 기다린다. 홈 · 판단 원장 내보내기 · 상태 자리는 모두 시험의
// 임시 디렉토리다(이 기계의 홈에 쓰지 않는다). 환경은 상속하지 않는다(FD_* 가 새지 않게). 시험이 끝나면 내린다.
func serveOld(t *testing.T, bin, dsn string) *oldServer {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	home := t.TempDir()
	cmd := exec.Command(bin, "serve", "--addr", addr)
	cmd.Dir = home
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "TMPDIR=" + home, "FD_DB=" + dsn,
		"FD_LEDGER=" + filepath.Join(home, "ledger"), "FD_STATE_DIR=" + filepath.Join(home, "state")}
	o := &oldServer{url: "http://" + addr, cmd: cmd, logs: &bytes.Buffer{}, done: make(chan error, 1)}
	cmd.Stdout, cmd.Stderr = o.logs, o.logs
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { o.done <- cmd.Wait() }()
	t.Cleanup(o.stop)
	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case err := <-o.done:
			o.done <- err
			t.Fatalf("옛 판 서버가 떠 있지 못했다: %v\n%s", err, o.logs.String())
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

// stop 은 서버를 내린다(인터럽트 뒤 10초 안에 안 내리면 죽인다). 여러 번 불러도 된다.
func (o *oldServer) stop() {
	if o.cmd.ProcessState != nil {
		return
	}
	_ = o.cmd.Process.Signal(os.Interrupt)
	select {
	case err := <-o.done:
		o.done <- err
	case <-time.After(10 * time.Second):
		_ = o.cmd.Process.Kill()
		o.done <- <-o.done
	}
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
