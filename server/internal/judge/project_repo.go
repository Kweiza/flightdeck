package judge

import (
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kweiza/flightdeck/internal/model"
)

// 프로젝트 등록 - 프로젝트 키가 **어느 저장소인가**를 지문으로 잰다(project_repo, 증분 048). 판정은 순수 함수 넷이다:
//   - ProjectKeyRefusal: 키의 꼴(서버 안 이름이자 REST 경로 마디).
//   - NormalizeRemote: 원격 주소를 클론 방식(https · ssh · scp 꼴)과 자격증명에 무관한 `host/경로` 하나로 접는다.
//   - CanonicalFingerprint: 요청의 루트 sha · 원격 주소를 정렬 · 중복 없는 지문으로 접고 꼴을 잰다.
//   - JudgeProjectRegistration: 지금 원장의 지문과 요청 지문을 맞대 만들기 · 받기 · 거절을 정한다.
// 서비스(RegisterProject)는 이 넷만 거치고, 대조는 쓰기와 같은 트랜잭션 안에서 다시 읽은 지문으로 한다.

// RemoteMaxBytes 는 정규화한 원격 주소의 바이트 상한이다 - 주소 하나가 표의 열쇠 칸이 된다.
const RemoteMaxBytes = 512

// 등록 판정의 거절 코드다 - api 가 상태로 옮긴다(fingerprint_mismatch 는 409, adopt_forbidden 은 403, 나머지는 400).
const (
	RegCodeBadKey              = "bad_project_key"
	RegCodeBadFingerprint      = "bad_fingerprint"
	RegCodeFingerprintMissing  = "fingerprint_missing"
	RegCodeFingerprintMismatch = "fingerprint_mismatch"
	RegCodeBadDefaultBranch    = "bad_default_branch"
	RegCodeAdoptForbidden      = "adopt_forbidden"
)

// 등록이 받아진 까닭(RegistrationVerdict.MatchedBy)이다.
const (
	RegMatchNew     = "new"     // 없는 키라 만들었다
	RegMatchAdopted = "adopted" // 지문이 없던 옛 프로젝트(세션 열기의 자동 등록으로 생긴 것)가 이 지문을 받았다
	RegMatchRoot    = "root"    // 루트 커밋이 겹쳤다
	RegMatchRemote  = "remote"  // 한쪽에 루트가 없어(얕은 클론) 정규화한 원격 주소로 맞댔다
)

