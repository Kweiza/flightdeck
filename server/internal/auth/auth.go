// Package auth 는 요청 → 주체의 판정이다(설계 「REST `/api/v1/` — 정본」 · 계정 단계).
//
// 자격증명은 넷이다: 기기 토큰(`fdd_`, Authorization 헤더), 화면 세션 쿠키(`fds_`), 일회용 로그인 코드(`fdl_`, 로그인 폼에서
// 세션 쿠키로 바꾼다), 공유 토큰(FD_TOKEN). 접두가 곧 종류다 - 한 종류의 값을 다른 자리에 내밀면 원장을 찾기 전에 거절한다.
//
// ★ 전환은 두 단계다(Mode). transition(기본)은 지금 배포를 그대로 받는다 - FD_TOKEN 이 헤더 · 옛 쿠키로 어디서나 통하고,
// 기기 토큰 · 세션 쿠키도 함께 받는다. 각 기기가 fd login 으로 옮긴 뒤 FD_AUTH=accounts 로 좁히면 FD_TOKEN 은 관리자가 0명일
// 때의 /admin/bootstrap 에만 통한다. 기본값을 accounts 로 두면 갱신하는 순간 FD_TOKEN 하나로 붙던 기기 · 훅 · 보드가 전부
// 401 이다.
//
// ★ 루프백 면제는 없다(두 단계 모두). 토큰을 켠 서버는 루프백에서도 자격증명을 요구한다. FD_TOKEN 이 빈 서버가 무인증으로 도는
// 것은 transition 에만 남은 옛 동작이고, accounts 에는 그 갈래가 없다. 그 옛 동작도 루프백에서 곧장 온(전달 헤더 없는) 요청에만
// 남는다(JudgeAnonymousRequest) - 면제가 아니라 토큰 없는 로컬 개발 서버의 범위다.
//
// 판정은 순수 함수 셋(pick · judgeDevice · judgeSession)이고, FD_TOKEN 갈래(shared)와 원장 조회(Directory)는 Gate 가 그 사이에 한다.
package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Mode 는 인증 단계다(FD_AUTH).
type Mode string

const (
	// ModeTransition 은 기본값이다: FD_TOKEN 과 계정 자격증명을 함께 받는다.
	ModeTransition Mode = "transition"
	// ModeAccounts 는 계정 자격증명만 받는다. FD_TOKEN 은 부트스트랩 전용이다.
	ModeAccounts Mode = "accounts"
)

// ParseMode 는 FD_AUTH 값을 읽는다. 비면 transition 이고, 모르는 값은 오류다 - 오타를 기본값으로 접으면 좁혔다고 믿는
// 서버가 FD_TOKEN 을 어디서나 받는다.
func ParseMode(v string) (Mode, error) {
	switch m := Mode(strings.TrimSpace(v)); m {
	case "":
		return ModeTransition, nil
	case ModeTransition, ModeAccounts:
		return m, nil
	}
	return "", fmt.Errorf("FD_AUTH=%q 를 모른다 - transition(기본) 또는 accounts 다", clip(v, 40))
}

// ─────────────────────────────────────────────────────────────────────────────
// 토큰
// ─────────────────────────────────────────────────────────────────────────────

// TokenKind 는 비밀 값의 종류이고 그 값의 접두다.
type TokenKind string

const (
	// DeviceToken 은 기기 토큰이다(Authorization: Bearer). 원장에는 sha256 과 앞 8글자만(machine.token_hash · token_prefix).
	DeviceToken TokenKind = "fdd_"
	// SessionToken 은 화면 세션 쿠키다. 원장에는 sha256(web_session.id_hash).
	SessionToken TokenKind = "fds_"
	// LoginCode 는 일회용 로그인 코드다(부트스트랩 · 복구가 낸다). 로그인 폼에 붙여 넣으면 세션 쿠키로 한 번 바뀌고 사라진다.
	// 원장에서는 세션 쿠키와 같은 표(web_session)의 행이다 - 아직 브라우저에 안 건넨 세션이다. 쿠키로는 못 쓴다(접두가 다르다).
	LoginCode TokenKind = "fdl_"
	// InviteToken 은 초대 링크(`/invite/<토큰>`)의 비밀이다. 원장에는 sha256(invite.token_hash). 가입 화면에서 한 번 쓰고 끝난다.
	InviteToken TokenKind = "fdi_"
	// ResetToken 은 암호 재설정 링크(`/reset/<토큰>`)의 비밀이다. 원장에는 sha256(password_reset.token_hash). 로그인 코드와 **따로**
	// 둔다 - 로그인 코드는 세션 하나를 열 뿐이지만 재설정은 암호를 바꾸고 그 계정의 다른 세션을 모두 끝낸다(힘이 다르다). 옛 판이
	// 읽는 표(web_session)에 이 행을 두지 않으므로 옛 판의 /login 은 이 값을 모른다.
	ResetToken TokenKind = "fdr_"
	// DeviceCode 는 기기 코드 흐름의 폴링 비밀이다(POST /api/v1/device/token 의 device_code). 원장에는 sha256(device_code.code_hash).
	// 승인된 뒤 이 값 하나로 기기 토큰을 받으므로 가림(RedactTokens) 대상이다. 헤더로는 못 쓴다(pick).
	DeviceCode TokenKind = "fdc_"
	// WindowCred 는 대화 창(하네스 프로세스 하나)의 증표다. 서버가 그 창의 첫 띄움(SessionStart)에 한 번 내고 원장에는 sha256 만
	// 둔다(conversation_window.cred_sha). 기기는 상태 폴더의 0600 파일에 두고 그 창의 후속 띄움 · 넘겨받기가 창을 증명하는 데 낸다.
	// 헤더로는 못 쓴다(pick).
	WindowCred TokenKind = "fdw_"
)

// tokenKinds 는 예약한 접두 전부다 - 꼴 판정(KindOf), 로그 가림(RedactTokens), FD_TOKEN 겹침 경고(SharedTokenCollides)가 같은 목록을
// 본다.
var tokenKinds = []TokenKind{DeviceToken, SessionToken, LoginCode, InviteToken, ResetToken, DeviceCode, WindowCred}

// tokenBody 는 접두 뒤 글자 수다: 32바이트 난수를 base62 로 적은 길이(⌈256 / log2 62⌉ = 43). 앞을 0 으로 채워 늘 같다.
const tokenBody = 43

const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// NewToken 은 그 종류의 새 비밀 값이다. 엔트로피가 256비트라 원장에는 느린 해시가 아니라 sha256 이면 된다.
func NewToken(k TokenKind) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("난수를 못 읽었다: %w", err)
	}
	n := new(big.Int).SetBytes(b[:])
	body := make([]byte, tokenBody)
	sixtyTwo := big.NewInt(62)
	mod := new(big.Int)
	for i := tokenBody - 1; i >= 0; i-- {
		n.DivMod(n, sixtyTwo, mod)
		body[i] = base62[mod.Int64()]
	}
	return string(k) + string(body), nil
}

// KindOf 는 값이 어느 종류의 **모양**인가다. 접두 + base62 43글자가 아니면 거짓이다 - 원장 조회 전에 거른다.
func KindOf(v string) (TokenKind, bool) {
	for _, k := range tokenKinds {
		body, ok := strings.CutPrefix(v, string(k))
		if !ok {
			continue
		}
		if len(body) != tokenBody {
			return "", false
		}
		for i := 0; i < len(body); i++ {
			if strings.IndexByte(base62, body[i]) < 0 {
				return "", false
			}
		}
		return k, true
	}
	return "", false
}

// RedactTokens 는 글 안의 토큰 꼴(예약 접두 + base62 본문)을 접두만 남기고 가린다. 순수 함수다. 하류 오류 문장(메일 전송 실패 등)이
// 링크 · 토큰을 실어 와도 로그에는 접두 뒤가 남지 않는다.
func RedactTokens(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		k, ok := kindAt(s[i:])
		if !ok {
			b.WriteByte(s[i])
			i++
			continue
		}
		b.WriteString(string(k) + "…")
		i += len(k)
		for i < len(s) && strings.IndexByte(base62, s[i]) >= 0 {
			i++
		}
	}
	return b.String()
}

// SecretMask 는 RedactSecrets 가 비밀 자리에 두는 글이다.
const SecretMask = "•••"

// secretWords 는 비밀 낱말이다(소문자 - secretWordRE 의 낱말과 JSON 키 판정 secretJSONKey 가 이 한 표를 쓴다). 「api_key」 · 「api-key」는
// 마디 「key」로 걸린다.
var secretWords = []string{"password", "passwd", "passphrase", "pwd", "secret", "token", "apikey", "key", "authorization"}

