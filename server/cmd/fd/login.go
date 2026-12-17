package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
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
	// InviteBound 는 서버가 이 코드를 요청 본문의 초대(invite)에 묶었는가다. 초대 로그인을 모르는 옛 서버는 그 칸을 버리고 이 칸을 안
	// 싣는다(거짓) - fd login --invite 는 그때 선다(코드를 쳐도 가입이 아니다).
	InviteBound bool `json:"invite_bound"`
	// ★ 힌트를 걷었는지는 이 응답에 없다(무인증 응답이라 그 기기 행의 사실을 흘리지 않는다) - 승인 화면과 교환 응답(HintReason)이 말한다.
}

// codeInviteRefused 는 서버가 기기 코드 요청의 초대를 받지 않을 때(없음 · 만료 · 철회 · 이미 씀 - 사유를 안 가른다)의 오류 코드다(404).
const codeInviteRefused = "invite_refused"

type deviceTokenReply struct {
	Token     string `json:"token"`
	MachineID string `json:"machine_id"`
	AccountID string `json:"account_id"`
	Login     string `json:"login"`
	Name      string `json:"name"`
	HintUsed  bool   `json:"hint_used"`
	// HintReason 은 서버가 machine-id 를 기기 id 로 쓰거나 안 쓴 사유다(store.HintVerdict.Reason).
	HintReason string `json:"hint_reason"`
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
	// Board 는 서버 보드의 탑재 이름(`fd-<포트>-<꼬리>`)이다 - 옛 서버는 안 준다(빈 글).
	Board string `json:"board"`
}

// BoardURL 은 서버 주소 base 와 whoami 의 탑재 이름으로 지은 보드 주소다. 순수 함수다. 이름이 탑재 이름의 꼴이 아니면(옛 서버 · 이상한
// 응답) 빈 글이다 - 서버가 준 글을 주소로 이어 붙이지 않는다.
func BoardURL(base, board string) string {
	if !boardMountShape.MatchString(board) {
		return ""
	}
	return strings.TrimRight(base, "/") + "/" + board + "/"
}

// boardMountShape 는 탑재 이름의 꼴이다(api.MountName - 포트와 32자 16진 꼬리).
var boardMountShape = regexp.MustCompile(`^fd-[0-9]{1,5}-[0-9a-f]{32}$`)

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
			return n, nil
		}
		// 같은 주소의 항목이 이미 있으면 두 번째 이름을 안 만든다(JudgeServerEntries) - 한 origin 에 항목이 둘이면 어느 토큰을 실을지가
		// 그 origin 으로는 안 갈린다.
		if m := cfg.ServersForOrigin(origin); len(m) > 0 {
			return "", fmt.Errorf("이 주소(%s)는 이미 서버 항목 %s 다 - 한 주소에는 항목 하나만 둔다(--name %s 로 다시 로그인하면 그 항목의 토큰을 바꾼다)",
				origin, cfg.Servers[m[0]].Name, cfg.Servers[m[0]].Name)
		}
		return n, nil
	}
	if m := cfg.ServersForOrigin(origin); len(m) > 0 {
		return cfg.Servers[m[0]].Name, nil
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
		e.AttachRoots, e.AttachFor, e.AttachIDs = cfg.Servers[i].AttachRoots, cfg.Servers[i].AttachFor, cfg.Servers[i].AttachIDs
		cfg.Servers[i] = e
		return cfg
	}
	if e.AttachRoots == nil {
		e.AttachRoots = []string{}
	}
	cfg.Servers = append(cfg.Servers, e)
	return cfg
}

// clientFor 는 지금 클라이언트의 큐 설정을 그대로 두고 주소 · 토큰 · 평문 동의를 바꾼 사본이다. 전송은 새로 짓는다 - 지금 클라이언트가
// 묶기가 깨져 모든 요청을 거절하는 전송(Endpoint.Refuse)이어도 사람이 명시한 주소로는 간다. 고정 인증서는 같은 주소일 때만 물려받는다.
//
// ★ 평문 동의는 물려받지 않고 부르는 쪽이 그 주소의 것을 준다(grant.Consent - PlaintextKey 꼴, 없으면 빈 글). 동의는 주소 하나의 것이라
// 다른 주소의 사본에 실리면 안 된다 - 실려도 맞대기(PlaintextConsentCovers)가 거절하지만, 전송(plaintextRoute)과 판정을 한 값으로 짓는다.
// grant.Record 면 이 실행에서 사람이 방금 한 허락이라(아직 파일에 없다) 보낼 때 철회를 다시 재지 않는다. 아니면 설정에서 읽은 동의라
// 지금 클라이언트의 감시(consentWatch)를 물려받아 보낼 때마다 다시 잰다.
func (a *App) clientFor(rawURL string, cred Credential, grant plaintextAsk) *Client {
	c := *a.cli
	c.URL, c.Token, c.DeviceLogin = strings.TrimRight(strings.TrimSpace(rawURL), "/"), cred.Token, cred.DeviceLogin
	c.PlaintextConsent = grant.Consent
	if grant.Record {
		c.consentWatch = nil
	}
	pin := ""
	if c.URL == a.cli.URL && a.cli.Endpoint.Refuse == "" {
		pin = a.cli.Endpoint.PinCert
	}
	c.HTTP, _ = newHTTPClient(a.cli.HTTP.Timeout, pin, plaintextRoute(c.URL, grant.Consent))
	c.Endpoint.Refuse = ""
	return &c
}

