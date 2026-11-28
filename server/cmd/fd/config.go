package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// 설정 — 서버 주소와 토큰. **채널 환경과 무관한 고정 자리에 둔다.**
//
// ★ 왜 상태 디렉토리가 아닌가. ResolveStateDir 은 CLAUDE_PLUGIN_DATA(훅·MCP 프로세스에만
// Claude Code 가 넣어 준다)와 XDG_STATE_HOME|~/.local/state(사용자 셸)로 **일부러 갈리게**
// 만든 축이다 — **응답 캐시**는 채널마다 따로여도 되기 때문이다. 받은 시각을 값과 같은
// 파일에 달고 다녀서(cache.go 의 CacheEntry.At) 갈린 사본이 각자 자기 시점의 참이다.
//
// ★ 이 주석은 **두 번** 틀렸다. 두 번 다 원인이 같다 — **부류를 너무 넓게 잡았다.**
//
//  1. 예전에는 "캐시·아웃박스는 채널마다 따로여도 된다"고 적었는데, 아웃박스는 설계 §7 이
//     "재생성 불가한 유일한 자산"이라 부른 것을 담는다. 가르는 축은 **열화 여부가 아니라
//     재생성 가능성**이고, 아웃박스는 그래서 고정 자리로 갔다(OutboxPath).
//  2. 그다음에는 "캐시"가 한 부류인 줄 알았는데, 그 안에 **응답 캐시**와 런처의
//     **바이너리 캐시**가 섞여 있었다. 둘 다 재생성은 가능하다. 그런데 바이너리는 exec 되고
//     나면 자기가 어느 판인지 안 말하고 답해서, 두 벌이 갈리면 하나가 최신인 척하는 옛
//     코드가 된다(2026-08-06 실측: 두 자리의 빌드 시각이 55분 어긋난 창에서 한 응답의
//     서버 축과 렌더 축이 갈렸다). 그래서 축이 둘로 넓어졌고(① 재생성 가능한가
//     ② 갈린 사본이 각자 옳은가 — 전문은 env.go 의 OutboxPath 주석), 바이너리 캐시도
//     고정 자리로 갔다(BinCacheDir). **이제 이 레포에서 "캐시"라고만 적으면 안 된다** —
//     응답 캐시인지 바이너리 캐시인지 밝혀 적는다.
//
// 서버 주소는 정반대 요구다: **같은 머신이면 어느 채널에서 물어도 같아야 한다.**
//
// 이 판정은 새 규칙이 아니다. MachineIDPath 가 이미 같은 이유로 같은 결론을 냈고
// (env.go 의 그 주석 — 파일이 두 벌이 돼 한 머신이 서로 다른 id 를 갖게 된 사고가 실재한다),
// 여기서는 그 규칙을 따를 뿐이다.

//
// ★ 판 2(설정 판 2): 서버가 여럿이고(servers[]) 저장소마다 어느 서버에 묶이는지(repos[])를 적는다. **토큰은 이 파일에 없다** -
// 서버마다 tokens/<서버 이름> 파일 하나에 그 토큰을 받은 주소(origin)와 함께 둔다(StoredToken). 설정은 보여 줘도 되고 토큰은 안 된다.
// 판 1(`{url, token}`)을 만나면 판 2 로 옮긴다(migrateConfigV1 - 원본은 지우기 전에 사본을 남기고, 다시 돌려도 같은 결과다).

// ConfigSchema 는 지금 설정 판이다.
const ConfigSchema = 2

// DefaultServerName 은 판 1 을 옮긴 서버 항목과 이름 없이 처음 로그인한 서버의 이름이다.
const DefaultServerName = "default"

// Config 는 파일에 저장되는 것 전부다. **작게 유지한다** — 파생 가능한 값(역할·도달성)은 여기 두지 않는다.
type Config struct {
	Schema  int           `json:"schema"`
	Servers []ServerEntry `json:"servers"`
	Repos   []RepoBinding `json:"repos"`

	// inline 은 판 1 을 옮기다 토큰 파일을 못 쓴 채 읽은 토큰이다(디스크는 판 1 그대로). 저장하지 않는다 - 이 실행만 쓴다.
	inline map[string]StoredToken
}