// secretFieldWords 는 이름 칸 꼴(JSON 키 · 「Cookie: …」처럼 `:` · `=` 로 값을 단 이름)일 때만 비밀 낱말인 낱말이다 - 글 속 「auth 모듈」 ·
// 「cookie 배너」는 비밀이 아니라, 공백 뒤 낱말까지 가리는 secretWords 에 두지 않는다. auth 는 값 한 낱말(secretFieldRE), cookie 는
// 「a=1; sid=…」처럼 쌍을 잇는 값이라 이어진 쿠키 쌍 끝까지(cookieFieldRE) 가린다.
const (
	secretFieldAuth   = "auth"
	secretFieldCookie = "cookie"
)

var secretFieldWords = []string{secretFieldAuth, secretFieldCookie}

// cookieFieldRE 의 조각: 쿠키 이름, 값 낱말(공백 · 「;」 · 따옴표 · 백슬래시 · 가림 글자 앞까지 — 「,」는 바로 뒤에 글자가
// 붙으면 값 안(「sid=abc,def」), 띄어지면 쌍 구분), `=` 앞뒤 공백을 받은 「=값」.
const (
	cookieName = `[A-Za-z0-9_.\-]+`
	cookieWord = `[^\s;,"'\\•]+(?:,[^\s;,"'\\•]+)*`
	cookieEq   = `[ \t]*=[ \t]*(?:[^\s;,"'\\•]+(?:,[^\s;,"'\\•]+)*)?`
	// cookieExpires 는 값 안에 「, 」가 든 날짜 속성(「; Expires=Wed, 21 Oct 2015 07:28:00 GMT」)이다. 「,」에서 멈추면
	// 합친 Set-Cookie 의 그 뒤 쌍이 드러나므로 다음 「;」 · 따옴표 · 줄 끝까지 한 값으로 먹는다.
	cookieExpires = `[ \t]*;[ \t]*(?i:expires)[ \t]*=[^;"'\\\r\n•]*`
)

// secretKeyPattern 은 비밀 낱말 이름이다: 비밀 낱말 한 마디와 그 뒤 `_` · `-` 로 이은 마디.
var secretKeyPattern = `(?:` + strings.Join(secretWords, "|") + `)(?:[_-][A-Za-z0-9]+)*`

// secretKeyKeptTails 는 비밀 이름(JSON 키 · `:` · `=` 로 값을 단 이름)의 마지막 마디가 이것이면 비밀 이름이 아닌 꼬리다(「token_count」 ·
// 「token_type」 · 「key_id」 · 「auth_url」 - 값이 비밀이 아니라 그 비밀의 수 · 종류 · 이름표 · 주소다).
var secretKeyKeptTails = []string{"count", "type", "id", "expires", "expiry", "ttl", "name", "url", "uri", "method"}

// secretKeyTimeTails 는 바로 앞 마디가 때 낱말(secretKeyTimeHeads)일 때만 꼬리인 마디다(「refresh_token_expires_in」 · 「token_expires_at」 ·
// 「password_changed_at」은 기한 · 때, 「secret_in」 · 「password_at」은 비밀이다).
var (
	secretKeyTimeTails = []string{"in", "at"}
	secretKeyTimeHeads = []string{"expires", "expired", "expiry", "issued", "created", "updated", "changed", "rotated", "revoked", "refreshed", "last"}
)

// secretKeyKeptHeads 는 마디 「key」 바로 앞 마디가 이것이면 그 「key」는 비밀 낱말이 아니다(「sort_key」 · 「primaryKey」 · 「cache_key」 ·
// 「public_key」 - 정렬 · 색인 · 캐시의 열쇠 이름이나 공개 열쇠다). 「api_key」 · 「secret_key」 · 「private_key」는 그대로 비밀이다.
var secretKeyKeptHeads = []string{"sort", "primary", "foreign", "partition", "cache", "public", "row", "range", "lookup", "group",
	"unique", "map", "dedup", "idempotency"}

var (
	// secretHeadRE 는 널리 쓰는 서비스 토큰의 머리(sk- · ghp_ 등 · xox?-) 뒤 본문이다. 머리는 남기고 본문을 가린다. 앞 글자가 영숫자면
	// 낱말 안이라(risk-… ) 토큰 머리가 아니다.
	secretHeadRE = regexp.MustCompile(`(^|[^A-Za-z0-9_])(sk-|gh[pousr]_|github_pat_|xox[a-z]-)[A-Za-z0-9_\-]{4,}`)
	// secretWordRE · secretWordKoRE 는 「비밀 낱말 + 구분(:, =, 공백) + 값 한 낱말」이다. 낱말은 남기고 값을 가린다. 구분은 줄을 넘지
	// 않는다 - 가림이 한 줄 안에서 끝나야 자르기 경계(QuoteSnippet)를 넘는 비밀 조각이 없다. 비밀 낱말은 `_` · `-` 로 이은 이름의 한
	// 마디여도 된다(DB_PASSWORD · secret_key · access_token · client_secret · MY_TOKEN) - 앞 경계가 영숫자만 아니면 되고(`_` 허용), 뒤에
	// `_` · `-` 마디가 이어져도 된다. 낱말 안(monkey)은 아니다. 값 앞의 인증
	// 방식(Bearer · Basic · token)은 남기고 그 뒤를 가린다.
	// 이 셋은 마지막 묶음이 값이다 - 이름 판정 · 가림은 redactNamed 가 한다.
	secretWordRE = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9])(` + secretKeyPattern +
		`)([ \t]*[:=][ \t]*|[ \t]+)((?:bearer|basic|token)[ \t]+)?([^\s•]+)`)
	// secretFieldRE 는 이름 칸 꼴 비밀 낱말 auth + `:` · `=` + 값 한 낱말이다(「auth=…」).
	secretFieldRE = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9])(` + secretFieldAuth +
		`(?:[_-][A-Za-z0-9]+)*)([ \t]*[:=][ \t]*)((?:bearer|basic|token)[ \t]+)?([^\s•]+)`)
	// cookieFieldRE 는 이름 칸 꼴 cookie(Set-Cookie 포함) + `:` · `=` + 값이다. 값은 첫 낱말(「sid = …」처럼 `=` 앞뒤가 띄어져도 한
	// 쌍)과 그 뒤 같은 줄에 이어진 쿠키 쌍까지다: 「;」 뒤는 이름[=값](「; Path=/; HttpOnly」), 「,」 뒤는 이름=값(합친 Set-Cookie ·
	// 「theme=dark, sid=…」)이고, `=` 앞뒤 공백 · 탭을 받는다. `=` 없는 다음 낱말(「Cookie: sid=… 를 붙였다」의 「를」 · 「, then」 ·
	// 「SESSION_COOKIE_SECURE=true 로 바꾼다」의 「로」)에서 멈추고, 따옴표 · 백슬래시(감싼 문자열의 닫는 \")도 넘지 않는다. 여는
	// 따옴표는 남긴다.
	cookieFieldRE = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9])(` + secretFieldCookie +
		`(?:[_-][A-Za-z0-9]+)*)([ \t]*[:=][ \t]*)(["']?)(` + cookieWord + `(?:` + cookieEq + `)?(?:` + cookieExpires + `|[ \t]*;[ \t]*` + cookieName +
		`(?:` + cookieEq + `)?|[ \t]*,[ \t]*` + cookieName + cookieEq + `)*)`)
	// jsonKeyRE 는 따옴표로 감싼 JSON · 사전 키 + `:` 다(붙여 넣은 JSON - {"password":"…"} · {'secret': '…'} · 문자열 안 JSON 의
	// {\"password\":\"…\"} · 두 겹 이상 이스케이프한 {\\\"password\\\":…}). 따옴표 앞 백슬래시는 몇 개든 받고(값의 겹수는 jsonValueEnd 가
	// 값의 여는 따옴표로 센다 - 키 따옴표가 어긋난 꼴은 넘치게 가리는 쪽이다), 키 글자는 영숫자 · `_` · `-` · `.` 와 낱말 사이 공백 · 탭
	// (몇 칸이든)이다(「spring.datasource.password」 · 「db password」 · 「db  password」). 따옴표 안 앞뒤 공백 · 탭은 키 밖이다(「" password "」 -
	// 이름은 다듬은 것으로 잰다). 비밀 키인지는 secretJSONKey 가, 값의 끝은 jsonValueEnd 가 가른다. 키 길이에 상한을 두지 않는다 - 상한을
	// 넘는 긴 키(「…_password」)의 값이 가림을 피했다(RE2 라 길이와 무관하게 선형이다).
	jsonKeyRE = regexp.MustCompile(`\\*["'][ \t]*([A-Za-z0-9_.\-]+(?:[ \t]+[A-Za-z0-9_.\-]+)*)[ \t]*\\*["'][ \t]*:[ \t]*`)
	// bearerRE 는 비밀 낱말 없이 쓴 인증 머리 값(「Bearer <값>」)이다.
	bearerRE = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_])(bearer|basic)[ \t]+[^\s•]+`)
	// urlUserinfoRE 는 주소의 사용자 정보 비밀번호(scheme://사용자:비밀번호@호스트)다. 사용자 이름 · 호스트는 남긴다.
	urlUserinfoRE  = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.\-]*://[^\s/:@]*):[^\s/@]+@`)
	secretWordKoRE = regexp.MustCompile(`(암호|비밀번호|비번|패스워드|토큰)(은|는|이|가|을|를)?([ \t]*[:=][ \t]*|[ \t]+)[^\s•]+`)
	// mailRE 는 메일 주소다. 로컬 부분만 가린다(도메인은 남는다).
	mailRE = regexp.MustCompile(`[A-Za-z0-9._%+\-]+@((?:[A-Za-z0-9\-]+\.)+[A-Za-z]{2,})`)
	// blobRunRE 는 base64 · hex 글자로만 된 덩어리 후보다(blobSecret 이 다시 고른다).
	blobRunRE = regexp.MustCompile(`[A-Za-z0-9+/=_\-]{32,}`)
)

