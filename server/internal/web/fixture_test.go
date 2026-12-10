package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// web 시험의 공용 준비다 - 실물 원장(freshstore) 위에 서비스와 화면 처리기(New)를 세운다. 게이트(api)는 없으므로 주체는 손으로 싣는다.

func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	os.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	os.Exit(m.Run())
}

type fixture struct {
	t    *testing.T
	st   *store.Store
	svc  *service.Service
	h    http.Handler
	repo string
	wt   string
	// admin 은 browserAdmin 이 처음 만든 관리자의 화면 세션 주체다(한 번만 만든다 - 부트스트랩은 관리자가 0명일 때만 통한다).
	admin *auth.Principal
}

const testProject = "cp"

func newFixture(t *testing.T) *fixture {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	// ★ 적용은 기동에서 분리돼 있다(설계 §7 ①) - freshstore 가 열기 전에 올린다(FD_TEST_PG 가 있어야 한다).
	st, _ := freshstore.OpenOn(t, freshstore.Postgres, log)

	svc := service.New(st, log)
	return &fixture{t: t, st: st, svc: svc, h: New(svc, WithLogger(log))}
}

// withRepo 는 실물 git 저장소와 워크트리를 붙인다.
// 파생 축(브랜치·ahead·ref 관측)이 실제로 도는 것이 이 시험들의 전제다.
func (f *fixture) withRepo(branch string) *fixture {
	f.t.Helper()
	base, err := filepath.EvalSymlinks(f.t.TempDir())
	if err != nil {
		f.t.Fatalf("임시 경로 해석 실패: %v", err)
	}
	f.repo = filepath.Join(base, "repo")
	if err := os.MkdirAll(f.repo, 0o755); err != nil {
		f.t.Fatalf("디렉토리 생성 실패: %v", err)
	}
	f.git(f.repo, "init", "-q", "-b", "main", ".")
	if err := os.WriteFile(filepath.Join(f.repo, "README.md"), []byte("hi\n"), 0o644); err != nil {
		f.t.Fatalf("파일 쓰기 실패: %v", err)
	}
	f.git(f.repo, "add", "-A")
	f.git(f.repo, "commit", "-q", "-m", "init")
	f.wt = filepath.Join(base, "wt-"+branch)
	f.git(f.repo, "worktree", "add", "-q", "-b", branch, f.wt)
	return f
}

