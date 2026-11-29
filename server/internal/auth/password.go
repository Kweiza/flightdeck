package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// 계정 암호 - argon2id 한 벌(설계 「계정 · 토큰 · 행위자」).
//
// ★ 원장에는 PHC 글(`$argon2id$v=19$m=…,t=…,p=…$<소금>$<해시>`)만 들어간다(account.password_hash). 암호 원값은 검증하는 그 자리에서만
// 산다 - 이벤트 · 오류 · 로그에 싣지 않는다.
//
// ★ 검증은 **글에 적힌 값으로** 잰다. 값을 바꿔도 옛 글이 그대로 통한다(다시 해시는 후속). 대신 받는 값에 상한을 둔다 - 원장의 글이
// 망가졌거나 누가 손으로 넣은 글이 메모리 · 시간을 무한히 쓰게 하지 않는다.

// 지금 판이 새 암호를 해시하는 값이다(OWASP 2023 권고의 최소: m=19 MiB, t=2, p=1).
const (
	passwordMemoryKiB = 19456
	passwordTime      = 2
	passwordThreads   = 1
	passwordSaltLen   = 16
	passwordKeyLen    = 32
)

// 검증이 받는 값의 상한이다. 넘는 글은 거절한다(아래 ★).
const (
	passwordMemoryMax  = 262144
	passwordTimeMax    = 10
	passwordThreadsMax = 8
	passwordKeyMax     = 64
	passwordSaltMax    = 64
)

// 암호 길이 규칙이다. 조합 규칙은 두지 않는다 - 길이가 강도의 대부분이고, 조합 규칙은 사람을 적어 두는 암호로 민다.
const (
	PasswordMinRunes = 8
	PasswordMaxBytes = 1024
)

// JudgePassword 는 새 암호가 쓸 만한가다. 순수 함수다. 거절 문장은 화면에 그대로 보인다(암호 값은 싣지 않는다).
func JudgePassword(pw string) error {
	if !utf8.ValidString(pw) {
		return errors.New("암호가 UTF-8 글자가 아니다")
	}
	if len(pw) > PasswordMaxBytes {
		return fmt.Errorf("암호가 %d 바이트를 넘는다", PasswordMaxBytes)
	}
	if strings.TrimSpace(pw) == "" || utf8.RuneCountInString(pw) < PasswordMinRunes {
		return fmt.Errorf("암호는 %d 글자 이상이다", PasswordMinRunes)
	}
	return nil
}

// HashPassword 는 새 암호의 PHC 글이다. 소금은 새 난수다.
func HashPassword(pw string) (string, error) {
	salt := make([]byte, passwordSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("난수를 못 읽었다: %w", err)
	}
	key := argon2.IDKey([]byte(pw), salt, passwordTime, passwordMemoryKiB, passwordThreads, passwordKeyLen)
	return encodePHC(phc{m: passwordMemoryKiB, t: passwordTime, p: passwordThreads, salt: salt, key: key}), nil
}

// VerifyPassword 는 암호가 그 PHC 글과 맞는가다. 글을 못 읽거나 상한을 넘으면 거짓이다(오류를 가르지 않는다 - 부르는 쪽의 처방이
// 「맞지 않다」로 같다). 비교는 상수 시간이다.
func VerifyPassword(encoded, pw string) bool {
	h, ok := decodePHC(encoded)
	if !ok {
		return false
	}
	got := argon2.IDKey([]byte(pw), h.salt, h.t, h.m, h.p, uint32(len(h.key)))
	return subtle.ConstantTimeCompare(got, h.key) == 1
}

// dummyPasswordHash 는 없는 계정 · 암호 없는 계정의 검증이 대신 재는 글이다. 같은 값(지금 판의 값)이라 그 계정이 있는지 없는지가
// 응답 시간으로 안 샌다. 소금 · 해시는 아무 값이다 - 어떤 암호도 맞지 않는다.
var dummyPasswordHash = encodePHC(phc{m: passwordMemoryKiB, t: passwordTime, p: passwordThreads,
	salt: make([]byte, passwordSaltLen), key: make([]byte, passwordKeyLen)})

// VerifyPasswordOrDummy 는 글이 비었으면(없는 계정 · 암호 없는 계정) 더미 글로 같은 비용을 쓰고 거짓을 낸다.
func VerifyPasswordOrDummy(encoded, pw string) bool {
	if encoded == "" {
		VerifyPassword(dummyPasswordHash, pw)
		return false
	}
	return VerifyPassword(encoded, pw)
}

type phc struct {
	m, t uint32
	p    uint8
	salt []byte
	key  []byte
}

var phcB64 = base64.RawStdEncoding

func encodePHC(h phc) string {
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, h.m, h.t, h.p,
		phcB64.EncodeToString(h.salt), phcB64.EncodeToString(h.key))
}

// decodePHC 는 PHC 글을 읽는다. 순수 함수다. 판(v=19)이 다르거나 값이 상한 밖이면 거짓이다.
func decodePHC(s string) (phc, bool) {
	parts := strings.Split(s, "$")
	// "", "argon2id", "v=19", "m=…,t=…,p=…", salt, key
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" || parts[2] != "v="+strconv.Itoa(argon2.Version) {
		return phc{}, false
	}
	var h phc
	for _, kv := range strings.Split(parts[3], ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return phc{}, false
		}
		n, err := strconv.ParseUint(v, 10, 32)
		if err != nil {
			return phc{}, false
		}
		switch k {
		case "m":
			h.m = uint32(n)
		case "t":
			h.t = uint32(n)
		case "p":
			if n > 255 {
				return phc{}, false
			}
			h.p = uint8(n)
		default:
			return phc{}, false
		}
	}
	salt, err1 := phcB64.DecodeString(parts[4])
	key, err2 := phcB64.DecodeString(parts[5])
	if err1 != nil || err2 != nil {
		return phc{}, false
	}
	h.salt, h.key = salt, key
	if h.m < 8*uint32(max(h.p, 1)) || h.m > passwordMemoryMax || h.t < 1 || h.t > passwordTimeMax ||
		h.p < 1 || h.p > passwordThreadsMax || len(h.key) < 16 || len(h.key) > passwordKeyMax ||
		len(h.salt) < 8 || len(h.salt) > passwordSaltMax {
		return phc{}, false
	}
	return h, true
}
