package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/store"
)

// 기기 코드 흐름의 HTTP 표면 - 자격증명 이전 경로(게이트 · 멱등 표 밖) · 승인 대기 · 한 번만 교환 · whoami · 기기 목록 · 비밀 가리기.

// stepClock 은 시험이 손으로 미는 시계다(폴링 간격 · 발급 한도가 이 시계로 잰다).
type stepClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *stepClock) now() time.Time       { c.mu.Lock(); defer c.mu.Unlock(); return c.at }
func (c *stepClock) step(d time.Duration) { c.mu.Lock(); c.at = c.at.Add(d); c.mu.Unlock() }

func TestDeviceCodeFlowOverHTTP(t *testing.T) {
	clk := &stepClock{at: time.Now().UTC()}
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.Clock = clk.now })
	kim := e.bootstrapOn("kim")

	// 자격증명 없이 · 멱등 키 없이 부른다 - 아직 토큰이 없는 기기의 경로다.
	w := e.do(http.MethodPost, DeviceCodePath, map[string]any{"name": "laptop", "machine_hint": "m-laptop"})
	if w.Code != http.StatusCreated || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("코드 내기 %d %s (Cache-Control %q)", w.Code, w.Body.String(), w.Header().Get("Cache-Control"))
	}
	var code DeviceCodeResponse
	if err := json.Unmarshal(w.Body.Bytes(), &code); err != nil || !strings.HasPrefix(code.DeviceCode, "fdc_") ||
		code.VerificationURI != DeviceVerifyPath || code.IntervalSeconds <= 0 {
		t.Fatalf("코드 응답 %+v %v", code, err)
	}

	poll := func(key string) *httptest.ResponseRecorder {
		opts := []reqOpt{}
		if key != "" {
			opts = append(opts, withKey(key))
		}
		clk.step(store.DeviceCodeInterval)
		return e.do(http.MethodPost, DeviceTokenPath, map[string]any{"device_code": code.DeviceCode, "origin": "https://fd.example.internal:7420"}, opts...)
	}
	if w := poll(""); w.Code != http.StatusConflict || errorOf(t, w)["code"] != "authorization_pending" {
		t.Fatalf("승인 전 교환 %d %s", w.Code, w.Body.String())
	}
	if _, err := e.st.ApproveDeviceCode(context.Background(), code.UserCode, store.AccountActor(kim.AccountID), store.At(time.Now().UTC())); err != nil {
		t.Fatal(err)
	}
	// 같은 멱등 키로 두 번 보낸다 - 멱등 표에 들어갔다면 둘째가 첫 응답(토큰 원값)을 재생한다.
	w = poll("device-token-replay")
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("교환 %d %s", w.Code, w.Body.String())
	}
	var got DeviceTokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !strings.HasPrefix(got.Token, "fdd_") || got.MachineID != "m-laptop" || !got.HintUsed ||
		got.HintReason == "" {
		t.Fatalf("교환 응답 %+v %v", got, err)
	}
	if w := poll("device-token-replay"); w.Code != http.StatusConflict || errorOf(t, w)["code"] != "device_code_already_used" {
		t.Fatalf("두 번째 교환이 거절되지 않았다(멱등 재생이면 토큰이 다시 나온다) %d %s", w.Code, w.Body.String())
	}

	w = e.do(http.MethodGet, "/api/v1/whoami", nil, bearer(got.Token))
	var me WhoAmI
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &me) != nil || me.Kind != "device" || me.Login != "kim" || me.MachineID != "m-laptop" {
		t.Fatalf("whoami %d %s", w.Code, w.Body.String())
	}
	w = e.do(http.MethodGet, "/api/v1/devices", nil, bearer(got.Token))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"token_origin":"https://fd.example.internal:7420"`) ||
		strings.Contains(w.Body.String(), got.Token) {
		t.Fatalf("기기 목록 %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodGet, "/api/v1/devices", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("자격증명 없는 기기 목록 %d", w.Code)
	}

	logs := e.logs.String()
	for _, secret := range []string{got.Token, code.DeviceCode} {
		if strings.Contains(logs, secret) {
			t.Fatalf("비밀 원값(%s…)이 로그에 남았다", secret[:4])
		}
	}
}

// TestJudgeDeviceListScope 는 기기 목록의 범위다 - 관리자는 전부, 계정은 자기 것, 계정 없는 주체는 없음.
func TestJudgeDeviceListScope(t *testing.T) {
	if a, ok := JudgeDeviceListScope(auth.Principal{Kind: auth.KindDevice, AccountID: "kim", Role: auth.RoleAdmin}); !ok || a != "" {
		t.Fatalf("관리자 %q %v", a, ok)
	}
	if a, ok := JudgeDeviceListScope(auth.Principal{Kind: auth.KindDevice, AccountID: "lee", Role: auth.RoleMember}); !ok || a != "lee" {
		t.Fatalf("멤버 %q %v", a, ok)
	}
	if _, ok := JudgeDeviceListScope(auth.Principal{Kind: auth.KindShared}); ok {
		t.Fatal("계정 없는 주체가 기기 목록을 본다")
	}
}

// TestDeviceRoutesUseTheirConstants 는 라우트에 글자로 적은 두 경로가 게이트 앞 판정(JudgePreSessionPath)이 보는 상수와 같다는 것이다 -
// 어긋나면 그 경로는 게이트 뒤로 가 토큰 없는 기기가 영영 로그인하지 못한다.
func TestDeviceRoutesUseTheirConstants(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	for _, p := range []string{DeviceCodePath, DeviceTokenPath} {
		if !JudgePreSessionPath(p) {
			t.Fatalf("%s 가 자격증명 이전 경로가 아니다", p)
		}
		if w := e.do(http.MethodPost, p, map[string]any{}); w.Code == http.StatusNotFound || w.Code == http.StatusUnauthorized {
			t.Fatalf("%s 가 라우트에 없거나 게이트 뒤다: %d %s", p, w.Code, w.Body.String())
		}
	}
}

// TestDeviceCodeIssueIsLimitedPerRequesterBeforeTheLedger 는 코드 내기가 요청자(원격 주소)마다 한도를 두고, 한도를 넘은 요청은 원장
// Tx 를 열지 않는다는 것이다(중요: 자격증명 없는 길이 원장 쓰기를 무한히 열고, 전역 상한을 채워 남의 로그인을 막았다). 일반
// 한도(RatePerMinute)가 꺼져 있어도 켜져 있다. 다른 주소는 막히지 않는다.
func TestDeviceCodeIssueIsLimitedPerRequesterBeforeTheLedger(t *testing.T) {
	clk := &stepClock{at: time.Now().UTC()}
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.Clock = clk.now })
	issue := func(addr string) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, DeviceCodePath, map[string]any{"name": "x"}, withRemote(addr))
	}
	rows := func() int {
		var n int
		if err := e.st.DB().QueryRow(`SELECT count(*) FROM device_code`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for i := 0; i < deviceIssueBurst; i++ {
		if w := issue("198.51.100.7:1000"); w.Code != http.StatusCreated {
			t.Fatalf("한도 안의 %d 번째 코드 내기 %d %s", i+1, w.Code, w.Body.String())
		}
	}
	before := rows()
	w := issue("198.51.100.7:2000")
	if w.Code != http.StatusTooManyRequests || errorOf(t, w)["code"] != "device_code_rate_limited" {
		t.Fatalf("한도를 넘은 코드 내기 %d %s", w.Code, w.Body.String())
	}
	if after := rows(); after != before {
		t.Fatalf("한도를 넘은 요청이 원장에 코드를 썼다(%d → %d)", before, after)
	}
	if w := issue("203.0.113.50:1"); w.Code != http.StatusCreated {
		t.Fatalf("다른 주소가 막혔다 %d %s", w.Code, w.Body.String())
	}
	clk.step(time.Minute)
	if w := issue("198.51.100.7:3000"); w.Code != http.StatusCreated {
		t.Fatalf("1분 뒤에도 막혀 있다 %d %s", w.Code, w.Body.String())
	}
}

// TestDeviceCodeIssueKeysOnTheClientAddress 는 요청자 한도의 키다: 신뢰 프록시 설정이 켜졌을 때만 전달 주소, IPv6 는 /64(막음: 프록시 뒤의
// 모두가 한 한도를 나눠 쓰고, 프록시 밖에서는 X-Forwarded-For 를 바꿔 한도를 피했고, IPv6 주소를 바꿔 피했다).
func TestDeviceCodeIssueKeysOnTheClientAddress(t *testing.T) {
	limited := func(t *testing.T, e *env, opts func(i int) []reqOpt) bool {
		t.Helper()
		for i := 0; i <= deviceIssueBurst; i++ {
			w := e.do(http.MethodPost, DeviceCodePath, map[string]any{"name": "x"}, opts(i)...)
			if w.Code == http.StatusTooManyRequests {
				if c := errorOf(t, w)["code"]; c != "device_code_rate_limited" {
					t.Fatalf("요청자 한도가 아닌 거절: %s", c)
				}
				return true
			}
		}
		return false
	}
	xff := func(v string) reqOpt { return withHeader("X-Forwarded-For", v) }
	https := withHeader("X-Forwarded-Proto", "https")
	t.Run("프록시 설정 없이는 전달 머리를 바꿔도 한 요청자다", func(t *testing.T) {
		e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
		if !limited(t, e, func(i int) []reqOpt { return []reqOpt{withRemote("192.0.2.7:1"), xff(fmt.Sprintf("203.0.113.%d", i))} }) {
			t.Fatal("X-Forwarded-For 를 바꿔 요청자 한도를 피했다")
		}
	})
	pol := auth.TLSPolicy{Mode: auth.TLSProxy, Trusted: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}
	t.Run("신뢰 프록시 뒤에서는 전달 주소마다 따로다", func(t *testing.T) {
		e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.TLS = pol })
		if limited(t, e, func(i int) []reqOpt {
			return []reqOpt{withRemote("10.1.1.1:1"), https, xff(fmt.Sprintf("203.0.113.%d", i))}
		}) {
			t.Fatal("신뢰 프록시 뒤의 다른 클라이언트들이 한 한도를 나눠 쓴다")
		}
		if !limited(t, e, func(i int) []reqOpt {
			return []reqOpt{withRemote("10.1.1.1:1"), https, xff(fmt.Sprintf("198.51.100.%d, 198.51.100.200", i))}
		}) {
			t.Fatal("사슬 왼쪽(클라이언트가 적은 값)을 바꿔 한도를 피했다")
		}
	})
	t.Run("IPv6 는 /64 로 묶인다", func(t *testing.T) {
		e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
		if !limited(t, e, func(i int) []reqOpt { return []reqOpt{withRemote(fmt.Sprintf("[2001:db8:1:2::%x]:1", i+1))} }) {
			t.Fatal("같은 /64 안에서 주소를 바꿔 한도를 피했다")
		}
	})
}

// TestDeviceCodeIssueHasAGlobalRateCap 은 요청자가 많아도 전역 발급 속도 상한이 원장 앞에서 자른다는 것이다(막음: 요청자 키를 많이 쥔
// 쪽이 전역 대기 상한을 채웠다).
func TestDeviceCodeIssueHasAGlobalRateCap(t *testing.T) {
	clk := &stepClock{at: time.Now().UTC()}
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.Clock = clk.now })
	issue := func(i int) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, DeviceCodePath, map[string]any{"name": "x"}, withRemote(fmt.Sprintf("198.51.%d.%d:1", i/200, i%200)))
	}
	for i := 0; i < deviceIssueGlobalBurst; i++ {
		if w := issue(i); w.Code != http.StatusCreated {
			t.Fatalf("상한 안의 %d 번째 %d %s", i+1, w.Code, w.Body.String())
		}
	}
	before := e.rawCount("device_code")
	if w := issue(deviceIssueGlobalBurst); w.Code != http.StatusTooManyRequests || errorOf(t, w)["code"] != "device_code_busy" {
		t.Fatalf("전역 상한을 넘은 코드 내기 %d %s", w.Code, w.Body.String())
	}
	if after := e.rawCount("device_code"); after != before {
		t.Fatalf("전역 상한을 넘은 요청이 원장에 썼다(%d → %d)", before, after)
	}
	clk.step(time.Minute)
	if w := issue(deviceIssueGlobalBurst + 1); w.Code != http.StatusCreated {
		t.Fatalf("1분 뒤에도 막혀 있다 %d %s", w.Code, w.Body.String())
	}
}

// TestDeviceCodeResponseSaysNothingAboutTheHintRow 는 무인증 코드 응답이 hint 행의 사실(행 없음 · 토큰 있음 · 철회)을 안 싣는다는 것이다
// (중요: 걷은 사유가 응답에 실려 아무나 남의 machine-id 를 물어 그 기기의 상태를 알았다). 세 경우와 hint 없음의 응답 칸이 같다.
func TestDeviceCodeResponseSaysNothingAboutTheHintRow(t *testing.T) {
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts })
	kim := e.bootstrapOn("kim")
	e.device("m-held", kim.AccountID)
	e.device("m-gone", kim.AccountID)
	e.rawExec("UPDATE machine SET revoked_at = '2026-01-01T00:00:00.000000Z' WHERE id = 'm-gone'")
	keysOf := func(hint string, i int) []string {
		w := e.do(http.MethodPost, DeviceCodePath, map[string]any{"name": "x", "machine_hint": hint}, withRemote(fmt.Sprintf("203.0.113.%d:1", i)))
		if w.Code != http.StatusCreated {
			t.Fatalf("%q: %d %s", hint, w.Code, w.Body.String())
		}
		var m map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
			t.Fatal(err)
		}
		var ks []string
		for k := range m {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		return ks
	}
	want := strings.Join(keysOf("", 1), ",")
	if strings.Contains(want, "hint") {
		t.Fatalf("코드 응답에 hint 칸이 있다: %s", want)
	}
	for i, hint := range []string{"m-nobody", "m-held", "m-gone"} {
		if got := strings.Join(keysOf(hint, i+2), ","); got != want {
			t.Fatalf("hint %s 의 응답 칸 %s 가 hint 없는 응답 %s 와 다르다", hint, got, want)
		}
	}
}

// TestDeviceTokenPollIsPacedPerCodeBeforeTheLedger 는 교환이 코드마다 폴링 간격을 재고, 간격보다 잦으면 원장에 닿기 전에 slow_down
// 이라는 것이다(RFC 8628). 모르는 코드로 재면 원장이 답하는 device_code_unknown 대신 slow_down 이 나와야 원장 앞에서 거른 것이다.
func TestDeviceTokenPollIsPacedPerCodeBeforeTheLedger(t *testing.T) {
	clk := &stepClock{at: time.Now().UTC()}
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.Clock = clk.now })
	poll := func(code string) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, DeviceTokenPath, map[string]any{"device_code": code, "origin": "https://fd.example.internal:7420"})
	}
	const unknown = "fdc_not-a-code-this-ledger-knows"
	if w := poll(unknown); errorOf(t, w)["code"] != "device_code_unknown" {
		t.Fatalf("첫 폴링 %d %s", w.Code, w.Body.String())
	}
	clk.step(time.Second)
	if w := poll(unknown); w.Code != http.StatusTooManyRequests || errorOf(t, w)["code"] != "slow_down" {
		t.Fatalf("간격보다 잦은 폴링이 원장에 닿았다 %d %s", w.Code, w.Body.String())
	}
	// 다른 코드는 따로 잰다.
	if w := poll(unknown + "x"); errorOf(t, w)["code"] != "device_code_unknown" {
		t.Fatalf("다른 코드의 첫 폴링 %d %s", w.Code, w.Body.String())
	}
	clk.step(store.DeviceCodeInterval)
	if w := poll(unknown); errorOf(t, w)["code"] != "device_code_unknown" {
		t.Fatalf("간격을 지킨 폴링이 막혔다 %d %s", w.Code, w.Body.String())
	}
}

// TestDeviceTokenPollBudgetGuardsTheLedgerPerRequester 는 서로 다른 미등록 코드를 쏟는 요청자가 요청마다 원장을 조회하지 못하는지 본다 -
// 코드마다의 간격은 코드를 바꾸면 안 걸리므로, 본문을 읽기 전에 요청자마다의 폴링 예산이 선다. 막혀도 slow_down 이다(CLI 는 간격을
// 늘려 다시 묻는다). 다른 요청자는 그 쏟음에 안 막힌다.
func TestDeviceTokenPollBudgetGuardsTheLedgerPerRequester(t *testing.T) {
	clk := &stepClock{at: time.Now().UTC()}
	e := newEnv(t, func(o *Options) { o.Token = sharedToken; o.AuthMode = auth.ModeAccounts; o.Clock = clk.now })
	poll := func(remote, code string) *httptest.ResponseRecorder {
		return e.do(http.MethodPost, DeviceTokenPath, map[string]any{"device_code": code}, withRemote(remote))
	}
	for i := 0; i < devicePollBurst; i++ {
		if w := poll("203.0.113.60:1", "fdc_unknown-"+itoa(i)); errorOf(t, w)["code"] != "device_code_unknown" {
			t.Fatalf("예산 안 %d 번째 폴링 %d %s", i, w.Code, w.Body.String())
		}
	}
	// 새 코드라도(간격 기록이 없다) 예산이 먼저다 - 원장에 닿지 않고 slow_down. 본문이 깨져도 같다(본문 읽기 전이다).
	if w := poll("203.0.113.60:1", "fdc_unknown-fresh"); w.Code != http.StatusTooManyRequests || errorOf(t, w)["code"] != "slow_down" {
		t.Fatalf("예산 넘은 새 코드의 폴링이 원장에 닿았다 %d %s", w.Code, w.Body.String())
	}
	if w := e.do(http.MethodPost, DeviceTokenPath, "{not json", withRemote("203.0.113.60:1")); errorOf(t, w)["code"] != "slow_down" {
		t.Fatalf("예산 넘은 깨진 본문이 본문 읽기까지 갔다 %d %s", w.Code, w.Body.String())
	}
	if w := poll("198.51.100.60:1", "fdc_unknown-other"); errorOf(t, w)["code"] != "device_code_unknown" {
		t.Fatalf("한 요청자의 쏟음이 다른 요청자의 폴링을 막았다 %d %s", w.Code, w.Body.String())
	}
}

// TestDevicePollBudgetIsFairWhenTheGlobalPoolIsEmpty 는 서버 전체의 폴링 예산이 선착순이 아닌지 본다 - 요청자 키를 많이 가진 쪽이 예산을
// 비워도 처음 온 요청자는 몫으로 통과하고, 몫 전체가 바닥나면 막힌다(fairPool).
func TestDevicePollBudgetIsFairWhenTheGlobalPoolIsEmpty(t *testing.T) {
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	b := newDevicePollBudget(func() time.Time { return now })
	for i := 0; i < devicePollGlobalBurst; i++ {
		if !b.allow(rq("flood-" + itoa(i))) {
			t.Fatalf("전역 예산 안 %d 번째가 막혔다", i)
		}
	}
	for i := 0; i < devicePollShareBurst; i++ {
		if !b.allow(rq("honest")) {
			t.Fatalf("전역 예산이 바닥난 뒤 처음 온 요청자의 %d 번째 폴링이 막혔다", i)
		}
	}
	if b.allow(rq("honest")) {
		t.Fatal("몫을 다 쓴 요청자가 또 통했다")
	}
	passed := devicePollShareBurst
	for i := 0; i < devicePollShareTotalBurst; i++ {
		if b.allow(rq("many-" + itoa(i))) {
			passed++
		}
	}
	if passed != devicePollShareTotalBurst {
		t.Fatalf("전역 예산이 바닥난 뒤 몫으로 지난 수 %d - 몫 전체의 상한 %d 여야 한다", passed, devicePollShareTotalBurst)
	}
}

// TestDevicePollShareIsTwoLevelNetThenRequester 는 바닥난 예산의 몫이 두 단계인지 본다: 망(IPv4 /24 · IPv6 /48) 하나는 싼 주소 · /64 를
// 아무리 늘려도 망 상한(몫의 fairNetShares 배)만 지나 몫 전체를 못 채우고, 같은 망의 이웃이 제 몫을 다 써도 다른 요청자의 몫은 남는다
// (막음: IPv4 주소마다 몫이면 싼 주소 여럿이 몫 전체를 썼고, /24 마다 몫이면 이웃이 소유자 몫을 썼다).
func TestDevicePollShareIsTwoLevelNetThenRequester(t *testing.T) {
	at := func(s string) requester {
		a := netip.MustParseAddr(s)
		return requester{key: auth.RequesterKey(a, true), net: auth.RequesterNet(a, true)}
	}
	now := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	b := newDevicePollBudget(func() time.Time { return now })
	for i := 0; i < devicePollGlobalBurst; i++ {
		if !b.allow(rq("flood-" + itoa(i))) {
			t.Fatalf("전역 예산 안 %d 번째가 막혔다", i)
		}
	}
	netCap := devicePollShareBurst * fairNetShares
	if netCap >= devicePollShareTotalBurst || fairNetShares < 2 {
		t.Fatalf("전제: 망 상한 %d 가 몫 전체 %d 보다 작고 몫 둘 이상이어야 한다", netCap, devicePollShareTotalBurst)
	}
	for _, c := range []struct{ name, prefix, suffix string }{{"IPv4 /24", "203.0.113.", ""}, {"IPv6 /48", "2001:db8:7:", "::1"}} {
		passed := 0
		for i := 0; i < 200; i++ {
			for j := 0; j < devicePollShareBurst+1; j++ {
				if b.allow(at(c.prefix + itoa(i+1) + c.suffix)) {
					passed++
				}
			}
		}
		if passed != netCap {
			t.Fatalf("%s 하나의 요청자 200 개가 지난 수 %d - 망 상한 %d 여야 한다(망 하나가 몫 전체를 채운다)", c.name, passed, netCap)
		}
	}
	if !b.allow(at("198.51.100.9")) {
		t.Fatal("두 망이 몫을 두드린 뒤 다른 망의 첫 폴링이 막혔다")
	}
	// 같은 망(192.0.2.0/24)의 이웃이 제 몫을 다 써도 소유자의 몫은 그대로다.
	for i := 0; i < devicePollShareBurst; i++ {
		if !b.allow(at("192.0.2.66")) {
			t.Fatalf("이웃의 %d 번째가 막혔다", i)
		}
	}
	if b.allow(at("192.0.2.66")) {
		t.Fatal("몫을 다 쓴 이웃이 또 통했다 - 이웃이 망 상한을 다 쓴다")
	}
	for i := 0; i < devicePollShareBurst; i++ {
		if !b.allow(at("192.0.2.7")) {
			t.Fatalf("이웃이 몫을 다 쓴 뒤 같은 망 소유자의 %d 번째 폴링이 막혔다 - 이웃이 남의 몫을 쓴다", i)
		}
	}
}

func TestJudgeDevicePoll(t *testing.T) {
	t0 := time.Now()
	if !JudgeDevicePoll(time.Time{}, false, t0) || JudgeDevicePoll(t0, true, t0.Add(devicePollMinGap-time.Millisecond)) ||
		!JudgeDevicePoll(t0, true, t0.Add(devicePollMinGap)) {
		t.Fatal("폴링 간격 판정이 틀렸다")
	}
}
