package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kweiza/flightdeck/internal/api"
	"github.com/kweiza/flightdeck/internal/auth"
	"github.com/kweiza/flightdeck/internal/blob"
	"github.com/kweiza/flightdeck/internal/gitreader"
	"github.com/kweiza/flightdeck/internal/judge"
	"github.com/kweiza/flightdeck/internal/lang"
	"github.com/kweiza/flightdeck/internal/lifetime"
	"github.com/kweiza/flightdeck/internal/service"
	"github.com/kweiza/flightdeck/internal/store"
	"github.com/kweiza/flightdeck/internal/web"
)

// `fd serve` — **배선만 한다.**
//
// REST 는 internal/api, 화면은 internal/web, 조합은 internal/service 다.
// 여기서 핸들러를 다시 쓰면 같은 판정이 두 벌이 되고, 두 벌은 반드시 표류한다(설계 원칙 ③).
// 이 파일이 하는 일은 셋뿐이다: DB 를 열고 · 두 표면을 한 주소에 붙이고 · 종료를 다룬다.

// DefaultDBPath 는 DB 파일 자리를 고른다. 순수 함수다.
//
// 컨테이너에는 /data 볼륨이 마운트돼 있고(설계 §2), 로컬에서는 홈 아래를 쓴다.
// 마지막 폴백(임시 디렉토리)은 값은 나오지만 재부팅하면 사라지므로 호출부가 그 사실을 로그에 남긴다.
//
// ★ FD_DB 가 Postgres 접속 URL 이면 **정규화 전에** 가르고 받은 값 그대로 낸다. filepath.Clean 은 `//` 를 접어
// `postgres:/…` 로 만들고, 그러면 엔진 판별이 그것을 SQLite 파일 이름으로 읽는다. 가르기 · 다듬기는
// store.ParseTarget 하나가 한다(여기서 따로 다듬지 않는다).
func DefaultDBPath(get func(string) (string, bool), home string, dataDirExists bool) string {
	if v, ok := get(dbEnv); ok && strings.TrimSpace(v) != "" {
		if store.ParseTarget(v).Postgres() {
			return v
		}
		return filepath.Clean(v)
	}
	return defaultSQLitePath(home, dataDirExists)
}

// defaultSQLitePath 는 FD_DB 가 없을 때의 SQLite 원장 자리다(DefaultDBPath 의 나머지 갈래). 순수 함수다. Postgres 판올림이
// 이 자리에 이관을 거치지 않은 원장이 남았는지 잰다(store.UnmovedSQLiteRefusal) - FD_DB 가 Postgres 를 가리켜도 이 자리는 그대로다.
func defaultSQLitePath(home string, dataDirExists bool) string {
	if dataDirExists {
		return "/data/fd.db"
	}
	if strings.TrimSpace(home) != "" {
		return filepath.Join(home, ".flightdeck", "fd.db")
	}
	return filepath.Join(os.TempDir(), "flightdeck", "fd.db")
}

// PortAdvice 는 기동 실패 원인을 **처방이 붙은 한 줄**로 옮긴다. 순수 함수다.
//
// 설계 §7 은 "포트 선점 → 기동 시 확인 후 **사유를 남기고 종료**"를 요구한다.
// 사유만 남기면 컨테이너가 재시작 루프에 빠진 채 로그에 같은 줄만 쌓인다 —
// 무엇을 하면 되는지가 같은 줄에 있어야 한다.
func PortAdvice(addr string, err error) string {
	if err == nil {
		return ""
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "address already in use"):
		return fmt.Sprintf("%s 를 이미 다른 프로세스가 쓰고 있다 — "+
			"`ss -ltnp 'sport = :%s'` 로 점유자를 확인해 끄거나 --addr 로 다른 포트를 줘라",
			addr, portOf(addr))
	case strings.Contains(msg, "permission denied"):
		return fmt.Sprintf("%s 를 열 권한이 없다 — 1024 미만 포트는 특권이 필요하다. 7420 같은 상위 포트를 써라", addr)
	case strings.Contains(msg, "cannot assign requested address"):
		return fmt.Sprintf("%s 의 주소를 이 호스트에 붙일 수 없다 — 컨테이너 안이라면 0.0.0.0 으로 열어야 한다", addr)
	default:
		return fmt.Sprintf("%s 를 열지 못했다: %s", addr, clip(err.Error(), 300))
	}
}

func portOf(addr string) string {
	if i := strings.LastIndex(addr, ":"); i >= 0 && i+1 < len(addr) {
		return addr[i+1:]
	}
	return addr
}

// buildHandler 는 REST 와 화면을 한 주소에 붙인다.
//
// 순서가 계약이다: /api/v1/ · /healthz · /metrics · /events 는 REST 가 받고,
// 나머지 전부는 화면이 받는다(화면이 자기 404 를 낸다).
// ★ 조립이 한 자리다. 화면은 api.Options.Fallback 으로 들어가 **같은 게이트 사슬**을 탄다.
//
// 앞선 판은 바깥 mux 에서 화면을 붙였고, 그래서 대시보드의 쓰기 둘이 인증·한도·멱등·
// 패닉복구·액세스로그·지표를 전부 우회했다(토큰을 켠 배포에서 비루프백 무인증 폐기가
// 실제로 성공했다). 조립을 두 자리로 나누면 한쪽만 잠긴다.
// serveAPIOptions 는 serve 가 api 표면에 넘길 옵션을 만든다. 순수 함수다.
//
// ★ 순수로 뽑아 둔 이유가 이 항목 자체다. 조립이 serve 본문 안에만 있으면 축 하나가
// 빠져도(예: 컨테이너 판정을 안 넘겨도) 전 스위트가 초록이고, 어긋남은 운영에서만 보인다.
// 정확히 그 모양이었다 — /healthz 는 "루프백은 통과한다"고 광고하는데 배선상 아무도
// 통과하지 못했고, 아무 시험도 그것을 안 잡았다.
//
// ★ **콜백이 아니라 감시기를 받는다.** 앞 판은 `selfUpdate func() api.SelfUpdateStatus`
// 를 받았는데, 그러면 시험이 넘길 수 있는 것이 `nil` 뿐이라 **콜백 안이 안 잠긴다** —
// 2026-08-07 실측: runServe 의 그 클로저를 `api.SelfUpdateStatus{}` 로 바꿔도 전 패키지가
// 초록이었다(self_update 가 통째로 영값이 되어 나가는 회귀가 조용히 통과한다).
// 감시기를 받으면 콜백을 만드는 책임이 이 순수 함수로 들어와 시험이 왕복을 흔들 수 있고,
// 호출부에서 축을 빠뜨리는 것은 **컴파일 에러**가 된다.
//
// ★ 이것으로 배선이 다 잠기는 것은 아니다 — 여기에 `nil` 을 명시로 넘기는 뮤테이션은
// 여전히 통과한다. 조립을 밖으로 뺄수록 안 잠긴 자리가 한 칸씩 얕아질 뿐 사라지지는
// 않는다(runServe 자신은 시험이 없다 — FD_TOKEN 도 같은 처지다). 여기서 멈추는 근거는
// **실패 모양**이다: 토큰이 끊기면 인증이 통째로 열려 시끄럽게 드러나고, self_update 가
// 끊기면 화면이 아무 말도 안 하는 **침묵**이라 이 축만 한 칸 더 뺐다.
//
// ★ mount 는 원장의 화면 탑재 꼬리(store.BoardMount)다. 인자로 받는다 - 빠뜨리면 api 가 프로세스마다 새 꼬리를 세워(withDefaults) 다시 뜰 때마다
// 보드 주소가 바뀌고 옛 쿠키를 못 옮기는데, 그 실패는 운영에서만 보인다(위 ★ 와 같은 꼴).
func serveAPIOptions(token string, ratePerMinute int, log *slog.Logger, ac authConfig,
	watcher *selfWatcher, ledgerJob *ledgerBackupJob, screenOpts []web.Option, mount store.BoardMountKey) api.Options {
	opt := api.Options{
		Token:         token,
		RatePerMinute: ratePerMinute,
		Log:           log,
		AuthMode:      ac.Mode,
		TLS:           ac.TLS,
		Mount:         mount,
	}
	// ★ nil 감시기면 콜백을 안 단다. api 쪽은 SelfUpdate 가 nil 이면 그 절을 통째로
	// 빼므로(handlers_meta.go), "감시기가 없다"와 "감시기가 빈 값을 답한다"가 안 섞인다.
	if watcher != nil {
		opt.SelfUpdate = func() api.SelfUpdateStatus { return selfUpdateStatusOf(watcher.Status()) }
	}
	// 같은 규율 — nil 이면 콜백을 안 단다. api 쪽이 "배선 안 됨"을 사유로 말한다.
	if ledgerJob != nil {
		opt.LedgerBackup = func() api.LedgerBackupStatus { return ledgerBackupStatusOf(ledgerJob.State()) }
	}
	// ★ 계정 화면 렌더러(로그인 · 가입 · 암호 정하기 · 기기 승인 · 관리). 값 꼴은 internal/screen 하나라 여기서 잇는 것은 렌더러
	// 하나다 - web 이 api 를 import 하지 않는다.
	//
	// ★ nil 로 두면 실패가 **조용하다**: 서버는 뜨고 REST 도 다 도는데 브라우저에서만 폼 대신 JSON 401 · no_screen 이 뜬다. 그
	// 모양은 운영에서 사람이 봐야 발견되고, 정확히 그런 침묵이 이 함수를 순수 함수로 뽑게 만든 사고였다(위 ★ 참고).
	//
	// ★ screenOpts 는 대시보드(web.New)가 받는 **바로 그 한 벌**이다(runServe). 계정 화면만 따로 언어를 고르면 FD_LANG=en 에서
	// 대시보드는 영어인데 폼은 한국어로 뜬다 - 이 자리가 그 길을 탔던 것이 fd-lang-en-login-and-doctor 다.
	opt.Screens = web.Screens(screenOpts...)
	return opt
}

