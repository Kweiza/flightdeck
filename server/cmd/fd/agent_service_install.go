package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/kweiza/flightdeck/internal/buildinfo"
	"github.com/kweiza/flightdeck/internal/filelock"
	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
)

// fd agent install · uninstall · selfcheck 와 판 넘김(훅의 후보 · agent 의 검증 · 승격).

const (
	agentVerifyTimeout = 120 * time.Second // 후보 판 selfcheck 자식의 상한(첫 빌드 몫)
	agentVerifyOutMax  = 4 << 10
	agentReadyBudget   = 60 * time.Second
)

// ── selfcheck ──

// agentStartCheck 는 fd agent 가 잠금 앞에서 거는 기동 판정이다 - agentRun 과 `fd agent selfcheck`(launch 의 검증 · 판 넘김의 검증 ·
// install 의 사전 점검)가 이 함수 하나를 부른다. 새 판이 기동에서 지면 selfcheck 도 진다.
func agentStartCheck(root string) error {
	if !agentSupported {
		return errors.New("이 플랫폼에서는 fd agent 가 초인종(유닉스 소켓)을 울리지 못한다")
	}
	if !filelock.Supported {
		return errors.New("이 플랫폼은 파일 잠금을 못 건다")
	}
	if !filepath.IsAbs(root) {
		return fmt.Errorf("fd agent 상태 폴더가 절대경로가 아니다(%s)", clip(root, 200))
	}
	top, err := openPrivDir(root)
	if err != nil {
		return fmt.Errorf("fd agent 상태 폴더를 못 쓴다: %w", err)
	}
	defer top.close()
	dir, err := top.sub(agentDirName)
	if err != nil {
		return fmt.Errorf("fd agent 상태 폴더를 못 쓴다: %w", err)
	}
	defer dir.close()
	for _, name := range []string{"id", "salt"} {
		b, err := dir.read(name, 256)
		switch {
		case errors.Is(err, os.ErrNotExist): // 처음 띄울 때 agentSecret 이 만든다
		case err != nil:
			return fmt.Errorf("%s 를 못 읽었다: %w", dir.join(name), err)
		case !isHex32(strings.TrimSpace(string(b))):
			return fmt.Errorf("%s 의 꼴이 틀렸다(32 hex 가 아니다)", clip(dir.join(name), 200))
		}
	}
	return nil
}

// agentSelfcheck 는 `fd agent selfcheck` 다. 계약: 통과면 첫 줄 `fd agent selfcheck ok build=<좌표> version=<판>` · 0.
func agentSelfcheck(get func(string) (string, bool), root string, out io.Writer) int {
	if err := agentStartCheck(root); err != nil {
		fmt.Fprintln(out, "fd agent selfcheck: 이 판은 기동에서 진다 - "+err.Error())
		return 1
	}
	v := pluginVersionAt(myPluginRoot(get))
	if v == "" {
		v = "-"
	}
	fmt.Fprintf(out, "%sbuild=%s version=%s\n", selfcheckOK, buildinfo.Short(buildinfo.Self()), v)
	return 0
}

// runRootSelfcheck 는 root 판의 `bin/fd agent selfcheck` 를 자식으로 돌린다(자기 프로세스 그룹 · 120초 · 출력 흐름마다 4 KiB). 첫 줄
// 계약이 맞을 때만 통과다 - bin/fd 가 빌드 실패에 0 · 무출력을 내도 진다.
func runRootSelfcheck(ctx context.Context, root string, env []string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, agentVerifyTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(root, "bin", "fd"), "agent", "selfcheck")
	cmd.Env = env
	cmd.WaitDelay = 2 * time.Second
	o, e := &tailCap{max: agentVerifyOutMax}, &tailCap{max: agentVerifyOutMax}
	cmd.Stdout, cmd.Stderr = o, e
	err := gitreader.RunGroup(cmd)
	line := firstOutputLine(o.String())
	if err == nil && strings.HasPrefix(line, selfcheckOK) {
		return line, nil
	}
	why := strings.TrimSpace(firstOutputLine(strings.TrimSpace(o.String() + "\n" + e.String())))
	if err != nil {
		return "", fmt.Errorf("%v: %s", err, clip(why, 200))
	}
	return "", fmt.Errorf("첫 줄 계약을 안 냈다: %s", clip(why, 200))
}

