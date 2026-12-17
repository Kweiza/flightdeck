package judge

import (
	"strings"
	"testing"
)

// TestRedactRemoteDropsCredentialsButKeepsTheFingerprint 는 서버에 싣는 원격 주소에서 사용자 정보 · 비밀 · 포트가 빠지고, 서버가 접는
// 지문(NormalizeRemote)은 원문과 같다는 것이다(막음: 등록이 origin 원문 - git 호스트 토큰 - 을 등록 서버로 보냈다).
func TestRedactRemoteDropsCredentialsButKeepsTheFingerprint(t *testing.T) {
	for raw, want := range map[string]string{
		"https://alice:s3cret-tok@Git.Example.com:8443/Org/Repo.git": "git.example.com:org/repo",
		"https://s3cret-tok@git.example.com/org/repo":                "git.example.com:org/repo",
		"ssh://git@git.example.com:22/org/repo.git":                  "git.example.com:org/repo",
		"git@git.example.com:org/sub/repo.git":                       "git.example.com:org/sub/repo",
		"ssh://deploy:s3cret-tok@[2001:db8::1]:2222/org/repo":        "ssh://[2001:db8::1]/org/repo",
	} {
		got, err := RedactRemote(raw)
		if err != nil || got != want {
			t.Errorf("RedactRemote(%q) = %q, %v - %q 여야 한다", raw, got, err, want)
			continue
		}
		for _, leak := range []string{"alice", "s3cret", "deploy", "8443", "2222", "@"} {
			if strings.Contains(got, leak) {
				t.Errorf("RedactRemote(%q) = %q 에 %q 가 남았다", raw, got, leak)
			}
		}
		a, _ := NormalizeRemote(raw)
		b, _ := NormalizeRemote(got)
		if a == "" || a != b {
			t.Errorf("지문이 바뀌었다: 원문 %q · 다시 지은 것 %q", a, b)
		}
	}
	for _, local := range []string{"", "/srv/git/repo.git", "file:///srv/git/repo.git", "../repo"} {
		if got, err := RedactRemote(local); got != "" || err != nil {
			t.Errorf("망 주소가 아닌 %q 가 %q, %v", local, got, err)
		}
	}
	for _, bad := range []string{"https://git.example.com/org/repo?private_token=s3cret", "https://git.example.com/org/repo#s3cret", "ftp://h/o/r"} {
		got, err := RedactRemote(bad)
		if err == nil || got != "" {
			t.Errorf("서버가 거절할 %q 를 %q 로 냈다", bad, got)
		}
		if err != nil && strings.Contains(err.Error(), "s3cret") {
			t.Errorf("오류 글에 원문이 실렸다: %v", err)
		}
	}
}