// serveScreenOptions 는 보드(web.New)와 계정 화면(web.Screens - serveAPIOptions)이 함께 받는 화면 옵션 한 벌이다. 순수 함수다.
//
// ★ 순수로 뽑은 까닭은 serveAPIOptions 와 같다 - 옵션 하나가 빠지면 화면은 멀쩡히 뜨고 실패가 **조용하다**(FD_LANG=en 인데 폼만 한국어,
// plaintext-private 인데 「평문 전송 중」 띠 · 암호 칸 경고가 없다). 이 조립을 시험이 잰다(TestServeScreenOptionsCarryTransport).
// ★ 전송 정책은 기동 판정(judgeServeStart)이 낸 그 값(ac.TLS)이다 - api 의 전송 관문 · 관리 화면 설정 표가 받는 것과 같은 한 벌이다.
func serveScreenOptions(log *slog.Logger, env func(string) (string, bool), ac authConfig) []web.Option {
	return []web.Option{web.WithLogger(log), web.WithLang(lang.FromEnv(env)), web.WithPlaintextNotice(auth.PlaintextOnScreens(ac.TLS))}
}

func buildHandler(svc *service.Service, webH http.Handler, opt api.Options) api.Handler {
	opt.Fallback = webH
	return api.NewServer(svc, opt)
}

// noteBuild 는 이 기동이 새 실행 파일인지를 원장에 남긴다. **기동을 안 막는다.**
//
// ★ **호출 자리가 계약이다 — api.Listen 이 성공한 뒤여야 한다.** 리스너가 열리기 전에
// 부르면 포트를 이미 물린 기동도 배포를 남기고, LastDeployAt 이 한 번도 응답한 적 없는
// 바이너리의 시각을 낸다. 이 함수 안에는 그것을 막을 수단이 없다(바인드를 모른다) —
// 그래서 runServe 의 순서를 시험이 직접 잠근다(deploy_note_bind_test.go).
//
// ★ 관측을 `/proc/self/exe` 에서 한다 — 감시기의 기준값과 같은 자리다(newSelfWatcher 의 ★).
// 경로를 stat 하면 파일이 이미 교체된 뒤에는 "지금 도는 이미지"가 아니라 다음 이미지를 잰다.
//
// ★ 감시기를 안 탄다. 감시기는 컨테이너와 미지원 플랫폼에서 일찍 물러나는데(detectContainer),
// 배포는 그 두 곳에서도 일어난다 — 오히려 컨테이너에서는 이미지 갱신이 유일한 배포 경로다.
//
// ★ `id.OK` 를 반드시 본다. ExeID.String() 은 관측 실패를 `"관측 안 됨"` 이라는 **문자열**로
// 내므로, 그대로 넘기면 그것이 정체가 되어 "관측 실패 → 진짜 빌드"가 배포 한 건으로 잡힌다.
// 모르는 것은 아무 말도 안 하는 것이 맞다.
func noteBuild(ctx context.Context, st *store.Store, log *slog.Logger) {
	exe := buildIdentity(exeIDOfPath)
	if exe == "" {
		log.Debug("실행 파일 정체를 못 읽어 배포 관측을 건너뛴다")
		return
	}
	deployed, derr := st.NoteServerBuild(ctx, exe)
	switch {
	case derr != nil:
		// 침묵하지 않는다. 이 축이 조용히 죽으면 "배포 뒤"로 자르는 지표가 옛 시각에 얼어붙는다.
		log.Warn("배포 관측을 원장에 못 남겼다", "exe", exe, "error", derr.Error())
	case deployed:
		log.Info("새 실행 파일로 떴다 — 배포로 적었다", "exe", exe)
	}
}

// buildIdentity 는 관측된 실행 파일의 정체다. **관측 못 했으면 빈 문자열**이다. 순수 함수다.
//
// ★ 이것이 따로 있는 이유는 `ExeID.String()` 이 관측 실패를 `"관측 안 됨"` 이라는 **평범한
// 문자열**로 내기 때문이다. 그 값을 정체로 넘기면 원장이 그것을 하나의 빌드로 받아, 관측이
// 흔들릴 때마다 "관측 안 됨 → 진짜 빌드"가 배포 한 건씩 만든다. 빈 문자열만이 store 가
// 무시하기로 약속한 값이라(NoteServerBuild), 그 번역을 여기서 한 번에 한다.
//
// stat 을 인자로 받는 이유는 시험이 관측 실패를 만들 수 있어야 해서다 — `/proc/self/exe` 는
// 시험 안에서 항상 읽히므로 실패 갈래를 실물로는 못 만든다.
func buildIdentity(stat func(string) (ExeID, error)) string {
	id, err := stat("/proc/self/exe")
	if err != nil || !id.OK {
		return ""
	}
	return id.String()
}

// authConfig 는 fd serve 의 인증 단계와 전송 정책이다.
type authConfig struct {
	Mode auth.Mode
	// ModeExplicit 는 FD_AUTH 를 글자로 줬는가다(빈 값 · 없음이면 거짓 - Mode 는 기본값 transition 으로 풀렸다). 원장 표지 판정
	// (auth.JudgeLedgerMode)이 「되돌리기를 명시했다」와 「값이 빠진 기동 길로 떴다」를 이것으로 가른다.
	ModeExplicit bool
	TLS          auth.TLSPolicy
	// Attach 는 첨부 상한이다(FD_ATTACH_QUOTA · FD_ATTACH_*_MAX - blob.ParseLimits). 인증 설정은 아니지만 같은 기동 판정(judgeServeStart)이
	// 읽어야 deploy-diff 가 내리기 전에 같은 함수로 잰다 - 그래서 이 묶음에 싣는다.
	Attach blob.Limits
}

