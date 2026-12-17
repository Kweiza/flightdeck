package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/kweiza/flightdeck/internal/attach"
	"github.com/kweiza/flightdeck/internal/durable"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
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
// ★ 파일이 둘이다. config.json 은 **판 1 꼴(url · token) 그대로** 둔다 - 옛 판 fd · 보드가 함께 읽고 쓰는 파일이다. 판 2 의 칸
// (servers[] · repos[])은 같은 디렉토리의 servers.json(0600, ServersPath)에 둔다 - 옛 판은 그 파일을 모르므로 **절대 쓰지 않는다.**
// 앞선 판은 두 칸을 config.json 에 함께 두었는데, 옛 판 fd setup 은 모르는 칸을 버리고 두 칸짜리로 다시 쓰므로 섞여 도는 동안 한 번의
// 옛 setup 이 repos[] 묶기를 지워 B 서버에 묶였던 저장소가 첫 서버 A 로 갔다.
//
//   - servers[0] 의 주소와 공용 토큰은 config.json 의 url · token 이다(옛 판이 읽고 쓰는 그 칸 - Config.URL · Config.Token). servers.json 은
//     servers[0] 의 주소를 적지 않는다: 옛 판 fd setup --url 이 주소를 바꾸면 새 판도 그 주소를 본다(두 자리가 갈리지 않는다). 그 항목의
//     기기 토큰 파일은 받은 주소(origin + 기준 경로)에 묶였으니 바뀐 주소로는 안 실린다(TokenFor).
//   - servers.json 이 없으면(판 1 만 있는 머신) config.json 을 servers[0] 하나로 본다(ConvertConfigV1). **읽는 자리에서 옮기지 않는다.**
//   - 거울의 토큰(공용 토큰)은 사람이 명시 명령(fd setup --token · --clear-token · --url)으로만 바꾸거나 지운다.
//
// ★ 쓰기는 모두 같은 잠금(config.json.lock) 아래서 두 파일을 다시 읽고 고쳐 쓴다(UpdateConfig). 원자 교체(writeFileAtomic)는 파일 하나의
// 찢김만 막는다 - 두 채널이 같은 순간 읽고 고쳐 쓰면 늦은 쪽이 그사이 쓴 것을 옛 스냅숏으로 덮는다.

// ConfigSchema 는 지금 설정 판이다.
const ConfigSchema = 2

// DefaultServerName 은 판 1 을 본 서버 항목과 이름 없이 처음 로그인한 서버의 이름이다.
const DefaultServerName = "default"

// Config 는 두 파일(config.json · servers.json)에 저장되는 것 전부다. **작게 유지한다** — 파생 가능한 값(역할·도달성)은 여기 두지 않는다.
type Config struct {
	Schema  int
	Servers []ServerEntry
	Repos   []RepoBinding
	// URL · Token 은 config.json 의 두 칸이다(판 1 꼴 - 옛 판 리더가 읽고 쓴다). servers[0] 의 주소가 URL 이고(읽을 때 그 값으로 채운다),
	// 새 판은 Token 을 servers[0] 의 토큰 파일 다음 후보로, URL 의 origin 으로 가는 요청에만 싣는다(mirrorToken). SaveConfig 가 URL 을
	// servers[0] 의 주소로 맞춘다(syncMirror).
	URL   string
	Token string
	// Plaintext 는 이 기기의 평문 동의다(plaintext-consent.json - PlaintextConsentPath). 서버 항목 하나 · 그 항목의 주소 하나에 묶인다
	// (PlaintextConsentAt). 쓰기(encodeConfig)는 살아 있는 동의만 남긴다(livePlaintextConsents).
	Plaintext []PlaintextConsent
	// Unregistered 는 서버가 미등록이라 답한 저장소의 표지다(unregistered.json - config_unregistered.go). 표지가 있고 묶기가 없는 저장소는
	// 아무 서버에도 보내지 않는다(SelectServer). 쓰기(encodeConfig)는 살아 있는 표지만 남긴다(liveUnregistered).
	Unregistered []UnregisteredMark
	// Unreadable 는 이 설정으로는 어느 서버에도 보내지 않는 사유다(비면 보낸다 - 파일에 안 쓴다). 저장소 묶기(servers.json)가 있는데 못
	// 읽었으면 채운다(readConfig) - 묶기를 모르는 채 config.json 의 첫 서버로 보내면 다른 서버에 묶인 저장소의 판단이 그리로 간다.
	Unreadable string
	// AttachUnsafe 는 설정 파일(config.json · servers.json)을 이 사용자 말고도 쓸 수 있거나(주인 다름 · 그룹/남 쓰기) 그것을 못 잰 까닭이다.
	// 비어 있지 않으면 첨부 허가(attach_roots)만 안 쓴다 - 그 파일을 고칠 수 있는 사람이 이 기기의 올리기 범위를 넓히지 못하게(P2).
	AttachUnsafe string
}

// serversFile 은 servers.json 의 꼴이다. servers[0] 의 주소는 적지 않는다(config.json 의 url 이 그 자리다).
type serversFile struct {
	Schema  int           `json:"schema"`
	Servers []ServerEntry `json:"servers"`
	Repos   []RepoBinding `json:"repos"`
}

// ServersPath 는 판 2 칸(servers[] · repos[])의 파일 자리다. config.json 옆이다.
func ServersPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "servers.json")
}

// PlaintextConsentPath 는 평문 동의의 파일 자리다. config.json 옆이다.
//
// ★ servers.json 의 서버 항목 칸이 아니라 따로 둔 파일이다. 옛 판 fd 는 servers.json 을 읽고 모르는 칸을 버린 채 다시 쓰므로(fd login ·
// setup · project register), 항목 칸에 두면 섞여 도는 동안 한 번의 옛 쓰기가 동의를 지운다. 이 파일은 옛 판이 모르므로 읽지도 쓰지도
// 않는다. 동의는 그래도 「그 서버 항목의」 것이다 - 항목 이름과 그 항목의 지금 주소가 맞을 때만 듣는다(PlaintextConsentAt).
func PlaintextConsentPath(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "plaintext-consent.json")
}

// PlaintextConsentSchema 는 평문 동의 파일의 판이다.
const PlaintextConsentSchema = 1

// PlaintextConsent 는 이 기기가 서버 항목 하나의 주소 하나로 평문 http 로 비밀을 싣겠다고 한 동의다. URL 은 PlaintextKey 꼴(http ·
// 호스트 · 포트 · 기준 경로)이고, 사람이 화면에서 본 그 주소다(fd login · fd setup 이 묻거나 --allow-http-to 로 받는다).
type PlaintextConsent struct {
	Server string    `json:"server"`
	URL    string    `json:"url"`
	At     time.Time `json:"at"`
}

// plaintextFile 은 plaintext-consent.json 의 꼴이다.
type plaintextFile struct {
	Schema   int                `json:"schema"`
	Consents []PlaintextConsent `json:"consents"`
}

// ParsePlaintextFile 은 plaintext-consent.json 을 읽는다. 순수 함수다. 주소는 PlaintextKey 로 다시 맞춘다 - 손으로 고친 꼴(끝 / ·
// 대문자)도 같은 주소로 읽는다. 평문 동의가 될 수 없는 주소(https · 루프백 · 못 읽는 꼴)의 줄은 버린다(아무것도 안 연다).
func ParsePlaintextFile(b []byte) (plaintextFile, error) {
	var pf plaintextFile
	if err := json.Unmarshal(b, &pf); err != nil {
		return plaintextFile{}, err
	}
	if pf.Schema != PlaintextConsentSchema {
		return plaintextFile{}, fmt.Errorf("판(schema %d)을 이 fd 가 모른다 - fd 를 갱신해라", pf.Schema)
	}
	out := pf.Consents[:0]
	for _, c := range pf.Consents {
		if k, ok := PlaintextKey(c.URL); ok && strings.TrimSpace(c.Server) != "" {
			c.URL, c.Server = k, strings.TrimSpace(c.Server)
			out = append(out, c)
		}
	}
	pf.Consents = out
	return pf, nil
}

// PlaintextConsentAt 는 이 주소(rawURL)를 덮는 살아 있는 동의다. 순수 함수다. 셋이 맞아야 한다: 동의의 주소가 그 주소와 글자 그대로
// 같고(PlaintextKey), 동의의 서버 항목이 설정에 있고, 그 항목의 지금 주소가 같은 꼴이다. 항목의 주소가 바뀌었으면(fd setup --url ·
// 옛 판의 config.json url) 그 동의는 죽었다 - 다시 묻는다.
//
// ★ 요청 주소가 어디서 왔는지(설정 · FD_URL)는 안 본다 - 목적지가 동의한 주소와 같으면 같은 목적지다. FD_URL · 초대 링크가 다른 주소를
// 가리키면 그 주소의 동의가 없으니 거절이다(동의는 옮겨 가지 않는다).
func (c *Config) PlaintextConsentAt(rawURL string) (PlaintextConsent, bool) {
	key, ok := PlaintextKey(rawURL)
	if !ok {
		return PlaintextConsent{}, false
	}
	for _, pc := range c.Plaintext {
		if pc.URL == key && c.plaintextLive(pc) {
			return pc, true
		}
	}
	return PlaintextConsent{}, false
}

// plaintextLive 는 동의 하나가 아직 그 서버 항목의 지금 주소의 것인가다.
func (c *Config) plaintextLive(pc PlaintextConsent) bool {
	i := c.Server(pc.Server)
	if i < 0 {
		return false
	}
	k, ok := PlaintextKey(serverURL(c.Servers[i]))
	return ok && k == pc.URL
}

// livePlaintextConsents 는 쓸 동의다: 살아 있는 것만(plaintextLive), 서버 항목마다 하나(먼저 온 것). 순수 함수다. 항목이 지워졌거나
// 주소가 바뀐 동의는 여기서 빠진다 - 남겨 두면 같은 이름 · 같은 주소의 항목이 다시 생길 때 사람이 묻지 않은 동의가 되살아난다.
func livePlaintextConsents(cfg Config) []PlaintextConsent {
	var out []PlaintextConsent
	seen := map[string]bool{}
	for _, pc := range cfg.Plaintext {
		if seen[pc.Server] || !cfg.plaintextLive(pc) {
			continue
		}
		seen[pc.Server] = true
		out = append(out, pc)
	}
	return out
}