// withGrant 는 이번 실행에서 받은 허락(grant - fd login · fd setup 의 askPlaintext 가 Record 로 낸 것)이 c 의 주소를 글자 그대로 덮으면
// 그 허락으로 지은 사본이다. 아니면 c 그대로다. 묶기가 깨져 모든 요청을 거절하는 클라이언트(Endpoint.Refuse)는 그대로 둔다.
//
// ★ 자격증명 관문(credentialSwitch)이 쓴다. 허락은 설정에 적히기 전이라(로그인이 끝날 때 적는다) 설정의 기록만 보는 관문은 그 주소로 쌓인
// 아웃박스 줄을 동의 없음으로 거절하고, 사람이 방금 허락했는데도 로그인이 「남은 줄」로 섰다.
func (a *App) withGrant(c *Client, grant plaintextAsk) *Client {
	if !grant.Record || c.Endpoint.Refuse != "" || !PlaintextConsentCovers(grant.Consent, c.URL) {
		return c
	}
	return a.clientFor(c.URL, c.credential(), grant)
}

// credentialClient 는 서버 항목 name 의 지금 자격증명 - 주소 rawURL 과 그 origin 에 묶인 저장된 토큰(없으면 무토큰) · 그 주소의 평문 동의 -
// 을 싣는 클라이언트다.
// 그 항목의 토큰을 바꾸는 자리(fd login · logout · setup)가 관문(credentialSwitch)을 **바꾸는 대상의 이 자격증명**으로 잰다 - 이 실행의
// 요청 자격증명(a.cli)으로 재면 A 저장소에서 B 서버를 로그아웃할 때 B 의 남은 줄을 안 보고 토큰을 철회한다.
func (a *App) credentialClient(cfg Config, path, name, rawURL string) *Client {
	var cred Credential
	if tf, found, _, _ := cfg.TokenFor(path, name, rawURL); found {
		cred = tf.Credential()
	}
	return a.clientFor(rawURL, cred, plaintextAsk{Consent: plaintextConsentURL(cfg, rawURL)})
}

// plaintextConsentURL 은 그 주소를 덮는 살아 있는 평문 동의의 주소다(없으면 빈 글).
func plaintextConsentURL(cfg Config, rawURL string) string {
	pc, _ := cfg.PlaintextConsentAt(rawURL)
	return pc.URL
}

// loginClaimed 는 loginClaim 의 답이다.
type loginClaimed struct {
	Hint  string // 내밀 기기 id 힌트
	Proof string // 소유 증명(지금 쥔 기기 토큰) - 비면 안 싣는다
	// URL 은 기기 코드 요청 · 교환을 보낼 서버 주소다. proof 를 실으면 그 proof 가 묶인 주소다.
	URL string
}