// ProjectKeyRefusal 은 프로젝트 키 key 를 못 받는 사유다(받으면 빈 글). 순수 함수다.
//
// 키는 클라이언트가 주 저장소 basename 으로 짓는다(judge.ProjectIDFromPath) - 그 값이 지나야 옛 키가 그대로 맞는다. 그래서 막는 것은 경로
// 마디를 깨는 글자(`/` · `\`), `.` · `..`, 앞뒤 공백, 제어 글자, 깨진 UTF-8 뿐이다. 바이트 상한은 쓰는 자리(store.UpsertProject 의 이벤트
// 키 상한)가 잰다.
func ProjectKeyRefusal(key string) string {
	switch {
	case key == "":
		return "프로젝트 키가 비었다"
	case strings.TrimSpace(key) != key:
		return "프로젝트 키 앞뒤에 공백이 있다"
	case !utf8.ValidString(key):
		return "프로젝트 키가 UTF-8 이 아니다"
	case key == "." || key == "..":
		return "프로젝트 키가 . · .. 이다"
	case strings.ContainsAny(key, `/\`):
		return "프로젝트 키에 경로 구분자(/ · \\)가 있다 - 키는 주 저장소 이름 하나다"
	case strings.IndexFunc(key, unicode.IsControl) >= 0:
		return "프로젝트 키에 제어 글자가 있다"
	}
	return ""
}

// BranchNameRefusal 은 기본 브랜치 이름 b 를 못 받는 사유다(받으면 빈 글). 순수 함수다. git check-ref-format 의 브랜치 규칙 가운데 이름
// 하나로 가를 수 있는 것을 잰다: 빈 글 · 앞뒤 공백 · 255 바이트 초과 · 제어 글자 · 공백 · `~^:?*[\` · `..` · `@{` · `//` · 앞 `-` · 앞뒤 `/` ·
// 끝 `.` · `.lock` 끝 · 마디 앞 `.` · `@` 하나.
func BranchNameRefusal(b string) string {
	bad := func() bool {
		switch {
		case b == "" || b == "@" || len(b) > 255 || !utf8.ValidString(b):
			return true
		case strings.ContainsAny(b, " ~^:?*[\\") || strings.IndexFunc(b, unicode.IsControl) >= 0 || strings.IndexFunc(b, unicode.IsSpace) >= 0:
			return true
		case strings.Contains(b, "..") || strings.Contains(b, "@{") || strings.Contains(b, "//"):
			return true
		case strings.HasPrefix(b, "-") || strings.HasPrefix(b, "/") || strings.HasSuffix(b, "/") || strings.HasSuffix(b, ".") ||
			strings.HasSuffix(b, ".lock"):
			return true
		}
		for _, seg := range strings.Split(b, "/") {
			if strings.HasPrefix(seg, ".") {
				return true
			}
		}
		return false
	}
	if bad() {
		return "기본 브랜치 이름이 git 브랜치 이름 꼴이 아니다"
	}
	return ""
}

// NormalizeRemote 는 원격 주소 raw 를 `host/경로`(소문자)로 접는다. 순수 함수다. 빈 주소와 망 주소가 아닌 것(로컬 경로 · file://)은
// 빈 글이다 - 그 기기 안에서만 뜻이 있어 다른 기기의 클론과 맞댈 수 없다.
//
// 같은 저장소의 `https://host/o/r.git` · `ssh://git@host:22/o/r` · `git@host:o/r.git` 가 모두 `host/o/r` 다. 사용자 정보(`user:token@`)와
// 포트는 버린다 - 자격증명이 원장에 남지 않고, 클론 방식이 지문을 가르지 않는다. 질의 · 조각 · 퍼센트 인코딩이 든 주소, 공백 · 제어 글자가
// 든 주소는 오류다(마디 경계를 바꾸는 꼴을 지문으로 받지 않는다).
func NormalizeRemote(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if !utf8.ValidString(s) || strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return "", fmt.Errorf("원격 주소에 공백 · 제어 글자 · 깨진 UTF-8 이 있다")
	}
	var host, path string
	if i := strings.Index(s, "://"); i >= 0 {
		u, err := url.Parse(s)
		if err != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(s, "#") ||
			strings.Contains(u.EscapedPath(), "%") {
			return "", fmt.Errorf("원격 주소를 읽지 못했다(질의 · 조각 · 퍼센트 인코딩은 받지 않는다)")
		}
		switch strings.ToLower(u.Scheme) {
		case "https", "http", "ssh", "git+ssh", "ssh+git", "git":
		case "file":
			return "", nil
		default:
			return "", fmt.Errorf("원격 주소의 스킴을 모른다(https · http · ssh · git 만 받는다)")
		}
		host, path = u.Hostname(), u.Path
	} else {
		// scp 꼴 `[사용자@]호스트:경로` - 첫 `:` 앞에 `/` 가 있거나 `:` 가 없으면 로컬 경로다(git 의 규칙과 같다).
		colon := strings.Index(s, ":")
		if colon <= 0 || strings.Contains(s[:colon], "/") {
			return "", nil
		}
		host, path = s[:colon], s[colon+1:]
		if at := strings.LastIndex(host, "@"); at >= 0 {
			host = host[at+1:]
		}
	}
	host = strings.ToLower(strings.Trim(host, "[]"))
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	path = strings.Trim(path, "/")
	if host == "" || path == "" {
		return "", fmt.Errorf("원격 주소에 호스트나 경로가 없다")
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("원격 주소의 경로 마디가 비었거나 . · .. 이다")
		}
	}
	out := strings.ToLower(host + "/" + path)
	if len(out) > RemoteMaxBytes {
		return "", fmt.Errorf("원격 주소가 %d 바이트를 넘는다", RemoteMaxBytes)
	}
	return out, nil
}

// CanonicalFingerprint 는 요청의 루트 sha 목록과 원격 주소를 지문으로 접는다. 순수 함수다. 루트는 소문자 hex 40 · 64 자만 받고(관측의
// 저장소 지문과 같은 꼴 - ObsIsSHA), 개수는 관측과 같은 상한(model.ObsFingerprintsMax)이다. 같은 값이 둘이면 하나로 접는다. 원격 주소는
// NormalizeRemote 로 접고, 망 주소가 아니면 뺀다. 거절이면 사유를 낸다(빈 글이면 받음).
func CanonicalFingerprint(roots []string, remote string) (model.RepoFingerprint, string) {
	var f model.RepoFingerprint
	if len(roots) > model.ObsFingerprintsMax {
		return f, fmt.Sprintf("루트 커밋이 %d 개를 넘는다", model.ObsFingerprintsMax)
	}
	for _, r := range roots {
		if !ObsIsSHA(r) {
			return model.RepoFingerprint{}, "루트 커밋은 소문자 hex 40 · 64 자여야 한다"
		}
		f.Roots = append(f.Roots, r)
	}
	slices.Sort(f.Roots)
	f.Roots = slices.Compact(f.Roots)
	norm, err := NormalizeRemote(remote)
	if err != nil {
		return model.RepoFingerprint{}, err.Error()
	}
	if norm != "" {
		f.Remotes = []string{norm}
	}
	return f, ""
}

// RegistrationVerdict 는 등록 요청 하나의 판정이다. OK 면 Add 가 원장에 더할 지문(이미 있는 값은 뺀 것)이고 MatchedBy 가 받은 까닭이다.
// 거절이면 Code · Reason 이 찬다.
type RegistrationVerdict struct {
	OK        bool
	MatchedBy string
	Add       model.RepoFingerprint
	Code      string
	Reason    string
}

// AdoptBasis 는 지문 없는 옛 프로젝트에 첫 지문을 달아도 되는 근거다(JudgeProjectRegistration 의 입양 갈래).
//   - Trusted: 입양을 맡길 수 있는 주체다 - 마운트 주인 길(소유자 계정의 기기 · 전환 단계 주체 · 서버 안 호출) 또는 관리자. 옛 프로젝트는
//     그 길의 세션 열기 자동 등록으로 생겼다.
//   - ServerRoots: 서버가 그 프로젝트의 마운트 경로(project.path)에서 직접 읽은 루트 커밋이다(정렬 · 중복 없음, 못 읽었으면 빈다).
type AdoptBasis struct {
	Trusted     bool
	ServerRoots []string
}

// JudgeProjectRegistration 은 키가 원장에 있는가(exists), 그 지문(stored)과 요청 지문(req - CanonicalFingerprint 를 지난 것), 입양
// 근거(adopt)로 등록을 판정한다. 순수 함수다.
//
//   - 요청 지문이 비면 거절이다(fingerprint_missing) - 무엇과도 맞댈 수 없는 등록은 남의 키를 그냥 묶는다.
//   - 없는 키: 만든다(new).
//   - 지문이 없는 옛 프로젝트: 맡길 수 있는 주체(adopt.Trusted)이거나 요청 루트가 서버가 마운트에서 읽은 루트와 겹치면 이 지문을
//     받는다(adopted) - 세션 열기의 자동 등록으로 생긴 프로젝트에는 맞댈 기록이 없다. 그 밖은 거절이다(adopt_forbidden) - 아무 기기나
//     첫 등록으로 남의 옛 키를 다른 저장소의 지문에 묶어 선점하지 못하게.
//   - 양쪽에 루트가 있으면 루트로만 잰다: 하나라도 겹치면 받고(root, 새 루트 · 원격은 더한다), 하나도 안 겹치면 거절이다
//     (fingerprint_mismatch - 다른 저장소다). 원격 주소가 같아도 루트가 다르면 거절이다(같은 주소에 다시 만든 저장소).
//   - 한쪽에 루트가 없으면(얕은 클론) 정규화한 원격 주소로 잰다: 겹치면 받고(remote - 응답이 그 사실을 적는다), 아니면 거절이다.
func JudgeProjectRegistration(exists bool, stored, req model.RepoFingerprint, adopt AdoptBasis) RegistrationVerdict {
	if req.Empty() {
		return RegistrationVerdict{Code: RegCodeFingerprintMissing,
			Reason: "지문이 없다 - 루트 커밋(git rev-list --max-parents=0 HEAD)이나 망 원격 주소 가운데 하나는 있어야 맞댈 수 있다"}
	}
	switch {
	case !exists:
		return RegistrationVerdict{OK: true, MatchedBy: RegMatchNew, Add: req}
	case stored.Empty():
		if !adopt.Trusted && !overlaps(adopt.ServerRoots, req.Roots) {
			return RegistrationVerdict{Code: RegCodeAdoptForbidden,
				Reason: "지문 없는 옛 프로젝트다 - 소유자 · 관리자 기기가 등록하거나, 루트 커밋이 서버가 그 프로젝트 저장소에서 읽은 것과 겹쳐야 지문을 단다"}
		}
		return RegistrationVerdict{OK: true, MatchedBy: RegMatchAdopted, Add: req}
	case len(stored.Roots) > 0 && len(req.Roots) > 0:
		if !overlaps(stored.Roots, req.Roots) {
			return RegistrationVerdict{Code: RegCodeFingerprintMismatch,
				Reason: "이 키의 프로젝트와 루트 커밋이 하나도 안 겹친다 - 다른 저장소다"}
		}
		return RegistrationVerdict{OK: true, MatchedBy: RegMatchRoot, Add: missingFrom(stored, req)}
	}
	if !overlaps(stored.Remotes, req.Remotes) {
		return RegistrationVerdict{Code: RegCodeFingerprintMismatch,
			Reason: "한쪽에 루트 커밋이 없어(얕은 클론) 원격 주소로 맞댔는데 겹치지 않는다 - 다른 저장소이거나, 깊은 클론에서 등록해야 한다"}
	}
	return RegistrationVerdict{OK: true, MatchedBy: RegMatchRemote, Add: missingFrom(stored, req)}
}

// overlaps 는 정렬된 두 집합에 같은 값이 하나라도 있는가다.
func overlaps(a, b []string) bool {
	for _, v := range b {
		if _, ok := slices.BinarySearch(a, v); ok {
			return true
		}
	}
	return false
}

// missingFrom 은 req 가운데 stored 에 없는 값이다.
func missingFrom(stored, req model.RepoFingerprint) model.RepoFingerprint {
	var out model.RepoFingerprint
	for _, v := range req.Roots {
		if _, ok := slices.BinarySearch(stored.Roots, v); !ok {
			out.Roots = append(out.Roots, v)
		}
	}
	for _, v := range req.Remotes {
		if _, ok := slices.BinarySearch(stored.Remotes, v); !ok {
			out.Remotes = append(out.Remotes, v)
		}
	}
	return out
}

// MountMatchesFingerprint 는 서버가 저장소 경로에서 직접 읽은 루트 커밋(mountRoots)이 프로젝트의 저장 지문(stored)의 루트와 겹치는가다.
// 순수 함수다. 등록으로 만든 프로젝트(마운트 경로 빈 글)에 세션 열기가 실어 온 경로를 달기 전에 잰다(service.OpenSession) - 그 경로가
// 등록한 저장소가 아니면 서버가 엉뚱한 저장소를 그 프로젝트의 마운트로 읽는다. 저장 지문에 루트가 없으면(얕은 클론의 원격 주소뿐) 루트로
// 맞댈 수 없어 거짓이다.
func MountMatchesFingerprint(stored model.RepoFingerprint, mountRoots []string) bool {
	if len(stored.Roots) == 0 || len(mountRoots) == 0 {
		return false
	}
	roots := slices.Clone(stored.Roots)
	slices.Sort(roots)
	return overlaps(roots, mountRoots)
}
