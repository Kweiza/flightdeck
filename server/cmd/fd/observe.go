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
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/observe"
)

// `fd observe` - 기기 관측의 사람 표면(설계 「fd observe CLI」). 관측 함수는 observe.Observer.Once 하나다: 이 파일 · 훅 자식 · 요청 전
// 동기 관측(observe_seam.go)이 모두 observeWith 를 거쳐 그것만 부른다.
//
//	fd observe                 이 저장소 한 번(trigger cmd:observe)
//	fd observe --all           묶기(repos[]) 전부 + 지금 저장소, origin 마다 고루틴 하나
//	fd observe --dry-run       채집 · 검사까지(순번 · 상태 · 송신 없음)
//	fd observe --json          결과를 JSON 한 줄로
//	fd observe --status        로컬 파일만 읽는다(git · 네트워크 0)                       ┐
//	fd observe --tally [--days N] [--json]   기기 관측 장부 요약 · D1~D5 판정(읽기만)    │
//	fd observe --on | --off    자동 관측 켜기 · 끄기(켜기 파일 - 기본 꺼짐)                ├ 일반 초기화(newApp) 전에 분기한다
//	fd observe --background --trigger hook:<x> --common-dir <p>   훅 자식(숨김)            ┘
//
// 사람이 부르는 fd observe(한 번 · --all · --dry-run)는 켜기 스위치와 무관하게 돈다 - 스위치는 자동 관측(훅 자식 · 요청 전 동기 관측)만
// 켜고 끈다. 그래서 켜기 전에 한 저장소를 손으로 올려 확인할 수 있다.
//
// 종료: 0 = 올림(accepted · unchanged) · 마른 실행, 1 = 시도했으나 못 올림(stale 포함), 2 = 사용법, 3 = 시도 안 함(건너뜀). --all 은 1 > 3 > 0.

const (
	obsCLIBudget     = 30 * time.Second // 사람 명령 한 번의 기한
	obsCLILockWait   = 5 * time.Second
	obsChildDeadline = 15 * time.Second // 훅 자식: 프로세스 시작부터 끝까지 한 기한
	obsChildGrace    = 2 * time.Second  // 그 기한을 넘기면 스스로 끝낸다(기한을 안 듣는 대기가 있어도)
	obsChildLogName  = "child.log"
	obsChildLogMax   = 256 << 10 // 훅 자식 로그의 크기 상한 - 넘으면 .1 로 밀고 새로 쓴다(둘을 넘게 남기지 않는다)
)

// obsRoot 는 관측 로컬 파일의 뿌리다(설정 파일 옆의 obs - FD_STATE_DIR 이 있으면 그 아래). 자리 계산은 ConfigPath 한 곳을 따른다.
func obsRoot(get func(string) (string, bool), home string) string {
	p, _ := ConfigPath(get, home)
	return filepath.Join(filepath.Dir(p), "obs")
}

// envGetter 는 주입 환경을 observe 의 getenv 꼴로 낸다.
func envGetter(get func(string) (string, bool)) func(string) string {
	return func(k string) string { v, _ := get(k); return v }
}

// obsEnvOverride 는 이 실행에 요청 주소 · 토큰의 환경 덮어쓰기가 있는가다. 관측은 덮어쓰기를 따라가지 않는다(건너뛴다).
func obsEnvOverride(get func(string) (string, bool)) bool {
	for _, k := range []string{"FD_URL", "FD_TOKEN"} {
		if v, ok := get(k); ok && strings.TrimSpace(v) != "" {
			return true
		}
	}
	return false
}

// obsPlan 은 저장소 하나의 관측 재료다 - 파일 · 환경에서만 읽었다(git · 네트워크 0). Dest 는 대상 판정이 통과할 때만 쓴다.
type obsPlan struct {
	Root string
	In   observe.TargetInput
	Dest obsDest
	// Home · Repo 는 이 재료를 읽은 입력이다 - 송신 경계의 재판정(onceObs)이 같은 입력으로 지금 파일을 다시 읽는다.
	Home, Repo string
}

