package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/model"
	"github.com/kweiza/flightdeck/internal/service"
)

// `fd project register` · `fd project unregister` - 저장소 하나(git 공통 디렉토리)를 설정의 서버 항목에 묶는 클라이언트 반쪽이다.
//
// 묶기는 둘을 정한다: 요청이 갈 서버(Config.SelectServer)와 세션 · 쓰기가 싣는 프로젝트 키(Endpoint.BoundProject → applyBoundProject,
// FD_PROJECT 가 없을 때). 묶기는 서버가 등록을 받은 뒤에만 적는다(runProjectRegister).

// BindRepo 는 저장소 묶기 하나를 넣거나 바꾼다. 순수 함수다(사본을 낸다). 같은 공통 디렉토리면 바꾸고 붙이기(attach) 값은 둔다. 그
// 저장소의 미등록 표지는 지운다 - 묶기가 곧 등록이다(그 표지가 막던 전송이 다시 선다).
func BindRepo(cfg Config, b RepoBinding) Config {
	cfg = withoutUnregistered(cfg, b.CommonDir)
	cfg.Repos = append([]RepoBinding(nil), cfg.Repos...)
	if i := cfg.Repo(b.CommonDir); i >= 0 {
		b.Attach = cfg.Repos[i].Attach
		cfg.Repos[i] = b
		return cfg
	}
	cfg.Repos = append(cfg.Repos, b)
	return cfg
}

// UnbindRepo 는 그 공통 디렉토리의 묶기를 뺀다. 순수 함수다. 없었으면 거짓이다.
func UnbindRepo(cfg Config, commonDir string) (Config, bool) {
	i := cfg.Repo(commonDir)
	if i < 0 {
		return cfg, false
	}
	cfg.Repos = append(append([]RepoBinding(nil), cfg.Repos[:i]...), cfg.Repos[i+1:]...)
	return cfg, true
}

// registerGitTimeout 은 등록이 저장소 사실(뿌리 커밋 · 원격 · 기본 브랜치)을 읽는 git 한 번의 상한이다.
const registerGitTimeout = 10 * time.Second

// registerReq 는 POST /api/v1/projects 의 본문이다(서버 handleRegisterProject 와 같은 칸).
type registerReq struct {
	Key           string   `json:"key"`
	Fingerprint   []string `json:"fingerprint"`
	RemoteURL     string   `json:"remote_url"`
	DefaultBranch string   `json:"default_branch"`
}

// RepoFacts 는 등록이 서버에 싣는 이 저장소의 사실이다. 모두 기기의 git 에서 온다.
type RepoFacts struct {
	Roots         []string // 뿌리 커밋(얕은 클론 · 빈 저장소면 빈다)
	RootsWhy      string   // 뿌리를 못 읽은 까닭(비면 읽었다)
	RemoteURL     string   // origin 을 자격증명 · 포트 · 질의 없이 다시 지은 주소(judge.RedactRemote) - 원문은 서버에 안 나간다
	RemoteWhy     string   // origin 을 받을 수 있는 꼴로 못 지은 까닭(비면 지었거나 origin 이 없다)
	DefaultBranch string   // origin/HEAD 가 가리키는 브랜치(모르면 빈 글 - 서버가 main 으로 둔다)
}

// readRepoRoots 는 저장소 root 의 HEAD 뿌리 커밋이다. 지문은 기기 관측과 같은 읽기(gitreader.RootCommits, 기기 정책)로 짓는다 - 두 자리가
// 다른 지문을 내지 않게. 등록(readRepoFacts)과 세션 열기(sessionRoots)가 이 한 함수로 잰다. 못 읽었으면 빈 목록과 까닭이다.
func readRepoRoots(root string) (roots []string, why string) {
	roots, err := gitreader.New(root, gitreader.WithDevicePolicy(), gitreader.WithTimeout(registerGitTimeout)).
		RootCommits(context.Background(), "HEAD")
	if err != nil {
		return []string{}, gitreader.ReasonCode(err)
	}
	return roots, ""
}