// ServerEntry 는 서버 하나다. 기기 id · 계정 · 기기 이름은 fd login 이 받은 표시 사실이다(정본은 서버다 - fd whoami 가 다시 묻는다).
type ServerEntry struct {
	Name        string   `json:"name"`
	URL         string   `json:"url,omitempty"`
	DeviceID    string   `json:"device_id,omitempty"`
	Account     string   `json:"account,omitempty"`
	DeviceName  string   `json:"device_name,omitempty"`
	AttachRoots []string `json:"attach_roots"`
}

// RepoBinding 은 저장소 하나(git 공통 디렉토리)를 서버의 프로젝트에 묶은 것이다(`fd project register` 의 클라이언트 반쪽).
type RepoBinding struct {
	CommonDir   string   `json:"common_dir"`
	Server      string   `json:"server"`
	Project     string   `json:"project"`
	Fingerprint []string `json:"fingerprint"`
	Attach      bool     `json:"attach"`
}

// configV1 은 옛 판이다.
type configV1 struct {
	URL   string `json:"url,omitempty"`
	Token string `json:"token,omitempty"`
}

// StoredToken 은 토큰 파일 하나다. Origin 은 그 토큰을 받은(또는 적어 넣은) 주소의 체계 · 호스트 · 포트다(OriginOf). 클라이언트는
// 요청 주소의 origin 이 이 값과 같을 때만 이 토큰을 싣는다 - 서버 이름 · 파일 이름으로 짝짓지 않는다.
type StoredToken struct {
	Origin string `json:"origin"`
	Token  string `json:"token"`
}

// Server 는 이름으로 찾은 서버 항목의 자리다. 없으면 -1 이다.
func (c *Config) Server(name string) int {
	for i := range c.Servers {
		if c.Servers[i].Name == name {
			return i
		}
	}
	return -1
}

// ServerForOrigin 은 그 origin 의 서버 항목 자리다. 없으면 -1 이다.
func (c *Config) ServerForOrigin(origin string) int {
	for i := range c.Servers {
		if o, ok := OriginOf(serverURL(c.Servers[i])); ok && o == origin {
			return i
		}
	}
	return -1
}

// Repo 는 그 공통 디렉토리의 묶기 자리다. 없으면 -1 이다.
func (c *Config) Repo(commonDir string) int {
	cd := filepath.Clean(strings.TrimSpace(commonDir))
	for i := range c.Repos {
		if filepath.Clean(c.Repos[i].CommonDir) == cd {
			return i
		}
	}
	return -1
}

// SelectServer 는 이 저장소(commonDir)의 요청이 갈 서버 항목 자리다. 순수 함수다. 묶기(repos[])가 있으면 그 서버, 없으면
// servers[0] 이다 - 프로젝트 등록 단계가 오기 전에는 묶기가 비어도 지금처럼 첫 서버로 보낸다(그 단계가 「미등록이면 안 보냄」을
// 켠다). 서버가 하나도 없으면 -1 이다. 묶기가 없는 서버 이름을 가리키면 첫 서버로 가고 사유를 낸다.
func (c *Config) SelectServer(commonDir string) (idx int, why string) {
	if strings.TrimSpace(commonDir) != "" {
		if r := c.Repo(commonDir); r >= 0 {
			if i := c.Server(c.Repos[r].Server); i >= 0 {
				return i, "이 저장소의 묶기(repos[]) → 서버 " + c.Servers[i].Name
			}
			if len(c.Servers) > 0 {
				return 0, "이 저장소의 묶기가 없는 서버 " + clip(c.Repos[r].Server, 40) + " 를 가리킨다 - 첫 서버로 보낸다"
			}
		}
	}
	if len(c.Servers) == 0 {
		return -1, ""
	}
	return 0, "첫 서버(servers[0])"
}

