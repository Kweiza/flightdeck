package board

import (
	"net/url"
	"regexp"
	"strings"
)

// 커밋 링크: 등록의 원격 주소(project.remote_url)로 커밋 화면 주소를 짓는다. 순수 함수만(원장 · 네트워크 없음).
//
// ★ 원격 주소에는 userinfo(scp 꼴의 `git@`, https 의 `user:token@`)가 들 수 있다. 결과는 호스트와 경로 마디로 **다시 짓는다** - 원문을
//   잘라 붙이지 않으므로 userinfo · 포트 · 쿼리가 결과에 섞일 길이 없다. 원문 자체는 화면 응답에 싣지 않는다(Bases.Repo 는 판정 입력일 뿐).
// ★ 아는 호스트만 링크를 짓는다. 자체 호스팅(사내 GitLab · Gitea 따위)은 커밋 경로 규칙을 모른다 - 틀린 링크를 지어 내느니 sha 글자만 둔다.

// commitHost 는 커밋 링크를 지을 줄 아는 호스트 하나다: 저장소 경로 마디 수의 범위와 커밋 화면의 경로 머리, 그리고 저장소 경로에 올 수 없는
// 마디(routeSep - 그 호스트가 저장소 경로와 화면 경로를 가르는 마디. 그 마디가 든 주소는 원격 주소가 아니라 웹 화면 주소다).
type commitHost struct {
	minDepth, maxDepth int
	commitPath         string
	routeSep           string
}

// commitHosts 는 아는 호스트 전부다(소문자). GitLab 은 그룹 · 하위 그룹이 경로 마디로 늘어나고, 화면 경로는 `/-/` 뒤에 온다
// (`…/g/r/-/tree/main` 을 저장소 g/r/-/tree/main 으로 읽으면 `…/-/tree/main/-/commit/<sha>` 라는 없는 주소를 짓는다).
var commitHosts = map[string]commitHost{
	"github.com": {minDepth: 2, maxDepth: 2, commitPath: "/commit/"},
	"gitlab.com": {minDepth: 2, maxDepth: 20, commitPath: "/-/commit/", routeSep: "-"},
}

var (
	// repoSegment 는 저장소 경로 마디 하나다(두 호스트의 이름 규칙의 공통 부분 - 그 밖의 글자는 링크로 안 짓는다).
	repoSegment = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	// commitSHA 는 링크로 지을 sha 다(`커밋:` 줄의 shasOf 와 같은 꼴 - 소문자 16진 7~40 자).
	commitSHA = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
)

// repoRef 는 원격 주소에서 읽은 아는 호스트의 저장소다.
type repoRef struct {
	host string
	segs []string
}

// web 은 그 저장소의 웹 주소다(호스트와 경로 마디로만 짓는다).
func (r repoRef) web() string { return "https://" + r.host + "/" + strings.Join(r.segs, "/") }

// RepoWeb 은 원격 주소 remote 를 저장소 웹 주소(`https://<호스트>/<경로>`)로 바꾼다. 못 바꾸면 빈 글이다. 순수 함수다.
//
// 받는 꼴: scp 꼴 `[사용자@]호스트:경로`, `ssh://` · `git+ssh://` · `ssh+git://` · `git://`(포트는 웹 주소와 무관해 버린다),
// `https://` · `http://`(포트는 없거나 그 스킴의 기본값만 - 다른 포트는 웹 주소가 아니다). 앞뒤 공백(Python 공백 규칙)을 걷고, 경로 끝의
// `/` 하나와 `.git` 하나를 뗀다. 경로 마디는 [A-Za-z0-9._-]+ 이고 `.` · `..` 가 아니며 수가 그 호스트의 범위 안이어야 한다. 쿼리 · 조각이
// 있거나 모르는 호스트 · 모르는 스킴 · 빈 값이면 빈 글이다.
func RepoWeb(remote string) string {
	r, ok := repoOf(remote)
	if !ok {
		return ""
	}
	return r.web()
}

// CommitURL 은 원격 주소 remote 의 저장소에서 커밋 sha 의 화면 주소다(github `…/commit/<sha>` · gitlab `…/-/commit/<sha>`). 원격 주소를
// 못 읽거나(RepoWeb 이 빈 글) sha 가 소문자 16진 7~40 자가 아니면 빈 글이다 - 화면은 sha 글자만 둔다. 순수 함수다.
func CommitURL(remote, sha string) string {
	r, ok := repoOf(remote)
	if !ok || !commitSHA.MatchString(sha) {
		return ""
	}
	return r.web() + commitHosts[r.host].commitPath + sha
}

// repoOf 는 원격 주소를 아는 호스트의 저장소로 읽는다.
func repoOf(remote string) (repoRef, bool) {
	host, path, ok := splitRemote(strip(remote))
	if !ok {
		return repoRef{}, false
	}
	h, known := commitHosts[host]
	if !known {
		return repoRef{}, false
	}
	path = strings.TrimSuffix(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/"), ".git")
	segs := strings.Split(path, "/")
	if len(segs) < h.minDepth || len(segs) > h.maxDepth {
		return repoRef{}, false
	}
	for _, s := range segs {
		if s == "." || s == ".." || s == h.routeSep || !repoSegment.MatchString(s) {
			return repoRef{}, false
		}
	}
	return repoRef{host: host, segs: segs}, true
}

// splitRemote 는 원격 주소의 호스트(소문자)와 경로다. userinfo 는 여기서 버린다.
//
// ★ url.Parse 꼴의 경로(u.Path)는 이미 디코딩된 글이다 - `org%2Frepo.git` 이 `org/repo.git` 두 마디로 읽혀 남의 저장소 링크가 된다. 그래서
// 디코딩 **전** 경로(EscapedPath)에 퍼센트 인코딩이 하나라도 있으면 거절한다. 저장소 마디 글자([A-Za-z0-9._-])는 이스케이프가 필요 없어,
// 인코딩이 든 원격 주소는 마디 경계를 바꾸려는 꼴(%2F)이거나 마디 규칙 밖의 글자다. scp 꼴은 디코딩하지 않으므로(`%` 가 마디 글자로
// 남아 repoSegment 에서 걸린다) 이 검사가 필요 없다. 사용자 정보 안의 `%40` 따위는 경로가 아니라 보지 않는다(어차피 버린다).
func splitRemote(s string) (host, path string, ok bool) {
	if s == "" {
		return "", "", false
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Opaque != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(s, "#") ||
			strings.Contains(u.EscapedPath(), "%") {
			return "", "", false
		}
		switch strings.ToLower(u.Scheme) {
		case "https":
			if p := u.Port(); p != "" && p != "443" {
				return "", "", false
			}
		case "http":
			if p := u.Port(); p != "" && p != "80" {
				return "", "", false
			}
		case "ssh", "git+ssh", "ssh+git", "git":
		default:
			return "", "", false
		}
		host = strings.ToLower(u.Hostname())
		return host, u.Path, host != ""
	}
	// scp 꼴 `[사용자@]호스트:경로` - 첫 `:` 앞에 `/` 가 있으면 로컬 경로다(git 의 규칙과 같다).
	colon := strings.Index(s, ":")
	if colon <= 0 || strings.Contains(s[:colon], "/") {
		return "", "", false
	}
	host = s[:colon]
	if at := strings.LastIndex(host, "@"); at >= 0 {
		host = host[at+1:]
	}
	host = strings.ToLower(host)
	return host, s[colon+1:], host != ""
}
