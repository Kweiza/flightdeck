package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/shellq"
)

// fd agent 서비스 - 사용자 서비스(macOS launchd · Linux systemd --user)로 fd agent 를 띄우고, 플러그인 판이 올라도 사람 손 없이 새 판으로
// 넘어가게 하는 자리 · 파일 · 렌더의 한 벌이다(install · uninstall 은 agent_service_install.go, 관리자 부르기는 agent_service_ctl.go).
//
//	~/.local/state/flightdeck/agent-service[-<상태 실경로 sha256 앞 8 hex>]/   (0700)
//	    launch        진입 스크립트(install 만 쓴다, 0600 - 실행 비트 없이 정의가 `/bin/sh <자리>/launch` 로 부른다, 판과 무관하게 늘 같다)
//	    root          검증된 플러그인 루트 한 줄(launch 가 탄다) - install · 승격(agent 의 판 넘김 · launch 의 next 승격)만 쓴다
//	    next          후보 플러그인 루트 한 줄 - SessionStart 훅만 쓴다(검증 전 값, launch 는 root 가 깨졌을 때만 재고 탄다)
//	    next.failed   검증에 진 후보 {v, root, version, at, why} - 같은 (루트, 판)은 다시 안 잰다
//	    service.json  깔림 기록 {v, os, label, unit, log, dev, pinned, installed_at}
//	    .lock         위 파일들의 읽고-고쳐-쓰기 잠금(훅 · install · uninstall · 승격이 같이 쓴다)
//
// ★ 자리가 상태 폴더(~/.flightdeck) 밖인 까닭: 그 폴더는 compose 가 서버 · migrate 컨테이너에 쓰기로 문다(같은 uid). 호스트가 exec 할 것을
//   정하는 파일(launch · root)을 거기 두면 네트워크에 열린 컨테이너가 로그인마다 호스트가 돌릴 것을 고른다 - bin/fd 가 바이너리를
//   ~/.cache 에 두는 것과 같은 축이다. 같은 까닭으로 FD_STATE_DIR 가 ~/.flightdeck · ~/.flightdeck-ledger 아래면 install 이 거절한다
//   (bin/fd 가 바이너리를 $FD_STATE_DIR/bin 에 짓는다).

const (
	svcBaseName  = "agent-service"
	svcLaunch    = "launch"
	svcRoot      = "root"
	svcNext      = "next"
	svcFailed    = "next.failed"
	svcRecord    = "service.json"
	svcRecordV   = 1
	svcFileMax   = 64 << 10
	svcLockWait  = 10 * time.Second       // install · uninstall · 승격이 서비스 잠금을 기다리는 상한
	svcHookWait  = 200 * time.Millisecond // 훅이 기다리는 상한(넘으면 이번 훅은 후보를 안 낸다 - 다음 훅)
	launchHeadV1 = "# flightdeck agent launch v1"
	launchSleepS = 60 // launch 가 띄울 판이 없을 때 쉬는 초(곧 죽는 판을 분당 한 번으로 묶는다)
	exitMoved    = 75 // 서비스 모드 agent 가 판 넘김 · 실행 파일 바뀜으로 끝날 때의 종료 코드(관리자는 코드와 무관하게 다시 띄운다)
	selfcheckOK  = "fd agent selfcheck ok "
	agentLogMax  = 8 << 20
	agentRunFile = "run" // 서버 상태 <서버>.json 과 이름이 안 겹치게 확장자 없이(id · salt · lock 과 같은 무리) - 서버 이름 run 은 쓸 수 있다
)

// ── 자리 ──