// serverURL 은 서버 항목의 주소다. 비었으면 기본 주소다(판 1 의 주소 없는 설정을 옮긴 항목).
func serverURL(s ServerEntry) string {
	if u := strings.TrimSpace(s.URL); u != "" {
		return u
	}
	return DefaultURL
}

// OriginOf 는 주소의 체계 · 호스트 · 포트다(소문자, 포트는 늘 적는다). 순수 함수다. 체계나 호스트가 없으면 거짓이다. 아웃박스 묶음의
// 서버 칸(OutboxBinding)도 이 값에 기준 경로를 붙인 것이다 - 꼴을 바꾸면 쌓인 줄의 묶음이 안 맞는다.
func OriginOf(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", false
	}
	return strings.ToLower(u.Scheme) + "://" + strings.ToLower(u.Hostname()) + ":" + originPort(u), true
}

// JudgeServerName 은 서버 이름이 쓸 만한가다. 순수 함수다. 이름은 토큰 파일 이름이 되므로 소문자 · 숫자 · `.` `_` `-` 만, 첫 글자는
// 소문자나 숫자다(경로 구분자 · `..` 가 못 들어간다).
func JudgeServerName(name string) error {
	if name == "" || len(name) > 64 {
		return errors.New("서버 이름은 1~64 자다")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		alnum := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if i == 0 && !alnum {
			return errors.New("서버 이름은 소문자나 숫자로 시작한다")
		}
		if !alnum && c != '.' && c != '_' && c != '-' {
			return errors.New("서버 이름에는 소문자 · 숫자 · . _ - 만 쓴다")
		}
	}
	return nil
}

// TokenPath 는 서버 하나의 토큰 파일 자리다. 설정 파일 옆 tokens/ 아래다.
func TokenPath(configPath, server string) string {
	return filepath.Join(filepath.Dir(configPath), "tokens", server)
}

// LoadToken 은 서버 하나의 토큰 파일을 읽는다. 없는 것은 오류가 아니다. 깨진 파일 · 넓은 권한은 경고다(값을 내되 사유를 함께).
// 경고에 토큰 값을 싣지 않는다.
func LoadToken(configPath, server string) (st StoredToken, found bool, warn string) {
	if JudgeServerName(server) != nil {
		return StoredToken{}, false, ""
	}
	path := TokenPath(configPath, server)
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return StoredToken{}, false, ""
		}
		return StoredToken{}, false, fmt.Sprintf("토큰 파일을 못 읽었다(%s): %s", clip(path, 200), clip(err.Error(), 200))
	}
	if fi, serr := os.Stat(path); serr == nil && fi.Mode().Perm()&0o077 != 0 {
		warn = fmt.Sprintf("토큰 파일 권한이 %04o 다(%s) - chmod 600 %s", fi.Mode().Perm(), clip(path, 200), clip(path, 200))
	}
	if uerr := json.Unmarshal(b, &st); uerr != nil || strings.TrimSpace(st.Token) == "" {
		return StoredToken{}, false, fmt.Sprintf("토큰 파일을 해석하지 못했다(%s) - 이번 실행은 그 토큰 없이 간다", clip(path, 200))
	}
	st.Token, st.Origin = strings.TrimSpace(st.Token), strings.TrimSpace(st.Origin)
	return st, true, warn
}

// SaveToken 은 서버 하나의 토큰 파일을 원자적으로 쓴다(디렉토리 0700 · 파일 0600).
func SaveToken(configPath, server string, st StoredToken) error {
	if err := JudgeServerName(server); err != nil {
		return err
	}
	buf, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("토큰 직렬화 실패: %w", err)
	}
	return writeFileAtomic(TokenPath(configPath, server), append(buf, '\n'))
}