// RedactSecrets 는 사람이 친 글(채팅 답 인용 · 프롬프트 머리)을 원장에 실기 전에 비밀 꼴을 가린다. 순수 함수다. 가리는 것:
//   - fd 예약 접두 토큰(RedactTokens - 접두만 남는다)
//   - 서비스 토큰 머리(sk- · ghp_ · gho_ · ghu_ · ghs_ · ghr_ · github_pat_ · xox?-) 뒤 본문
//   - 비밀 낱말(암호 · 비밀번호 · 토큰 · password · token · key · authorization …, `_` · `-` 로 이은 이름의 마디 포함) 뒤 `:` · `=` ·
//     공백 다음 한 낱말(인증 방식 낱말은 남김), 이름 칸 꼴(`:` · `=`)의 auth 뒤 한 낱말, 이름 칸 꼴 cookie 뒤 쿠키 쌍들(「;」 ·
//     「,」로 이은 이름=값 · 「;」 뒤 속성 낱말, `=` 앞뒤 공백 허용 - `=` 없는 산문 낱말 · 따옴표 · 줄 끝에서 멈춤), 비밀 낱말
//     없는 「Bearer · Basic <값>」 - 이름이 꼬리 · 열쇠 머리로 비밀이 아니면(「sort_key」 · 「token_count」 · 「cookie_name」) JSON 키처럼 남긴다
//   - 따옴표로 감싼 비밀 키의 JSON · 사전 값(「"password":"…"」 - 따옴표 값은 공백이 있어도 닫는 따옴표까지)
//   - 주소의 사용자 정보 비밀번호(scheme://사용자:•••@호스트)
//   - 메일 주소의 로컬 부분
//   - 32자 이상의 base64 · hex 덩어리(hex 는 숫자 · 글자를 함께, base64 는 대 · 소문자 · 숫자를 함께 품을 때 - 케밥 꼴 카드 id · 경로
//     낱말은 남긴다. 32자 hex 키를 놓치지 않게 「넘는」이 아니라 「이상」이다)
//
// 가린 자리는 SecretMask 다. 모자라게 가리기보다 넘치게 가린다(값이 아닌 낱말이 가려져도 인용이 짧아질 뿐이다). 모든 꼴이 한 줄 안에서
// 끝난다.
func RedactSecrets(s string) string {
	s = RedactTokens(s)
	s = secretHeadRE.ReplaceAllString(s, "${1}${2}"+SecretMask)
	s = urlUserinfoRE.ReplaceAllString(s, "${1}:"+SecretMask+"@")
	s = redactJSONSecrets(s)
	s = redactNamed(s, cookieFieldRE)
	s = redactNamed(s, secretWordRE)
	s = redactNamed(s, secretFieldRE)
	s = bearerRE.ReplaceAllString(s, "${1}${2} "+SecretMask)
	s = secretWordKoRE.ReplaceAllString(s, "${1}${2}${3}"+SecretMask)
	s = mailRE.ReplaceAllString(s, SecretMask+"@${1}")
	return blobRunRE.ReplaceAllStringFunc(s, func(run string) string {
		if blobSecret(run) {
			return SecretMask
		}
		return run
	})
}

// redactNamed 는 「이름 + 구분 + 값」 꼴 re(마지막 묶음이 값, 둘째 묶음이 이름)의 자리마다 이름이 비밀 이름이면 값을 SecretMask 로 둔다.
// 이름은 둘째 묶음에서 앞으로 이름 글자(영숫자 · `_` · `-` · `.`)를 이어 붙인 온 이름이다(「CACHE_KEY」 · 「sort_key」 ·
// 「refresh_token_expires_in」) - 비밀 이름 판정은 JSON 키와 같은 secretJSONKey 하나다(YAML · env · 헤더 꼴도 같은 꼬리 · 머리 표). 순수
// 함수다.
//
// ★ 비밀 이름이 아니라 건너뛴 자리는 그 값을 삼키지 않는다 - 다음 찾기를 그 자리의 구분(셋째 묶음) 끝에서 다시 한다. 「sort_key password
// hunter2」에서 「sort_key」의 값 낱말로 읽힌 「password」가 다시 이름이 되어 「hunter2」를 가린다. 다시 찾는 자리 바로 앞 글자는 늘 구분
// 글자(공백 · 탭 · `:` · `=`)라, 그 자리에서 맞는 `^` 는 앞 경계 묶음(영숫자가 아님)과 같은 뜻이다.
func redactNamed(s string, re *regexp.Regexp) string {
	var b strings.Builder
	at, from := 0, 0
	for from <= len(s) {
		m := re.FindStringSubmatchIndex(s[from:])
		if m == nil {
			break
		}
		for i := range m {
			if m[i] >= 0 {
				m[i] += from
			}
		}
		name := m[4]
		for name > 0 && isNameByte(s[name-1]) {
			name--
		}
		if !secretJSONKey(s[name:m[5]]) {
			from = m[7] // 구분 끝 - 값 자리부터 다시 찾는다
			continue
		}
		val := m[len(m)-2]
		b.WriteString(s[at:val])
		b.WriteString(SecretMask)
		at = m[len(m)-1]
		from = at
	}
	b.WriteString(s[at:])
	return b.String()
}

// isNameByte 는 비밀 이름에 드는 글자인가다(영숫자 · `_` · `-` · `.`).
func isNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' || c == '.'
}

// redactJSONSecrets 는 따옴표로 감싼 비밀 키(secretJSONKey)의 JSON · 사전 값을 가린다. 키 · 따옴표 꼴은 남기고 값만 SecretMask 로 둔다:
// 따옴표 값은 같은 겹수의 닫는 따옴표까지(공백 · 이스케이프한 따옴표 포함, 줄은 넘지 않고 안 닫혔으면 줄 끝까지, 감싼 바깥 문자열이 먼저
// 닫히면 거기까지), 맨 값은 `,` · `}` · `]` · 공백 · 따옴표 앞까지. 값이 객체 · 배열(「{」 · 「[」)이면 가리지 않고 그 안의 키를 이어서
// 본다. 비밀 키가 아닌 키의 값도 건너뛰지 않는다 - 「"body":"{\"password\":\"…\"}"」처럼 문자열 값 안에 비밀 키가 있다. 순수 함수다.
func redactJSONSecrets(s string) string {
	var b strings.Builder
	at := 0
	for at < len(s) {
		m := jsonKeyRE.FindStringSubmatchIndex(s[at:])
		if m == nil {
			break
		}
		base := at
		head := base + m[1]
		b.WriteString(s[at:head])
		at = head
		if !secretJSONKey(s[base+m[2] : base+m[3]]) {
			continue
		}
		if open, closed, end, ok := jsonValueEnd(s[at:]); ok {
			b.WriteString(open + SecretMask + closed)
			at += end
		}
	}
	b.WriteString(s[at:])
	return b.String()
}

// escapeDepth 는 따옴표 앞 백슬래시 n 개가 나타내는 이스케이프 겹수다: 한 겹 풀 때마다 n 이 홀수면 그 따옴표는 글자로 남고 백슬래시는
// (n-1)/2 개가 된다 - 짝수가 될 때까지 센 수다(0 → 0, 1 → 1, 3 → 2, 7 → 3, 2 → 0: 이스케이프한 백슬래시 뒤의 맨 따옴표). 순수 함수다.
func escapeDepth(n int) int {
	d := 0
	for n%2 == 1 {
		d, n = d+1, (n-1)/2
	}
	return d
}