// WithPlaintextConsent 는 서버 항목 server 의 동의를 주소 key(PlaintextKey 꼴)로 바꾼 설정이다. 순수 함수다(사본을 낸다). 그 항목의 옛
// 동의는 지운다 - 항목 하나에 동의 하나다.
func WithPlaintextConsent(cfg Config, server, key string, at time.Time) Config {
	out := []PlaintextConsent{{Server: server, URL: key, At: at.UTC()}}
	for _, pc := range cfg.Plaintext {
		if pc.Server != server {
			out = append(out, pc)
		}
	}
	cfg.Plaintext = out
	return cfg
}

// WithoutPlaintextConsent 는 서버 항목 server 의 평문 동의를 지운 설정이다. 순수 함수다(사본을 낸다). fd logout 이 그 항목의 토큰과 함께
// 거둔다 - 허락을 거두는 명령이 파일을 손으로 지우는 것뿐이면 안 된다.
func WithoutPlaintextConsent(cfg Config, server string) Config {
	var out []PlaintextConsent
	for _, pc := range cfg.Plaintext {
		if pc.Server != server {
			out = append(out, pc)
		}
	}
	cfg.Plaintext = out
	return cfg
}

// ServerEntry 는 서버 하나다. 기기 id · 계정 · 기기 이름은 fd login 이 받은 표시 사실이다(정본은 서버다 - fd whoami 가 다시 묻는다).
type ServerEntry struct {
	Name        string   `json:"name"`
	URL         string   `json:"url,omitempty"`
	DeviceID    string   `json:"device_id,omitempty"`
	Account     string   `json:"account,omitempty"`
	DeviceName  string   `json:"device_name,omitempty"`
	AttachRoots []string `json:"attach_roots"`
	// AttachFor 는 AttachRoots 를 허가한 목적지다(AttachDest - 허가 당시 이 항목 주소의 origin + 경로). 실제 요청 주소의 같은 꼴과 글자 그대로
	// 같을 때만 그 뿌리를 쓴다 - 항목 주소를 바꾸거나(fd setup --url) FD_URL 로 덮으면 허가가 따라가지 않는다(스펙 4.6.1 · 설계 B1).
	// 비면 허가가 없다(옛 판이 설정을 다시 쓰면 이 칸이 빠진다 - 닫힌 쪽).
	AttachFor string `json:"attach_roots_for,omitempty"`
	// AttachIDs 는 허가 때 잰 각 뿌리의 신원(attach.RootID - 「장치:inode」)이다. 키는 AttachRoots 의 그 글자다. 신원이 없거나 지금 연
	// 디렉토리와 다르면 그 뿌리를 안 쓴다(허가 뒤 폴더 · 링크 대상 교체 - P8). 옛 판이 설정을 다시 쓰면 이 칸이 빠진다(닫힌 쪽).
	AttachIDs map[string]string `json:"attach_roots_id,omitempty"`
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

// StoredToken 은 토큰 하나다. Origin 은 그 토큰을 받은(또는 적어 넣은) 주소의 체계 · 호스트 · 포트다(OriginOf), Base 는 그 주소의
// 이스케이프된 기준 경로다(TokenBase 꼴 - 늘 / 로 끝난다). 클라이언트는 요청 주소의 origin 과 기준 경로가 둘 다 이 값과 같을 때만 이 토큰을
// 싣는다(BoundTo) - 서버 이름 · 파일 이름으로 짝짓지 않는다.
//
// ★ 출처만 묶으면 같은 호스트 · 포트의 다른 기준 경로(앞단 프록시 뒤의 다른 서비스)로 FD_URL 덮기 · 주소 바꾸기 하나에 Bearer 가 실린다.
// Base 가 빈 토큰은 이 칸이 생기기 전 판(또는 옛 판 fd login · setup)이 쓴 것이다 - 새 판이 설정을 처음 읽을 때(LoadConfig) 그 서버
// 항목의 그때 주소의 기준 경로로 **한 번 못박아 토큰 파일에 다시 쓰고**(pinLegacyTokenFiles - 설정 잠금 · 원자 쓰기 · 0600), 그 뒤로는
// 못박은 값만 쓴다. 판정 자리(BoundTo · tokensOf)는 지금 설정 주소에서 기준 경로를 추정하지 않는다 - 앞선 판은 읽을 때마다 지금 주소로
// 보아, 옛 판 fd setup --url 이 같은 출처의 기준 경로를 바꾸면 그 토큰이 바뀐 경로(다른 서비스)를 따라갔다. 토큰 출처가 그 항목 주소의
// 출처와 다르면 못박지 않는다(아무 데도 안 묶인 채 남는다). 남는 틈: 새 판이 처음 읽기 **전에** 옛 판이 기준 경로를 바꿨으면 바뀐 경로로
// 못박힌다(README 업그레이드 안내). 옛 판은 모르는 칸(base)을 읽기만 하고 버리지 않는다 - 그 토큰을 다시 쓰는 것은 새 토큰을 받는
// 옛 판 fd login · setup --token 뿐이고, 그것은 그 주소에서 받은 새 토큰이라 다음 읽기가 그 주소로 다시 못박는다.
type StoredToken struct {
	Origin string `json:"origin"`
	Base   string `json:"base,omitempty"`
	Token  string `json:"token"`
	// DeviceID 는 fd login 이 이 토큰과 함께 받은 기기 id 다(공용 토큰이면 빈 글). 다시 로그인이 내밀 힌트로 설정(servers.json)의 표시
	// 사실보다 먼저 쓴다 - 교환 직후 토큰 파일을 설정보다 먼저 쓰므로(SaveTokenThenConfig), 설정 쓰기가 실패해도 다음 로그인이 이 행을
	// 이 토큰으로 이어 받는다.
	DeviceID string `json:"device_id,omitempty"`
}

// TokenBase 는 토큰을 묶는 기준 경로의 꼴이다: 주소의 이스케이프된 경로에서 끝 / 를 떼고 / 하나를 붙인 것(뿌리는 "/"). 순수 함수다. 못
// 읽거나 호스트가 없으면 거짓이다. 경로를 정리(Clean · 디코드)하지 않는다(WithinBase · sameServerAddress 와 같은 까닭 - 정리하면 같아
// 보이는 두 경로가 다른 서비스로 갈 수 있다). 빈 글이 아닌 꼴로 두는 까닭: 빈 Base 는 「이 칸이 없던 옛 꼴」의 표지다.
func TokenBase(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" {
		return "", false
	}
	return strings.TrimRight(u.EscapedPath(), "/") + "/", true
}

// BoundTo 는 이 토큰을 주소 raw 로 가는 요청에 실어도 되는가다: origin 과 기준 경로(TokenBase)가 둘 다 같다. 순수 함수다. Base 가 빈
// 토큰(옛 꼴 - 아직 못박지 못한 것)은 아무 데도 안 묶인다(StoredToken 의 ★ - 못박기는 pinLegacyTokenFiles 한 자리다).
func (st StoredToken) BoundTo(raw string) bool {
	o, ok := OriginOf(raw)
	b, bok := TokenBase(raw)
	return ok && bok && st.Base != "" && st.Origin == o && st.Base == b
}

// Where 는 이 토큰이 묶인 주소를 사람에게 보일 꼴이다(origin + 기준 경로, 뿌리면 origin 만).
func (st StoredToken) Where() string {
	return st.Origin + strings.TrimRight(st.Base, "/")
}