// RemoveToken 은 서버 하나의 토큰 파일을 지운다. 없으면 아무것도 안 한다.
func RemoveToken(configPath, server string) error {
	if err := JudgeServerName(server); err != nil {
		return err
	}
	if err := os.Remove(TokenPath(configPath, server)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("토큰 파일을 못 지웠다: %w", err)
	}
	return nil
}

// storedToken 은 서버 하나의 토큰이다 - 이 실행이 옮기다 못 쓴 판 1 토큰(inline)이 있으면 그것, 아니면 토큰 파일.
func (c *Config) storedToken(configPath, server string) (StoredToken, bool, string) {
	if st, ok := c.inline[server]; ok {
		return st, true, ""
	}
	return LoadToken(configPath, server)
}

// writeFileAtomic 은 0600 파일 하나를 원자적으로 쓴다(디렉토리 0700). 임시 파일 이름은 호출마다 다르다 - 여러 채널이 같은 순간
// 같은 파일을 쓸 수 있고(판 1 옮기기는 읽는 자리에서 돈다), 고정 임시 이름이면 두 쓰기가 한 임시 파일에서 섞인다.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("디렉토리를 못 만들었다(%s): %w", clip(dir, 200), err)
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("임시 파일을 못 만들었다(%s): %w", clip(dir, 200), err)
	}
	tmp := f.Name()
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(tmp, 0o600)
	}
	if werr != nil {
		os.Remove(tmp)
		return fmt.Errorf("못 썼다(%s): %w", clip(tmp, 200), werr)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("제자리에 못 놨다(%s): %w", clip(path, 200), err)
	}
	return nil
}

// LoadConfig 는 설정 하나를 읽는다. **없는 것은 오류가 아니다**(아직 설정 안 한 것뿐이다).
//
// ★ 깨진 파일에 죽지 않는다. 오타 하나로 모든 fd 호출이 멈추면 그쪽이 더 나쁘다.
// 다만 **조용히 넘어가지도 않는다** — 사유를 warn 으로 올려 fd doctor 가 찍게 한다.
// (값, 출처, 경고) 셋을 내는 이 모양은 MachineID 가 이미 쓰는 것이다.
//
// ★ 판 1 이면 그 자리에서 판 2 로 옮긴다(migrateConfigV1). 옮기기를 못 끝내도 값은 낸다 - 판 1 의 뜻 그대로(첫 서버 + 그 토큰).
func LoadConfig(path string) (cfg Config, found bool, warn string) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Config{Schema: ConfigSchema}, false, ""
		}
		return Config{Schema: ConfigSchema}, false, fmt.Sprintf("설정 파일을 못 읽었다(%s): %s", clip(path, 200), clip(err.Error(), 200))
	}
	if fi, serr := os.Stat(path); serr == nil {
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			warn = fmt.Sprintf("설정 파일 권한이 %04o 다(%s) — chmod 600 %s", perm, clip(path, 200), clip(path, 200))
		}
	}
	var probe struct {
		Schema int `json:"schema"`
	}
	if uerr := json.Unmarshal(b, &probe); uerr != nil {
		return Config{Schema: ConfigSchema}, false, fmt.Sprintf("설정 파일 config.json 을 해석하지 못했다(%s): %s — "+
			"이번 실행은 환경변수와 기본값으로 간다", clip(path, 200), clip(uerr.Error(), 200))
	}
	switch probe.Schema {
	case 0, 1:
		var v1 configV1
		_ = json.Unmarshal(b, &v1) // probe 가 이미 JSON 객체임을 봤다 - 칸 꼴이 틀리면 빈 값이다
		cfg, mwarn := migrateConfigV1(path, b, v1)
		return cfg, true, joinWarn(warn, mwarn)
	case ConfigSchema:
		if uerr := json.Unmarshal(b, &cfg); uerr != nil {
			return Config{Schema: ConfigSchema}, false, fmt.Sprintf("설정 파일 config.json 을 해석하지 못했다(%s): %s — "+
				"이번 실행은 환경변수와 기본값으로 간다", clip(path, 200), clip(uerr.Error(), 200))
		}
		for i := range cfg.Servers {
			cfg.Servers[i].URL = strings.TrimRight(strings.TrimSpace(cfg.Servers[i].URL), "/")
		}
		return cfg, true, warn
	}
	return Config{Schema: ConfigSchema}, false, fmt.Sprintf("설정 파일 config.json 의 판(schema %d)을 이 fd 가 모른다(%s) - "+
		"fd 를 갱신해라. 이번 실행은 환경변수와 기본값으로 간다", probe.Schema, clip(path, 200))
}

