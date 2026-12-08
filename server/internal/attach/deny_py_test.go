package attach

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestDeniedMatchesBoardPy 는 거절 규칙이 board/board.py 의 file_denied 와 **한 벌**인지 같은 말뭉치로 맞댄다(파이썬이 없으면 실패 -
// 건너뛰면 두 판이 조용히 갈린다). 말뭉치는 숨김 · 비밀 낱말 · 대소문자 · 확장자 없음 · 이중 확장자 · 앞 점 · 뿌리 위 낱말 · 중간 마디 링크
// 꼴(적힌 경로와 실경로가 다른 두 꼴 - 둘 다 재는 쪽은 부르는 자리다)이다.
func TestDeniedMatchesBoardPy(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("python3 가 없다 - 거절 규칙 대조를 못 한다")
	}
	prefixes := SortPrefixes([]string{"/private/tmp/claude-1000", "/tmp/claude-1000", "/data/keyboard-shots", "/data"}) // /data 는 겹친 위 뿌리
	corpus := []string{
		"/tmp/claude-1000/slug/cc/a.png", "/tmp/claude-1000/slug/cc/.hidden/a.png", "/tmp/claude-1000/.claude/a.png",
		"/tmp/claude-1000/x/.playwright-mcp/s.png", "/tmp/claude-1000/x/API_Key.png", "/tmp/claude-1000/x/my.Token.md",
		"/tmp/claude-1000/x/cert.PEM", "/tmp/claude-1000/x/a.pem.png", "/tmp/claude-1000/x/noext", "/tmp/claude-1000/x/.png",
		"/tmp/claude-1000/x/..png", "/tmp/claude-1000/x/a.tar.gz", "/tmp/claude-1000/x/a.PNG", "/tmp/claude-1000/x/a.Mp4",
		"/data/keyboard-shots/a.png", "/data/keyboard-shots/sub/auth/a.png", "/elsewhere/keyboard/a.png",
		"/private/tmp/claude-1000/x/passwd.txt", "/private/tmp/claude-1000/x/credentials.json", "/tmp/claude-1000/x/y/z.webm",
		"/tmp/claude-1000/link-mid/../.env/a.png", "/tmp/claude-1000/x/private.mov", "/tmp/claude-1000/x/스크린샷.png",
		"/tmp/claude-1000x/a.png", "/tmp/claude-1000/x/a.keystore", "/tmp/claude-1000/x/a.jsonl",
		// 넓힌 규칙: ssh 키 이름 꼴 변형 · .env 계열 · 키 확장자 낱말 · 자격 파일류, 그리고 비슷하지만 통과할 이름
		"/tmp/claude-1000/x/id_rsa.txt", "/tmp/claude-1000/x/ID_RSA.TXT", "/tmp/claude-1000/x/id-rsa.md", "/tmp/claude-1000/x/id.rsa.png",
		"/tmp/claude-1000/x/my_id_ed25519_work.txt", "/tmp/claude-1000/x/id_ecdsa.pub.txt", "/tmp/claude-1000/x/id_dsa.log",
		"/tmp/claude-1000/x/id\u200b_rsa.txt", "/tmp/claude-1000/x/\u0130d_rsa.txt", "/tmp/claude-1000/x/env.txt",
		"/tmp/claude-1000/x/prod.env.json", "/tmp/claude-1000/x/env_prod.yaml", "/tmp/claude-1000/x/dotenv.txt",
		"/tmp/claude-1000/env/a.png", "/tmp/claude-1000/x/environment.md", "/tmp/claude-1000/x/venv-notes.md",
		"/tmp/claude-1000/x/cert.pem.txt", "/tmp/claude-1000/x/a-PFX.png", "/tmp/claude-1000/x/k.p8.txt", "/tmp/claude-1000/x/putty.ppk.txt",
		"/tmp/claude-1000/x/vault.kdbx.json", "/tmp/claude-1000/x/netrc.txt", "/tmp/claude-1000/x/pgpass.txt", "/tmp/claude-1000/x/npmrc.txt",
		"/tmp/claude-1000/x/pypirc.toml", "/tmp/claude-1000/x/kubeconfig.yaml", "/tmp/claude-1000/x/service-account.json",
		"/tmp/claude-1000/x/firebase-adminsdk-x1.json", "/tmp/claude-1000/x/pemmican.png", "/tmp/claude-1000/x/idea.md",
		"/tmp/claude-1000/x/rsa-notes.md", "/tmp/claude-1000/x/p12x.png",
		// 오탐이던 이름(통과해야 한다) · 비ASCII 대소문자(ASCII 만 소문자) · 겹친 뿌리
		"/tmp/claude-1000/x/env.ts", "/tmp/claude-1000/x/vite-env.d.ts", "/tmp/claude-1000/x/P12-싱크.md", "/tmp/claude-1000/x/live-p8.sh",
		"/tmp/claude-1000/x/make-your-first-card.md", "/tmp/claude-1000/x/5sec-retry.log", "/tmp/claude-1000/x/android-rsa.md",
		"/tmp/claude-1000/x/internet-rc.md", "/tmp/claude-1000/x/\u0130D_RSA.txt", "/tmp/claude-1000/x/\u212Aey.png",
		"/tmp/claude-1000/x/a.G\u0130F", "/tmp/claude-1000/x/\u0130.env.json", "/data/keyboard-shots/b.png", "/data/x/b.png",
	}
	in, _ := json.Marshal(map[string]any{"prefixes": prefixes, "paths": corpus})
	script := `
import json, sys
sys.path.insert(0, sys.argv[1])
import board
req = json.load(sys.stdin)
board.ROOT_PREFIXES = req["prefixes"]
print(json.dumps([board.file_denied(p) for p in req["paths"]], ensure_ascii=False))
`
	cmd := exec.Command(py, "-I", "-B", "-c", script, filepath.Join("..", "..", "..", "board"))
	cmd.Stdin = strings.NewReader(string(in))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("board.py 를 못 돌렸다: %v", err)
	}
	var want []string
	if err := json.Unmarshal(out, &want); err != nil || len(want) != len(corpus) {
		t.Fatalf("파이썬 답을 못 읽었다(%v): %s", err, out)
	}
	for i, p := range corpus {
		if got := Denied(p, prefixes); got != want[i] {
			t.Errorf("%s: Go %q · board.py %q", p, got, want[i])
		}
	}
	// 표도 맞댄다(확장자 허용 목록)
	tbl := exec.Command(py, "-I", "-B", "-c", `
import json, sys
sys.path.insert(0, sys.argv[1])
import board
print(json.dumps(sorted(list(board.TEXT_TYPES) + list(board.MEDIA_TYPES))))
`, filepath.Join("..", "..", "..", "board"))
	raw, err := tbl.Output()
	if err != nil {
		t.Fatal(err)
	}
	var exts []string
	_ = json.Unmarshal(raw, &exts)
	if len(exts) != len(knownExt) {
		t.Fatalf("확장자 표 수가 다르다: Go %d · board.py %d", len(knownExt), len(exts))
	}
	for _, e := range exts {
		if !knownExt[e] {
			t.Fatalf("board.py 의 %s 가 Go 표에 없다", e)
		}
	}
}

