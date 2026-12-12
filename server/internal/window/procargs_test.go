package window

import (
	"encoding/binary"
	"reflect"
	"testing"
)

// procargs2 버퍼를 짓는다: argc · 실행 경로 · NUL 채움 · argv · 환경.
func procArgsBuf(argc int32, exec string, pad int, rest ...string) []byte {
	b := binary.LittleEndian.AppendUint32(nil, uint32(argc))
	b = append(b, exec...)
	b = append(b, make([]byte, 1+pad)...)
	for _, s := range rest {
		b = append(b, s...)
		b = append(b, 0)
	}
	return b
}

func TestParseProcArgs2(t *testing.T) {
	exec, argv, err := ParseProcArgs2(procArgsBuf(3, "/usr/local/bin/claude", 5, "claude", "-p", "say ok", "HOME=/h", "PATH=/p"))
	if err != nil || exec != "/usr/local/bin/claude" || !reflect.DeepEqual(argv, []string{"claude", "-p", "say ok"}) {
		t.Fatalf("= %q %q %v", exec, argv, err)
	}
	// ★ argv 안의 빈 문자열은 그대로 한 칸이다(채움은 실행 경로 뒤에서만 건너뛴다).
	_, argv, err = ParseProcArgs2(procArgsBuf(3, "claude", 0, "claude", "", "-p"))
	if err != nil || !reflect.DeepEqual(argv, []string{"claude", "", "-p"}) {
		t.Fatalf("빈 인자: %q %v", argv, err)
	}
	for name, b := range map[string][]byte{
		"짧음":        {1, 0},
		"argc 음수":   procArgsBuf(-1, "x", 0),
		"argc 너무 큼": procArgsBuf(procArgsMaxArgc+1, "x", 0),
		"실행 경로 없음":  procArgsBuf(1, "", 0, "claude"),
		"argv 모자람":  procArgsBuf(3, "/x", 0, "claude", "-p"),
		"NUL 없는 꼬리": append(procArgsBuf(1, "/x", 0), 'a', 'b'),
	} {
		if _, _, err := ParseProcArgs2(b); err == nil {
			t.Errorf("%s: 오류여야 한다", name)
		}
	}
}