// storedTokenAt 은 주소 raw 에 묶은 토큰 tok 이다(기기 id 는 dev). 주소를 못 읽으면 거짓이다.
func storedTokenAt(raw, tok, dev string) (StoredToken, bool) {
	o, ok := OriginOf(raw)
	b, bok := TokenBase(raw)
	if !ok || !bok {
		return StoredToken{}, false
	}
	return StoredToken{Origin: o, Base: b, Token: tok, DeviceID: dev}, true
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
// servers[0] 이다 - 묶기가 비어도 첫 서버로 보낸다(서버의 자동 등록 깃발이 그 세션을 받는다). 단 그 서버가 이 저장소를 미등록이라 답한
// 표지가 있으면(unregisteredMark - 프로젝트 키 project 까지 맞을 때, MarkBlocks) **보내지 않는다** - -1 과 안내(UnregisteredRefusal)를 낸다(「미등록이면 안 보냄」, 스펙 4.2.4). 서버가
// 하나도 없으면 -1 이다.
//
// ★ 묶기가 없는 서버 이름을 가리키면(설정을 손으로 고쳤다) **첫 서버로 보내지 않는다** - -1 과 거절 사유(refuse)를 낸다. 사람이 이
// 저장소를 다른 서버에 묶겠다고 적었는데 그 판단을 첫 서버에 보내면 묶기의 뜻을 말없이 뒤집는다.
func (c *Config) SelectServer(commonDir, project string) (idx int, why, refuse string) {
	if c.Unreadable != "" {
		return -1, "", c.Unreadable
	}
	if strings.TrimSpace(commonDir) != "" {
		if r := c.Repo(commonDir); r >= 0 {
			if i := c.Server(c.Repos[r].Server); i >= 0 {
				return i, "이 저장소의 묶기(repos[]) → 서버 " + c.Servers[i].Name, ""
			}
			return -1, "", "이 저장소(" + clip(c.Repos[r].CommonDir, 200) + ")의 묶기가 설정에 없는 서버 " + clip(c.Repos[r].Server, 64) +
				" 를 가리킨다 - 다른 서버로 보내지 않는다. fd project register --server <이름> 으로 다시 묶거나 fd project unregister 로 푼다"
		}
	}
	if m, ok := c.unregisteredMark(commonDir, project); ok {
		return -1, "", UnregisteredRefusal(m)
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
	st.Token, st.Origin, st.DeviceID = strings.TrimSpace(st.Token), strings.TrimSpace(st.Origin), strings.TrimSpace(st.DeviceID)
	st.Base = strings.TrimSpace(st.Base)
	return st, true, warn
}

// SaveToken 은 서버 하나의 토큰 파일을 원자적으로 쓴다(디렉토리 0700 · 파일 0600). 설정과 함께 바꾸는 자리는 UpdateConfigTokens 를 쓴다.
func SaveToken(configPath, server string, st StoredToken) error {
	return commitToken(configPath, TokenChange{Server: server, Token: &st})
}

// RemoveToken 은 서버 하나의 토큰 파일을 지운다. 없으면 아무것도 안 한다.
func RemoveToken(configPath, server string) error {
	return commitToken(configPath, TokenChange{Server: server})
}

func commitToken(configPath string, c TokenChange) error {
	w, err := encodeToken(configPath, c)
	if err != nil {
		return err
	}
	return commitWrites([]fileWrite{w})
}

// mirrorToken 은 거울 칸(Config.Token, 판 1 의 공용 토큰)을 servers[0] 의 토큰으로 본 것이다. 그 토큰은 거울 주소(Config.URL, 비면
// 기본 주소)의 origin · 기준 경로에 묶는다 - 판 1 은 그 토큰을 그 주소로 보냈다.
func (c *Config) mirrorToken() (StoredToken, bool) {
	tok := strings.TrimSpace(c.Token)
	if tok == "" {
		return StoredToken{}, false
	}
	return storedTokenAt(orDefaultURL(c.URL), tok, "")
}

// pinLegacyBase 는 Base 가 빈 옛 꼴 토큰 st 를 서버 항목 주소 entryURL 의 기준 경로로 못박은 것이다(StoredToken 의 ★). 순수 함수다.
// Base 가 이미 있거나 · 주소를 못 읽었거나 · 토큰 출처가 그 주소의 출처와 다르면 거짓이다(못박지 않는다 - 다른 출처의 주소에서 경로를
// 빌려 오면 그 출처로 돌아왔을 때 엉뚱한 경로에 묶인다).
func pinLegacyBase(entryURL string, st StoredToken) (StoredToken, bool) {
	if st.Base != "" {
		return st, false
	}
	o, ok := OriginOf(entryURL)
	b, bok := TokenBase(entryURL)
	if !ok || !bok || o != st.Origin {
		return st, false
	}
	st.Base = b
	return st, true
}

// pinLegacyTokenFiles 는 설정 cfg 의 서버 항목마다, 그 토큰 파일이 옛 꼴(Base 없음)이면 그 항목의 지금 주소의 기준 경로로 못박아 다시
// 쓴다(StoredToken 의 ★). 못박을 것이 없으면 잠금도 안 잡는다(LoadConfig 가 모든 실행에서 부른다). 있으면 설정 잠금 안에서 설정과
// 토큰 파일을 **다시 읽고** 같은 판정으로 쓴다 - 그사이 fd login 이 새 토큰을 썼으면 그것을 옛 값으로 덮지 않는다. 경고는 못 쓴 까닭이다
// (그 토큰은 못박히지 않은 채라 어느 요청에도 안 실린다 - 닫힌 쪽). 토큰 값은 싣지 않는다.
//
// ★ 잠금을 쥔 자리(UpdateConfigTokens · SaveTokenThenConfig 의 mutate)에서 부르지 않는다 - 같은 잠금을 다시 잡으려다 예산을 다 쓴다.
// 그 자리는 readConfigForWrite 로 읽고, 옛 꼴을 만나면 PlanSetupSave 처럼 pinLegacyBase 로 직접 다룬다.
func pinLegacyTokenFiles(path string, cfg Config) string {
	pending := func(c Config) bool {
		for _, s := range c.Servers {
			if st, found, _ := LoadToken(path, s.Name); found {
				if _, ok := pinLegacyBase(serverURL(s), st); ok {
					return true
				}
			}
		}
		return false
	}
	if !pending(cfg) {
		return ""
	}
	err := withConfigLock(path, func() error {
		fresh, err := readConfigForWrite(path)
		if err != nil {
			return err
		}
		for _, s := range fresh.Servers {
			st, found, _ := LoadToken(path, s.Name)
			if !found {
				continue
			}
			if p, ok := pinLegacyBase(serverURL(s), st); ok {
				if err := SaveToken(path, s.Name, p); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return "옛 꼴 토큰 파일(기준 경로 없음)을 지금 서버 주소의 기준 경로로 못박지 못했다(" + clip(err.Error(), 300) +
			") - 그 토큰은 이번 실행에 안 싣는다. 다음 실행이 다시 해 보거나, fd login 으로 새로 받아라"
	}
	return ""
}

// TokenFact 는 서버 항목 하나의 저장된 토큰 하나와 그것을 읽은 자리다. File 은 그 서버의 토큰 파일에서 읽었는가다(거짓이면 config.json
// 의 공용 토큰 칸 - 거울).
type TokenFact struct {
	StoredToken
	Source string
	File   bool
}

// Credential 은 이 토큰을 실을 자격증명이다 - 기기 로그인 출처인지(DeviceLogin)를 함께 나른다.
func (t TokenFact) Credential() Credential {
	return Credential{Token: t.Token, DeviceLogin: t.DeviceLogin()}
}

// DeviceLogin 은 이 토큰이 기기 로그인(fd login)으로 받아 토큰 파일에 저장된 기기 토큰인가다: 토큰 파일에서 읽었고 기기 토큰의 꼴이다.
// 거울 칸(공용 토큰 칸)의 값은 꼴이 기기 토큰이어도 아니다 - 그 칸은 전환 단계의 공용 비밀 자리다.
func (t TokenFact) DeviceLogin() bool {
	return t.File && isDeviceToken(t.Token)
}

// tokensOf 는 서버 항목 하나의 저장된 토큰 후보다 - 토큰 파일이 먼저, 그 항목이 servers[0] 이면 다음이 거울 칸(공용 토큰)이다. 경고는
// 토큰 파일의 것이다.
func (c *Config) tokensOf(configPath, server string) ([]TokenFact, string) {
	var out []TokenFact
	st, found, warn := LoadToken(configPath, server)
	if found {
		out = append(out, TokenFact{StoredToken: st, Source: "토큰 파일 " + TokenPath(configPath, server), File: true})
	}
	if len(c.Servers) > 0 && c.Servers[0].Name == server {
		if m, ok := c.mirrorToken(); ok {
			out = append(out, TokenFact{StoredToken: m, Source: "config.json 의 공용 토큰 칸(옛 판 fd 와 함께 읽는 거울)"})
		}
	}
	return out, warn
}

// TokenFor 는 서버 항목 하나가 주소 rawURL(서버 기준 주소)로 실을 토큰이다. 후보(tokensOf) 중 그 주소에 묶인(BoundTo - origin 과 기준
// 경로가 둘 다 같은) 첫 것이다. 없으면 found 거짓이고, 후보가 있었는데 다른 주소의 것뿐이면 그 사유(why)를 낸다.
func (c *Config) TokenFor(configPath, server, rawURL string) (tf TokenFact, found bool, why, warn string) {
	cands, warn := c.tokensOf(configPath, server)
	for _, t := range cands {
		if t.BoundTo(rawURL) {
			return t, true, "", warn
		}
	}
	if len(cands) > 0 {
		why = "서버 " + server + " 의 토큰은 다른 주소(" + clip(cands[0].Where(), 160) + ")에서 받은 것이라 " +
			clip(strings.TrimRight(strings.TrimSpace(rawURL), "/"), 160) + " 에는 안 싣는다"
	}
	return TokenFact{}, false, why, warn
}

// HasStoredToken 은 그 서버 항목에 저장된 토큰이 하나라도 있는가다(origin 과 무관하게).
func (c *Config) HasStoredToken(configPath, server string) bool {
	cands, _ := c.tokensOf(configPath, server)
	return len(cands) > 0
}

// writeFileAtomic 은 0600 파일 하나를 원자적으로 쓴다(디렉토리 0700 - 임시 파일 · fsync · rename 은 durable.ReplaceFile 한 벌). 임시
// 파일 이름은 호출마다 다르다 - 여러 채널이 같은 순간 같은 파일을 쓸 수 있고, 고정 임시 이름이면 두 쓰기가 한 임시 파일에서 섞인다.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("디렉토리를 못 만들었다(%s): %w", clip(dir, 200), err)
	}
	if err := durable.ReplaceFile(path, data); err != nil {
		return fmt.Errorf("못 썼다(%s): %w", clip(path, 200), err)
	}
	return nil
}

// LoadConfig 는 설정(config.json 과 servers.json)을 읽는다. **없는 것은 오류가 아니다**(아직 설정 안 한 것뿐이다). 설정 파일은 **읽기만
// 한다** - 판 1 도 그 자리에서 옮기지 않는다(머리말). 쓰는 것은 하나, 옛 꼴 토큰 파일(기준 경로 없음)을 그때 주소의 기준 경로로 한 번
// 못박는 것뿐이다(pinLegacyTokenFiles - StoredToken 의 ★). 옛 판은 그 칸을 모르고 읽기만 하므로 내려가도 그대로 돈다.
//
// ★ 깨진 파일에 죽지 않는다. 오타 하나로 모든 fd 호출이 멈추면 그쪽이 더 나쁘다.
// 다만 **조용히 넘어가지도 않는다** — 사유를 warn 으로 올려 fd doctor 가 찍게 한다. 판 2 머신(servers.json 이 있다)이면 요청은
// 보내지 않는다(Config.Unreadable - readConfig 의 ★) - 묶기를 모르는 채 다른 서버로 보내는 쪽이 멈추는 쪽보다 나쁘다.
// (값, 출처, 경고) 셋을 내는 이 모양은 MachineID 가 이미 쓰는 것이다.
func LoadConfig(path string) (cfg Config, found bool, warn string) {
	cfg, found, warn, _ = readConfig(path)
	return cfg, found, joinWarn(warn, pinLegacyTokenFiles(path, cfg))
}

// readConfig 는 LoadConfig 에 더해, 있는데 못 읽은 파일이 있었는가(broken)를 낸다 - 쓰기(UpdateConfig)는 그 파일을 덮지 않는다.
//
// ★ 판 2 머신(servers.json 이 있다)에서 어느 쪽이든 못 읽었으면 **보내지 않는다**(Config.Unreadable - fail closed). 앞선 판은 깨진
// servers.json 을 「묶기 없음」으로 읽어, 서버 B 에 묶인 저장소의 요청을 config.json 의 A 로 보냈다. FD_URL 로 이 실행의 주소를 명시하면
// 보낸다(묶기가 깨졌을 때와 같다 - ResolveEndpointFor) - 그때 토큰은 FD_TOKEN 뿐이다(어느 항목의 토큰인지 모른다).
// 판 1 만 있는 머신(servers.json 없음)의 깨진 config.json 은 옛 판처럼 환경변수와 기본값으로 간다 - 어길 묶기가 없다.
func readConfig(path string) (cfg Config, found bool, warn string, broken bool) {
	v1, f1, w1, b1, u1 := readFileOf(path, "설정 파일 config.json", func(b []byte) (configV1, error) { return ParseConfigV1(b) })
	sf, f2, w2, b2, u2 := readFileOf(ServersPath(path), "서버 목록 servers.json", ParseServersFile)
	warn = joinWarn(w1, w2)
	if b1 || b2 {
		cfg = Config{Schema: ConfigSchema}
		if !f2 && !b2 {
			return cfg, false, joinWarn(warn, "이번 실행은 환경변수와 기본값으로 간다"), true
		}
		cfg.Unreadable = "설정을 못 읽어 어느 서버에도 보내지 않는다(" + clip(warn, 400) + ") - 저장소 묶기(servers.json)를 모르는 채 다른 서버로 " +
			"보내지 않는다. 그 파일을 고치거나(fd doctor 가 사유를 낸다) 이 실행만 FD_URL · FD_TOKEN 으로 정해라"
		return cfg, false, joinWarn(warn, "이번 실행은 어느 서버에도 보내지 않는다(FD_URL 로 정하지 않는 한)"), true
	}
	cfg = ComposeConfig(v1, sf, f2)
	cfg.AttachUnsafe = joinWarn(u1, u2)
	if jerr := JudgeServerEntries(cfg.Servers); jerr != nil {
		warn = joinWarn(warn, "설정 파일의 서버 항목이 어긋난다("+clip(jerr.Error(), 300)+") - 그 주소로 가는 요청은 고른 항목의 토큰만 싣는다")
	}
	// ★ 평문 동의 파일을 못 읽으면 동의가 없는 것으로 간다(원격 평문 http 로는 자격증명을 안 싣는다 - 닫힌 쪽). 다른 서버로 보내는
	// 사고는 아니라 Unreadable 로 막지 않는다. 쓰기는 그 파일을 덮지 않는다(broken).
	// ★ 그룹 · 남이 쓸 수 있는 동의 파일도 못 읽은 것과 같다(plaintextFileWritableByOthers) - 토큰 파일을 못 읽는 다른 사용자가 이 기기의
	// 평문 전송을 허락할 수 있다. 꼴이 멀쩡해도 근거로 쓰지 않고, 쓰기도 덮지 않는다(chmod 600 을 처방한다).
	pf, f3, w3, b3, _ := readFileOf(PlaintextConsentPath(path), "평문 동의 plaintext-consent.json", ParsePlaintextFile)
	if f3 && !b3 {
		if why := plaintextFileWritableByOthers(PlaintextConsentPath(path), tokenFilePermsMeaningful); why != "" {
			w3, b3 = joinWarn(w3, why), true
		}
	}
	if b3 {
		warn = joinWarn(warn, joinWarn(w3, "이번 실행은 평문 동의 없이 간다(원격 평문 http 로 자격증명을 안 싣는다)"))
	} else {
		warn = joinWarn(warn, w3)
		cfg.Plaintext = pf.Consents
	}
	// ★ 미등록 표지 파일을 못 읽으면 표지가 없는 것으로 간다(지금처럼 보내고 서버가 다시 409 로 답한다 - 다른 서버로 새는 사고가 아니다).
	// 쓰기는 그 파일을 덮지 않는다(broken).
	uf, _, w4, b4, _ := readFileOf(UnregisteredPath(path), "미등록 표지 unregistered.json", ParseUnregisteredFile)
	warn = joinWarn(warn, w4)
	if !b4 {
		cfg.Unregistered = uf.Marks
	}
	return cfg, f1 || f2, warn, b1 || b2 || b3 || b4
}

// readFileOf 는 설정 파일 하나를 읽는다. 없으면 found 거짓 · 경고 없음, 있는데 못 읽었거나 해석하지 못했으면 broken 참 · 경고다. 넓은
// 권한은 경고다. ★ 연 핸들 하나로 fstat · 읽기를 한다 - unsafe 는 그 핸들의 주인이 이 사용자가 아니거나 그룹 · 남이 쓸 수 있거나 그것을
// 못 잰 까닭이다(권한 비트가 뜻이 없는 플랫폼은 재지 않는다). 부르는 쪽은 그 파일의 첨부 허가만 버린다(Config.AttachUnsafe).
func readFileOf[T any](path, what string, parse func([]byte) (T, error)) (v T, found bool, warn string, broken bool, unsafe string) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return v, false, "", false, ""
		}
		return v, false, fmt.Sprintf("%s 을 못 읽었다(%s): %s", what, clip(path, 200), clip(err.Error(), 200)), true, ""
	}
	defer f.Close()
	fi, serr := f.Stat()
	b, err := io.ReadAll(f)
	if err != nil {
		return v, false, fmt.Sprintf("%s 을 못 읽었다(%s): %s", what, clip(path, 200), clip(err.Error(), 200)), true, ""
	}
	if serr == nil {
		if perm := fi.Mode().Perm(); perm&0o077 != 0 {
			warn = fmt.Sprintf("%s 권한이 %04o 다(%s) — chmod 600 %s", what, perm, clip(path, 200), clip(path, 200))
		}
	}
	unsafe = configWritableByOthers(fi, serr, what, tokenFilePermsMeaningful)
	v, err = parse(b)
	if err != nil {
		return v, false, joinWarn(warn, fmt.Sprintf("%s 을 해석하지 못했다(%s): %s", what, clip(path, 200), clip(err.Error(), 200))), true, unsafe
	}
	return v, true, warn, false, unsafe
}