// readAuthConfig 는 FD_TOKEN · FD_AUTH · FD_TLS · FD_TLS_CERT · FD_TLS_KEY · FD_TRUSTED_PROXY · FD_ALLOWED_HOSTS 를 듣는 주소(addr)와 함께
// 잰다. 순수 함수다(env 를 받는다). 전송 정책은 인증 단계를 안다(auth.ParseTLS - plaintext-private 는 accounts 전용이다).
//
// ★ FD_AUTH 의 기본값은 transition 이다. 지금 배포는 FD_TOKEN 하나로 모든 기기 · 훅 · MCP · 보드가 붙는다 - 기본값을 accounts
// 로 두면 이 판으로 갈아 끼우는 순간 그 전부가 401 이다. 각 기기가 fd login 으로 옮긴 뒤 사람이 FD_AUTH=accounts 로 좁힌다.
//
// ★ 공백뿐인 FD_TOKEN 은 기동을 거절한다. 읽는 자리(envOr)는 값을 다듬어 빈 값으로 읽으므로, 그대로 두면 사람이 토큰을 줬다고 믿는
// 서버가 transition 단계에서 공용 토큰 없이(무인증 관리자로) 뜬다. 칸이 없거나 빈 글(compose 의 `${FD_TOKEN:-}`)은 「토큰 없음」의
// 명시다 - 다만 그 서버가 루프백 밖에서 듣거나(addr), 루프백이어도 FD_TLS 가 켜졌거나 신뢰 프록시가 있으면(프록시가 밖의 요청을
// 루프백으로 넘긴다) transition 단계에서 기동을 거절한다(auth.JudgeAnonymousExposure - 해석한 전송 정책을 넘긴다). 바깥 사슬
// (fd-update · README 의 fdwhere · fdc)만 막으면 사슬 밖 기동 길(README 빠른 시작 · 손 compose up · fd setup 의 기동 안내)이 무인증
// 관리자 서버를 띄운다 - 뿌리는 이 판정 하나다. 루프백 · 평문 · 프록시 없음인 로컬 개발 · 시험만 지금처럼 토큰 없이 뜬다. 여기서는
// --addr 의 이름을 재고, runServe 가 묶인 리스너 주소로 같은 판정을 한 번 더 건다(refuseExposedListener). 뜬 뒤의 요청은 게이트가
// 요청마다 잰다(auth.JudgeAnonymousRequest).
func readAuthConfig(env func(string) (string, bool), addr string) (authConfig, error) {
	if v, ok := env("FD_TOKEN"); ok && v != "" && strings.TrimSpace(v) == "" {
		return authConfig{}, refuseStart("token-blank", []string{"FD_TOKEN"},
			errors.New("FD_TOKEN 이 공백뿐이다 - 그대로 띄우면 공용 토큰 없이(무인증으로) 뜬다. 토큰을 주거나 칸을 지워라"))
	}
	mode, tp, err := readTransport(env)
	if err != nil {
		return authConfig{}, err
	}
	if refuse, why := auth.JudgeAnonymousExposure(addr, tp, mode, envOr(env, "FD_TOKEN", "") != ""); refuse {
		return authConfig{}, refuseStart("anonymous", []string{"FD_TOKEN", "FD_AUTH", "FD_TLS", "FD_TRUSTED_PROXY", "FD_ADDR"}, errors.New(why))
	}
	return authConfig{Mode: mode, ModeExplicit: envOr(env, "FD_AUTH", "") != "", TLS: tp}, nil
}

// readTransport 는 fd serve 가 환경에서 읽는 인증 단계(FD_AUTH)와 전송 정책(FD_TLS · FD_TLS_CERT · FD_TLS_KEY · FD_TRUSTED_PROXY ·
// FD_ALLOWED_HOSTS)이다. 순수 함수다. 거절은 *startRefusal(auth-mode · tls)이다.
// ★ 기동(readAuthConfig)과 deploy-diff 가 도는 서버의 정책을 읽는 자리(runningPeerBasis)가 이 하나를 쓴다 - 사슬이 서버와 다른 해석으로
// 「도는 서버가 무엇을 신뢰하나」를 읽으면, 서버가 해석을 바꿀 때 근거 판정만 말없이 갈린다.
func readTransport(env func(string) (string, bool)) (auth.Mode, auth.TLSPolicy, error) {
	mode, err := auth.ParseMode(envOr(env, "FD_AUTH", ""))
	if err != nil {
		return "", auth.TLSPolicy{}, refuseStart("auth-mode", []string{"FD_AUTH"}, err)
	}
	tp, err := auth.ParseTLS(auth.TLSEnv{
		Mode: envOr(env, "FD_TLS", ""), Cert: envOr(env, "FD_TLS_CERT", ""), Key: envOr(env, "FD_TLS_KEY", ""),
		TrustedProxy: envOr(env, "FD_TRUSTED_PROXY", ""), AllowedHosts: envOr(env, "FD_ALLOWED_HOSTS", ""),
	}, mode)
	if err != nil {
		return "", auth.TLSPolicy{}, refuseStart("tls", []string{"FD_TLS", "FD_TLS_CERT", "FD_TLS_KEY", "FD_TRUSTED_PROXY", "FD_ALLOWED_HOSTS", "FD_AUTH"}, err)
	}
	return mode, tp, nil
}

// startRefusal 은 기동 판정(judgeServeStart)의 거절이다. Code 는 거절의 알려진 이름, Fields 는 그 판정이 읽은 칸 이름이다 - 값은
// 싣지 않는다. Error 는 사람에게 보일 처방이다(서버 기동 로그). deploy-diff 는 Code · Fields 만 낸다 - 처방에는 설정 값(FD_AUTH ·
// FD_TLS 의 글 · 듣는 주소)이 실리고, 입력의 렌더에는 서버 토큰도 들어 있다.
type startRefusal struct {
	Code   string
	Fields []string
	// config 는 설정을 읽는 단계의 거절인가다(참이면 runServe 가 2, 듣는 주소 거절은 1 - 옛 종료 코드 그대로).
	config bool
	err    error
}

func (r *startRefusal) Error() string { return r.err.Error() }
func (r *startRefusal) Unwrap() error { return r.err }

func refuseStart(code string, fields []string, err error) *startRefusal {
	return &startRefusal{Code: code, Fields: fields, config: true, err: err}
}

// judgeServeStart 는 fd serve 가 원장을 열기 전에 거는 기동 판정 전부다 - 토큰 · 인증 단계 · 전송 정책 · 무인증 노출
// (readAuthConfig), 첨부 상한(blob.ParseLimits)과 듣는 주소(auth.JudgeBind). 순수 함수다. 거절이면 *startRefusal 이고, 뜨되 알릴 경고는 bind.Warn 이다.
//
// ★ deploy-diff 가 **같은 함수**를 갱신의 최종 렌더 환경(다음에 실제로 뜰 값)으로 돌린다. 포트 · 마운트 · 원장 환경이 같아도
// 인증 · 전송 칸 하나(FD_TLS=proxy 인데 FD_TRUSTED_PROXY 가 빠진 선택 파일)가 새 서버를 세우면, 옛 서버를 내린 뒤에야 선다.
// 원장을 연 뒤의 판정(원장의 인증 단계 표지 - gateLedgerMode)은 같은 순수 판정 auth.JudgeLedgerMode 를 deploy-diff 가 따로 건다.
func judgeServeStart(env func(string) (string, bool), addr string) (authConfig, auth.BindVerdict, error) {
	ac, err := readAuthConfig(env, addr)
	if err != nil {
		return authConfig{}, auth.BindVerdict{}, err
	}
	if ac.Attach, err = blob.ParseLimits(func(k string) string { v, _ := env(k); return v }); err != nil {
		return authConfig{}, auth.BindVerdict{}, refuseStart("attach", []string{blob.EnvQuota, blob.EnvImageMax, blob.EnvVideoMax, blob.EnvFileMax}, err)
	}
	v := auth.JudgeBind(addr, ac.TLS, ac.Mode)
	if v.Refuse {
		return authConfig{}, v, &startRefusal{Code: "bind", Fields: []string{"FD_ADDR", "FD_TLS", "FD_AUTH"}, err: errors.New(v.Reason)}
	}
	return ac, v, nil
}

// serveOptions 는 fd serve 의 플래그다.
type serveOptions struct {
	addr, db string
	rate     int
}

// parseServeFlags 는 fd serve 의 플래그 해석이다 - runServe 와 deploy-diff(다음 기동의 듣는 주소)가 같은 해석을 쓴다. 해석 오류는
// errOut 에 쓴다(deploy-diff 는 버린다 - 오류 글에 플래그 값이 실린다).
func parseServeFlags(args []string, env func(string) (string, bool), errOut io.Writer) (serveOptions, error) {
	fs := newFlagSet("serve")
	fs.SetOutput(errOut)
	addr := fs.String("addr", envOr(env, "FD_ADDR", ":7420"), "수신 주소")
	dbPath := fs.String("db", "", "원장: Postgres 접속 URL(비면 FD_DB)")
	rate := fs.Int("rate-per-minute", 0, "원격 주소당 분당 요청 상한(0 이면 무제한)")
	if err := fs.Parse(args); err != nil {
		return serveOptions{}, err
	}
	return serveOptions{addr: *addr, db: *dbPath, rate: *rate}, nil
}

// ledgerModeStore 는 원장 표지 판정이 읽고 쓰는 원장의 두 자리다(store.Store).
type ledgerModeStore interface {
	LastAuthMode(ctx context.Context) (string, error)
	NoteAuthMode(ctx context.Context, mode string) error
}

// serveLockWait 는 기동이 서버 잠금을 기다리는 상한이다(store.ServerLockWait - 자기 갱신의 exec 틈을 덮는다). 시험이 줄인다.
var serveLockWait = store.ServerLockWait

// serverLocker 는 서버 잠금을 잡는 원장의 자리다(store.Store).
type serverLocker interface {
	HoldServerLock(ctx context.Context, wait time.Duration) (*store.ServerLock, error)
}

