package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
)

// `fd login` · `fd logout` · `fd whoami` - 기기 코드 흐름으로 기기 토큰을 받고 돌려주는 클라이언트 표면(설계 「계정 · 기기」).
//
// ★ 받은 토큰은 그 서버의 토큰 파일(tokens/<서버 이름>)에 **받은 주소의 origin 과 함께** 둔다(StoredToken). 요청은 주소의 origin 이
// 같을 때만 그 토큰을 싣는다(ResolveEndpointFor) - 셸에 남은 FD_URL 이 기기 토큰을 다른 호스트로 실어 보내지 않는다.
//
// ★ 기기 id 는 이 머신의 machine-id 다(machine_hint). 서버가 그 행을 같은 계정으로 이어 붙이면(store.JudgeHintAdoption) 로그인 전에
// 이 머신이 연 세션이 로그인 뒤에도 같은 기기의 세션이다 - 토큰의 기기가 세션의 기기와 같아야 세션을 부르는 쓰기가 통한다.
//
// ★ 폴링 코드(device_code)와 토큰 원값은 화면 · 로그 · 오류에 안 싣는다. 사람이 보는 것은 user_code 하나다.

// deviceCodeReply · deviceTokenReply 는 서버 응답의 꼴이다(api.DeviceCodeResponse · api.DeviceTokenResponse 와 같은 칸).
type deviceCodeReply struct {
	DeviceCode      string    `json:"device_code"`
	UserCode        string    `json:"user_code"`
	VerificationURI string    `json:"verification_uri"`
	ExpiresAt       time.Time `json:"expires_at"`
	IntervalSeconds int       `json:"interval_seconds"`
}

type deviceTokenReply struct {
	Token     string `json:"token"`
	MachineID string `json:"machine_id"`
	AccountID string `json:"account_id"`
	Login     string `json:"login"`
	Name      string `json:"name"`
	HintUsed  bool   `json:"hint_used"`
}

