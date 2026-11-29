package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// failReader 는 읽히면 시험을 빨갛게 하는 stdin 이다 - 「읽기 전에 거절」을 잰다.
type failReader struct{ t *testing.T }

func (r failReader) Read([]byte) (int, error) {
	r.t.Error("터미널인 stdin 을 읽었다 - 읽기 전에 거절해야 한다(친 토큰이 화면에 보이고 EOF 를 기다린다)")
	return 0, io.EOF
}

// TestResolveSetupTokenRefusesAnExplicitEmptyValue 는 「명시했지만 빈 값」과 생략을 가르는가다. 재현: `--url X --token-file ""`
// (변수가 빈 채 펼쳐졌다)이 생략으로 읽혀 토큰 없이 주소만 저장하고 성공했다.
func TestResolveSetupTokenRefusesAnExplicitEmptyValue(t *testing.T) {
	read := func(string) ([]byte, error) { t.Error("빈 경로인데 파일을 읽었다"); return nil, nil }
	notTTY := func(io.Reader) bool { return false }
	for name, in := range map[string]setupTokenInput{
		"--token-file \"\"":   {FileGiven: true, File: ""},
		"--token-file \"  \"": {FileGiven: true, File: "  "},
		"--token \"\"":        {FlagGiven: true, Flag: ""},
		"--token \" \"":       {FlagGiven: true, Flag: " "},
	} {
		in.ReadFile, in.IsTerminal = read, notTTY
		got, err := resolveSetupToken(in)
		if err == nil {
			t.Errorf("%s: 통과했다(%q) - 생략으로 접혀 토큰 없이 저장한다", name, got)
			continue
		}
		if !strings.Contains(err.Error(), "빈") {
			t.Errorf("%s: 오류가 빈 값을 말하지 않는다: %v", name, err)
		}
	}
	// 적지 않은 것은 여전히 생략이다(보고 갈래).
	if got, err := resolveSetupToken(setupTokenInput{ReadFile: read, IsTerminal: notTTY}); err != nil || got != "" {
		t.Errorf("아무 플래그도 안 줬는데 %q %v", got, err)
	}
}

// TestResolveSetupTokenRefusesATerminalStdin 은 `--token -` 의 stdin 이 터미널이면 읽기 전에 거절하는가다(판정은 주입한다).
func TestResolveSetupTokenRefusesATerminalStdin(t *testing.T) {
	for name, isTTY := range map[string]func(io.Reader) bool{
		"터미널":    func(io.Reader) bool { return true },
		"판정이 없다": nil,
	} {
		_, err := resolveSetupToken(setupTokenInput{Flag: "-", FlagGiven: true, Stdin: failReader{t}, IsTerminal: isTTY})
		if err == nil || !strings.Contains(err.Error(), "터미널") || !strings.Contains(err.Error(), serverTokenFile) {
			t.Errorf("%s: 터미널 stdin 이 거절되지 않았거나 안내가 없다: %v", name, err)
		}
	}
	got, err := resolveSetupToken(setupTokenInput{Flag: "-", FlagGiven: true, Stdin: strings.NewReader("piped\n"),
		IsTerminal: func(io.Reader) bool { return false }})
	if err != nil || got != "piped" {
		t.Errorf("파이프 stdin 이 안 통했다: %q %v", got, err)
	}
}

// TestReaderIsTerminalSeesCharDevices 는 터미널 판정의 실물이다. 파이프 · 일반 파일 · 메모리 리더는 거짓, 문자 장치는 참이다.
func TestReaderIsTerminalSeesCharDevices(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	reg, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()
	dev, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	for name, c := range map[string]struct {
		r    io.Reader
		want bool
	}{
		"파이프": {pr, false}, "일반 파일": {reg, false}, "메모리": {strings.NewReader("x"), false}, "문자 장치": {dev, true},
	} {
		if got := readerIsTerminal(c.r); got != c.want {
			t.Errorf("%s: readerIsTerminal = %v, 기대 %v", name, got, c.want)
		}
	}
}

// TestJudgeTokenFileSkipsPermsWhereTheyMeanNothing 은 권한 비트가 뜻 없는 플랫폼(윈도 - Go 가 0666 을 낸다)에서 권한으로 거절하지
// 않되 일반 파일 판정은 그대로인가다.
func TestJudgeTokenFileSkipsPermsWhereTheyMeanNothing(t *testing.T) {
	if err := judgeTokenFile("/t", 0o666, false); err != nil {
		t.Errorf("권한을 안 재는 플랫폼에서 0666 을 거절했다: %v", err)
	}
	if err := judgeTokenFile("/t", os.ModeNamedPipe|0o600, false); err == nil {
		t.Error("권한을 안 재는 플랫폼에서 FIFO 가 통했다")
	}
	if err := judgeTokenFile("/t", 0o600, true); err != nil {
		t.Errorf("0600 을 거절했다: %v", err)
	}
	for _, m := range []os.FileMode{0o640, 0o604, 0o610, 0o601} {
		if err := judgeTokenFile("/t", m, true); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Errorf("%04o 가 통했거나 안내가 없다: %v", m, err)
		}
	}
}

// TestSetupRefusesAnEmptyTokenFileAndATerminalStdin 은 명령 길이다: `--url X --token-file ""` 과 터미널 stdin 의 `--token -` 이
// 거절되고 설정이 바이트째 그대로다. 터미널은 문자 장치(os.DevNull)를 stdin 으로 넘겨 runSetup 의 실제 판정(readerIsTerminal)을 탄다.
func TestSetupRefusesAnEmptyTokenFileAndATerminalStdin(t *testing.T) {
	h := newHarness(t)
	env := h.unpinnedEnv(nil)
	delete(env, "FD_URL")
	delete(env, "FD_TOKEN")
	if code, out := h.runEnv(env, "first-token\n", "setup", "--url", "http://x:7420", "--token", "-"); code != 0 {
		t.Fatalf("전제 저장 실패:\n%s", out)
	}
	cfgPath, _ := ConfigPath(envOf(env), h.home)
	snapshot := func() string {
		t.Helper()
		var b bytes.Buffer
		err := filepath.WalkDir(filepath.Dir(cfgPath), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			c, rerr := os.ReadFile(p)
			if rerr != nil {
				return rerr
			}
			b.WriteString(p + "\n" + string(c) + "\n")
			return nil
		})
		if err != nil {
			t.Fatalf("설정 디렉토리를 못 읽었다: %v", err)
		}
		return b.String()
	}
	before := snapshot()
	if !strings.Contains(before, "first-token") {
		t.Fatalf("전제가 깨졌다 - 저장한 토큰이 설정 디렉토리에 없다")
	}

	code, out := h.runEnv(env, "", "setup", "--url", "http://y:7420", "--token-file", "")
	if code == 0 || !strings.Contains(out, "빈 경로") {
		t.Errorf("--token-file \"\" 이 통과했다(%d):\n%s", code, out)
	}
	if after := snapshot(); after != before {
		t.Errorf("거절된 --token-file \"\" 이 설정을 바꿨다")
	}

	dev, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer dev.Close()
	var o, e bytes.Buffer
	code = run([]string{"setup", "--url", "http://y:7420", "--token", "-"}, envOf(env), dev, &o, &e)
	if code == 0 || !strings.Contains(o.String(), "터미널") {
		t.Errorf("터미널 stdin 의 --token - 이 통과했다(%d):\n%s%s", code, o.String(), e.String())
	}
	if after := snapshot(); after != before {
		t.Errorf("거절된 --token - 이 설정을 바꿨다")
	}
}
