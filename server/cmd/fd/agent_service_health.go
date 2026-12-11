package main

import (
	"context"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
)

// fd agent 의 건강 - SessionStart 배너 꼬리 · fd doctor 줄 · fd agent status 머리 · fd setup 절이 이 한 벌(agentHealthFacts → 순수 함수)을
// 쓴다. 문구를 자리마다 두면 한 자리만 고쳤을 때 같은 상태를 다르게 말한다.

// agentHealthFacts 는 이 기기 fd agent 의 관측이다. 네트워크를 안 쓴다.
type agentHealthFacts struct {
	Supported    bool // 이 플랫폼에서 fd agent 가 돈다(유닉스 소켓)
	NoCtl        bool // 서비스 관리자(launchd · systemd --user)가 없다 - install 을 못 하는 유닉스(BSD 등)
	Running      bool // agent 잠금이 쥐어져 있다
	Run          agentRunInfo
	RunOK        bool
	Holder       int  // OS 가 말한 agent 잠금 주인 pid(못 쟀거나 안 쟀으면 0) - whoHoldsAgent 의 입력
	Installed    bool // service.json 이 읽힌다
	Rec          agentServiceRecord
	DefOnly      string // 기록 없이 기본 라벨의 정의 파일만 남았다(그 자리)
	Root         judge.AgentRootSide
	Next         judge.AgentRootSide
	Failed       agentFailRec
	StaleTmpl    bool   // launch 머리가 이 판의 틀과 다르다
	RunCheckout  bool   // 도는 agent 의 루트가 저장소 체크아웃이다
	CacheVersion string // 플러그인 캐시에서 고른 설치본 판(fd-hook 과 같은 규칙)
	Ctl          string // 배너용: 깔림 + 꺼짐일 때만 잰 관리자 상태("loaded" · "unloaded" · "")
}

// observeAgentHealth 는 관측을 모은다. forBanner 면(SessionStart 배너 - 훅 기한 안) 깔림 + 꺼짐일 때만 관리자에게 올라 있는지 묻고(「다시 뜨는
// 중」) 잠금 주인은 안 잰다. 아니면(doctor · status · setup) 켜졌을 때 잠금 주인 pid 를 OS 에 묻는다(손으로 띄운 agent 짚기).
func observeAgentHealth(ctx context.Context, get func(string) (string, bool), forBanner bool) agentHealthFacts {
	home := homeDir(get)
	root := agentRoot(get, home)
	f := agentHealthFacts{Supported: agentSupported, NoCtl: ctlFor(runtime.GOOS) == nil}
	f.Running = !agentOff(root)
	if f.Running {
		f.Run, f.RunOK = readRunInfo(root)
		f.RunCheckout = f.RunOK && f.Run.Root != "" && isCheckout(f.Run.Root, home)
		if !forBanner {
			f.Holder = agentLockHolder(ctx, root)
		}
	}
	f.CacheVersion = installedPluginVersion(home)
	dir, suffix, err := agentServiceDir(get, home)
	if err != nil {
		return f
	}
	if d, err := openServiceDir(dir); err == nil {
		if rec, err := readRecord(d); err == nil {
			f.Installed, f.Rec = true, rec
			if r, err := d.readLine(svcRoot); err == nil {
				f.Root = observeRoot(r, home)
			} else {
				f.Root = judge.AgentRootSide{Path: "(없음)"}
			}
			if n, err := d.readLine(svcNext); err == nil {
				f.Next = observeRoot(n, home)
			}
			f.Failed = readFailRec(d)
			if b, err := d.read(svcLaunch, svcFileMax); err != nil || !strings.HasPrefix(string(b), "#!/bin/sh\n"+launchHeadV1+" ") {
				f.StaleTmpl = true
			}
		}
		d.close()
	}
	if !f.Installed {
		// 정의 파일이 있어도 이 서비스 자리의 launch 를 부르는 것(우리가 쓴 것)만 「정의만 남음」이다 - 남의 파일에 install · uninstall 을
		// 짚으면 둘 다 거절한다.
		unit, _ := agentUnitPaths(runtime.GOOS, get, home, defaultAgentLabel(runtime.GOOS, osUserName(), suffix))
		if b, err := readFileCapped(unit, svcFileMax); err == nil && unitCallsLaunch(runtime.GOOS, b, filepath.Join(dir, svcLaunch)) {
			f.DefOnly = unit
		}
	}
	if forBanner && f.Installed && !f.Running {
		if c := ctlFor(runtime.GOOS); c != nil {
			cctx, cancel := context.WithTimeout(ctx, time.Second)
			if loaded, _, err := c.State(cctx, f.Rec.Label); err == nil {
				f.Ctl = map[bool]string{true: "loaded", false: "unloaded"}[loaded]
			}
			cancel()
		}
	}
	return f
}