// jsonValueEnd 는 키 뒤 글 v 의 값 덩이다: 여는 따옴표 · 닫는 따옴표(맨 값 · 안 닫힌 값은 빈 글)와 값이 끝나는 자리. 객체 · 배열 · 빈
// 값이면 거짓이다. 따옴표 값의 겹수는 여는 따옴표 앞 백슬래시 수로 센다(escapeDepth) - 닫는 따옴표도 같은 겹수여야 한다.
func jsonValueEnd(v string) (string, string, int, bool) {
	k := len(v) - len(strings.TrimLeft(v, "\\"))
	switch {
	case k < len(v) && v[k] == '"':
		return quotedValueEnd(v, k, '"', escapeDepth(k))
	case k < len(v) && v[k] == '\'':
		return quotedValueEnd(v, k, '\'', 0)
	case v == "" || strings.ContainsAny(v[:1], "{[ \t\r\n,}]•"):
		return "", "", 0, false
	}
	for i := 1; i < len(v); i++ {
		if strings.ContainsRune(" \t\r\n,}]•\"'", rune(v[i])) {
			return "", "", i, true
		}
		if v[i] == '\\' { // 백슬래시 묶음 뒤 따옴표는 감싼 바깥 문자열의 따옴표다(\" - 맨 값의 끝). 경로 같은 맨 백슬래시는 값 안이다
			j := i + len(v[i:]) - len(strings.TrimLeft(v[i:], "\\"))
			if j < len(v) && v[j] == '"' {
				return "", "", i, true
			}
			i = j - 1
		}
	}
	return "", "", len(v), true
}

// quotedValueEnd 는 v[:open+1] 이 여는 따옴표 q(앞 백슬래시 open 개 - 겹수 d)인 값의 끝이다. 따옴표 q 마다 바로 앞 백슬래시 수 n 을 한 겹씩
// 푼다: 겹수 d 에 닿기 전에 n 이 짝수가 되면 그 따옴표는 이 값을 감싼 바깥 문자열을 닫는다(값은 그 백슬래시 앞까지 - 닫는 꼴 없이). d 겹을
// 다 푼 뒤 n 이 짝수면 이 값을 닫고(앞 백슬래시는 값 안의 이스케이프한 백슬래시다 - 가림에 든다), 홀수면 값 안에서 이스케이프한 따옴표다.
// 닫는 꼴은 원문에서 그 따옴표와 겹수 d 의 이스케이프(백슬래시 2^d-1 개)다 - 여는 꼴을 되쓰면 여는 따옴표 앞 백슬래시가 짝수(겹수 0 인데
// 백슬래시가 있는 꼴)일 때 닫는 쪽에 없던 백슬래시가 생겨 구조가 바뀐다.
// 한 칸씩 건너뛰면 「\\\"」(안쪽의 \")에서 값을 닫아 뒤 글자가 드러났다. 줄은 넘지 않는다(안 닫혔으면 줄 끝까지 - 모자라게보다 넘치게).
// 순수 함수다.
func quotedValueEnd(v string, open int, q byte, d int) (string, string, int, bool) {
	opener := v[:open+1]
	for i := open + 1; i < len(v); i++ {
		switch v[i] {
		case '\n':
			return opener, "", i, true
		case q:
			raw := countBackslashes(v, open, i)
			n := raw
			for lvl := 0; lvl < d; lvl++ {
				if n%2 == 0 {
					return opener, "", i - raw, true // 감싼 바깥 문자열이 먼저 닫힌다
				}
				n = (n - 1) / 2
			}
			if n%2 == 0 {
				w := 1<<d - 1 // 닫는 따옴표 자신의 이스케이프(겹수 d) - 그 앞 백슬래시는 값 안이다
				return opener, v[i-w : i+1], i + 1, true
			}
		}
	}
	return opener, "", len(v), true
}

// countBackslashes 는 v[i] 바로 앞(open 뒤)에 이어진 백슬래시 수다.
func countBackslashes(v string, open, i int) int {
	n := 0
	for j := i - 1; j > open && v[j] == '\\'; j-- {
		n++
	}
	return n
}

// secretJSONKey 는 JSON 키 이름 key 가 비밀 키인가다: `_` · `-` · 카멜 꼴 경계로 가른 마디 가운데 비밀 낱말(secretWords)이 있고, 마지막
// 마디가 꼬리(secretKeyKeptTails · 때 낱말 뒤 secretKeyTimeTails)가 아니다. 「key」 마디는 앞 마디가 열쇠 이름 머리(secretKeyKeptHeads)면 비밀 낱말로 세지 않는다
// (「db_password」 · 「accessToken」 · 「clientSecret」 · 「API_KEY」 · 「passphrase」 · 「cookie」는 비밀, 「token_count」 · 「keyId」 ·
// 「sort_key」 · 「monkey」는 아니다). 순수 함수다.
func secretJSONKey(key string) bool {
	var parts []string
	word := []rune{}
	flush := func() {
		if len(word) > 0 {
			parts = append(parts, strings.ToLower(string(word)))
			word = word[:0]
		}
	}
	rs := []rune(key)
	for i, r := range rs {
		switch {
		case r == '_' || r == '-' || r == '.' || r == ' ' || r == '\t':
			flush()
			continue
		case i > 0 && unicode.IsUpper(r) && (unicode.IsLower(rs[i-1]) || unicode.IsDigit(rs[i-1])):
			flush()
		}
		word = append(word, r)
	}
	flush()
	if n := len(parts); n == 0 || slices.Contains(secretKeyKeptTails, parts[n-1]) ||
		n > 1 && slices.Contains(secretKeyTimeTails, parts[n-1]) && slices.Contains(secretKeyTimeHeads, parts[n-2]) {
		return false
	}
	for i, p := range parts {
		if (slices.Contains(secretWords, p) || slices.Contains(secretFieldWords, p)) && !(p == "key" && i > 0 && slices.Contains(secretKeyKeptHeads, parts[i-1])) {
			return true
		}
	}
	return false
}

// blobSecret 은 base64 · hex 글자 덩어리 run 이 비밀 꼴인가다: hex 글자만이면 숫자와 글자를 함께, 아니면 대문자 · 소문자 · 숫자를 함께 품는다.
func blobSecret(run string) bool {
	var upper, lower, digit, nonHex bool
	for i := 0; i < len(run); i++ {
		c := run[i]
		switch {
		case c >= '0' && c <= '9':
			digit = true
		case c >= 'a' && c <= 'z':
			lower = true
			nonHex = nonHex || c > 'f'
		case c >= 'A' && c <= 'Z':
			upper = true
			nonHex = nonHex || c > 'F'
		default:
			nonHex = true
		}
	}
	if !nonHex && digit && (upper || lower) {
		return true
	}
	return upper && lower && digit
}

// kindAt 은 s 가 예약 접두로 시작하는가다.
func kindAt(s string) (TokenKind, bool) {
	for _, k := range tokenKinds {
		if strings.HasPrefix(s, string(k)) {
			return k, true
		}
	}
	return "", false
}