// loadObsPlan 은 저장소(git 공통 디렉토리 commonDir)의 관측 재료를 읽는다. 자동 계기(kind.Auto)면 켜기 스위치를 맨 앞에서 보고, 꺼졌거나
// 환경 덮어쓰기면 그 밖은 읽지 않는다. 서버는 일반 요청과 같은 고르기(SelectServer)이고, 목적지는 그 항목 주소의 origin + 기준
// 경로(AttachDest), 자격은 그 항목이 그 주소의 origin 에서 받은 저장 토큰(TokenFor) 가운데 **기기 토큰 꼴**인 것뿐이다(옛 공용 토큰은
// 서버가 관측에 403 이다 - 그것으로 자식 · git · healthz 를 쓰지 않는다). 단서는 이 저장소의 것과 같은 프로젝트를 주장하는 것만 읽는다.
func loadObsPlan(get func(string) (string, bool), home, commonDir string, now time.Time, kind observe.Kind) obsPlan {
	p := obsPlan{Root: obsRoot(get, home), Home: home, Repo: commonDir}
	p.In = observe.TargetInput{Off: kind.Auto() && !observe.AutoOn(p.Root, envGetter(get)), EnvOverride: obsEnvOverride(get), Now: now}
	if p.In.Off || p.In.EnvOverride {
		return p
	}
	if strings.TrimSpace(commonDir) != "" {
		if real, err := filepath.EvalSymlinks(commonDir); err == nil {
			p.In.CommonDir, p.In.DirID = real, observe.DirIdentity(real)
		}
	}
	path, _ := ConfigPath(get, home)
	cfg, _, _ := LoadConfig(path)
	key := commonDir
	r := cfg.Repo(commonDir)
	if r < 0 && p.In.CommonDir != "" {
		if r = cfg.Repo(p.In.CommonDir); r >= 0 {
			key = p.In.CommonDir
		}
	}
	if r >= 0 {
		b := cfg.Repos[r]
		p.In.Binding = &observe.Binding{Server: b.Server, Project: b.Project, Fingerprint: slices.Clone(b.Fingerprint)}
	}
	sel, _, _ := cfg.SelectServer(key, "") // 관측은 프로젝트에 매이지 않는다 - 그 저장소의 표지는 키와 무관하게 막는다(MarkBlocks)
	if sel < 0 {
		return p
	}
	e := cfg.Servers[sel]
	u := serverURL(e)
	_, ok := OriginOf(u)
	dest, dok := AttachDest(u)
	if !ok || !dok {
		return p
	}
	p.In.Server = &observe.ServerEntry{Name: e.Name, Dest: dest}
	deviceLogin := false
	if tf, found, _, _ := cfg.TokenFor(path, e.Name, u); found && tf.DeviceLogin() {
		p.In.Token, deviceLogin = tf.Token, true
	}
	p.In.Hints = observe.LoadTargetHints(p.Root, dest, p.In.CommonDir)
	pc, _ := cfg.PlaintextConsentAt(u)
	p.Dest = obsDest{Server: e.Name, URL: strings.TrimRight(strings.TrimSpace(u), "/"), Token: p.In.Token, DeviceLogin: deviceLogin, Consent: pc.URL, CfgPath: path}
	return p
}

// deviceGit 은 관측의 git 이다 - 대상의 주 저장소를 기기 관측용 제한 실행 정책으로 읽고, 로그는 이 실행의 로거로 낸다.
func deviceGit(log *slog.Logger) func(observe.Target) observe.Git {
	return func(t observe.Target) observe.Git {
		return gitreader.New(t.MainPath, gitreader.WithDevicePolicy(), gitreader.WithLogger(log))
	}
}

// observeWith 는 관측 한 번의 유일한 입구다: 대상 판정(순수) → 송신 어댑터(설정의 목적지) → Once. 판정이 막으면 git · 네트워크 0 이다.
func observeWith(ctx context.Context, p obsPlan, get func(string) (string, bool), trigger string, opt observe.Options,
	log *slog.Logger, how obsHow) (observe.Target, observe.Result) {
	t, skip, claimed := observe.JudgeTarget(p.In)
	if skip != "" {
		return t, observe.Result{Outcome: observe.ResSkipped, Skip: skip, Claimed: claimed}
	}
	return t, onceObs(ctx, p, t, get, trigger, opt, log, how)
}

// obsHow 는 onceObs 를 부르는 갈래의 차이다(영값이면 실제 시계 · 더 잴 것 없음).
type obsHow struct {
	clk   observe.Clock                     // nil 이면 실제 시계(fd agent 는 노브 시계)
	guard func(observe.Target) observe.Skip // 송신 경계의 대상 재판정을 지난 뒤 더 잴 것(훅 자식: 이 상태 폴더 agent 의 맥박)
	onGit func()                            // 시험의 끼움 자리: 채집이 git 을 짓는 순간(운영은 nil)
}