// environWithout 는 env 에서 keys 를 뺀 것이다.
func environWithout(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		drop := false
		for _, x := range keys {
			drop = drop || k == x
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

// ── 훅의 후보 ──

// gatherAdvance 는 서비스 자리(잠금 아래)에서 judge.AgentRootAdvance 의 입력을 모은다.
func gatherAdvance(d *privDir, mine, home string) judge.AgentAdvanceIn {
	in := judge.AgentAdvanceIn{Mine: observeRoot(mine, home)}
	if rec, err := readRecord(d); err == nil {
		in.Installed, in.Pinned, in.Dev = true, rec.Pinned, rec.Dev
	}
	if r, err := d.readLine(svcRoot); err == nil {
		in.Root = observeRoot(r, home)
	}
	if n, err := d.readLine(svcNext); err == nil {
		in.Next = observeRoot(n, home)
	}
	f := readFailRec(d)
	in.MineFailed = f.names(in.Mine.Path, in.Mine.Version)
	in.NextFailed = in.Next.Path != "" && f.names(in.Next.Path, in.Next.Version)
	return in
}

// advanceAgentService 는 SessionStart 훅이 자기 플러그인 루트를 서비스 후보(next)로 내는 자리다 - 판정은 judge.AgentRootAdvance 하나,
// 쓰는 것은 next 한 파일뿐이다(launch · 정의 파일은 install 만). 서비스가 안 깔렸으면 아무것도 만들지 않는다. 잠금을 200 ms 안에 못 잡으면
// 이번 훅은 건너뛴다(다음 훅). 네트워크를 안 쓴다 - 느린 서버의 훅 기한에 안 잘리게 서버 부르기 앞에서 부른다.
func advanceAgentService(get func(string) (string, bool), home string, log *slog.Logger) {
	mine := myPluginRoot(get)
	if !agentSupported || mine == "" {
		return
	}
	dir, _, err := agentServiceDir(get, home)
	if err != nil {
		return
	}
	if _, err := os.Lstat(filepath.Join(dir, svcRecord)); err != nil {
		return
	}
	d, err := openServiceDir(dir)
	if err != nil {
		log.Debug("fd agent 서비스 자리를 못 열었다 - 후보를 안 낸다", "error", err.Error())
		return
	}
	defer d.close()
	err = withDirLock(d, svcHookWait, func() error {
		ok, why := judge.AgentRootAdvance(gatherAdvance(d, mine, home))
		log.Debug("fd agent 후보", "write", ok, "why", why)
		if !ok {
			return nil
		}
		return d.writeAtomic(svcNext, []byte(mine+"\n"))
	})
	if err != nil {
		log.Debug("fd agent 후보를 못 냈다", "error", err.Error())
	}
}

// ── agent 쪽: 검증 · 승격 ──

// agentSvc 는 서비스 모드(`fd agent run --service`)의 판 넘김이다.
type agentSvc struct {
	dir    string // 서비스 자리
	mine   string // 이 실행의 플러그인 루트(실경로)
	home   string
	log    *slog.Logger
	now    func() time.Time
	verify func(ctx context.Context, root string) (string, error)
}

func newAgentSvc(get func(string) (string, bool), home string, log *slog.Logger) *agentSvc {
	dir, _, _ := agentServiceDir(get, home)
	return &agentSvc{dir: dir, mine: myPluginRoot(get), home: home, log: log, now: time.Now,
		verify: func(ctx context.Context, root string) (string, error) {
			return runRootSelfcheck(ctx, root, environWithout(os.Environ(), "CLAUDE_PLUGIN_ROOT", "CLAUDE_PLUGIN_DATA", "FD_PLUGIN_ROOT"))
		}}
}

// decideNext 는 selfwatch 틱에서 후보를 잴지다. 순수 함수다(Action 은 Decide 와 같은 열거 - ActNothing · ActVerify 만 낸다).
func decideNext(mine, next, nextVersion string, failed agentFailRec, readErr error) (Action, string) {
	switch {
	case readErr != nil:
		return ActNothing, "후보 없음"
	case next == mine:
		return ActNothing, "후보가 지금 판이다"
	case failed.names(next, nextVersion):
		return ActNothing, "이미 검증에 진 판이다 - 다른 판이 후보가 되거나 사람이 그 판에서 install 하면 다시 잰다"
	}
	return ActVerify, "새 후보 " + next
}

// promoteSelf 는 launch 가 next 를 selfcheck 로 잰 뒤 `--promote` 로 띄운 실행이 자기 루트(= launch 가 잰 값)를 root 로 쓰는 자리다.
// ★ 잠금 아래 다시 읽고 정한다: launch 가 잰 뒤 이 자리까지(빌드가 끼면 수십 초) 사람이 install 로 다른 판을 root 로 썼을 수 있다. 그 root 는
// install 이 서비스 환경으로 잰 값이라 덮지 않는다(install 이 곧 다시 띄워 그 판으로 넘긴다). 그래서 쓰는 것은 next 가 아직 나일 때, 또는
// root 가 여전히 깨졌을 때뿐이다(그사이 훅이 더 높은 후보를 냈어도 깨진 root 를 두면 다음 띄움이 그 후보 하나에 걸린다).
func (s *agentSvc) promoteSelf() {
	if s.mine == "" {
		return
	}
	d, err := openServiceDir(s.dir)
	if err != nil {
		return
	}
	defer d.close()
	wrote := false
	err = withDirLock(d, svcLockWait, func() error {
		n, nerr := d.readLine(svcNext)
		cur, rerr := d.readLine(svcRoot)
		if cur == s.mine || !(nerr == nil && n == s.mine) && rerr == nil && observeRoot(cur, s.home).Healthy {
			return nil
		}
		if err := d.writeAtomic(svcRoot, []byte(s.mine+"\n")); err != nil {
			return err
		}
		wrote = true
		if nerr == nil && n == s.mine {
			if err := d.remove(svcNext); err != nil {
				return err
			}
		}
		return clearFailedUpTo(d, pluginVersionAt(s.mine))
	})
	switch {
	case err != nil:
		s.log.Warn("fd agent 가 자기 판을 root 로 못 올렸다 - 다음 띄움에도 launch 가 후보를 다시 잰다", "error", err.Error())
	case wrote:
		s.log.Info("fd agent 가 후보 판을 root 로 올렸다(launch 가 root 를 못 띄웠다)", "root", s.mine)
	default:
		s.log.Info("fd agent 는 root 를 안 바꾼다 - 그사이 다른 판이 root 가 됐다", "root", s.mine)
	}
}

// clearFailedUpTo 는 root 를 판 v 로 올린 자리(서비스 잠금 아래 - step · promoteSelf · install)에서 v 이하 판의 검증 실패 기록을 지운다.
// root 보다 높지 않은 판의 실패는 지난 일이다 - 남기면 건강 줄이 「그 판의 세션에서 install」을 짚고, 그 처방은 install 의 「더 높은 판을 돈다
// - 내리려면 --pin」으로 판을 내리는 길이 된다(건강 줄도 root 보다 높은 실패만 낸다 - failedAboveRoot). 판을 못 읽는 기록도 지운다.
func clearFailedUpTo(d *privDir, v string) error {
	f := readFailRec(d)
	if f.V != 1 {
		return nil
	}
	if fv, ok := judge.ParsePluginVersion(f.Version); ok {
		if rv, rok := judge.ParsePluginVersion(v); !rok || judge.ComparePluginVersion(fv, rv) > 0 {
			return nil
		}
	}
	return d.remove(svcFailed)
}

// step 은 selfwatch 한 틱이다. 후보가 새 판이면 그 판의 selfcheck 로 재고, 통과면 잠금 아래 next 를 다시 읽어 **검증한 그 값과 같을 때만**
// root 로 바꾸고 참(끝낸다 - 관리자가 새 판으로 다시 띄운다). 지면 next.failed 를 쓰고 옛 판으로 계속 돈다.
func (s *agentSvc) step(ctx context.Context) bool {
	d, err := openServiceDir(s.dir)
	if err != nil {
		return false
	}
	defer d.close()
	next, rerr := d.readLine(svcNext)
	version := pluginVersionAt(next)
	if act, _ := decideNext(s.mine, next, version, readFailRec(d), rerr); act != ActVerify {
		return false
	}
	s.log.Info("fd agent 새 판 후보를 잰다", "next", next, "version", version)
	_, verr := s.verify(ctx, next)
	if ctx.Err() != nil {
		return false
	}
	moved := false
	err = withDirLock(d, svcLockWait, func() error {
		if verr != nil {
			rec, _ := json.Marshal(agentFailRec{V: 1, Root: next, Version: version, At: s.now().UTC().Format(time.RFC3339), Why: clip(verr.Error(), 300)})
			return d.writeAtomic(svcFailed, append(rec, '\n'))
		}
		if cur, err := d.readLine(svcNext); err != nil || cur != next {
			return nil // 그사이 후보가 바뀌었다 - 다음 틱에 새 후보를 잰다
		}
		if err := d.writeAtomic(svcRoot, []byte(next+"\n")); err != nil {
			return err
		}
		moved = true
		if err := d.remove(svcNext); err != nil {
			s.log.Warn("fd agent 후보를 못 지웠다 - 다음 틱에 같은 판이라 다시 안 잰다", "error", err.Error())
		}
		if err := clearFailedUpTo(d, version); err != nil {
			s.log.Warn("fd agent 지난 검증 실패 기록을 못 지웠다 - 건강 줄은 root 보다 높은 실패만 낸다", "error", err.Error())
		}
		return nil
	})
	switch {
	case err != nil:
		s.log.Warn("fd agent 판 넘김 기록을 못 썼다", "error", err.Error())
	case verr != nil:
		s.log.Warn("fd agent 새 판이 검증에 졌다 - 옛 판으로 계속 돈다", "next", next, "version", version, "why", clip(verr.Error(), 300))
	case moved:
		s.log.Info("fd agent 가 새 판으로 넘어간다 - 끝내면 서비스가 새 판으로 다시 띄운다", "root", next, "version", version)
	}
	return moved
}

// rotateAgentLog 는 서비스 로그(stderr 가 정규 파일일 때)가 max 를 넘으면 비우고 한 줄을 남긴다(O_APPEND 라 이어 쓴다).
func rotateAgentLog(f *os.File, max int64) bool {
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= max {
		return false
	}
	if f.Truncate(0) != nil {
		return false
	}
	fmt.Fprintf(f, "%s fd agent: 로그가 %d 바이트를 넘어 비웠다\n", time.Now().UTC().Format(time.RFC3339), max)
	return true
}

// ── install · uninstall ──

// agentInstaller 는 fd agent install · uninstall 이다. 차례 · 판정은 여기, 관리자 부르기는 svcCtl, 바깥 사실(OS · 사용자 · go 자리 ·
// selfcheck 자식 · 시계)은 끼움 자리다.
type agentInstaller struct {
	get       func(string) (string, bool)
	home      string
	goos      string
	user      string
	ctl       svcCtl
	out       io.Writer
	goDir     func() string
	selfcheck func(ctx context.Context, root string, env []envKV) error
	holder    func(ctx context.Context, root string) int // agent 잠금 주인 pid(agentLockHolder - 시험이 끼운다)
	underLock func()                                     // 시험 끼움 자리: 서비스 잠금을 쥔 채 쓰기 앞에서 부른다(nil 이면 없음)
	now       func() time.Time
	ready     time.Duration
	poll      time.Duration
}

func newAgentInstaller(get func(string) (string, bool), out io.Writer) *agentInstaller {
	return &agentInstaller{get: get, home: homeDir(get), goos: runtime.GOOS, user: osUserName(), ctl: ctlFor(runtime.GOOS), out: out,
		goDir: func() string {
			if p, err := exec.LookPath("go"); err == nil && filepath.IsAbs(p) {
				return filepath.Dir(p)
			}
			return ""
		},
		selfcheck: func(ctx context.Context, root string, env []envKV) error {
			kv := make([]string, 0, len(env))
			for _, e := range env {
				kv = append(kv, e.K+"="+e.V)
			}
			_, err := runRootSelfcheck(ctx, root, kv)
			return err
		},
		holder: agentLockHolder,
		now:    time.Now, ready: agentReadyBudget, poll: 200 * time.Millisecond}
}

type agentInstallReq struct {
	Label           string
	Pin, Dev, Print bool
}

// installChange 는 install 이 실제로 바꾼 파일이다.
type installChange struct{ record, launch, root, unit bool }

func (c installChange) any() bool { return c.record || c.launch || c.root || c.unit }

func (in *agentInstaller) render(s agentUnitSpec) ([]byte, error) {
	if in.goos == "darwin" {
		return renderLaunchd(s)
	}
	return renderSystemd(s)
}

// install 은 사전 점검을 다 지난 뒤에만 쓴다(기록 → launch → root → 정의 파일, 바이트가 같으면 안 쓴다) → 올린다 → 다음에 실제로 뜬 것
// (관리자 pid = agent/run 의 pid)으로 준비를 잰다.
func (in *agentInstaller) install(ctx context.Context, req agentInstallReq) int {
	fail := func(why string) int {
		fmt.Fprintln(in.out, "AGENT_INSTALL_FAILED: "+why)
		return 1
	}
	if in.ctl == nil {
		fmt.Fprintf(in.out, "이 플랫폼(%s)은 fd agent install 을 모른다 - fd agent run 을 직접 서비스로 걸어라\n", in.goos)
		return 2
	}
	mine := myPluginRoot(in.get)
	if mine == "" {
		fmt.Fprintln(in.out, "플러그인 루트(FD_PLUGIN_ROOT)가 없다 - 플러그인의 bin/fd 로 부른다")
		return 2
	}
	side := observeRoot(mine, in.home)
	switch {
	case !side.Healthy:
		return fail("이 플러그인 루트가 반쪽이다(bin/fd · .claude-plugin/plugin.json 의 판): " + mine)
	case side.Checkout && !req.Dev:
		return fail("이 루트는 저장소 체크아웃이다(" + mine + ") - 설치본(플러그인 캐시)의 세션에서 부르거나, 개발용이면 --dev")
	case !side.Checkout && req.Dev:
		return fail("--dev 는 저장소 체크아웃에만 쓴다")
	case side.Orphaned && !req.Pin:
		return fail("이 판(" + side.Version + ")은 Claude Code 가 지울 판이다(.orphaned_at) - 새 세션에서 부르거나, 이 판에 묶으려면 --pin")
	}
	if err := agentStateRefusal(in.get, in.home); err != nil {
		return fail(err.Error())
	}
	dir, suffix, err := agentServiceDir(in.get, in.home)
	if err != nil {
		return fail(err.Error())
	}
	label := req.Label
	if d, err := openServiceDir(dir); err == nil {
		if rec, err := readRecord(d); err == nil && label == "" {
			label = rec.Label
		}
		d.close()
	}
	if label == "" {
		label = defaultAgentLabel(in.goos, in.user, suffix)
	}
	unit, logp := agentUnitPaths(in.goos, in.get, in.home, label)
	goDir := in.goDir()
	spec := agentUnitSpec{Label: label, Dir: dir, Log: logp, Env: agentServiceEnv(in.get, in.home, goDir)}
	unitBytes, err := in.render(spec)
	if err != nil {
		return fail(err.Error())
	}
	launchBytes, err := renderLaunch(dir, launchSleepS)
	if err != nil {
		return fail(err.Error())
	}
	if req.Print {
		fmt.Fprintf(in.out, "# %s\n%s\n# %s\n%s", unit, unitBytes, filepath.Join(dir, svcLaunch), launchBytes)
		return 0
	}
	if err := in.ctl.Ready(ctx); err != nil {
		return fail(err.Error())
	}
	// ★ 서비스가 실제로 받을 환경(허용 목록 · PATH · HOME)으로 이 판의 selfcheck 를 돌린다 - 지금 셸 환경으로 재면 서비스에서만 go 가 없는 길을 못 본다.
	if err := in.selfcheck(ctx, mine, spec.Env); err != nil {
		return fail("이 판이 서비스 환경에서 selfcheck 에 졌다 - " + err.Error())
	}
	start := in.now()
	d, err := openPrivDir(dir)
	if err != nil {
		return fail(err.Error())
	}
	defer d.close()
	var ch installChange
	if err := withDirLock(d, svcLockWait, func() error {
		if in.underLock != nil {
			in.underLock()
		}
		var werr error
		ch, werr = in.writeFiles(ctx, d, req, side, label, unit, logp, unitBytes, launchBytes)
		return werr
	}); err != nil {
		return fail(err.Error())
	}
	loaded, pid0, err := in.ctl.State(ctx, label)
	if err != nil {
		return fail(err.Error())
	}
	switch {
	case ch.unit || !loaded:
		if loaded {
			if err := in.ctl.Unload(ctx, label); err != nil {
				return fail(err.Error())
			}
		}
		if err := in.ctl.Load(ctx, label, unit); err != nil {
			return fail(err.Error() + in.loginItemsHint())
		}
	case ch.root:
		err = in.ctl.Restart(ctx, label, true)
	default:
		err = in.ctl.Restart(ctx, label, false)
	}
	if err != nil {
		return fail(err.Error())
	}
	// 「그대로」는 도는 agent 를 바꿀 일이 없을 때다: root(띄울 판) · 정의가 그대로면 기록(--pin 걸기 · 풀기 · --dev)과 launch 틀은 다음
	// 띄움부터 쓰이므로 도는 실행을 기다릴 것이 없다(kickstart · start 는 도는 것을 그대로 둔다).
	same := !ch.root && !ch.unit && loaded && pid0 > 0
	code := in.awaitReady(ctx, label, logp, side.Version, start, same, pid0)
	if code == 0 && goDir == "" {
		fmt.Fprintln(in.out, "  서비스 PATH 에 go 가 없다 - 캐시가 지워져 바이너리를 다시 지어야 할 때 서비스가 못 짓는다(go 를 PATH 에 두고 다시 fd agent install)")
	}
	return code
}

func (in *agentInstaller) loginItemsHint() string {
	if in.goos == "darwin" {
		return " - macOS 로그인 항목에서 막혔으면 시스템 설정 › 일반 › 로그인 항목에서 켠다"
	}
	return ""
}

// writeFiles 는 서비스 잠금 아래에서 다시 읽고 판정한 뒤 쓴다. 기록이 먼저다 - 중간에 끊겨도 uninstall · 다시 install 이 안다.
func (in *agentInstaller) writeFiles(ctx context.Context, d *privDir, req agentInstallReq, side judge.AgentRootSide, label, unit, logp string,
	unitBytes, launchBytes []byte) (installChange, error) {
	var ch installChange
	mine := side.Path
	mv, _ := judge.ParsePluginVersion(side.Version)
	if err := unitOwnedOrAbsent(in.goos, unit, d.join(svcLaunch)); err != nil {
		return ch, err
	}
	if cur, err := d.readLine(svcRoot); err == nil && cur != mine {
		cs := observeRoot(cur, in.home)
		if cv, ok := judge.ParsePluginVersion(cs.Version); ok && cs.Healthy && !cs.Checkout && judge.ComparePluginVersion(cv, mv) > 0 && !req.Pin {
			return ch, fmt.Errorf("서비스가 더 높은 판 %s 을 돈다 - 내리려면 --pin(훅의 자동 올림을 멈춘다)", cs.Version)
		}
	}
	old, oldErr := readRecord(d)
	if oldErr == nil && old.Label != label {
		// 바꿔 깔기: 옛 라벨을 먼저 내린다. 옛 정의 파일은 지금 규칙으로 계산한 자리와 같을 때만 지운다.
		if err := in.ctl.Unload(ctx, old.Label); err != nil {
			return ch, err
		}
		if u, _ := agentUnitPaths(in.goos, in.get, in.home, old.Label); u == old.Unit && unitOwnedOrAbsent(in.goos, old.Unit, d.join(svcLaunch)) == nil {
			if err := os.Remove(old.Unit); err != nil && !errors.Is(err, os.ErrNotExist) {
				return ch, err
			}
		}
	}
	rec := agentServiceRecord{V: svcRecordV, OS: in.goos, Label: label, Unit: unit, Log: logp, Dev: req.Dev, Pinned: req.Pin,
		InstalledAt: in.now().UTC().Format(time.RFC3339)}
	if oldErr == nil {
		o := old
		o.InstalledAt = rec.InstalledAt
		if o == rec {
			rec.InstalledAt = old.InstalledAt
		}
	}
	recBytes, _ := json.MarshalIndent(rec, "", "  ")
	var err error
	if ch.record, err = d.writeIfChanged(svcRecord, append(recBytes, '\n')); err != nil {
		return ch, err
	}
	if ch.launch, err = d.writeIfChanged(svcLaunch, launchBytes); err != nil {
		return ch, err
	}
	if ch.root, err = d.writeIfChanged(svcRoot, []byte(mine+"\n")); err != nil {
		return ch, err
	}
	// 후보 정리: 고정이면 next 를 지우고, 아니면 내 판 이하인 후보를 지운다(더 높은 후보는 도는 agent 가 잰다). 실패 기록은 고정이면 지우고,
	// 아니면 내 판 이하의 것을 지운다(clearFailedUpTo - 사람이 깐 판 자체의 실패도 여기 든다, 사람이 다시 잰 것이다).
	if n, err := d.readLine(svcNext); err == nil {
		nv, ok := judge.ParsePluginVersion(pluginVersionAt(n))
		if req.Pin || n == mine || !ok || judge.ComparePluginVersion(nv, mv) <= 0 {
			if err := d.remove(svcNext); err != nil {
				return ch, err
			}
		}
	}
	if req.Pin {
		if err := d.remove(svcFailed); err != nil {
			return ch, err
		}
	} else if err := clearFailedUpTo(d, side.Version); err != nil {
		return ch, err
	}
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		return ch, err
	}
	if ch.unit, err = writeFileIfChanged(unit, unitBytes); err != nil {
		return ch, err
	}
	return ch, nil
}

// unitOwnedOrAbsent 는 정의 자리 unit 이 비었거나 이 서비스 자리의 launch 를 부르는 정의(우리가 쓴 것)일 때 nil 이다 - 남의 파일(다른 앱 ·
// 라벨 오타 · 손으로 건 옛 서비스)이면 덮거나 지우지 않는다. 못 읽어도(심볼릭 · 특수 파일) 남의 것으로 본다.
func unitOwnedOrAbsent(goos, unit, launch string) error {
	b, err := readFileCapped(unit, svcFileMax)
	switch {
	case errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR): // 조상이 폴더가 아니면 그 자리에 파일이 있을 수 없다
		return nil
	case err == nil && unitCallsLaunch(goos, b, launch):
		return nil
	}
	return fmt.Errorf("정의 자리(%s)에 이 서비스가 쓰지 않은 파일이 있다 - 덮거나 지우지 않는다(다른 --label 을 쓰거나, 손으로 건 서비스면 내리고 그 파일을 치운 뒤 다시)", clip(unit, 200))
}