// configWritableByOthers 는 읽은 핸들의 fstat 으로 그 설정 파일을 이 사용자 말고도 쓸 수 있으면(주인 다름 · 그룹/남 쓰기) 그 까닭이다.
// 못 재면 쓸 수 있다고 본다(닫힌 쪽). 순수 함수다.
func configWritableByOthers(fi os.FileInfo, serr error, what string, meaningful bool) string {
	if !meaningful {
		return ""
	}
	if serr != nil {
		return what + " 의 주인 · 권한을 못 쟀다 - 첨부 허용 폴더(attach_roots)를 안 쓴다"
	}
	_, uid, ok := statOwner(fi)
	switch {
	case !ok:
		return what + " 의 주인을 못 쟀다 - 첨부 허용 폴더(attach_roots)를 안 쓴다"
	case uid != myUID():
		return what + " 의 주인이 이 사용자가 아니다 - 첨부 허용 폴더(attach_roots)를 안 쓴다"
	case fi.Mode().Perm()&0o022 != 0:
		return fmt.Sprintf("%s 를 그룹 · 남이 쓸 수 있다(%04o) - 첨부 허용 폴더(attach_roots)를 안 쓴다(chmod 600)", what, fi.Mode().Perm())
	}
	return ""
}

// plaintextFileWritableByOthers 는 평문 동의 파일을 그룹 · 남이 쓸 수 있으면 그 사유다(빈 글이면 이 사용자만 쓴다). 권한 비트가 누가
// 쓸 수 있는지를 말하지 않는 플랫폼(윈도 - ACL)에서는 재지 않는다(meaningful). 못 재면(stat 실패) 쓸 수 있다고 본다(닫힌 쪽).
func plaintextFileWritableByOthers(path string, meaningful bool) string {
	if !meaningful {
		return ""
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Sprintf("평문 동의 plaintext-consent.json 의 권한을 못 쟀다(%s) - 그 동의를 근거로 쓰지 않는다", clip(err.Error(), 200))
	}
	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		return fmt.Sprintf("평문 동의 plaintext-consent.json 을 그룹 · 남이 쓸 수 있다(%04o) - 다른 사용자가 이 기기의 평문 전송을 허락할 수 "+
			"있어 그 동의를 근거로 쓰지 않는다(그 주소로는 자격증명을 안 싣는다). chmod 600 %s", perm, clip(path, 200))
	}
	return ""
}

// ParseConfigV1 은 config.json 을 읽는다. 순수 함수다. 판 1 꼴(url · token)만 본다 - 다른 칸은 옛 판처럼 버린다.
func ParseConfigV1(b []byte) (configV1, error) {
	var v1 configV1
	if err := json.Unmarshal(b, &v1); err != nil {
		return configV1{}, err
	}
	return v1, nil
}

// ParseServersFile 은 servers.json 을 읽는다. 순수 함수다.
func ParseServersFile(b []byte) (serversFile, error) {
	var sf serversFile
	if err := json.Unmarshal(b, &sf); err != nil {
		return serversFile{}, err
	}
	if sf.Schema != ConfigSchema {
		return serversFile{}, fmt.Errorf("판(schema %d)을 이 fd 가 모른다 - fd 를 갱신해라", sf.Schema)
	}
	for i := range sf.Servers {
		sf.Servers[i].URL = strings.TrimRight(strings.TrimSpace(sf.Servers[i].URL), "/")
	}
	return sf, nil
}

