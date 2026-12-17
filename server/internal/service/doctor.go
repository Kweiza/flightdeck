package service

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/store"
)

// 진단 — 무엇이 관측됐고 무엇이 안 됐는지를 **이름으로** 낸다.
//
// 설계 §13 의 마지막 절: 플랫폼 동작은 표류한다. 같은 문제를 먼저 푼 플러그인은
// 세션 id 를 CLAUDE_ENV_FILE 경로에서 뽑는데 2.1.220 에는 그 환경변수가 아예 없고,
// 그 탐지는 지금 조용히 None 을 돌려준다. **부재를 기본값으로 접으면 그 사실이 영영 안 보인다.**

// Health 는 /healthz 가 내는 것이다.
type Health struct {
	OK         bool   `json:"ok"`
	APIVersion string `json:"api_version"`
	DBOK       bool   `json:"db_ok"`
	DBPath     string `json:"db_path"`
	DBError    string `json:"db_error,omitempty"`
	DBRemote   bool   `json:"db_remote"` // 원장이 Postgres 인가. 그러면 로그에도 종류 · SQLSTATE 만 남는다(/healthz 안내가 따른다)
	// DBLocaleOK 는 원장 DB 의 로케일이 지금 관문(store.JudgeLocale)을 지나는가다. 기동 검사와 같은 판정을 다시 잰다 -
	// 연결 풀이 다시 붙은 서버가 기동 때와 다른 DB 일 수 있다. SQLite 는 로케일이 없어 늘 참이다.
	DBLocaleOK    bool      `json:"db_locale_ok"`
	DBLocaleError string    `json:"db_locale_error,omitempty"` // 거절이면 걸린 축 전부, 못 쟀으면 그 사유
	DiskFreePct   float64   `json:"disk_free_pct"`
	DiskKnown     bool      `json:"disk_known"` // false 면 위 숫자는 값이 아니다. 0%와 "못 쟀다"를 가른다
	DiskError     string    `json:"disk_error,omitempty"`
	At            time.Time `json:"at"`
}

// DiskRemote 는 원장이 원격 DB(Postgres)라 디스크 여유를 안 잰 사유다. DiskKnown 은 거짓이다.
const DiskRemote = "원격 DB, 재지 않음"

// DBLocaleUnmeasured 는 DB 에 못 붙어 로케일을 안 잰 사유다. DBLocaleOK 는 거짓이다.
const DBLocaleUnmeasured = "DB 에 접속하지 못해 재지 않았다"

// Health 는 서버가 지금 답할 수 있는 상태다.
//
// **오류를 반환하지 않는다.** 헬스체크가 실패로 끊기면 "무엇이 고장났나"를 담을 자리가
// 사라진다 — 고장 자체가 이 함수의 출력이다.
func (s *Service) Health(ctx context.Context) Health {
	h := Health{APIVersion: APIVersion, At: s.now(), DiskFreePct: -1}
	if s.st == nil {
		h.DBError = "저장 계층이 없다 — 서버가 DB 없이 기동했다"
		return h
	}
	h.DBPath, h.DBRemote = s.st.Path(), s.st.Postgres()
	// ★ 날 핸들(DB())이 아니라 store 의 Ping 이다. Postgres 의 재접속 실패 본문은 접속 문자열의 조각(사용자 · DB 이름)을
	//   다시 싣는데, 아래는 그 본문을 로그 · DBError(대시보드의 헬스 줄)에 그대로 싣는다. Ping 이 경계에서 옮긴다.
	if err := s.st.Ping(ctx); err != nil {
		h.DBError = clip(err.Error(), 400)
		s.log.ErrorContext(ctx, "DB 접속 확인 실패", "path", clip(h.DBPath, 200), "error", err.Error())
	} else {
		h.DBOK = true
	}
	// ★ DB 에 못 붙었으면 로케일은 「못 쟀다」다 - 거짓 하나로 두면 「로케일이 틀렸다」로 읽힌다.
	if !h.DBOK {
		h.DBLocaleError = DBLocaleUnmeasured
	} else if err := s.st.CheckLocale(ctx); err != nil {
		h.DBLocaleError = clip(err.Error(), 600)
		msg := "DB 로케일을 재지 못했다"
		if store.IsLocaleRefusal(err) {
			msg = "DB 로케일이 관문을 지나지 못했다 - 이 DB 로 다시 뜨면 기동 검사가 거절한다"
		}
		s.log.ErrorContext(ctx, msg, "path", clip(h.DBPath, 200), "error", err.Error())
	} else {
		h.DBLocaleOK = true
	}

	// ★ Postgres 원장이면 재지 않는다. DBPath 는 파일 경로가 아닌 표시값이라 그 「상위 디렉토리」를 statfs 하면 현재
	//   폴더를 재게 되고, 원장이 사는 디스크는 이 프로세스의 것이 아니다.
	if h.DBRemote {
		h.DiskError = DiskRemote
	} else if pct, err := diskFreePct(dirOf(h.DBPath)); err != nil {
		h.DiskError = clip(err.Error(), 400)
		s.log.WarnContext(ctx, "디스크 여유 측정 실패", "path", clip(h.DBPath, 200), "error", err.Error())
	} else {
		h.DiskFreePct, h.DiskKnown = pct, true
	}

	h.OK = h.DBOK && h.DBLocaleOK
	return h
}