// writeFileIfChanged 는 path 를 바이트가 다를 때만 같은 폴더의 임시 파일(0600) → rename 으로 바꾼다.
func writeFileIfChanged(path string, data []byte) (bool, error) {
	if old, err := os.ReadFile(path); err == nil && string(old) == string(data) {
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
			return false, nil
		}
	}
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return false, err
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(0o600)
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp, path)
	}
	if werr != nil {
		_ = os.Remove(tmp)
		return false, werr
	}
	return true, nil
}

// readRunInfo 는 <상태>/agent/run 이다.
func readRunInfo(root string) (agentRunInfo, bool) {
	var ri agentRunInfo
	b, err := readPrivateFile(filepath.Join(root, agentDirName, agentRunFile), svcFileMax)
	if err != nil || json.Unmarshal(b, &ri) != nil || ri.V != 1 {
		return agentRunInfo{}, false
	}
	return ri, true
}

// awaitReady 는 준비 관문이다: 관리자가 pid 를 내고 ∧ 잠금이 쥐어져 있고 ∧ agent/run 의 pid 가 그 pid 이고 ∧ (그대로가 아니면) 이번 install
// 뒤에 띄운 실행이어야 준비다. 잠금 주인은 doctor · status 와 같은 whoHoldsAgent 로 가른다 - 손으로 띄운 agent(기록 전 옛 판은 agent/run 을
// 안 쓴다 - OS 가 말한 잠금 주인으로 짚는다)가 쥐었으면 서비스는 그것이 끝나기를 기다린다: 그 말을 하고 0 이다(두 번 잇달아 같은 pid 로 볼 때만 -
// 잠깐 여는 진단 · 바뀌는 중을 오판하지 않게). 기한까지 누가 쥐었는지 못 재면 그 말을 하고 0, 쥔 이가 없으면 실패다.
func (in *agentInstaller) awaitReady(ctx context.Context, label, logp, version string, start time.Time, same bool, pid0 int) int {
	root := agentRoot(in.get, in.home)
	deadline := in.now().Add(in.ready)
	lastHand, lastUnknown := 0, 0 // 앞 재기에서 본 손 agent pid · 누군지 모르는 채 본 관리자 pid
	for {
		loaded, pid, err := in.ctl.State(ctx, label)
		run, runOK := readRunInfo(root)
		held := !agentOff(root)
		hand, unknown := 0, 0
		if err == nil && loaded && pid > 0 && held {
			holder := 0
			if !(runOK && run.PID == pid) { // 기록이 관리자 pid 를 짚으면 묻지 않는다(늘 지나는 길에 lsof 를 안 부른다)
				holder = in.holder(ctx, root)
			}
			switch kind, hp := whoHoldsAgent(held, run, runOK, holder, pid); kind {
			case holderService:
				started, perr := time.Parse(time.RFC3339Nano, run.StartedAt)
				fresh := perr == nil && !started.Before(start.Truncate(time.Second))
				if runOK && run.PID == pid && run.Service && (fresh || same && pid == pid0) {
					tail := ""
					if same && pid == pid0 {
						tail = " (그대로)"
					}
					fmt.Fprintf(in.out, "AGENT_READY label=%s root=%s pid=%d%s\n", label, orVersion(run.Version, version), pid, tail)
					in.noServerHint()
					return 0
				}
			case holderHand:
				if hp == lastHand {
					fmt.Fprintf(in.out, "AGENT_READY label=%s root=%s pid=%d - %s\n", label, version, pid, agentHandHolds(hp))
					return 0
				}
				hand = hp
			case holderUnknown:
				unknown = pid
			}
		}
		lastHand, lastUnknown = hand, unknown
		if in.now().After(deadline) {
			if lastUnknown > 0 {
				fmt.Fprintf(in.out, "AGENT_READY label=%s root=%s pid=%d - 다른 fd agent 가 이 상태 폴더를 쥐고 있다(누군지 못 쟀다 - 옛 판 손 실행일 수 있다), 내리면 서비스가 이어받는다\n",
					label, version, lastUnknown)
				return 0
			}
			where := logp
			if where == "" {
				where = "journalctl --user -u " + label
			}
			fmt.Fprintf(in.out, "AGENT_INSTALL_FAILED: %s 안에 서비스가 fd agent 를 못 띄웠다(로그 %s · 걷으려면 fd agent uninstall)%s\n",
				in.ready, where, in.loginItemsHint())
			return 1
		}
		if !sleepCtx(ctx, in.poll) {
			return 1
		}
	}
}