// onceObs 는 판정을 지난 대상 t 를 p 의 목적지로 한 번 관측한다(Observer.Once). 관측이 연 keep-alive 연결은 끝나면 닫는다(fd mcp 처럼
// 오래 사는 프로세스에 관측마다 연결이 남지 않게).
//
// 송신 경계(healthz 직전 · PUT 직전)마다 같은 입력(p.Home · p.Repo)으로 지금 파일을 다시 읽어 대상을 다시 짓고(obsStill), 서버 이름 ·
// 목적지(기준 경로까지 - 송신 주소에서 짓는다) · 자격 지문 · 프로젝트 · 디렉토리 정체가 시작 때와 하나라도 다르면 보내지 않는다. 사람 fd observe · 훅 자식 · 요청 전
// 관측 · fd agent 가 모두 이 한 벌을 지난다.
func onceObs(ctx context.Context, p obsPlan, t observe.Target, get func(string) (string, bool), trigger string, opt observe.Options,
	log *slog.Logger, how obsHow) observe.Result {
	snd := newObsSender(p.Dest, log)
	defer snd.close()
	git := deviceGit(log)
	if how.onGit != nil {
		git = func(t observe.Target) observe.Git { how.onGit(); return deviceGit(log)(t) }
	}
	opt.Recheck = func() observe.Skip { return obsStill(p, t, get, opt.Kind, how) }
	ob := &observe.Observer{Root: p.Root, Clock: how.clk, Git: git, Sender: snd, Getenv: envGetter(get), Log: log}
	return ob.Once(ctx, t, trigger, opt)
}

// obsStill 은 송신 경계의 재판정이다: p 를 읽은 입력으로 지금 파일을 다시 읽어 대상을 짓고 시작 때의 대상 t 와 맞댄다(빈 글이면 보내도 된다).
func obsStill(p obsPlan, t observe.Target, get func(string) (string, bool), kind observe.Kind, how obsHow) observe.Skip {
	now := time.Now()
	if how.clk != nil {
		now = how.clk.Now().Wall
	}
	p2 := loadObsPlan(get, p.Home, p.Repo, now, kind)
	t2, skip, _ := observe.JudgeTarget(p2.In)
	switch {
	case skip != "":
		return skip
	case !sameObsTarget(t, t2):
		return observe.SkipTargetChanged
	case how.guard != nil:
		return how.guard(t2)
	}
	return ""
}

// sameObsTarget 은 두 대상이 같은 곳 · 같은 자격 · 같은 저장소인가다. 순수 함수다.
func sameObsTarget(a, b observe.Target) bool {
	return a.Dest == b.Dest && a.ServerName == b.ServerName && a.CredFP == b.CredFP && a.Project == b.Project &&
		a.CommonDir == b.CommonDir && a.DirID == b.DirID
}

// hookBeatGuard 는 훅 자식의 송신 경계 잼이다: 이 상태 폴더의 fd agent 맥박이 지금 그 저장소를 덮으면(serving · 기한 안 pending ·
// elsewhere) 보내지 않는다 - 자식을 띄운 뒤에 agent 가 뜨거나 점유가 정해져도 두 길이 함께 올리지 않게.
func hookBeatGuard(env func(string) (string, bool), home string) func(observe.Target) observe.Skip {
	return func(t observe.Target) observe.Skip {
		b, ok := readBeat(agentRoot(env, home), t.Dest, t.ServerName)
		if observe.JudgeHand(b, ok, t, time.Now()) != observe.HandChild {
			return observe.SkipAgentServes
		}
		return ""
	}
}

// obsExit 는 결과의 종료 코드다. 순수 함수다.
func obsExit(r observe.Result) int {
	switch {
	case r.Sent() || r.Outcome == observe.ResDryRun:
		return 0
	case r.Outcome == observe.ResSkipped:
		return 3
	}
	return 1
}

// obsExitAll 은 여러 결과의 종료 코드다(1 > 3 > 0). 순수 함수다.
func obsExitAll(rs []observe.Result) int {
	code := 0
	for _, r := range rs {
		switch c := obsExit(r); {
		case c == 1:
			return 1
		case c == 3:
			code = 3
		}
	}
	return code
}

