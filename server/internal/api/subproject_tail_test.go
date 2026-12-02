package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store/storetest/freshstore"
)

// finish 의 서브 프로젝트 낡음 꼬리는 첫 응답 바이트에 남는다: 같은 키의 재생(메모리 · 재기동 뒤 영속)은 지금 git 이 다른 답을 내도 다시
// 재지 않고 첫 꼬리를 그대로 낸다(「재생은 최초 성공 응답 그대로」).

// flipGit 은 끝 읽기를 처음엔 not_observed 로 실패시키고, flip 뒤엔 진짜 리더에 맡긴다(저장소가 아니라 다른 사유로 실패한다).
type flipGit struct {
	service.GitReader
	real  atomic.Bool
	calls atomic.Int64
}

func (g *flipGit) BranchTip(ctx context.Context, b string) (string, error) {
	g.calls.Add(1)
	if !g.real.Load() {
		return "", &model.TreeError{Code: model.TreeErrNotObserved, Err: errors.New("시험: 관측 없음")}
	}
	return g.GitReader.BranchTip(ctx, b)
}

func TestFinishDriftTailIsReplayedAsFirstAnswered(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	st, dbPath := freshstore.OpenOn(t, freshstore.Postgres, log)
	fg := &flipGit{}
	svc := service.New(st, log, service.WithGitFactory(func(r string) service.GitReader {
		fg.GitReader = gitreader.New(r)
		return fg
	}))
	srv := newServer(svc, Options{Log: log})
	e := &env{t: t, srv: srv, h: srv.handler(), st: st, svc: svc, logs: logs, dbPath: dbPath, repo: repo}

	sess := e.openSession("cc-tail")
	e.addItems(sess, "tail-a")
	if w := e.write(http.MethodPost, "/api/v1/items/tail-a/claim", map[string]any{"project": testProject, "session_id": sess}); w.Code != http.StatusOK {
		t.Fatalf("선점: %d %s", w.Code, w.Body.String())
	}
	e.rawExec(`UPDATE project SET default_branch = 'main' WHERE id = '` + testProject + `'`)
	e.rawExec(`INSERT INTO project_subproject(project, name, paths, created_at, updated_at) VALUES ('` + testProject +
		`', 'board', '["board"]', '2026-01-01T00:00:00.000000Z', '2026-01-01T00:00:00.000000Z')`)

	body := map[string]any{"project": testProject, "session_id": sess, "outcome": "done", "title": "끝",
		"body": "왜 그렇게 했나 · 무엇을 기각했나 · 일부러 안 한 것 · 확인했으나 못 한 것"}
	first := e.do(http.MethodPost, "/api/v1/items/tail-a/finish", body, withKey("cc-tail:fin"))
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"subproject_drift":{"share":"branch"`) ||
		!strings.Contains(first.Body.String(), `"why":"not_observed"`) || fg.calls.Load() != 1 {
		t.Fatalf("첫 마무리: %d (끝 읽기 %d) %s", first.Code, fg.calls.Load(), first.Body.String())
	}

	fg.real.Store(true) // 이제 다시 재면 다른 사유가 나온다
	for _, round := range []string{"메모리", "재기동 뒤"} {
		if round == "재기동 뒤" {
			e.restart()
		}
		again := e.do(http.MethodPost, "/api/v1/items/tail-a/finish", body, withKey("cc-tail:fin"))
		if again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() || fg.calls.Load() != 1 {
			t.Fatalf("%s 재생이 첫 꼬리와 다르다(끝 읽기 %d):\n%s\n%s", round, fg.calls.Load(), first.Body.String(), again.Body.String())
		}
	}
}

// 정의가 없는 프로젝트에서 본체가 응답 기한을 다 써도 finish 응답에는 낡음 칸이 없고(정의 유무를 모르면 침묵한다), 같은 키의 재생
// (메모리 · 재기동 뒤 영속)도 그 첫 바이트 그대로라 칸이 없다.
func TestFinishTailIsSilentWithoutDefinitionsEvenPastTheDeadline(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	st, dbPath := freshstore.OpenOn(t, freshstore.Postgres, log)
	svc := service.New(st, log, service.WithReplyBudget(time.Nanosecond))
	srv := newServer(svc, Options{Log: log})
	e := &env{t: t, srv: srv, h: srv.handler(), st: st, svc: svc, logs: logs, dbPath: dbPath, repo: repo}

	sess := e.openSession("cc-quiet")
	e.addItems(sess, "quiet-a")
	if w := e.write(http.MethodPost, "/api/v1/items/quiet-a/claim", map[string]any{"project": testProject, "session_id": sess}); w.Code != http.StatusOK {
		t.Fatalf("선점: %d %s", w.Code, w.Body.String())
	}
	body := map[string]any{"project": testProject, "session_id": sess, "outcome": "done", "title": "끝",
		"body": "왜 그렇게 했나 · 무엇을 기각했나 · 일부러 안 한 것 · 확인했으나 못 한 것"}
	first := e.do(http.MethodPost, "/api/v1/items/quiet-a/finish", body, withKey("cc-quiet:fin"))
	if first.Code != http.StatusOK || strings.Contains(first.Body.String(), "subproject_drift") {
		t.Fatalf("첫 마무리: %d %s", first.Code, first.Body.String())
	}
	for _, round := range []string{"메모리", "재기동 뒤"} {
		if round == "재기동 뒤" {
			e.restart()
		}
		again := e.do(http.MethodPost, "/api/v1/items/quiet-a/finish", body, withKey("cc-quiet:fin"))
		if again.Header().Get("Idempotency-Replayed") != "true" || again.Body.String() != first.Body.String() {
			t.Fatalf("%s 재생이 첫 응답과 다르다:\n%s\n%s", round, first.Body.String(), again.Body.String())
		}
	}
}