// TestDeniedTable 은 거절 규칙의 갈래마다 기대 판정을 손으로 박는다 - 대조 시험은 두 판이 **같이** 틀리면 못 잡는다. 줄마다 한 갈래(낱말 ·
// 여러 조각 낱말 · 토큰 · 숨김 · 통과 · ASCII 소문자 · 겹친 뿌리)만 걸리게 골랐다.
func TestDeniedTable(t *testing.T) {
	prefixes := SortPrefixes([]string{"/tmp/claude-1000"})
	cases := []struct{ path, want string }{
		{"/tmp/claude-1000/x/shot.png", ""},
		{"/tmp/claude-1000/x/id_rsa.txt", "비밀 꼴 이름: id_rsa.txt"},             // 확장자 덧붙임
		{"/tmp/claude-1000/x/ID_RSA.TXT", "비밀 꼴 이름: ID_RSA.TXT"},             // 대소문자
		{"/tmp/claude-1000/x/id-rsa.md", "비밀 꼴 이름: id-rsa.md"},               // 구분자 바꿈
		{"/tmp/claude-1000/x/id\u200b_rsa.txt", "비밀 꼴 이름: id\u200b_rsa.txt"}, // 보이지 않는 글자
		{"/tmp/claude-1000/x/id_ed25519_work.txt", "비밀 꼴 이름: id_ed25519_work.txt"},
		{"/tmp/claude-1000/x/id_ecdsa.png", "비밀 꼴 이름: id_ecdsa.png"},
		{"/tmp/claude-1000/x/id_dsa.png", "비밀 꼴 이름: id_dsa.png"},
		{"/tmp/claude-1000/x/service-account.json", "비밀 꼴 이름: service-account.json"},
		{"/tmp/claude-1000/x/firebase-adminsdk-1.json", "비밀 꼴 이름: firebase-adminsdk-1.json"},
		{"/tmp/claude-1000/x/kube_config.yaml", "비밀 꼴 이름: kube_config.yaml"},
		{"/tmp/claude-1000/x/netrc.txt", "비밀 꼴 이름: netrc.txt"},
		{"/tmp/claude-1000/x/pgpass.txt", "비밀 꼴 이름: pgpass.txt"},
		{"/tmp/claude-1000/x/npmrc.txt", "비밀 꼴 이름: npmrc.txt"},
		{"/tmp/claude-1000/x/pypirc.toml", "비밀 꼴 이름: pypirc.toml"},
		{"/tmp/claude-1000/x/api_token.png", "비밀 꼴 이름: api_token.png"}, // 옛 낱말
		{"/tmp/claude-1000/x/prod.env.json", "비밀 꼴 이름: prod.env.json"}, // 토큰 env(첫 조각 아님)
		{"/tmp/claude-1000/x/cert.pem.txt", "비밀 꼴 이름: cert.pem.txt"},   // 토큰 pem
		{"/tmp/claude-1000/x/a.p8.png", "비밀 꼴 이름: a.p8.png"},
		{"/tmp/claude-1000/x/a.p12.png", "비밀 꼴 이름: a.p12.png"},
		{"/tmp/claude-1000/x/a.pfx.png", "비밀 꼴 이름: a.pfx.png"},
		{"/tmp/claude-1000/x/a.jks.png", "비밀 꼴 이름: a.jks.png"},
		{"/tmp/claude-1000/x/a.keystore.png", "비밀 꼴 이름: a.keystore.png"},
		{"/tmp/claude-1000/x/a.ppk.txt", "비밀 꼴 이름: a.ppk.txt"},
		{"/tmp/claude-1000/x/a.kdbx.json", "비밀 꼴 이름: a.kdbx.json"},
		{"/tmp/claude-1000/x/a.dotenv.txt", "비밀 꼴 이름: a.dotenv.txt"},
		{"/tmp/claude-1000/x.pem/a.png", "비밀 꼴 이름: x.pem"}, // 디렉터리 조각도 본다
		{"/tmp/claude-1000/x/.env.txt", "숨김 경로 조각: .env.txt"},
		{"/tmp/claude-1000/x/.env.local.json", "숨김 경로 조각: .env.local.json"},
		// 통과 표(오탐이던 이름)
		{"/tmp/claude-1000/x/env.ts", ""},
		{"/tmp/claude-1000/x/vite-env.d.ts", ""},
		{"/tmp/claude-1000/x/P12-싱크.md", ""},
		{"/tmp/claude-1000/x/live-p8.sh", ""},
		{"/tmp/claude-1000/x/dotenv.txt", ""},
		{"/tmp/claude-1000/env/a.png", ""},
		{"/tmp/claude-1000/x/environment.md", ""},
		{"/tmp/claude-1000/x/pemmican.png", ""},
		{"/tmp/claude-1000/x/make-your-first-card.md", ""},
		{"/tmp/claude-1000/x/5sec-retry.log", ""},
		{"/tmp/claude-1000/x/android-rsa.md", ""},
		{"/tmp/claude-1000/x/internet-rc.md", ""},
		{"/tmp/claude-1000/x/idea.md", ""},
		// ASCII 만 소문자: 비ASCII 대문자는 낱말 · 확장자가 되지 않는다(두 판이 같은 결과)
		{"/tmp/claude-1000/x/\u212Aey.png", ""},
		{"/tmp/claude-1000/x/\u0130D_RSA.txt", ""},
		{"/tmp/claude-1000/x/a.G\u0130F", "보여 줄 수 있는 확장자가 아님: .g\u0130f"},
	}
	for _, c := range cases {
		if got := Denied(c.path, prefixes); got != c.want {
			t.Errorf("%q: %q, 기대 %q", c.path, got, c.want)
		}
	}
	// 겹친 뿌리: 아래 뿌리 기준으로는 통과여도 위 뿌리 기준 조각(keyboard-shots 의 key)이 걸리면 거절이다
	over := SortPrefixes([]string{"/data", "/data/keyboard-shots"})
	if got := Denied("/data/keyboard-shots/b.png", over); got != "비밀 꼴 이름: keyboard-shots" {
		t.Errorf("겹친 뿌리: %q", got)
	}
	if got := Denied("/data/keyboard-shots/b.png", []string{"/data/keyboard-shots"}); got != "" {
		t.Errorf("뿌리 하나: %q", got)
	}
	if got := Denied("/elsewhere/key/b.png", over); got != "비밀 꼴 이름: key" { // 맞은 뿌리가 없으면 전체 경로
		t.Errorf("뿌리 밖: %q", got)
	}
}
