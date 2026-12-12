package window

import (
	"encoding/binary"
	"reflect"
	"testing"
)

// procargs2 버퍼를 짓는다: argc · 실행 경로 · NUL 채움(실행 경로 끝 NUL 을 포함해 문자열 영역의 procArgsAlign 배수 자리까지 - darwin 실측
// 꼴) · argv · 환경.
func procArgsBuf(argc int32, exec string, rest ...string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(argc))
	b = append(b, exec...)
	b = append(b, make([]byte, (len(exec)+procArgsAlign)/procArgsAlign*procArgsAlign-len(exec))...)
	for _, s := range rest {
		b = append(b, s...)
		b = append(b, 0)
	}
	return b
}

func TestParseProcArgs2(t *testing.T) {
	exec, argv, err := ParseProcArgs2(procArgsBuf(3, "/usr/local/bin/claude", "claude", "-p", "say ok", "HOME=/h", "PATH=/p"))
	if err != nil || exec != "/usr/local/bin/claude" || !reflect.DeepEqual(argv, []string{"claude", "-p", "say ok"}) {
		t.Fatalf("= %q %q %v", exec, argv, err)
	}
	// ★ argv 안의 빈 문자열은 그대로 한 칸이다(채움은 실행 경로 뒤에서만 건너뛴다).
	_, argv, err = ParseProcArgs2(procArgsBuf(3, "claude", "claude", "", "-p"))
	if err != nil || !reflect.DeepEqual(argv, []string{"claude", "", "-p"}) {
		t.Fatalf("빈 인자: %q %v", argv, err)
	}
	// 채움이 없는 길이(실행 경로 + 끝 NUL 이 정렬 배수)와 한 칸 넘는 길이도 argv 첫머리를 맞힌다.
	for _, ex := range []string{"/bin/claude1234", "/bin/claude12345"} {
		_, argv, err = ParseProcArgs2(procArgsBuf(2, ex, "claude", "-p", "E=1"))
		if err != nil || !reflect.DeepEqual(argv, []string{"claude", "-p"}) {
			t.Fatalf("실행 경로 %q: %q %v", ex, argv, err)
		}
	}
	// 실행 경로는 argv 꼴과 따로 선다: 빈 argv[0] 버퍼도 실행 경로는 읽힌다(ExecPathOf 가 이것만 쓴다).
	if ex, err := ProcArgs2Exec(procArgsBuf(2, "/u/bin/claude", "", "-p", "E=1")); err != nil || ex != "/u/bin/claude" {
		t.Fatalf("빈 argv[0] 버퍼의 실행 경로 = %q %v", ex, err)
	}
	for name, b := range map[string][]byte{
		"짧음":        {1, 0},
		"argc 음수":   procArgsBuf(-1, "x"),
		"argc 너무 큼": procArgsBuf(procArgsMaxArgc+1, "x"),
		"실행 경로 없음":  procArgsBuf(1, "", "claude"),
		"argv 모자람":  procArgsBuf(3, "/x", "claude", "-p"),
		"NUL 없는 꼬리": append(procArgsBuf(1, "/x"), 'a', 'b'),
		// ★ 빈 argv[0] 은 채움 뒤 NUL 하나 더라 채움과 못 가른다 - 다 건너뛰면 ["-p", "E=1"] 로 밀려 -p 가 판정이 안 보는 칸으로 간다.
		"빈 argv[0]": procArgsBuf(2, "/u/bin/claude", "", "-p", "E=1"),
	} {
		if _, _, err := ParseProcArgs2(b); err == nil {
			t.Errorf("%s: 오류여야 한다", name)
		}
	}
}

func TestParseCmdline(t *testing.T) {
	for _, c := range []struct {
		raw  string
		want []string
	}{
		{"claude\x00-p\x00", []string{"claude", "-p"}},
		// ★ 빈 인자는 빈 문자열 한 칸으로 남는다(가운데 · 끝 · 첫 칸).
		{"claude\x00\x00-p\x00", []string{"claude", "", "-p"}},
		{"claude\x00\x00", []string{"claude", ""}},
		{"\x00-p\x00", []string{"", "-p"}},
	} {
		if got, err := ParseCmdline([]byte(c.raw)); err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("ParseCmdline(%q) = %q %v, want %q", c.raw, got, err, c.want)
		}
	}
	// ★ 끝 NUL 없는 꼴(고쳐 쓴 argv 영역 · 잘림)과 빈 cmdline 은 오류다.
	for _, raw := range []string{"claude\x00--prin", "claude", ""} {
		if got, err := ParseCmdline([]byte(raw)); err == nil {
			t.Errorf("ParseCmdline(%q) = %q, 오류여야 한다", raw, got)
		}
	}
}