func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	full := append([]string{"-C", dir, "-c", "user.name=fd test",
		"-c", "user.email=fd@test.invalid", "-c", "commit.gpgsign=false"}, args...)
	out, err := exec.Command("git", full...).CombinedOutput()
	if err != nil {
		f.t.Fatalf("준비용 git %v 실패: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) openSession(cc, label string) model.Session {
	f.t.Helper()
	res, err := f.svc.OpenSession(context.Background(), service.OpenSessionInput{
		Project: testProject, ProjectPath: f.repo, MachineID: "m1", Hostname: "testhost",
		Worktree: f.wt, CCSessionID: cc, Label: label,
	})
	if err != nil {
		f.t.Fatalf("세션 열기 실패: %v", err)
	}
	return res.Session
}

func (f *fixture) addItem(id, title string, paths []string, after []model.After) model.Item {
	f.t.Helper()
	it, err := f.svc.AddItem(context.Background(), service.AddItemInput{
		Project: testProject, ID: id, Title: title, Body: id + " 본문",
		Paths: paths, After: after,
	})
	if err != nil {
		f.t.Fatalf("항목 등록 실패(%s): %v", id, err)
	}
	return it.Item
}

// get 은 화면 한 장을 받아 온다(path 는 질의를 포함한 경로).
func (f *fixture) get(path string) *httptest.ResponseRecorder {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec
}

// post 는 관리자로 폼을 낸다. 실제 배치에서는 화면 앞의 인증 게이트(api.withAuth)가 주체를 싣는다 - 이 픽스처는 게이트 없이 화면만
// 세우므로 주체를 손으로 싣는다. 관리자인 이유: 이 시험들은 옛 판의 한 사람(전권)이 누르는 화면을 잰다.
func (f *fixture) post(path string, form url.Values) *httptest.ResponseRecorder {
	return f.postAs(auth.Principal{Kind: auth.KindShared, Role: auth.RoleAdmin, Screen: true}, path, form)
}

// browserAdmin 은 관리자 계정과 그 화면 세션을 원장에 만들고 그 주체를 낸다 - 프로젝트 지우기 · 보관(auth.JudgeProjectAdmin)은 인증
// 단계와 상관없이 이 주체만 한다(post 의 전권 주체는 거절된다). 쓰기 Tx 가 그 계정 · 세션 행을 다시 읽으므로 행이 실제로 있어야 한다.
func (f *fixture) browserAdmin() auth.Principal {
	f.t.Helper()
	if f.admin == nil {
		ctx := context.Background()
		g, err := f.st.BootstrapAdmin(ctx, "adm", "", "", time.Now())
		if err != nil {
			f.t.Fatal(err)
		}
		login, err := f.st.ExchangeLoginCode(ctx, g.Code, "", time.Now)
		if err != nil {
			f.t.Fatal(err)
		}
		f.admin = &auth.Principal{Kind: auth.KindWeb, AccountID: login.AccountID, Role: auth.RoleAdmin, WebSession: login.IDHash, Screen: true}
	}
	return *f.admin
}

// postAs 는 그 주체로 폼을 낸다. 영값 주체는 게이트를 안 지난 요청이다. 화면 경로라 게이트는 Screen 을 켠다 - 시험 주체도
// 그렇게 적는다(post).
func (f *fixture) postAs(p auth.Principal, path string, form url.Values) *httptest.ResponseRecorder {
	f.t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if p != (auth.Principal{}) {
		req = req.WithContext(auth.WithPrincipal(req.Context(), p))
	}
	rec := httptest.NewRecorder()
	f.h.ServeHTTP(rec, req)
	return rec
}

func mustContain(t *testing.T, html, want, why string) {
	t.Helper()
	if !strings.Contains(html, want) {
		t.Fatalf("HTML 에 %q 가 없다 — %s", want, why)
	}
}

func mustNotContain(t *testing.T, html, bad, why string) {
	t.Helper()
	if strings.Contains(html, bad) {
		t.Fatalf("HTML 에 %q 가 있다 — %s", bad, why)
	}
}

// resolveFrom 은 Location 을 **브라우저처럼** 푼다.
//
// ★ Location 을 요청 URL 로 그대로 쓰면 안 된다. 이 서버의 리다이렉트는 상대 참조라
// (`../?notice=…`) 요청 경로로 성립하지 않는다. 브라우저는 문서 URL 을 기준으로 그것을
// 풀고, url.ResolveReference 가 그 규칙(RFC 3986)의 구현이다.
//
// ★ 접두를 일부러 씌운다. 접두 뒤 배포에서 착지가 접두 **안**인지가 이 축의 전부이고,
// 접두 없이 풀면 그 사실을 영영 안 재게 된다.
func resolveFrom(t *testing.T, docPath, loc string) *url.URL {
	t.Helper()
	const prefix = "/dcp-dev-board"
	if loc == "" {
		t.Fatal("Location 이 비었다")
	}
	base, err := url.Parse("http://fd.example" + prefix + docPath)
	if err != nil {
		t.Fatalf("문서 URL 파싱 실패(%q): %v", docPath, err)
	}
	ref, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("Location %q 파싱 실패: %v", loc, err)
	}
	got := base.ResolveReference(ref)
	if !strings.HasPrefix(got.Path, prefix+"/") {
		t.Fatalf("Location %q 가 %q 에 착지한다 — 접두 %q 밖이다. "+
			"쓰기는 됐는데 화면으로 못 돌아온다", loc, got.Path, prefix)
	}
	return got
}

// addProject 는 프로젝트 하나를 원장에 등록한다(세션도 항목도 없는 빈 프로젝트).
func (f *fixture) addProject(id string) {
	f.t.Helper()
	if err := f.st.UpsertProject(context.Background(), model.Project{
		ID: id, Path: "/tmp/" + id, DefaultBranch: "main",
	}); err != nil {
		f.t.Fatalf("프로젝트 등록 실패(%s): %v", id, err)
	}
}

// pin 은 프로젝트 하나에 핀을 찍는다(원장 직접).
func (f *fixture) pin(id string) {
	f.t.Helper()
	if _, err := f.st.SetProjectView(context.Background(), id, store.Actor{}, time.Now, store.ProjectViewTo(time.Now().UTC(), time.Time{})); err != nil {
		f.t.Fatalf("핀 실패(%s): %v", id, err)
	}
}
