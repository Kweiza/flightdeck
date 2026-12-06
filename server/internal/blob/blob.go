// Package blob 은 첨부 바이트의 저장 자리다(설계 「첨부」). 잎 꾸러미다 - 원장(store)도 서비스도 모른다.
//
// 바이트는 내용 주소(sha256)로만 산다: 같은 바이트는 같은 자리 하나이고, 자리 이름은 검사한 64 소문자 hex 에서만 짓는다(경로 조각이 요청에서
// 오지 않는다). 누가 올렸는지 · 어디서 보이는지는 원장의 표(attachment · attachment_ref)가 정본이고, 여기는 바이트와 그 자리의 신원(LEDGER
// 표지) · 배타(볼륨 잠금)만 안다.
package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// Store 는 첨부 바이트 저장의 면이다(스펙 4.6.2 의 BlobStore). 지금 구현은 볼륨(Volume) 하나이고, 나중 S3 류가 같은 면을 단다.
type Store interface {
	// Put 은 r 에서 정확히 size 바이트를 읽어 그 sha256 이 sha 일 때만 제자리에 둔다. 크기 · 해시가 어긋나면 자리 변화 0 이다.
	Put(ctx context.Context, sha string, r io.Reader, size int64) error
	// Open 은 바이트를 읽기로 연다. 없으면 ErrNotFound.
	Open(sha string) (*os.File, os.FileInfo, error)
	// Stat 은 바이트의 크기다. 없으면 ErrNotFound.
	Stat(sha string) (int64, error)
	// Delete 는 바이트를 지운다. 없으면 nil 이다.
	Delete(sha string) error
}

var _ Store = (*Volume)(nil)

// 오류. 처리기가 상태 코드로 옮긴다(service · api).
var (
	ErrNotFound     = errors.New("첨부 바이트가 없다")
	ErrSizeMismatch = errors.New("본문 크기가 Content-Length 와 다르다")
	ErrHashMismatch = errors.New("본문의 sha256 이 경로의 sha256 과 다르다")
	ErrNoSpace      = errors.New("첨부 자리의 디스크가 찼다")
	ErrBadSHA       = errors.New("sha256 은 64 자 소문자 hex 여야 한다")
)

var shaRE = regexp.MustCompile(`^[0-9a-f]{64}$`)

// ValidSHA 는 s 가 64 자 소문자 hex 인가다. 순수 함수다. 자리 이름을 짓는 모든 길이 이것을 먼저 지난다.
func ValidSHA(s string) bool { return shaRE.MatchString(s) }

// Class 는 첨부 종류다 - 종류마다 크기 상한이 다르다(스펙 4.6.1: 그림 · 영상 · 파일).
type Class string

const (
	ClassImage Class = "image"
	ClassVideo Class = "video"
	ClassFile  Class = "file" // 글 · 그 밖
)

// Limits 는 첨부 상한이다(서버 설정의 기본값 - 스펙 4.6.1). Total 은 서버 전체 첨부 용량(서로 다른 바이트의 합)이고 0 이면 새 올리기를
// 받지 않는다(읽기는 그대로).
type Limits struct {
	Image, Video, File, Total int64
}

// MiB · GiB 는 상한의 단위다.
const (
	MiB int64 = 1 << 20
	GiB int64 = 1 << 30
)

// DefaultLimits 는 기본 상한이다: 그림 20 MiB · 영상 200 MiB · 파일 10 MiB · 전체 20 GiB.
var DefaultLimits = Limits{Image: 20 * MiB, Video: 200 * MiB, File: 10 * MiB, Total: 20 * GiB}

// For 는 종류 c 의 상한이다.
func (l Limits) For(c Class) int64 {
	switch c {
	case ClassImage:
		return l.Image
	case ClassVideo:
		return l.Video
	}
	return l.File
}

// Max 는 종류 상한 가운데 가장 큰 값이다 - 종류를 모르는 본문 전 판정(Content-Length)이 이것으로 끊는다.
func (l Limits) Max() int64 { return max(l.Image, l.Video, l.File) }

// 상한 환경 변수(fd serve 가 읽고 기동 판정이 잰다).
const (
	EnvQuota    = "FD_ATTACH_QUOTA"
	EnvImageMax = "FD_ATTACH_IMAGE_MAX"
	EnvVideoMax = "FD_ATTACH_VIDEO_MAX"
	EnvFileMax  = "FD_ATTACH_FILE_MAX"
)