// holdServerLock 은 runServe 가 표지 판정 앞에서 서버 잠금을 잡는 자리다. 못 잡으면 ok 거짓이고 이유는 로그에 남겼다.
// ★ runServe 밖으로 뺀 것은 gateLedgerMode 와 같은 까닭이다(시험).
func holdServerLock(ctx context.Context, st serverLocker, log *slog.Logger) (*store.ServerLock, bool) {
	lock, err := st.HoldServerLock(ctx, serveLockWait)
	if err != nil {
		log.Error("원장의 서버 잠금을 못 잡아 기동을 중단한다", "error", err.Error())
		return nil, false
	}
	return lock, true
}

// heldLock 은 쥔 뒤에도 잃을 수 있는 잠금이다(store.ServerLock): Lost 는 잃었을 때 닫히고, Err 는 그 사유(쥐고 있으면 nil)다.
type heldLock interface {
	Lost() <-chan struct{}
	Err() error
}

// serveUnderLock 은 서버 잠금을 쥔 채 run(요청 받기)을 돌린다. 잠금을 잃으면 사유를 로그 한 줄로 남기고 run 의 문맥을 끊는다 -
// run 은 듣기를 닫고 드레인한 뒤 돌아온다. 잠금을 잃었으면 run 의 결과와 상관없이 1 이다(감독자 · 사람이 정상 종료로 읽지 않는다).
//
// ★ 왜 내려가는가. 잠금을 잃은 채 돌면 같은 원장의 둘째 기동이 잠금을 잡고 표지 판정을 지나, 서버 둘이 한 원장으로 요청을 받는다
// (store.HoldServerLock 의 ★). 다시 잡아 보지 않는다 - 그 사이 다른 서버가 잡았으면 이쪽이 물러나는 것이 맞고, 아니면 감독자의
// 재기동이 처음부터 잠금 · 판정을 다시 지난다.
// ★ runServe 밖으로 뺀 것은 gateLedgerMode 와 같은 까닭이다(시험).
func serveUnderLock(ctx context.Context, lock heldLock, log *slog.Logger, run func(context.Context) int) int {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// 잠금 지킴이는 끊기만 한다. 로그는 지킴이를 거둔 뒤 이 함수가 한 번 쓴다 - 지킴이가 쓰면 잃음과 종료가 함께 준비된 때 select 가
	// 종료를 골라 사유가 빠지고, 돌아온 뒤에 지킴이가 로거에 쓸 수 있다.
	// ★ 끊는 사유가 api.ErrCutInflight 다: 잠금을 잃은 서버는 이미 받은 요청에도 유예를 주지 않는다(다른 서버가 같은 원장을 쥐었을 수
	// 있다 - api.Serve 가 요청 문맥을 곧바로 끊고 핸들러가 돌아오기를 기다린다).
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		select {
		case <-lock.Lost():
			cancel(fmt.Errorf("%w: 원장의 서버 잠금을 잃었다", api.ErrCutInflight))
		case <-ctx.Done():
		}
	}()
	code := run(ctx)
	cancel(nil)
	<-watched
	if err := lock.Err(); err != nil {
		log.Error("원장의 서버 잠금을 잃어 요청을 더 받지 않고 내려간다", "error", err.Error())
		return 1
	}
	return code
}

// gateLedgerMode 는 원장을 연 뒤 · 포트를 열기 전의 인증 단계 판정이다(auth.JudgeLedgerMode - 한 번 accounts 로 좁힌 원장은 FD_AUTH
// 가 비면 뜨지 않는다). 거절이면 ok 거짓이고 이유는 로그에 남겼다. 뜰 수 있으면 포트를 연 뒤 적을 표지(빈 글이면 안 적는다)를 낸다.
// ★ 표지를 못 읽었으면 뜨지 않는다 - 모르는 채 뜨면 좁힌 원장이 빈 FD_AUTH 로 transition 에 뜬다.
// ★ runServe 밖으로 뺀 것은 시험 때문이다(newServeWatcher 의 ★ - runServe 는 통째로 변이 투명하다).
func gateLedgerMode(ctx context.Context, st ledgerModeStore, ac authConfig, log *slog.Logger) (record auth.Mode, ok bool) {
	recorded, err := st.LastAuthMode(ctx)
	if err != nil {
		log.Error("원장의 인증 단계 표지를 읽지 못해 기동을 중단한다", "error", err.Error())
		return "", false
	}
	v := auth.JudgeLedgerMode(ac.Mode, ac.ModeExplicit, recorded)
	if v.Refuse {
		log.Error("계정 단계로 좁힌 원장을 FD_AUTH 없이 띄우지 않는다", "reason", v.Reason)
		return "", false
	}
	if v.Warn != "" {
		log.Warn("인증 단계를 되돌린다", "auth_mode", string(ac.Mode), "reason", v.Warn)
	}
	return v.Record, true
}

// noteLedgerMode 는 포트를 연 뒤 명시한 인증 단계를 원장 표지로 적는다(gateLedgerMode 가 정한 것). 못 적으면 뜨지 않는다 - accounts
// 표지가 안 선 채 뜨면 다음 빈 FD_AUTH 기동이 말없이 transition 으로 뜬다.
func noteLedgerMode(ctx context.Context, st ledgerModeStore, mode auth.Mode, log *slog.Logger) bool {
	if mode == "" {
		return true
	}
	if err := st.NoteAuthMode(ctx, string(mode)); err != nil {
		log.Error("인증 단계 표지를 원장에 못 적어 기동을 중단한다", "auth_mode", string(mode), "error", err.Error())
		return false
	}
	log.Info("인증 단계 표지를 원장에 적었다", "auth_mode", string(mode))
	return true
}

// serveListen 은 runServe 가 포트를 여는 자리다. 시험이 묶인 주소를 바꿔 끼운다(refuseExposedListener 의 배선 - 이름이 루프백 밖으로
// 풀리는 호스트는 시험 기계에서 못 만든다).
var serveListen = api.Listen

// refuseExposedListener 는 실제로 묶인 리스너 주소(ln.Addr)를 기동 판정(auth.JudgeAnonymousExposure · auth.JudgeBind)에 다시 넣는다.
// 거절이면 리스너를 닫고 이유를 낸다 - 요청을 하나도 받기 전이다. 판정은 judgeServeStart 가 --addr 에 쓴 것과 같은 두 판정이다(이름
// 판정은 앞 거름 - plaintext-private 의 --addr nas.local:7420 이 공인 주소로 풀려 묶인 것은 여기서만 보인다).
func refuseExposedListener(ln net.Listener, ac authConfig, tokenSet bool) error {
	bound := ln.Addr().String()
	why := ""
	if refuse, w := auth.JudgeAnonymousExposure(bound, ac.TLS, ac.Mode, tokenSet); refuse {
		why = w
	} else if v := auth.JudgeBind(bound, ac.TLS, ac.Mode); v.Refuse {
		why = v.Reason
	}
	if why == "" {
		return nil
	}
	_ = ln.Close()
	return errors.New("--addr 가 실제로 묶인 주소(" + clip(bound, 80) + ")로 재면 - " + why)
}

// bindWarning 은 뜨되 알릴 듣기 경고(judgeServeStart 의 bind.Warn)의 로그 머리와 이유다. 순수 함수다. 경고가 없으면 머리가 빈 글이다.
// off 의 옛 줄은 글자 그대로 둔다. plaintext-private 는 컨테이너 안이면 피어 판정이 바깥을 못 가릴 수 있다는 것을 덧붙인다 - 브리지
// NAT · userland-proxy 뒤에서는 바깥 연결도 게이트웨이 주소로 보인다.
func bindWarning(ac authConfig, v auth.BindVerdict, inContainer bool) (headline, reason string) {
	if v.Warn == "" {
		return "", ""
	}
	if ac.TLS.Mode != auth.TLSPlainPrivate {
		return "평문 HTTP 로 루프백 밖에서 듣는다", v.Warn
	}
	reason = v.Warn
	// 이름으로 붙는 이중 스택 망: 이름이 공인 IPv6 로도 풀리면 브라우저가 그 IPv6 로 연결을 맺고(연결이 열렸으니 IPv4 로 물러서지 않는다)
	// 출발 주소 판정에서 막힌다. 듣는 주소를 사설 IPv4 리터럴 하나로 묶으면 IPv6 연결이 안 열려 IPv4 로 붙는다.
	if inContainer {
		reason += ". 컨테이너 안이다 - 연결의 출발 주소가 브리지 게이트웨이로 접힐 수 있어 출발 주소 판정이 바깥을 못 가린다. " +
			"받는 범위는 호스트의 게시 주소(FD_PUBLISH_ADDR)와 방화벽이 정한다. 호스트에 공인 IPv6 가 있으면 FD_PUBLISH_ADDR 를 사설 " +
			"IPv4 리터럴로 묶어라(IPv6 게시는 게이트웨이로 접혀 범위 판정을 지난다)"
	} else {
		reason += ". 이름으로 붙는데 서버에 공인 IPv6 가 있으면 브라우저가 그 IPv6 로 붙어 거절될 수 있다 - 듣는 주소(--addr)를 사설 IPv4 " +
			"리터럴로 묶어라(IPv6 로는 연결이 안 열려 IPv4 로 붙는다)"
	}
	return "인증서 없이 평문 HTTP 로 듣는다(FD_TLS=" + string(auth.TLSPlainPrivate) + ")", reason
}

