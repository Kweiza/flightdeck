package main

import (
	"context"
	"fmt"
	"io"
	"strings"
)

// `fd server add|ls|rm` - 이 기기의 서버 항목(servers[])을 사람이 보고 고친다(스펙 「다중 서버」). 토큰은 여기서 다루지 않는다: 받기는
// `fd login`, 거두기(서버에서 철회 + 토큰 파일 지우기)는 `fd logout` 이다.

// AddServer 는 서버 항목 name(주소 rawURL)을 더한 설정이다. 순수 함수다(사본을 낸다). 이름 꼴 · 주소 꼴 · 이름 겹침을 여기서 거절하고,
// 같은 주소의 두 항목은 쓰기의 판정(JudgeServerEntries)이 거절한다.
func AddServer(cfg Config, name, rawURL string) (Config, error) {
	if err := JudgeServerName(name); err != nil {
		return cfg, err
	}
	u := strings.TrimRight(strings.TrimSpace(rawURL), "/")
	if _, ok := OriginOf(u); !ok || !(strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://")) {
		return cfg, fmt.Errorf("서버 주소 %q 를 못 읽었다 - http(s)://호스트[:포트] 꼴로 준다", clip(rawURL, 200))
	}
	if cfg.Server(name) >= 0 {
		return cfg, fmt.Errorf("서버 항목 %s 가 이미 있다", name)
	}
	cfg.Servers = append(append([]ServerEntry(nil), cfg.Servers...), ServerEntry{Name: name, URL: u, AttachRoots: []string{}})
	return cfg, nil
}

// RemoveServer 는 서버 항목 name 을 뺀 설정이다. 순수 함수다(사본을 낸다). 거절: 항목이 없다 · 그 항목에 묶인 저장소가 있다(묶기가 없는
// 서버를 가리키면 그 저장소는 아무 데도 안 보낸다 - 먼저 풀거나 다시 묶는다) · 그 항목에 저장된 토큰이 있다(hasToken - 서버에 살아 있는
// 기기 토큰을 남긴 채 잊지 않게, `fd logout --server` 가 철회하고 지운다). 첫 항목이 빠지면 다음 항목이 기본 서버가 되고, 남은 항목이 없으면
// config.json 의 거울 칸(주소 · 공용 토큰)도 비운다 - 비우지 않으면 다음 읽기가 그 칸으로 기본 항목을 되살린다(ComposeConfig).
func RemoveServer(cfg Config, name string, hasToken bool) (Config, error) {
	i := cfg.Server(name)
	if i < 0 {
		return cfg, fmt.Errorf("서버 항목 %s 가 없다", clip(orDash(name), 64))
	}
	var bound []string
	for _, r := range cfg.Repos {
		if r.Server == name {
			bound = append(bound, r.CommonDir)
		}
	}
	if len(bound) > 0 {
		return cfg, fmt.Errorf("서버 항목 %s 에 묶인 저장소가 %d개다(%s) - 그 저장소에서 fd project unregister 로 먼저 푼다",
			name, len(bound), clip(strings.Join(bound, ", "), 300))
	}
	if hasToken {
		return cfg, fmt.Errorf("서버 항목 %s 에 저장된 토큰이 있다 - fd logout --server %s 로 서버에서 철회하고 지운 뒤 뺀다", name, name)
	}
	cfg.Servers = append(append([]ServerEntry(nil), cfg.Servers[:i]...), cfg.Servers[i+1:]...)
	if len(cfg.Servers) == 0 {
		cfg.URL, cfg.Token = "", ""
	}
	return cfg, nil
}

// runServer 는 `fd server <add|ls|rm>` 다.
func (a *App) runServer(_ context.Context, args []string, out io.Writer) int {
	const help = "fd server ls  - 이 기기의 서버 항목(첫 항목이 묶기 없는 저장소의 기본 서버)\n" +
		"  fd server add <이름> <주소>  - 서버 항목을 더한다(토큰은 fd login --name <이름> <주소>)\n" +
		"  fd server rm <이름>  - 서버 항목을 뺀다(묶인 저장소 · 저장된 토큰이 없을 때만)"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(out, "server 하위 명령을 줘라:\n  "+help)
		return 2
	}
	path, _ := ConfigPath(a.env, homeDir(a.env))
	switch args[0] {
	case "ls":
		cfg, _, warn := LoadConfig(path)
		if warn != "" {
			fmt.Fprintln(out, "★ "+warn)
		}
		fmt.Fprint(out, RenderServers(cfg, func(name string) bool { return cfg.HasStoredToken(path, name) }))
		return 0
	case "add":
		if len(args) != 3 {
			fmt.Fprintln(out, "쓰는 법: fd server add <이름> <주소>")
			return 2
		}
		if _, err := UpdateConfig(path, func(cfg *Config) error {
			next, err := AddServer(*cfg, args[1], args[2])
			*cfg = next
			return err
		}); err != nil {
			fmt.Fprintf(out, "더하지 않았다: %v\n", err)
			return 1
		}
		fmt.Fprintf(out, "서버 항목 %s 를 더했다 - 토큰은 fd login --name %s %s 로 받는다\n", args[1], args[1], strings.TrimSpace(args[2]))
		return 0
	case "rm":
		if len(args) != 2 {
			fmt.Fprintln(out, "쓰는 법: fd server rm <이름>")
			return 2
		}
		if _, err := UpdateConfig(path, func(cfg *Config) error {
			next, err := RemoveServer(*cfg, args[1], cfg.HasStoredToken(path, args[1]))
			*cfg = next
			return err
		}); err != nil {
			fmt.Fprintf(out, "빼지 않았다: %v\n", err)
			return 1
		}
		fmt.Fprintf(out, "서버 항목 %s 를 뺐다\n", args[1])
		return 0
	default:
		fmt.Fprintf(out, "모르는 server 하위 명령: %s\n  %s\n", clip(args[0], 40), help)
		return 2
	}
}

// RenderServers 는 `fd server ls` 의 글이다. 순수 함수다(토큰 유무는 hasToken 이 잰다 - 토큰 값은 안 낸다).
func RenderServers(cfg Config, hasToken func(string) bool) string {
	if len(cfg.Servers) == 0 {
		return "서버 항목이 없다 - fd login <주소> 나 fd server add <이름> <주소> 로 만든다\n"
	}
	var b strings.Builder
	for i, s := range cfg.Servers {
		repos := 0
		for _, r := range cfg.Repos {
			if r.Server == s.Name {
				repos++
			}
		}
		tok := "토큰 없음"
		if hasToken(s.Name) {
			tok = "토큰 있음"
		}
		head := ""
		if i == 0 {
			head = " (기본)"
		}
		fmt.Fprintf(&b, "%s%s  %s  계정 %s · 기기 %s · %s · 묶인 저장소 %d\n", s.Name, head, serverURL(s),
			orDash(s.Account), orDash(s.DeviceName), tok, repos)
	}
	return b.String()
}