// obsSkipText 는 건너뜀 사유의 한국어 한 줄이다.
var obsSkipText = map[observe.Skip]string{
	observe.SkipOff:              "자동 관측이 꺼져 있다(fd observe --on 으로 켠다)",
	observe.SkipEnvOverride:      "FD_URL · FD_TOKEN 덮어쓰기가 있다 - 관측은 설정의 저장 토큰으로만 보낸다",
	observe.SkipNoServer:         "이 저장소가 고를 서버 항목이 설정에 없다",
	observe.SkipBindingBroken:    "이 저장소의 묶기가 설정에 없는 서버를 가리킨다",
	observe.SkipNoDeviceToken:    "그 서버 주소에서 받은 저장 기기 토큰이 없다(fd login)",
	observe.SkipNoSessionHint:    "이 저장소에서 그 서버 주소로 7일 안에 세션을 연 기록이 없다(fd open 뒤 다시)",
	observe.SkipBindingProject:   "묶기의 프로젝트가 세션이 연 프로젝트와 다르다",
	observe.SkipClaimedTwice:     "같은 프로젝트를 이 기기의 다른 저장소도 주장한다",
	observe.SkipBadBranch:        "세션이 알려 준 기본 브랜치 이름을 보낼 수 없다",
	observe.SkipRepoChanged:      "이 경로의 저장소가 세션 · 묶기 · 지난 관측의 저장소가 아니다(다시 클론했으면 fd open 으로 세션을 다시 열고, 묶기가 옛 것이면 다시 묶는다)",
	observe.SkipWorktreePath:     "워크트리 경로를 그대로 보낼 수 없다(UTF-8 이 아니거나 꼴 밖)",
	observe.SkipTooManyWorktrees: "워크트리가 상한을 넘었다",
	observe.SkipNoFingerprint:    "저장소 지문(뿌리 커밋)이 없다",
	observe.SkipNoLock:           "이 플랫폼은 파일 잠금을 못 건다",
	observe.SkipBusy:             "같은 서버의 다른 관측이 진행 중이다",
	observe.SkipBackoff:          "서버가 물러서라 했다 - 잠시 뒤 다시",
	observe.SkipCredBackoff:      "이 토큰이 거절됐다 - 잠시 뒤 다시(토큰을 바꾸면 바로 풀린다)",
	observe.SkipNoProject:        "서버에 이 프로젝트가 없다 - 10분 뒤 다시",
	observe.SkipNoCapability:     "서버가 관측을 받지 않는다(서버 판이 낡았다)",
	observe.SkipUnreachable:      "서버에 닿지 못해 물러서는 중이다",
	observe.SkipRetry:            "지난 시도가 실패해 물러서는 중이다",
	observe.SkipRecentAttempt:    "이 저장소를 1분 안에 시도했다",
	observe.SkipFresh:            "30초 안에 올렸다",
	observe.SkipGitBudget:        "이 기기의 지난 1분 git 실행이 예산을 넘었다",
	observe.SkipBudget:           "관측 예산이 모자라다 - 잠시 뒤 다시",
	observe.SkipCollectFailed:    "저장소를 읽지 못했다",
	observe.SkipRecentPoke:       "방금 찔렀다",
	observe.SkipSenderMismatch:   "송신 목적지가 대상과 다르다(결함 - 보내지 않았다)",
	observe.SkipDeadline:         "기한이 이미 끝났다",
	observe.SkipTargetChanged:    "보내기 직전에 다시 보니 묶기 · 서버 주소 · 토큰 · 저장소가 시작 때와 다르다 - 보내지 않았다",
	observe.SkipAgentServes:      "이 상태 폴더의 fd agent 가 이 저장소를 맡았다",
}

func obsSkipLine(r observe.Result) string {
	s := obsSkipText[r.Skip]
	if s == "" {
		s = string(r.Skip)
	}
	if r.Reason != "" {
		s += " (" + r.Reason + ")"
	}
	if len(r.Claimed) > 0 {
		s += ": " + clip(strings.Join(r.Claimed, ", "), 400)
	}
	return "관측 안 함: " + s
}

