package board

import (
	"strings"
	"testing"
)

// githubURL 은 Python 짝 표(testdata/cards.json 의 github_url - board.py 의 github_url)를 Go 쪽에서 돌리는 자리다: 서버의 원격 주소
// 파서(RepoWeb) 하나의 github 몫이다. 파서를 두 벌 두지 않는다 - 표의 사례에서 같은 답을 내는지가 짝 맞대기의 뜻이다(표 밖의 꼴 -
// userinfo 든 https · http · 포트 - 에서는 RepoWeb 이 넓다. Python 보드는 걷힐 판이고 서버 보드는 그 꼴도 링크로 짓는다).
func githubURL(remote string) string {
	if w := RepoWeb(remote); strings.HasPrefix(w, "https://github.com/") {
		return w
	}
	return ""
}

// TestCommitURLTable 은 등록의 원격 주소로 커밋 화면 주소를 짓는 표다: github · gitlab · ssh 꼴 · userinfo 섞인 https · 모르는 호스트 · 빈 값.
// 결과에 userinfo(사용자 · 토큰)가 섞이지 않는지는 모든 사례에서 따로 잰다.
func TestCommitURLTable(t *testing.T) {
	const sha = "abc1234"
	for _, c := range []struct {
		name, remote, web, commit string
	}{
		{"github https", "https://github.com/o/r", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github https .git 과 끝 /", "https://github.com/o/r.git/", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github scp 꼴", "git@github.com:o/r.git", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github scp 꼴 사용자 없음", "github.com:o/r", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github ssh://", "ssh://git@github.com/o/r.git", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github ssh:// 포트", "ssh://git@github.com:22/o/r.git", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github git+ssh://", "git+ssh://git@github.com/o/r", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github 호스트 대문자", "https://GitHub.com/o/r", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github 앞뒤 공백", "  https://github.com/o/r.git\n", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github http 는 https 로", "http://github.com/o/r", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"github https 기본 포트", "https://github.com:443/o/r", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"userinfo 섞인 https(토큰)", "https://x-access-token:ghp_SECRETvalue@github.com/o/r.git", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		{"userinfo 섞인 https(사용자만)", "https://someone@gitlab.com/g/r.git", "https://gitlab.com/g/r", "https://gitlab.com/g/r/-/commit/abc1234"},
		{"gitlab https", "https://gitlab.com/g/r", "https://gitlab.com/g/r", "https://gitlab.com/g/r/-/commit/abc1234"},
		{"gitlab 하위 그룹", "git@gitlab.com:g/sub/team/r.git", "https://gitlab.com/g/sub/team/r", "https://gitlab.com/g/sub/team/r/-/commit/abc1234"},
		{"gitlab ssh://", "ssh://git@gitlab.com/g/r.git", "https://gitlab.com/g/r", "https://gitlab.com/g/r/-/commit/abc1234"},
		{"모르는 호스트(자체 호스팅)", "https://git.example.com/o/r.git", "", ""},
		{"모르는 호스트 scp", "git@git.example.com:o/r.git", "", ""},
		{"닮은 호스트", "https://github.com.example.org/o/r", "", ""},
		{"빈 값", "", "", ""},
		{"공백뿐", " \t\n", "", ""},
		{"github 마디 하나", "https://github.com/o", "", ""},
		{"github 마디 셋", "https://github.com/o/r/x", "", ""},
		{"gitlab 마디 하나", "https://gitlab.com/g", "", ""},
		{"https 다른 포트", "https://github.com:8443/o/r", "", ""},
		{"쿼리", "https://github.com/o/r?x=1", "", ""},
		{"조각", "https://github.com/o/r#readme", "", ""},
		{"빈 조각", "https://github.com/o/r#", "", ""},
		{"점 마디", "https://github.com/o/..", "", ""},
		{"빈 마디", "https://github.com/o//r", "", ""},
		{"이상한 글자", "https://github.com/o/r<x>", "", ""},
		{"퍼센트로 숨긴 /", "https://github.com/o%2Fx/r", "", ""},
		// 디코딩 뒤 정확히 두 마디가 되는 꼴 - 디코딩된 경로(u.Path)로만 재면 github.com/org/repo 링크가 지어진다.
		{"퍼센트로 숨긴 / - 디코딩 뒤 두 마디", "https://github.com/org%2Frepo.git", "", ""},
		{"퍼센트로 숨긴 / - 소문자 %2f", "https://github.com/org%2frepo", "", ""},
		{"퍼센트로 숨긴 / - ssh://", "ssh://git@github.com/org%2Frepo.git", "", ""},
		{"마디 글자의 퍼센트 인코딩", "https://github.com/o/%72", "", ""},
		{"사용자 정보 안의 퍼센트는 경로가 아니다", "https://u:p%40ss@github.com/o/r.git", "https://github.com/o/r", "https://github.com/o/r/commit/abc1234"},
		// GitLab 의 `-` 마디는 저장소 경로와 화면 경로의 가름표다 - 웹 화면 주소를 원격 주소로 넣으면 없는 커밋 주소를 짓는다.
		{"gitlab 웹 화면 주소", "https://gitlab.com/g/r/-/tree/main", "", ""},
		{"gitlab 웹 화면 주소 scp 꼴", "git@gitlab.com:g/r/-/x.git", "", ""},
		{"gitlab 하위 그룹 이름의 - 는 마디 하나가 아니면 산다", "https://gitlab.com/g/my-team/r", "https://gitlab.com/g/my-team/r", "https://gitlab.com/g/my-team/r/-/commit/abc1234"},
		{"로컬 경로", "/srv/repos/o/r.git", "", ""},
		{"file 스킴", "file:///srv/github.com/o/r", "", ""},
		{"javascript 스킴", "javascript:alert(1)//github.com/o/r", "", ""},
		{"scp 꼴처럼 보이는 로컬 경로", "./github.com:o/r", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := RepoWeb(c.remote); got != c.web {
				t.Errorf("RepoWeb(%q) = %q, 기대 %q", c.remote, got, c.web)
			}
			if got := CommitURL(c.remote, sha); got != c.commit {
				t.Errorf("CommitURL(%q) = %q, 기대 %q", c.remote, got, c.commit)
			}
			for _, secret := range []string{"ghp_SECRETvalue", "x-access-token", "someone", "@"} {
				if strings.Contains(RepoWeb(c.remote)+CommitURL(c.remote, sha), secret) {
					t.Errorf("%q 의 결과에 userinfo %q 가 섞였다", c.remote, secret)
				}
			}
		})
	}
}