// agentOffNotInstalled 는 서비스가 안 깔린 기기의 꺼짐 줄이다(doctor · status 같은 말). agentOffNoService 는 서비스 관리자가 없는 유닉스의 것이다.
const (
	agentOffNotInstalled = "fd agent 꺼짐 - 초인종이 안 간다(fd agent install 로 사용자 서비스에 건다)"
	agentOffNoService    = "fd agent 꺼짐 - 초인종이 안 간다(이 플랫폼은 서비스로 못 건다 - fd agent run 을 직접 띄운다)"
)

// agentHolder 는 agent 잠금을 쥔 이의 갈래다.
type agentHolder int

const (
	holderNone    agentHolder = iota // 아무도 안 쥐었다(꺼짐)
	holderService                    // 서비스(launch)가 띄운 실행
	holderHand                       // 손으로 띄운 실행(손으로 건 옛 서비스 포함) - 서비스는 그것이 끝나기를 기다린다
	holderUnknown                    // 쥐었는데 누군지 못 쟀다
)

// whoHoldsAgent 는 agent 잠금을 누가 쥐었는지다 - doctor · status · setup 의 첫 줄과 install 의 준비 관문이 이 함수 하나로 가른다. 순수 함수다.
// held: 잠금이 쥐어져 있다. run: agent/run(띄운 실행이 잠금을 잡은 뒤 쓰는 표시 기록 - 늦거나 낡을 수 있고, 기록 전 옛 판은 안 쓴다).
// holder: OS 가 말한 잠금 주인 pid(못 쟀으면 0). mgr: 서비스 관리자가 말한 pid(안 물었으면 0). 돌려주는 pid 는 쥔 이(모르면 0)다.
func whoHoldsAgent(held bool, run agentRunInfo, runOK bool, holder, mgr int) (agentHolder, int) {
	switch {
	case !held:
		return holderNone, 0
	case mgr > 0 && (holder == mgr || holder == 0 && runOK && run.PID == mgr):
		return holderService, mgr // 관리자가 띄운 그 실행이 쥐었다(기록이 아직 늦을 수 있다)
	case holder > 0 && runOK && run.PID == holder && run.Service:
		return holderService, holder
	case holder > 0:
		return holderHand, holder // 기록이 그 pid 를 손 실행으로 적었거나, 기록을 안 쓴 실행(기록 전 옛 판 · 손으로 건 옛 서비스)이다
	case !runOK || run.PID <= 0:
		return holderUnknown, 0
	case !run.Service:
		return holderHand, run.PID
	case mgr == 0:
		return holderService, run.PID // 관리자를 안 물었다(doctor) - 기록을 믿는다
	}
	return holderUnknown, 0 // 기록은 서비스인데 관리자 pid 가 아니다(낡은 기록 · 바뀌는 중)
}

// agentHandHolds 는 손으로 띄운 agent 가 잠금을 쥐어 서비스가 기다리는 사정의 한 마디다(doctor · status 첫 줄과 install 의 준비 줄이 같이 쓴다).
func agentHandHolds(pid int) string {
	return "손으로 띄운 agent(pid " + strconv.Itoa(pid) + ")가 돈다 - 내리면 서비스가 이어받는다"
}

// agentLockHolder 는 agent 잠금 파일을 쥔 프로세스의 pid 다(못 재면 0). linux 는 /proc/locks(커널이 적은 flock 주인), darwin 은 lsof
// (그 파일을 연 프로세스가 하나일 때만 - 잠금을 쥔 이는 늘 열고 있고, 잠깐 열어 보는 이가 겹치면 둘 이상이라 모름이다). 표시 · 판정 전용이다 -
// 이 pid 로 신호를 보내지 않는다.
func agentLockHolder(ctx context.Context, root string) int {
	path := filepath.Join(root, agentDirName, "lock")
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return 0
	}
	switch runtime.GOOS {
	case "linux":
		id, _, ok := statOwner(fi)
		b, err := readFileCapped("/proc/locks", 4<<20)
		if !ok || err != nil {
			return 0
		}
		return holderFromProcLocks(string(b), id.Dev, id.Ino)
	case "darwin":
		out, err := lockHolderRun(ctx, "/usr/sbin/lsof", "-nP", "-w", "-Fp", "--", path)
		if err != nil {
			return 0
		}
		return holderFromLsof(out)
	}
	return 0
}