// readRepoFacts 는 저장소 root 의 등록 사실을 읽는다.
func readRepoFacts(root string) RepoFacts {
	var f RepoFacts
	f.Roots, f.RootsWhy = readRepoRoots(root)
	if u, err := gitOut(root, "remote", "get-url", "origin"); err == nil {
		f.RemoteURL, err = judge.RedactRemote(u)
		if err != nil {
			f.RemoteWhy = err.Error()
		}
	}
	if b, err := gitOut(root, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		f.DefaultBranch = strings.TrimPrefix(b, "origin/")
	}
	return f
}

// clientForServer 는 서버 항목 name 으로 가는 클라이언트다(묶기와 무관 - 등록 · 제안이 아직 안 묶인 저장소에서 부른다).
func (a *App) clientForServer(name string) *Client {
	return newClientAt(a.sd, a.env, homeDir(a.env), ResolveEndpointForServer(a.env, homeDir(a.env), name), a.log)
}

// registerServerName 은 등록 · 제안이 갈 서버 항목 이름이다: --server, 비면 첫 서버. 설정에 서버가 없으면 빈 글이다.
func (a *App) registerServerName(given string) string {
	if name := strings.TrimSpace(given); name != "" {
		return name
	}
	path, _ := ConfigPath(a.env, homeDir(a.env))
	cfg, _, _ := LoadConfig(path)
	if len(cfg.Servers) > 0 {
		return cfg.Servers[0].Name
	}
	return ""
}