// loginClaim 은 fd login 이 기기 코드 요청 · 교환에 내밀 기기 id 힌트(hint)와 소유 증명(proof), 그리고 그 둘을 보낼 주소다. 순수 계산이다
// (토큰 파일을 읽기만 한다).
//
// proof 는 그 서버 항목이 그 origin 에서 받아 지금 쥔 기기 토큰이다(없으면 빈 글) - 서버는 토큰이 달린 기기 행을 그 토큰을 내민
// 머신에게만 이어 준다(store.JudgeHintAdoption 의 소유 증명). hint 는 그 토큰과 함께 받은 기기 id(토큰 파일), 없으면 그 서버 항목이 같은
// origin 에서 받은 기기 id(설정의 표시 사실), 없으면 이 머신의 machine-id 다 - 다시 로그인하면 그 행을 이어 받아 옛 토큰을 갈아 끼운다.
//
// ★ 앞선 판은 언제나 machine-id 를 내밀었다. 첫 로그인에서 서버가 machine-id 를 걷어 새 id 를 냈으면(남의 행 등) 다시 로그인할 때마다
// 또 새 행을 받고, 옛 행의 토큰은 살아 남았다.
// ★ 토큰 파일의 기기 id 가 먼저다 - 교환 뒤 설정 쓰기가 실패하면(SaveTokenThenConfig) 설정의 기기 id 는 옛 것이거나 없는데, proof 는
// 새 토큰이다. 두 값이 다른 행을 가리키면 서버는 그 행을 이어 주지 않는다.
// ★ 초대 로그인(invited)은 저장된 항목의 주소가 target 과 **기준 경로까지** 같을 때만 그 항목의 proof · 기기 id 를 싣는다(아웃박스
// 묶음과 같은 판정 - OutboxBinding 의 server). 주소는 받은 링크가 정하므로, 출처만 맞대면 같은 호스트의 다른 기준 경로(다른 서비스)로
// 이 기기의 토큰을 보낸다. 어긋나면 이 머신의 machine-id 만 내민다 - 새 기기 행으로 들어간다.
// ★ 주소 로그인(invited 거짓)도 같다: 저장된 항목의 주소와 target 이 출처 + **이스케이프된 기준 경로**까지 같을 때만 싣는다
// (sameServerAddress). 같은 호스트 · 포트의 /a 에 로그인한 기기가 fd login <호스트>/b 를 하면 항목은 출처로 /a 의 것을 고르는데
// (JudgeLoginServerName), 그때 /a 의 토큰을 /b 의 proof 로 보내면 /b 에 한 평문 동의 · 로그인이 /a 의 자격증명을 넘기는 일이 된다.
// 요청은 target 으로 간다 - 맞았으면 저장된 주소와 같은 자리다(이스케이프 꼴까지 같다).
// ★ 맞아서 proof 를 실으면 요청은 **저장된 항목의 주소**로 간다(URL) - 링크에서는 초대 토큰만 꺼낸다. 판정은 정리한 경로로 맞대지만
// 요청은 링크의 원래 경로(`/x%2F..%2Fa` 같은 꼴)로 나가므로, 이스케이프된 경로를 가르는 프록시 뒤에서는 판정을 지난 링크가 다른 서비스로
// 그 토큰을 보낸다. 저장된 주소는 이 기기 토큰을 Authorization 에 싣고 가는 그 주소다. proof 를 안 실으면 링크의 주소 그대로다.
func loginClaim(cfg Config, path, server, target, machine string, invited bool) loginClaimed {
	c := loginClaimed{Hint: machine, URL: target}
	origin, _ := OriginOf(target)
	i := cfg.Server(server)
	proofTo := target
	if invited {
		if i < 0 {
			return c
		}
		stored := serverURL(cfg.Servers[i])
		bound, _ := OutboxBinding(stored, "")
		if want, _ := OutboxBinding(target, ""); bound != want {
			return c
		}
		proofTo = stored
	} else if i < 0 || !sameServerAddress(serverURL(cfg.Servers[i]), target) {
		return c
	}
	if i >= 0 {
		s := cfg.Servers[i]
		if o, ok := OriginOf(serverURL(s)); ok && o == origin && strings.TrimSpace(s.DeviceID) != "" {
			c.Hint = strings.TrimSpace(s.DeviceID)
		}
	}
	tf, found, _, _ := cfg.TokenFor(path, server, proofTo)
	if !found {
		return c
	}
	if kind, ok := auth.KindOf(tf.Token); !ok || kind != auth.DeviceToken {
		return c
	}
	if tf.DeviceID != "" {
		c.Hint = tf.DeviceID
	}
	c.Proof, c.URL = tf.Token, proofTo
	return c
}

// loginClient 는 그 주장(loginClaimed)을 보낼 무토큰 클라이언트다 - 자격증명 이전 경로라 Authorization 은 안 싣는다(소유 증명은 본문의
// proof 하나). proof 를 실으면 그 주소의 기준 경로 밖으로 가는 리다이렉트도 따라가지 않는다(checkRedirectWithin) - 같은 출처의 다른
// 서비스로 가는 307 · 308 이 그 본문(proof)을 다시 보낸다.
//
// ★ 토큰이 없어도 그 요청(POST - 본문에 proof · 초대 · 폴링 코드)은 전송 판정을 지난다(Client.do - 무자격증명 GET /healthz 만 실을 것이
// 없다). grant 는 이 실행이 그 주소에 받은(또는 설정에 있는) 평문 동의다 - 동의가 claim.URL 을 글자 그대로 덮지 않으면 첫 요청부터
// 보내기 전에 거절한다.
func (a *App) loginClient(claim loginClaimed, grant plaintextAsk) *Client {
	c := a.clientFor(claim.URL, Credential{}, grant)
	if claim.Proof != "" {
		c.HTTP.CheckRedirect = checkRedirectWithin(c.URL)
	}
	return c
}