// renderObs 는 결과 한 줄이다. 서버 message · 본문 원문은 싣지 않는다(허용 목록 코드 · 사유 코드만).
func renderObs(t observe.Target, r observe.Result) string {
	switch r.Outcome {
	case observe.ResSkipped:
		return obsSkipLine(r)
	case observe.ResDryRun:
		return fmt.Sprintf("관측 마른 실행 · %s · %s · 워크트리 %d · %d바이트 · git %d회", t.ServerName, t.Project, r.Worktrees, r.Bytes, r.GitExecs)
	}
	if r.Sent() {
		return fmt.Sprintf("관측 올림 · %s · %s · seq %d · 워크트리 %d · 나이 %dms · git %d회 · 다음 %d초",
			t.ServerName, t.Project, r.Seq, r.Worktrees, r.AgeMS, r.GitExecs, r.NextAfterS)
	}
	what := r.Outcome
	switch r.Outcome {
	case observe.OutUnreachable:
		what = "서버 미도달"
	case observe.OutResultLost:
		what = "결과 모름(다시 보내지 않는다)"
	case observe.ResDiscarded:
		what = "나이가 넘어 버렸다"
	case observe.ResBug:
		what = "보낼 본문의 결함"
	case observe.ResLocal:
		what = "로컬 파일을 못 썼다"
	}
	var tail []string
	if r.Status != 0 {
		tail = append(tail, fmt.Sprint(r.Status))
	}
	for _, s := range []string{r.Load, r.Code, r.Reason} {
		if s != "" {
			tail = append(tail, s)
		}
	}
	return strings.TrimSpace("관측 못 올림: " + what + " " + strings.Join(tail, " "))
}

// obsJSON 은 --json 의 한 줄이다.
type obsJSON struct {
	Repo        string   `json:"repo,omitempty"`
	Server      string   `json:"server,omitempty"`
	Project     string   `json:"project,omitempty"`
	Outcome     string   `json:"outcome"`
	Skip        string   `json:"skip,omitempty"`
	Load        string   `json:"load,omitempty"`
	Status      int      `json:"status,omitempty"`
	Code        string   `json:"code,omitempty"`
	Reason      string   `json:"reason,omitempty"`
	WantUnknown bool     `json:"want_unknown,omitempty"`
	Seq         int64    `json:"seq,omitempty"`
	AgeMS       int64    `json:"age_ms,omitempty"`
	Worktrees   int      `json:"worktrees"`
	GitExecs    int64    `json:"git_execs"`
	Bytes       int      `json:"bytes"`
	CollectMS   int64    `json:"collect_ms"`
	NextAfterS  int      `json:"next_after_s,omitempty"`
	Refused     int      `json:"refused,omitempty"`
	Claimed     []string `json:"claimed,omitempty"`
}

func toObsJSON(repo string, t observe.Target, r observe.Result) obsJSON {
	return obsJSON{Repo: repo, Server: t.ServerName, Project: t.Project, Outcome: r.Outcome, Skip: string(r.Skip), Load: r.Load,
		Status: r.Status, Code: r.Code, Reason: r.Reason, WantUnknown: r.WantUnknown, Seq: r.Seq, AgeMS: r.AgeMS, Worktrees: r.Worktrees,
		GitExecs: r.GitExecs, Bytes: r.Bytes, CollectMS: r.CollectMS, NextAfterS: r.NextAfterS, Refused: r.Refused, Claimed: r.Claimed}
}

// runObserve 는 일반 경로의 `fd observe`(한 번 · --all · --dry-run · --json)다.
func (a *App) runObserve(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("observe")
	all := fs.Bool("all", false, "묶은 저장소 전부와 지금 저장소를 관측한다(서버마다 따로)")
	dry := fs.Bool("dry-run", false, "채집 · 검사까지만 한다(순번 · 상태 · 송신 없음)")
	asJSON := fs.Bool("json", false, "결과를 JSON 으로 낸다")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 {
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, obsCLIBudget)
	defer cancel()
	opt := observe.Options{Kind: observe.KindManual, LockWait: obsCLILockWait, DryRun: *dry}
	home := homeDir(a.env)
	repos := []string{a.proj.CommonDir}
	if *all {
		repos = a.observeAllRepos(home)
	}
	now := time.Now()
	plans := make([]obsPlan, len(repos))
	for i, repo := range repos {
		plans[i] = loadObsPlan(a.env, home, repo, now, observe.KindManual)
	}
	results := observeRepos(ctx, plans, func(ctx context.Context, p obsPlan) (observe.Target, observe.Result) {
		return observeWith(ctx, p, a.env, "cmd:observe", opt, a.log, obsHow{})
	})
	var rs []observe.Result
	for i, res := range results {
		rs = append(rs, res.r)
		switch {
		case *asJSON:
			b, _ := json.Marshal(toObsJSON(repos[i], res.t, res.r))
			fmt.Fprintln(out, string(b))
		case *all:
			fmt.Fprintf(out, "%s: %s\n", clip(repos[i], 200), renderObs(res.t, res.r))
		default:
			fmt.Fprintln(out, renderObs(res.t, res.r))
		}
	}
	return obsExitAll(rs)
}

