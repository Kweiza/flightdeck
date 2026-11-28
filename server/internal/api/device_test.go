package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
	if _, err := e.st.ApproveDeviceCode(context.Background(), code.UserCode, kim.AccountID, time.Now().UTC()); err != nil {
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

func TestJudgeDevicePoll(t *testing.T) {
	t0 := time.Now()
	if !JudgeDevicePoll(time.Time{}, false, t0) || JudgeDevicePoll(t0, true, t0.Add(devicePollMinGap-time.Millisecond)) ||
		!JudgeDevicePoll(t0, true, t0.Add(devicePollMinGap)) {
		t.Fatal("폴링 간격 판정이 틀렸다")
	}
}