// runProjectRegister 는 `fd project register` 다: 서버에 등록(지문 대조)하고, 서버가 받았을 때만 이 기기의 묶기를 적는다. 서버가 거절하거나
// 못 닿으면 묶지 않는다 - 묶기는 「이 저장소의 요청을 그 서버의 그 프로젝트 키로 보낸다」는 뜻이라, 서버가 모르는 키로 묶으면 그 저장소의
// 세션이 미등록 키로 간다.
func (a *App) runProjectRegister(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("project register")
	server := fs.String("server", "", "등록할 서버 항목(비면 첫 서버)")
	as := fs.String("as", "", "서버에서 쓸 프로젝트 키(비면 주 저장소 디렉토리 이름)")
	suggest := fs.Bool("suggest", false, "등록하지 않고, 이 기기의 세션이 열렸던 워크트리 중 지금 디스크에 있는 것을 보여 준다")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	name := a.registerServerName(*server)
	// FD_URL 은 이 실행 한 번의 주소 덮기다 - 등록이 그 주소로 가는데 묶기는 서버 항목 이름으로 적히면 묶기가 등록하지 않은 서버를 가리킨다.
	if v, ok := a.env("FD_URL"); ok && strings.TrimSpace(v) != "" {
		fmt.Fprintln(out, "하지 않았다: FD_URL 이 있으면 등록 · 제안이 서버 항목이 아닌 그 주소로 간다 - FD_URL 을 지우고 --server <이름> 으로 고른다")
		return 1
	}
	if *suggest {
		return a.runProjectSuggest(ctx, name, out)
	}
	if a.proj.CommonDir == "" {
		fmt.Fprintf(out, "등록하지 않았다: 이 자리는 git 저장소가 아니다(%s)\n", clip(a.proj.Detail, 300))
		return 1
	}
	if name == "" {
		fmt.Fprintln(out, "등록하지 않았다: 설정에 서버 항목이 없다 - fd server add <이름> <주소> 나 fd login <주소> 로 먼저 만든다")
		return 1
	}
	project := strings.TrimSpace(*as)
	if project == "" {
		project = ProjectIDFromPath(a.proj.Path)
	}
	facts := readRepoFacts(a.proj.Path)
	if facts.RemoteWhy != "" {
		// 서버도 같은 규칙(judge.NormalizeRemote)으로 거절할 주소다 - 원문을 보내 거절받지 않고 여기서 멈춘다.
		fmt.Fprintf(out, "등록하지 않았다: origin %s\n", facts.RemoteWhy)
		return 1
	}
	switch {
	case facts.RootsWhy != "":
		fmt.Fprintf(out, "★ 뿌리 커밋을 못 읽어(%s) 원격 주소로만 맞댄다\n", facts.RootsWhy)
	case len(facts.Roots) == 0:
		fmt.Fprintln(out, "★ 커밋이 없는 저장소라 원격 주소로만 맞댄다")
	}

	cli := a.clientForServer(name)
	res, err := cli.Write(ctx, CmdProjectRegister, "/api/v1/projects", registerReq{
		Key: project, Fingerprint: facts.Roots, RemoteURL: facts.RemoteURL, DefaultBranch: facts.DefaultBranch,
	})
	if err == nil && !res.Sent {
		err = fmt.Errorf("%s", res.Reason)
	}
	if err != nil {
		fmt.Fprintf(out, "등록하지 않았다(묶기도 안 적었다) · 서버 %s: %s\n", name, registerFailure(err))
		return 1
	}
	var got service.RegisterProjectResult
	if uerr := json.Unmarshal(res.Body, &got); uerr != nil || strings.TrimSpace(got.Project) == "" {
		fmt.Fprintf(out, "등록 응답을 해석하지 못해 묶지 않았다: %v\n", uerr)
		return 1
	}
	path, _ := ConfigPath(a.env, homeDir(a.env))
	// 잠금 안에서 다시 읽은 설정에 묶기를 얹는다(UpdateConfig) - 서버 항목이 아직 있는지도 그 설정으로 본다.
	_, err = UpdateConfig(path, func(cfg *Config) error {
		if cfg.Server(name) < 0 {
			return fmt.Errorf("서버 항목 %s 가 그사이 설정에서 사라졌다", clip(name, 64))
		}
		// 새 묶기는 저장소 안 파일의 자동 첨부를 켠다(스펙 4.6.1 (가)) - 있던 묶기의 값은 BindRepo 가 둔다.
		*cfg = BindRepo(*cfg, RepoBinding{CommonDir: a.proj.CommonDir, Server: name, Project: got.Project, Fingerprint: facts.Roots, Attach: true})
		return nil
	})
	if err != nil {
		fmt.Fprintf(out, "서버에는 등록했지만 묶기를 저장하지 못했다: %v - 같은 명령을 다시 하면 된다(등록은 같은 지문이면 그대로 받는다)\n", err)
		return 1
	}
	how := "있던 프로젝트 · " + orDash(got.MatchedBy)
	if got.Created {
		how = "새로 만들었다"
	}
	fmt.Fprintf(out, "등록했다 · 서버 %s · 프로젝트 %s(%s) · 지문 루트 %d · 원격 %d\n", name, got.Project, how,
		len(got.Fingerprint.Roots), len(got.Fingerprint.Remotes))
	if got.Note != "" {
		fmt.Fprintln(out, "  "+got.Note)
	}
	fmt.Fprintf(out, "묶었다 · %s → 서버 %s - 이 저장소의 세션은 이제 이 서버의 %s 로 간다\n", a.proj.CommonDir, name, got.Project)
	return 0
}

// registerFailure 는 등록 실패의 사람 말이다: 서버 거절이면 사유와 안내, 그 밖은 오류 그대로.
func registerFailure(err error) string {
	var ae *APIError
	if errors.As(err, &ae) {
		msg := clip(orDash(ae.Message), 300)
		if ae.Guidance != "" {
			msg += " - " + clip(ae.Guidance, 300)
		}
		return msg
	}
	return clip(err.Error(), 300)
}

// suggestResp 는 GET /api/v1/worktrees/seen 의 응답이다.
type suggestResp struct {
	Worktrees []model.SeenWorktree `json:"worktrees"`
}