// runServe 는 `fd serve` 다. ctx 가 끝나면(또는 SIGINT · SIGTERM) 서버가 내려간다 - 시험은 마감 있는 ctx 를 준다. 관문을 지나
// 떠 버린 기동이 시험을 붙들지 않고 마감에서 깨끗이 빨개진다.
func runServe(ctx context.Context, args []string, env func(string) (string, bool), log *slog.Logger) int {
	opts, err := parseServeFlags(args, env, os.Stderr)
	if err != nil {
		return 2
	}
	// ★ 인증 단계 · 전송 정책 · 듣는 주소를 DB 를 열기 **전에** 잰다(judgeServeStart - deploy-diff 와 같은 한 판정). 잘못 적은
	// 값으로 원장을 열고 판올림까지 건 뒤 거절하면 남는 것이 없다.
	ac, bind, err := judgeServeStart(env, opts.addr)
	if ref := (*startRefusal)(nil); errors.As(err, &ref) && !ref.config {
		log.Error("이 주소로는 띄우지 않는다", "route", clip(opts.addr, 120), "reason", err.Error())
		return 1
	} else if err != nil {
		log.Error("인증 설정을 읽지 못해 기동을 중단한다", "error", err.Error())
		return 2
	}
	inContainer, _ := detectContainer()
	if head, why := bindWarning(ac, bind, inContainer); head != "" {
		log.Warn(head, "route", clip(opts.addr, 120), "reason", why)
	}
	tlsConf, err := auth.ServerTLSConfig(ac.TLS)
	if err != nil {
		log.Error("TLS 인증서를 읽지 못해 기동을 중단한다", "error", err.Error())
		return 1
	}
	token := envOr(env, "FD_TOKEN", "")
	if auth.SharedTokenCollides(token) {
		// 값은 안 싣는다. 통하기는 한다(auth.pick 이 정확히 같은 값을 먼저 FD_TOKEN 으로 읽는다).
		log.Warn("FD_TOKEN 이 기기 토큰 · 세션 · 로그인 코드의 예약 접두(fdd_ · fds_ · fdl_)로 시작한다",
			"reason", "그대로 통하지만 같은 꼴의 다른 값은 계정 자격증명으로 읽힌다 - 예약 접두가 없는 새 값으로 바꿔라")
	}

	home, _ := os.UserHomeDir()
	// ★ path 는 store 에만 넘긴다. 로그에는 shown 이다 - 접속 URL 이면 비밀번호가 든 원문이다.
	path := resolveDBPath(env, opts.db)
	shown := clip(store.ParseTarget(path).Shown(), 200)
	// ★ 원장 관문이 열기보다 먼저다(ledgerGate) - SQLite 원장을 열지도 만들지도 않고, 이관 안 된 SQLite 원장 옆의 Postgres
	// 원장으로도 뜨지 않는다.
	if err := ledgerGate(env, path, strings.TrimSpace(opts.db) != "", 0); err != nil {
		log.Error("원장을 열지 않아 기동을 중단한다", "db_path", shown, "reason", err.Error())
		return 1
	}

	st, err := store.OpenWithLogger(path, log)
	if err != nil {
		log.Error("DB 를 열지 못해 기동을 중단한다", "db_path", shown, "error", err.Error())
		return 1
	}
	// ★ 자동 갱신 경로에서는 이 defer 가 **안 돈다.** syscall.Exec 는 스택째 버린다.
	// 그래도 되는 근거: 커밋된 것은 원장 서버에 있고, exec 가 닫는 접속과 함께 서버 잠금(Postgres advisory)이 풀리며
	// 새 이미지는 그 틈을 serveLockWait 동안 기다려 다시 잡는다. 잃는 것은 이 로그 한 줄이다.
	defer func() {
		if cerr := st.Close(); cerr != nil {
			log.Error("DB 닫기 실패", "error", cerr.Error())
		}
	}()
	// ★ 서버 잠금을 표지 판정 **앞에서** 잡고 이 함수가 끝날 때까지 쥔다(store.HoldServerLock 의 ★ - 판정과 표지 쓰기 사이에 같은
	// 원장의 다른 기동이 끼지 못한다). 못 잡으면 판정에 닿기 전에 선다. 놓기는 st.Close 보다 먼저다(defer 는 거꾸로 돈다 -
	// Postgres 잠금은 그 원장의 연결이 쥔다).
	lock, ok := holdServerLock(ctx, st, log)
	if !ok {
		return 1
	}
	defer func() {
		lock.Release()
		serveLockReleased()
	}()
	// ★ 원장을 연 뒤 · 포트를 열기 전이다. 한 번 accounts 로 좁힌 원장은 FD_AUTH 가 빠진 기동 길로 뜨지 않는다(gateLedgerMode).
	modeRecord, modeOK := gateLedgerMode(context.Background(), st, ac, log)
	if !modeOK {
		return 1
	}
	// ★ 원장을 연 뒤 · 포트를 열기 전이다. 관리자 수는 원장에만 있고, 첫 관리자를 만들 길이 없는 서버는 듣기 전에 선다.
	// transition 은 관리자 수와 무관하게 뜬다(JudgeFirstAdmin) - 그 단계는 원장을 묻지 않는다.
	if ac.Mode == auth.ModeAccounts {
		n, cerr := st.AdminCount(context.Background())
		if cerr != nil {
			log.Error("관리자 수를 읽지 못해 기동을 중단한다", "db_path", shown, "error", cerr.Error())
			return 1
		}
		if refuse, why := auth.JudgeFirstAdmin(ac.Mode, token != "", n); refuse {
			log.Error("첫 관리자를 만들 길이 없어 기동을 중단한다", "reason", why)
			return 1
		}
	}

	// ★ 화면(보드)은 워크트리 미커밋 관측의 보관본을 쓰고 뒤에서 새로 읽는다, 요청마다 카드 수만큼
	//   git 을 다시 돌면 보드가 카드 수에 비례해 느려진다(service/derive_cache.go 머리말의 실측).
	//   판정 자리(pick · amend · finish)는 이 설정과 무관하게 언제나 지금 읽는다.
	// 실기동 끼움(시계 · 계획 신호 유실)은 시험 빌드에만 있다 - 운영 빌드의 LiveTestSeams 는 아무것도 안 낸다.
	liveSvc, livePlan := service.LiveTestSeams(env)
	svcOpts := append([]service.Option{service.WithScreenSnapshots(service.ScreenRefreshAfter, service.ScreenMaxAge,
		service.ScreenWait)}, liveSvc...)
	svcOpts = append(svcOpts, autoRegisterOption(env, log), gitReaderOption(env, log))
	svc := service.New(st, log, append(svcOpts, obsShadowOptions(env, log)...)...)
	// ★ 원장 초인종 계획기 - 커밋 뒤 계정 계획 신호를 받아 (알림, 계정) 쌍마다 다음 시도를 고른다. 신호는 리스너를 열기 전부터 받고(쌓인
	// 계정은 Run 이 처음 돌 때 비운다), 도는 것은 서버 잠금 아래뿐이다(아래 serveUnderLock).
	planner := service.NewPlanner(svc, livePlan...)
	st.OnCommit(planner.OnCommit)
	// 화면 옵션 한 벌 - 보드와 계정 화면이 함께 쓴다(serveAPIOptions 의 screenOpts).
	screenOpts := serveScreenOptions(log, env, ac)
	webH := web.New(svc, screenOpts...)
	// ★ watcher 를 buildHandler 보다 먼저 만든다 — api.Options.SelfUpdate 콜백이
	// 감시기의 Status() 를 물어야 하므로, 조립 시점에 감시기가 이미 있어야 한다.
	watcher := newServeWatcher(log, env, home, path)
	// ★ 잡을 핸들러보다 먼저 만든다 — api.Options.LedgerBackup 콜백이 이 잡의 State() 를
	//   물으므로 조립 시점에 이미 있어야 한다(감시기와 같은 이유).
	ledgerJob := newLedgerBackupJob(log, st, LedgerOutDir(env, home, inContainer), ledgerBackupInterval)
	// ★ 종료 신호는 첨부 자리를 열기 **전에** 잡는다 - 열기가 저장된 첨부의 비밀 꼴을 훑는 동안(blob.Volume.ScanSecrets) 온 신호는 훑기를
	//   멈추고(볼륨을 내놓지 않는다, 표지도 안 적는다) 아래 드레인 길로 내려간다.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	// ★ 첨부 자리는 서버 잠금 뒤에 연다(볼륨 잠금은 그 아래 - 서버 잠금 → 볼륨 잠금 순). 못 열면 서버는 뜨고 첨부만 멈춘다(/healthz 의
	//   attachments.code). 볼륨 잠금은 쓸기가 선 뒤에 푼다(아래 defer 는 lock.Release 보다 먼저 돈다).
	att := svc.OpenAttachments(ctx, attachDir(env), ac.Attach)
	defer att.Close()
	// ★ 화면 탑재 꼬리는 원장에 하나다(없으면 지금 세운다) - 못 읽으면 기동하지 않는다. 다른 꼬리로 뜨면 보드 주소 · 쿠키가 말없이 갈린다.
	mount, err := st.BoardMount(ctx, time.Now)
	if err != nil {
		log.Error("화면 탑재 꼬리를 원장에서 못 읽어 기동을 중단한다", "error", err.Error())
		return 1
	}
	apiOpt := serveAPIOptions(token, opts.rate, log, ac, watcher, ledgerJob, screenOpts, mount)
	apiOpt.Attachments = att
	// ★ 작업자 run 표시 원장은 업무 원장과 다른 연결 풀이다(store.OpenDisplay). 못 열어도 업무는 그대로 띄우고 표시만 끈다.
	if disp, derr := store.OpenDisplay(path, log); derr != nil {
		log.Warn("작업자 run 표시 원장을 못 열어 표시만 끈다(업무는 그대로)", "error", derr.Error())
	} else {
		defer disp.Close()
		apiOpt.Display = disp
	}
	handler := buildHandler(svc, webH, apiOpt)

	// ★ 이 함수가 띄우는 뒤 작업(원장 백업 · 계획기)과 서비스의 뒤 읽기의 주인이다. 돌아오기 전에 세우고 끝나기를 기다린다 - 이
	//   defer 들은 att.Close · lock.Release · st.Close 보다 먼저 돈다(defer 는 거꾸로 돈다: 작업 → 서비스 → 첨부 → 잠금 → 원장).
	//   반환 뒤에 작업이 원장을 쓰면 닫힌 원장을 만지거나 잠금 없이 쓰고, 호출자의 로그 대상과 겹친다.
	//   예산을 넘기면 남은 이름을 남기고 계속 기다린다 - 시간이 넘었다고 잠금부터 풀지 않는다(풀면 다음 서버의 작업과 겹친다).
	defer svc.Close(serveReapBudget)
	jobs := lifetime.New(ctx)
	defer jobs.Close(serveReapBudget, func(running []string) {
		log.Warn("종료 예산을 넘겼다 - 남은 뒤 작업이 끝나기를 기다린다", "budget", serveReapBudget.String(), "running", running)
	})

	// ★ 리스너를 조립 **뒤에** 연다. 열린 순간부터 backlog 가 쌓이므로 받을 준비가
	// 끝난 뒤 여는 것이 맞다.
	ln, lerr := serveListen(ctx, opts.addr, log)
	if lerr != nil {
		// 처방은 여기 붙는다 — 바인드 실패를 아는 유일한 자리다.
		log.Error("서버를 띄우지 못했다", "route", clip(opts.addr, 120),
			"error", lerr.Error(), "reason", PortAdvice(opts.addr, lerr))
		return 1
	}
	// ★ 요청을 받기 **전에** 실제로 묶인 주소를 다시 잰다. readAuthConfig 는 --addr 의 이름을 봤을 뿐이다 - localhost 같은 이름은
	// 리스너가 다시 풀어, 그 이름이 루프백 밖으로 풀리는 호스트에서는 무인증 관리자 서버가 밖에서 듣는다.
	if err := refuseExposedListener(ln, ac, token != ""); err != nil {
		log.Error("묶인 주소로는 띄우지 않는다", "route", clip(ln.Addr().String(), 120), "reason", err.Error())
		return 1
	}
	if tlsConf != nil {
		ln = tls.NewListener(ln, tlsConf)
	}
	// ★ 표지는 포트를 연 뒤에 적는다 - 뜨지 못한 기동(포트가 물렸다)이 원장의 단계를 바꾸지 않는다(noteBuild 와 같은 순서).
	if !noteLedgerMode(context.Background(), st, modeRecord, log) {
		_ = ln.Close()
		return 1
	}

	// ★ **바인드 성공 뒤다.** 리스너가 열리기 전에 적으면 포트를 이미 물린 기동도
	// 배포로 남고, 그러면 LastDeployAt 이 한 번도 응답한 적 없는 바이너리의 시각을 낸다.
	// 이 순서가 계약이라 시험이 실물로 잠근다(TestServeSkipsDeployNoteWhenBindFails).
	//
	// ★ ctx 가 아니라 Background 를 준다 — 관측은 신호 컨텍스트의 수명과 무관하고,
	// SIGTERM 이 방금 왔다고 배포 관측이 잘려서는 안 된다.
	noteBuild(context.Background(), st, log)

	log.Info("기동", "route", clip(ln.Addr().String(), 120), "db_path", shown,
		"api_version", service.APIVersion, "auth_mode", string(ac.Mode), "tls", string(ac.TLS.Mode), "token_set", token != "",
		"ledger_out", clip(ledgerJob.route, 200))

	// ★ 쥔 서버 잠금을 잃으면(Postgres 연결이 끊겼다) 요청을 더 받지 않고 내려간다(serveUnderLock).
	code := serveUnderLock(ctx, lock, log, func(ctx context.Context) int {
		// ★ 원장에 쓰는 뒤 작업은 잠금의 문맥으로 돈다 - 잠금을 잃거나 내려가면 함께 선다(서버 둘이 한 원장을 계획하거나 같은
		//   FD_LEDGER 자리에 백업하지 않는다). 둘 다 jobs 가 거둔다: 사람이 끈 종료 · 잠금 상실 · 리스너 죽음에서는 runServe 가
		//   돌아오기 전에 끝난다. 자동 갱신은 다르다 - exec 가 스택째 버리므로(위 st.Close defer 의 ★) 도는 회차도 함께 사라진다.
		// 판단 원장 주기 백업(설계 §7)은 serve 가 소유하는 티커다 — 이 프로세스가 이미 그 DB 를 쥐고 있어 여는 쪽을 한 벌 더 만들
		// 이유가 없다.
		goServeJob(jobs, ctx, "ledger-backup", ledgerJob.Run)
		goServeJob(jobs, ctx, "planner", planner.Run)
		// 자격증명 위생(마지막 본 시각 모아 쓰기 · 끝난 화면 세션 치우기)도 원장 쓰기라 잠금 아래에서만 돈다.
		goServeJob(jobs, ctx, "credential-hygiene", svc.RunCredentialHygiene)
		// 첨부 쓸기도 잠금 아래에서만 돈다(잠김으로 뜬 볼륨을 다시 잡는 것도 이 고루틴이다). 듣기가 끝나면 쓸기를 세우고 끝나기를 기다린다 -
		// 그 뒤 att.Close 가 진행 중인 올리기의 커밋 · 파일 정리까지 기다린 뒤에야 볼륨 잠금을 푼다(상한을 넘으면 풀지 않고 프로세스 종료에 맡긴다).
		sweepCtx, stopSweep := context.WithCancel(ctx)
		sweepDone := make(chan struct{})
		first, every := attachSweepTimes(env)
		go func() { defer close(sweepDone); att.RunSweeper(sweepCtx, first, every) }()
		code := serveWithWatcher(ctx, ln, handler, log, watcher)
		stopSweep()
		<-sweepDone
		return code
	})
	// ★ 드레인이 끝났다. 신호의 기본 동작을 되돌린다 - 아래 defer 들이 뒤 작업을 기다리는 동안 두 번째 SIGINT · SIGTERM 은 곧바로
	//   프로세스를 끝낸다(사람이 다시 끈 것이다). 첫 신호는 여기까지 오는 길(드레인)을 이미 탔다.
	stop()
	return code
}

