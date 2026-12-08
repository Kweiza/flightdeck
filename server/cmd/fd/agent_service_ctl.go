package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// svcCtl 은 사용자 서비스 관리자(launchd · systemd --user)를 부르는 유일한 자리다. install · uninstall 의 판정과 차례는 agent_service.go 에
// 있고, 여기는 명령을 부르고 답을 읽기만 한다 - 시험은 이 인터페이스를 가짜로 끼워 부른 명령의 차례를 잰다.
type svcCtl interface {
	// Ready 는 관리자 명령이 있고 이 사용자의 도메인(launchd gui/<uid> · systemd --user)에 닿는가다.
	Ready(ctx context.Context) error
	// State 는 label 이 올라 있는가와 지금 pid(없으면 0)다.
	State(ctx context.Context, label string) (loaded bool, pid int, err error)
	// Load 는 정의 파일 unit 을 올리고 띄운다(이미 올라 있으면 부르는 쪽이 먼저 Unload 한다).
	Load(ctx context.Context, label, unit string) error
	// Unload 는 label 을 내리고, 관리자 목록에서 사라질 때까지 기다린다(없던 것이면 성공).
	Unload(ctx context.Context, label string) error
	// Restart 는 kill 이면 도는 것을 끝내고 다시 띄우고, 아니면 안 돌 때만 띄운다.
	Restart(ctx context.Context, label string, kill bool) error
	// Forget 은 정의 파일을 지운 뒤 관리자가 그것을 잊게 한다(systemd daemon-reload, launchd 는 할 일 없음).
	Forget(ctx context.Context) error
}

// ctlTimeout 은 관리자 명령 하나의 상한이다.
const ctlTimeout = 10 * time.Second

// ctlRun 은 관리자 명령 하나를 부른다. 출력(stdout · stderr 합침)은 8 KiB 에서 자른다 - 오류 문구에는 앞 200 자만 싣는다.
func ctlRun(ctx context.Context, name string, args ...string) (string, error) {
	return ctlRunWithin(ctx, ctlTimeout, name, args...)
}

// ctlRunWithin 은 ctlRun 의 몸이다 - 기한 limit 만 인자다(출력 상한 · 파이프 대기 · 기한 넘김과 명령 실패를 가르는 오류는 같다). 운영은
// ctlRun 하나로 부르고, 시험은 기한이 아닌 것(명령의 답)을 잴 때 기한을 길게 주어 같은 출력 처리를 탄다.
func ctlRunWithin(ctx context.Context, limit time.Duration, name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second
	w := &tailCap{max: 8 << 10}
	cmd.Stdout, cmd.Stderr = w, w
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		// 기한에 죽인 명령의 종료(ExitError)를 「명령이 답한 실패」와 섞지 않는다 - State 는 ExitError 를 「그런 서비스 없음」으로 읽는다.
		return w.String(), fmt.Errorf("%s %s: %v 안에 안 끝났다(%w)", name, strings.Join(args, " "), limit, ctx.Err())
	}
	if err != nil {
		return w.String(), fmt.Errorf("%s %s: %w(%s)", name, strings.Join(args, " "), err, clip(strings.TrimSpace(w.String()), 200))
	}
	return w.String(), nil
}

// tailCap 은 max 바이트까지만 담고 나머지는 버리는 Writer 다(쓰기는 늘 성공 - 자식이 파이프에서 서지 않게).
type tailCap struct {
	max int
	b   []byte
}

