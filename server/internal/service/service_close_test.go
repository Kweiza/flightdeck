package service

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// signalHandler 는 msg 로 시작하는 로그 줄이 오면 once 에 한 번 그 줄을 넘긴다. 나머지 줄은 버린다.
type signalHandler struct {
	msg  string
	once *sync.Once
	got  chan slog.Record
}

func (h signalHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h signalHandler) Handle(_ context.Context, r slog.Record) error {
	if strings.HasPrefix(r.Message, h.msg) {
		h.once.Do(func() { h.got <- r.Clone() })
	}
	return nil
}
func (h signalHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h signalHandler) WithGroup(string) slog.Handler      { return h }

// TestCloseReapsBackgroundReadsBeforeTheLedgerCloses 는 Service.Close 가 뒤 읽기(화면이 기다림을 넘긴 커밋 쌍 읽기 - 끝나면
// change_set 을 원장에 쓴다)를 끊고, 끝나기 전에는 돌아오지 않는다는 것이다. 읽기는 문에 붙들려 있어 놓기 전에는 끝날 수 없다:
// 놓기 전에 Close 가 돌아오면 읽기를 남긴 채 돌아온 것이다(그 뒤 호출자가 원장을 닫거나 서버 잠금을 놓는다). 놓는 때는 Close 가
// 예산을 넘겨 남은 읽기를 알린 때다(사건). 끊긴 읽기는 원장에 쓰지 않고, Close 뒤 보드는 뒤 읽기를 새로 남기지 않는다.
func TestCloseReapsBackgroundReadsBeforeTheLedgerCloses(t *testing.T) {
	s, _, repo, wt, sess, open := newSlowScreen(t, "MergeBase")
	forkSHA := strings.TrimSpace(runGit(t, repo, "rev-parse", "HEAD"))
	writeFile(t, wt, "branch/only.py", "print(1)\n")
	runGit(t, wt, "add", "-A")
	runGit(t, wt, "commit", "-q", "-m", "b")
	headSHA := strings.TrimSpace(runGit(t, wt, "rev-parse", "HEAD"))
	if v := boardOf(t, s, sess.ID); !v.Sessions[0].Observing {
		t.Fatalf("붙잡힌 갈래 지점 읽기가 「관측 중」이 아니다: %+v", v.Failures)
	}

	slow := make(chan slog.Record, 1)
	s.log = slog.New(signalHandler{msg: "종료 예산을 넘겼다", once: &sync.Once{}, got: slow})
	closed := make(chan struct{})
	go func() { s.Close(0); close(closed) }()
	select {
	case <-closed:
		t.Fatal("뒤 읽기가 붙들린 채 Close 가 돌아왔다 - 원장을 닫은 뒤에 읽기가 쓴다")
	case r := <-slow:
		var running string
		r.Attrs(func(a slog.Attr) bool {
			if a.Key == "running" {
				running = a.Value.String()
			}
			return true
		})
		if !strings.Contains(running, "branch-facts") {
			t.Fatalf("예산을 넘긴 때 남은 읽기 = %s (branch-facts 가 있어야 한다)", running)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Close 가 예산을 넘겼다고 알리지 않았다")
	}
	open()
	select {
	case <-closed:
	case <-time.After(30 * time.Second):
		t.Fatal("붙든 읽기를 놓았는데 Close 가 돌아오지 않았다")
	}
	if got := s.dc.bg.Running(); len(got) != 0 {
		t.Fatalf("Close 뒤 도는 뒤 읽기 = %v", got)
	}
	if _, err := s.st.GetChangeSet(ctx(), "p", forkSHA, headSHA); err == nil {
		t.Fatal("Close 가 끊은 읽기가 change_set 을 원장에 썼다")
	}
	boardOf(t, s, sess.ID)
	if got := s.dc.bg.Running(); len(got) != 0 {
		t.Fatalf("Close 뒤 보드가 뒤 읽기를 남겼다: %v", got)
	}
}