// DoctorAxis 는 플랫폼 축 하나의 관측 결과다.
//
// Observed=false 를 **이름과 함께** 낸다. 이름 없이 "일부 축이 없다"만 내면
// 어느 탐지가 깨졌는지 알 수 없고, 그러면 플랫폼이 바뀐 날 아무도 눈치채지 못한다.
type DoctorAxis struct {
	Name     string `json:"name"`
	Observed bool   `json:"observed"`
	Value    string `json:"value,omitempty"`
	Detail   string `json:"detail"` // 왜 필요한 축인가 · 없으면 무엇이 깨지나. 항상 채운다
}

// ProjectAxis 는 프로젝트 하나의 git 도달성이다.
type ProjectAxis struct {
	Project string `json:"project"`
	Path    string `json:"path"`
	// Source 는 무엇으로 읽었나다: mount(서버 마운트) · observed(기기 관측) · mount+observed(관측 먼저, 없으면 마운트). 못 읽을 곳이면 비었다.
	Source    string `json:"source,omitempty"`
	Readable  bool   `json:"readable"`
	HeadSHA   string `json:"head_sha,omitempty"`
	Worktrees int    `json:"worktrees"`
	Detail    string `json:"detail"`
}

// WorkspaceAxis 는 멤버 레포 하나의 도달성이다.
//
// ★ **왜 ProjectAxis 로 안 접나.** 그쪽은 「원장에 등록된 프로젝트가 읽히나」이고 이쪽은
// 「루트가 **선언한** 경로가 읽히나」다. 멤버는 아직 원장에 없을 수 있고(그 레포에서
// 세션이 한 번도 안 열렸으면), 그때 ProjectAxis 는 그 이름을 아예 모른다 —
// 정확히 「등록했는데 아무 말도 없다」가 되는 자리다.
type WorkspaceAxis struct {
	Root     string `json:"root"`
	Member   string `json:"member"`
	Path     string `json:"path"` // 절대경로. 루트 경로 + 명부의 상대 경로
	Readable bool   `json:"readable"`
	// Registered 는 이 멤버가 **원장에 프로젝트로 있나**다. 선언과 관측은 다른 사실이라
	// 갈라서 낸다 — false 가 결함은 아니다(아직 안 열린 레포다).
	Registered bool   `json:"registered"`
	Detail     string `json:"detail"` // 무엇을 재서 무엇을 봤나. 항상 채운다
}

// DoctorReport 는 진단 한 벌이다.
type DoctorReport struct {
	At time.Time `json:"at"`
	// GitReader 는 서버 git 읽기 방식이다(FD_GIT_READER: mount · observed · observed-only - project_reader.go).
	GitReader string        `json:"git_reader"`
	Health    Health        `json:"health"`
	Platform  []DoctorAxis  `json:"platform"`
	Projects  []ProjectAxis `json:"projects"`
	// Workspaces 는 명부가 선언한 멤버들이다. 워크스페이스가 없으면 비어 있고,
	// 그 부재는 결함이 아니라 「단일 레포 프로젝트뿐이다」라는 답이다.
	Workspaces []WorkspaceAxis `json:"workspaces,omitempty"`
	// Rosters 는 **커밋한 명부가 캐시와 갈린** 루트다(뺀 줄 · 낡은 캐시). 깨끗하면 비어 있다.
	// Workspaces 가 캐시의 멤버를 재는 축이라, 캐시에 못 들어온 것은 이 축만 말한다.
	Rosters []RosterAxis `json:"rosters,omitempty"`
}