// orVersion 은 도는 실행이 적은 판(읽히면)이고, 아니면 fallback 이다 - 준비 줄은 실제로 뜬 판을 찍는다(그사이 다른 판이 root 가 됐을 수 있다).
func orVersion(v, fallback string) string {
	if _, ok := judge.ParsePluginVersion(v); ok {
		return v
	}
	return fallback
}

// noServerHint 는 울릴 서버(계정 기기 토큰 fdd_)가 아직 없을 때 한 줄이다.
func (in *agentInstaller) noServerHint() {
	if specs, _ := (&agentRunner{get: in.get, home: in.home}).serverSpecs(); len(specs) == 0 {
		fmt.Fprintln(in.out, "  울릴 서버가 아직 없다 - fd login 뒤 저절로 붙는다(설정 바뀜을 본다)")
	}
}

// uninstall 은 기록의 정의 자리가 지금 규칙의 자리와 같을 때만 지운다. 정체(id · salt) · 서버별 상태 · 받는 곳 · 로그는 남긴다 - id 를
// 지우면 다시 깔 때 「다른 상태 폴더」로 점유가 다투고, 미보고 기록은 보고돼야 한다.
func (in *agentInstaller) uninstall(ctx context.Context) int {
	if in.ctl == nil {
		fmt.Fprintf(in.out, "이 플랫폼(%s)은 fd agent uninstall 을 모른다\n", in.goos)
		return 2
	}
	dir, suffix, err := agentServiceDir(in.get, in.home)
	if err != nil {
		fmt.Fprintln(in.out, "AGENT_UNINSTALL_FAILED: "+err.Error())
		return 1
	}
	d, derr := openServiceDir(dir)
	var rec agentServiceRecord
	haveRec := false
	if derr == nil {
		defer d.close()
		rec, err = readRecord(d)
		haveRec = err == nil
	}
	label := rec.Label
	if !haveRec {
		label = defaultAgentLabel(in.goos, in.user, suffix)
	}
	unit, logp := agentUnitPaths(in.goos, in.get, in.home, label)
	if haveRec && rec.Unit != unit {
		fmt.Fprintf(in.out, "AGENT_UNINSTALL_FAILED: 기록의 정의 자리(%s)가 지금 규칙의 자리(%s)와 다르다 - 아무것도 안 지웠다, 손으로 확인한다\n", rec.Unit, unit)
		return 1
	}
	_, uerr := os.Lstat(unit)
	if !haveRec && uerr != nil {
		fmt.Fprintln(in.out, "AGENT_NOT_INSTALLED")
		return 0
	}
	if err := unitOwnedOrAbsent(in.goos, unit, filepath.Join(dir, svcLaunch)); err != nil {
		fmt.Fprintln(in.out, "AGENT_UNINSTALL_FAILED: "+err.Error()+" - 아무것도 안 지웠다")
		return 1
	}
	var left []string
	step := func(what string, err error) {
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			left = append(left, what+" - "+clip(err.Error(), 200))
		}
	}
	work := func() error {
		step("내리기", in.ctl.Unload(ctx, label))
		if _, err := os.Lstat(unit); err == nil {
			step("정의 파일 "+unit, os.Remove(unit))
		}
		step("관리자 다시 읽기", in.ctl.Forget(ctx))
		if d != nil {
			for _, n := range []string{svcRecord, svcLaunch, svcRoot, svcNext, svcFailed} {
				step(d.join(n), d.remove(n))
			}
		}
		return nil
	}
	if d != nil {
		step("서비스 잠금", withDirLock(d, svcLockWait, work))
		_ = d.remove(".lock")
		_ = os.Remove(dir) // 빈 자리만 지워진다
	} else {
		_ = work()
	}
	if len(left) > 0 {
		fmt.Fprintf(in.out, "AGENT_UNINSTALL_FAILED: 일부를 못 걷었다(다시 부르면 남은 것을 걷는다)\n  %s\n", strings.Join(left, "\n  "))
		return 1
	}
	root := agentRoot(in.get, in.home)
	fmt.Fprintf(in.out, "AGENT_UNINSTALLED label=%s\n", label)
	where := logp
	if where == "" {
		where = "journalctl --user -u " + label
	}
	fmt.Fprintf(in.out, "  남긴 것: 정체 · 서버별 상태 %s (다시 깔면 같은 agent 로 이어진다) · 받는 곳 %s · 로그 %s\n",
		filepath.Join(root, agentDirName), filepath.Join(root, sessionsDirName), where)
	return 0
}