func joinWarn(a, b string) string {
	return strings.TrimSpace(strings.TrimSpace(a) + " " + strings.TrimSpace(b))
}

// ConfigV1Backup 은 판 1 원본의 사본 자리다.
func ConfigV1Backup(path string) string { return path + ".v1.bak" }

// ConvertConfigV1 은 판 1 의 뜻을 판 2 로 옮긴 값이다. 순수 함수다. 주소나 토큰이 있으면 첫 서버(default) 하나가 되고, 토큰은 그
// 주소(없으면 기본 주소)의 origin 에 묶는다. 저장소 묶기는 비어 시작한다(자동 등록 없음).
func ConvertConfigV1(v1 configV1) (Config, *StoredToken) {
	cfg := Config{Schema: ConfigSchema, Servers: []ServerEntry{}, Repos: []RepoBinding{}}
	u, tok := strings.TrimRight(strings.TrimSpace(v1.URL), "/"), strings.TrimSpace(v1.Token)
	if u == "" && tok == "" {
		return cfg, nil
	}
	cfg.Servers = append(cfg.Servers, ServerEntry{Name: DefaultServerName, URL: u, AttachRoots: []string{}})
	if tok == "" {
		return cfg, nil
	}
	origin, _ := OriginOf(serverURL(cfg.Servers[0]))
	return cfg, &StoredToken{Origin: origin, Token: tok}
}

// migrateConfigV1 은 판 1 파일(raw)을 판 2 로 옮긴다. 순서가 계약이다 - 어느 단계에서 멈춰도 다시 돌리면 같은 결과다:
//
//  1. 토큰 파일(tokens/default)을 쓴다. 이미 있고 **다른 값이면 멈춘다** - 다른 채널이 그새 fd login 으로 새 토큰을 받은 뒤의
//     낡은 읽기일 수 있다. 그 토큰을 판 1 의 옛 토큰으로 덮지 않는다.
//  2. 원본 사본(config.json.v1.bak)을 쓴다. 같은 내용이 이미 있으면 건너뛰고, 다른 내용이 있으면 지문을 붙인 이름으로 둔다(앞선
//     사본을 덮지 않는다).
//  3. 판 2 를 제자리에 원자적으로 쓴다. 원본은 여기서 처음 사라진다 - 그 전에 1 · 2 가 끝났다.
//
// 못 끝내면 디스크는 판 1 그대로이고, 이번 실행은 옮긴 뜻(토큰은 inline)으로 간다.
func migrateConfigV1(path string, raw []byte, v1 configV1) (Config, string) {
	cfg, tok := ConvertConfigV1(v1)
	keep := func(why string) (Config, string) {
		if tok != nil {
			cfg.inline = map[string]StoredToken{DefaultServerName: *tok}
		}
		return cfg, "설정 판 1 을 판 2 로 못 옮겼다(" + why + ") - 이번 실행은 판 1 의 뜻 그대로 간다"
	}
	if tok != nil {
		cur, found, _ := LoadToken(path, DefaultServerName)
		switch {
		case found && cur != *tok:
			return keep("토큰 파일 " + TokenPath(path, DefaultServerName) + " 이 이미 다른 토큰을 담고 있다 - 덮지 않는다")
		case !found:
			if err := SaveToken(path, DefaultServerName, *tok); err != nil {
				return keep(clip(err.Error(), 200))
			}
		}
	}
	if err := writeBackupOnce(ConfigV1Backup(path), raw); err != nil {
		return keep(clip(err.Error(), 200))
	}
	if err := SaveConfig(path, cfg); err != nil {
		return keep(clip(err.Error(), 200))
	}
	return cfg, ""
}

