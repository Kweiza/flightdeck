package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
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
// ★ 판 2(설정 판 2): 서버가 여럿이고(servers[]) 저장소마다 어느 서버에 묶이는지(repos[])를 적는다. 서버마다 토큰은 tokens/<서버 이름>
// 파일 하나에 그 토큰을 받은 주소(origin)와 함께 둔다(StoredToken).
//
// ★ 판 1 과 같은 파일을 함께 읽는다(호환 거울). 판 1(`{url, token}`)은 **읽는 자리에서 옮기지 않는다** - 판 1 꼴을 그대로 servers[0]
// 하나로 본다(ConvertConfigV1). 판 2 로 쓰는 일(fd login · fd project register · fd setup)이 생겨도 맨 위 url · token 칸은 지우지 않고
// 남긴다(Config.URL · Config.Token). 옛 판 fd · 보드는 그 두 칸만 읽고 모르는 칸(servers[] · repos[])은 무시하므로, 새 판 바이너리가 한 번
// 돌아도 재기동한 옛 MCP · 훅 · 요청마다 다시 읽는 옛 보드가 계속 같은 주소 · 토큰을 본다. 앞선 판은 읽는 자리에서 판 2 로 옮기며 그
// 두 칸을 지웠다 - 새 판이 한 번 읽기만 해도 옛 판 리더가 기본 주소 · 무토큰으로 떨어졌고, 바이너리를 내려도 되돌아오지 않았다.
// 거울의 토큰(공용 토큰)은 사람이 명시 명령(fd setup --token · --clear-token · --url)으로만 바꾸거나 지운다.
// 옛 판 fd setup 이 이 파일을 판 1 로 다시 써도(servers[] · repos[] 가 사라진다) 새 판은 그 판 1 을 servers[0] 으로 읽는다 - 깨지지 않는다.
//
// ★ 쓰기는 모두 같은 잠금 아래서 다시 읽고 고쳐 쓴다(UpdateConfig). 원자 교체(writeFileAtomic)는 파일 하나의 찢김만 막는다 - 두
// 채널이 같은 순간 읽고 고쳐 쓰면 늦은 쪽이 그사이 쓴 것을 옛 스냅숏으로 덮는다.

// ConfigSchema 는 지금 설정 판이다.
const ConfigSchema = 2

// DefaultServerName 은 판 1 을 본 서버 항목과 이름 없이 처음 로그인한 서버의 이름이다.
const DefaultServerName = "default"