// agentServiceDir 은 서비스 자리다. FD_STATE_DIR 가 있으면 상태 실경로의 해시를 끝에 단다(상태 폴더 하나에 서비스 하나 - 라벨도 같은 끝).
func agentServiceDir(get func(string) (string, bool), home string) (dir, suffix string, err error) {
	if !filepath.IsAbs(home) {
		return "", "", errors.New("HOME 이 절대경로가 아니다 - 서비스 자리를 못 정한다")
	}
	name := svcBaseName
	if v, ok := get("FD_STATE_DIR"); ok && strings.TrimSpace(v) != "" {
		root := agentRoot(get, home)
		if !filepath.IsAbs(root) {
			return "", "", fmt.Errorf("FD_STATE_DIR 가 절대경로가 아니다(%s)", clip(root, 200))
		}
		sum := sha256.Sum256([]byte(realLoose(root)))
		suffix = hex.EncodeToString(sum[:])[:8]
		name += "-" + suffix
	}
	return filepath.Join(home, ".local", "state", "flightdeck", name), suffix, nil
}

// realLoose 는 p 의 실경로다. 끝 마디가 아직 없으면 있는 가장 가까운 조상까지 풀고 나머지를 잇는다(만들기 전의 상태 폴더도 같은 값).
func realLoose(p string) string {
	if !filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	rest := ""
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return filepath.Clean(p)
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// agentStateRefusal 은 이 상태 폴더로 서비스를 걸면 안 되는 까닭이다(없으면 nil). FD_STATE_DIR 가 있을 때만 잰다 - 그때 bin/fd 가
// 바이너리를 $FD_STATE_DIR/bin 에 짓는다.
func agentStateRefusal(get func(string) (string, bool), home string) error {
	v, ok := get("FD_STATE_DIR")
	if !ok || strings.TrimSpace(v) == "" {
		return nil
	}
	root := agentRoot(get, home)
	if !filepath.IsAbs(root) {
		return fmt.Errorf("FD_STATE_DIR 가 절대경로가 아니다(%s)", clip(root, 200))
	}
	real := realLoose(root)
	for _, base := range []string{".flightdeck", ".flightdeck-ledger"} {
		refuse := fmt.Errorf("FD_STATE_DIR(%s)가 ~/%s 아래다 - 그 자리는 서버 컨테이너가 쓰기로 물어, 서비스가 exec 할 바이너리를 거기 짓지 않는다", clip(root, 200), base)
		for _, b := range []string{filepath.Join(home, base), realLoose(filepath.Join(home, base))} {
			if real == b || strings.HasPrefix(real, b+string(filepath.Separator)) {
				return refuse
			}
		}
		// ★ 철자가 달라도 같은 폴더면 거절한다 - 대소문자를 가리지 않는 파일시스템(macOS APFS 기본)에서 ~/.FlightDeck 은 ~/.flightdeck 인데
		// 실경로 풀기는 대소문자를 바로잡지 않아 위의 글자 비교를 지난다. 있는 조상마다 같은 파일(장치 · inode)인지 잰다.
		if bi, err := os.Stat(filepath.Join(home, base)); err == nil {
			for p := real; ; p = filepath.Dir(p) {
				if pi, err := os.Stat(p); err == nil && os.SameFile(pi, bi) {
					return refuse
				}
				if filepath.Dir(p) == p {
					break
				}
			}
		}
	}
	return nil
}

// ── 라벨 · 정의 자리 ──

var svcLabelShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// defaultAgentLabel 은 기본 라벨이다: launchd 는 com.<사용자>.flightdeck-agent(걷은 옛 보드의 com.<사용자>.flightdeck-board 와 한 무리였다), systemd 는
// flightdeck-agent. 상태 해시가 있으면 끝에 -<해시>. 사용자 이름의 꼴 밖 글자는 - 로 접는다.
func defaultAgentLabel(goos, user, suffix string) string {
	l := "flightdeck-agent"
	if goos == "darwin" {
		var b strings.Builder
		for _, r := range user {
			if r < 0x80 && (r == '-' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
				b.WriteRune(r)
			} else {
				b.WriteByte('-')
			}
		}
		u := strings.Trim(b.String(), "-")
		if u == "" {
			u = "user"
		}
		l = "com." + clip(u, 40) + ".flightdeck-agent"
	}
	if suffix != "" {
		l += "-" + suffix
	}
	return l
}

// agentUnitPaths 는 label 의 정의 파일 · 로그 자리다(systemd 는 journald 라 로그 자리가 없다).
func agentUnitPaths(goos string, get func(string) (string, bool), home, label string) (unit, log string) {
	if goos == "darwin" {
		return filepath.Join(home, "Library", "LaunchAgents", label+".plist"), filepath.Join(home, "Library", "Logs", label+".log")
	}
	cfg := filepath.Join(home, ".config")
	if v, ok := get("XDG_CONFIG_HOME"); ok && filepath.IsAbs(strings.TrimSpace(v)) {
		cfg = filepath.Clean(strings.TrimSpace(v))
	}
	return filepath.Join(cfg, "systemd", "user", label+".service"), ""
}

// agentLogWhere 는 사람에게 짚는 로그 자리다.
func agentLogWhere(rec agentServiceRecord) string {
	if rec.Log != "" {
		return rec.Log
	}
	return "journalctl --user -u " + rec.Label
}

// ── 환경 ──

type envKV struct{ K, V string }

// agentEnvAllow 는 서비스 환경에 옮겨 싣는 변수다(그 밖은 안 싣는다). FD_TOKEN · 프록시 변수(자격증명을 품을 수 있다) · CLAUDE_PLUGIN_* 는
// 일부러 없다 - 토큰은 설정 폴더의 토큰 파일에서 읽고, 플러그인 루트는 root 파일이 정한다.
var agentEnvAllow = []string{"FD_STATE_DIR", "FD_ADDR", "FD_TLS", "FD_TLS_CERT", InsecureHTTPEnv, "FD_LOG", lang.EnvKey, "SSL_CERT_FILE", "SSL_CERT_DIR"}

// agentServicePath 는 서비스의 PATH 다. go 는 맨 뒤(bin/fd 가 바이너리가 없을 때만 짓는다 - 그 디렉토리가 sh · find · mv 를 먼저 잡지 않게),
// 링크는 안 푼다(패키지 관리자의 판 경로는 갱신 때 사라진다).
func agentServicePath(goDir string) string {
	p := "/usr/bin:/bin:/usr/sbin:/sbin"
	if goDir != "" && !strings.Contains(":"+p+":", ":"+goDir+":") {
		p += ":" + goDir
	}
	return p
}

// agentServiceEnv 는 서비스 환경이다. HOME 은 늘 싣는다 - 관리자가 주는 HOME 을 믿지 않는다(다른 HOME 으로 깐 서비스가 실제 홈을 집지 않게).
func agentServiceEnv(get func(string) (string, bool), home, goDir string) []envKV {
	env := []envKV{{"HOME", home}, {"PATH", agentServicePath(goDir)}}
	for _, k := range agentEnvAllow {
		if v, ok := get(k); ok && strings.TrimSpace(v) != "" {
			env = append(env, envKV{k, v})
		}
	}
	return env
}

// plainValue 는 정의 파일 · 진입 스크립트 · 서비스 파일에 끼울 수 있는 값인가다(shellq.Plain - 올바른 UTF-8 · 제어 문자 없음).
func plainValue(v string) bool { return shellq.Plain(v) }

// ── 렌더(순수) ──

// agentUnitSpec 은 정의 파일 하나의 재료다.
type agentUnitSpec struct {
	Label string
	Dir   string // 서비스 자리(launch 가 여기 있다 · 작업 디렉토리)
	Log   string // launchd 의 stdout · stderr 자리
	Env   []envKV
}

func (s agentUnitSpec) check() error {
	if !svcLabelShape.MatchString(s.Label) {
		return fmt.Errorf("라벨 꼴이 틀렸다(%q) - 영문 · 숫자로 시작하고 영문 · 숫자 · . _ - 만 100 자까지", clip(s.Label, 120))
	}
	if !filepath.IsAbs(s.Dir) || !plainValue(s.Dir) {
		return fmt.Errorf("서비스 자리가 절대경로가 아니거나 제어 문자를 품었다(%q)", clip(s.Dir, 200))
	}
	if s.Log != "" && (!filepath.IsAbs(s.Log) || !plainValue(s.Log)) {
		return fmt.Errorf("로그 자리가 절대경로가 아니거나 제어 문자를 품었다(%q)", clip(s.Log, 200))
	}
	for _, kv := range s.Env {
		if kv.K == "" || !plainValue(kv.K) || !plainValue(kv.V) || strings.ContainsAny(kv.K, "= ") {
			return fmt.Errorf("환경 값 %s 가 제어 문자를 품었다 - 정의 파일에 못 싣는다", clip(kv.K, 40))
		}
	}
	return nil
}

func xmlText(s string) string {
	var b strings.Builder
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// renderLaunchd 는 launchd 정의(plist)다. KeepAlive 참 · ThrottleInterval 30(곧 죽는 잡은 30초에 한 번, 오래 돈 잡은 곧 다시) ·
// ProcessType Standard(Background 는 초인종을 늦춘다) · Umask 077.
func renderLaunchd(s agentUnitSpec) ([]byte, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	if s.Log == "" {
		return nil, errors.New("launchd 정의에는 로그 자리가 있어야 한다")
	}
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	w("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	w("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	w("<plist version=\"1.0\">\n<dict>\n")
	w("\t<key>Label</key>\n\t<string>%s</string>\n", xmlText(s.Label))
	w("\t<key>ProgramArguments</key>\n\t<array>\n%s\t</array>\n", launchdProgram(filepath.Join(s.Dir, svcLaunch)))
	w("\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	for _, kv := range s.Env {
		w("\t\t<key>%s</key>\n\t\t<string>%s</string>\n", xmlText(kv.K), xmlText(kv.V))
	}
	w("\t</dict>\n")
	w("\t<key>RunAtLoad</key>\n\t<true/>\n\t<key>KeepAlive</key>\n\t<true/>\n")
	w("\t<key>ThrottleInterval</key>\n\t<integer>30</integer>\n\t<key>ExitTimeOut</key>\n\t<integer>30</integer>\n")
	w("\t<key>ProcessType</key>\n\t<string>Standard</string>\n\t<key>Umask</key>\n\t<integer>63</integer>\n")
	w("\t<key>WorkingDirectory</key>\n\t<string>%s</string>\n", xmlText(s.Dir))
	w("\t<key>StandardOutPath</key>\n\t<string>%s</string>\n\t<key>StandardErrorPath</key>\n\t<string>%s</string>\n", xmlText(s.Log), xmlText(s.Log))
	w("</dict>\n</plist>\n")
	return []byte(b.String()), nil
}

// systemdQuote 는 systemd 의 큰따옴표 낱말이다: \ · " 는 \ 로, % 는 %% 로(지정자), dollar 가 참이면 $ 는 $$ 로(ExecStart 의 변수 풀기 -
// Environment= 는 변수를 안 푼다).
func systemdQuote(v string, dollar bool) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`)
	v = r.Replace(v)
	if dollar {
		v = strings.ReplaceAll(v, "$", "$$")
	}
	return `"` + v + `"`
}

// renderSystemd 는 systemd --user 정의다. 포기하지 않는다: StartLimitIntervalSec=0 · Restart=always · RestartSec=30(launchd
// ThrottleInterval 과 같은 값) · SuccessExitStatus=75(판 넘김을 실패로 안 적는다). 곧 죽는 판은 launch 앞 selfcheck 가 60초에 한 번으로 묶는다.
func renderSystemd(s agentUnitSpec) ([]byte, error) {
	if err := s.check(); err != nil {
		return nil, err
	}
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=flightdeck agent (board notification doorbell)\nStartLimitIntervalSec=0\n\n[Service]\nType=simple\n")
	b.WriteString(systemdExec(filepath.Join(s.Dir, svcLaunch)))
	fmt.Fprintf(&b, "WorkingDirectory=%s\n", strings.ReplaceAll(s.Dir, "%", "%%"))
	for _, kv := range s.Env {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(kv.K+"="+kv.V, false))
	}
	b.WriteString("Restart=always\nRestartSec=30\nSuccessExitStatus=75\nTimeoutStopSec=30\nUMask=0077\n\n[Install]\nWantedBy=default.target\n")
	return []byte(b.String()), nil
}

// launchdProgram · systemdExec 는 정의 파일에서 launch 를 부르는 줄이다 - 렌더와 「우리가 쓴 정의인가」(unitCallsLaunch)가 이 한 벌을 쓴다.
func launchdProgram(launch string) string {
	return "\t\t<string>/bin/sh</string>\n\t\t<string>" + xmlText(launch) + "</string>\n"
}

func systemdExec(launch string) string {
	return "ExecStart=/bin/sh " + systemdQuote(launch, true) + "\n"
}

// unitCallsLaunch 는 정의 파일 b 가 이 서비스 자리의 launch 를 부르는가다(우리가 쓴 표지) - install · uninstall 이 남의 정의(다른 앱 ·
// 라벨 오타 · 손으로 건 옛 서비스)를 덮거나 지우지 않게 쓰기 전에 잰다. 순수 함수다.
func unitCallsLaunch(goos string, b []byte, launch string) bool {
	if goos == "darwin" {
		return bytes.Contains(b, []byte("<array>\n"+launchdProgram(launch)+"\t</array>\n"))
	}
	return bytes.Contains(b, []byte("\n"+systemdExec(launch)))
}

// readFileCapped 는 path 를 심볼릭을 안 따라가고 열어 정규 파일일 때만 max 바이트까지 읽는다(정의 파일 · /proc/locks - 주인 · 권한은 안 본다).
func readFileCapped(path string, max int64) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|agentOpenFlags, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 가 정규 파일이 아니다", clip(path, 200))
	}
	return io.ReadAll(io.LimitReader(f, max))
}

// renderLaunch 는 진입 스크립트(v1)다. root 의 판을 그 판의 selfcheck 로 재고(빌드 실패로 bin/fd 가 0 · 무출력을 내도 첫 줄 계약으로 진다)
// 통과면 exec 한다. root 가 깨졌거나 지면 next 를 같은 selfcheck 로 재고 통과면 승격을 맡겨(--promote) exec 한다. 둘 다 지면 한 줄 남기고
// sleepS 초 쉰 뒤 1 - 관리자가 다시 부른다. 외부 명령은 date · sleep 둘(PATH 는 정의가 /usr/bin:/bin 을 준다).
// ★ 통과 기준은 Go 쪽 검증(runRootSelfcheck)과 같다: 종료 0 ∧ **stdout** 첫 줄이 계약 머리. stderr 는 판정에 안 섞고 서비스 로그로 흘린다 -
// 섞으면 경고 한 줄을 stderr 로 내는 판을 Go 는 올리고 launch 는 매번 거절해 영구 고리에 빠진다.
func renderLaunch(dir string, sleepS int) ([]byte, error) {
	if !filepath.IsAbs(dir) || !plainValue(dir) {
		return nil, fmt.Errorf("서비스 자리가 절대경로가 아니거나 제어 문자를 품었다(%q)", clip(dir, 200))
	}
	s := launchHeadV1 + ` - fd agent install 이 쓴다. 손으로 고치지 않는다(다시 깔면 덮는다).
d=` + shellq.Quote(dir) + `
unset CLAUDE_PLUGIN_ROOT CLAUDE_PLUGIN_DATA FD_PLUGIN_ROOT
nl='
'
say() { echo "$(date -u +%Y-%m-%dT%H:%M:%SZ) flightdeck agent launch: $1" >&2; }
pick() {
  r=
  IFS= read -r r < "$d/$1" 2>/dev/null
  case "$r" in /*) ;; *) return 1 ;; esac
  if [ ! -x "$r/bin/fd" ]; then say "$1 판에 실행 파일이 없다($r)"; return 1; fi
  if out=$("$r/bin/fd" agent selfcheck); then
    case "$out" in "` + selfcheckOK + `"*) return 0 ;; esac
  fi
  say "$1 판이 selfcheck 에 졌다($r): ${out%%"$nl"*}"
  return 1
}
if pick root; then exec "$r/bin/fd" agent run --service; fi
if pick next; then exec "$r/bin/fd" agent run --service --promote; fi
say "띄울 판이 없다 - ` + strconv.Itoa(sleepS) + `초 뒤 다시(fd agent status)"
sleep ` + strconv.Itoa(sleepS) + `
exit 1
`
	return []byte("#!/bin/sh\n" + s), nil
}

// ── 파일 ──

// agentServiceRecord 는 service.json(깔림 기록)이다.
type agentServiceRecord struct {
	V           int    `json:"v"`
	OS          string `json:"os"`
	Label       string `json:"label"`
	Unit        string `json:"unit"`
	Log         string `json:"log,omitempty"`
	Dev         bool   `json:"dev,omitempty"`
	Pinned      bool   `json:"pinned,omitempty"`
	InstalledAt string `json:"installed_at"`
}

// agentFailRec 은 next.failed 다.
type agentFailRec struct {
	V       int    `json:"v"`
	Root    string `json:"root"`
	Version string `json:"version"`
	At      string `json:"at"`
	Why     string `json:"why"`
}

// names 는 이 기록이 그 (루트, 판)인가다.
func (f agentFailRec) names(root, version string) bool {
	return f.Root != "" && f.Root == root && f.Version == version
}

// agentRunInfo 는 <상태>/agent/run - 잠금을 쥔 agent 가 띄울 때 쓰는 **표시 전용** 기록이다. 이 pid 로 신호를 보내거나 exec 를 정하지
// 않는다(그 폴더는 컨테이너가 쓰기로 문다). install 의 준비 관문은 관리자 pid 와 이 pid 를 맞댄다.
type agentRunInfo struct {
	V         int    `json:"v"`
	PID       int    `json:"pid"`
	Root      string `json:"root,omitempty"`
	Version   string `json:"version,omitempty"`
	Build     string `json:"build,omitempty"`
	Service   bool   `json:"service"`
	StartedAt string `json:"started_at"`
}

// readLine 은 d 안의 name 의 첫 줄이다(끝 개행 없어도 된다). 절대경로 · 제어 문자 없음이 아니면 오류.
func (d *privDir) readLine(name string) (string, error) {
	b, err := d.read(name, svcFileMax)
	if err != nil {
		return "", err
	}
	v := strings.TrimSuffix(string(b), "\n")
	if !filepath.IsAbs(v) || !plainValue(v) {
		return "", fmt.Errorf("%s 의 꼴이 틀렸다(절대경로 한 줄이 아니다)", name)
	}
	return v, nil
}

func (d *privDir) readJSON(name string, v any) error {
	b, err := d.read(name, svcFileMax)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// readRecord 는 service.json 이다. 모르는 판(v)은 읽힌 것으로 안 본다(손대지 않는다).
func readRecord(d *privDir) (agentServiceRecord, error) {
	var rec agentServiceRecord
	if err := d.readJSON(svcRecord, &rec); err != nil {
		return rec, err
	}
	if rec.V != svcRecordV || !svcLabelShape.MatchString(rec.Label) || !filepath.IsAbs(rec.Unit) {
		return agentServiceRecord{}, fmt.Errorf("service.json 의 꼴을 모른다(v=%d)", rec.V)
	}
	return rec, nil
}

func readFailRec(d *privDir) agentFailRec {
	var f agentFailRec
	if d.readJSON(svcFailed, &f) != nil || f.V != 1 {
		return agentFailRec{}
	}
	return f
}

// writeIfChanged 는 바이트가 다를 때만 원자 쓰기한다. 썼으면 참.
func (d *privDir) writeIfChanged(name string, data []byte) (bool, error) {
	if old, err := d.read(name, svcFileMax); err == nil && string(old) == string(data) {
		return false, nil
	}
	return true, d.writeAtomic(name, data)
}

// openServiceDir 은 서비스 자리를 연다. 없으면 만들지 않고 os.ErrNotExist 다(안 깐 기기에 훅 · doctor 가 흔적을 남기지 않게).
func openServiceDir(dir string) (*privDir, error) {
	if _, err := os.Lstat(dir); err != nil {
		return nil, err
	}
	return openPrivDir(dir)
}

// ── 플러그인 루트 관측 ──

// pluginVersionAt 은 root 의 .claude-plugin/plugin.json 판(꼴이 맞을 때만)이다.
func pluginVersionAt(root string) string {
	f, err := os.Open(filepath.Join(root, ".claude-plugin", "plugin.json"))
	if err != nil {
		return ""
	}
	defer f.Close()
	var m struct {
		Version string `json:"version"`
	}
	if json.NewDecoder(io.LimitReader(f, 64<<10)).Decode(&m) != nil {
		return ""
	}
	if _, ok := judge.ParsePluginVersion(m.Version); !ok {
		return ""
	}
	return m.Version
}

// isCheckout 은 root 가 저장소 체크아웃인가다: root 에서 위로 HOME 바로 아래까지(HOME 밖이면 / 까지) 어느 디렉토리든 .git(파일 · 폴더)이
// 있으면 참. 플러그인 캐시(…/plugins/cache)에 닿으면 멈춘다 - 캐시 위 폴더(설정 폴더를 git 으로 두는 기기)는 캐시 판을 체크아웃으로 만들지 않는다.
func isCheckout(root, home string) bool {
	for p := filepath.Clean(root); ; {
		if p == home {
			return false
		}
		if _, err := os.Lstat(filepath.Join(p, ".git")); err == nil {
			return true
		}
		if filepath.Base(p) == "cache" && filepath.Base(filepath.Dir(p)) == "plugins" {
			return false
		}
		parent := filepath.Dir(p)
		if parent == p {
			return false
		}
		p = parent
	}
}

// observeRoot 는 플러그인 루트 하나의 관측이다(path 가 비면 빈 관측).
func observeRoot(path, home string) judge.AgentRootSide {
	if path == "" {
		return judge.AgentRootSide{}
	}
	s := judge.AgentRootSide{Path: path, Version: pluginVersionAt(path)}
	fi, err := os.Stat(path)
	exe, eerr := os.Stat(filepath.Join(path, "bin", "fd"))
	s.Healthy = err == nil && fi.IsDir() && eerr == nil && exe.Mode().IsRegular() && exe.Mode().Perm()&0o111 != 0 && s.Version != ""
	if err == nil {
		s.Checkout = isCheckout(path, home)
		_, oerr := os.Lstat(filepath.Join(path, ".orphaned_at"))
		s.Orphaned = oerr == nil
	}
	return s
}

// myPluginRoot 는 이 프로세스의 플러그인 루트(bin/fd 가 내보낸 FD_PLUGIN_ROOT)의 실경로다. 없으면 빈 글.
func myPluginRoot(get func(string) (string, bool)) string {
	v, ok := get("FD_PLUGIN_ROOT")
	v = strings.TrimSpace(v)
	if !ok || !filepath.IsAbs(v) || !plainValue(v) {
		return ""
	}
	return realLoose(filepath.Clean(v))
}

// installedPluginVersion 은 플러그인 캐시에서 고른 설치본 판이다(fd-hook 과 같은 규칙 - judge.PickPluginVersion). 못 고르면 빈 글.
func installedPluginVersion(home string) string {
	paths, _ := filepath.Glob(filepath.Join(home, ".claude", "plugins", "cache", "*", "flightdeck", "*"))
	cands := make([]judge.PluginCand, 0, len(paths))
	for _, p := range paths {
		c := judge.PluginCand{Path: p, Dir: filepath.Base(p)}
		if fi, err := os.Stat(filepath.Join(p, "bin", "fd")); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			c.Runnable = true
		}
		if _, err := os.Lstat(filepath.Join(p, ".orphaned_at")); err == nil {
			c.Orphaned = true
		}
		cands = append(cands, c)
	}
	if i := judge.PickPluginVersion(cands); i >= 0 {
		return cands[i].Dir
	}
	return ""
}