// writeBackupOnce 는 사본 하나를 남긴다. 같은 내용이 이미 있으면 아무것도 안 하고, 다른 내용이 있으면 내용 지문을 붙인 이름으로 쓴다.
func writeBackupOnce(path string, raw []byte) error {
	if cur, err := os.ReadFile(path); err == nil {
		if bytes.Equal(cur, raw) {
			return nil
		}
		sum := sha256.Sum256(raw)
		path = strings.TrimSuffix(path, ".bak") + "." + hex.EncodeToString(sum[:4]) + ".bak"
		if cur, err := os.ReadFile(path); err == nil && bytes.Equal(cur, raw) {
			return nil
		}
	}
	return writeFileAtomic(path, raw)
}

// SaveConfig 는 설정(판 2)을 원자적으로 쓴다. 0600 이다.
//
// 원자 교체인 이유: 다른 채널이 같은 순간 이 파일을 읽고 있을 수 있다.
// 부분 기록된 JSON 은 다음 읽기에서 "해석 실패"가 되고, 그러면 방금 설정한 사람이
// 자기가 무엇을 잘못했는지 모른 채 경고를 본다.
func SaveConfig(path string, cfg Config) error {
	cfg.Schema = ConfigSchema
	if cfg.Servers == nil {
		cfg.Servers = []ServerEntry{}
	}
	if cfg.Repos == nil {
		cfg.Repos = []RepoBinding{}
	}
	for i := range cfg.Servers {
		if cfg.Servers[i].AttachRoots == nil {
			cfg.Servers[i].AttachRoots = []string{}
		}
	}
	buf, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("설정 직렬화 실패: %w", err)
	}
	if err := writeFileAtomic(path, append(buf, '\n')); err != nil {
		return fmt.Errorf("설정을 저장하지 못했다: %w", err)
	}
	return nil
}

// ResolveEndpoint 는 이번 실행이 쓸 주소·토큰을 정한다(저장소 묶기 없이 - 첫 서버). ResolveEndpointFor 를 보라.
func ResolveEndpoint(get func(string) (string, bool), home string) Endpoint {
	return ResolveEndpointFor(get, home, "")
}