// RosterAxis 는 루트 하나의 명부 건강이다. Detail 은 보드 배너와 **같은 줄**이다
// (RosterHealth.Line) — 두 화면이 같은 사실을 다른 문장으로 말하지 않게.
type RosterAxis struct {
	Root   string       `json:"root"`
	Health RosterHealth `json:"health"`
	Detail string       `json:"detail"`
}

// platformAxes 는 §13 이 기대는 플랫폼 축의 목록이다.
//
// ★ CLAUDE_ENV_FILE 이 여기 있는 이유: 그것은 **없는 것이 정상**인 축이다(2.1.220 에서 사라졌다).
// 그래도 재서 낸다 — 다시 생기면 그 사실이 여기 뜨고, 없는 채로 두면
// "우리가 이 축을 안 본다"와 "플랫폼이 안 준다"가 구분되지 않는다.
var platformAxes = []struct{ name, why string }{
	{"CLAUDE_CODE_SESSION_ID", "세션 정체의 원천. 없으면 MCP 도구가 자기가 어느 세션인지 모른다"},
	{"CLAUDE_PROJECT_DIR", "프로젝트 루트. 없으면 cwd 로 대신하지만 그 둘이 다를 수 있다"},
	{"CLAUDECODE", "Claude Code 가 띄운 프로세스인지의 표식"},
	{"CLAUDE_CODE_ENTRYPOINT", "어느 입구로 띄웠나(cli 등)"},
	{"CLAUDE_CODE_SSE_PORT", "부모 프로세스의 SSE 포트. 부모 대조에 쓴다"},
	{"CLAUDE_PLUGIN_ROOT", "훅이 절대경로로 부르는 기준. **버전이 들어가므로 저장하지 않는다**"},
	{"CLAUDE_PLUGIN_DATA", "**응답 캐시**를 두는 곳. PLUGIN_ROOT 는 갱신마다 바뀌므로 거기 두면 안 된다. 바이너리 캐시(~/.cache/flightdeck/bin)와 아웃박스·격리(~/.flightdeck)는 채널 무관한 고정 자리에 있다"},
	{"CLAUDE_ENV_FILE", "2.1.220 에는 없는 것이 정상이다 — 먼저 푼 플러그인이 여기서 세션 id 를 뽑다 조용히 None 이 됐다"},

	// ── codex 하네스(DESIGN 「14. 하네스 축」). 2026-08-30 실측, codex-cli 0.151.0 ──
	//
	// ★ 두 하네스의 축을 **함께** 잰다. 어느 쪽이 관측되느냐가 곧 "지금 어디에 있나"의 답이고,
	// 한쪽만 재면 다른 하네스에서 doctor 가 통째로 침묵한다. CLAUDE_ENV_FILE 이 여기 있는
	// 이유와 같은 규율이다 — 없는 것이 정상인 축도 재서 이름으로 낸다.
	{"CODEX_SESSION_ID", "codex 세션 정체의 원천. **셸 자식에만 온다** — MCP 자식에는 안 온다"},
	{"CODEX_THREAD_ID", "CODEX_SESSION_ID 와 같은 값이다. 갈리면 그날 codex 가 바뀐 것이다"},
	{"CODEX_SANDBOX", "codex 샌드박스 종류(seatbelt 등). 있으면 codex 가 띄운 프로세스다"},
	{"CODEX_SANDBOX_NETWORK_DISABLED", "**1 이면 fd 가 서버에 못 붙는다.** codex 기본값이 그렇고, 그 상태의 fd 는 전부 미도달로 죽는다 — sandbox_workspace_write.network_access 를 켜야 한다"},
}