// lockHolderRun 은 잠금 주인을 묻는 외부 명령(darwin lsof)을 부르는 자리다. 기한은 관리자 명령과 같은 ctlTimeout 하나다(doctor · status ·
// setup · install 준비 관문만 부른다, 훅 배너는 안 부른다). lsof 는 모든 프로세스의 열린 파일을 훑어서 한가하면 0.2초지만 CPU 가 밀리면 수 초,
// 드물게 그보다 오래 걸린다 - 넘으면 모름(0)이다. 시험은 이 자리를 기한 없는 실제 lsof 로 바꿔 낀다(기한이 아니라 lsof 의 답을 잰다).
var lockHolderRun = ctlRun

// holderFromProcLocks 는 /proc/locks 에서 (dev, ino) 파일의 FLOCK 쓰기 잠금 주인 pid 다(기다리는 줄 「->」는 뺀다, 둘 이상이면 0). dev 는
// linux 의 dev_t(st_dev) 다. 순수 함수다.
func holderFromProcLocks(text string, dev, ino uint64) int {
	major := (dev&0x00000000000fff00)>>8 | (dev&0xfffff00000000000)>>32 // linux dev_t 꼴(glibc · x/sys/unix 의 Major · Minor 와 같은 마스크)
	minor := dev&0x00000000000000ff | (dev&0x00000ffffff00000)>>12
	want := strconv.FormatUint(major, 16) + ":" + strconv.FormatUint(minor, 16) + ":" + strconv.FormatUint(ino, 10)
	found := 0
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		// 1: FLOCK  ADVISORY  WRITE 1234 fd:01:5678 0 EOF
		if len(f) < 6 || f[1] != "FLOCK" || f[3] != "WRITE" {
			continue
		}
		maj, min, ino, ok := splitLockDev(f[5])
		if !ok || maj+":"+min+":"+ino != want {
			continue
		}
		pid, err := strconv.Atoi(f[4])
		if err != nil || pid <= 0 || found != 0 && found != pid {
			return 0
		}
		found = pid
	}
	return found
}

// splitLockDev 는 /proc/locks 의 「maj:min:ino」 를 앞 0 없는 꼴로 가른다(커널은 %02x 로 적는다).
func splitLockDev(s string) (maj, min, ino string, ok bool) {
	p := strings.Split(s, ":")
	if len(p) != 3 {
		return "", "", "", false
	}
	trim := func(x string) string {
		if t := strings.TrimLeft(x, "0"); t != "" {
			return t
		}
		return "0"
	}
	return trim(p[0]), trim(p[1]), trim(p[2]), true
}

// holderFromLsof 는 `lsof -Fp` 출력에서 그 파일을 연 프로세스가 하나일 때의 pid 다(없거나 둘 이상이면 0). 순수 함수다.
func holderFromLsof(out string) int {
	found := 0
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "p") {
			continue
		}
		pid, err := strconv.Atoi(strings.TrimSpace(line[1:]))
		if err != nil || pid <= 0 || found != 0 && found != pid {
			return 0
		}
		found = pid
	}
	return found
}

// healthLine 은 줄 하나다(Warn 이면 doctor 가 ! 를 단다).
type healthLine struct {
	Warn bool
	Text string
}