// observeAllRepos 는 --all 의 저장소 목록이다: 지금 저장소 + 설정의 묶기 전부(실경로로 겹침을 뺀다).
func (a *App) observeAllRepos(home string) []string {
	path, _ := ConfigPath(a.env, home)
	cfg, _, _ := LoadConfig(path)
	cands := []string{a.proj.CommonDir}
	for _, b := range cfg.Repos {
		cands = append(cands, b.CommonDir)
	}
	var out, seen []string
	for _, cd := range cands {
		if strings.TrimSpace(cd) == "" {
			continue
		}
		k := cd
		if real, err := filepath.EvalSymlinks(cd); err == nil {
			k = real
		}
		if !slices.Contains(seen, k) {
			seen, out = append(seen, k), append(out, cd)
		}
	}
	return out
}

type obsRepoResult struct {
	t observe.Target
	r observe.Result
}

// observeRepos 는 저장소마다 관측하되 서버(목적지)마다 고루틴 하나다 - 한 서버의 대기가 다른 서버를 막지 않고, 같은 서버 안은 차례로
// 간다(send.lock 도 origin 단위다). 서버를 못 정한 저장소는 각자 판정만 한다(git · 네트워크 0). 결과는 plans 의 순서다.
func observeRepos(ctx context.Context, plans []obsPlan, one func(context.Context, obsPlan) (observe.Target, observe.Result)) []obsRepoResult {
	out := make([]obsRepoResult, len(plans))
	groups := map[string][]int{}
	var order []string
	for i, p := range plans {
		k := fmt.Sprintf("plan:%d", i)
		if p.In.Server != nil {
			k = "dest:" + p.In.Server.Dest
		}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], i)
	}
	var wg sync.WaitGroup
	for _, k := range order {
		wg.Add(1)
		go func(idx []int) {
			defer wg.Done()
			for _, i := range idx {
				t, r := one(ctx, plans[i])
				out[i] = obsRepoResult{t, r}
			}
		}(groups[k])
	}
	wg.Wait()
	return out
}

// runObserveEarly 는 일반 초기화(newApp - 저장소 좌표를 기한 없는 git 으로 푼다) **전에** 처리하는 갈래다: --background(훅 자식) ·
// --status(로컬 파일만) · --tally(장부 요약 - 읽기만) · --off/--on(파일). 해당하지 않으면 handled 가 거짓이다.
func runObserveEarly(args []string, env func(string) (string, bool), out io.Writer, log *slog.Logger) (code int, handled bool) {
	early := ""
	for _, a := range args {
		switch a {
		case "--background", "-background", "--status", "-status", "--off", "-off", "--on", "-on", "--tally", "-tally":
			if early != "" {
				fmt.Fprintln(out, "fd observe: --background · --status · --tally · --off · --on 은 하나만 준다")
				return 2, true
			}
			early = strings.TrimLeft(a, "-")
		}
	}
	home := homeDir(env)
	switch early {
	case "":
		return 0, false
	case "background":
		return runObserveBackground(args, env, home, log), true
	case "status":
		if len(args) != 1 {
			return 2, true
		}
		return runObserveStatus(env, home, out), true
	case "tally":
		return runObserveTally(args, env, home, time.Now(), out), true
	}
	if len(args) != 1 {
		return 2, true
	}
	root := obsRoot(env, home)
	if err := setAutoObserve(root, early == "on"); err != nil {
		fmt.Fprintf(out, "자동 관측을 못 바꿨다: %s\n", clip(err.Error(), 300))
		return 1, true
	}
	on := observe.AutoOn(root, envGetter(env))
	switch {
	case early == "on" && !on:
		fmt.Fprintln(out, "켜기 파일은 두었지만 FD_OBSERVE=0 이라 이 환경에서는 여전히 꺼져 있다")
		return 1, true
	case early == "off" && on:
		fmt.Fprintln(out, "켜기 파일은 지웠지만 FD_OBSERVE=1 이라 이 환경에서는 여전히 켜져 있다")
		return 1, true
	case on:
		fmt.Fprintln(out, "자동 관측을 켰다 - 훅 · 요청 전 관측이 돈다. 끄려면 fd observe --off, 상태는 fd observe --status")
	default:
		fmt.Fprintln(out, "자동 관측을 껐다 - 훅 · 요청 전 관측이 쉰다(fd observe 는 손으로 계속 쓸 수 있다). 다시 켜려면 fd observe --on")
	}
	return 0, true
}