// Hash 는 원장에 담는 지문이다(sha256 16진).
func Hash(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// Prefix 는 화면에서 기기를 가리는 앞 8글자다(접두 4 + 본문 4). 이것만으로는 토큰을 못 쓴다.
func Prefix(v string) string {
	if len(v) <= 8 {
		return v
	}
	return v[:8]
}

// sameSecret 은 두 비밀을 상수 시간으로 맞댄다. 양쪽을 sha256 으로 먼저 접어 같은 길이(32바이트)로 맞댄다 -
// subtle.ConstantTimeCompare 는 길이가 다르면 곧장 거짓을 내므로, 원값을 그대로 주면 FD_TOKEN 처럼 형식이 안 정한 비밀의
// 길이가 응답 시간으로 샌다.
func sameSecret(a, b string) bool {
	ha, hb := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(ha[:], hb[:]) == 1
}

// SharedTokenMatches 는 받은 값이 서버의 FD_TOKEN 인가다. 서버에 토큰이 없으면 언제나 거짓이다.
func SharedTokenMatches(serverToken, got string) bool {
	return serverToken != "" && sameSecret(got, serverToken)
}

// SharedSecret 은 SecretOf 가 FD_TOKEN 과 정확히 같은 값에 내는 종류다. 접두가 아니다 - NewToken · KindOf 의 종류가 아니다.
const SharedSecret TokenKind = "FD_TOKEN"

// SecretOf 는 내민 비밀 값의 종류다. 순수 함수다. 어느 꼴도 아니면 빈 글이다. sharedToken 은 서버의 FD_TOKEN 이다(비면 없다).
//
// ★ **FD_TOKEN 과 정확히 같으면 꼴과 무관하게 SharedSecret 이다.** 접두(fdd_ · fds_ · fdl_)는 이 판이 새로 예약한 것이라 그보다
// 먼저 정한 FD_TOKEN 이 우연히 그 꼴일 수 있다. 꼴을 먼저 보면 그 배포는 갱신하는 순간 그 입구에서 401 이다. 자격증명이 들어오는
// 두 입구 - 헤더(pick)와 화면 로그인 폼(api 의 handleLogin) - 가 이 한 자리로 가른다. 따로 가르면 한쪽만 꼴을 먼저 본다(헤더는
// 통하는데 같은 FD_TOKEN 을 폼에 넣으면 로그인 코드 교환으로 빠져 401 이던 결함이 그 모양이다).
func SecretOf(sharedToken, v string) TokenKind {
	if SharedTokenMatches(sharedToken, v) {
		return SharedSecret
	}
	k, _ := KindOf(v)
	return k
}

// SharedTokenCollides 는 FD_TOKEN 이 이 판이 예약한 접두(tokenKinds)로 시작하는가다. 순수 함수다. 겹쳐도 통한다(pick 의
// ②가 정확히 같은 값을 먼저 FD_TOKEN 으로 읽는다) - 기동이 경고만 한다. 거절하면 그 FD_TOKEN 으로 붙던 배포가 갱신하는 순간
// 서버째 못 뜬다.
func SharedTokenCollides(token string) bool {
	_, ok := kindAt(token)
	return ok
}

// JudgeFirstAdmin 은 이 설정으로 첫 관리자를 만들 길이 있는가다. 순수 함수다. 참이면 기동을 거절한다.
//
// accounts 단계에서 관리자가 0명이면 첫 관리자는 FD_TOKEN 으로 여는 POST /admin/bootstrap 으로만 생긴다(fd admin recover 는
// 이미 있는 관리자의 코드를 낼 뿐이다). 그때 FD_TOKEN 까지 비면 그 서버는 누구도 로그인할 수 없는 채로 뜬다 - 아무 요청에도
// 401 만 내는 서버를 띄우지 않는다. transition 은 토큰이 비면 옛 동작(무인증 전권)이라 막지 않는다.
func JudgeFirstAdmin(m Mode, tokenSet bool, admins int) (refuse bool, reason string) {
	if m != ModeAccounts || tokenSet || admins > 0 {
		return false, ""
	}
	return true, "FD_AUTH=accounts 인데 관리자가 0명이고 FD_TOKEN 이 비었다 - 첫 관리자를 만들 길(FD_TOKEN 으로 여는 " +
		"POST /admin/bootstrap)이 없다. FD_TOKEN 을 주고 띄워 fd admin bootstrap 으로 첫 관리자를 만들어라"
}

// LedgerModeVerdict 는 JudgeLedgerMode 의 판정이다.
type LedgerModeVerdict struct {
	// Refuse 가 참이면 기동을 거절한다(포트를 열기 전). Reason 이 처방이다.
	Refuse bool
	Reason string
	// Record 는 원장에 새로 적을 표지다(빈 글이면 안 적는다). 기동이 포트를 연 뒤에 적는다.
	Record Mode
	// Warn 은 거절은 아니지만 기동 로그에 남길 사실이다(명시한 되돌리기).
	Warn string
}

// JudgeLedgerMode 는 이 기동의 인증 단계(m - 빈 FD_AUTH 는 transition 으로 풀린 값, explicit - FD_AUTH 를 글자로 줬나)를 원장에
// 마지막으로 적힌 표지(recorded - 없으면 빈 글)와 맞댄다. 순수 함수다.
//
// ★ 한 번 accounts 로 올린 원장은 FD_AUTH 가 비면(기본값 transition 으로 풀리면) 기동을 거절한다. 빠른 시작 · fd setup 의 기동 안내 ·
// 새 셸의 손 compose up 은 FD_AUTH 를 안 싣는다 - 그 길로 다시 뜬 서버가 말없이 공용 토큰 · 무인증 통과를 다시 열지 않게, 판정은
// 기동 길마다가 아니라 서버 기동 한 자리(뿌리)에 둔다(JudgeAnonymousExposure 와 같은 규율).
// ★ 되돌리기는 FD_AUTH=transition 을 **명시**할 때만이다. 그 기동은 transition 표지를 적어, 그 뒤 빈 FD_AUTH 기동은 다시 지금 동작이다
// (사람이 고른 단계가 transition 이다). 다시 좁히면(FD_AUTH=accounts) accounts 표지가 다시 선다 - 마지막 표지가 이긴다.
// ★ 표지가 있는데 읽지 못했으면(모르는 값) 「올렸다」로 읽는다 - 모르는 것을 transition 으로 접으면 표지가 깨진 원장이 공용 토큰으로 뜬다.
// ★ 표지 전(빈 원장 · 옛 판에서 올린 원장)의 빈 FD_AUTH 는 지금 동작 그대로다(transition, 아무것도 안 적는다).
func JudgeLedgerMode(m Mode, explicit bool, recorded string) LedgerModeVerdict {
	last := Mode(strings.TrimSpace(recorded))
	if last == "" {
		last = ModeTransition
	}
	raised := last != ModeTransition
	if !explicit {
		if raised {
			return LedgerModeVerdict{Refuse: true, Reason: "이 원장은 FD_AUTH=accounts 로 좁힌 적이 있다(원장의 마지막 인증 단계 표지가 " +
				clip(string(last), 40) + ") - FD_AUTH 없이 띄우면 기본값 transition 으로 공용 토큰 · 무인증 통과가 다시 열린다. " +
				"FD_AUTH=accounts 로 띄워라(선택 파일 /etc/flightdeck/compose.env 에 FD_AUTH=accounts 줄로 적으면 README 의 띄우기 · " +
				"/fd-update 가 그 줄로 띄운다 - 셸에 export 한 FD_AUTH 는 빈 값도 그 줄보다 먼저라 unset FD_AUTH 로 지운다). " +
				"되돌리려면 FD_AUTH=transition 을 명시한다"}
		}
		return LedgerModeVerdict{}
	}
	v := LedgerModeVerdict{}
	if m != last {
		v.Record = m
	}
	if raised && m == ModeTransition {
		v.Warn = "FD_AUTH=transition 을 명시해 계정 단계에서 전환 단계로 되돌린다 - 공용 토큰(FD_TOKEN)이 다시 전권으로 통한다. " +
			"다시 좁히려면 FD_AUTH=accounts 로 띄운다"
	}
	return v
}

// ─────────────────────────────────────────────────────────────────────────────
// 주체
// ─────────────────────────────────────────────────────────────────────────────

// Kind 는 무엇이 이 요청을 인증했는가다.
type Kind string

const (
	// KindDevice 는 기기 토큰이다 - 계정과 기기가 정해진다.
	KindDevice Kind = "device"
	// KindWeb 은 화면 세션 쿠키다 - 계정이 정해지고 기기는 없다.
	KindWeb Kind = "web"
	// KindShared 는 transition 단계의 FD_TOKEN 이다 - 누구인지 모른다. 지금까지처럼 전권이다(Admin) - 프로젝트 지우기 · 보관만 빼고(JudgeProjectAdmin).
	KindShared Kind = "shared"
	// KindBootstrap 은 accounts 단계에서 관리자 0명일 때 /admin/bootstrap 에 온 FD_TOKEN 이다. 첫 관리자를 만드는 일만 한다.
	KindBootstrap Kind = "bootstrap"
	// KindAnonymous 는 FD_TOKEN 이 빈 transition 서버의 무인증 통과다(옛 동작 - 루프백 직접 연결만, JudgeAnonymousRequest). accounts 에는 없다. 옛 동작 그대로 전권이다
	// (Admin) - 무인증이 항목 · 판단 · 선점 쓰기를 다 받는 서버에서 계정 끄기만 막으면 경계가 아니라 막다른 길이다(그 서버에서는
	// 부트스트랩도 못 해 관리자가 될 길이 없다). 경계가 필요하면 FD_TOKEN 을 켜거나 accounts 로 좁힌다. 프로젝트 지우기 · 보관만은
	// 예외로 단계와 상관없이 관리자의 브라우저 로그인만 한다(JudgeProjectAdmin) - FD_TOKEN 을 주고 다시 띄워 부트스트랩하는 길이 있다.
	KindAnonymous Kind = "anonymous"
)

// Kinds 는 주체 갈래 전부다. /metrics 의 주체별 계수가 이 목록을 따른다. 이름은 금 표 testdata/principal_kinds.json 이 잠근다.
var Kinds = []Kind{KindDevice, KindWeb, KindShared, KindAnonymous, KindBootstrap}

// 계정 역할(account.role).
const (
	RoleAdmin  = "admin"
	RoleMember = "member"
)

// Principal 은 요청 하나의 주체다. 쓰기의 행위자는 이것에서 온다(요청 본문의 칸에서가 아니다).
type Principal struct {
	Kind      Kind
	AccountID string // 기기 · 세션이면 그 계정. 공유 토큰 · 부트스트랩 · 무인증이면 빈 글
	Role      string // 계정의 역할. 공유 토큰 · 무인증은 admin(전권), 부트스트랩은 빈 글
	MachineID string // 기기 토큰이면 그 기기
	// DeviceToken 은 기기 토큰의 원장 지문(machine.token_hash)이다. 원값이 아니다. 쓰기 Tx 의 주체 재검사(store.Tx.RequireActor)가
	// 이것으로 「그 기기의 지금 토큰이 이 요청의 토큰인가」를 잰다 - 같은 기기 행의 토큰이 그사이 갈렸으면 옛 토큰의 쓰기는 안 선다.
	DeviceToken string
	// WebSession 은 세션 쿠키의 원장 지문(web_session.id_hash)이다. 원값이 아니다.
	WebSession string
	// ExpiresAt 은 이 자격증명이 스스로 끝나는 시각이다(화면 세션의 expires_at). 영값이면 끝이 없다(기기 토큰 · FD_TOKEN).
	// 열린 스트림은 다음 요청이 없어 게이트가 만료를 다시 못 보므로, 스트림이 이 시각에 스스로 닫는다.
	ExpiresAt time.Time
	// Screen 은 이 요청이 화면 표면(쿠키를 인정하는 경로 - Request.ScreenPath)으로 왔는가다. 누구인지가 아니라 어느 표면인지다:
	// 판단의 via(web) 와 회수 판단의 「대시보드(사람)」 문장이 이것을 본다. 게이트가 판정마다 채운다 - 요청 본문이 정하지 않는다.
	Screen bool
	// Bearer 는 이 요청의 자격증명이 Authorization 머리로 왔다는 것이다(기기 토큰 · 공용 토큰 - 머리가 있으면 쿠키보다 먼저 고른다).
	// 게이트가 판정마다 채운다(Screen 과 같다). 화면 쓰기(JudgeScreenWriter)는 브라우저의 것이라 이 머리를 실은 요청을 받지 않는다.
	Bearer bool
}

// Admin 은 관리자 일을 해도 되는가다.
func (p Principal) Admin() bool { return p.Role == RoleAdmin }

// Label 은 쓰기 기록(이벤트 payload · 판단 본문)에 남길 행위자 이름이다. 순수 함수다. **주체에서만 고른다** - 계정이 정해진
// 주체(기기 토큰 · 화면 세션)는 그 계정(과 기기)이고, 계정이 없는 주체는 그 종류(shared · anonymous · bootstrap)다. 요청 본문의
// 자기 신고는 이 이름에 안 온다: 공유 토큰 · 무인증의 본문 actor 를 행위자로 쓰면 누구든 아무 이름이나 적어 계정 행위처럼 보이는
// 감사 기록을 남긴다. 자기 신고는 버리지 않고 따로 싣는다(claimed_actor). 영값(게이트를 안 지난 ctx - 서버 안 명령 · 시험의
// 직접 호출)은 빈 이름으로 접지 않는다(unknown).
func (p Principal) Label() string {
	switch {
	case p.AccountID != "" && p.MachineID != "":
		return "account:" + p.AccountID + " machine:" + p.MachineID
	case p.AccountID != "":
		return "account:" + p.AccountID
	case p.Kind != "":
		return string(p.Kind)
	}
	return "unknown"
}

type ctxKey struct{}

// WithPrincipal 은 ctx 에 주체를 싣는다(인증 게이트가 한 번).
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, ctxKey{}, p)
}