// whoAmIReply 는 `GET /api/v1/whoami` 응답이다.
type whoAmIReply struct {
	Kind        string `json:"kind"`
	AccountID   string `json:"account_id"`
	Login       string `json:"login"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	MachineID   string `json:"machine_id"`
	MachineName string `json:"machine_name"`
}

// loginSleep 은 폴링 사이의 기다림이다. 시험이 바꾼다.
var loginSleep = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// JudgeLoginServerName 은 로그인한 토큰을 둘 서버 항목 이름이다. 순수 함수다. 명시 이름 > 같은 origin 의 항목 > 항목이 없으면
// default > 호스트 이름에서 지은 것(겹치면 숫자를 붙인다). 명시 이름이 다른 origin 의 항목이면 거절한다 - 그 항목의 주소를 말없이
// 바꾸면 그 서버에 묶인 저장소가 다른 서버로 간다.
func JudgeLoginServerName(cfg Config, rawURL, flagName string) (string, error) {
	origin, ok := OriginOf(rawURL)
	if !ok {
		return "", fmt.Errorf("서버 주소 %q 에서 체계 · 호스트를 못 읽었다(예: https://fd.example.internal:7420)", clip(rawURL, 120))
	}
	if n := strings.TrimSpace(flagName); n != "" {
		if err := JudgeServerName(n); err != nil {
			return "", err
		}
		if i := cfg.Server(n); i >= 0 {
			if o, _ := OriginOf(serverURL(cfg.Servers[i])); o != origin {
				return "", fmt.Errorf("서버 항목 %s 는 다른 주소(%s)다 - 다른 이름을 주거나 fd setup --url 로 그 항목의 주소부터 바꿔라", n, o)
			}
		}
		return n, nil
	}
	if i := cfg.ServerForOrigin(origin); i >= 0 {
		return cfg.Servers[i].Name, nil
	}
	if len(cfg.Servers) == 0 {
		return DefaultServerName, nil
	}
	u, _ := url.Parse(strings.TrimSpace(rawURL))
	base := strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-':
			return r
		case r >= 'A' && r <= 'Z':
			return r + ('a' - 'A')
		}
		return '-'
	}, u.Hostname()), ".-")
	if len(base) > 56 {
		base = base[:56]
	}
	if JudgeServerName(base) != nil {
		base = "server"
	}
	name := base
	for n := 2; cfg.Server(name) >= 0; n++ {
		name = fmt.Sprintf("%s-%d", base, n)
	}
	return name, nil
}

// UpsertServer 는 서버 항목 하나를 넣거나 고친다. 순수 함수다(사본을 낸다). 같은 이름이면 주소 · 기기 칸만 바꾸고 붙이기 뿌리는 둔다.
func UpsertServer(cfg Config, e ServerEntry) Config {
	cfg.Servers = append([]ServerEntry(nil), cfg.Servers...)
	if i := cfg.Server(e.Name); i >= 0 {
		e.AttachRoots = cfg.Servers[i].AttachRoots
		cfg.Servers[i] = e
		return cfg
	}
	if e.AttachRoots == nil {
		e.AttachRoots = []string{}
	}
	cfg.Servers = append(cfg.Servers, e)
	return cfg
}

// clientFor 는 지금 클라이언트의 전송 · 큐 설정을 그대로 두고 주소 · 토큰만 바꾼 사본이다.
func (a *App) clientFor(rawURL, token string) *Client {
	c := *a.cli
	c.URL, c.Token = strings.TrimRight(strings.TrimSpace(rawURL), "/"), token
	return &c
}

// touchesCurrentCredential 은 그 서버 항목(name · origin)의 토큰을 바꾸면 이 실행의 요청 자격증명이 바뀌는가다. 참이면 자격증명
// 관문(credentialSwitch)을 먼저 지난다.
func (a *App) touchesCurrentCredential(name, origin string) bool {
	cur, _ := OriginOf(a.cli.URL)
	return cur == origin || (name != "" && (a.cli.Endpoint.Server == name || a.cli.Endpoint.TokenServer == name))
}

// runLogin 은 `fd login [<url>] [--name <서버 이름>] [--hold-outbox]` 다.
func (a *App) runLogin(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("login")
	name := fs.String("name", "", "이 서버 항목의 이름(토큰 파일 이름). 비면 같은 주소의 항목, 없으면 default 나 호스트 이름")
	hold := fs.Bool(holdOutboxFlag, false, "지금 자격증명으로 쌓인 아웃박스 줄이 남아 있어도 토큰을 바꾼다(fd setup 과 같은 관문)")
	pos, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if pos == "" {
		pos = fs.Arg(0)
	}
	target := a.cli.URL
	if strings.TrimSpace(pos) != "" {
		target = strings.TrimRight(strings.TrimSpace(pos), "/")
	}
	if why := CredentialTransportRefusal(target, true, a.cli.AllowInsecureHTTP); why != "" {
		fmt.Fprintf(out, "로그인하지 않았다: %s\n", why)
		return 1
	}
	home := homeDir(a.env)
	path, _ := ConfigPath(a.env, home)
	cfg, _, _ := LoadConfig(path)
	server, err := JudgeLoginServerName(cfg, target, *name)
	if err != nil {
		fmt.Fprintf(out, "로그인하지 않았다: %v\n", err)
		return 1
	}
	origin, _ := OriginOf(target)
	if a.touchesCurrentCredential(server, origin) && !a.credentialSwitch(ctx, out, *hold) {
		return 1
	}

	bare := a.clientFor(target, "") // 자격증명 이전 경로다 - 아무 토큰도 안 싣는다
	raw, _, err := bare.do(ctx, http.MethodPost, "/api/v1/device/code",
		map[string]string{"name": a.host, "machine_hint": a.machine}, "")
	if err != nil {
		fmt.Fprintf(out, "로그인하지 않았다: 기기 코드를 못 받았다: %v\n", err)
		return 1
	}
	var code deviceCodeReply
	if err := json.Unmarshal(raw, &code); err != nil || code.DeviceCode == "" || code.UserCode == "" {
		fmt.Fprintln(out, "로그인하지 않았다: 서버의 기기 코드 응답을 읽지 못했다")
		return 1
	}
	verify := target + code.VerificationURI
	fmt.Fprintf(out, "브라우저에서 %s 를 열고 이 코드를 넣어라:\n\n    %s\n\n%s 까지 기다린다(Ctrl-C 로 그만둔다).\n",
		verify, code.UserCode, code.ExpiresAt.Local().Format("15:04:05"))

	got, err := a.pollDeviceToken(ctx, bare, code, origin)
	if err != nil {
		fmt.Fprintf(out, "로그인하지 않았다: %v\n", err)
		return 1
	}
	if err := SaveToken(path, server, StoredToken{Origin: origin, Token: got.Token}); err != nil {
		fmt.Fprintf(out, "토큰을 받았지만 저장하지 못했다(그 토큰은 버린다 - 다시 로그인해라): %v\n", err)
		return 1
	}
	cfg, _, _ = LoadConfig(path) // 기다리는 동안 다른 채널이 고쳤을 수 있다
	cfg = UpsertServer(cfg, ServerEntry{Name: server, URL: target, DeviceID: got.MachineID, Account: got.Login, DeviceName: got.Name})
	if err := SaveConfig(path, cfg); err != nil {
		fmt.Fprintf(out, "토큰은 저장했지만 설정을 저장하지 못했다: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "로그인했다 · 서버 %s (%s) · 계정 %s · 기기 %s (%s)\n", server, target, orDash(got.Login), got.MachineID, orDash(got.Name))
	if got.MachineID != a.machine {
		fmt.Fprintf(out, "★ 이 기기의 id(%s)가 이 머신의 machine-id(%s)와 다르다 - 그 id 의 행이 다른 계정에 있어 새 id 를 받았다. "+
			"로그인 전에 연 세션은 이 토큰으로 이어지지 않는다(새 세션부터 쓴다).\n", got.MachineID, a.machine)
	}
	fmt.Fprintln(out, "★ 지금 도는 세션에는 안 붙는다 — Claude Code 를 다시 시작해야 훅·MCP 가 이 토큰을 본다.")
	return 0
}

// pollDeviceToken 은 승인될 때까지 간격을 두고 교환을 묻는다. 승인 대기(authorization_pending)와 미도달은 다시 묻고, 그 밖의 거절 ·
// 만료는 멈춘다.
func (a *App) pollDeviceToken(ctx context.Context, bare *Client, code deviceCodeReply, origin string) (deviceTokenReply, error) {
	interval := time.Duration(code.IntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 3 * time.Second
	}
	body := map[string]string{"device_code": code.DeviceCode, "origin": origin}
	for {
		if !code.ExpiresAt.IsZero() && a.cli.Now().After(code.ExpiresAt) {
			return deviceTokenReply{}, errors.New("코드가 승인되지 않은 채 만료됐다 - fd login 을 다시 해라")
		}
		if err := loginSleep(ctx, interval); err != nil {
			return deviceTokenReply{}, fmt.Errorf("기다리다 멈췄다: %w", err)
		}
		raw, _, err := bare.do(ctx, http.MethodPost, "/api/v1/device/token", body, "")
		var ae *APIError
		switch {
		case err == nil:
			var got deviceTokenReply
			if jerr := json.Unmarshal(raw, &got); jerr != nil || got.Token == "" || got.MachineID == "" {
				return deviceTokenReply{}, errors.New("서버의 토큰 응답을 읽지 못했다")
			}
			return got, nil
		case errors.As(err, &ae) && ae.Code == "authorization_pending":
			continue
		case Unreachable(err, 0):
			a.log.Warn("기기 토큰 교환이 서버에 닿지 않았다 - 다시 묻는다", "error", clip(err.Error(), 200))
			continue
		default:
			return deviceTokenReply{}, err
		}
	}
}

// runLogout 은 `fd logout [--server <이름>] [--hold-outbox]` 다. 기기 토큰이면 서버에서 그 기기를 철회한 뒤 토큰 파일을 지운다.
// 서버에 못 닿으면 **지우지 않는다** - 지우면 철회되지 않은 토큰이 서버에 살아 남는데 그것을 돌려줄 손잡이가 사라진다.
func (a *App) runLogout(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("logout")
	name := fs.String("server", "", "로그아웃할 서버 항목(비면 지금 요청이 가는 서버)")
	hold := fs.Bool(holdOutboxFlag, false, "지금 자격증명으로 쌓인 아웃박스 줄이 남아 있어도 토큰을 지운다(fd setup 과 같은 관문)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	home := homeDir(a.env)
	path, _ := ConfigPath(a.env, home)
	cfg, _, _ := LoadConfig(path)
	server := strings.TrimSpace(*name)
	if server == "" {
		server = a.cli.Endpoint.TokenServer
	}
	if server == "" {
		server = a.cli.Endpoint.Server
	}
	i := cfg.Server(server)
	if i < 0 {
		fmt.Fprintf(out, "로그아웃할 서버 항목이 없다(%s) - fd whoami 로 지금 서버를 본다\n", orDash(server))
		return 1
	}
	st, found, _ := cfg.storedToken(path, server)
	if !found {
		fmt.Fprintf(out, "서버 %s 에 저장된 토큰이 없다 - 로그인돼 있지 않다\n", server)
		return 0
	}
	origin, _ := OriginOf(serverURL(cfg.Servers[i]))
	if a.touchesCurrentCredential(server, origin) && !a.credentialSwitch(ctx, out, *hold) {
		return 1
	}
	if kind, ok := auth.KindOf(st.Token); ok && kind == auth.DeviceToken {
		if st.Origin != origin {
			fmt.Fprintf(out, "로그아웃하지 않았다: 서버 %s 의 토큰은 다른 주소(%s)에서 받은 것이라 %s 에 철회를 묻지 않는다\n", server, clip(st.Origin, 120), origin)
			return 1
		}
		if err := a.revokeOwnDevice(ctx, a.clientFor(serverURL(cfg.Servers[i]), st.Token)); err != nil {
			fmt.Fprintf(out, "로그아웃하지 않았다(토큰 파일은 그대로 둔다): %v\n", err)
			return 1
		}
		fmt.Fprintf(out, "서버 %s 에서 이 기기를 철회했다\n", server)
	} else {
		fmt.Fprintf(out, "서버 %s 의 토큰은 기기 토큰이 아니다(공용 토큰) - 서버에서는 철회하지 않고 이 머신에서만 지운다\n", server)
	}
	if err := RemoveToken(path, server); err != nil {
		fmt.Fprintf(out, "토큰 파일을 지우지 못했다: %v\n", err)
		return 1
	}
	cfg, _, _ = LoadConfig(path)
	if i := cfg.Server(server); i >= 0 {
		cfg.Servers = append([]ServerEntry(nil), cfg.Servers...)
		cfg.Servers[i].DeviceID, cfg.Servers[i].Account, cfg.Servers[i].DeviceName = "", "", ""
		if err := SaveConfig(path, cfg); err != nil {
			fmt.Fprintf(out, "토큰은 지웠지만 설정을 저장하지 못했다: %v\n", err)
			return 1
		}
	}
	fmt.Fprintf(out, "로그아웃했다 · 서버 %s 의 토큰 파일을 지웠다\n", server)
	return 0
}

// revokeOwnDevice 는 그 기기 토큰의 기기를 그 토큰으로 철회한다. 이미 철회 · 알 수 없는 토큰(401)이면 철회된 것으로 본다.
func (a *App) revokeOwnDevice(ctx context.Context, c *Client) error {
	me, err := fetchWhoAmI(ctx, c)
	var ae *APIError
	if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
		return nil
	}
	if err != nil {
		return fmt.Errorf("서버에 기기를 묻지 못했다: %w", err)
	}
	if me.MachineID == "" {
		return errors.New("서버가 이 토큰의 기기를 답하지 않았다")
	}
	_, _, err = c.do(ctx, http.MethodPost, "/api/v1/devices/"+url.PathEscape(me.MachineID)+"/revoke", map[string]string{}, FreshKey(""))
	if errors.As(err, &ae) && ae.Status == http.StatusUnauthorized {
		return nil
	}
	if err != nil {
		return fmt.Errorf("기기 철회가 실패했다: %w", err)
	}
	return nil
}

// runWhoAmI 는 `fd whoami` 다. 지금 요청이 가는 서버와, 그 서버가 이 자격증명을 누구로 읽는지를 낸다.
func (a *App) runWhoAmI(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("whoami")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ep := a.cli.Endpoint
	fmt.Fprintf(out, "서버 %s · %s (%s)\n", orDash(ep.Server), a.cli.URL, ep.URLSource)
	fmt.Fprintf(out, "토큰 %s\n", ep.TokenSource)
	me, err := fetchWhoAmI(ctx, a.cli)
	if err != nil {
		fmt.Fprintf(out, "서버가 답하지 않았다: %v\n", err)
		return 1
	}
	if me.AccountID == "" {
		fmt.Fprintf(out, "주체 %s · 계정 없음 - fd login 으로 기기 토큰을 받는다\n", orDash(me.Kind))
		return 0
	}
	fmt.Fprintf(out, "주체 %s · 계정 %s (%s) · 역할 %s\n", me.Kind, me.Login, orDash(me.DisplayName), orDash(me.Role))
	if me.MachineID != "" {
		fmt.Fprintf(out, "기기 %s (%s)", me.MachineID, orDash(me.MachineName))
		if me.MachineID != a.machine {
			fmt.Fprintf(out, " · 이 머신의 machine-id 는 %s 다", a.machine)
		}
		fmt.Fprintln(out)
	}
	return 0
}

// fetchWhoAmI 는 그 클라이언트의 자격증명을 서버가 누구로 읽는지다. 캐시를 안 탄다(Client.Read 가 아니다) - 「지금 누구인가」에
// 낡은 답을 내면 그 질문 자체가 무의미하다.
func fetchWhoAmI(ctx context.Context, c *Client) (whoAmIReply, error) {
	raw, _, err := c.do(ctx, http.MethodGet, "/api/v1/whoami", nil, "")
	if err != nil {
		return whoAmIReply{}, err
	}
	var me whoAmIReply
	if err := json.Unmarshal(raw, &me); err != nil {
		return whoAmIReply{}, errors.New("서버의 whoami 응답을 읽지 못했다")
	}
	return me, nil
}