// runLogin 은 `fd login [<url>] [--name <서버 이름>] [--hold-outbox]` 와 `fd login --invite - [--name …]`(login_invite.go) 다.
func (a *App) runLogin(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("login")
	name := fs.String("name", "", "이 서버 항목의 이름(토큰 파일 이름). 비면 같은 주소의 항목, 없으면 default 나 호스트 이름")
	allowHTTP := fs.String(AllowHTTPFlag, "", allowHTTPUsage)
	hold := fs.Bool(holdOutboxFlag, false, "지금 자격증명으로 쌓인 아웃박스 줄이 남아 있어도 토큰을 바꾼다(fd setup 과 같은 관문)")
	inviteFlag := fs.String("invite", "", "초대 링크로 가입하며 이 기기를 로그인한다. - 이면 표준 입력에서 한 줄을 읽는다(링크를 인자로 주면 셸 기록 · "+
		"프로세스 인자에 남는다). 서버 주소는 링크에서 읽는다")
	pos, rest := TakeFirstPositional(args)
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if pos == "" {
		pos = fs.Arg(0)
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	target, invite, err := a.loginTarget(pos, *inviteFlag, given["invite"])
	if err != nil {
		fmt.Fprintf(out, "로그인하지 않았다: %v\n", err)
		return 1
	}
	// 주소 꼴(체계 · 호스트)부터 거절한다. 평문 http 원격의 판정은 아래 평문 동의 관문이 한다.
	if why := CredentialTransportRefusal(target, true, Credential{}, true, ""); why != "" {
		fmt.Fprintf(out, "로그인하지 않았다: %s\n", why)
		return 1
	}
	home := homeDir(a.env)
	path, _ := ConfigPath(a.env, home)
	// ★ 고칠 설정을 못 읽으면 서버에 묻기 전에 선다 - 교환이 끝나면 서버는 옛 토큰을 이미 갈았는데 그 결과를 설정에 못 남긴다.
	cfg, err := readConfigForWrite(path)
	if err != nil {
		fmt.Fprintf(out, "로그인하지 않았다: %v\n", err)
		return 1
	}
	server, err := JudgeLoginServerName(cfg, target, *name)
	if err != nil {
		fmt.Fprintf(out, "로그인하지 않았다: %v\n", err)
		return 1
	}
	// ★ 여기부터 서버 주소는 claim.URL 하나다 - 동의 · 요청 · 저장 · 안내가 같은 주소를 쓴다. proof 를 실은 초대 로그인이면 저장된 항목의
	//   주소다(loginClaim) - 링크의 꼴로 항목 주소를 덮지 않는다.
	claim := loginClaim(cfg, path, server, target, a.machine, invite != nil)
	origin, _ := OriginOf(claim.URL)
	// ★ 평문 동의는 비밀을 처음 보내기 **전에** 받는다 - 아웃박스 비우기(credentialSwitch)보다도 먼저다(거절이면 아무것도 안 바꾼다).
	//   묻는 주소는 비밀이 실제로 가는 그 주소(claim.URL)다. 초대 링크의 주소도 여기서 같은 판정을 지난다(링크가 동의를 대신하지 않는다).
	plain, err := a.askPlaintext(out, cfg, claim.URL, *allowHTTP, given[AllowHTTPFlag])
	if err != nil {
		fmt.Fprintf(out, "로그인하지 않았다: %v\n", err)
		return 1
	}
	entryURL := target
	if i := cfg.Server(server); i >= 0 {
		entryURL = serverURL(cfg.Servers[i])
	}
	if !a.credentialSwitch(ctx, out, *hold, a.credentialClient(cfg, path, server, entryURL), plain) {
		return 1
	}
	bare := a.loginClient(claim, plain)
	code, ok := a.requestDeviceCode(ctx, out, bare, claim.Hint, claim.Proof, invite)
	if !ok {
		return 1
	}
	got, err := a.pollDeviceToken(ctx, bare, code, origin, claim.Proof)
	if err != nil {
		fmt.Fprintf(out, "로그인하지 않았다: %v\n", err)
		return 1
	}
	// ★ 교환이 끝난 순간 서버는 그 행의 옛 토큰을 이미 갈았다 - 새 토큰을 **토큰 파일에 먼저** 쓰고 되돌리지 않는다(SaveTokenThenConfig).
	//   기다리는 동안 다른 채널이 설정을 고쳤을 수 있다 - 설정은 같은 잠금 안에서 다시 읽고 그 위에 얹는다.
	// 토큰은 받은 주소(claim.URL)의 origin · 기준 경로에 묶는다(StoredToken.BoundTo) - 같은 출처의 다른 기준 경로로는 안 실린다.
	st, _ := storedTokenAt(claim.URL, got.Token, got.MachineID) // claim.URL 은 OriginOf 를 지났다(JudgeLoginServerName)
	saved, err := SaveTokenThenConfig(path, TokenChange{Server: server, Token: &st},
		func(cfg *Config) error {
			if name, jerr := JudgeLoginServerName(*cfg, claim.URL, server); jerr != nil || name != server {
				return fmt.Errorf("기다리는 동안 설정의 서버 항목이 바뀌었다(%v)", jerr)
			}
			*cfg = UpsertServer(*cfg, ServerEntry{Name: server, URL: claim.URL, DeviceID: got.MachineID, Account: got.Login, DeviceName: got.Name})
			if plain.Record {
				*cfg = WithPlaintextConsent(*cfg, server, plain.Consent, a.cli.Now())
			}
			return nil
		})
	switch {
	case err != nil && saved:
		fmt.Fprintf(out, "로그인을 마치지 못했다: 서버가 준 새 토큰은 %s 에 저장했다(그 주소 %s 로 가는 요청에만 실린다 - 서버는 옛 토큰을 이미 "+
			"갈았다), 설정은 못 고쳤다: %v\n그 까닭을 고친 뒤 fd login %s --name %s 을 다시 하면 이 토큰으로 같은 기기 행(%s)을 이어 받는다\n",
			TokenPath(path, server), origin, err, claim.URL, server, got.MachineID)
		return 1
	case err != nil:
		fmt.Fprintf(out, "로그인을 마치지 못했다: 새 토큰을 저장하지 못했다 - 서버는 이 기기의 옛 토큰을 이미 갈았으니 까닭을 고친 뒤 fd login 을 "+
			"다시 한다(소유자 · 관리자가 그 기기 행을 이어 주거나 새 행을 받는다): %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "로그인했다 · 서버 %s (%s) · 계정 %s · 기기 %s (%s)\n", server, claim.URL, orDash(got.Login), got.MachineID, orDash(got.Name))
	if plain.Record {
		fmt.Fprintf(out, "★ 평문 동의를 서버 항목 %s 에 적었다(%s) - 이 주소로만 평문 http 로 자격증명을 싣는다. 주소가 바뀌면 다시 묻는다\n",
			server, plain.Consent)
	}
	if got.MachineID != claim.Hint {
		fmt.Fprintf(out, "★ 이 기기의 id(%s)가 내민 기기 id(%s)와 다르다 - 서버가 그 id 의 행을 이어 주지 않아 새 id 를 받았다(%s). "+
			"로그인 전에 연 세션은 이 토큰으로 이어지지 않는다(새 세션부터 쓴다).\n", got.MachineID, claim.Hint, orDash(got.HintReason))
	}
	fmt.Fprintln(out, "★ 지금 도는 세션에는 안 붙는다 — Claude Code 를 다시 시작해야 훅·MCP 가 이 토큰을 본다.")
	fmt.Fprintln(out, "보드 주소는 fd whoami 가 보인다(「보드」 줄).")
	return 0
}

// loginTarget 은 fd login 이 갈 서버 주소와 실을 초대다(초대가 없으면 nil). 초대 링크를 주면 주소는 그 링크의 것이다 - 서버 주소 인자와
// 함께 주면 어느 주소인지 모르므로 거절한다. 둘 다 없으면 지금 요청이 가는 주소다. invited 는 --invite 를 명령줄에 적었는가다(빈 값이어도
// 참 - 빈 값은 resolveInviteLink 가 거절한다).
func (a *App) loginTarget(pos, inviteFlag string, invited bool) (string, *InviteLink, error) {
	pos = strings.TrimSpace(pos)
	switch {
	case invited && pos != "":
		return "", nil, errors.New("--invite 와 서버 주소 인자를 함께 줬다 - 서버 주소는 초대 링크에서 읽는다. 하나만 준다")
	case invited:
		inv, err := resolveInviteLink(inviteFlag, a.stdin, readerIsTerminal)
		if err != nil {
			return "", nil, err
		}
		return inv.Server, &inv, nil
	case pos != "":
		return strings.TrimRight(pos, "/"), nil, nil
	}
	return a.cli.URL, nil, nil
}

// requestDeviceCode 는 기기 코드 하나를 받고 사람이 할 일을 화면에 낸다. 받지 못했거나 이 흐름을 이어 갈 수 없으면(서버가 초대를 받지
// 않았다 · 초대 로그인을 모르는 옛 서버다) 까닭을 내고 거짓이다.
//
// ★ 초대 토큰은 요청 본문에만 싣는다. 화면 · 오류에 다시 찍지 않는다 - 안내는 「방금 넣은 링크」라고만 하고, 옛 서버 안내도 서버 주소만
// 싣는다. 옛 서버는 모르는 칸을 버리므로 코드는 나오지만 초대에 안 묶였다(invite_bound 없음) - 그 코드를 승인해도 가입이 아니라 선다.
func (a *App) requestDeviceCode(ctx context.Context, out io.Writer, bare *Client, hint, proof string, invite *InviteLink) (deviceCodeReply, bool) {
	req := map[string]string{"name": a.host, "machine_hint": hint, "proof": proof}
	if invite != nil {
		req["invite"] = invite.Token
	}
	raw, _, err := bare.do(ctx, http.MethodPost, "/api/v1/device/code", req, "")
	var ae *APIError
	switch {
	case invite != nil && errors.As(err, &ae) && ae.Code == codeInviteRefused:
		fmt.Fprintf(out, "로그인하지 않았다: 서버가 이 초대를 받지 않았다(없거나 · 만료됐거나 · 철회됐거나 · 이미 썼다 - 초대한 사람에게 새 링크를 받는다): %s\n", deviceCodeFailure(err, invite))
		return deviceCodeReply{}, false
	case err != nil:
		fmt.Fprintf(out, "로그인하지 않았다: 기기 코드를 못 받았다: %s\n", deviceCodeFailure(err, invite))
		return deviceCodeReply{}, false
	}
	var code deviceCodeReply
	if err := json.Unmarshal(raw, &code); err != nil || code.DeviceCode == "" || code.UserCode == "" {
		fmt.Fprintln(out, "로그인하지 않았다: 서버의 기기 코드 응답을 읽지 못했다")
		return deviceCodeReply{}, false
	}
	// ★ 승인 화면 주소는 이 CLI 가 기준 주소에 고정 경로를 붙여 짓는다 - 서버가 돌려준 verification_uri 는 쓰지 않는다. 그 값을 이어
	//   붙이면(`@다른호스트` · 절대 주소) 인가한 서버와 다른 호스트를 사람에게 승인 화면으로 보일 수 있다(평문이면 끼어든 쪽이 지을 수 있다).
	verify := bare.URL + api.DeviceVerifyPath
	until := code.ExpiresAt.Local().Format("15:04:05")
	switch {
	case invite != nil && !code.InviteBound:
		fmt.Fprintf(out, "로그인하지 않았다: 이 서버는 초대 로그인을 모른다 - 브라우저로 초대 링크를 열어 가입한 뒤 fd login %s 를 해라\n", bare.URL)
		return deviceCodeReply{}, false
	case invite != nil:
		fmt.Fprintf(out, "방금 넣은 초대 링크를 브라우저로 열어 가입하고, 가입 화면 「함께 승인할 기기」에서 이 코드를 골라라:\n\n    %s\n\n"+
			"다른 기기 · 주소에서 가입했으면 %s 에서 이 코드를 쳐라. %s 까지 기다린다(Ctrl-C 로 그만둔다).\n", code.UserCode, verify, until)
	default:
		fmt.Fprintf(out, "브라우저에서 %s 를 열고 이 코드를 넣어라:\n\n    %s\n\n"+
			"(이 브라우저가 보드를 연 적이 없어 그 주소가 안내만 보이면 로그인한 기기의 fd whoami 가 보이는 보드 주소에서 「기기 승인」을 연다)\n"+
			"%s 까지 기다린다(Ctrl-C 로 그만둔다).\n",
			verify, code.UserCode, until)
	}
	return code, true
}

// pollDeviceToken 은 승인될 때까지 간격을 두고 교환을 묻는다. 승인 대기(authorization_pending)와 미도달은 다시 묻고, 그 밖의 거절 ·
// 만료는 멈춘다.
//
// ★ 서버가 slow_down(폴링이 간격보다 잦다)을 내면 간격을 5초 늘린다(RFC 8628 의 그 규칙) - 같은 간격으로 계속 치면 계속 거절된다.
func (a *App) pollDeviceToken(ctx context.Context, bare *Client, code deviceCodeReply, origin, proof string) (deviceTokenReply, error) {
	interval := time.Duration(code.IntervalSeconds) * time.Second
	if interval <= 0 {
		interval = 3 * time.Second
	}
	body := map[string]string{"device_code": code.DeviceCode, "origin": origin, "proof": proof}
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
		case errors.As(err, &ae) && ae.Code == "slow_down":
			interval += 5 * time.Second
			continue
		case Unreachable(err, 0):
			a.log.Warn("기기 토큰 교환이 서버에 닿지 않았다 - 다시 묻는다", "error", failureClass(err))
			continue
		default:
			return deviceTokenReply{}, deviceTokenFailure(err)
		}
	}
}

// deviceTokenRefusals 는 교환 거절 코드마다 이 CLI 가 내는 문구다(deviceTokenFailure). 서버의 문장은 안 싣는다.
var deviceTokenRefusals = map[string]string{
	"device_code_unknown":      "서버가 이 기기 코드를 모른다(만료돼 치워졌거나, 승인한 계정의 암호 재설정으로 지워졌거나, 다른 서버의 것) - fd login 을 다시 해라",
	"device_code_expired":      "기기 코드가 승인되지 않은 채 만료됐다 - fd login 을 다시 해라",
	"device_code_already_used": "이 기기 코드는 이미 토큰으로 바뀌었다(한 번만 쓴다) - fd login 을 다시 해라",
	"device_revoked":           "이어 받을 기기 행이 그사이 철회됐다 - fd login 을 다시 해라",
	"account_disabled":         "승인한 계정이 꺼져 있다 - 관리자에게 물어라",
}

// deviceTokenFailure 는 교환 실패의 글이다. 순수 함수다. 이 CLI 의 고정 문구(아는 거절 코드면 그 문구) + 상태 수만 싣는다 - 교환
// 요청은 폴링 비밀(auth.DeviceCode)을 실었고, 서버 · 프록시 · 전송 층이 돌려준 글은 그것을 어떤 꼴로든 되비출 수 있다(deviceCodeFailure
// 와 같은 규율 - 글자 맞추기 가림은 그 꼴을 다 알아보지 못한다).
func deviceTokenFailure(err error) error {
	var ae *APIError
	if errors.As(err, &ae) {
		if why, ok := deviceTokenRefusals[ae.Code]; ok {
			return fmt.Errorf("%s(%s)", why, failureClass(err))
		}
	}
	return fmt.Errorf("기기 토큰으로 바꾸지 못했다: %s - 폴링 비밀을 실은 요청이라 서버 · 전송 층이 돌려준 글은 보이지 않는다", failureClass(err))
}

// runLogout 은 `fd logout [--server <이름>] [--hold-outbox]` 다. 그 서버 항목의 토큰 파일을 지운다 - 기기 토큰이면 서버에서 그 기기를
// 철회한 뒤에만. 서버에 못 닿으면 **지우지 않는다** - 지우면 철회되지 않은 토큰이 서버에 살아 남는데 그것을 돌려줄 손잡이가 사라진다.
//
// ★ 관문(credentialSwitch)은 **그 항목의 지금 자격증명**으로 잰다(credentialClient) - 지우는 것이 그 자격증명이고, 그것으로 쌓인 줄이
// 갈 곳을 잃는다. 이 실행의 요청 자격증명(다른 저장소 · 다른 서버일 수 있다)으로 재면 그 줄을 안 보고 철회한다.
// ★ 거울 칸의 공용 토큰(config.json 의 token - 옛 판 fd 가 읽는다)은 여기서 안 지운다. 그것은 fd setup --clear-token 하나로만 지운다.
func (a *App) runLogout(ctx context.Context, args []string, out io.Writer) int {
	fs := newFlagSet("logout")
	name := fs.String("server", "", "로그아웃할 서버 항목(비면 지금 요청이 가는 서버)")
	hold := fs.Bool(holdOutboxFlag, false, "그 서버의 지금 자격증명으로 쌓인 아웃박스 줄이 남아 있어도 토큰을 지운다(fd setup 과 같은 관문)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	home := homeDir(a.env)
	path, _ := ConfigPath(a.env, home)
	// ★ 고칠 설정을 못 읽으면 철회하기 전에 선다 - 철회한 뒤 토큰 파일 · 설정을 못 고치면 죽은 토큰만 남는다.
	cfg, err := readConfigForWrite(path)
	if err != nil {
		fmt.Fprintf(out, "로그아웃하지 않았다: %v\n", err)
		return 1
	}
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
	st, found, _ := LoadToken(path, server)
	if !found {
		if _, mirror := cfg.mirrorToken(); mirror && i == 0 {
			fmt.Fprintf(out, "서버 %s 에는 기기 토큰 파일이 없다 - 지금 쓰는 것은 config.json 의 공용 토큰 칸이다(옛 판 fd 도 읽는다). "+
				"그것은 fd setup --clear-token 으로 지운다\n", server)
			return 0
		}
		fmt.Fprintf(out, "서버 %s 에 저장된 토큰이 없다 - 로그인돼 있지 않다\n", server)
		return a.revokePlaintextConsent(path, cfg, server, out)
	}
	entryURL := serverURL(cfg.Servers[i])
	if !a.credentialSwitch(ctx, out, *hold, a.credentialClient(cfg, path, server, entryURL), plaintextAsk{}) {
		return 1
	}
	if kind, ok := auth.KindOf(st.Token); ok && kind == auth.DeviceToken {
		if !st.BoundTo(entryURL) {
			fmt.Fprintf(out, "로그아웃하지 않았다: 서버 %s 의 토큰은 다른 주소(%s)에서 받은 것이라 %s 에 철회를 묻지 않는다\n", server,
				clip(st.Where(), 160), clip(strings.TrimRight(entryURL, "/"), 160))
			return 1
		}
		if err := a.revokeOwnDevice(ctx, a.clientFor(entryURL, TokenFact{StoredToken: st, File: true}.Credential(), plaintextAsk{Consent: plaintextConsentURL(cfg, entryURL)})); err != nil {
			fmt.Fprintf(out, "로그아웃하지 않았다(토큰 파일은 그대로 둔다): %v\n", err)
			return 1
		}
		fmt.Fprintf(out, "서버 %s 에서 이 기기를 철회했다\n", server)
	} else {
		fmt.Fprintf(out, "서버 %s 의 토큰은 기기 토큰이 아니다(공용 토큰) - 서버에서는 철회하지 않고 이 머신에서만 지운다\n", server)
	}
	_, err = UpdateConfigTokens(path, func(cfg *Config) ([]TokenChange, error) {
		if i := cfg.Server(server); i >= 0 {
			cfg.Servers = append([]ServerEntry(nil), cfg.Servers...)
			cfg.Servers[i].DeviceID, cfg.Servers[i].Account, cfg.Servers[i].DeviceName = "", "", ""
		}
		*cfg = WithoutPlaintextConsent(*cfg, server)
		return []TokenChange{{Server: server}}, nil
	})
	if err != nil {
		fmt.Fprintf(out, "토큰 파일 · 설정을 고치지 못했다: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "로그아웃했다 · 서버 %s 의 토큰 파일을 지웠다\n", server)
	if hadPlaintextConsent(cfg, server) {
		fmt.Fprintf(out, "  서버 %s 의 평문 동의도 거뒀다 - 다시 로그인하면 그 주소를 다시 묻는다\n", server)
	}
	if _, mirror := cfg.mirrorToken(); mirror && i == 0 {
		fmt.Fprintln(out, "  이 서버로 가는 요청은 이제 config.json 의 공용 토큰 칸을 싣는다(전환 단계 서버면 통한다 - 지우려면 fd setup --clear-token)")
	}
	return 0
}

// revokePlaintextConsent 는 토큰이 없는 서버 항목의 평문 동의를 거둔다(fd logout 의 토큰 없는 갈래). 동의가 없으면 아무것도 안 쓴다.
func (a *App) revokePlaintextConsent(path string, cfg Config, server string, out io.Writer) int {
	if !hadPlaintextConsent(cfg, server) {
		return 0
	}
	if _, err := UpdateConfig(path, func(c *Config) error { *c = WithoutPlaintextConsent(*c, server); return nil }); err != nil {
		fmt.Fprintf(out, "평문 동의를 거두지 못했다: %v\n", err)
		return 1
	}
	fmt.Fprintf(out, "  서버 %s 의 평문 동의를 거뒀다 - 다시 로그인하면 그 주소를 다시 묻는다\n", server)
	return 0
}

// hadPlaintextConsent 는 그 서버 항목에 살아 있는 평문 동의가 있는가다. 순수 함수다.
func hadPlaintextConsent(cfg Config, server string) bool {
	for _, pc := range livePlaintextConsents(cfg) {
		if pc.Server == server {
			return true
		}
	}
	return false
}

// revokeOwnDevice 는 그 기기 토큰의 기기를 그 토큰으로 철회한다. 서버가 그 토큰을 **영구로** 거절하면(401 credential_revoked ·
// credential_unknown - 이미 철회됐거나 서버가 모르는 토큰) 철회된 것으로 본다. 그 밖의 401(account_disabled 같은 일시 거절 · 코드
// 없는 401)은 철회가 아니다 - 계정을 다시 켜면 그 토큰이 다시 통하므로, 파일을 지우면 살아 있는 토큰을 돌려줄 손잡이가 사라진다.
func (a *App) revokeOwnDevice(ctx context.Context, c *Client) error {
	gone := func(err error) bool {
		var ae *APIError
		return errors.As(err, &ae) && ae.Status == http.StatusUnauthorized &&
			(ae.Code == auth.CodeCredentialRevoked || ae.Code == auth.CodeCredentialUnknown)
	}
	me, err := fetchWhoAmI(ctx, c)
	if gone(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("서버에 기기를 묻지 못했다(계정이 꺼졌으면 다시 켠 뒤 로그아웃한다): %w", err)
	}
	if me.MachineID == "" {
		return errors.New("서버가 이 토큰의 기기를 답하지 않았다")
	}
	_, _, err = c.do(ctx, http.MethodPost, "/api/v1/devices/"+url.PathEscape(me.MachineID)+"/revoke", map[string]string{}, FreshKey(""))
	if gone(err) {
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
	// ★ 보드 주소는 이 인증된 길로 얻는다 - 서버는 탑재 이름을 자격증명 없는 요청자에게 알리지 않는다. 브라우저가 이 주소와 다른 주소(바깥
	//   프록시)로 서버를 열면 포트 자리만 그 주소의 것으로 바꿔 읽는다.
	if u := BoardURL(a.cli.URL, me.Board); u != "" {
		fmt.Fprintf(out, "보드 %s\n", u)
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