// runProjectSuggest 는 `fd project register --suggest` 다: 서버 원장에서 이 기기(기기 토큰의 기기 · 옛 machine id)의 세션이 열렸던 워크트리
// 중 지금 디스크에 있는 것을 보여 주기만 한다. **디스크를 훑지 않는다** - 서버가 아는 경로만 재고, 등록은 사람이 고른 것만 한다.
func (a *App) runProjectSuggest(ctx context.Context, name string, out io.Writer) int {
	if name == "" {
		fmt.Fprintln(out, "설정에 서버 항목이 없다 - fd server add <이름> <주소> 나 fd login <주소> 로 먼저 만든다")
		return 1
	}
	raw, err := a.clientForServer(name).ReadFresh(ctx, "/api/v1/worktrees/seen?machine="+url.QueryEscape(a.machine))
	if err != nil {
		fmt.Fprintf(out, "서버 %s 에서 이 기기의 워크트리를 읽지 못했다: %s\n", name, registerFailure(err))
		return 1
	}
	var resp suggestResp
	if err := json.Unmarshal(raw, &resp); err != nil {
		fmt.Fprintf(out, "응답 해석 실패: %v\n", err)
		return 1
	}
	shown := SuggestWorktrees(resp.Worktrees, func(p string) bool {
		fi, err := os.Stat(p)
		return err == nil && fi.IsDir()
	})
	if len(shown) == 0 {
		fmt.Fprintf(out, "서버 %s 가 아는 이 기기의 워크트리 중 지금 디스크에 있는 것이 없다(서버가 안 워크트리 %d개)\n", name, len(resp.Worktrees))
		return 0
	}
	fmt.Fprintf(out, "서버 %s 에서 이 기기의 세션이 열렸던 워크트리(지금 디스크에 있는 것 %d개) - 등록할 것만 그 자리에서 fd project register:\n", name, len(shown))
	for _, w := range shown {
		fmt.Fprintf(out, "  %s  (프로젝트 %s)\n", clip(w.Worktree, 300), clip(orDash(w.Project), 64))
	}
	return 0
}

// SuggestWorktrees 는 서버가 낸 워크트리 중 지금 있는 것(exists)만, 경로 순으로 겹치지 않게 낸다. 순수 함수다(exists 만 바깥을 본다).
func SuggestWorktrees(seen []model.SeenWorktree, exists func(string) bool) []model.SeenWorktree {
	var out []model.SeenWorktree
	dup := map[string]bool{}
	for _, w := range seen {
		p := strings.TrimSpace(w.Worktree)
		if p == "" || dup[p] || !filepath.IsAbs(p) || !exists(p) {
			continue
		}
		dup[p] = true
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Worktree < out[j].Worktree })
	return out
}

func (a *App) runProjectUnregister(args []string, out io.Writer) int {
	fs := newFlagSet("project unregister")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if a.proj.CommonDir == "" {
		fmt.Fprintf(out, "풀 묶기가 없다: 이 자리는 git 저장소가 아니다(%s)\n", clip(a.proj.Detail, 300))
		return 1
	}
	path, _ := ConfigPath(a.env, homeDir(a.env))
	errNotBound := errors.New("묶여 있지 않다")
	_, err := UpdateConfig(path, func(cfg *Config) error {
		next, ok := UnbindRepo(*cfg, a.proj.CommonDir)
		if !ok {
			return errNotBound
		}
		*cfg = next
		return nil
	})
	switch {
	case errors.Is(err, errNotBound):
		fmt.Fprintf(out, "이 저장소(%s)는 묶여 있지 않다\n", a.proj.CommonDir)
		return 0
	case err != nil:
		fmt.Fprintf(out, "묶기를 저장하지 못했다: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "묶기를 풀었다 · %s - 서버의 프로젝트는 그대로다(지우기는 관리자). 이 저장소의 요청은 첫 서버로 간다\n", a.proj.CommonDir)
	return 0
}