// setAutoObserve 는 켜기 파일을 두거나 지운다.
func setAutoObserve(root string, on bool) error {
	if !on {
		if err := os.Remove(observe.OnPath(root)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	return os.WriteFile(observe.OnPath(root), nil, 0o600)
}

// obsHookTriggers 는 훅 자식이 받는 계기다(서버 trigger 꼴 - 시험이 정규식을 지나는지 잰다).
var obsHookTriggers = []string{"hook:session-start", "hook:post-tool", "hook:stop"}

// runObserveBackground 는 훅이 띄운 자식이다. 프로세스 시작에서 한 기한(15초, --deadline 이 더 짧으면 그것)으로 대상 판정 → Once(잠금은
// 한 번만 재고 예산은 양보 문턱까지) → 끝. 좌표는 인자로만 받는다(저장소를 git 으로 다시 풀지 않는다). 기한을 넘기면 스스로 끝낸다.
func runObserveBackground(args []string, env func(string) (string, bool), home string, log *slog.Logger) int {
	start := time.Now()
	fs := flag.NewFlagSet("observe --background", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Bool("background", true, "")
	trigger := fs.String("trigger", "", "")
	commonDir := fs.String("common-dir", "", "")
	deadline := fs.Duration("deadline", obsChildDeadline, "")
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || !slices.Contains(obsHookTriggers, *trigger) ||
		!filepath.IsAbs(*commonDir) || *deadline <= 0 {
		return 2
	}
	d := min(*deadline, obsChildDeadline)
	ctx, cancel := context.WithDeadline(context.Background(), start.Add(d))
	defer cancel()
	stop := time.AfterFunc(time.Until(start.Add(d+obsChildGrace)), func() { os.Exit(1) })
	defer stop.Stop()
	p := loadObsPlan(env, home, *commonDir, time.Now(), observe.KindHook)
	if !p.In.Off && !p.In.EnvOverride {
		if l, closeLog := obsChildLogger(p.Root); l != nil {
			defer closeLog()
			log = l
		}
	}
	_, r := observeWith(ctx, p, env, *trigger, observe.Options{Kind: observe.KindHook}, log, obsHow{guard: hookBeatGuard(env, home)})
	return obsExit(r)
}

// obsChildLogger 는 훅 자식의 로거다: obs/child.log 에 JSON 줄로(정보 이상), 크기 상한을 넘으면 child.log.1 로 밀고 새로 쓴다. 자식은
// 표준 출력 · 오류가 /dev/null 이라 이것이 결과를 남기는 유일한 자리다. 싣는 것은 Once 의 결과 줄(사유 코드 · 수)과 기기 정책 git 의 사유
// 코드뿐이다(경로 · 원문 없음). 못 열면 nil 이다(기록 없이 돈다).
func obsChildLogger(root string) (*slog.Logger, func()) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, nil
	}
	path := filepath.Join(root, obsChildLogName)
	if fi, err := os.Lstat(path); err == nil && fi.Size() > obsChildLogMax {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil
	}
	return slog.New(slog.NewJSONHandler(f, &slog.HandlerOptions{Level: slog.LevelInfo})), func() { f.Close() }
}

// runObserveStatus 는 로컬 파일만 읽어 서버(origin)마다 · 저장소(세션 단서)마다 상태를 낸다. git · 네트워크 0. 서버 message · 토큰은
// 상태 파일에 없으므로 나올 자리가 없다.
func runObserveStatus(env func(string) (string, bool), home string, out io.Writer) int {
	now := time.Now()
	root := obsRoot(env, home)
	switch {
	case obsEnvOverride(env):
		fmt.Fprintln(out, "관측: 이 환경은 FD_URL · FD_TOKEN 덮어쓰기가 있어 보내지 않는다")
	case observe.AutoOn(root, envGetter(env)):
		fmt.Fprintln(out, "자동 관측(이 셸): 켜짐(훅 · 요청 전 관측이 돈다 - 끄려면 fd observe --off)")
	default:
		fmt.Fprintln(out, "자동 관측(이 셸): 꺼짐(fd observe 는 손으로 쓸 수 있다 - 켜려면 fd observe --on)")
	}
	shellOn, shellBy := observe.AutoSource(root, envGetter(env))
	if note := obsShellNote(shellOn, shellBy, obsBeatsAlive(readBeats(agentRoot(env, home)), now)); note != "" {
		fmt.Fprintln(out, note)
	}
	fmt.Fprintf(out, "이 기기의 지난 1분 관측 git: %d회(자동 관측 예산 %d)\n", observe.LoadGitLedger(root).LastMinute(now), observe.GitPerMinute)
	path, _ := ConfigPath(env, home)
	cfg, _, _ := LoadConfig(path)
	for _, e := range cfg.Servers {
		dest, ok := AttachDest(serverURL(e))
		if !ok {
			continue
		}
		sv := observe.LoadServerState(root, observe.Target{Dest: dest, DestKey: observe.DestKey(dest)})
		b, bok := readBeat(agentRoot(env, home), dest, e.Name)
		fmt.Fprintf(out, "서버 %s · %s · %s\n", e.Name, dest, obsStatusAgentLine(b, bok, dest, e.Name, now))
		fmt.Fprintf(out, "  %s\n", obsServerLine(sv, now))
		for _, h := range observe.LoadHints(root, dest) {
			p := loadObsPlan(env, home, h.CommonDir, now, observe.KindManual)
			t, skip, claimed := observe.JudgeTarget(p.In)
			fmt.Fprintf(out, "  저장소 %s · 프로젝트 %s\n", clip(h.CommonDir, 200), clip(h.Project, 80))
			if skip != "" {
				fmt.Fprintf(out, "    %s\n", obsSkipLine(observe.Result{Skip: skip, Claimed: claimed}))
				continue
			}
			for _, l := range obsRepoLines(observe.LoadRepoState(root, t), now) {
				fmt.Fprintf(out, "    %s\n", l)
			}
		}
	}
	return 0
}

func obsServerLine(sv observe.ServerState, now time.Time) string {
	parts := []string{"능력 모름"}
	if sv.CapKnown {
		parts[0] = fmt.Sprintf("능력 %t(%s 전 확인)", sv.Observations, now.Sub(sv.CapAt).Round(time.Second))
	}
	if now.Before(sv.BackoffUntil) {
		parts = append(parts, fmt.Sprintf("물러섬 %s 남음(%s)", sv.BackoffUntil.Sub(now).Round(time.Second), sv.BackoffWhy))
	}
	if now.Before(sv.Cred.Until) {
		parts = append(parts, fmt.Sprintf("자격 물러섬 %s 남음", sv.Cred.Until.Sub(now).Round(time.Second)))
	}
	if now.Before(sv.Unreach.Until) {
		parts = append(parts, fmt.Sprintf("미도달 물러섬 %s 남음", sv.Unreach.Until.Sub(now).Round(time.Second)))
	}
	if !sv.Budget.At.IsZero() {
		parts = append(parts, fmt.Sprintf("예산 %.1f(%s 기준)", sv.Budget.Tokens, sv.Budget.At.Local().Format(time.TimeOnly)))
	}
	return strings.Join(parts, " · ")
}

func obsRepoLines(rs observe.RepoState, now time.Time) []string {
	var out []string
	switch {
	case rs.TreePaths == nil:
		out = append(out, "나무 경로: 모름")
	default:
		out = append(out, fmt.Sprintf("나무 경로: %d", len(*rs.TreePaths)))
	}
	if rs.Want != nil {
		out = append(out, fmt.Sprintf("남은 물음: 조상 %d · 파일 %d", len(rs.Want.Ancestry), len(rs.Want.Files)))
	}
	if now.Before(rs.NoProjectUntil) {
		out = append(out, fmt.Sprintf("서버에 프로젝트 없음 - %s 남음", rs.NoProjectUntil.Sub(now).Round(time.Second)))
	}
	if now.Before(rs.Retry.Until) {
		out = append(out, fmt.Sprintf("다시 시도 물러섬 %s 남음(%s)", rs.Retry.Until.Sub(now).Round(time.Second), rs.Retry.Why))
	}
	var execs int64
	for _, r := range rs.History {
		execs += r.GitExecs
	}
	out = append(out, fmt.Sprintf("최근 시도 %d건 git %d회", len(rs.History), execs))
	if l := rs.Last; l != nil {
		s := fmt.Sprintf("마지막 시도: %s 전 %s", now.Sub(l.At).Round(time.Second), l.Outcome)
		for _, v := range []string{l.Skip, l.Load, l.Code, l.Reason} {
			if v != "" {
				s += " " + v
			}
		}
		out = append(out, s+fmt.Sprintf(" · seq %d · 워크트리 %d · git %d회 · %s", l.Seq, l.Worktrees, l.GitExecs, l.Trigger))
	}
	if k := rs.LastSkip; k != nil {
		out = append(out, fmt.Sprintf("마지막 건너뜀: %s 전 %s · %s", now.Sub(k.At).Round(time.Second), k.Skip, k.Trigger))
	}
	return out
}