// serveReapBudget 은 runServe 가 돌아오기 전 뒤 작업 · 뒤 읽기를 기다리는 예산이다. 넘기면 남은 이름을 경고하고 **계속 기다린다**
// (lifetime.Group.Close). 작업은 끊긴 문맥에서 git · 원장 질의가 곧 서므로 보통은 바로 끝난다. 시험이 줄인다.
var serveReapBudget = 5 * time.Second

// goServeJob 은 runServe 의 뒤 작업 하나를 jobs 아래 띄운다. 끝나면 시험의 관측 자리(serveJobExited)에 이름을 넘긴다.
func goServeJob(jobs *lifetime.Group, ctx context.Context, name string, run func(context.Context)) {
	jobs.Go(ctx, name, func(ctx context.Context) {
		run(ctx)
		serveJobExited(name)
	})
}

// serveJobExited 는 뒤 작업 하나가 끝날 때 그 이름으로 부르는 시험의 관측 자리다(운영은 아무것도 안 한다).
var serveJobExited = func(string) {}

// serveLockReleased 는 runServe 가 서버 잠금을 놓은 직후 부르는 시험의 관측 자리다(운영은 아무것도 안 한다).
var serveLockReleased = func() {}

// attachDir 는 첨부 바이트 자리다(FD_ATTACH_DIR). 비면 첨부가 꺼진 서버다 - 컨테이너 밖에는 기본 자리가 없다(compose.yaml 만 정한다:
// 같은 맥의 손 기동이 운영 자리 ~/.flightdeck/attachments 에 다른 원장의 표지를 먼저 적지 않게).
func attachDir(env func(string) (string, bool)) string {
	v, _ := env("FD_ATTACH_DIR")
	return strings.TrimSpace(v)
}

