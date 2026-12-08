//go:build darwin || linux

package attach

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestFinalVerdictMatchesBoardPyFilePolicy 는 P16 이다: 거절 규칙 한 함수가 아니라 **최종 판정**을 board.py file_policy(적힌 경로 · 실경로
// 둘 다 file_denied, 실경로 뿌리 판정, 내용 머리)와 맞댄다. 실제 파일 · 중간 마디 링크 · 겹친 뿌리 꼴을 디스크에 짓고 같은 뿌리로 두 쪽을 돌려 「허용 ·
// 거절」이 같은지 잰다. Go 가 더 닫힌 갈래(끝 마디 기호 링크 · 하드 링크 · 스크래치 cc · 크기)는 말뭉치에 넣지 않는다(설계 14절).
func TestFinalVerdictMatchesBoardPyFilePolicy(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Fatal("python3 가 없다 - 최종 판정 대조를 못 한다")
	}
	r := newRig(t)
	files := []string{"a.png", ".hidden/a.png", "sub/API_Key.png", "keyboard/a.png", "noext", "a.pem.png", "x/a.MP4", "x/notes.md",
		".claude/w.png", "deep/credentials/b.png", "스크린샷.png", "a.tar.gz", ".cache/in.png", "ok/b.webm",
		"id_rsa.txt", "ID-Ed25519.md", "prod.env.json", "cert.pem.txt", "environment.md"}
	for _, f := range files {
		r.write(filepath.Join(r.root, f), png(64, 1))
	}
	// 이름은 평범한데 내용 머리가 개인 키인 파일(board.py file_policy 도 머리를 읽는다)
	keyed := r.write(filepath.Join(r.root, "x", "renamed.md"), []byte("-----BEGIN RSA PRIVATE KEY-----\nMIIE\n"))
	// UTF-16(글자마다 NUL) 키, 512 경계에 걸친 키(512 안에서 시작), 512 뒤에서 시작하는 키(통과)
	u16 := []byte{0xff, 0xfe}
	for _, c := range []byte("-----BEGIN OPENSSH PRIVATE KEY-----\n") {
		u16 = append(u16, c, 0)
	}
	wide := r.write(filepath.Join(r.root, "x", "wide.txt"), u16)
	straddle := r.write(filepath.Join(r.root, "x", "straddle.txt"), []byte(strings.Repeat("a", 500)+"-----BEGIN PRIVATE KEY-----\n"))
	late := r.write(filepath.Join(r.root, "x", "late.txt"), []byte(strings.Repeat("a", 512)+"-----BEGIN PRIVATE KEY-----\n"))
	// 중간 마디 링크: vis → .cache(적힌 경로는 숨김 아님 · 실경로는 숨김), up → 뿌리 밖
	if err := os.Symlink(filepath.Join(r.root, ".cache"), filepath.Join(r.root, "vis")); err != nil {
		t.Fatal(err)
	}
	r.write(filepath.Join(r.outside, "o.png"), png(64, 2))
	if err := os.Symlink(r.outside, filepath.Join(r.root, "up")); err != nil {
		t.Fatal(err)
	}
	paths := []string{}
	for _, f := range files {
		paths = append(paths, filepath.Join(r.root, f))
	}
	paths = append(paths, filepath.Join(r.root, "vis", "in.png"), filepath.Join(r.root, "up", "o.png"), filepath.Join(r.outside, "o.png"),
		filepath.Join(r.root, "x", "..", "a.png"), keyed, wide, straddle, late)
	in, _ := json.Marshal(map[string]any{"root": r.root, "paths": paths})
	script := `
import json, sys
sys.path.insert(0, sys.argv[1])
import board
req = json.load(sys.stdin)
board.FILE_ROOTS, board.ROOT_PREFIXES = board.roots_of(req["root"])
print(json.dumps([board.file_policy(p)[0] is not None for p in req["paths"]]))
`
	cmd := exec.Command(py, "-I", "-B", "-c", script, filepath.Join("..", "..", "..", "board"))
	cmd.Stdin = strings.NewReader(string(in))
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("board.py 를 못 돌렸다: %v", err)
	}
	var want []bool
	if err := json.Unmarshal(out, &want); err != nil || len(want) != len(paths) {
		t.Fatalf("파이썬 답을 못 읽었다(%v): %s", err, out)
	}
	allowed := 0
	for i, p := range paths {
		run := NewRun(r.env())
		run.Body(context.Background(), "파일: "+p, "")
		run.Close()
		got := run.Entries()[0].Outcome != Failed
		if got != want[i] {
			t.Errorf("%s: Go 허용=%v (%s) · board.py 허용=%v", p, got, run.Entries()[0].Reason, want[i])
		}
		if got {
			allowed++
		}
	}
	if allowed == 0 || allowed == len(paths) {
		t.Fatalf("말뭉치가 한쪽으로만 갈렸다(허용 %d/%d) - 대조가 아무것도 안 잰다", allowed, len(paths))
	}
}