// ProbePlatform 은 환경 축을 실제로 재서 결과를 낸다.
//
// get 을 인자로 받는 이유는 시험이 이 함수를 직접 부를 수 있게 하기 위해서다 —
// os.Getenv 를 본문에 박으면 시험이 전역 환경을 흔들어야 하고, 그러면 병렬 시험이 서로를 깬다.
func ProbePlatform(get func(string) (string, bool), cwd string, cwdErr error) []DoctorAxis {
	out := make([]DoctorAxis, 0, len(platformAxes)+1)
	for _, a := range platformAxes {
		v, ok := get(a.name)
		axis := DoctorAxis{Name: a.name, Observed: ok && v != "", Detail: a.why}
		if axis.Observed {
			axis.Value = clip(v, 200)
		}
		out = append(out, axis)
	}
	cwdAxis := DoctorAxis{Name: "cwd", Detail: "MCP stdio 서버의 cwd 가 곧 세션의 워크트리다(설계 §13)"}
	if cwdErr != nil {
		cwdAxis.Detail += " — 측정 실패: " + clip(cwdErr.Error(), 200)
	} else if strings.TrimSpace(cwd) != "" {
		cwdAxis.Observed, cwdAxis.Value = true, clip(cwd, 200)
	}
	return append(out, cwdAxis)
}

// Doctor 는 플랫폼 축과 프로젝트 git 도달성을 실제로 재서 낸다.
func (s *Service) Doctor(ctx context.Context) DoctorReport {
	now := s.now()
	cwd, cwdErr := os.Getwd()
	rep := DoctorReport{
		At:        now,
		GitReader: s.gitMode.String(),
		Health:    s.Health(ctx),
		Platform:  ProbePlatform(s.getenv, cwd, cwdErr),
	}

	projects, err := s.st.ListProjects(ctx)
	if err != nil {
		s.log.ErrorContext(ctx, "진단: 프로젝트 목록 조회 실패", "error", err.Error())
		rep.Projects = []ProjectAxis{{
			Detail: "프로젝트 목록을 못 읽었다: " + clip(err.Error(), 400),
		}}
		return rep
	}
	for _, p := range projects {
		axis := ProjectAxis{Project: p.ID, Path: p.Path}
		g := s.projectGit(ctx, p, readSession) // 진단은 세션 자리에 선다(sessionParallel)
		switch {
		case g == nil && strings.TrimSpace(p.Path) == "":
			axis.Detail = "경로가 비어 있고 기기 관측도 없다 — git 파생이 통째로 죽는다"
			rep.Projects = append(rep.Projects, axis)
			continue
		case g == nil:
			axis.Detail = "서버 마운트를 안 읽고(FD_GIT_READER=observed-only) 기기 관측도 아직 없다 — git 파생이 통째로 죽는다"
			rep.Projects = append(rep.Projects, axis)
			continue
		}
		axis.Source = gitSourceOf(g)
		if r, err := g.Ref(ctx, "HEAD"); err != nil {
			axis.Detail = "HEAD 를 못 읽었다: " + clip(err.Error(), 400)
		} else {
			axis.Readable, axis.HeadSHA = true, r.SHA
			axis.Detail = fmt.Sprintf("HEAD=%s (%s)", shortSHA(r.SHA), clip(r.Subject, 80))
		}
		if wts, err := g.Worktrees(ctx); err != nil {
			axis.Detail += " · 워크트리 목록 실패: " + clip(err.Error(), 200)
		} else {
			axis.Worktrees = len(wts)
		}
		rep.Projects = append(rep.Projects, axis)
		if axis.Source == gitSourceObserved {
			continue // 명부는 커밋된 파일 읽기라 관측이 아직 안 나른다(보드의 명부 건강과 같은 규칙)
		}
		// ★ 캐시가 아니라 **커밋된 명부**를 캐시와 맞대 본다. 캐시만 읽으면 명부를 통째로 못
		//   읽어 얼어붙은 캐시가 정상으로 보인다(RosterHealth 의 사유). 읽기만 한다.
		if r, err := g.Ref(ctx, rosterRef(p)); err == nil {
			if h := s.rosterHealth(ctx, p, g, r.SHA); h != nil {
				rep.Rosters = append(rep.Rosters, RosterAxis{Root: p.ID, Health: *h, Detail: h.Line()})
			}
		}
	}
	rep.Workspaces = s.workspaceAxes(ctx, projects)

	missing := 0
	for _, a := range rep.Platform {
		if !a.Observed {
			missing++
		}
	}
	s.log.InfoContext(ctx, "진단",
		"count", len(rep.Projects), "skipped", missing, "db_ok", rep.Health.DBOK)
	return rep
}

// lookupEnv 는 기본 환경 조회다.
func lookupEnv(k string) (string, bool) { return os.LookupEnv(k) }

func dirOf(p string) string {
	if p == "" {
		return "."
	}
	i := strings.LastIndex(p, string(os.PathSeparator))
	if i <= 0 {
		return "."
	}
	return p[:i]
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}
