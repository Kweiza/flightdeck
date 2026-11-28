package main

import (
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

// `fd project register` · `fd project unregister` - 저장소 하나(git 공통 디렉토리)를 설정의 서버 항목에 묶는 클라이언트 반쪽이다.
//
// ★ 지금 이 묶기가 바꾸는 것은 **요청이 갈 서버**뿐이다(Config.SelectServer). 프로젝트 id 를 정하는 규칙(resolveProject)은 그대로다 -
// 서버 쪽 등록(프로젝트 행 · 지문 대조)은 등록 단계의 몫이고, 그 단계가 묶기의 project · fingerprint 를 서버에 싣는다.

// BindRepo 는 저장소 묶기 하나를 넣거나 바꾼다. 순수 함수다(사본을 낸다). 같은 공통 디렉토리면 바꾸고 붙이기(attach) 값은 둔다.
func BindRepo(cfg Config, b RepoBinding) Config {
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

// RootCommits 는 `git rev-list --max-parents=0 HEAD` 출력을 저장소 지문으로 접는다. 순수 함수다(정렬 · 빈 줄 버림).
func RootCommits(out string) []string {
	var shas []string
	for _, l := range strings.Split(out, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			shas = append(shas, l)
		}
	}
	sort.Strings(shas)
	return shas
}

func (a *App) runProjectRegister(args []string, out io.Writer) int {
	fs := newFlagSet("project register")
	server := fs.String("server", "", "묶을 서버 항목(비면 첫 서버)")
	as := fs.String("as", "", "서버에서 쓸 프로젝트 이름(비면 주 저장소 디렉토리 이름)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if a.proj.CommonDir == "" {
		fmt.Fprintf(out, "묶지 않았다: 이 자리는 git 저장소가 아니다(%s)\n", clip(a.proj.Detail, 300))
		return 1
	}
	path, _ := ConfigPath(a.env, homeDir(a.env))
	name := strings.TrimSpace(*server)
	project := strings.TrimSpace(*as)
	if project == "" {
		project = ProjectIDFromPath(a.proj.Path)
	}
	var fp []string
	if o, err := gitOut(a.proj.Path, "rev-list", "--max-parents=0", "HEAD"); err == nil {
		fp = RootCommits(o)
	} else {
		fmt.Fprintf(out, "★ 뿌리 커밋을 못 읽어 지문 없이 묶는다(커밋이 없는 저장소일 수 있다): %s\n", clip(err.Error(), 200))
	}
	if fp == nil {
		fp = []string{}
	}
	// 잠금 안에서 다시 읽은 설정에 묶기를 얹는다(UpdateConfig) - 서버 항목이 있는지도 그 설정으로 본다.
	_, err := UpdateConfig(path, func(cfg *Config) error {
		if name == "" && len(cfg.Servers) > 0 {
			name = cfg.Servers[0].Name
		}
		if cfg.Server(name) < 0 {
			return fmt.Errorf("서버 항목 %s 가 설정에 없다 - fd login <url> 이나 fd setup --url 로 먼저 만든다", orDash(name))
		}
		*cfg = BindRepo(*cfg, RepoBinding{CommonDir: a.proj.CommonDir, Server: name, Project: project, Fingerprint: fp})
		return nil
	})
	if err != nil {
		fmt.Fprintf(out, "묶지 않았다: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "묶었다 · %s → 서버 %s · 프로젝트 %s · 지문 %d개\n", a.proj.CommonDir, name, project, len(fp))
	return 0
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
	fmt.Fprintf(out, "묶기를 풀었다 · %s - 요청은 첫 서버로 간다\n", a.proj.CommonDir)
	return 0
}