// FromContext 는 게이트가 실은 주체다. 게이트를 안 지난 ctx 면 거짓이다.
//
// ★ 쓰기의 행위자를 읽는 자리는 이것 하나다 - 서비스(행위자 이름 · 기기)와 저장(행위자 칸)이 모두 여기서 꺼낸다. 요청 본문 ·
// 쿼리의 자칭 이름을 인자로 받아 주체를 덮는 길을 두지 않는다(DESIGN 「원칙 ①」). 서비스 층은 HTTP 를 모른다 - 게이트가 실은
// ctx 만 안다.
func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(ctxKey{}).(Principal)
	return p, ok
}

// ─────────────────────────────────────────────────────────────────────────────
// 원장 조회
// ─────────────────────────────────────────────────────────────────────────────

// ErrUnknown 은 원장에 그 자격증명이 없다는 것이다(지문이 맞는 행이 0).
var ErrUnknown = errors.New("원장에 없는 자격증명이다")

// DeviceFact 는 기기 토큰 지문으로 찾은 행이다.
type DeviceFact struct {
	MachineID, AccountID, Role string
	TokenHash                  string // 찾은 행의 지문(상수 시간으로 다시 맞댄다)
	Revoked, Disabled          bool   // 기기가 철회됐다 · 계정이 꺼졌다
}

// SessionFact 는 세션 쿠키 지문으로 찾은 행이다.
type SessionFact struct {
	IDHash, AccountID, Role string
	ExpiresAt               time.Time
	Disabled                bool
}

// Directory 는 판정이 묻는 원장이다(store 가 만족한다). 캐시하지 않는다 - 철회는 다음 요청부터 듣는다.
type Directory interface {
	DeviceCredential(ctx context.Context, tokenHash string) (DeviceFact, error)
	WebSessionCredential(ctx context.Context, idHash string) (SessionFact, error)
	AdminCount(ctx context.Context) (int, error)
}

// ─────────────────────────────────────────────────────────────────────────────
// 판정
// ─────────────────────────────────────────────────────────────────────────────

// Request 는 판정에 필요한 요청 사실이다. 경로의 뜻(화면인가 · 부트스트랩인가)은 표면이 판정해 싣는다.
type Request struct {
	Authorization string // 헤더 원문
	SessionCookie string // 화면 세션 쿠키 값
	SharedCookie  string // 옛 토큰 쿠키(FD_TOKEN 을 담은 fd_token) 값
	// CookieConflict 는 같은 이름의 로그인 쿠키가 값이 다르게 둘 이상 왔다는 것이다(경로 · 도메인이 다른 두 벌 - 같은 호스트의 다른 서버가
	// 심은 쿠키가 섞였을 수 있다). 화면 경로면 순서로 하나를 고르지 않고 거절한다 - 다시 로그인하면 그 자리가 옛(Path=/) 것을 지운다.
	CookieConflict bool
	// ScreenPath 는 쿠키를 인정하는 경로인가다. 거짓이면 쿠키를 안 본다(REST 는 헤더 전용).
	ScreenPath bool
	// BootstrapPath 는 /admin/bootstrap 인가다 - accounts 단계의 FD_TOKEN 이 통하는 유일한 자리다.
	BootstrapPath bool
	// RemoteAddr 는 이 연결의 원격 주소(host:port)이고 Header 는 요청 헤더 전부(http.Header 그대로)다. 토큰 없는 전환 서버가 무인증으로
	// 통과시켜도 되는 요청인가(JudgeAnonymousRequest)를 이 둘로 잰다 - 다른 갈래는 안 본다.
	RemoteAddr string
	Header     map[string][]string
}

// Decision 은 판정 한 번이다. 사유는 늘 채운다 - "헤더가 없다"와 "철회됐다"와 "부트스트랩 전용이다"는 처방이 다르다.
//
// ★ 사유에 자격증명 값을 싣지 않는다(접두조차). 사유는 401 본문으로 그대로 나간다.
type Decision struct {
	OK        bool
	Principal Principal
	Reason    string
	// Unavailable 은 원장을 못 읽어 판정하지 못했다는 것이다(503). 401 로 접으면 DB 장애가 "토큰이 틀렸다"로 읽힌다.
	Unavailable bool
	// Code 는 거절의 기계 갈래다(401 본문의 오류 코드). 비면 갈래 없는 401(unauthorized)이다. 클라이언트가 처방을 사유 문장이 아니라
	// 이 값으로 가른다 - 아웃박스 재생은 일시 중지(CodeAccountDisabled, 다시 켜면 통한다)와 영구 거절(CodeCredentialRevoked ·
	// CodeCredentialUnknown, 그 자격증명으로는 다시 안 통한다)을 다르게 다룬다(cmd/fd 의 JudgeReplayFailure).
	Code string
}

// 401 의 기계 갈래(Decision.Code).
const (
	// CodeAccountDisabled 는 자격증명은 맞지만 그 계정이 꺼져 있다는 것이다 - 관리자가 다시 켜면 같은 자격증명이 통한다(일시).
	CodeAccountDisabled = "account_disabled"
	// CodeCredentialRevoked 는 철회된 기기 토큰이다 - 그 토큰은 다시 안 통한다(영구, fd login 으로 새로 받는다).
	CodeCredentialRevoked = "credential_revoked"
	// CodeCredentialUnknown 은 서버가 모르는 기기 토큰이다(다른 서버의 것 · 지워진 기기) - 이 서버에서는 다시 안 통한다(영구).
	CodeCredentialUnknown = "credential_unknown"
)

// Authenticator 는 요청 → 주체다(확장 자리 - 나중 OIDC · SSO 는 이것을 바꿔 끼운다). fd serve 조립이 주입한다.
type Authenticator interface {
	Authenticate(ctx context.Context, req Request) Decision
}

// Gate 는 지금 구현이다: 기기 토큰 + 세션 쿠키 + FD_TOKEN.
type Gate struct {
	mode  Mode
	token string
	dir   Directory
	now   func() time.Time
}