func (w *tailCap) Write(p []byte) (int, error) {
	if room := w.max - len(w.b); room > 0 {
		w.b = append(w.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (w *tailCap) String() string { return string(w.b) }

// ── launchd ──

type launchdCtl struct{ uid int }

func (c launchdCtl) domain() string             { return "gui/" + strconv.Itoa(c.uid) }
func (c launchdCtl) target(label string) string { return c.domain() + "/" + label }

func (c launchdCtl) Ready(ctx context.Context) error {
	if _, err := exec.LookPath("launchctl"); err != nil {
		return errors.New("launchctl 이 없다")
	}
	if _, err := ctlRun(ctx, "launchctl", "print", c.domain()); err != nil {
		return fmt.Errorf("이 사용자의 launchd 도메인(%s)에 못 닿는다 - 로그인한 GUI 세션에서 부른다", c.domain())
	}
	return nil
}

var launchdPID = regexp.MustCompile(`(?m)^\s*pid = (\d+)\s*$`)

func (c launchdCtl) State(ctx context.Context, label string) (bool, int, error) {
	out, err := ctlRun(ctx, "launchctl", "print", c.target(label))
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return false, 0, nil // 113: 그런 서비스가 없다
		}
		return false, 0, err
	}
	pid := 0
	if m := launchdPID.FindStringSubmatch(out); m != nil {
		pid, _ = strconv.Atoi(m[1])
	}
	return true, pid, nil
}

func (c launchdCtl) Load(ctx context.Context, label, unit string) error {
	_, err := ctlRun(ctx, "launchctl", "bootstrap", c.domain(), unit)
	return err
}

// Unload 는 bootout 뒤 목록에서 사라질 때까지 기다린다(5초) - bootout 은 비동기라 곧바로 bootstrap 하면 「이미 있음」으로 진다.
func (c launchdCtl) Unload(ctx context.Context, label string) error {
	if loaded, _, err := c.State(ctx, label); err != nil || !loaded {
		return err
	}
	_, berr := ctlRun(ctx, "launchctl", "bootout", c.target(label))
	end := time.Now().Add(5 * time.Second)
	for time.Now().Before(end) {
		if loaded, _, err := c.State(ctx, label); err == nil && !loaded {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	if berr != nil {
		return berr
	}
	return fmt.Errorf("%s 가 5초 안에 안 내려갔다", label)
}

func (c launchdCtl) Restart(ctx context.Context, label string, kill bool) error {
	args := []string{"kickstart"}
	if kill {
		args = append(args, "-k")
	}
	_, err := ctlRun(ctx, "launchctl", append(args, c.target(label))...)
	return err
}

func (launchdCtl) Forget(context.Context) error { return nil }

// ── systemd --user ──

type systemdCtl struct{}

func (systemdCtl) unit(label string) string { return label + ".service" }

func (systemdCtl) Ready(ctx context.Context) error {
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemctl 이 없다")
	}
	if _, err := ctlRun(ctx, "systemctl", "--user", "show-environment"); err != nil {
		return errors.New("이 사용자의 systemd(--user)에 못 닿는다 - 로그인 세션의 사용자 관리자가 있어야 한다")
	}
	return nil
}

func (c systemdCtl) State(ctx context.Context, label string) (bool, int, error) {
	out, err := ctlRun(ctx, "systemctl", "--user", "show", "-p", "LoadState", "-p", "ActiveState", "-p", "MainPID", c.unit(label))
	if err != nil {
		return false, 0, err
	}
	kv := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			kv[k] = v
		}
	}
	pid, _ := strconv.Atoi(kv["MainPID"])
	loaded := kv["LoadState"] == "loaded" && kv["ActiveState"] != "inactive" && kv["ActiveState"] != "failed" && kv["ActiveState"] != ""
	return loaded, pid, nil
}

func (c systemdCtl) Load(ctx context.Context, label, _ string) error {
	for _, args := range [][]string{{"daemon-reload"}, {"reset-failed", c.unit(label)}, {"enable", c.unit(label)}, {"restart", c.unit(label)}} {
		if _, err := ctlRun(ctx, "systemctl", append([]string{"--user"}, args...)...); err != nil && args[0] != "reset-failed" {
			return err
		}
	}
	return nil
}

func (c systemdCtl) Unload(ctx context.Context, label string) error {
	_, err := ctlRun(ctx, "systemctl", "--user", "disable", "--now", c.unit(label))
	_, _ = ctlRun(ctx, "systemctl", "--user", "reset-failed", c.unit(label))
	if err != nil {
		if loaded, _, serr := c.State(ctx, label); serr == nil && !loaded {
			return nil
		}
	}
	return err
}

func (c systemdCtl) Restart(ctx context.Context, label string, kill bool) error {
	verb := "start"
	if kill {
		verb = "restart"
	}
	_, err := ctlRun(ctx, "systemctl", "--user", verb, c.unit(label))
	return err
}

func (systemdCtl) Forget(ctx context.Context) error {
	_, err := ctlRun(ctx, "systemctl", "--user", "daemon-reload")
	return err
}

// ctlFor 는 이 플랫폼의 관리자다(없으면 nil - darwin · linux 밖).
func ctlFor(goos string) svcCtl {
	switch goos {
	case "darwin":
		return launchdCtl{uid: os.Getuid()}
	case "linux":
		return systemdCtl{}
	}
	return nil
}