// agentHealthLines 는 doctor · status 가 내는 줄이다: 첫 줄이 켜짐 · 꺼짐(잠금 주인은 whoHoldsAgent - install 의 준비 관문과 같은 판정),
// 나머지는 서비스의 사정. 순수 함수다.
func agentHealthLines(f agentHealthFacts) []healthLine {
	if !f.Supported {
		return []healthLine{{false, "fd agent - 이 플랫폼에서는 초인종(유닉스 소켓)을 못 울린다"}}
	}
	var out []healthLine
	kind, pid := whoHoldsAgent(f.Running, f.Run, f.RunOK, f.Holder, 0)
	switch {
	case kind == holderService:
		out = append(out, healthLine{false, "fd agent 켜짐 - 서비스 " + orDash(f.Rec.Label) + " · 판 " + orDash(f.Run.Version)})
	case kind == holderHand && f.Installed:
		out = append(out, healthLine{true, "fd agent 켜짐 - " + agentHandHolds(pid)})
	case kind == holderHand:
		out = append(out, healthLine{false, "fd agent 켜짐 - 손으로 띄움(pid " + strconv.Itoa(pid) + " · fd agent status 로 서버마다 본다)"})
	case f.Running:
		out = append(out, healthLine{false, "fd agent 켜짐(fd agent status 로 서버마다 본다)"})
	case f.Installed:
		out = append(out, healthLine{true, "fd agent 꺼짐 - 서비스 " + f.Rec.Label + " 이 깔렸는데 안 돈다(로그 " + agentLogWhere(f.Rec) + ")"})
	case f.DefOnly != "":
		out = append(out, healthLine{true, "fd agent 꺼짐 - 서비스 정의만 남았다(" + f.DefOnly + ") - fd agent install 로 다시 깔거나 fd agent uninstall 로 걷는다"})
	case f.NoCtl:
		out = append(out, healthLine{true, agentOffNoService})
	default:
		out = append(out, healthLine{true, agentOffNotInstalled})
	}
	if f.RunCheckout && !(f.Installed && f.Rec.Dev) {
		out = append(out, healthLine{true, "fd agent 가 저장소 체크아웃에서 돈다(" + f.Run.Root + ") - 설치본으로 돌리려면 fd agent install"})
	}
	if !f.Installed {
		return out
	}
	switch {
	case f.Root.Healthy:
	case f.Rec.Pinned || f.Rec.Dev: // 고정 · --dev 면 훅이 후보를 안 낸다 - 세션을 열어도 안 고쳐진다
		out = append(out, healthLine{true, "서비스가 가리키는 판이 없다(" + f.Root.Path + ") - 고정(--pin · --dev)이라 훅이 안 고친다, fd agent install 로 다시 건다"})
	default:
		out = append(out, healthLine{true, "서비스가 가리키는 판이 없다(" + f.Root.Path + ") - 세션을 하나 열면 훅이 새 판을 후보로 내고, 아니면 fd agent install"})
	}
	if f.StaleTmpl {
		out = append(out, healthLine{true, "서비스 진입 스크립트(launch)가 이 판의 틀과 다르다 - fd agent install 로 다시 깐다"})
	}
	if f.Rec.Dev {
		out = append(out, healthLine{true, "서비스가 저장소 체크아웃에서 돈다(--dev, " + f.Root.Path + ") - 판을 안 올린다"})
	}
	if f.Rec.Pinned {
		out = append(out, healthLine{false, "서비스 판이 " + orDash(f.Root.Version) + " 에 고정됐다(--pin) - 훅이 판을 안 올린다(풀기: 고정 없이 fd agent install)"})
	}
	if failedAboveRoot(f.Failed, f.Root) {
		still := "" // 「옛 판으로 돈다」는 서비스가 도는 동안만 참이다(꺼짐이면 첫 줄이 그 사정을 말한다)
		if kind == holderService {
			still = " - 옛 판으로 돈다"
		}
		out = append(out, healthLine{true, "새 판 " + orDash(f.Failed.Version) + " 이 검증에 졌다" + still + "(" + clip(f.Failed.Why, 160) +
			") · 다시 재려면 그 판의 세션에서 fd agent install"})
	}
	if f.Next.Path != "" && f.Next.Path != f.Root.Path && !f.Failed.names(f.Next.Path, f.Next.Version) {
		when := "다음에 뜰 때 잰다" // 후보는 서비스로 도는 agent 의 30초 틱이 잰다 - 꺼졌거나 손 agent 가 쥐었으면 서비스가 뜬 뒤다
		if kind == holderService {
			when = "도는 agent 가 30초 안에 잰다"
		}
		out = append(out, healthLine{false, "판 넘김 대기 - 후보 " + orDash(f.Next.Version) + "(" + when + ")"})
	}
	// 설치본이 이미 검증에 진 판이면 「새 세션을 열면 넘어간다」가 거짓이다 - 위의 검증 실패 줄이 그 사정을 말한다.
	if rv, ok := judge.ParsePluginVersion(f.Run.Version); ok && kind == holderService && !f.Rec.Pinned && !f.Rec.Dev {
		if iv, ok := judge.ParsePluginVersion(f.CacheVersion); ok && judge.ComparePluginVersion(rv, iv) < 0 && !failedVersion(f.Failed, iv) {
			out = append(out, healthLine{false, "fd agent 판 " + f.Run.Version + " < 설치본 " + f.CacheVersion + " - 새 세션을 열면 넘어간다"})
		}
	}
	return out
}