// NewGate 는 판정기를 만든다. dir 이 nil 이면 계정 자격증명은 모두 "원장이 없다"로 거절한다(원장 없는 시험 조립).
func NewGate(mode Mode, token string, dir Directory, now func() time.Time) *Gate {
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &Gate{mode: mode, token: token, dir: dir, now: now}
}

// credential 은 요청이 내민 자격증명 하나다.
type credential struct {
	kind  credKind
	value string
}

type credKind int

const (
	credNone credKind = iota
	credDevice
	credSession
	credShared // 헤더의 기기 토큰 아닌 값 · 옛 토큰 쿠키
)

// pick 은 요청이 내민 자격증명 하나를 고른다. 순수 함수다. 못 고르면 거절 판정을 함께 낸다. sharedToken 은 서버의 FD_TOKEN 이다
// (비면 없다).
//
// 순서가 계약이다.
//  1. **헤더가 있으면 헤더만 본다.** 쿠키는 안 본다 - 무엇이 인증했는지가 요청마다 달라지면 안 된다.
//  2. **헤더 값이 FD_TOKEN 과 정확히 같으면 접두와 무관하게 FD_TOKEN 이다**(SecretOf - 로그인 폼과 같은 한 자리). 접두를 먼저
//     보면 그 배포의 훅 · MCP 가 갱신하는 순간 전부 401 이다. 기동이 그 FD_TOKEN 을 경고한다(fd serve).
//  3. 헤더의 세션 쿠키 · 로그인 코드는 거절이다. 코드는 로그인 폼에서 한 번 바꾸는 값이고, 헤더로 받으면 일회용이 아니게 된다.
//  4. 쿠키는 화면 경로에서만 본다. 세션 쿠키가 옛 토큰 쿠키보다 먼저다(둘 다 있으면 로그인한 계정이 이긴다). 같은 이름이 값이 다르게
//     둘 이상이면(CookieConflict) 순서로 고르지 않고 거절이다.
func pick(req Request, sharedToken string) (credential, *Decision) {
	if h := strings.TrimSpace(req.Authorization); h != "" {
		parts := strings.Fields(h)
		if len(parts) != 2 {
			return credential{}, &Decision{Reason: "Authorization 헤더가 'Bearer <token>' 형식이 아니다"}
		}
		if !strings.EqualFold(parts[0], "bearer") {
			return credential{}, &Decision{Reason: "Authorization 인증 방식이 Bearer 가 아니다"}
		}
		v := parts[1]
		switch SecretOf(sharedToken, v) {
		case SharedSecret:
			return credential{credShared, v}, nil
		case DeviceToken:
			return credential{credDevice, v}, nil
		case SessionToken, LoginCode, InviteToken, ResetToken, DeviceCode, WindowCred:
			return credential{}, &Decision{Reason: "이 값은 기기 토큰이 아니다 - 화면 쿠키 · 로그인 코드 · 초대 · 재설정 링크 · 기기 코드 · 창 증표는 헤더로 못 쓴다"}
		}
		if strings.HasPrefix(v, string(DeviceToken)) {
			return credential{}, &Decision{Reason: "기기 토큰의 모양이 아니다 - 잘렸거나 다른 값이 섞였다"}
		}
		return credential{credShared, v}, nil
	}
	session := strings.TrimSpace(req.SessionCookie)
	shared := strings.TrimSpace(req.SharedCookie)
	if req.ScreenPath {
		if req.CookieConflict {
			return credential{}, &Decision{Reason: CookieConflictReason}
		}
		if session != "" {
			if k, ok := KindOf(session); !ok || k != SessionToken {
				return credential{}, &Decision{Reason: "화면 세션 쿠키의 모양이 아니다 - 다시 로그인해라"}
			}
			return credential{credSession, session}, nil
		}
		if shared != "" {
			return credential{credShared, shared}, nil
		}
	} else if session != "" || shared != "" {
		// ★ 쿠키를 들고 REST 를 친 경우다. "헤더가 없다"로 접으면 브라우저에서 REST 를 부르는 도구를 만든 사람이 원인을 못 찾는다.
		return credential{}, &Decision{Reason: "쿠키가 있지만 이 경로는 화면이 아니다 - /api/v1 은 Authorization 헤더만 받는다"}
	}
	return credential{kind: credNone}, nil
}

// CookieConflictReason 은 같은 이름의 로그인 쿠키가 값이 다르게 둘 이상 온 화면 요청의 거절 사유다(Request.CookieConflict).
const CookieConflictReason = "같은 이름의 로그인 쿠키가 값이 다르게 둘 이상 왔다(같은 호스트의 다른 서버가 쿠키를 심었을 수 있다) - 어느 쪽도 고르지 않는다. 다시 로그인해라"

// Authenticate 는 요청 하나를 판정한다.
func (g *Gate) Authenticate(ctx context.Context, req Request) Decision {
	d := g.authenticate(ctx, req)
	if d.OK {
		d.Principal.Screen = req.ScreenPath
		d.Principal.Bearer = strings.TrimSpace(req.Authorization) != "" // pick 이 머리를 쿠키보다 먼저 고르는 조건과 같다
	}
	return d
}

func (g *Gate) authenticate(ctx context.Context, req Request) Decision {
	c, refused := pick(req, g.token)
	if refused != nil {
		return *refused
	}
	switch c.kind {
	case credDevice:
		return g.device(ctx, c.value)
	case credSession:
		return g.session(ctx, c.value)
	case credShared:
		return g.shared(ctx, c.value, req)
	}
	if g.mode == ModeTransition && g.token == "" && JudgeAnonymousRequest(req.RemoteAddr, req.Header) {
		return Decision{OK: true, Principal: anonymous,
			Reason: "서버에 토큰이 설정되지 않았다 - 전환 단계라 무인증으로 통과했다"}
	}
	return Decision{Reason: noCredential}
}

// noCredential 은 자격증명 없는 요청의 거절 사유다. 토큰 없는 전환 서버가 전달된 요청을 거절할 때도 이 문장 그대로다 - 사유가
// 갈리면 밖에서 「이 서버는 토큰이 없다」를 읽는 오라클이 된다.
const noCredential = "자격증명이 없다 - Authorization: Bearer <기기 토큰> 을 실어라(루프백도 같다)"

// JudgeAnonymousRequest 는 토큰 없는 전환 서버가 이 요청을 무인증 주체로 통과시켜도 되는가다. 순수 함수다. 무인증 통과의 두 갈래
// (자격증명 없음 · FD_TOKEN 꼴의 값)가 이 판정 하나만 거친다.
//
// 기동 판정(JudgeAnonymousExposure)은 설정만 본다 - 루프백 · 평문으로 띄운 서버를 사람이 나중에 tailscale serve · nginx · ssh -R
// 로 내보내면 그 판정은 이미 지났다. 그래서 요청마다 다시 잰다: **원격 주소가 루프백이고 · 전달 헤더(relayHeader - X-Forwarded-* ·
// Forwarded · X-Real-IP · Tailscale-User-* · Via · 클라이언트 주소 머리)가 하나도 없을 때만** 참이다. 원격 주소를 못 읽었으면 거짓이다.
//
// 남는 틈: 헤더를 안 붙이는 TCP 중계(ssh -R · socat · tailscale serve 의 TCP 전달)는 같은 호스트의 직접 연결과 구별되지 않는다.
// 그 배치는 FD_TOKEN 이나 FD_AUTH=accounts 로만 닫힌다.
func JudgeAnonymousRequest(remoteAddr string, header map[string][]string) bool {
	a, _ := remoteIP(remoteAddr) // 못 읽으면 영값이라 루프백이 아니다
	if !a.IsLoopback() {
		return false
	}
	for name := range header {
		if relayHeader(name) {
			return false
		}
	}
	return true
}

// relayHeader 는 이 헤더 이름이 앞의 프록시 · 중계가 붙이는 것인가다. 이름은 대소문자를 가리지 않는다(http.Header 는 정규형이지만
// 손으로 만든 지도는 아닐 수 있다).
//
// ★ 추정용이다 - 그 머리를 **붙이는** 중계만 가린다. 머리를 안 붙이는 중계(nginx 기본 proxy_pass · HAProxy http 기본값 · TCP 중계)는
// 못 가린다. 그래서 목록은 닫힌 쪽으로 넉넉히 둔다: RFC 9110 이 프록시에게 요구하는 Via, 흔한 앞단 · CDN 의 클라이언트 주소 머리
// (X-Client-IP · True-Client-IP · CF-Connecting-IP · Fastly-Client-IP · X-Cluster-Client-IP), 원래 값을 옮겨 적는 머리
// (X-Original-Forwarded-For · X-Original-Host · X-Host). 이 머리들은 판정이 읽지 않는다 - 있으면 거절할 뿐이다.
func relayHeader(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case "forwarded", "x-real-ip", "via", "x-client-ip", "true-client-ip", "cf-connecting-ip", "fastly-client-ip", "x-cluster-client-ip",
		"x-original-forwarded-for", "x-original-host", "x-host":
		return true
	}
	return strings.HasPrefix(n, "x-forwarded-") || strings.HasPrefix(n, "tailscale-user-")
}

