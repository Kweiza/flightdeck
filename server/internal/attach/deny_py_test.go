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
	prefixes := SortPrefixes([]string{"/private/tmp/claude-1000", "/tmp/claude-1000", "/data/keyboard-shots"})
	corpus := []string{
		"/tmp/claude-1000/slug/cc/a.png", "/tmp/claude-1000/slug/cc/.hidden/a.png", "/tmp/claude-1000/.claude/a.png",
		"/tmp/claude-1000/x/.playwright-mcp/s.png", "/tmp/claude-1000/x/API_Key.png", "/tmp/claude-1000/x/my.Token.md",
		"/tmp/claude-1000/x/cert.PEM", "/tmp/claude-1000/x/a.pem.png", "/tmp/claude-1000/x/noext", "/tmp/claude-1000/x/.png",
		"/tmp/claude-1000/x/..png", "/tmp/claude-1000/x/a.tar.gz", "/tmp/claude-1000/x/a.PNG", "/tmp/claude-1000/x/a.Mp4",
		"/data/keyboard-shots/a.png", "/data/keyboard-shots/sub/auth/a.png", "/elsewhere/keyboard/a.png",
		"/private/tmp/claude-1000/x/passwd.txt", "/private/tmp/claude-1000/x/credentials.json", "/tmp/claude-1000/x/y/z.webm",
		"/tmp/claude-1000/link-mid/../.env/a.png", "/tmp/claude-1000/x/private.mov", "/tmp/claude-1000/x/스크린샷.png",
		"/tmp/claude-1000x/a.png", "/tmp/claude-1000/x/a.keystore", "/tmp/claude-1000/x/a.jsonl",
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