// ComposeConfig 는 두 파일의 뜻을 하나로 본 값이다. 순수 함수다. servers.json 이 없으면(hasServers 거짓) 판 1 그대로 servers[0] 하나다
// (ConvertConfigV1). 있으면 그 목록이고, servers[0] 의 주소는 config.json 의 url 이다 - 옛 판 setup --url 이 바꾸는 자리가 거기다.
func ComposeConfig(v1 configV1, sf serversFile, hasServers bool) Config {
	base := ConvertConfigV1(v1)
	if !hasServers || len(sf.Servers) == 0 && len(sf.Repos) == 0 {
		return base
	}
	cfg := Config{Schema: ConfigSchema, Servers: append([]ServerEntry(nil), sf.Servers...), Repos: append([]RepoBinding(nil), sf.Repos...),
		URL: base.URL, Token: base.Token}
	if cfg.Repos == nil {
		cfg.Repos = []RepoBinding{}
	}
	if len(cfg.Servers) == 0 {
		cfg.Servers = base.Servers
	} else {
		cfg.Servers[0].URL = base.URL
	}
	if cfg.Servers == nil {
		cfg.Servers = []ServerEntry{}
	}
	return cfg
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
//
// ★ 기준 경로가 바뀌어도 비운다(sameServerAddress) - 거울 토큰은 거울 주소의 origin · 기준 경로에 묶이고(mirrorToken), 옛 판 리더도 그
// 토큰을 바뀐 주소로 보낸다. 같은 출처의 다른 기준 경로는 다른 서비스일 수 있다.
func syncMirror(cfg Config) Config {
	if len(cfg.Servers) == 0 {
		return cfg
	}
	before := orDefaultURL(cfg.URL)
	cfg.URL = cfg.Servers[0].URL
	if !sameServerAddress(before, serverURL(cfg.Servers[0])) {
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

// SaveConfig 는 설정을 두 파일에 원자적으로 쓴다(servers.json 먼저, 그다음 config.json - 둘 다 0600). **잠금 없이 부르지 않는다** -
// 고쳐 쓰는 자리는 UpdateConfig 를 거친다(읽은 뒤 쓰기 사이에 남이 쓴 것을 덮지 않게). config.json 은 판 1 꼴 두 칸만 쓴다 - 옛 판이
// 읽고 다시 써도 잃을 칸이 없다.
//
// 원자 교체인 이유: 다른 채널이 같은 순간 이 파일을 읽고 있을 수 있다.
// 부분 기록된 JSON 은 다음 읽기에서 "해석 실패"가 되고, 그러면 방금 설정한 사람이
// 자기가 무엇을 잘못했는지 모른 채 경고를 본다.
func SaveConfig(path string, cfg Config) error {
	ws, err := encodeConfig(path, cfg)
	if err != nil {
		return err
	}
	return commitWrites(ws)
}

// fileWrite 는 쓰기 하나다. Data 가 nil 이면 그 파일을 지운다.
type fileWrite struct {
	Path string
	Data []byte
}

// encodeConfig 는 설정의 두 파일 쓰기다. 판정(JudgeServerEntries)이 여기서 끝난다 - 아무것도 안 쓴다.
func encodeConfig(path string, cfg Config) ([]fileWrite, error) {
	cfg = syncMirror(cfg)
	sf := serversFile{Schema: ConfigSchema, Servers: append([]ServerEntry(nil), cfg.Servers...), Repos: cfg.Repos}
	if sf.Servers == nil {
		sf.Servers = []ServerEntry{}
	}
	if sf.Repos == nil {
		sf.Repos = []RepoBinding{}
	}
	for i := range sf.Servers {
		if sf.Servers[i].AttachRoots == nil {
			sf.Servers[i].AttachRoots = []string{}
		}
	}
	if err := JudgeServerEntries(sf.Servers); err != nil {
		return nil, fmt.Errorf("설정을 저장하지 않았다: %w", err)
	}
	live := livePlaintextConsents(cfg)
	if len(sf.Servers) > 0 {
		sf.Servers[0].URL = "" // config.json 의 url 이 그 자리다(머리말)
	}
	var out []fileWrite
	for _, w := range []struct {
		path string
		v    any
	}{{ServersPath(path), sf}, {path, configV1{URL: cfg.URL, Token: cfg.Token}}} {
		buf, err := json.MarshalIndent(w.v, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("설정 직렬화 실패: %w", err)
		}
		out = append(out, fileWrite{Path: w.path, Data: append(buf, '\n')})
	}
	// 평문 동의는 따로 둔 파일이다(PlaintextConsentPath). 살아 있는 동의가 없으면 파일을 지운다 - 빈 꼴을 남기지 않는다.
	pw := fileWrite{Path: PlaintextConsentPath(path)}
	if len(live) > 0 {
		buf, err := json.MarshalIndent(plaintextFile{Schema: PlaintextConsentSchema, Consents: live}, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("평문 동의 직렬화 실패: %w", err)
		}
		pw.Data = append(buf, '\n')
	}
	uw, err := encodeUnregistered(path, cfg)
	if err != nil {
		return nil, err
	}
	return append(out, pw, uw), nil
}

// TokenChange 는 설정 쓰기 하나가 함께 바꿀 토큰 파일이다. Token 이 nil 이면 그 서버의 토큰 파일을 지운다.
type TokenChange struct {
	Server string
	Token  *StoredToken
}

// encodeToken 은 토큰 파일 쓰기 하나다. 판정(JudgeServerName)이 여기서 끝난다.
func encodeToken(path string, c TokenChange) (fileWrite, error) {
	if err := JudgeServerName(c.Server); err != nil {
		return fileWrite{}, err
	}
	w := fileWrite{Path: TokenPath(path, c.Server)}
	if c.Token != nil {
		buf, err := json.MarshalIndent(*c.Token, "", "  ")
		if err != nil {
			return fileWrite{}, fmt.Errorf("토큰 직렬화 실패: %w", err)
		}
		w.Data = append(buf, '\n')
	}
	return w, nil
}

// commitWrites 는 쓰기 여럿을 차례로 한다. 하나라도 실패하면 앞서 한 것을 원래 바이트로 되돌린다(없던 파일은 지운다) - 토큰 파일만
// 바뀌고 설정은 옛 것인 채로 남지 않게. 되돌리기마저 실패하면 그 사실을 오류에 싣는다.
func commitWrites(ws []fileWrite) error {
	type before struct {
		path string
		data []byte
		had  bool
	}
	var done []before
	undo := func() string {
		var failed []string
		for i := len(done) - 1; i >= 0; i-- {
			b := done[i]
			var err error
			if b.had {
				err = writeFileAtomic(b.path, b.data)
			} else if rerr := os.Remove(b.path); rerr != nil && !os.IsNotExist(rerr) {
				err = rerr
			}
			if err != nil {
				failed = append(failed, clip(b.path, 200))
			}
		}
		if len(failed) > 0 {
			return " - 되돌리지 못한 파일: " + strings.Join(failed, ", ")
		}
		return " - 앞서 쓴 파일은 원래대로 되돌렸다"
	}
	for _, w := range ws {
		old, err := os.ReadFile(w.Path)
		if err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("쓰기 전에 %s 를 못 읽었다: %w%s", clip(w.Path, 200), err, undo())
		}
		b := before{path: w.Path, data: old, had: err == nil}
		// 실패한 쓰기 자신은 되돌릴 것이 없다(원자 교체 · 지우기는 실패하면 그 파일을 안 바꾼다) - 성공한 것만 되돌림 목록에 싣는다.
		if w.Data == nil {
			if rerr := os.Remove(w.Path); rerr != nil && !os.IsNotExist(rerr) {
				return fmt.Errorf("%s 를 못 지웠다: %w%s", clip(w.Path, 200), rerr, undo())
			}
		} else if err := writeFileAtomic(w.Path, w.Data); err != nil {
			return fmt.Errorf("설정을 저장하지 못했다: %w%s", err, undo())
		}
		done = append(done, b)
	}
	return nil
}

// configLockBudget 은 설정 잠금을 기다리는 한도다. 쓰는 쪽은 사람이 부른 명령(fd login · setup · project register)뿐이고 잠금 안의 일은
// 파일 두셋을 쓰는 것이라 짧다 - 넘기면 쓰지 않고 그렇게 말한다.
const configLockBudget = 3 * time.Second

// ConfigLockPath 는 설정 쓰기 잠금 파일의 자리다.
func ConfigLockPath(path string) string { return path + ".lock" }

// UpdateConfig 는 토큰 파일을 안 바꾸는 설정 쓰기다(UpdateConfigTokens).
func UpdateConfig(path string, mutate func(cfg *Config) error) (Config, error) {
	return UpdateConfigTokens(path, func(cfg *Config) ([]TokenChange, error) { return nil, mutate(cfg) })
}

// UpdateConfigTokens 는 설정 쓰기 하나다: 잠금 → 다시 읽기 → mutate(순수 - 바꿀 설정과 토큰 파일을 정한다) → 판정 · 직렬화 → 쓰기.
// **판정이 모두 끝난 뒤에** 쓴다 - mutate 가 오류를 내거나 판정(같은 주소의 두 항목 · 서버 이름)이 거절하면 아무 파일도 안 바뀐다. 쓰기
// 도중 실패하면 앞서 쓴 파일을 되돌린다(commitWrites). 파일이 있는데 해석하지 못했으면 덮지 않는다(사람이 고칠 것을 지운다).
//
// ★ 앞선 판은 mutate 안에서 토큰 파일을 먼저 쓰고 판정을 그 뒤(SaveConfig)에 두어, 주소가 겹쳐 저장이 거절돼도 기기 토큰 파일은 이미
// 덮여 있었다.
//
// ★ 잠금 기구가 없는 플랫폼(outbox_lock_other)에서는 잠금 없이 돈다 - 잰 척하지 않는다(그 사실은 이 주석과 queueLockSupported 가 말한다).
func UpdateConfigTokens(path string, mutate func(cfg *Config) ([]TokenChange, error)) (Config, error) {
	var out Config
	err := withConfigLock(path, func() error {
		cfg, err := readConfigForWrite(path)
		if err != nil {
			return err
		}
		changes, err := mutate(&cfg)
		if err != nil {
			return err
		}
		var ws []fileWrite
		for _, c := range changes {
			w, err := encodeToken(path, c)
			if err != nil {
				return err
			}
			ws = append(ws, w)
		}
		cw, err := encodeConfig(path, cfg)
		if err != nil {
			return err
		}
		if err := commitWrites(append(ws, cw...)); err != nil {
			return err
		}
		out = syncMirror(cfg)
		return nil
	})
	return out, err
}

// SaveTokenThenConfig 는 fd login 의 쓰기다: 잠금 → **토큰 파일을 먼저 원자적으로 쓴다(되돌리지 않는다)** → 다시 읽기 → mutate → 판정 ·
// 설정 쓰기. tokenSaved 는 토큰 파일이 디스크에 있는가다 - 참인데 err 가 있으면 설정만 못 고친 것이다.
//
// ★ UpdateConfigTokens 와 순서가 다른 이유: 교환이 끝난 순간 서버는 그 기기 행의 옛 토큰을 이미 갈았다. 설정 쓰기가 실패했다고 토큰
// 파일까지 되돌리면 로컬에는 무효인 옛 토큰만 남고, 다시 로그인은 그 행의 소유를 증명하지 못해(proof) 새 행을 받는다. 새 토큰은 그
// 토큰을 받은 origin · 기준 경로와 기기 id 를 함께 싣고(StoredToken) 그 주소가 같은 요청에만 실리므로, 설정이 못 따라와도 다른 곳으로 새지 않는다.
func SaveTokenThenConfig(path string, tc TokenChange, mutate func(cfg *Config) error) (tokenSaved bool, err error) {
	w, err := encodeToken(path, tc)
	if err != nil {
		return false, err
	}
	err = withConfigLock(path, func() error {
		if err := writeFileAtomic(w.Path, w.Data); err != nil {
			return fmt.Errorf("토큰 파일을 쓰지 못했다: %w", err)
		}
		tokenSaved = true
		cfg, err := readConfigForWrite(path)
		if err != nil {
			return err
		}
		if err := mutate(&cfg); err != nil {
			return err
		}
		cw, err := encodeConfig(path, cfg)
		if err != nil {
			return err
		}
		return commitWrites(cw)
	})
	return tokenSaved, err
}

// readConfigForWrite 는 고쳐 쓸 설정을 읽는다. 있는데 못 읽은 파일이 있으면 거절한다(덮으면 사람이 고칠 것을 지운다).
func readConfigForWrite(path string) (Config, error) {
	cfg, _, warn, broken := readConfig(path)
	if broken {
		return Config{}, fmt.Errorf("설정 파일을 읽지 못해 덮지 않는다 - 먼저 고쳐라: %s", clip(warn, 300))
	}
	return cfg, nil
}

// withConfigLock 은 설정 쓰기 잠금 안에서 body 를 돈다. 잠금 기구가 없는 플랫폼에서는 잠금 없이 돈다(UpdateConfigTokens 의 ★).
func withConfigLock(path string, body func() error) error {
	if !queueLockSupported {
		return body()
	}
	locked, err := withLockFile(ConfigLockPath(path), configLockBudget, body)
	if err != nil {
		return err
	}
	if !locked {
		return fmt.Errorf("설정 잠금(%s)을 %s 안에 못 잡았다 - 다른 fd 가 설정을 쓰는 중이다. 잠시 뒤 다시 해라", clip(ConfigLockPath(path), 200), configLockBudget)
	}
	return nil
}

// ResolveEndpoint 는 이번 실행이 쓸 주소·토큰을 정한다(저장소 묶기 없이 - 첫 서버). ResolveEndpointFor 를 보라.
func ResolveEndpoint(get func(string) (string, bool), home string) Endpoint {
	return ResolveEndpointFor(get, home, "", "")
}

// ResolveEndpointFor 는 저장소(commonDir, git 공통 디렉토리 - 비면 묶기 없음)의 프로젝트 키 project(비면 모름 - 미등록 표지를 키 없이
// 잰다, MarkBlocks) 요청이 쓸 주소·토큰을 정한다.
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
func ResolveEndpointFor(get func(string) (string, bool), home, commonDir, project string) Endpoint {
	return resolveEndpoint(get, home, func(cfg *Config, ep *Endpoint) (int, string, string) {
		sel, why, refuse := cfg.SelectServer(commonDir, project)
		if r := cfg.Repo(commonDir); r >= 0 && sel >= 0 {
			ep.BoundProject = strings.TrimSpace(cfg.Repos[r].Project)
		}
		_, ep.Unregistered = cfg.unregisteredMark(commonDir, project)
		return sel, why, refuse
	})
}

// ResolveEndpointForServer 는 서버 항목 name 으로 가는 요청의 주소 · 토큰이다(저장소 묶기와 무관 - `fd project register --server`). 주소 ·
// 토큰 규칙은 ResolveEndpointFor 와 같은 한 자리(resolveEndpoint)다. 항목이 없으면 보내지 않는다(Refuse).
func ResolveEndpointForServer(get func(string) (string, bool), home, name string) Endpoint {
	return resolveEndpoint(get, home, func(cfg *Config, _ *Endpoint) (int, string, string) {
		if cfg.Unreadable != "" {
			return -1, "", cfg.Unreadable
		}
		if i := cfg.Server(name); i >= 0 {
			return i, "서버 항목 " + name + " 를 골랐다", ""
		}
		return -1, "", "서버 항목 " + clip(orDash(name), 64) + " 가 설정에 없다 - fd server add <이름> <주소> 나 fd login <주소> 로 먼저 만든다"
	})
}

// resolveEndpoint 는 서버 항목 고르기(pick - 자리 · 까닭 · 거절 사유)만 갈리는 주소 · 토큰 결정의 한 자리다.
func resolveEndpoint(get func(string) (string, bool), home string, pick func(cfg *Config, ep *Endpoint) (int, string, string)) Endpoint {
	path, _ := ConfigPath(get, home)
	cfg, _, warn := LoadConfig(path)

	ep := Endpoint{Warn: warn}
	ep.URL, ep.URLSource, ep.PinCert = LocalServerURL(get)
	sel, why, refuse := pick(&cfg, &ep)
	if sel >= 0 {
		ep.Server = cfg.Servers[sel].Name
		if u := cfg.Servers[sel].URL; u != "" {
			ep.URL, ep.URLSource, ep.PinCert = u, "config.json 서버 "+ep.Server+" · "+why+" ("+clip(path, 200)+")", ""
		}
	}
	if v, ok := get("FD_URL"); ok && strings.TrimSpace(v) != "" {
		ep.URL, ep.URLSource, ep.PinCert = strings.TrimRight(strings.TrimSpace(v), "/"), "FD_URL 환경변수", ""
		refuse, ep.Unregistered = "", false // 사람이 이 실행 한 번의 주소를 명시했다
	}
	if refuse != "" {
		ep.Refuse, ep.URLSource = refuse, "보내지 않는다 - "+refuse
		ep.TokenSource = "없음 - 보내지 않는다"
		return ep
	}
	// 평문 동의는 주소로만 고른다(토큰의 출처와 무관 - 동의는 목적지에 한다). 그 주소를 덮는 살아 있는 동의가 없으면 원격 평문 http 로는
	// 비밀을 안 싣는다(Client.do).
	if pc, ok := cfg.PlaintextConsentAt(ep.URL); ok {
		ep.PlaintextConsent = pc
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
	ep.AttachServer = name
	ep.AttachRoots, ep.AttachWhy = attachRootsIn(cfg, name, ep.URL)
	tf, found, tWhy, twarn := cfg.TokenFor(path, name, ep.URL)
	ep.Warn = joinWarn(ep.Warn, twarn)
	switch {
	case found:
		ep.Token, ep.TokenServer, ep.DeviceLogin = tf.Token, name, tf.DeviceLogin()
		ep.TokenSource = tf.Source + " (" + tf.Where() + " 에서 받은 것)"
		if isDeviceToken(tf.Token) {
			ep.DeviceID = tf.DeviceID
		}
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
	// DeviceLogin 은 실은 토큰이 기기 로그인으로 받아 토큰 파일에 저장된 기기 토큰인가다(TokenFact.DeviceLogin). FD_TOKEN · 거울 칸의
	// 값은 꼴과 무관하게 거짓이다 - 평문 동의한 주소로는 참인 것만 싣는다(CredentialTransportRefusal).
	DeviceLogin bool
	// DeviceID 는 실은 저장된 토큰이 기기 토큰일 때 `fd login` 이 그 토큰과 함께 받은 기기 id 다(그 밖 · 옛 토큰 파일이면 빈 글). 서버는
	// 기기 토큰으로 연 카드의 machine_id 를 이 값으로 적는다 - MCP 가 카드를 열기 전 기계 축의 처음 값이다(DeviceAxis).
	DeviceID string
	// Refuse 는 이 실행의 요청을 아무 서버에도 보내지 않는 사유다(저장소 묶기가 깨졌다 - SelectServer). 비면 보낸다. 클라이언트는 이
	// 사유로 모든 요청을 망에 내기 전에 거절한다(newClientFor 의 refusingTransport).
	Refuse string
	// PlaintextConsent 는 이 주소(URL)를 덮는 이 기기의 평문 동의다(Config.PlaintextConsentAt). 영값이면 없다 - 원격 평문 http 로는
	// 비밀을 안 싣는다(옛 탈출구 FD_INSECURE_HTTP 가 아니면).
	PlaintextConsent PlaintextConsent
	// AttachRoots 는 이 요청이 가는 서버 항목(토큰을 고른 그 항목)의 첨부 허용 폴더다 - 허가 목적지가 요청 주소와 같을 때만(AttachRootsFor).
	// FD_TOKEN 으로 덮었거나 항목이 안 갈리면 비어 있다. AttachWhy 는 뿌리가 있는데 안 쓴 까닭이다(fd doctor).
	AttachRoots []attach.Root
	AttachWhy   string
	// AttachServer 는 그 서버 항목(토큰을 고른 항목)의 이름이다. 쓰기마다 설정을 다시 읽어 이 항목의 지금 허가를 쓴다(철회 반영 - P7).
	// FD_TOKEN 으로 덮었거나 항목이 안 갈리면 비어 있다(허가 없음).
	AttachServer string
	// BoundProject 는 이 저장소의 묶기(repos[])가 적은 프로젝트 키다(`fd project register --as` 가 고른 키 - 비면 묶기 없음). 세션 · 쓰기가
	// 싣는 프로젝트 키는 이것이 이긴다(FD_PROJECT 가 없을 때 - applyBoundProject).
	BoundProject string
	// Unregistered 는 이 저장소가 기본 서버에 미등록이라는 표지가 있어 보내지 않는가다(Refuse 가 그 안내다). SessionStart 가 이것을 보고
	// 네트워크 없이 안내만 낸다.
	Unregistered bool
}

// AttachDest 는 허가 목적지의 꼴이다: 주소의 origin + 경로(끝 / 뺌). 순수 함수다.
func AttachDest(raw string) (string, bool) {
	o, ok := OriginOf(raw)
	if !ok {
		return "", false
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	return o + strings.TrimRight(u.EscapedPath(), "/"), true
}

// AttachRootsFor 는 서버 항목 e 의 첨부 허용 폴더를 요청 주소 reqURL 로 쓸 수 있으면 그 목록(허가 때 신원과 함께)을, 아니면 빈 목록과
// 까닭을 낸다. 순수 함수다.
func AttachRootsFor(e ServerEntry, reqURL string) ([]attach.Root, string) {
	if len(e.AttachRoots) == 0 {
		return nil, ""
	}
	dest, ok := AttachDest(reqURL)
	switch {
	case strings.TrimSpace(e.AttachFor) == "":
		return nil, "서버 " + e.Name + " 의 attach_roots 에 허가 목적지(attach_roots_for)가 없어 안 쓴다 - fd attach --allow <폴더> 로 다시 허가해라"
	case !ok || e.AttachFor != dest:
		return nil, "서버 " + e.Name + " 의 attach_roots 는 다른 목적지(" + clip(e.AttachFor, 120) + ")에 준 허가라 이 요청 주소(" +
			clip(dest, 120) + ")에는 안 쓴다 - 맞으면 fd attach --allow 로 다시 허가해라"
	}
	out := make([]attach.Root, 0, len(e.AttachRoots))
	for _, r := range e.AttachRoots {
		out = append(out, attach.Root{Path: r, ID: e.AttachIDs[r]})
	}
	return out, ""
}

// attachRootsIn 은 설정 cfg 의 서버 항목 name 의 지금 허가다(그 항목이 없으면 없음). 설정 파일을 남이 쓸 수 있으면 허가를 안 쓴다(P2).
func attachRootsIn(cfg Config, name, reqURL string) ([]attach.Root, string) {
	i := cfg.Server(name)
	if name == "" || i < 0 {
		return nil, ""
	}
	if len(cfg.Servers[i].AttachRoots) > 0 && cfg.AttachUnsafe != "" {
		return nil, cfg.AttachUnsafe
	}
	return AttachRootsFor(cfg.Servers[i], reqURL)
}

// AttachRootsNow 는 서버 항목 name 의 지금 허가를 설정 파일에서 **다시 읽어** 낸다 - 쓰기마다 부른다(도는 MCP 도 철회 · 재허가를 그
// 다음 쓰기에서 따른다, P7). 설정을 못 읽으면 허가 없음이다.
func AttachRootsNow(get func(string) (string, bool), home, name, reqURL string) ([]attach.Root, string) {
	if name == "" {
		return nil, ""
	}
	path, _ := ConfigPath(get, home)
	cfg, _, _, broken := readConfig(path)
	if broken {
		return nil, "설정을 못 읽어 첨부 허용 폴더(attach_roots)를 안 쓴다"
	}
	return attachRootsIn(cfg, name, reqURL)
}

// RepoRootsIn 은 설정 cfg 에서 (가) 묶인 저장소 뿌리다(스펙 4.6.1): 저장소 commonDir 이 서버 항목 server 에 묶였고 그 묶기의 자동 첨부가
// 켜졌으면 이 세션의 워크트리(worktree) 하나, 아니면 없음. 순수 함수다. 요청이 가는 항목(server)과 묶기의 항목이 같아야 한다 - 서버 B 로
// 가는 쓰기가 서버 A 에 묶인 저장소의 파일을 올리지 않게. 설정 파일을 남이 쓸 수 있으면 안 쓴다(P2 - attach_roots 와 같다).
func RepoRootsIn(cfg Config, commonDir, server, worktree string) []string {
	r := cfg.Repo(commonDir)
	if r < 0 || server == "" || strings.TrimSpace(worktree) == "" || cfg.AttachUnsafe != "" {
		return nil
	}
	if b := cfg.Repos[r]; b.Server != server || !b.Attach {
		return nil
	}
	return []string{filepath.Clean(worktree)}
}

// RepoRootsNow 는 RepoRootsIn 을 설정 파일에서 **다시 읽어** 낸다 - 쓰기마다 부른다(묶기를 풀면 다음 쓰기부터 안 쓴다). 못 읽으면 없음이다.
func RepoRootsNow(get func(string) (string, bool), home, commonDir, server, worktree string) []string {
	path, _ := ConfigPath(get, home)
	cfg, _, _, broken := readConfig(path)
	if broken {
		return nil
	}
	return RepoRootsIn(cfg, commonDir, server, worktree)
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
	// GateCred 는 관문이 잰 그 항목의 지금 자격증명이다(credentialClient 와 같은 읽기 - 없으면 빈 값). Apply 가 잠금 안에서 다시 잰 값과
	// 맞대 본다.
	GateCred Credential
	// GateConsent 는 관문이 그 옛 주소로 비밀을 실을 때 쓴 평문 동의다(PlaintextKey 꼴 - 없으면 빈 글). GateCred 와 같이 맞대 본다.
	GateConsent string
	// Consent 는 이번 저장이 그 항목의 새 주소에 적을 평문 동의다(PlaintextKey 꼴 - 비면 안 적는다). 사람이 이번 실행에서 그 주소를 보고
	// 허락했을 때만 채운다(fd setup 의 askPlaintext). Apply 가 잠금 안에서 그 항목에 적고, 주소가 안 맞으면 쓰기가 버린다
	// (livePlaintextConsents).
	Consent   string
	ConsentAt time.Time

	// 계획의 입력이다 - Apply 가 잠금 안에서 다시 읽은 설정으로 같은 계획을 다시 세운다.
	setURL, setToken string
	clear            bool
}

// PlanSetupSave 는 첫 서버 항목에 주소 · 토큰을 정하는 계획이다. 순수 계산이다(토큰 파일을 읽기만 한다). 서버 항목이 없으면 default
// 하나를 만든다. 토큰은 그 서버 주소의 origin 에 묶는다 - 주소만 바꾸면 옛 토큰은 옛 origin 에 묶인 채 남아 새 주소로 안 실린다.
//
// ★ fd setup 은 공용 토큰을 넣는 명령이라 토큰 파일과 거울 칸(Config.Token - 옛 판 리더가 읽는다)을 함께 쓴다. --clear-token 은 둘 다
// 지운다. 주소를 다른 origin 으로 바꾸면 거울 토큰은 SaveConfig 가 비운다(syncMirror) - --token 을 함께 주면 그 토큰이 거울에 간다.
// 기기 토큰을 공용 칸에 쓰거나 기기 토큰 파일을 덮는 --token 은 거절한다(JudgeSetupToken).
func PlanSetupSave(cfg Config, path, setURL, setToken string, clear bool) (SetupSave, error) {
	cfg = withSetupTarget(cfg)
	cfg.Servers = append([]ServerEntry(nil), cfg.Servers...)
	p := SetupSave{Config: cfg, Server: 0, setURL: setURL, setToken: setToken, clear: clear}
	srv := &p.Config.Servers[0]
	p.OldURL = serverURL(*srv)
	// 옛 꼴 토큰 파일(Base 없음 - LoadConfig 가 아직 못박지 못한 것)은 여기서 옛 주소(지금 항목 주소)의 기준 경로로 못박는다
	// (pinLegacyBase - pinLegacyTokenFiles 와 같은 판정). 이 계획은 잠금 안에서도 다시 세우므로(Apply) 잠금을 잡는 pinLegacyTokenFiles 를
	// 부르지 않고, 저장하면 그 못박은 토큰을 쓴다.
	legacy, isLegacy, _ := LoadToken(path, srv.Name)
	legacy, isLegacy = pinLegacyBase(p.OldURL, legacy)
	if tf, found, _, _ := cfg.TokenFor(path, srv.Name, p.OldURL); found {
		p.GateCred = tf.Credential()
	} else if isLegacy {
		p.GateCred = TokenFact{StoredToken: legacy, File: true}.Credential()
	}
	if pc, ok := cfg.PlaintextConsentAt(p.OldURL); ok {
		p.GateConsent = pc.URL
	}
	if v := strings.TrimRight(strings.TrimSpace(setURL), "/"); v != "" {
		if why := ServerURLShapeRefusal(v); why != "" {
			return SetupSave{}, errors.New(why)
		}
		srv.URL = v
	}
	_, ok := OriginOf(serverURL(*srv))
	if _, bok := TokenBase(serverURL(*srv)); !ok || !bok {
		return SetupSave{}, fmt.Errorf("서버 주소 %q 에서 체계 · 호스트를 못 읽었다(예: https://fd.example.internal:7420)", clip(srv.URL, 120))
	}
	p.Changed = serverURL(*srv) != p.OldURL
	cur, found, _, _ := cfg.TokenFor(path, srv.Name, serverURL(*srv))
	if isLegacy && !clear && strings.TrimSpace(setToken) == "" {
		// ★ TokenFor 는 못박히지 않은 옛 꼴 토큰을 어디에도 안 묶는다. 옛 주소로 못박은 값으로 다시 잰다(거울 토큰은 아직 옛 거울 주소에
		// 묶여 바뀐 주소에는 안 맞는다). 주소를 바꾸는 저장은 그 못박은 토큰을 쓴다 - 다음 실행도 옛 주소에만 싣는다. 주소가 그대로면
		// 다음 LoadConfig 가 같은 값으로 못박으므로 여기서 쓰지 않는다.
		found = found || legacy.BoundTo(serverURL(*srv))
		if p.Changed {
			p.Token = &legacy
		}
	}
	where := strings.TrimRight(strings.TrimSpace(serverURL(*srv)), "/")
	switch {
	case clear:
		p.RemoveToken, p.TokenLabel = true, "지웠다(토큰 파일과 공용 토큰 칸 둘 다)"
		if st, found, _ := LoadToken(path, srv.Name); found && isDeviceToken(st.Token) {
			p.TokenLabel += " - 지운 기기 토큰은 서버에서 철회되지 않았다: 관리 화면(/admin)에서 이 기기를 철회한다(서버에 닿으면 fd logout 이 철회까지 한다)"
		}
		p.Changed = p.Changed || cfg.HasStoredToken(path, srv.Name)
		p.Config.Token = ""
	case strings.TrimSpace(setToken) != "":
		if err := JudgeSetupToken(path, srv.Name, strings.TrimSpace(setToken)); err != nil {
			return SetupSave{}, err
		}
		st, _ := storedTokenAt(serverURL(*srv), strings.TrimSpace(setToken), "")
		p.Token = &st
		p.Changed = p.Changed || !found || cur.StoredToken != *p.Token
		p.TokenLabel = "설정됨 (" + where + " 에 묶음)"
		// 거울 칸은 새 주소 · 새 토큰이다. 거울 주소를 먼저 맞춰 SaveConfig 의 origin 비교가 이 토큰을 안 지우게 한다.
		p.Config.URL, p.Config.Token = srv.URL, p.Token.Token
	case found:
		p.TokenLabel = "설정됨 (" + where + " 에 묶음)"
	case cfg.HasStoredToken(path, srv.Name):
		p.TokenLabel = "있지만 다른 주소에서 받은 것이라 이 서버에는 안 싣는다 - fd login 이나 --token 으로 다시 넣어라"
	default:
		p.TokenLabel = "없음"
	}
	return p, nil
}

// JudgeSetupToken 은 fd setup --token · --token-file · --token - 이 서버 항목 server 에 공용 토큰 token 을 넣어도 되는가다. 토큰 파일을
// 읽기만 한다. 거절이면 PlanSetupSave 가 계획을 안 세우고, Apply 가 잠금 안에서 다시 세우는 계획도 같은 판정을 지나므로 계획과 쓰기
// 사이에 다른 fd 가 로그인했어도 잠금 안에서 거절한다 - 어느 파일도 쓰기 전이다(UpdateConfigTokens).
//
// ★ 두 겹이다. 하나는 값이 기기 토큰이다: fd setup 은 토큰 파일과 공용 칸(config.json - 옛 판 fd · 보드가 공용 토큰으로 읽는 거울)을
// 함께 쓰므로, 기기 토큰을 주면 같은 값이든 빈 설정이든 그 값이 공용 칸에 남는다 - 옛 판이 그것을 공용 토큰으로 싣고, fd logout 이
// 지우지 않는 둘째 사본이 된다. 다른 하나는 그 항목의 토큰 파일이 기기 토큰이다: 덮으면 서버에서 철회되지 않은 기기 토큰을 버린다
// (빠른 시작 · fd setup 의 기동 안내를 다시 따른 서버 호스트가 걸리는 자리). 덮는 것은 파일 이름(서버 이름)이라 origin 과 무관하게
// 잰다. 토큰 파일이 있는데 못 읽었으면 그 안을 모르는 채 덮지 않는다.
//
// ★ 탈출구는 --clear-token 이다(그 결과 줄이 철회 안 된 기기 토큰을 짚는다). 공용 토큰으로 돌아가는 정식 길은 fd logout(서버가 철회)
// 뒤 --token 이다. 사유에 토큰 값 · 앞글자를 싣지 않는다.
func JudgeSetupToken(path, server, token string) error {
	if isDeviceToken(token) {
		return errors.New("--token 에 기기 토큰을 줬다 - fd setup 은 서버의 공용 토큰(FD_TOKEN)만 넣는다. 기기 토큰은 fd login 이 그 서버의 " +
			"토큰 파일에만 둔다(공용 칸 config.json 에 쓰면 옛 판 fd · 보드가 그것을 공용 토큰으로 싣고, fd logout 이 지우지 않는 사본이 남는다)")
	}
	st, found, warn := LoadToken(path, server)
	switch {
	case found && isDeviceToken(st.Token):
		return fmt.Errorf("서버 %s 에는 이 기기의 기기 토큰(fd login)이 있다 - --token 은 그것을 공용 토큰으로 덮어, 서버에서 철회되지 않은 "+
			"기기 토큰을 버린다. 공용 토큰으로 돌아가려면 먼저 fd logout(서버가 철회한다), 서버에 못 닿으면 fd setup --clear-token 뒤 관리 "+
			"화면(/admin)에서 이 기기를 철회한다", server)
	case !found && warn != "":
		return fmt.Errorf("서버 %s 의 토큰 파일을 읽지 못해 덮지 않는다(기기 토큰이면 철회되지 않은 채 버려진다) - 먼저 고치거나 "+
			"fd setup --clear-token: %s", server, clip(warn, 300))
	}
	return nil
}

// withSetupTarget 은 fd setup 이 쓰는 서버 항목(늘 첫 항목, 없으면 기본 이름의 새 항목)을 세운 설정이다. PlanSetupSave 와
// SetupTokenRefusal 이 이 하나로 고른다.
func withSetupTarget(cfg Config) Config {
	if len(cfg.Servers) == 0 {
		cfg.Servers = []ServerEntry{{Name: DefaultServerName, AttachRoots: []string{}}}
	}
	return cfg
}

// SetupTokenRefusal 은 지금 이 설정(path)에 fd setup --token · --token-file 을 치면 거절되는가다 - 값과 무관한 겹(그 항목의 토큰
// 파일이 기기 토큰이거나 못 읽었다)만 잰다(JudgeSetupToken 그대로). fd setup 의 권고가 거절될 명령을 권하지 않게 쓴다.
func SetupTokenRefusal(path string) error {
	cfg, _, _ := LoadConfig(path)
	return JudgeSetupToken(path, withSetupTarget(cfg).Servers[0].Name, "")
}

// DeviceAxis 는 서버가 이 기기의 카드에 적을 기계 축 값을 이 실행이 아는가다(mcpsrv.WithDeviceAxis - 카드를 열기 전 캐시 대조의 처음 값).
//   - 기기 토큰이고 그 기기 id 를 안다(토큰 파일의 device_id): (그 id, 참).
//   - 기기 토큰인데 기기 id 를 모른다(FD_TOKEN 으로 준 기기 토큰 · device_id 없는 옛 토큰 파일): ("", 거짓) - 서버는 요청의 machine-id 가
//     아니라 토큰의 기기 id 를 적으므로 machine-id 로 재면 제 캐시 카드를 「다른 기계」로 거절한다. 서버가 확정할 때까지 재지 않는다.
//   - 공용 토큰 · 무인증: ("", 참) - 서버는 요청의 machine-id 를 그대로 적는다(빈 id 는 machine-id 로 떨어진다).
func (e Endpoint) DeviceAxis() (id string, known bool) {
	if !isDeviceToken(e.Token) {
		return "", true
	}
	id = strings.TrimSpace(e.DeviceID)
	return id, id != ""
}

// isDeviceToken 은 값이 기기 토큰의 꼴(예약 접두 + 본문)인가다.
func isDeviceToken(v string) bool {
	k, ok := auth.KindOf(strings.TrimSpace(v))
	return ok && k == auth.DeviceToken
}

// Apply 는 계획을 디스크에 쓴다. 잠금 안에서 설정을 다시 읽고 **같은 입력으로 계획을 다시 세운 뒤**(PlanSetupSave) 그 계획을 쓴다 - 잠금
// 밖에서 세운 계획의 설정 · 토큰을 그대로 얹으면 그사이 다른 fd 가 쓴 것(토큰 지우기 · 다른 항목)을 되살리거나 덮는다. 다시 세운
// 계획이 관문이 잰 것(대상 항목 · 옛 주소 · 그 토큰 · 자격증명을 바꾸는가)과 다르면 아무것도 안 쓰고 거절한다 - 관문을 안 지난
// 바꾸기가 된다. 판정(같은 주소의 두 항목 등)은 UpdateConfigTokens 가 **어느 파일도 쓰기 전에** 끝낸다 - 거절되면 토큰 파일도 그대로다.
func (p SetupSave) Apply(path string) error {
	name := p.Config.Servers[p.Server].Name
	_, err := UpdateConfigTokens(path, func(cfg *Config) ([]TokenChange, error) {
		fresh, err := PlanSetupSave(*cfg, path, p.setURL, p.setToken, p.clear)
		if err != nil {
			return nil, err
		}
		if fresh.Config.Servers[fresh.Server].Name != name || fresh.OldURL != p.OldURL || fresh.GateCred != p.GateCred ||
			fresh.GateConsent != p.GateConsent || (fresh.Changed && !p.Changed) {
			return nil, errors.New("계획한 뒤 설정이 바뀌었다(다른 fd 가 그사이 설정을 썼다) - 아무것도 안 바꿨다. fd setup 을 다시 해라")
		}
		*cfg = fresh.Config
		if p.Consent != "" {
			*cfg = WithPlaintextConsent(*cfg, name, p.Consent, p.ConsentAt)
		}
		return fresh.tokenChanges(), nil
	})
	return err
}

// tokenChanges 는 이 계획이 바꿀 토큰 파일이다.
func (p SetupSave) tokenChanges() []TokenChange {
	name := p.Config.Servers[p.Server].Name
	switch {
	case p.RemoveToken:
		return []TokenChange{{Server: name}}
	case p.Token != nil:
		return []TokenChange{{Server: name, Token: p.Token}}
	}
	return nil
}