// TestCommitURLRefusesNonSHA 는 sha 꼴(소문자 16진 7~40)이 아니면 링크를 짓지 않는지 본다 - 랜딩 ref 처럼 sha 가 아닌 값이 경로를 짓지 않게.
func TestCommitURLRefusesNonSHA(t *testing.T) {
	const remote = "https://github.com/o/r"
	for sha, want := range map[string]string{
		"abc1234": "https://github.com/o/r/commit/abc1234",
		"0123456789abcdef0123456789abcdef01234567": "https://github.com/o/r/commit/0123456789abcdef0123456789abcdef01234567",
		"abc123":          "", // 6자
		"ABC1234":         "", // 대문자
		"refs/heads/main": "",
		"abc1234/../../x": "",
		"":                "",
		"0123456789abcdef0123456789abcdef012345678": "", // 41자
	} {
		if got := CommitURL(remote, sha); got != want {
			t.Errorf("CommitURL(%q) = %q, 기대 %q", sha, got, want)
		}
	}
}

// TestCardCommitLinksFromRemote 는 카드의 커밋 링크가 Bases.Repo(등록의 원격 주소 원문)로 CommitURL 하나를 지나는지 본다 - 원격 주소가
// 없거나 모르는 호스트면 sha 글자만이다(URL 빈 글). 랜딩 sha 도 같은 길이다.
func TestCardCommitLinksFromRemote(t *testing.T) {
	body := "커밋: abc1234 def5678"
	for remote, want := range map[string][]string{
		"git@github.com:o/r.git":          {"https://github.com/o/r/commit/abc1234", "https://github.com/o/r/commit/def5678"},
		"https://tok@gitlab.com/g/r.git":  {"https://gitlab.com/g/r/-/commit/abc1234", "https://gitlab.com/g/r/-/commit/def5678"},
		"https://git.example.com/o/r.git": {"", ""},
		"":                                {"", ""},
	} {
		d := DirectivesOf(body, Bases{Repo: remote})
		if len(d.Commits) != 2 || d.Commits[0].URL != want[0] || d.Commits[1].URL != want[1] {
			t.Errorf("원격 %q: 커밋 = %+v, 기대 URL %v", remote, d.Commits, want)
		}
	}
}