// ParseLimits 는 환경에서 상한을 읽는다. 순수 함수다(get 은 환경 읽기). 빈 값은 기본값, 못 읽는 값은 오류다 - 서버는 기동을 거절한다
// (잘못 적은 상한이 조용히 기본값으로 떨어지면 사람이 정한 경계가 사라진다). 종류 상한은 1 바이트 이상, 전체는 0(올리기 끔) 이상이다.
func ParseLimits(get func(string) string) (Limits, error) {
	l := DefaultLimits
	for _, f := range []struct {
		env  string
		dst  *int64
		zero bool
	}{{EnvQuota, &l.Total, true}, {EnvImageMax, &l.Image, false}, {EnvVideoMax, &l.Video, false}, {EnvFileMax, &l.File, false}} {
		raw := strings.TrimSpace(get(f.env))
		if raw == "" {
			continue
		}
		n, err := ParseSize(raw)
		if err != nil {
			return Limits{}, fmt.Errorf("%s=%q 를 못 읽었다: %w", f.env, clip(raw, 40), err)
		}
		if n == 0 && !f.zero {
			return Limits{}, fmt.Errorf("%s 는 1 바이트 이상이어야 한다(0 은 %s 에만 - 올리기 끔)", f.env, EnvQuota)
		}
		*f.dst = n
	}
	return l, nil
}

// ParseSize 는 「123」 · 「20MiB」 · 「20M」 · 「1.5G」 꼴의 바이트 수다. 순수 함수다. 접미 K · M · G · T(뒤의 i · B 는 있어도 없어도 된다)는
// 1024 배수다. 음수 · 넘침 · 모르는 접미는 오류다.
func ParseSize(s string) (int64, error) {
	t := strings.TrimSpace(s)
	u := strings.ToUpper(t)
	u = strings.TrimSuffix(u, "B")
	u = strings.TrimSuffix(u, "I")
	mult := int64(1)
	if n := len(u); n > 0 {
		switch u[n-1] {
		case 'K':
			mult, u = 1<<10, u[:n-1]
		case 'M':
			mult, u = 1<<20, u[:n-1]
		case 'G':
			mult, u = 1<<30, u[:n-1]
		case 'T':
			mult, u = 1<<40, u[:n-1]
		}
	}
	u = strings.TrimSpace(u)
	// 십진 숫자(소수점 하나까지)만 받는다 - ParseFloat 는 NaN · Inf · 16진 · 지수 꼴도 받는데, NaN 은 아래 범위 비교를 모두 지나 정수 변환이
	// 플랫폼마다 다른 값이 된다(못 읽는 값이 조용히 기동을 지난다).
	if !sizeRE.MatchString(u) {
		return 0, fmt.Errorf("크기 꼴이 아니다(예: 20GiB · 200MiB · 1048576)")
	}
	f, err := strconv.ParseFloat(u, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return 0, fmt.Errorf("크기 꼴이 아니다(예: 20GiB · 200MiB · 1048576)")
	}
	v := f * float64(mult)
	if v >= 1<<62 {
		return 0, fmt.Errorf("크기가 너무 크다")
	}
	n := int64(v)
	if n < 0 || n >= 1<<62 {
		return 0, fmt.Errorf("크기가 범위 밖이다")
	}
	return n, nil
}

// sizeRE 는 ParseSize 가 받는 숫자 꼴이다(접미를 뗀 뒤).
var sizeRE = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// HeaderLimits 는 종류 상한을 알리는 응답 머리다(GET /api/v1/attachments). 비밀이 아니고 sha · 주체와 무관한 서버 설정값이다.
const HeaderLimits = "Fd-Attachment-Limits"

// FormatLimits 는 종류 상한을 머리 값 `image=<n>; video=<n>; file=<n>` 으로 짓는다. 순수 함수다. ParseLimits 와 한 쌍이다(왕복 시험).
func FormatLimits(l Limits) string {
	return "image=" + strconv.FormatInt(l.Image, 10) + "; video=" + strconv.FormatInt(l.Video, 10) + "; file=" + strconv.FormatInt(l.File, 10)
}

// ParseLimitsHeader 는 FormatLimits 가 지은 값을 읽는다. 순수 함수다. 세 종류가 모두 1 이상의 정수로 있어야 ok 다(하나라도 모르면 부르는
// 쪽이 기본 상한을 쓴다). Total 은 싣지 않는다(0).
func ParseLimitsHeader(v string) (Limits, bool) {
	var l Limits
	seen := 0
	for _, part := range strings.Split(v, ";") {
		k, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			return Limits{}, false
		}
		n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
		if err != nil || n < 1 {
			return Limits{}, false
		}
		switch strings.TrimSpace(k) {
		case "image":
			l.Image = n
		case "video":
			l.Video = n
		case "file":
			l.File = n
		default:
			continue
		}
		seen++
	}
	if seen != 3 || l.Image == 0 || l.Video == 0 || l.File == 0 {
		return Limits{}, false
	}
	return l, true
}