// attachSweepTimes 는 첫 첨부 쓸기까지의 시간(1분)과 간격(service.AttachSweepEvery)이다. 시험 빌드의 실기동은 FD_TEST_ATTACH_SWEEP 로 둘
// 다 줄인다(service.LiveAttachSweep - 운영 빌드는 그 값을 안 읽는다).
func attachSweepTimes(env func(string) (string, bool)) (first, every time.Duration) {
	if d := service.LiveAttachSweep(env); d > 0 {
		return d, d
	}
	return time.Minute, service.AttachSweepEvery
}

// newServeWatcher 는 runServe 의 감시기 조립이다. 두 줄짜리인데도 **밖으로 뺀 이유는
// 시험이다.**
//
// ★ 조립부 안에 있으면 `binDir` 을 통째로 `""` 로 바꿔도 전 패키지가 초록이다(2026-08-07
// 뮤테이션 실측: `go test ./cmd/fd ./internal/api` 둘 다 ok). 그러면 self_update.uncovered
// 축은 **순수 판정(newSelfWatcher)·렌더(RenderHealth)·선(HealthzOf)이 다 잠긴 채 스위치만
// 안 잠긴** 상태가 된다 — 이 브랜치가 고친 회귀(버전이 오르는 갱신을 서버가 영영 못 본다)가
// 리팩터링 한 번에 조용히 돌아오고, DESIGN.md §7 이 "그 갈래는 /healthz 의
// self_update.uncovered 가 말한다"고 한 약속만 남는다. serveAPIOptions 를 순수로 뽑은 것,
// serveWithWatcher 를 runServe 에서 뺀 것과 **같은 규율**이다(위 두 주석).
//
// runServe 가 통째로 뮤테이션 투명한 것 자체는 이 브랜치가 만든 성질이 아니다(예: FD_TOKEN
// 을 끊어도 초록이다). 그래도 이 한 자리를 특별 취급하는 이유는 **실패 모양**이다 — 인증이
// 끊기면 표면이 시끄럽게 열리지만, 이쪽이 끊기면 실패가 구조적으로 **침묵**이고 이 필드의
// 존재 이유가 정확히 그 침묵을 깨는 것이다.
func newServeWatcher(log *slog.Logger, env func(string) (string, bool), home, dbPath string) *selfWatcher {
	// ★ 자리 계산의 주인은 BinCacheDir 하나다(app.go 의 binDir 주석) — 여기서 다시 조립하지
	// 않는다. 감시기는 이 값을 **견주기만** 한다: 자기 실행 파일이 런처가 소스 지문으로 이름
	// 붙인 자리에 있으면, 플러그인 버전이 오르는 갱신은 이 자리를 영영 안 덮는다.
	binDir, _ := BinCacheDir(env, home)
	return newSelfWatcher(log, dbPath, binDir)
}

// selfUpdateStatusOf 는 감시기의 상태를 API 표면의 모양으로 옮긴다. 순수 함수다.
//
// ★ **클로저 안에 있으면 이 변환이 통째로 뮤테이션 투명하다.** 2026-08-07 실측:
// 클로저에서 `Uncovered: st.Uncovered` 한 줄을 지워도 `go test ./cmd/fd ./internal/api`
// 가 둘 다 ok 였다. 조립(newServeWatcher)과 선 넘기(api.HealthzOf)와 화면(RenderHealth)은
// 각자 잠겨 있었는데, **그 셋을 잇는 이 변환만** 아무 시험에도 안 걸렸다. 그러면 판정은
// 살아 있고 값만 안 도착하는 상태가 되고, /healthz 는 다시 `watching=true` 하나만 낸다 —
// 이 브랜치가 없앤 무증상 회귀 그대로다. 밖으로 뺀 이유가 그것 하나다(newServeWatcher ·
// serveAPIOptions · serveWithWatcher 와 **같은 규율**).
//
// ★ LastAt 이 이 함수의 유일한 비자명 갈래다: cmd/fd 는 time.Time(제로값 = 시도 없음),
// api 는 *time.Time(nil = 시도 없음)이다. IsZero() 로 가른다 — 값 그대로 &st.LastAt 을
// 넘기면 "시도 없음"이 유효한 시각으로 실려 나가고, api 쪽 omitempty 는 nil 만 보므로
// 그 거짓을 못 걸러낸다. 부재와 제로를 가르는 방어가 이 세 줄뿐이라는 뜻이다
// (api.TestHealthzOmitsLastAtWhenNoAttemptEver 는 nil 을 직접 받아 omitempty 만 잰다).
//
// 필드를 걸러내지 않는다 — 이 선의 판정은 전부 상류(selfUpdateStatus)에 살고, 여기서
// 다시 고르면 같은 판정이 두 벌이 된다. 그래서 시험도 "필드가 하나라도 안 실리면
// 빨간불"로 짜여 있다(serve_test.go).
func selfUpdateStatusOf(st selfUpdateStatus) api.SelfUpdateStatus {
	out := api.SelfUpdateStatus{
		Watching: st.Watching, Reason: st.Reason, Stalled: st.Stalled,
		Uncovered: st.Uncovered,
		From:      st.From, To: st.To, Outcome: st.Outcome, Detail: st.Detail,
	}
	if !st.LastAt.IsZero() {
		at := st.LastAt
		out.LastAt = &at
	}
	return out
}