// wrongToken 은 FD_TOKEN 꼴 값이 안 맞을 때의 사유다.
const wrongToken = "토큰이 일치하지 않는다"

// anonymous 는 토큰 없는 전환 서버의 무인증 주체다(KindAnonymous 의 ★ - 옛 동작 그대로 전권).
var anonymous = Principal{Kind: KindAnonymous, Role: RoleAdmin}

// shared 는 FD_TOKEN 갈래다.
func (g *Gate) shared(ctx context.Context, v string, req Request) Decision {
	if g.token == "" {
		if g.mode == ModeTransition {
			if !JudgeAnonymousRequest(req.RemoteAddr, req.Header) {
				// 토큰 켠 서버의 틀린 토큰과 같은 사유다(noCredential 의 ★ - 오라클을 안 만든다).
				return Decision{Reason: wrongToken}
			}
			// 옛 동작: 토큰이 없는 서버는 루프백 직접 연결이면 무엇을 내밀든 무인증으로 통과한다(클라이언트에 토큰이 남은 채 서버만 끈 배포).
			return Decision{OK: true, Principal: anonymous,
				Reason: "서버에 토큰이 설정되지 않아 대조할 기준이 없다 - 전환 단계라 무인증으로 통과했다"}
		}
		return Decision{Reason: "이 값은 기기 토큰이 아니고 이 서버에는 FD_TOKEN 이 없다 - fd login 으로 기기 토큰을 받아라"}
	}
	if !sameSecret(v, g.token) {
		return Decision{Reason: wrongToken}
	}
	if g.mode == ModeTransition {
		return Decision{OK: true, Principal: Principal{Kind: KindShared, Role: RoleAdmin},
			Reason: "FD_TOKEN 이 일치한다(전환 단계 - 기기마다 fd login 을 마치면 FD_AUTH=accounts 로 좁혀라)"}
	}
	if !req.BootstrapPath {
		return Decision{Reason: "FD_TOKEN 은 부트스트랩 전용이다(FD_AUTH=accounts) - 기기 토큰(fd login)이나 화면 로그인을 써라"}
	}
	if g.dir == nil {
		return Decision{Unavailable: true, Reason: "계정 원장이 없어 부트스트랩 여부를 못 쟀다"}
	}
	n, err := g.dir.AdminCount(ctx)
	if err != nil {
		return Decision{Unavailable: true, Reason: "관리자 수를 못 읽었다 - 원장에 붙지 못했다"}
	}
	if n > 0 {
		return Decision{Reason: "관리자가 이미 있다 - FD_TOKEN 은 첫 관리자를 만들 때만 통한다. " + RecoverHint}
	}
	return Decision{OK: true, Principal: Principal{Kind: KindBootstrap},
		Reason: "관리자가 없다 - FD_TOKEN 으로 첫 관리자를 만든다"}
}

// device 는 기기 토큰 갈래다.
func (g *Gate) device(ctx context.Context, v string) Decision {
	if g.dir == nil {
		return Decision{Reason: "이 서버는 계정 원장이 없어 기기 토큰을 대조할 수 없다"}
	}
	h := Hash(v)
	f, err := g.dir.DeviceCredential(ctx, h)
	return judgeDevice(h, f, err)
}

// judgeDevice 는 조회 결과를 판정으로 옮긴다. 순수 함수다.
func judgeDevice(want string, f DeviceFact, err error) Decision {
	switch {
	case errors.Is(err, ErrUnknown):
		return Decision{Code: CodeCredentialUnknown, Reason: "이 기기 토큰을 서버가 모른다 - 다른 서버의 토큰이거나 지워진 기기다. fd login 으로 다시 받아라"}
	case err != nil:
		return Decision{Unavailable: true, Reason: "기기 토큰을 못 대조했다 - 원장에 붙지 못했다"}
	case !sameSecret(f.TokenHash, want):
		return Decision{Code: CodeCredentialUnknown, Reason: "이 기기 토큰을 서버가 모른다 - 다른 서버의 토큰이거나 지워진 기기다. fd login 으로 다시 받아라"}
	case f.Revoked:
		return Decision{Code: CodeCredentialRevoked, Reason: "철회된 기기 토큰이다 - fd login 으로 새로 받아라"}
	case f.Disabled:
		return Decision{Code: CodeAccountDisabled, Reason: "이 기기의 계정이 꺼져 있다 - 관리자에게 물어라"}
	}
	return Decision{OK: true, Reason: "기기 토큰이 일치한다",
		Principal: Principal{Kind: KindDevice, AccountID: f.AccountID, Role: f.Role, MachineID: f.MachineID, DeviceToken: f.TokenHash}}
}

// session 은 화면 세션 쿠키 갈래다.
func (g *Gate) session(ctx context.Context, v string) Decision {
	if g.dir == nil {
		return Decision{Reason: "이 서버는 계정 원장이 없어 로그인 쿠키를 대조할 수 없다 - 다시 로그인해라"}
	}
	h := Hash(v)
	f, err := g.dir.WebSessionCredential(ctx, h)
	return judgeSession(h, f, err, g.now())
}

// judgeSession 은 조회 결과를 판정으로 옮긴다. 순수 함수다.
func judgeSession(want string, f SessionFact, err error, now time.Time) Decision {
	switch {
	case errors.Is(err, ErrUnknown):
		return Decision{Reason: "로그인이 끝났다(로그아웃했거나 지워졌다) - 다시 로그인해라"}
	case err != nil:
		return Decision{Unavailable: true, Reason: "로그인 쿠키를 못 대조했다 - 원장에 붙지 못했다"}
	case !sameSecret(f.IDHash, want):
		return Decision{Reason: "로그인이 끝났다(로그아웃했거나 지워졌다) - 다시 로그인해라"}
	case !now.Before(f.ExpiresAt):
		return Decision{Reason: "로그인이 만료됐다 - 다시 로그인해라"}
	case f.Disabled:
		return Decision{Code: CodeAccountDisabled, Reason: "이 계정이 꺼져 있다 - 관리자에게 물어라"}
	}
	return Decision{OK: true, Reason: "로그인 쿠키가 일치한다",
		Principal: Principal{Kind: KindWeb, AccountID: f.AccountID, Role: f.Role, WebSession: f.IDHash, ExpiresAt: f.ExpiresAt}}
}

func clip(s string, n int) string {
	rs := []rune(s)
	if len(rs) <= n {
		return s
	}
	return string(rs[:n]) + "…"
}

// RecoverHint 는 관리자가 이미 있는 원장에서 로그인 코드를 얻는 길이다. 부트스트랩 거절 두 자리(게이트 · 원장)가 같은 말을 한다.
// 옛 원장을 이어받은 서버는 판올림(020)이 만든 소유자 계정(login owner, 관리자)이 이미 있어 부트스트랩이 처음부터 닫혀 있다.
const RecoverHint = "관리자 로그인 코드는 서버 컨테이너 안의 fd admin recover <login> 이 낸다(옛 원장을 이어받았으면 login 은 owner 다)"

// SessionTTL 은 화면 세션의 수명이다(설계: 웹 세션 14일).
const SessionTTL = 14 * 24 * time.Hour

// LoginCodeTTL 은 일회용 로그인 코드의 수명이다. 코드는 터미널 · 응답 본문에 한 번 보이는 값이라 짧게 둔다.
const LoginCodeTTL = time.Hour

// loginMax 는 로그인 이름의 최대 길이다.
const loginMax = 64

// JudgeLogin 은 새 계정의 로그인 이름이 쓸 만한가다. 순수 함수다. 소문자 · 숫자 · `.` `_` `-` 만, 첫 글자는 소문자나 숫자다 -
// 화면 · 명령줄 · 로그에 그대로 실리는 이름이라 공백 · 대소문자 겹침 · 제어 문자를 처음부터 막는다.
func JudgeLogin(login string) error {
	if login == "" {
		return errors.New("로그인 이름이 비었다")
	}
	if len(login) > loginMax {
		return fmt.Errorf("로그인 이름이 %d 자를 넘는다", loginMax)
	}
	for i := 0; i < len(login); i++ {
		c := login[i]
		alnum := c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if i == 0 && !alnum {
			return errors.New("로그인 이름은 소문자나 숫자로 시작한다")
		}
		if !alnum && c != '.' && c != '_' && c != '-' {
			return fmt.Errorf("로그인 이름에 쓸 수 없는 글자가 있다(%d 번째) - 소문자 · 숫자 · . _ - 만 쓴다", i+1)
		}
	}
	return nil
}