// ResolveEndpointFor 는 저장소(commonDir, git 공통 디렉토리 - 비면 묶기 없음)의 요청이 쓸 주소·토큰을 정한다.
//
// 주소: **FD_URL > 이 저장소가 묶인 서버(없으면 첫 서버)의 주소 > 기본값.** 기본값은 이 머신의 서버 설정(FD_ADDR · FD_TLS)에서
// 고른다(LocalServerURL) - 서버와 같은 환경을 받는 헬스체크가 서버가 실제로 듣는 체계 · 포트를 친다.
//
// 토큰: **FD_TOKEN > 요청 주소의 origin 과 같은 origin 에서 받은 저장된 토큰 > 없음.**
//
// ★ 저장된 토큰은 origin 으로만 짝짓는다(설계 「다중 서버」). 앞선 판은 주소만 FD_URL 로 덮고 토큰은 파일에서 가져왔다 - 셸에 남은
// FD_URL 하나가 기기 토큰을 다른 호스트로 실어 보냈다. 이제 FD_URL 이 어느 서버 항목의 origin 과도 안 맞으면 FD_TOKEN 이 함께 있을
// 때만 그것을 싣고, 아니면 무토큰으로 보내 401 을 받는다. FD_URL · FD_TOKEN 은 「이 실행 한 번의 덮어쓰기」다.
func ResolveEndpointFor(get func(string) (string, bool), home, commonDir string) Endpoint {
	path, _ := ConfigPath(get, home)
	cfg, _, warn := LoadConfig(path)

	ep := Endpoint{Warn: warn}
	ep.URL, ep.URLSource, ep.PinCert = LocalServerURL(get)
	sel, why := cfg.SelectServer(commonDir)
	if sel >= 0 {
		ep.Server = cfg.Servers[sel].Name
		if u := cfg.Servers[sel].URL; u != "" {
			ep.URL, ep.URLSource, ep.PinCert = u, "config.json 서버 "+ep.Server+" · "+why+" ("+clip(path, 200)+")", ""
		}
	}
	if v, ok := get("FD_URL"); ok && strings.TrimSpace(v) != "" {
		ep.URL, ep.URLSource, ep.PinCert = strings.TrimRight(strings.TrimSpace(v), "/"), "FD_URL 환경변수", ""
	}

	ep.TokenSource = "없음 - 서버가 토큰 없이 도는 전환 단계일 때만 통한다(루프백도 같다)"
	if v, ok := get("FD_TOKEN"); ok && strings.TrimSpace(v) != "" {
		ep.Token, ep.TokenSource = strings.TrimSpace(v), "FD_TOKEN 환경변수"
		return ep
	}
	origin, ok := OriginOf(ep.URL)
	if !ok {
		return ep
	}
	if i := cfg.ServerForOrigin(origin); i >= 0 {
		name := cfg.Servers[i].Name
		st, found, twarn := cfg.storedToken(path, name)
		ep.Warn = joinWarn(ep.Warn, twarn)
		switch {
		case found && st.Origin == origin:
			ep.Token, ep.TokenServer = st.Token, name
			ep.TokenSource = "토큰 파일 " + TokenPath(path, name) + " (" + origin + " 에서 받은 것)"
		case found:
			ep.TokenSource = "없음 - 서버 " + name + " 의 토큰은 다른 주소(" + clip(st.Origin, 120) + ")에서 받은 것이라 " +
				origin + " 에는 안 싣는다"
		}
		return ep
	}
	if sel >= 0 {
		ep.TokenSource = "없음 - 요청 주소(" + origin + ")가 어느 서버 항목의 주소와도 안 맞아 저장된 토큰을 안 싣는다(FD_URL 로 덮었으면 FD_TOKEN 도 함께 줘라)"
	}
	return ep
}

// Endpoint 는 이번 실행이 실제로 쓸 좌표와 **그것을 어디서 읽었는지**다.
//
// 출처를 함께 나르는 이유: 값이 예상과 다를 때 "왜 저 주소인가"에 답할 자리가 필요하다.
// fd doctor 가 이것을 찍는다 — machineSrc 가 이미 그 선례다.
type Endpoint struct {
	URL         string
	Token       string
	URLSource   string
	TokenSource string
	Warn        string // 설정을 못 읽었거나 권한이 이상할 때. 비어 있을 수 있다
	// PinCert 는 주소를 이 머신의 서버 설정에서 골랐고 그 서버가 FD_TLS=files 일 때의 서버 인증서 경로다(LocalServerURL).
	// 이때만 그 인증서를 신뢰 앵커로 쓴다 - 사람이 적은 주소(config.json · FD_URL)는 기본 신뢰로 검증한다.
	PinCert string
	// Server 는 주소를 고른 서버 항목의 이름이다(없으면 빈 글 - 기본값 · FD_URL 만으로 정했다).
	Server string
	// TokenServer 는 실은 저장된 토큰의 서버 항목 이름이다(FD_TOKEN · 무토큰이면 빈 글).
	TokenServer string
}

// ConfigPath 는 설정 파일 자리를 고른다. 순수 함수다.
//
// FD_STATE_DIR 만 존중한다 — 그것은 채널이 아니라 **사람이** 명시 지정하는 축이라
// 프로세스마다 갈리지 않고, 시험이 진짜 홈을 건드리지 않게 막는 유일한 자리이기도 하다
// (MachineIDPath 가 같은 예외를 같은 이유로 둔다).
func ConfigPath(get func(string) (string, bool), home string) (path, source string) {
	if v, ok := get("FD_STATE_DIR"); ok && strings.TrimSpace(v) != "" {
		return filepath.Join(filepath.Clean(strings.TrimSpace(v)), "config.json"), "FD_STATE_DIR (명시 지정)"
	}
	if strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".flightdeck", "config.json"), "~/.flightdeck — 채널 환경과 무관한 고정 자리"
	}
	return filepath.Join(os.TempDir(), "flightdeck", "config.json"),
		"임시 디렉토리 — HOME 이 없다. 재부팅하면 설정이 사라진다"
}