// runAgentService 는 `fd agent install|uninstall` 의 인자를 읽는다.
func runAgentService(ctx context.Context, verb string, args []string, get func(string) (string, bool), out io.Writer) int {
	fs := flag.NewFlagSet("agent "+verb, flag.ContinueOnError)
	fs.SetOutput(out)
	var req agentInstallReq
	if verb == "install" {
		fs.StringVar(&req.Label, "label", "", "서비스 라벨(비면 깔린 것 · 기본 com.<사용자>.flightdeck-agent, systemd 는 flightdeck-agent)")
		fs.BoolVar(&req.Pin, "pin", false, "이 판에 고정한다 - 훅이 판을 안 올린다(지금보다 낮은 판으로 내릴 때 필요)")
		fs.BoolVar(&req.Dev, "dev", false, "저장소 체크아웃을 건다(개발용 - 판을 안 올린다)")
		fs.BoolVar(&req.Print, "print", false, "정의 파일 · 진입 스크립트를 쓰지 않고 내기만 한다")
	}
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		fmt.Fprintln(out, "모르는 인자다: "+agentHelp)
		return 2
	}
	in := newAgentInstaller(get, out)
	if verb == "install" {
		if req.Label != "" && !svcLabelShape.MatchString(req.Label) {
			fmt.Fprintln(out, "AGENT_INSTALL_FAILED: 라벨 꼴이 틀렸다 - 영문 · 숫자로 시작하고 영문 · 숫자 · . _ - 만 100 자까지")
			return 2
		}
		return in.install(ctx, req)
	}
	return in.uninstall(ctx)
}