// failedAboveRoot 는 검증 실패 기록이 root 보다 높은 판인가다 - 그때만 「새 판이 졌다 · 그 판의 세션에서 install」 이 참이다. 같거나 낮은 판의
// 실패는 지난 일이고(승격이 지운다), 그 처방을 따르면 install 이 「더 높은 판을 돈다 - 내리려면 --pin」 으로 판을 내리는 길로 이끈다.
// root 판을 못 읽으면(깨짐) 안 낸다 - 「가리키는 판이 없다」 줄이 처방을 말한다. 순수 함수다.
func failedAboveRoot(r agentFailRec, root judge.AgentRootSide) bool {
	fv, ok := judge.ParsePluginVersion(r.Version)
	rv, rok := judge.ParsePluginVersion(root.Version)
	return r.V == 1 && ok && rok && judge.ComparePluginVersion(fv, rv) > 0
}

// failedVersion 은 검증 실패 기록이 판 v 를 짚는가다(판 비교 - 문자열 꼴이 달라도 같은 판이면 같다). 순수 함수다.
func failedVersion(r agentFailRec, v judge.PluginVersion) bool {
	fv, ok := judge.ParsePluginVersion(r.Version)
	return r.V == 1 && ok && judge.ComparePluginVersion(fv, v) == 0
}

// agentBannerTail 은 SessionStart 첫 줄 꼬리다 - 이 세션이 받는 곳을 적고(receiver) 그 서버 토큰이 기기 토큰(device)이고 agent 가 꺼졌을
// 때만 낸다. 순수 함수다.
func agentBannerTail(f agentHealthFacts, receiver, device bool) string {
	if !f.Supported || f.NoCtl || !receiver || !device || f.Running {
		return ""
	}
	switch {
	case f.Installed && f.Ctl == "loaded":
		return " · fd agent 다시 뜨는 중(서비스 " + f.Rec.Label + " - 안 뜨면 fd agent status)"
	case f.Installed:
		return " · fd agent 꺼짐 - 서비스는 깔렸는데 안 돈다(fd agent status)"
	case f.DefOnly != "":
		return " · fd agent 꺼짐 - 서비스 정의만 남았다(fd agent install)"
	}
	return " · fd agent 꺼짐 - 이 기기 세션에 보드 알림이 안 울린다(한 번: fd agent install)"
}

// RenderAgentSetup 은 fd setup 의 초인종 절이다(PlanSetup 밖 - codex 절과 같은 까닭: Ready 의 뜻을 가르지 않는다). 이 기기가 그 서버에 기기
// 토큰을 쥐었을 때만 낸다. 순수 함수다.
func RenderAgentSetup(f agentHealthFacts, device bool) string {
	if !f.Supported || f.NoCtl || !device {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n■ 보드 알림 초인종(fd agent) - 이 기기 세션이 받으려면(위 판정과 따로다)\n")
	lines := agentHealthLines(f)
	switch {
	case f.Running:
		b.WriteString("  ✓ " + lines[0].Text + "\n")
	case f.Installed:
		b.WriteString("  " + lines[0].Text + "\n    $ fd agent status\n")
	default:
		b.WriteString("  사용자 서비스가 안 깔렸다 - 보드 알림이 이 기기 세션에 안 울린다.\n    $ fd agent install\n")
		b.WriteString("    왜: 로그인 · 재부팅 뒤에도 fd agent 가 저절로 뜨고, 플러그인 판이 오르면 새 판으로 넘어간다\n")
	}
	for _, l := range lines[1:] {
		if l.Warn {
			b.WriteString("  ! " + l.Text + "\n")
		}
	}
	return b.String()
}

// osUserName 은 기본 라벨의 사용자 이름이다(launchd 라벨 무리 com.<사용자>.flightdeck-* - 0.104 에서 걷은 로컬 보드의 설치 스크립트가 쓰던
// id -un 과 같은 값이라, README 가 치우라는 옛 보드 에이전트 com.<사용자>.flightdeck-board 와 같은 무리다).
func osUserName() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	return ""
}