// serveWithWatcher 는 REST 서버를 감시기와 함께 돌린다. `runServe` 가 이것을 부르는
// 얇은 껍데기다 — 실제 api.Serve·실제 goroutine 스케줄로 드레인 악수를 시험하려면
// 이 조합을 따로 부를 수 있어야 한다(serve_test.go 를 본다).
//
// ★ 감시기에게는 **자기만의 취소 손잡이**(watchCtx)를 준다. 서버 ctx 를 그대로 주면
// 드레인(= 그 ctx 취소)이 감시기 자신도 죽여서 exec 까지 못 간다.
//
// ★ 감시기 goroutine 을 **join** 한다(watchDone). drain(=close(served))이 끝났다고
// 곧바로 이 함수가 반환하면, 감시기의 exec 시도가 끝나기 전에 이 프로세스가 os.Exit
// 에 닿을 수 있다 — (a) 성공 exec 인데 그 사실이 기록되기 전에 프로세스가 죽어
// 재기동이 사람이 끈 것과 구별 안 되거나, (b) exec 실패(exit 1) 안전망이 그 실패를
// 아직 못 본 채로 통과해 버린다. <-watchDone 이 그 창을 닫는다.
//
// 유계인 근거: stopWatch() 뒤 verify 중이던 감시기는 exec.CommandContext 가 자식을
// 죽여 selfVerifyTimeout 안에 verify 가 돌아온다. drain 중이던 감시기는 served 가
// 이미 닫혀 있어 <-served 에 안 막힌다. 그 외에는 Run 이 ctx.Done() 으로 바로
// 돌아온다. 그래서 <-watchDone 은 못 매달린다.
//
// ★ 그 대가로 감시기는 **종료 의사를 스스로 알 수 없게 된다.** watchCtx 는 SIGTERM 으로
// 안 끊기고(stopWatch() 는 api.Serve 가 돌아온 **뒤에** 불린다), serveCtx 는 감시기 자신의
// 드레인으로도 끊긴다. 그래서 신호 컨텍스트인 ctx 를 그대로 읽는 술어를 따로 건네준다 —
// exec 직전 두 자리가 그것으로 묻는다.
func serveWithWatcher(ctx context.Context, ln net.Listener, h api.Handler, log *slog.Logger, w *selfWatcher) int {
	// ★ 리스너가 닫힌 뒤에도 로그에 쓸 수 있도록 먼저 잡아 둔다.
	route := ln.Addr().String()
	watchCtx, stopWatch := context.WithCancel(context.Background())
	defer stopWatch()
	serveCtx, drainServe := context.WithCancel(ctx)
	defer drainServe()

	w.shutdownRequested = func() bool { return ctx.Err() != nil }

	served := make(chan struct{})
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		w.Run(watchCtx, func() {
			// ★ 드레인은 **인플라이트를 마무리한다.** api.Serve 가 요청 컨텍스트를 serveCtx
			// 에서 떼어 두었고(BaseContext), 여기서 그 ctx 를 취소하면 Serve 가 ① 수명이
			// 정해지지 않은 응답(SSE)에 종료를 알리고 ② srv.Shutdown 으로 남은 요청을
			// 기다린다. api.ShutdownGrace 를 넘긴 것만 끊기고 그때는 ERROR 가 뜬다.
			//
			// ★ 그 대가로 exec 가 **최대 그 유예만큼 늦는다.** 그 값이 자기 갱신 반응 시간의
			// 항이다(아래 selfUpdateReactionBudget). 실측으로는 수명이 정해진 요청의 최댓값이
			// 0.864초라 통상 그 만큼도 안 늦는다.
			drainServe()
			<-served // 리스너가 실제로 닫힐 때까지 기다린다 — 그 전에 exec 하면 포트가 겹친다
		})
	}()

	serveErr := api.Serve(serveCtx, ln, h, log)
	close(served) // 드레인 중인 감시기를 먼저 풀어 준다
	stopWatch()   // 감시 중이면 세운다. 드레인 중이면 served 가 이미 닫혀 있어 안 막힌다
	<-watchDone   // ★ exec 시도가 끝나기 전에는 이 프로세스가 돌아오지 않는다

	if serveErr != nil {
		// api.Serve 가 이미 원인 전문을 남겼다.
		// ★ 여기에 PortAdvice 를 안 붙인다 — 바인드는 이 함수에 들어오기 전에 이미
		// 성공했다. 이 갈래는 포트 선점이 아니라 리스너가 스스로 죽은 것이고(포트 회수·
		// fd 고갈), 거기에 "ss -ltnp 로 점유자를 확인해라"를 붙이면 사람을 엉뚱한 데로 보낸다.
		log.Error("서버가 멈춰 내려간다", "route", clip(route, 120), "error", serveErr.Error())
		return 1
	}
	// 드레인이 자동 갱신 때문이었으면 exec 가 이미 이 프로세스를 갈아치웠다.
	// 여기에 도달했다는 것은 exec 가 실패했거나 사람이 껐다는 뜻이다.
	if su := w.Status(); su.Outcome == "failed" {
		log.Error("자동 갱신이 실패해 서버가 내려간 상태다 — 재기동이 필요하다",
			"detail", clip(su.Detail, 400))
		return 1
	}
	log.Info("종료", "route", clip(route, 120))
	return 0
}

func envOr(env func(string) (string, bool), key, def string) string {
	if v, ok := env(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

// autoRegisterOption 은 세션 열기의 자동 등록 깃발(FD_AUTO_REGISTER)을 읽는다. 비거나 on 이면 켬(기본 - 등록 클라이언트가 나가기 전의
// 옛 클라이언트가 새 저장소에서 세션을 연다, 마운트 주인 길만), off 면 끔(원장에 없는 키는 409 project_unregistered - `fd project register`
// 가 먼저다). 그 밖의 값은 끔 + 경고다 - 끄려다 틀린 글자가 자동 등록을 남기는 쪽으로 넘어지지 않게.
func autoRegisterOption(env func(string) (string, bool), log *slog.Logger) service.Option {
	v, _ := env("FD_AUTO_REGISTER")
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "on":
		return service.WithAutoRegister(true)
	case "off":
		log.Info("세션 열기의 자동 등록을 껐다 - 미등록 프로젝트는 `fd project register` 가 먼저다", "reason", "auto_register_off")
		return service.WithAutoRegister(false)
	}
	log.Warn("FD_AUTO_REGISTER 를 못 읽어 세션 열기의 자동 등록을 끈다(on · off 만 받는다)", "reason", "bad_auto_register")
	return service.WithAutoRegister(false)
}

// gitReaderOption 은 서버 git 읽기 방식(FD_GIT_READER)을 읽는다(service.ParseGitReadMode). 비거나 mount 면 지금 운영 그대로(마운트 주인 길의
// 기기와 프로젝트 단위 읽기는 서버 마운트), observed 면 관측이 있으면 관측 · 없으면 마운트, observed-only 면 관측만(서버는 git 을 안 부른다 -
// 저장소 마운트를 뗀 배치, compose.observed.yaml). 그 밖의 값은 mount + 경고다 - 틀린 글자가 지금 운영의 읽는 길을 바꾸지 않게. 소유자 밖
// 계정의 기기는 값과 무관하게 그 기기의 관측만 읽는다(service.JudgeGitRoute).
func gitReaderOption(env func(string) (string, bool), log *slog.Logger) service.Option {
	v, _ := env("FD_GIT_READER")
	mode, ok := service.ParseGitReadMode(v)
	switch {
	case !ok:
		log.Warn("FD_GIT_READER 를 못 읽어 마운트 리더로 둔다(mount · observed · observed-only 만 받는다)", "reason", "bad_git_reader")
	case mode == service.GitReadObserved:
		log.Info("관측 리더를 켰다 - 관측이 있으면 관측, 없으면 서버 마운트로 읽는다", "reason", "git_reader_observed")
	case mode == service.GitReadObservedOnly:
		log.Info("서버 마운트를 안 읽는다 - 모든 git 사실은 기기 관측에서 온다", "reason", "git_reader_observed_only")
	}
	return service.WithGitReadMode(mode)
}

// obsShadowOptions 는 관측 그림자 설정(FD_OBS_SHADOW = 마운트와 같은 저장소를 보는 기기의 id, 인증된 fd whoami 값)을 읽는다. 비면 꺼짐이다.
// 꼴이 틀리면 기동은 하고 꺼짐 + 경고다(/metrics 의 flightdeck_obs_shadow_enabled 0). FD_OBS_SHADOW_EVERY(기본 120s, 60s~10m)는 추출 칸이다.
// 그림자 리더는 판정 리더와 같은 git 이되 호출당 5초 · stdout 16 MiB · 사유 코드만 남기는 로그다.
func obsShadowOptions(env func(string) (string, bool), log *slog.Logger) []service.Option {
	id, _ := env("FD_OBS_SHADOW")
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	if !service.ObsShadowMachineOK(id) {
		log.Warn("FD_OBS_SHADOW 가 기기 id 꼴이 아니라 관측 그림자를 끈다", "reason", "bad_machine_id")
		return nil
	}
	every := judge.ShadowSlot
	if v, ok := env("FD_OBS_SHADOW_EVERY"); ok && strings.TrimSpace(v) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(v))
		if err != nil || d < time.Minute || d > 10*time.Minute {
			log.Warn("FD_OBS_SHADOW_EVERY 를 못 읽어 기본 추출 칸을 쓴다", "reason", "bad_duration")
		} else {
			every = d
		}
	}
	reader := func(repo string) service.ShadowReader {
		return gitreader.New(repo, gitreader.WithTimeout(judge.ShadowCallTimeout), gitreader.WithStdoutCap(judge.ShadowStdoutMax),
			gitreader.WithRedactedLog(), gitreader.WithLogger(log))
	}
	return []service.Option{service.WithObsShadow(id, reader, nil), service.WithObsShadowEvery(every)}
}