// Config 는 파일에 저장되는 것 전부다. **작게 유지한다** — 파생 가능한 값(역할·도달성)은 여기 두지 않는다.
type Config struct {
	Schema  int           `json:"schema"`
	Servers []ServerEntry `json:"servers"`
	Repos   []RepoBinding `json:"repos"`
	// URL · Token 은 판 1 의 두 칸이다(호환 거울 - 옛 판 리더가 읽는다). 새 판은 Token 을 servers[0] 의 토큰 파일이 없을 때만, 그리고
	// URL 의 origin 으로 가는 요청에만 싣는다(mirrorToken). SaveConfig 가 URL 을 servers[0] 의 주소로 맞춘다(syncMirror).
	URL   string `json:"url,omitempty"`
	Token string `json:"token,omitempty"`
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

// StoredToken 은 토큰 하나다. Origin 은 그 토큰을 받은(또는 적어 넣은) 주소의 체계 · 호스트 · 포트다(OriginOf). 클라이언트는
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

// ServersForOrigin 은 그 origin 의 서버 항목 자리 전부다. 등록이 같은 origin 의 두 번째 항목을 거절하므로(JudgeServerEntries) 손으로
// 고친 설정이 아니면 많아야 하나다.
func (c *Config) ServersForOrigin(origin string) []int {
	var out []int
	for i := range c.Servers {
		if o, ok := OriginOf(serverURL(c.Servers[i])); ok && o == origin {
			out = append(out, i)
		}
	}
	return out
}

// JudgeServerEntries 는 서버 항목들이 쓸 만한가다. 순수 함수다. 이름이 겹치거나 같은 origin 의 항목이 둘이면 거절한다 - 같은 origin 에
// 이름 · 계정이 둘이면 어느 항목의 토큰을 실을지가 그 origin 하나로는 안 갈린다(앞선 판은 첫 항목의 토큰을 다른 항목에 묶인 저장소에도
// 실었다).
func JudgeServerEntries(servers []ServerEntry) error {
	names, origins := map[string]bool{}, map[string]string{}
	for _, s := range servers {
		if names[s.Name] {
			return fmt.Errorf("서버 항목 이름 %s 가 둘이다", clip(s.Name, 64))
		}
		names[s.Name] = true
		if o, ok := OriginOf(serverURL(s)); ok {
			if prev, dup := origins[o]; dup {
				return fmt.Errorf("서버 항목 %s 와 %s 가 같은 주소(%s)다 - 한 주소에는 항목 하나만 둔다(계정을 바꾸려면 그 항목으로 fd login 을 다시 한다)",
					clip(prev, 64), clip(s.Name, 64), o)
			}
			origins[o] = s.Name
		}
	}
	return nil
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
// servers[0] 이다 - 프로젝트 등록 단계가 오기 전에는 묶기가 비어도 첫 서버로 보낸다(그 단계가 「미등록이면 안 보냄」을 켠다). 서버가
// 하나도 없으면 -1 이다.
//
// ★ 묶기가 없는 서버 이름을 가리키면(설정을 손으로 고쳤다) **첫 서버로 보내지 않는다** - -1 과 거절 사유(refuse)를 낸다. 사람이 이
// 저장소를 다른 서버에 묶겠다고 적었는데 그 판단을 첫 서버에 보내면 묶기의 뜻을 말없이 뒤집는다.
func (c *Config) SelectServer(commonDir string) (idx int, why, refuse string) {
	if strings.TrimSpace(commonDir) != "" {
		if r := c.Repo(commonDir); r >= 0 {
			if i := c.Server(c.Repos[r].Server); i >= 0 {
				return i, "이 저장소의 묶기(repos[]) → 서버 " + c.Servers[i].Name, ""
			}
			return -1, "", "이 저장소(" + clip(c.Repos[r].CommonDir, 200) + ")의 묶기가 설정에 없는 서버 " + clip(c.Repos[r].Server, 64) +
				" 를 가리킨다 - 다른 서버로 보내지 않는다. fd project register --server <이름> 으로 다시 묶거나 fd project unregister 로 푼다"
		}
	}
	if len(c.Servers) == 0 {
		return -1, "", ""
	}
	return 0, "첫 서버(servers[0])", ""
}

// serverURL 은 서버 항목의 주소다. 비었으면 기본 주소다(판 1 의 주소 없는 설정을 본 항목).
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

// mirrorToken 은 거울 칸(Config.Token, 판 1 의 공용 토큰)을 servers[0] 의 토큰으로 본 것이다. 그 토큰은 거울 주소(Config.URL, 비면
// 기본 주소)의 origin 에 묶는다 - 판 1 은 그 토큰을 그 주소로 보냈다.
func (c *Config) mirrorToken() (StoredToken, bool) {
	tok := strings.TrimSpace(c.Token)
	if tok == "" {
		return StoredToken{}, false
	}
	u := strings.TrimSpace(c.URL)
	if u == "" {
		u = DefaultURL
	}
	origin, ok := OriginOf(u)
	if !ok {
		return StoredToken{}, false
	}
	return StoredToken{Origin: origin, Token: tok}, true
}

// TokenFact 는 서버 항목 하나의 저장된 토큰 하나와 그것을 읽은 자리다.
type TokenFact struct {
	StoredToken
	Source string
}

// tokensOf 는 서버 항목 하나의 저장된 토큰 후보다 - 토큰 파일이 먼저, 그 항목이 servers[0] 이면 다음이 거울 칸(공용 토큰)이다. 경고는
// 토큰 파일의 것이다.
func (c *Config) tokensOf(configPath, server string) ([]TokenFact, string) {
	var out []TokenFact
	st, found, warn := LoadToken(configPath, server)
	if found {
		out = append(out, TokenFact{st, "토큰 파일 " + TokenPath(configPath, server)})
	}
	if len(c.Servers) > 0 && c.Servers[0].Name == server {
		if m, ok := c.mirrorToken(); ok {
			out = append(out, TokenFact{m, "config.json 의 공용 토큰 칸(옛 판 fd 와 함께 읽는 거울)"})
		}
	}
	return out, warn
}

// TokenFor 는 서버 항목 하나가 그 origin 으로 실을 토큰이다. 후보(tokensOf) 중 origin 이 같은 첫 것이다. 없으면 found 거짓이고,
// 후보가 있었는데 다른 origin 의 것뿐이면 그 사유(why)를 낸다.
func (c *Config) TokenFor(configPath, server, origin string) (tf TokenFact, found bool, why, warn string) {
	cands, warn := c.tokensOf(configPath, server)
	for _, t := range cands {
		if t.Origin == origin {
			return t, true, "", warn
		}
	}
	if len(cands) > 0 {
		why = "서버 " + server + " 의 토큰은 다른 주소(" + clip(cands[0].Origin, 120) + ")에서 받은 것이라 " + origin + " 에는 안 싣는다"
	}
	return TokenFact{}, false, why, warn
}

// HasStoredToken 은 그 서버 항목에 저장된 토큰이 하나라도 있는가다(origin 과 무관하게).
func (c *Config) HasStoredToken(configPath, server string) bool {
	cands, _ := c.tokensOf(configPath, server)
	return len(cands) > 0
}

// writeFileAtomic 은 0600 파일 하나를 원자적으로 쓴다(디렉토리 0700). 임시 파일 이름은 호출마다 다르다 - 여러 채널이 같은 순간
// 같은 파일을 쓸 수 있고, 고정 임시 이름이면 두 쓰기가 한 임시 파일에서 섞인다.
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

// LoadConfig 는 설정 하나를 읽는다. **없는 것은 오류가 아니다**(아직 설정 안 한 것뿐이다). **읽기만 한다** - 판 1 도 그 자리에서
// 옮기지 않는다(머리말의 호환 거울).
//
// ★ 깨진 파일에 죽지 않는다. 오타 하나로 모든 fd 호출이 멈추면 그쪽이 더 나쁘다.
// 다만 **조용히 넘어가지도 않는다** — 사유를 warn 으로 올려 fd doctor 가 찍게 한다.
// (값, 출처, 경고) 셋을 내는 이 모양은 MachineID 가 이미 쓰는 것이다.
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
	cfg, err = ParseConfig(b)
	if err != nil {
		return Config{Schema: ConfigSchema}, false, joinWarn(warn, fmt.Sprintf("설정 파일 config.json 을 해석하지 못했다(%s): %s — "+
			"이번 실행은 환경변수와 기본값으로 간다", clip(path, 200), clip(err.Error(), 200)))
	}
	if jerr := JudgeServerEntries(cfg.Servers); jerr != nil {
		warn = joinWarn(warn, "설정 파일의 서버 항목이 어긋난다("+clip(jerr.Error(), 300)+") - 그 주소로 가는 요청은 고른 항목의 토큰만 싣는다")
	}
	return cfg, true, warn
}

// ParseConfig 는 설정 파일 바이트를 읽는다. 순수 함수다. 판 1(schema 없음 · 1)은 그 뜻 그대로 servers[0] 하나로 본다(ConvertConfigV1).
func ParseConfig(b []byte) (Config, error) {
	var probe struct {
		Schema int `json:"schema"`
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return Config{}, err
	}
	switch probe.Schema {
	case 0, 1:
		var v1 configV1
		_ = json.Unmarshal(b, &v1) // probe 가 이미 JSON 객체임을 봤다 - 칸 꼴이 틀리면 빈 값이다
		return ConvertConfigV1(v1), nil
	case ConfigSchema:
		var cfg Config
		if err := json.Unmarshal(b, &cfg); err != nil {
			return Config{}, err
		}
		for i := range cfg.Servers {
			cfg.Servers[i].URL = strings.TrimRight(strings.TrimSpace(cfg.Servers[i].URL), "/")
		}
		cfg.URL = strings.TrimRight(strings.TrimSpace(cfg.URL), "/")
		return cfg, nil
	}
	return Config{}, fmt.Errorf("판(schema %d)을 이 fd 가 모른다 - fd 를 갱신해라", probe.Schema)
}

func joinWarn(a, b string) string {
	return strings.TrimSpace(strings.TrimSpace(a) + " " + strings.TrimSpace(b))
}

// ConvertConfigV1 은 판 1 의 뜻을 판 2 로 본 값이다. 순수 함수다. 주소나 토큰이 있으면 첫 서버(default) 하나가 되고, 토큰은 거울
// 칸(Config.Token)에 그대로 둔다 - 그 주소(없으면 기본 주소)의 origin 에 묶인다(mirrorToken). 저장소 묶기는 비어 시작한다.
func ConvertConfigV1(v1 configV1) Config {
	u, tok := strings.TrimRight(strings.TrimSpace(v1.URL), "/"), strings.TrimSpace(v1.Token)
	cfg := Config{Schema: ConfigSchema, Servers: []ServerEntry{}, Repos: []RepoBinding{}, URL: u, Token: tok}
	if u == "" && tok == "" {
		return cfg
	}
	cfg.Servers = append(cfg.Servers, ServerEntry{Name: DefaultServerName, URL: u, AttachRoots: []string{}})
	return cfg
}

// syncMirror 는 거울 칸을 servers[0] 에 맞춘다. 순수 함수다. 거울 주소는 servers[0] 의 주소이고, 그 origin 이 바뀌었으면 거울
// 토큰을 비운다 - 옛 판 리더는 origin 을 안 가리고 거울 토큰을 거울 주소로 보내므로, 주소만 바꾸고 옛 토큰을 두면 그 토큰이 새 주소로
// 간다. 주소를 바꾸는 것은 사람의 명시 명령(fd setup --url)뿐이다(fd login 은 있는 항목의 주소를 안 바꾼다 - JudgeLoginServerName).
func syncMirror(cfg Config) Config {
	if len(cfg.Servers) == 0 {
		return cfg
	}
	before, _ := OriginOf(orDefaultURL(cfg.URL))
	cfg.URL = cfg.Servers[0].URL
	if after, _ := OriginOf(serverURL(cfg.Servers[0])); after != before {
		cfg.Token = ""
	}
	return cfg
}

func orDefaultURL(u string) string {
	if strings.TrimSpace(u) == "" {
		return DefaultURL
	}
	return u
}

// SaveConfig 는 설정(판 2 + 호환 거울)을 원자적으로 쓴다. 0600 이다. **잠금 없이 부르지 않는다** - 고쳐 쓰는 자리는 UpdateConfig 를
// 거친다(읽은 뒤 쓰기 사이에 남이 쓴 것을 덮지 않게).
//
// 원자 교체인 이유: 다른 채널이 같은 순간 이 파일을 읽고 있을 수 있다.
// 부분 기록된 JSON 은 다음 읽기에서 "해석 실패"가 되고, 그러면 방금 설정한 사람이
// 자기가 무엇을 잘못했는지 모른 채 경고를 본다.
func SaveConfig(path string, cfg Config) error {
	cfg = syncMirror(cfg)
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
	if err := JudgeServerEntries(cfg.Servers); err != nil {
		return fmt.Errorf("설정을 저장하지 않았다: %w", err)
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

// configLockBudget 은 설정 잠금을 기다리는 한도다. 쓰는 쪽은 사람이 부른 명령(fd login · setup · project register)뿐이고 잠금 안의 일은
// 파일 두셋을 쓰는 것이라 짧다 - 넘기면 쓰지 않고 그렇게 말한다.
const configLockBudget = 3 * time.Second

// ConfigLockPath 는 설정 쓰기 잠금 파일의 자리다.
func ConfigLockPath(path string) string { return path + ".lock" }

// UpdateConfig 는 설정 쓰기 하나다: 잠금 → 다시 읽기 → mutate → 쓰기. 토큰 파일 쓰기도 mutate 안에서 한다(같은 잠금 아래). mutate 가
// 오류를 내면 아무것도 안 쓴다. 파일이 있는데 해석하지 못했으면 덮지 않는다(사람이 고칠 것을 지운다).
//
// ★ 잠금 기구가 없는 플랫폼(outbox_lock_other)에서는 잠금 없이 돈다 - 잰 척하지 않는다(그 사실은 이 주석과 queueLockSupported 가 말한다).
func UpdateConfig(path string, mutate func(cfg *Config) error) (Config, error) {
	var out Config
	body := func() error {
		cfg, found, warn := LoadConfig(path)
		if !found {
			if _, err := os.Stat(path); err == nil {
				return fmt.Errorf("설정 파일을 읽지 못해 덮지 않는다 - 먼저 고쳐라: %s", clip(warn, 300))
			}
		}
		if err := mutate(&cfg); err != nil {
			return err
		}
		if err := SaveConfig(path, cfg); err != nil {
			return err
		}
		out = cfg
		return nil
	}
	if !queueLockSupported {
		return out, body()
	}
	locked, err := withLockFile(ConfigLockPath(path), configLockBudget, body)
	if err != nil {
		return out, err
	}
	if !locked {
		return out, fmt.Errorf("설정 잠금(%s)을 %s 안에 못 잡았다 - 다른 fd 가 설정을 쓰는 중이다. 잠시 뒤 다시 해라", clip(ConfigLockPath(path), 200), configLockBudget)
	}
	return out, nil
}

// ResolveEndpoint 는 이번 실행이 쓸 주소·토큰을 정한다(저장소 묶기 없이 - 첫 서버). ResolveEndpointFor 를 보라.
func ResolveEndpoint(get func(string) (string, bool), home string) Endpoint {
	return ResolveEndpointFor(get, home, "")
}

// ResolveEndpointFor 는 저장소(commonDir, git 공통 디렉토리 - 비면 묶기 없음)의 요청이 쓸 주소·토큰을 정한다.
//
// 주소: **FD_URL > 이 저장소가 묶인 서버(없으면 첫 서버)의 주소 > 기본값.** 기본값은 이 머신의 서버 설정(FD_ADDR · FD_TLS)에서
// 고른다(LocalServerURL) - 서버와 같은 환경을 받는 헬스체크가 서버가 실제로 듣는 체계 · 포트를 친다. 묶기가 깨졌으면(없는 서버를
// 가리킨다) FD_URL 이 없는 한 보내지 않는다(Endpoint.Refuse).
//
// 토큰: **FD_TOKEN > 고른 서버 항목의, 요청 주소의 origin 과 같은 origin 에서 받은 저장된 토큰 > 없음.** FD_URL 이 고른 항목과 다른
// origin 이면 그 origin 의 항목(하나일 때만)의 토큰이다.
//
// ★ 저장된 토큰은 origin 으로만 짝짓는다(설계 「다중 서버」). 셸에 남은 FD_URL 하나가 기기 토큰을 다른 호스트로 실어 보내지 않는다.
// ★ 고른 항목의 토큰을 먼저 읽는다 - origin 으로 항목을 다시 찾으면 같은 origin 의 다른 항목(다른 계정)의 토큰이 실린다.
func ResolveEndpointFor(get func(string) (string, bool), home, commonDir string) Endpoint {
	path, _ := ConfigPath(get, home)
	cfg, _, warn := LoadConfig(path)

	ep := Endpoint{Warn: warn}
	ep.URL, ep.URLSource, ep.PinCert = LocalServerURL(get)
	sel, why, refuse := cfg.SelectServer(commonDir)
	if sel >= 0 {
		ep.Server = cfg.Servers[sel].Name
		if u := cfg.Servers[sel].URL; u != "" {
			ep.URL, ep.URLSource, ep.PinCert = u, "config.json 서버 "+ep.Server+" · "+why+" ("+clip(path, 200)+")", ""
		}
	}
	if v, ok := get("FD_URL"); ok && strings.TrimSpace(v) != "" {
		ep.URL, ep.URLSource, ep.PinCert = strings.TrimRight(strings.TrimSpace(v), "/"), "FD_URL 환경변수", ""
		refuse = "" // 사람이 이 실행 한 번의 주소를 명시했다
	}
	if refuse != "" {
		ep.Refuse, ep.URLSource = refuse, "보내지 않는다 - "+refuse
		ep.TokenSource = "없음 - 보내지 않는다"
		return ep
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
	owner := -1
	if sel >= 0 {
		if o, _ := OriginOf(serverURL(cfg.Servers[sel])); o == origin {
			owner = sel
		}
	}
	if owner < 0 {
		switch m := cfg.ServersForOrigin(origin); {
		case len(m) == 1:
			owner = m[0]
		case len(m) > 1:
			ep.TokenSource = "없음 - 요청 주소(" + origin + ")의 서버 항목이 여럿이라 어느 토큰을 실을지 안 갈린다(설정에서 하나만 남겨라)"
			return ep
		}
	}
	if owner < 0 {
		if sel >= 0 {
			ep.TokenSource = "없음 - 요청 주소(" + origin + ")가 어느 서버 항목의 주소와도 안 맞아 저장된 토큰을 안 싣는다(FD_URL 로 덮었으면 FD_TOKEN 도 함께 줘라)"
		}
		return ep
	}
	name := cfg.Servers[owner].Name
	tf, found, tWhy, twarn := cfg.TokenFor(path, name, origin)
	ep.Warn = joinWarn(ep.Warn, twarn)
	switch {
	case found:
		ep.Token, ep.TokenServer = tf.Token, name
		ep.TokenSource = tf.Source + " (" + origin + " 에서 받은 것)"
	case tWhy != "":
		ep.TokenSource = "없음 - " + tWhy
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
	// Refuse 는 이 실행의 요청을 아무 서버에도 보내지 않는 사유다(저장소 묶기가 깨졌다 - SelectServer). 비면 보낸다. 클라이언트는 이
	// 사유로 모든 요청을 망에 내기 전에 거절한다(newClientFor 의 refusingTransport).
	Refuse string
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

// SetupSave 는 `fd setup --url/--token/--clear-token` 이 쓸 것이다(PlanSetupSave). 대상은 첫 서버 항목과 그 토큰이다.
type SetupSave struct {
	Config      Config
	Server      int
	Token       *StoredToken
	RemoveToken bool
	// Changed 는 이번 저장이 요청에 실릴 자격증명(주소 · 토큰)을 바꾸는가다 - 참이면 자격증명 관문(credentialSwitch)을 먼저 지난다.
	Changed    bool
	TokenLabel string
	// OldURL 은 바꾸기 전 그 항목의 주소다 - 관문이 이 주소 · 그 토큰(바꾸는 대상의 지금 자격증명)으로 남은 줄을 잰다.
	OldURL string
}

// PlanSetupSave 는 첫 서버 항목에 주소 · 토큰을 정하는 계획이다. 순수 계산이다(토큰 파일을 읽기만 한다). 서버 항목이 없으면 default
// 하나를 만든다. 토큰은 그 서버 주소의 origin 에 묶는다 - 주소만 바꾸면 옛 토큰은 옛 origin 에 묶인 채 남아 새 주소로 안 실린다.
//
// ★ fd setup 은 공용 토큰을 넣는 명령이라 토큰 파일과 거울 칸(Config.Token - 옛 판 리더가 읽는다)을 함께 쓴다. --clear-token 은 둘 다
// 지운다. 주소를 다른 origin 으로 바꾸면 거울 토큰은 SaveConfig 가 비운다(syncMirror) - --token 을 함께 주면 그 토큰이 거울에 간다.
func PlanSetupSave(cfg Config, path, setURL, setToken string, clear bool) (SetupSave, error) {
	if len(cfg.Servers) == 0 {
		cfg.Servers = []ServerEntry{{Name: DefaultServerName, AttachRoots: []string{}}}
	}
	cfg.Servers = append([]ServerEntry(nil), cfg.Servers...)
	p := SetupSave{Config: cfg, Server: 0}
	srv := &p.Config.Servers[0]
	p.OldURL = serverURL(*srv)
	if v := strings.TrimRight(strings.TrimSpace(setURL), "/"); v != "" {
		srv.URL = v
	}
	origin, ok := OriginOf(serverURL(*srv))
	if !ok {
		return SetupSave{}, fmt.Errorf("서버 주소 %q 에서 체계 · 호스트를 못 읽었다(예: https://fd.example.internal:7420)", clip(srv.URL, 120))
	}
	p.Changed = serverURL(*srv) != p.OldURL
	cur, found, _, _ := cfg.TokenFor(path, srv.Name, origin)
	switch {
	case clear:
		p.RemoveToken, p.TokenLabel = true, "지웠다(토큰 파일과 공용 토큰 칸 둘 다)"
		p.Changed = p.Changed || cfg.HasStoredToken(path, srv.Name)
		p.Config.Token = ""
	case strings.TrimSpace(setToken) != "":
		p.Token = &StoredToken{Origin: origin, Token: strings.TrimSpace(setToken)}
		p.Changed = p.Changed || !found || cur.StoredToken != *p.Token
		p.TokenLabel = "설정됨 (" + origin + " 에 묶음)"
		// 거울 칸은 새 주소 · 새 토큰이다. 거울 주소를 먼저 맞춰 SaveConfig 의 origin 비교가 이 토큰을 안 지우게 한다.
		p.Config.URL, p.Config.Token = srv.URL, p.Token.Token
	case found:
		p.TokenLabel = "설정됨 (" + origin + " 에 묶음)"
	case cfg.HasStoredToken(path, srv.Name):
		p.TokenLabel = "있지만 다른 주소에서 받은 것이라 이 서버에는 안 싣는다 - fd login 이나 --token 으로 다시 넣어라"
	default:
		p.TokenLabel = "없음"
	}
	return p, nil
}

// Apply 는 계획을 디스크에 쓴다(UpdateConfig 의 잠금 아래 - 잠금 안에서 다시 읽은 설정에 이 계획의 항목 · 거울을 얹는다). 토큰 파일을
// 먼저 쓴다 - 설정 쓰기가 실패해도 토큰은 자기 origin 에만 실리니 옛 주소로 새지 않는다.
func (p SetupSave) Apply(path string) error {
	_, err := UpdateConfig(path, func(cfg *Config) error {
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
		want := p.Config.Servers[p.Server]
		if i := cfg.Server(name); i >= 0 {
			cfg.Servers = append([]ServerEntry(nil), cfg.Servers...)
			cfg.Servers[i].URL = want.URL
		} else {
			cfg.Servers = append([]ServerEntry{want}, cfg.Servers...)
		}
		cfg.URL, cfg.Token = p.Config.URL, p.Config.Token
		return nil
	})
	return err
}
