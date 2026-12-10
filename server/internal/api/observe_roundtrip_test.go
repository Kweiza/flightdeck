package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/observe"
)

// 기기 관측 함수(observe.Observer.Once)의 첫 PUT 왕복을 이 판의 실제 서버(PG 원장 · 실제 처리기 · 실제 HTTP)와 실제 git 저장소로 잰다.
// 로컬 꼴 검사를 지난 본문이 서버에서 400 이 되는 길(생략이 null 로 나가는 등)을 여기서 처음 잡는다.

// roundSender 는 시험용 송신 어댑터다: healthz 는 자격 없이, PUT 은 기기 토큰으로.
type roundSender struct {
	ts  *httptest.Server
	tok string
}

func (s roundSender) Capability(ctx context.Context) (observe.Capability, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, s.ts.URL+"/healthz", nil)
	resp, err := s.ts.Client().Do(req)
	if err != nil {
		return observe.Capability{}, err
	}
	defer resp.Body.Close()
	var hz struct {
		Observations bool `json:"observations"`
	}
	err = json.NewDecoder(resp.Body).Decode(&hz)
	return observe.Capability{Observations: hz.Observations}, err
}

func (s roundSender) Bound() (string, string) { return s.ts.URL, observe.CredFP(s.tok) }

func (s roundSender) Put(ctx context.Context, prepare func() ([]byte, bool)) observe.Reply {
	body, ok := prepare()
	if !ok {
		return observe.Reply{NotSent: true}
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, s.ts.URL+model.ObservationsPath, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+s.tok)
	req.Header.Set("Content-Type", contentTypeJSON)
	resp, err := s.ts.Client().Do(req)
	if err != nil {
		return observe.Reply{Err: err, Unreached: true}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	return observe.Reply{Status: resp.StatusCode, Header: resp.Header, Body: b, Err: err}
}

func obsGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com",
		"-c", "commit.gpgsign=false", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Env = append(gitreader.Env(os.Environ()), "GIT_CONFIG_NOSYSTEM=1", "HOME="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func obsRepo(t *testing.T, files map[string]string) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	os.MkdirAll(repo, 0o755)
	obsGit(t, repo, "init", "-q")
	for p, c := range files {
		os.MkdirAll(filepath.Dir(filepath.Join(repo, p)), 0o755)
		os.WriteFile(filepath.Join(repo, p), []byte(c), 0o644)
	}
	obsGit(t, repo, "add", "-A")
	obsGit(t, repo, "commit", "-q", "--allow-empty", "-m", "first")
	return repo
}

func obsTarget(ts *httptest.Server, tok, repo string) observe.Target {
	return observe.Target{Dest: ts.URL, DestKey: observe.DestKey(ts.URL), ServerName: "t", CredFP: observe.CredFP(tok),
		Project: testProject, DefaultBranch: "main", CommonDir: filepath.Join(repo, ".git"), MainPath: repo}
}

func TestObserveFirstPutRoundTripsAgainstTheRealServer(t *testing.T) {
	e, tok, ts := obsConnEnv(t)
	repo := obsRepo(t, map[string]string{"server/a.go": "package a\n", "web/index.html": "x\n", model.ObsWorkspaceDoc: "subprojects: {}\n"})
	wt := filepath.Join(filepath.Dir(repo), "wt-x")
	obsGit(t, repo, "worktree", "add", "-q", "-b", "x", wt)
	os.WriteFile(filepath.Join(wt, "new.go"), []byte("package n\n"), 0o644)
	obsGit(t, wt, "add", "-A")
	obsGit(t, wt, "commit", "-q", "-m", "x")
	os.WriteFile(filepath.Join(repo, "dirty.txt"), []byte("d\n"), 0o644)

	o := &observe.Observer{Root: t.TempDir(), Sender: roundSender{ts, tok},
		Git: func(tg observe.Target) observe.Git { return gitreader.New(tg.MainPath, gitreader.WithDevicePolicy()) }}
	tg := obsTarget(ts, tok, repo)
	run := func(step string) observe.Result {
		t.Helper()
		r := o.Once(context.Background(), tg, "cmd:observe", observe.Options{LockWait: 5 * time.Second, CollectBudget: 30 * time.Second})
		if r.Outcome != observe.OutLoaded || r.Status != http.StatusOK || r.Load != observe.LoadAccepted {
			t.Fatalf("%s: %+v", step, r)
		}
		return r
	}
	cell := func(q string) string { return e.rawCell(q) }

	// ① 첫 관측: tree_paths 를 모른다 - 나무 칸 없이 200 accepted.
	run("첫 관측")
	if got := cell(`SELECT count(*) || '/' || COALESCE(max(default_tree), '-') FROM observation_repo`); got != "1/-" {
		t.Fatalf("첫 관측 행 %s", got)
	}
	if got := cell(`SELECT count(*) FROM observation_worktree WHERE tree IS NULL AND changed IS NOT NULL AND uncommitted IS NOT NULL`); got != "2" {
		t.Fatalf("워크트리 축 %s", got)
	}
	if got := cell(`SELECT uncommitted FROM observation_worktree WHERE is_main`); !strings.Contains(got, `"dirty.txt"`) {
		t.Fatalf("미커밋 축 %s", got)
	}
	// ② 서브 프로젝트 정의를 넣고 다시: 응답의 tree_paths 를 받는다(이 관측은 앞 want 의 답도 싣는다).
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000000Z")
	e.rawExec(`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('` + testProject +
		`', 'web', '["web","docs"]', '` + now + `', '` + now + `')`)
	run("정의 뒤")
	st := observe.LoadRepoState(o.Root, tg)
	if st.TreePaths == nil || strings.Join(*st.TreePaths, ",") != "docs,web" {
		t.Fatalf("tree_paths %v", st.TreePaths)
	}
	// ④ want 의 조상 · 명부 파일 답이 적재됐다.
	if got := cell(`SELECT string_agg(kind || ':' || COALESCE(result, error, 'content'), ',' ORDER BY kind) FROM observation_answer`); got != "ancestry:not-ancestor,file:content" {
		t.Fatalf("답 %s", got)
	}
	// ③ 셋째 관측: 나무 축 · present 가 적재된다.
	run("나무")
	if got := cell(`SELECT default_tree FROM observation_repo`); !strings.Contains(got, `"present":{"docs":false,"web":true}`) || !strings.Contains(got, `"server"`) {
		t.Fatalf("기본 브랜치 나무 %s", got)
	}
	if got := cell(`SELECT count(*) FROM observation_worktree WHERE tree IS NOT NULL`); got != "2" {
		t.Fatalf("워크트리 나무 %s", got)
	}
	// ⑤ prunable 워크트리(디렉토리가 사라짐)도 200 이고 그 축은 사유로 남는다.
	os.RemoveAll(wt)
	run("prunable")
	if got := cell(`SELECT prunable || ':' || errors FROM observation_worktree WHERE NOT is_main`); !strings.HasPrefix(got, "true:") || !strings.Contains(got, `"prunable"`) {
		t.Fatalf("prunable %s", got)
	}
	// 답이 없는 관측 · 빈 최상위 저장소(빈 커밋 하나)도 200. 빈 나무는 top [] 로 적힌다.
	empty := obsRepo(t, nil)
	tg = obsTarget(ts, tok, empty)
	run("빈 저장소 첫")
	run("빈 저장소 나무")
	if got := cell(`SELECT default_tree FROM observation_repo`); !strings.Contains(got, `"top":[]`) {
		t.Fatalf("빈 나무 %s", got)
	}
}

// 원바이트가 다른 두 이름(치환하면 같은 글)은 그 축을 미확인으로 남긴다 - 서버에 잘못된 완전 집합이 적히지 않는다. 비 UTF-8 이름을 못 만드는
// 파일 시스템도 있어 이름은 git 개체로만 만든다: 그 두 이름을 담은 커밋을 브랜치 x 로 두고 HEAD 를 x 로 돌린다(내려받지 않는다).
func TestObserveNonUTF8PathsStayUnknownOnTheRealServer(t *testing.T) {
	e, tok, ts := obsConnEnv(t)
	repo := obsRepo(t, map[string]string{"a.go": "package a\n"})
	blob := obsGit(t, repo, "hash-object", "-w", "a.go")
	idx := filepath.Join(t.TempDir(), "index")
	plumb := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(gitreader.Env(os.Environ()), "GIT_INDEX_FILE="+idx, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	plumb("read-tree", "HEAD")
	for _, n := range []string{"a\xff", "a\xfe"} {
		plumb("update-index", "--add", "--cacheinfo", "100644,"+blob+","+n)
	}
	tree := plumb("write-tree")
	c := plumb("commit-tree", tree, "-p", "HEAD", "-m", "names")
	obsGit(t, repo, "update-ref", "refs/heads/x", c)
	obsGit(t, repo, "symbolic-ref", "HEAD", "refs/heads/x")

	o := &observe.Observer{Root: t.TempDir(), Sender: roundSender{ts, tok},
		Git: func(tg observe.Target) observe.Git { return gitreader.New(tg.MainPath, gitreader.WithDevicePolicy()) }}
	r := o.Once(context.Background(), obsTarget(ts, tok, repo), "cmd:observe", observe.Options{CollectBudget: 30 * time.Second})
	if !r.Sent() {
		t.Fatalf("%+v", r)
	}
	if got := e.rawCell(`SELECT COALESCE(changed, 'NULL') || ' ' || errors FROM observation_worktree`); !strings.HasPrefix(got, "NULL ") ||
		!strings.Contains(got, `"changed":"unrepresentable_path"`) {
		t.Fatalf("비 UTF-8 축 %s", got)
	}
}

// 미추적 디렉토리의 파일(이름에 공백 · 한글)과 추적 파일 수정이 함께 미커밋 축으로 실제 서버에 저장된다(기기 status 는
// --untracked-files=all - 디렉토리 하나 `새 폴더/` 로 접혀 축 전체가 표현 불가가 되지 않는다). filter 드라이버가 설정된 저장소는 그 축이
// filter_driver 사유로 적힌다.
func TestObserveUntrackedDirectoryFilesAndTrackedEditsRoundTrip(t *testing.T) {
	e, tok, ts := obsConnEnv(t)
	repo := obsRepo(t, map[string]string{"a.txt": "a\n"})
	os.WriteFile(filepath.Join(repo, "a.txt"), []byte("b\n"), 0o644)
	os.MkdirAll(filepath.Join(repo, "새 폴더", "안 쪽"), 0o755)
	os.WriteFile(filepath.Join(repo, "새 폴더", "x.txt"), []byte("x\n"), 0o644)
	os.WriteFile(filepath.Join(repo, "새 폴더", "안 쪽", "y.txt"), []byte("y\n"), 0o644)
	o := &observe.Observer{Root: t.TempDir(), Sender: roundSender{ts, tok},
		Git: func(tg observe.Target) observe.Git { return gitreader.New(tg.MainPath, gitreader.WithDevicePolicy()) }}
	once := func() observe.Result {
		t.Helper()
		r := o.Once(context.Background(), obsTarget(ts, tok, repo), "cmd:observe", observe.Options{CollectBudget: 30 * time.Second})
		if !r.Sent() {
			t.Fatalf("%+v", r)
		}
		return r
	}
	once()
	got := e.rawCell(`SELECT COALESCE(uncommitted::text, 'NULL') || ' ' || COALESCE(errors::text, '') FROM observation_worktree`)
	for _, p := range []string{`"a.txt"`, `"새 폴더/x.txt"`, `"새 폴더/안 쪽/y.txt"`} {
		if !strings.Contains(got, p) {
			t.Fatalf("미커밋 축에 %s 가 없다: %s", p, got)
		}
	}
	if strings.Contains(got, `"새 폴더/"`) || strings.Contains(got, "unrepresentable_path") {
		t.Fatalf("디렉토리로 접혔다: %s", got)
	}
	obsGit(t, repo, "config", "filter.crypt.clean", "false")
	once()
	if got := e.rawCell(`SELECT COALESCE(uncommitted::text, 'NULL') || ' ' || errors::text FROM observation_worktree`); !strings.HasPrefix(got, "NULL ") ||
		!strings.Contains(got, `"uncommitted":"filter_driver"`) {
		t.Fatalf("filter 드라이버 축 %s", got)
	}
}
