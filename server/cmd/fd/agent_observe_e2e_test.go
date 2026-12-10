//go:build unix

package main

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/observe"
)

// 26. 실제 서버 왕복: 기기 토큰 설정 · fd open 으로 단서 · 켜기 파일 → fd agent 가 차지한 뒤 관측 하나가 observation_repo 에 적재되고 trigger 는
// agent 갈래다. 켜기 파일을 지우고 시계를 31초 밀어도 순번은 그대로다.
func TestAgentObservesAgainstTheRealServer(t *testing.T) {
	if !obsAutoPlatform {
		t.Skip("이 플랫폼은 자동 관측을 안 한다")
	}
	h, dev := newSubprojectOwnerHarness(t)
	e := &obsEnv{t: t, env: cloneEnv(h.env), state: h.state}
	delete(e.env, "FD_URL")
	delete(e.env, "FD_TOKEN")
	srv := &obsFake{t: t, srv: h.srv}
	if _, err := UpdateConfig(e.cfgPath(), func(c *Config) error {
		c.Servers = append(c.Servers, ServerEntry{Name: "h", URL: h.srv.URL})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := SaveToken(e.cfgPath(), "h", StoredToken{Origin: srv.origin(), Token: dev}); err != nil {
		t.Fatal(err)
	}
	repo, _ := obsGitRepo(t)
	if code, out, errOut := e.runFD(repo, e.env, "open"); code != 0 {
		t.Fatalf("fd open: %d %q %q", code, out, errOut)
	}
	e.on()
	k := defaultAgentKnobs()
	k.Tick, k.Rescan, k.SelfWatch = 50*time.Millisecond, 250*time.Millisecond, time.Hour
	k.ObsPlatform, k.ObsTick, k.ObsBeat = true, 20*time.Millisecond, 20*time.Millisecond
	clock := &fakeClock{}
	k.Wall, k.Mono = clock.Wall, clock.Mono
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- agentRun(ctx, envOf(e.env), agentRoot(envOf(e.env), e.env["HOME"]), &lockedBuffer{}, slog.New(slog.DiscardHandler), k, agentRunOpts{})
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(agentWait):
			t.Error("fd agent 가 안 끝났다")
		}
	}()
	var trig string
	waitFor(t, "observation_repo 행", func() bool {
		var n int
		if err := h.st.DB().QueryRow(`SELECT count(*) FROM observation_repo WHERE project = $1`, h.project).Scan(&n); err != nil {
			return false
		}
		if n == 1 {
			_ = h.st.DB().QueryRow(`SELECT trigger FROM observation_repo WHERE project = $1`, h.project).Scan(&trig)
		}
		return n == 1
	})
	if !strings.HasPrefix(trig, "agent:") {
		t.Fatalf("적재 trigger %q", trig)
	}
	seqOf := func() int64 {
		var s int64
		_ = h.st.DB().QueryRow(`SELECT seq FROM observation_repo WHERE project = $1`, h.project).Scan(&s)
		return s
	}
	seq := seqOf()
	if err := os.Remove(observe.OnPath(e.root())); err != nil {
		t.Fatal(err)
	}
	clock.wall.Add(int64(31 * time.Second))
	clock.mono.Add(int64(31 * time.Second))
	hold(t, 500*time.Millisecond, "꺼진 뒤 순번 그대로", func() bool { return seqOf() == seq })
}