// SetupSave 는 `fd setup --url/--token/--clear-token` 이 쓸 것이다(PlanSetupSave). 대상은 첫 서버 항목과 그 토큰 파일이다.
type SetupSave struct {
	Config      Config
	Server      int
	Token       *StoredToken
	RemoveToken bool
	// Changed 는 이번 저장이 요청에 실릴 자격증명(주소 · 토큰)을 바꾸는가다 - 참이면 자격증명 관문(credentialSwitch)을 먼저 지난다.
	Changed    bool
	TokenLabel string
}

// PlanSetupSave 는 첫 서버 항목에 주소 · 토큰을 정하는 계획이다. 순수 계산이다(토큰 파일을 읽기만 한다). 서버 항목이 없으면 default
// 하나를 만든다. 토큰은 그 서버 주소의 origin 에 묶는다 - 주소만 바꾸면 옛 토큰은 옛 origin 에 묶인 채 남아 새 주소로 안 실린다.
func PlanSetupSave(cfg Config, path, setURL, setToken string, clear bool) (SetupSave, error) {
	if len(cfg.Servers) == 0 {
		cfg.Servers = []ServerEntry{{Name: DefaultServerName, AttachRoots: []string{}}}
	}
	cfg.Servers = append([]ServerEntry(nil), cfg.Servers...)
	p := SetupSave{Config: cfg, Server: 0}
	srv := &p.Config.Servers[0]
	oldURL := serverURL(*srv)
	if v := strings.TrimRight(strings.TrimSpace(setURL), "/"); v != "" {
		srv.URL = v
	}
	origin, ok := OriginOf(serverURL(*srv))
	if !ok {
		return SetupSave{}, fmt.Errorf("서버 주소 %q 에서 체계 · 호스트를 못 읽었다(예: https://fd.example.internal:7420)", clip(srv.URL, 120))
	}
	p.Changed = serverURL(*srv) != oldURL
	cur, found, _ := cfg.storedToken(path, srv.Name)
	switch {
	case clear:
		p.RemoveToken, p.TokenLabel = true, "지웠다"
		p.Changed = p.Changed || found
	case strings.TrimSpace(setToken) != "":
		p.Token = &StoredToken{Origin: origin, Token: strings.TrimSpace(setToken)}
		p.Changed = p.Changed || !found || cur != *p.Token
		p.TokenLabel = "설정됨 (" + origin + " 에 묶음)"
	case found && cur.Origin == origin:
		p.TokenLabel = "설정됨 (" + origin + " 에 묶음)"
	case found:
		p.TokenLabel = "있지만 다른 주소(" + clip(cur.Origin, 120) + ")에서 받은 것이라 이 서버에는 안 싣는다 - fd login 이나 --token 으로 다시 넣어라"
	default:
		p.TokenLabel = "없음"
	}
	return p, nil
}

// Apply 는 계획을 디스크에 쓴다. 토큰 파일을 먼저 쓴다 - 설정 쓰기가 실패해도 토큰은 자기 origin 에만 실리니 옛 주소로 새지 않는다.
func (p SetupSave) Apply(path string) error {
	name := p.Config.Servers[p.Server].Name
	switch {
	case p.RemoveToken:
		if err := RemoveToken(path, name); err != nil {
			return err
		}
	case p.Token != nil:
		if err := SaveToken(path, name, *p.Token); err != nil {
			return err
		}
	}
	return SaveConfig(path, p.Config)
}
